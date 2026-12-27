package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const goodBridge = "B0000000-0000-0000-0000-000000000001"

// fakeAPI answers the two link routes from a script of poll answers.
type fakeAPI struct {
	mu        sync.Mutex
	startBody map[string]string
	polled    []string // device codes seen, in order
	polls     []func(w http.ResponseWriter)
	startJSON string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	var body map[string]string
	json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/v1/bridge/link":
		f.startBody = body
		w.Write([]byte(f.startJSON))
	case "/v1/bridge/link/poll":
		f.polled = append(f.polled, body["device_code"])
		if len(f.polls) == 0 {
			w.Write([]byte(`{"status":"pending"}`))
			return
		}
		next := f.polls[0]
		f.polls = f.polls[1:]
		next(w)
	default:
		http.NotFound(w, r)
	}
}

func say(body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.Write([]byte(body)) }
}
func status(code int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code); w.Write([]byte(body)) }
}

const okStart = `{"device_code":"secret-device-code-0123456789","user_code":"ABCD-EFGH","verification_url":"https://scorescrape.io/link?code=ABCD-EFGH","expires_in":600,"interval":3}`

// linkerFor returns a Linker whose waits are recorded, not slept.
func linkerFor(t *testing.T, api *fakeAPI) (*Linker, *[]time.Duration) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	var waits []time.Duration
	l := NewLinker()
	l.Base = srv.URL
	l.sleep = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }
	return l, &waits
}

func TestStartLink(t *testing.T) {
	api := &fakeAPI{startJSON: okStart}
	l, _ := linkerFor(t, api)
	code, err := l.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if code.UserCode != "ABCD-EFGH" || code.URL != "https://scorescrape.io/link?code=ABCD-EFGH" {
		t.Errorf("code = %+v", code)
	}
	if d := time.Until(code.ExpiresAt); d < 590*time.Second || d > 600*time.Second {
		t.Errorf("expires in %v", d)
	}
	// the app says what it is and nothing else
	if len(api.startBody) != 2 || api.startBody["app"] == "" || api.startBody["version"] != GetVersion() {
		t.Errorf("start sent %v", api.startBody)
	}
}

func TestStartLinkRefusesAnUnusableAnswer(t *testing.T) {
	bad := map[string]string{
		"file url":     `{"device_code":"x","user_code":"ABCD-EFGH","verification_url":"file:///etc/passwd","expires_in":600,"interval":3}`,
		"javascript":   `{"device_code":"x","user_code":"ABCD-EFGH","verification_url":"javascript:alert(1)","expires_in":600,"interval":3}`,
		"no host":      `{"device_code":"x","user_code":"ABCD-EFGH","verification_url":"https://","expires_in":600,"interval":3}`,
		"no device":    `{"user_code":"ABCD-EFGH","verification_url":"https://scorescrape.io/link","expires_in":600,"interval":3}`,
		"no user code": `{"device_code":"x","verification_url":"https://scorescrape.io/link","expires_in":600,"interval":3}`,
		// these have a host, so only the scheme check stops them
		"ftp":          `{"device_code":"x","user_code":"ABCD-EFGH","verification_url":"ftp://scorescrape.io/link","expires_in":600,"interval":3}`,
		"smb share":    `{"device_code":"x","user_code":"ABCD-EFGH","verification_url":"smb://evil.example/share","expires_in":600,"interval":3}`,
		"file w/ host": `{"device_code":"x","user_code":"ABCD-EFGH","verification_url":"file://evil.example/etc/passwd","expires_in":600,"interval":3}`,
		"not json":     `<html>`,
		"empty object": `{}`,
	}
	for name, body := range bad {
		l, _ := linkerFor(t, &fakeAPI{startJSON: body})
		if code, err := l.Start(context.Background()); err == nil {
			t.Errorf("%s: accepted %+v", name, code)
		}
	}
}

func TestStartLinkReportsTheServersReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		w.Write([]byte(`{"error":"Too many link requests; try again in a minute"}`))
	}))
	defer srv.Close()
	l := NewLinker()
	l.Base = srv.URL
	_, err := l.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "try again in a minute") {
		t.Errorf("err = %v", err)
	}
}

func TestWaitReturnsTheApprovedBridge(t *testing.T) {
	api := &fakeAPI{startJSON: okStart, polls: []func(http.ResponseWriter){
		say(`{"status":"pending"}`),
		say(`{"status":"pending"}`),
		say(`{"status":"approved","bridge_id":"` + goodBridge + `","bridge_name":"Court A"}`),
	}}
	l, waits := linkerFor(t, api)
	code, _ := l.Start(context.Background())
	got, err := l.Wait(context.Background(), code)
	if err != nil {
		t.Fatal(err)
	}
	if got.BridgeID != strings.ToLower(goodBridge) || got.BridgeName != "Court A" {
		t.Errorf("got %+v", got)
	}
	if len(api.polled) != 3 || api.polled[0] != "secret-device-code-0123456789" {
		t.Errorf("polled %v", api.polled)
	}
	for _, d := range *waits {
		if d != 3*time.Second {
			t.Errorf("waited %v between polls, want the server's 3s", d)
		}
	}
}

