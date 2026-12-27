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

// Signing in uses the device authorization flow (RFC 8628). The app asks the API
// for two codes, opens the website, and polls until the person has signed in and
// picked a bridge. The long code stays between the app and the API. The person
// only sees the short one, to check that the page they approve belongs to this app.

const (
	DefaultAPIBase = "https://api.scorescrape.io"

	maxPollFailures = 20
	// How much slower to poll after the API answers 429.
	slowDown = 5 * time.Second
)

var ErrLinkDeclined = errors.New("the link was declined in the browser")
var ErrLinkExpired = errors.New("the link code expired")

var bridgeIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// APIBase is the API's address. BRIDGE_API_URL points a build at another one.
func APIBase() string {
	if v := strings.TrimRight(os.Getenv("BRIDGE_API_URL"), "/"); v != "" {
		return v
	}
	return DefaultAPIBase
}

type LinkCode struct {
	// UserCode is what the app shows ("ABCD-EFGH").
	UserCode string
	// URL is the sign-in page with the code filled in.
	URL       string
	ExpiresAt time.Time

	deviceCode string
	interval   time.Duration
}

type LinkResult struct {
	BridgeID   string
	BridgeName string
}

// Standing says whether a linked bridge still works.
type Standing struct {
	// Status is StatusActive, StatusSubscription or StatusRemoved.
	Status string `json:"status"`
	Name   string `json:"name"`
}

const (
	StatusActive = "active"
	// StatusSubscription means the bridge is suspended until the subscription is renewed.
	StatusSubscription = "subscription"
	StatusRemoved      = "removed"
)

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

// post sends JSON and reads at most 4 KiB of JSON back. An answer that isn't 2xx
// becomes an *apiError.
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

// HTTPStatus is the status the server answered with, or 0 if err isn't an answer
// from the server (the request never got there).
func HTTPStatus(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status
	}
	return 0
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

	// This opens in the person's browser, so it has to be a web address.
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

// Wait polls until the person decides, the code runs out, or ctx ends. It rides
// out a flaky connection and gives up after a long run of failures.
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
			switch status := HTTPStatus(err); {
			case status == http.StatusTooManyRequests:
				interval += slowDown
				continue
			case status >= 400 && status < 500:
				return LinkResult{}, err // sending it again won't change the answer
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

// Check asks whether the bridge still works, and what it is called now.
func (l *Linker) Check(ctx context.Context, bridgeID string) (Standing, error) {
	var out Standing
	if err := l.post(ctx, "/v1/bridge/link/check", map[string]string{"bridge_id": bridgeID}, &out); err != nil {
		return Standing{}, err
	}
	switch out.Status {
	case StatusActive, StatusSubscription, StatusRemoved:
		return out, nil
	}
	return Standing{}, fmt.Errorf("unexpected answer %q from ScoreScrape", out.Status)
}
