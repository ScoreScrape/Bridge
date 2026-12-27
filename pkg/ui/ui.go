package ui

import (
	"bridge/pkg/bridge"
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"image/color"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

//go:embed Icon.png
var iconBytes []byte

//go:embed DarkLogo.png
var logoBytes []byte

var (
	gray   = color.RGBA{100, 100, 100, 255}
	green  = color.RGBA{34, 197, 94, 255}
	red    = color.RGBA{239, 68, 68, 255}
	purple = color.RGBA{103, 103, 228, 255}
)

type state int

const (
	disconnected state = iota
	connecting
	connected
	errored
	reconnecting
)

var stateColors = map[state]color.Color{
	disconnected: gray,
	connecting:   purple,
	connected:    green,
	errored:      red,
	reconnecting: color.RGBA{251, 191, 36, 255}, // amber/orange
}

var stateLabels = map[state]string{
	disconnected: "DISCONNECTED",
	connecting:   "CONNECTING",
	connected:    "CONNECTED",
	errored:      "ERROR",
	reconnecting: "RECONNECTING",
}

type App struct {
	fyne   fyne.App
	window fyne.Window
	bridge *bridge.Bridge

	portSelect *widget.Select
	nameLabel  *widget.Label
	signInBtn  *widget.Button
	signInErr  *widget.Label
	mainView   fyne.CanvasObject // the bridge controls, shown when signed in
	signInView fyne.CanvasObject // takes over the whole window when signed out
	connectBtn *widget.Button
	statusDot  *canvas.Circle
	statusText *canvas.Text
	rxDot      *canvas.Circle
	errorLabel *widget.Label

	// The bridge this app reports as.
	bridgeID   string
	bridgeName string
	linker     *bridge.Linker
	linkCancel context.CancelFunc

	mu                sync.Mutex
	state             state
	busy              bool
	rxTimer           *time.Timer
	reconnectAttempts int
}

func NewApp() *App {
	a := app.NewWithID("io.scorescrape.bridge")
	a.Settings().SetTheme(&darkTheme{})

	w := a.NewWindow("ScoreScrape Bridge")
	w.Resize(fyne.NewSize(380, 420))
	w.CenterOnScreen()
	w.SetFixedSize(true)

	if len(iconBytes) > 0 {
		icon := fyne.NewStaticResource("Icon.png", iconBytes)
		a.SetIcon(icon)
		w.SetIcon(icon)
	}

	ui := &App{fyne: a, window: w, linker: bridge.NewLinker()}
	ui.bridgeID = a.Preferences().String("bridge_id")
	ui.bridgeName = a.Preferences().String("bridge_name")
	ui.build()
	return ui
}

func (a *App) Run() {
	go a.verifyLink()
	a.refreshPorts()
	a.window.ShowAndRun()
}

func (a *App) build() {
	newLogo := func() fyne.CanvasObject {
		logo := canvas.NewImageFromReader(bytes.NewReader(logoBytes), "logo.png")
		logo.FillMode = canvas.ImageFillContain
		logo.SetMinSize(fyne.NewSize(180, 45))
		return container.NewPadded(logo)
	}

	a.statusDot = canvas.NewCircle(gray)
	a.statusDot.Resize(fyne.NewSize(10, 10))

	a.statusText = canvas.NewText("DISCONNECTED", gray)
	a.statusText.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}
	a.statusText.TextSize = 12

	a.rxDot = canvas.NewCircle(gray)
	a.rxDot.Resize(fyne.NewSize(8, 8))

	a.portSelect = widget.NewSelect(nil, nil)
	a.portSelect.PlaceHolder = "Select Serial Port..."

	refresh := widget.NewButtonWithIcon("", theme.ViewRefreshIcon(), func() { a.refreshPorts() })
	refresh.Importance = widget.MediumImportance

	a.nameLabel = widget.NewLabel("")
	a.nameLabel.Alignment = fyne.TextAlignCenter
	a.nameLabel.Importance = widget.LowImportance
	a.nameLabel.Truncation = fyne.TextTruncateEllipsis

	a.signInBtn = widget.NewButton("Sign in", a.startLink)
	a.signInBtn.Importance = widget.HighImportance

	a.signInErr = widget.NewLabel("")
	a.signInErr.Wrapping = fyne.TextWrapWord
	a.signInErr.Alignment = fyne.TextAlignCenter
	a.signInErr.TextStyle = fyne.TextStyle{Italic: true}

	a.connectBtn = widget.NewButton("Start Bridge", a.toggle)
	a.connectBtn.SetIcon(theme.LoginIcon())
	a.connectBtn.Importance = widget.HighImportance

	a.errorLabel = widget.NewLabel("")
	a.errorLabel.Wrapping = fyne.TextWrapWord
	a.errorLabel.TextStyle = fyne.TextStyle{Italic: true}

	// fixed height container so the error area always reserves space and
	// doesn't shift the layout when an error appears or disappears
	errorBox := container.NewStack(container.NewVBox(a.errorLabel))
	errorBox.Resize(fyne.NewSize(0, 40))

	statusRow := container.NewHBox(
		layout.NewSpacer(),
		container.NewPadded(a.statusDot),
		container.NewPadded(a.statusText),
		container.NewPadded(a.rxDot),
		container.NewPadded(widget.NewLabel("RX")),
		layout.NewSpacer(),
	)

	form := container.NewVBox(
		widget.NewLabelWithStyle("SERIAL PORT", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		container.NewBorder(nil, nil, nil, refresh, a.portSelect),
	)

	settings := widget.NewButtonWithIcon("", theme.SettingsIcon(), a.showSettings)
	settings.Importance = widget.LowImportance

	a.mainView = container.NewVBox(
		newLogo(),
		container.NewPadded(container.NewBorder(nil, nil, nil, settings, statusRow)),
		a.nameLabel,
		container.NewPadded(widget.NewSeparator()),
		container.NewPadded(widget.NewCard("Configuration", "", form)),
		container.NewPadded(errorBox),
		container.NewPadded(a.connectBtn),
		layout.NewSpacer(),
	)

	welcome := widget.NewLabel("Link this app to your ScoreScrape Bridge.")
	welcome.Alignment = fyne.TextAlignCenter
	welcome.Importance = widget.LowImportance

	a.signInView = container.NewBorder(
		newLogo(), container.NewPadded(a.signInErr), nil, nil,
		container.NewPadded(container.NewVBox(
			layout.NewSpacer(),
			widget.NewLabelWithStyle("Sign in to get started", fyne.TextAlignCenter, fyne.TextStyle{Bold: true}),
			welcome,
			a.signInBtn,
			layout.NewSpacer(),
		)),
	)

	a.window.SetContent(container.NewStack(a.mainView, a.signInView))
	a.refreshBridge()
}

func (a *App) refreshPorts() {
	go func() {
		ports, _ := bridge.GetAvailablePorts()
		a.portSelect.SetOptions(ports)
	}()
}

func (a *App) toggle() {
	a.mu.Lock()
	s := a.state
	busy := a.busy
	a.mu.Unlock()

	if s == connected || s == connecting || s == reconnecting {
		go a.disconnect()
		return
	}

	if busy {
		return
	}

	a.mu.Lock()
	a.busy = true
	a.mu.Unlock()

	id, _ := a.linkedBridge()
	go a.connect(id, a.portSelect.Selected)
}

func (a *App) connect(id, port string) {
	defer func() {
		a.mu.Lock()
		a.busy = false
		a.mu.Unlock()
	}()

	if id == "" {
		a.setError("Sign in first")
		return
	}
	if port == "" {
		a.setError("Please select a serial port")
		return
	}

	a.clearError()
	a.fyne.Preferences().SetString("serial_port", port)

	// Ensure any previous bridge is fully cleaned up
	a.cleanupBridge()

	a.bridge = a.newBridge(id)
	a.setState(connecting)

	a.bridge.SetConnectionLostHandler(func(err error) {
		// Don't auto-reconnect if another bridge with same ID is already connected
		if err != nil && contains(err.Error(), "EOF") {
			errMsg := a.formatConnectionError(err)
			a.cleanupBridge()
			a.setState(disconnected)
			a.setError(errMsg)
			return
		}

		// mqtt handles auto reconnecting
		// show reconnecting state in the gui
		a.setState(reconnecting)
		a.setError(a.formatConnectionError(err))
	})

	// When MQTT is actively trying to reconnect, keep the GUI updated
	a.bridge.SetMQTTReconnectingHandler(func(attempts int) {
		a.mu.Lock()
		s := a.state
		a.mu.Unlock()
		if s == reconnecting {
			a.setError(fmt.Sprintf("Reconnecting to MQTT (attempt %d)...", attempts))
		}
		// A bridge that was removed or paused never comes back by retrying.
		if attempts == 3 {
			go a.verifyLink()
		}
	})

	// When MQTT successfully reconnects, restore the GUI to connected state
	a.bridge.SetMQTTReconnectedHandler(func() {
		a.mu.Lock()
		a.reconnectAttempts = 0
		a.mu.Unlock()
		a.setState(connected)
		a.clearError()
	})

	if err := a.bridge.Connect(port, 9600); err != nil {
		errMsg := a.formatConnectionError(err)
		a.cleanupBridge()
		a.setState(disconnected)
		a.setError(errMsg)
		if unauthorized(err) {
			a.verifyLink()
		}

		a.mu.Lock()
		a.reconnectAttempts = 0
		a.mu.Unlock()
		return
	}

	a.mu.Lock()
	a.reconnectAttempts = 0
	a.mu.Unlock()

	a.setState(connected)

	err := a.bridge.Start(func(d []byte) { a.onRx() })

	a.mu.Lock()
	s := a.state
	a.mu.Unlock()

	if err != nil && s == connected {
		// Don't auto-reconnect if another bridge with same ID is already connected
		if contains(err.Error(), "EOF") {
			errMsg := a.formatConnectionError(err)
			a.cleanupBridge()
			a.setState(disconnected)
			a.setError(errMsg)
			return
		}

		// for other errors like serial read failures the bridge.Start loop
		// already exited, so we need to fully reconnect
		a.mu.Lock()
		a.reconnectAttempts++
		attempts := a.reconnectAttempts
		a.mu.Unlock()

		if attempts <= 2 {
			a.setState(reconnecting)
			a.setError(a.formatConnectionError(err))
			a.reconnect(id, port)
		} else {
			errMsg := a.formatConnectionError(err)
			a.cleanupBridge()
			a.setState(disconnected)
			a.setError(errMsg + " (reconnection failed after 2 attempts)")
		}
	}
}

func (a *App) cleanupBridge() {
	if a.bridge != nil {
		a.bridge.Disconnect()
		// Give the serial port time to fully close
		time.Sleep(100 * time.Millisecond)
		a.bridge = nil
	}
	a.resetRx()
}

func (a *App) disconnect() {
	a.cleanupBridge()
	a.setState(disconnected)
	a.clearError()
}

func (a *App) reconnect(id, port string) {
	a.mu.Lock()
	s := a.state
	a.mu.Unlock()

	if s != reconnecting {
		return
	}

	time.Sleep(2 * time.Second)

	a.mu.Lock()
	s = a.state
	a.mu.Unlock()

	if s == reconnecting {
		go a.connect(id, port)
	}
}

func (a *App) setState(s state) {
	a.mu.Lock()
	a.state = s
	a.mu.Unlock()

	c := stateColors[s]
	a.statusDot.FillColor = c
	a.statusText.Text = stateLabels[s]
	a.statusText.Color = c
	a.statusDot.Refresh()
	a.statusText.Refresh()

	if s == connected || s == connecting || s == reconnecting {
		a.connectBtn.SetText("Stop Bridge")
		a.connectBtn.SetIcon(theme.LogoutIcon())
		a.connectBtn.Importance = widget.LowImportance
	} else {
		a.connectBtn.SetText("Start Bridge")
		a.connectBtn.SetIcon(theme.LoginIcon())
		a.connectBtn.Importance = widget.HighImportance
	}
	a.connectBtn.Refresh()

	if s == connected {
		a.clearError()
	}
	a.refreshBridge()
}

// Errors show on whichever view is up: the main one, or the sign in screen.
func (a *App) setError(msg string) {
	a.errorLabel.SetText("⚠️  " + msg)
	a.signInErr.SetText("⚠️  " + msg)
}

func (a *App) clearError() {
	a.errorLabel.SetText("")
	a.signInErr.SetText("")
}

func (a *App) formatConnectionError(err error) string {
	errMsg := err.Error()

	// MQTT duplicate connection (EOF means another bridge with same ID is connected)
	if contains(errMsg, "EOF") {
		return "Another app is using this bridge. Stop it first."
	}

	// Serial port errors
	if contains(errMsg, "busy") || contains(errMsg, "in use") {
		return "Serial port is busy. Wait a moment and try again."
	}
	if contains(errMsg, "permission denied") || contains(errMsg, "access is denied") {
		return "Cannot access serial port. Try closing other apps using this port."
	}
	if contains(errMsg, "no such file") || contains(errMsg, "cannot find the file") {
		return "Serial port not found. Please refresh and select a valid port."
	}
	if contains(errMsg, "device not configured") || contains(errMsg, "port is not open") {
		return "Serial port is not available. Check if device is connected."
	}

	// MQTT errors
	if contains(errMsg, "network is unreachable") || contains(errMsg, "no route to host") {
		return "No internet connection. Check your network settings."
	}
	if contains(errMsg, "connection refused") {
		return "Cannot reach MQTT broker. Check your internet connection."
	}
	if contains(errMsg, "timeout") || contains(errMsg, "timed out") {
		return "Connection timeout. Check your internet connection."
	}
	if unauthorized(err) {
		return "ScoreScrape rejected this bridge. Try signing out and back in."
	}

	// Generic fallback
	return "Connection failed: " + errMsg
}

func unauthorized(err error) bool {
	msg := err.Error()
	return contains(msg, "not authorized") || contains(msg, "bad user name or password")
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) &&
		(s[:len(substr)] == substr || s[len(s)-len(substr):] == substr ||
			findSubstring(s, substr)))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func (a *App) onRx() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.rxTimer != nil {
		a.rxTimer.Stop()
	}

	if a.rxDot.FillColor != green {
		a.rxDot.FillColor = green
		a.rxDot.Refresh()
	}

	a.rxTimer = time.AfterFunc(3*time.Second, func() {
		a.mu.Lock()
		a.rxDot.FillColor = gray
		a.rxDot.Refresh()
		a.rxTimer = nil
		a.mu.Unlock()
	})
}

func (a *App) resetRx() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.rxTimer != nil {
		a.rxTimer.Stop()
		a.rxTimer = nil
	}
	a.rxDot.FillColor = gray
	a.rxDot.Refresh()
}

type darkTheme struct{}

func (t *darkTheme) Color(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	switch n {
	case theme.ColorNameBackground:
		return color.Black
	case theme.ColorNameForeground:
		return color.RGBA{250, 250, 250, 255}
	case theme.ColorNamePrimary:
		return purple
	case theme.ColorNameButton:
		return color.RGBA{39, 39, 42, 255}
	case theme.ColorNameInputBackground:
		return color.RGBA{24, 24, 27, 255}
	case theme.ColorNamePlaceHolder, theme.ColorNameDisabled:
		return color.RGBA{113, 113, 122, 255}
	}
	return theme.DefaultTheme().Color(n, theme.VariantDark)
}

func (t *darkTheme) Font(s fyne.TextStyle) fyne.Resource     { return theme.DefaultTheme().Font(s) }
func (t *darkTheme) Icon(n fyne.ThemeIconName) fyne.Resource { return theme.DefaultTheme().Icon(n) }
func (t *darkTheme) Size(n fyne.ThemeSizeName) float32       { return theme.DefaultTheme().Size(n) }
