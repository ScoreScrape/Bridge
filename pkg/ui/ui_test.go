package ui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bridge/pkg/bridge"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
)

const (
	courtA = "b0000000-0000-0000-0000-000000000001"
	courtB = "b0000000-0000-0000-0000-000000000002"
)

// appWith builds the window on a headless Fyne app with these saved settings.
func appWith(t *testing.T, saved map[string]string) *App {
	t.Helper()
	fa := test.NewApp()
	for k, v := range saved {
		fa.Preferences().SetString(k, v)
	}
	t.Cleanup(func() { test.NewApp() }) // a fresh app, so settings never carry between tests
	return newApp(fa)
}

func TestBridgeSectionShowsWhatTheAppIsLinkedTo(t *testing.T) {
	tests := []struct {
		name        string
		saved       map[string]string
		wantLabel   string
		wantButton  string
		wantPrimary bool
	}{
		{"new install", nil, "Not linked", "Link with ScoreScrape", true},
		{"linked", map[string]string{"bridge_id": courtA, "bridge_name": "Court A"}, "Linked to Court A", "Link a different bridge", false},
		// an app updated from a version that only took pasted IDs
		{"saved ID only", map[string]string{"bridge_id": courtA}, "Using Bridge ID b0000000…", "Link with ScoreScrape", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := appWith(t, tt.saved)
			if !strings.Contains(a.bridgeLabel.Text, tt.wantLabel) {
				t.Errorf("label = %q, want it to contain %q", a.bridgeLabel.Text, tt.wantLabel)
			}
			if a.linkBtn.Text != tt.wantButton {
				t.Errorf("button = %q, want %q", a.linkBtn.Text, tt.wantButton)
			}
			if primary := a.linkBtn.Importance == widget.HighImportance; primary != tt.wantPrimary {
				t.Errorf("button importance = %v", a.linkBtn.Importance)
			}
		})
	}
}

// The window is fixed in size and Fyne makes it at least as tall as its content, so extra
// content makes a taller window. The layout that shipped before linking needed 489 points
// (527 with a two-line error); linking must not make it taller.
func TestLayoutIsNoTallerThanItWasBeforeLinking(t *testing.T) {
	const before, beforeWithError = 489, 527
	states := map[string]struct {
		set  func(a *App)
		most float32
	}{
		"new install": {func(a *App) {}, before},
		"linked":      {func(a *App) { a.setBridge(courtA, "A Court With A Fairly Long Name") }, before},
		"saved ID":    {func(a *App) { a.setBridge(courtA, "") }, before},
		"long error":  {func(a *App) { a.setError("Cannot access serial port. Try closing other apps using this port.") }, beforeWithError},
		"link failed": {func(a *App) {
			a.setError("Couldn't reach ScoreScrape to link. Check your internet connection and try again.")
		}, beforeWithError},
	}
	for name, tt := range states {
		t.Run(name, func(t *testing.T) {
			a := appWith(t, nil)
			tt.set(a)
			if h := a.window.Content().MinSize().Height; h > tt.most {
				t.Errorf("content needs %.0f points of height, it used to need at most %.0f", h, tt.most)
			}
			if w := a.window.Content().MinSize().Width; w > 380 {
				t.Errorf("content needs %.0f points of width", w)
			}
		})
	}
}

func TestConnectingNeedsALinkedBridge(t *testing.T) {
	a := appWith(t, nil)
	a.connect("", "/dev/ttyUSB0")
	if !strings.Contains(a.errorLabel.Text, "Link this app to a bridge first") {
		t.Errorf("error = %q", a.errorLabel.Text)
	}
}

func TestRelinkingIsOffWhileConnected(t *testing.T) {
	a := appWith(t, map[string]string{"bridge_id": courtA, "bridge_name": "Court A"})
	if a.linkBtn.Disabled() {
		t.Fatal("link button is off while disconnected")
	}
	a.setState(connected)
	if !a.linkBtn.Disabled() {
		t.Error("link button stays on while connected")
	}
	a.setState(disconnected)
	if a.linkBtn.Disabled() {
		t.Error("link button stays off after disconnecting")
	}
}

func TestTypedIDs(t *testing.T) {
	a := appWith(t, map[string]string{"bridge_id": courtA, "bridge_name": "Court A"})

	a.applyTypedID("not an id")
	if id, _ := a.linkedBridge(); id != courtA || !strings.Contains(a.errorLabel.Text, "doesn't look like a Bridge ID") {
		t.Errorf("a bad ID was accepted: %q, error %q", id, a.errorLabel.Text)
	}

	a.applyTypedID("  " + strings.ToUpper(courtB) + " \n")
	if id, name := a.linkedBridge(); id != courtB || name != "" {
		t.Errorf("typed ID: %q / %q", id, name)
	}
	if got := a.fyne.Preferences().String("bridge_id"); got != courtB {
		t.Errorf("saved ID = %q", got)
	}
	if got := a.fyne.Preferences().String("bridge_name"); got != "" {
		t.Errorf("the old bridge's name was kept: %q", got)
	}

	a.applyTypedID("")
	if id, _ := a.linkedBridge(); id != "" || !strings.Contains(a.bridgeLabel.Text, "Not linked") || a.fyne.Preferences().String("bridge_id") != "" {
		t.Errorf("clearing did not unlink: %q", id)
	}

	// the same ID typed again changes nothing, including the name that linking gave it
	a.setBridge(courtA, "Court A")
	a.applyTypedID(courtA)
	if _, name := a.linkedBridge(); name != "Court A" {
		t.Errorf("retyping the same ID dropped its name: %q", name)
	}

	a.setState(connected)
	a.applyTypedID(courtB)
	if id, _ := a.linkedBridge(); id != courtA {
		t.Error("the bridge changed while connected")
	}
}

