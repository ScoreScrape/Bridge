package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Linking the app to a bridge without copying an ID: the app asks the API for a
// pair of codes, sends the person to the website to sign in and pick a bridge,
// and polls until they have. It is the device authorization flow (RFC 8628).
//
// The long code never leaves this program and the API; the person only ever
// sees the short one, to check that the page they approve is the app they are
// looking at.

const (
	DefaultAPIBase = "https://api.scorescrape.io"

	// If the API's answers cannot be reached for this many polls in a row, give up.
	maxPollFailures = 20
	// The API asks for a slower pace by answering 429; this is how much slower.
	slowDown = 5 * time.Second
)

// ErrLinkDeclined means the person pressed Deny in the browser.
var ErrLinkDeclined = errors.New("the link was declined in the browser")

// ErrLinkExpired means the code ran out before anyone approved it.
var ErrLinkExpired = errors.New("the link code expired")

var bridgeIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsBridgeID reports whether s is shaped like a Bridge ID.
func IsBridgeID(s string) bool { return bridgeIDPattern.MatchString(s) }

// APIBase is the ScoreScrape API's address. BRIDGE_API_URL points a build at
// another one, such as the development API.
func APIBase() string {
	if v := strings.TrimRight(os.Getenv("BRIDGE_API_URL"), "/"); v != "" {
		return v
	}
	return DefaultAPIBase
}

// LinkCode is what the person needs to finish a link, and what the app needs to
// find out that they did.
type LinkCode struct {
	// UserCode is shown in the app ("ABCD-EFGH") and checked by the person.
	UserCode string
	// URL is the page to open: the website, with the code filled in.
	URL string
	// ExpiresAt is when the code stops working.
	ExpiresAt time.Time

	deviceCode string
	interval   time.Duration
}

// LinkResult is the bridge the person chose.
type LinkResult struct {
	BridgeID   string
	BridgeName string
}

// Linker talks to the API. The zero value is not usable; use NewLinker.
type Linker struct {
	Base string
	HTTP *http.Client

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

func NewLinker() *Linker {
	return &Linker{
		Base:  APIBase(),
		HTTP:  &http.Client{Timeout: 15 * time.Second},
		now:   time.Now,
		sleep: sleepContext,
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// post sends a JSON body and decodes a JSON answer of at most 4 KiB. A non-2xx
// answer comes back as an *apiError.
func (l *Linker) post(ctx context.Context, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.Base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ScoreScrape-Bridge/"+GetVersion())

	resp, err := l.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var msg struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &msg)
		return &apiError{status: resp.StatusCode, msg: msg.Error}
	}
	return json.Unmarshal(data, out)
}

type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("the ScoreScrape server answered %d", e.status)
}

// Start asks for a pair of codes.
func (l *Linker) Start(ctx context.Context) (*LinkCode, error) {
	var out struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURL string `json:"verification_url"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	err := l.post(ctx, "/v1/bridge/link", map[string]string{
		"app":     GetAppType(),
		"version": GetVersion(),
	}, &out)
	if err != nil {
		return nil, err
	}

	// This URL is opened in the person's browser: only web addresses will do.
	u, perr := url.Parse(out.VerificationURL)
	if perr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || out.DeviceCode == "" || out.UserCode == "" {
		return nil, errors.New("the ScoreScrape server sent an unusable link")
	}

	interval := time.Duration(out.Interval) * time.Second
	if interval < time.Second {
		interval = 3 * time.Second
	}
	return &LinkCode{
		UserCode:   out.UserCode,
		URL:        out.VerificationURL,
		ExpiresAt:  l.now().Add(time.Duration(max(out.ExpiresIn, 1)) * time.Second),
		deviceCode: out.DeviceCode,
		interval:   interval,
	}, nil
}

// Wait polls until the person decides, the code runs out, or ctx ends. A
// network that comes and goes does not end it; a long run of failures does.
func (l *Linker) Wait(ctx context.Context, code *LinkCode) (LinkResult, error) {
	interval := code.interval
	failures := 0

	for {
		if err := l.sleep(ctx, interval); err != nil {
			return LinkResult{}, err
		}
		if l.now().After(code.ExpiresAt.Add(5 * time.Second)) {
			return LinkResult{}, ErrLinkExpired
		}

		var out struct {
			Status     string `json:"status"`
			BridgeID   string `json:"bridge_id"`
			BridgeName string `json:"bridge_name"`
		}
		err := l.post(ctx, "/v1/bridge/link/poll", map[string]string{"device_code": code.deviceCode}, &out)
		if err != nil {
			if ctx.Err() != nil {
				return LinkResult{}, ctx.Err()
			}
			var ae *apiError
			if errors.As(err, &ae) {
				switch {
				case ae.status == http.StatusTooManyRequests:
					interval += slowDown
					continue
				case ae.status >= 400 && ae.status < 500:
					return LinkResult{}, err // the server will not accept this request however often it is sent
				}
			}
			failures++
			if failures >= maxPollFailures {
				return LinkResult{}, fmt.Errorf("could not reach ScoreScrape: %w", err)
			}
			continue
		}
		failures = 0

		switch out.Status {
		case "pending":
		case "approved":
			if !bridgeIDPattern.MatchString(out.BridgeID) {
				return LinkResult{}, errors.New("the ScoreScrape server sent an unusable bridge")
			}
			return LinkResult{BridgeID: strings.ToLower(out.BridgeID), BridgeName: out.BridgeName}, nil
		case "denied":
			return LinkResult{}, ErrLinkDeclined
		case "expired":
			return LinkResult{}, ErrLinkExpired
		default:
			return LinkResult{}, fmt.Errorf("unexpected answer %q from ScoreScrape", out.Status)
		}
	}
}
