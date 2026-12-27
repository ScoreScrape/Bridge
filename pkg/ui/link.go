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

// refreshBridge shows the bridge controls when signed in, and the sign in screen
// over the whole window when not, since nothing works until you are.
func (a *App) refreshBridge() {
	id, name := a.linkedBridge()
	if id == "" {
		a.mainView.Hide()
		a.signInView.Show()
		return
	}
	if name == "" {
		name = "Your bridge"
	}
	a.nameLabel.SetText(name)
	a.signInView.Hide()
	a.mainView.Show()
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

	intro := widget.NewLabel("Check that your browser shows this code:")
	intro.Wrapping = fyne.TextWrapWord

	var d dialog.Dialog
	again := widget.NewButton("Open again", func() { openBrowser(a.fyne, code.URL) })
	stop := widget.NewButton("Cancel", func() { cancel(); d.Hide() })

	d = dialog.NewCustomWithoutButtons("Sign in", container.NewVBox(
		intro,
		container.NewPadded(shown),
		widget.NewProgressBarInfinite(),
		container.NewGridWithColumns(2, again, stop),
	), a.window)
	d.Resize(fyne.NewSize(340, 0))
	return d
}

func linkMessage(err error) string {
	switch {
	case errors.Is(err, bridge.ErrLinkDeclined):
		return "You declined the sign in."
	case errors.Is(err, bridge.ErrLinkExpired):
		return "That code expired. Try again."
	}
	switch bridge.HTTPStatus(err) {
	case 0:
		return "Can't reach ScoreScrape. Check your internet."
	case http.StatusTooManyRequests:
		return "Too many tries. Wait a minute."
	}
	return "Sign in isn't working right now. Try again later."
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
		a.setError("Your subscription ended. Renew it at scorescrape.io.")
	case bridge.StatusRemoved:
		a.stop()
		a.setBridge("", "")
		a.setError("This bridge was deleted. Sign in to pick another.")
	}
}

func (a *App) stop() {
	if a.running() {
		a.disconnect()
	}
}

func (a *App) showSettings() {
	diag := widget.NewCheck("Send diagnostics", func(on bool) {
		a.fyne.Preferences().SetBool("diagnostics", on)
		if a.bridge != nil {
			a.bridge.SetVitalsEnabled(on)
		}
	})
	diag.SetChecked(a.diagnostics())

	note := widget.NewLabel("Shows this app's version, memory use and connection status on your dashboard. Nothing else about your computer is sent.")
	note.Wrapping = fyne.TextWrapWord

	items := []fyne.CanvasObject{diag, note}

	var d dialog.Dialog
	if id, name := a.linkedBridge(); id != "" {
		if name == "" {
			name = "Your bridge"
		}
		who := widget.NewLabel(name)
		who.Truncation = fyne.TextTruncateEllipsis
		out := widget.NewButton("Sign out", func() {
			a.setBridge("", "")
			a.clearError()
			d.Hide()
		})
		items = append(items, widget.NewSeparator(), container.NewBorder(nil, nil, nil, out, who))
		if a.running() {
			out.Disable()
			hint := widget.NewLabel("Stop the bridge to sign out.")
			hint.Importance = widget.LowImportance
			items = append(items, hint)
		}
	}

	d = dialog.NewCustom("Settings", "Done", container.NewVBox(items...), a.window)
	d.Resize(fyne.NewSize(340, 0))
	d.Show()
}