func TestDiagnosticsAreOnUnlessTurnedOff(t *testing.T) {
	a := appWith(t, nil)
	if !a.diagnostics() {
		t.Error("diagnostics start off")
	}
	if !a.newBridge(courtA).VitalsEnabled() {
		t.Error("a new connection does not report by default")
	}
	a.fyne.Preferences().SetBool("diagnostics", false)
	if a.diagnostics() {
		t.Error("diagnostics stay on after being turned off")
	}
	if a.newBridge(courtA).VitalsEnabled() {
		t.Error("a new connection reports after the person turned diagnostics off")
	}
}

// linkAPI is a stand-in for the ScoreScrape API: it approves on the second poll
// (or says `final` on it).
func linkAPI(t *testing.T, final string) (srv *httptest.Server, starts *atomic.Int32) {
	t.Helper()
	var polls atomic.Int32
	starts = new(atomic.Int32)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/bridge/link":
			starts.Add(1)
			fmt.Fprint(w, `{"device_code":"secret-device-code-0123456789","user_code":"ABCD-EFGH","verification_url":"https://scorescrape.io/link?code=ABCD-EFGH","expires_in":600,"interval":1}`)
		case "/v1/bridge/link/poll":
			if polls.Add(1) < 2 {
				fmt.Fprint(w, `{"status":"pending"}`)
				return
			}
			fmt.Fprint(w, final)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, starts
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitIdle waits for a started link to finish. Everything the link did to the
// window happened before it returns, so the window can be read afterwards.
func waitIdle(t *testing.T, a *App) {
	t.Helper()
	waitUntil(t, "the link to finish", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.linkCancel == nil })
}

func TestLinkingFromTheBrowser(t *testing.T) {
	srv, starts := linkAPI(t, `{"status":"approved","bridge_id":"`+courtB+`","bridge_name":"Court B"}`)
	a := appWith(t, map[string]string{"bridge_id": courtA, "bridge_name": "Court A"})
	a.linker.Base = srv.URL

	a.startLink()
	// a second click while one is in progress must not start another
	a.startLink()

	waitIdle(t, a)
	if n := starts.Load(); n != 1 {
		t.Errorf("%d links were started by two clicks, want 1", n)
	}
	if id, name := a.linkedBridge(); id != courtB || name != "Court B" || !strings.Contains(a.bridgeLabel.Text, "Linked to Court B") {
		t.Errorf("linked to %q / %q, label %q", id, name, a.bridgeLabel.Text)
	}
	if a.fyne.Preferences().String("bridge_id") != courtB || a.fyne.Preferences().String("bridge_name") != "Court B" {
		t.Error("the new link was not saved")
	}
}

func TestDeclinedLinkKeepsTheCurrentBridge(t *testing.T) {
	srv, _ := linkAPI(t, `{"status":"denied"}`)
	a := appWith(t, map[string]string{"bridge_id": courtA, "bridge_name": "Court A"})
	a.linker.Base = srv.URL

	a.startLink()
	waitIdle(t, a)
	if !strings.Contains(a.errorLabel.Text, "declined") {
		t.Errorf("error = %q", a.errorLabel.Text)
	}
	if id, name := a.linkedBridge(); id != courtA || name != "Court A" {
		t.Errorf("a declined link changed the bridge to %q / %q", id, name)
	}
}

func TestUnreachableServerSaysSo(t *testing.T) {
	a := appWith(t, nil)
	a.linker.Base = "http://127.0.0.1:1" // nothing listens here
	a.startLink()
	waitIdle(t, a)
	if !strings.Contains(a.errorLabel.Text, "Couldn't reach ScoreScrape") || strings.Contains(a.errorLabel.Text, "127.0.0.1") {
		t.Errorf("error = %q", a.errorLabel.Text)
	}
}

func TestLinkMessages(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{bridge.ErrLinkDeclined, "declined"},
		{bridge.ErrLinkExpired, "expired"},
		{fmt.Errorf("Too many link requests; try again in a minute"), "try again in a minute"},
		{fmt.Errorf("dial tcp 10.1.2.3:443: connect: connection refused"), "Couldn't reach ScoreScrape"},
	}
	for _, tt := range tests {
		if got := linkMessage(tt.err); !strings.Contains(got, tt.want) || strings.Contains(got, "10.1.2.3") {
			t.Errorf("linkMessage(%v) = %q", tt.err, got)
		}
	}
}

var _ fyne.App = test.NewApp() // the tests rely on the headless driver