func TestWaitEndings(t *testing.T) {
	tests := []struct {
		name   string
		answer string
		want   error
	}{
		{"declined", `{"status":"denied"}`, ErrLinkDeclined},
		{"expired", `{"status":"expired"}`, ErrLinkExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, _ := linkerFor(t, &fakeAPI{startJSON: okStart, polls: []func(http.ResponseWriter){say(tt.answer)}})
			code, _ := l.Start(context.Background())
			if _, err := l.Wait(context.Background(), code); err != tt.want {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestWaitRefusesAnUnusableBridge(t *testing.T) {
	for _, id := range []string{"", "not-a-uuid", "../../etc/passwd", goodBridge + "x"} {
		api := &fakeAPI{startJSON: okStart, polls: []func(http.ResponseWriter){say(`{"status":"approved","bridge_id":"` + id + `"}`)}}
		l, _ := linkerFor(t, api)
		code, _ := l.Start(context.Background())
		if got, err := l.Wait(context.Background(), code); err == nil {
			t.Errorf("accepted bridge id %q: %+v", id, got)
		}
	}
}

func TestWaitSurvivesAFlakyNetwork(t *testing.T) {
	api := &fakeAPI{startJSON: okStart, polls: []func(http.ResponseWriter){
		status(503, `{"error":"Linking is unavailable right now; try again shortly"}`),
		status(502, `bad gateway`),
		say(`{"status":"approved","bridge_id":"` + goodBridge + `","bridge_name":"Court A"}`),
	}}
	l, _ := linkerFor(t, api)
	code, _ := l.Start(context.Background())
	if _, err := l.Wait(context.Background(), code); err != nil {
		t.Errorf("a brief outage ended the link: %v", err)
	}
}

// Outages that never last long enough to give up, however often they happen, must not add up.
func TestWaitCountsOnlyUnbrokenFailures(t *testing.T) {
	var polls []func(http.ResponseWriter)
	for round := 0; round < 3; round++ {
		for i := 0; i < maxPollFailures-1; i++ {
			polls = append(polls, status(503, `{}`))
		}
		polls = append(polls, say(`{"status":"pending"}`))
	}
	polls = append(polls, say(`{"status":"approved","bridge_id":"`+goodBridge+`","bridge_name":"Court A"}`))
	l, _ := linkerFor(t, &fakeAPI{startJSON: okStart, polls: polls})
	code, _ := l.Start(context.Background())
	if _, err := l.Wait(context.Background(), code); err != nil {
		t.Errorf("failures that were each followed by a good answer ended the link: %v", err)
	}
}

func TestWaitGivesUpAfterALongOutage(t *testing.T) {
	var polls []func(http.ResponseWriter)
	for i := 0; i < maxPollFailures+5; i++ {
		polls = append(polls, status(503, `{}`))
	}
	api := &fakeAPI{startJSON: okStart, polls: polls}
	l, _ := linkerFor(t, api)
	code, _ := l.Start(context.Background())
	if _, err := l.Wait(context.Background(), code); err == nil || len(api.polled) != maxPollFailures {
		t.Errorf("err = %v after %d polls, want a failure after %d", err, len(api.polled), maxPollFailures)
	}
}

func TestWaitSlowsDownWhenAsked(t *testing.T) {
	api := &fakeAPI{startJSON: okStart, polls: []func(http.ResponseWriter){
		status(429, `{"error":"Rate limit exceeded"}`),
		status(429, `{"error":"Rate limit exceeded"}`),
		say(`{"status":"denied"}`),
	}}
	l, waits := linkerFor(t, api)
	code, _ := l.Start(context.Background())
	l.Wait(context.Background(), code)
	want := []time.Duration{3 * time.Second, 8 * time.Second, 13 * time.Second}
	if len(*waits) != 3 || (*waits)[0] != want[0] || (*waits)[1] != want[1] || (*waits)[2] != want[2] {
		t.Errorf("waits = %v, want %v", *waits, want)
	}
}

func TestWaitStopsOnARejectedRequest(t *testing.T) {
	api := &fakeAPI{startJSON: okStart, polls: []func(http.ResponseWriter){status(400, `{"error":"device_code is required"}`)}}
	l, _ := linkerFor(t, api)
	code, _ := l.Start(context.Background())
	if _, err := l.Wait(context.Background(), code); err == nil || len(api.polled) != 1 {
		t.Errorf("err = %v after %d polls", err, len(api.polled))
	}
}

func TestWaitStopsWhenTheCodeRunsOutEvenIfTheServerIsSlowToSayso(t *testing.T) {
	l, _ := linkerFor(t, &fakeAPI{startJSON: okStart})
	code, _ := l.Start(context.Background())
	late := time.Now().Add(11 * time.Minute)
	l.now = func() time.Time { return late }
	if _, err := l.Wait(context.Background(), code); err != ErrLinkExpired {
		t.Errorf("err = %v", err)
	}
}

func TestWaitCanBeCancelled(t *testing.T) {
	api := &fakeAPI{startJSON: okStart}
	l, _ := linkerFor(t, api)
	code, _ := l.Start(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Wait(ctx, code); err != context.Canceled {
		t.Errorf("err = %v", err)
	}
	if len(api.polled) != 0 {
		t.Error("polled after being cancelled")
	}
}

func TestAPIBase(t *testing.T) {
	t.Setenv("BRIDGE_API_URL", "")
	if APIBase() != DefaultAPIBase {
		t.Errorf("APIBase() = %q", APIBase())
	}
	t.Setenv("BRIDGE_API_URL", "https://dev-api.example.test/")
	if APIBase() != "https://dev-api.example.test" {
		t.Errorf("APIBase() = %q", APIBase())
	}
}
