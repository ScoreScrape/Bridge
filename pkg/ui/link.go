package ui

import (
	"bridge/pkg/bridge"
	"context"
	"errors"
	"image/color"
	"net/http"
	"net/url"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

func (a *App) diagnostics() bool {
	return a.fyne.Preferences().BoolWithFallback("diagnostics", true)
}

func (a *App) newBridge(id string) *bridge.Bridge {
	b := bridge.New(id)
	b.SetVitalsEnabled(a.diagnostics())
	return b
}

func (a *App) setBridge(id, name string) {
	a.mu.Lock()
	a.bridgeID, a.bridgeName = id, name
	a.mu.Unlock()
	p := a.fyne.Preferences()
	p.SetString("bridge_id", id)
	p.SetString("bridge_name", name)
	a.refreshBridge()
}

// linkedBridge is read from the window and written by the sign-in goroutine.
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

// refreshBridge shows who is signed in. Signing out is off while connected,
// because the bridge is the connection's identity.
func (a *App) refreshBridge() {
	id, name := a.linkedBridge()
	switch {
	case id == "":
		a.bridgeLabel.SetText("Not signed in")
		a.linkBtn.SetText("Sign in")
		a.linkBtn.Importance = widget.HighImportance
	case name != "":
		a.bridgeLabel.SetText(name)
		a.linkBtn.SetText("Sign out")
		a.linkBtn.Importance = widget.MediumImportance
	default:
		a.bridgeLabel.SetText("Your bridge")
		a.linkBtn.SetText("Sign out")
		a.linkBtn.Importance = widget.MediumImportance
	}
	if id != "" && a.running() {
		a.linkBtn.Disable()
	} else {
		a.linkBtn.Enable()
	}
	a.linkBtn.Refresh()
}

func (a *App) toggleSignIn() {
	if id, _ := a.linkedBridge(); id != "" {
		a.setBridge("", "")
		a.clearError()
		return
	}
	a.startLink()
}

// startLink opens the browser and shows the code to check there while it waits.
func (a *App) startLink() {
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	if a.linkCancel != nil {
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

func (a *App) linkDialog(code *bridge.LinkCode, cancel context.CancelFunc) dialog.Dialog {
	shown := canvas.NewText(code.UserCode, color.White)
	shown.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}
	shown.TextSize = 30
	shown.Alignment = fyne.TextAlignCenter

	intro := widget.NewLabel("Finish in your browser. Check that it shows this code:")
	intro.Wrapping = fyne.TextWrapWord

	var d dialog.Dialog
	again := widget.NewButton("Open again", func() { openBrowser(a.fyne, code.URL) })
	stop := widget.NewButton("Cancel", func() { cancel(); d.Hide() })

	d = dialog.NewCustomWithoutButtons("Sign in", container.NewVBox(
		intro,
		container.NewPadded(shown),
		widget.NewProgressBarInfinite(),
		widget.NewLabel("Waiting for the browser…"),
		container.NewGridWithColumns(2, again, stop),
	), a.window)
	d.Resize(fyne.NewSize(340, 0))
	return d
}

func linkMessage(err error) string {
	switch {
	case errors.Is(err, bridge.ErrLinkDeclined):
		return "Sign in was declined in the browser."
	case errors.Is(err, bridge.ErrLinkExpired):
		return "That code expired. Try again."
	}
	switch bridge.HTTPStatus(err) {
	case 0:
		return "Can't reach ScoreScrape. Check your internet connection."
	case http.StatusTooManyRequests:
		return "Too many tries. Wait a minute and try again."
	}
	return "Sign in isn't available right now. Try again later."
}

// verifyLink asks ScoreScrape whether the bridge still works, and says so if it
// doesn't. It says nothing when it can't ask, since being offline proves nothing.
func (a *App) verifyLink() {
	id, name := a.linkedBridge()
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	got, err := a.linker.Check(ctx, id)
	if err != nil {
		return
	}
	if now, _ := a.linkedBridge(); now != id {
		return // signed out, or in as another bridge, while we asked
	}

	switch got.Status {
	case bridge.StatusActive:
		if got.Name != "" && got.Name != name {
			a.setBridge(id, got.Name)
		}
	case bridge.StatusSubscription:
		a.stop()
		a.setError("Your subscription ended, so this bridge is paused. Renew it at scorescrape.io.")
	case bridge.StatusRemoved:
		a.stop()
		a.setBridge("", "")
		a.setError("This bridge was removed from your account. Sign in to choose another.")
	}
}

func (a *App) stop() {
	if a.running() {
		a.disconnect()
	}
}

func (a *App) showSettings() {
	diag := widget.NewCheck("Share app diagnostics", func(on bool) {
		a.fyne.Preferences().SetBool("diagnostics", on)
		if a.bridge != nil {
			a.bridge.SetVitalsEnabled(on)
		}
	})
	diag.SetChecked(a.diagnostics())

	note := widget.NewLabel("Lets the Device page in your dashboard show this app's version, memory use and connection health. Nothing about your computer or other programs is sent.")
	note.Wrapping = fyne.TextWrapWord

	d := dialog.NewCustom("Settings", "Done", container.NewVBox(diag, note), a.window)
	d.Resize(fyne.NewSize(340, 0))
	d.Show()
}
