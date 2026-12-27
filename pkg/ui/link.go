package ui

import (
	"bridge/pkg/bridge"
	"context"
	"errors"
	"image/color"
	"net/url"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// diagnostics reports whether the app may send its health report. It is on
// unless the person turned it off in Settings.
func (a *App) diagnostics() bool {
	return a.fyne.Preferences().BoolWithFallback("diagnostics", true)
}

// newBridge makes the connection for id, reporting on the app's health unless
// the person turned that off.
func (a *App) newBridge(id string) *bridge.Bridge {
	b := bridge.New(id)
	b.SetVitalsEnabled(a.diagnostics())
	return b
}

// setBridge records which bridge this app reports as.
func (a *App) setBridge(id, name string) {
	a.mu.Lock()
	a.bridgeID, a.bridgeName = id, name
	a.mu.Unlock()
	p := a.fyne.Preferences()
	p.SetString("bridge_id", id)
	p.SetString("bridge_name", name)
	a.refreshBridge()
}

// linkedBridge is the bridge to report as, which a link finishing on its own
// goroutine can change while the window is reading it.
func (a *App) linkedBridge() (id, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bridgeID, a.bridgeName
}

func (a *App) running() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state == connected || a.state == connecting || a.state == reconnecting
}

// refreshBridge shows which bridge the app is linked to. Relinking is off while
// connected, because the bridge is the connection's identity.
func (a *App) refreshBridge() {
	id, name := a.linkedBridge()
	switch {
	case id == "":
		a.bridgeLabel.SetText("Not linked to a bridge yet.")
		a.linkBtn.SetText("Link with ScoreScrape")
		a.linkBtn.Importance = widget.HighImportance
	case name != "":
		a.bridgeLabel.SetText("Linked to " + name)
		a.linkBtn.SetText("Link a different bridge")
		a.linkBtn.Importance = widget.MediumImportance
	default:
		a.bridgeLabel.SetText("Using Bridge ID " + shortID(id))
		a.linkBtn.SetText("Link with ScoreScrape")
		a.linkBtn.Importance = widget.MediumImportance
	}
	if a.running() {
		a.linkBtn.Disable()
	} else {
		a.linkBtn.Enable()
	}
	a.linkBtn.Refresh()
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8] + "…"
	}
	return id
}

// startLink opens the browser to sign in and choose a bridge, and shows the
// code to check there while it waits.
func (a *App) startLink() {
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	if a.linkCancel != nil { // a link is already in progress
		a.mu.Unlock()
		cancel()
		return
	}
	a.linkCancel = cancel
	a.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			a.mu.Lock()
			a.linkCancel = nil
			a.mu.Unlock()
		}()
		a.runLink(ctx, cancel)
	}()
}

func (a *App) runLink(ctx context.Context, cancel context.CancelFunc) {
	a.clearError()
	code, err := a.linker.Start(ctx)
	if err != nil {
		a.setError(linkMessage(err))
		return
	}

	d := a.linkDialog(code, cancel)
	d.Show()
	defer d.Hide()
	openBrowser(a.fyne, code.URL)

	res, err := a.linker.Wait(ctx, code)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			a.setError(linkMessage(err))
		}
		return
	}
	a.setBridge(res.BridgeID, res.BridgeName)
}

func openBrowser(app fyne.App, address string) {
	if u, err := url.Parse(address); err == nil {
		app.OpenURL(u)
	}
}

// linkDialog is what the person sees while the browser is open.
func (a *App) linkDialog(code *bridge.LinkCode, cancel context.CancelFunc) dialog.Dialog {
	shown := canvas.NewText(code.UserCode, color.White)
	shown.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}
	shown.TextSize = 30
	shown.Alignment = fyne.TextAlignCenter

	intro := widget.NewLabel("Sign in on the page that just opened and choose a bridge. Make sure it shows this code:")
	intro.Wrapping = fyne.TextWrapWord

	var d dialog.Dialog
	again := widget.NewButton("Open the page again", func() { openBrowser(a.fyne, code.URL) })
	stop := widget.NewButton("Cancel", func() { cancel(); d.Hide() })

	d = dialog.NewCustomWithoutButtons("Link with ScoreScrape", container.NewVBox(
		intro,
		container.NewPadded(shown),
		widget.NewProgressBarInfinite(),
		widget.NewLabel("Waiting for you to approve…"),
		container.NewGridWithColumns(2, again, stop),
	), a.window)
	d.Resize(fyne.NewSize(340, 0))
	return d
}

// linkMessage is what to tell the person about a link that did not finish.
func linkMessage(err error) string {
	switch {
	case errors.Is(err, bridge.ErrLinkDeclined):
		return "The link was declined in the browser."
	case errors.Is(err, bridge.ErrLinkExpired):
		return "The link code expired. Try linking again."
	}
	// The server's own words, for the cases where it says what to do ("try again in a minute").
	if msg := err.Error(); strings.Contains(msg, "try again") {
		return msg
	}
	return "Couldn't reach ScoreScrape to link. Check your internet connection and try again."
}

// showSettings holds what most people never need: typing a Bridge ID by hand,
// and whether the app reports on its own health.
func (a *App) showSettings() {
	current, _ := a.linkedBridge()
	id := widget.NewEntry()
	id.PlaceHolder = "Paste Bridge ID"
	id.SetText(current)
	if a.running() {
		id.Disable()
	}

	diag := widget.NewCheck("Share app diagnostics", func(on bool) {
		a.fyne.Preferences().SetBool("diagnostics", on)
		if a.bridge != nil {
			a.bridge.SetVitalsEnabled(on)
		}
	})
	diag.SetChecked(a.diagnostics())

	wrap := func(text string) *widget.Label {
		l := widget.NewLabel(text)
		l.Wrapping = fyne.TextWrapWord
		return l
	}
	bold := fyne.TextStyle{Bold: true}

	d := dialog.NewCustom("Settings", "Done", container.NewVBox(
		widget.NewLabelWithStyle("BRIDGE ID", fyne.TextAlignLeading, bold),
		wrap("Linking is easier. Type an ID here only if you were given one. Clear it to unlink this app."),
		id,
		widget.NewSeparator(),
		widget.NewLabelWithStyle("DIAGNOSTICS", fyne.TextAlignLeading, bold),
		diag,
		wrap("Lets the Device page in your dashboard show this app's version, memory use and connection health. Nothing about your computer or other programs is sent."),
	), a.window)
	d.SetOnClosed(func() { a.applyTypedID(id.Text) })
	d.Resize(fyne.NewSize(340, 0))
	d.Show()
}

// applyTypedID takes what was typed in Settings: a different ID, or nothing to unlink.
func (a *App) applyTypedID(typed string) {
	if a.running() {
		return
	}
	next := strings.TrimSpace(typed)
	current, _ := a.linkedBridge()
	switch {
	case next == current:
	case next == "":
		a.setBridge("", "")
	case !bridge.IsBridgeID(next):
		a.setError("That doesn't look like a Bridge ID.")
	default:
		a.setBridge(strings.ToLower(next), "")
	}
}
