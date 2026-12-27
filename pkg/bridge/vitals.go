package bridge

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The app reports a small snapshot of itself to bridges/<id>/vitals about once
// a minute, in the same envelope a Bridge Pro uses, so the Device page in the
// dashboard can show it. It is deliberately narrow: this runs on people's own
// computers. It says what the app is, how it is doing and what it has relayed.
// It never says anything about the computer or its owner: no hostname, user
// name, address, other programs, or list of ports. Error text is reduced to a
// category, because Go's network errors include the computer's own address.
//
// A field that is not known is left out rather than sent as zero. Fields are
// only ever added, so the dashboard ignores what it doesn't know.

const (
	vitalsVersion  = 1
	vitalsInterval = time.Minute
)

// stats is what the snapshot is built from. There is one per process: the GUI
// makes a new Bridge on every connect, and the counters, the start time and the
// boot ID are about the app, not about one connection.
type stats struct {
	start  time.Time
	bootID string

	rxBytes, txMsgs, txBytes, txFailed atomic.Uint64
	lastRx                             atomic.Int64 // unix nanoseconds of the last serial byte, 0 if none
	sessionStart                       atomic.Int64 // unix nanoseconds the current MQTT session began, 0 if none

	mu           sync.Mutex
	connects     uint64
	connectFails uint64
	retries      uint64 // reconnect attempts since the last success
	lastError    string
	prevRx       uint64
	prevAt       time.Time
}

func newStats() *stats {
	id := make([]byte, 6)
	rand.Read(id) // never fails on the platforms we build for
	return &stats{start: time.Now(), bootID: hex.EncodeToString(id)}
}

var processStats = newStats()

// connected records that an MQTT session began. retries is how many reconnect
// attempts it took; all but the last failed.
func (s *stats) connected(now time.Time) {
	s.mu.Lock()
	s.connects++
	if s.retries > 0 {
		s.connectFails += s.retries - 1
		s.retries = 0
	}
	s.mu.Unlock()
	s.sessionStart.Store(now.UnixNano())
}

func (s *stats) connectFailed(err error) {
	s.mu.Lock()
	s.connectFails++
	s.lastError = cloudError(err)
	s.mu.Unlock()
}

func (s *stats) retried() {
	s.mu.Lock()
	s.retries++
	s.mu.Unlock()
}

func (s *stats) lost(err error) {
	s.sessionStart.Store(0)
	s.mu.Lock()
	s.lastError = cloudError(err)
	s.mu.Unlock()
}

// cloudError names what went wrong without repeating the error, which for a
// network failure carries the computer's own address.
func cloudError(err error) string {
	if err == nil {
		return ""
	}
	low := strings.ToLower(err.Error())
	var netErr net.Error
	switch {
	case errors.As(err, &netErr) && netErr.Timeout(), strings.Contains(low, "timeout"), strings.Contains(low, "timed out"):
		return "Timed out"
	case strings.Contains(low, "no such host"), strings.Contains(low, "lookup"):
		return "Name lookup failed"
	case strings.Contains(low, "refused"):
		return "Connection refused"
	case strings.Contains(low, "unreachable"), strings.Contains(low, "no route"):
		return "Network unreachable"
	case strings.Contains(low, "certificate"), strings.Contains(low, "x509"), strings.Contains(low, "tls"):
		return "Secure connection failed"
	case strings.Contains(low, "not authorized"), strings.Contains(low, "bad user"):
		return "Not authorized"
	case strings.Contains(low, "eof"):
		return "Closed by the server"
	}
	return "Connection lost"
}

// Snapshot is what the app reports about itself, ready to publish.
func (b *Bridge) snapshot(now time.Time) map[string]any {
	s := b.stats

	b.mu.RLock()
	port, baud := b.portName, b.baudRate
	b.mu.RUnlock()

	mode := "gui"
	if isHeadless() {
		mode = "headless"
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	v := map[string]any{
		"v":        vitalsVersion,
		"at":       now.Unix(),
		"boot":     s.bootID,
		"uptime_s": int64(now.Sub(s.start).Seconds()),
		"app": map[string]any{
			"version": GetVersion(),
			"os":      runtime.GOOS,
			"arch":    runtime.GOARCH,
			"mode":    mode,
		},
		"proc": map[string]any{
			// What the app holds from the operating system, not the whole computer.
			"mem":        mem.Sys,
			"goroutines": runtime.NumGoroutine(),
		},
	}

	serial := map[string]any{"rx_bytes": s.rxBytes.Load()}
	if port != "" {
		serial["port"] = portLabel(port)
	}
	if baud > 0 {
		serial["baud"] = baud
	}
	if last := s.lastRx.Load(); last != 0 {
		serial["idle_s"] = max(0, int64(now.Sub(time.Unix(0, last)).Seconds()))
	}

	s.mu.Lock()
	rx := s.rxBytes.Load()
	if !s.prevAt.IsZero() && now.After(s.prevAt) && rx >= s.prevRx {
		serial["rx_bps"] = uint64(float64(rx-s.prevRx)/now.Sub(s.prevAt).Seconds() + 0.5)
	}
	s.prevRx, s.prevAt = rx, now

	cloud := map[string]any{
		"broker":        brokerHost(),
		"connects":      s.connects,
		"connect_fails": s.connectFails,
		"tx_msgs":       s.txMsgs.Load(),
		"tx_bytes":      s.txBytes.Load(),
		"tx_failed":     s.txFailed.Load(),
	}
	if s.lastError != "" {
		cloud["error"] = s.lastError
	}
	s.mu.Unlock()
	if start := s.sessionStart.Load(); start != 0 {
		cloud["session_s"] = max(0, int64(now.Sub(time.Unix(0, start)).Seconds()))
	}

	v["serial"] = serial
	v["cloud"] = cloud
	return v
}

// portLabel is the port's name ("COM3", "cu.usbserial-1410") and never the path
// to it, which on a computer can include a user's folder. It splits on both
// kinds of separator so the answer doesn't depend on the system running it.
func portLabel(port string) string {
	if i := strings.LastIndexAny(port, `/\`); i >= 0 {
		return port[i+1:]
	}
	return port
}

func brokerHost() string {
	if u, err := url.Parse(MQTTBroker); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return MQTTBroker
}

// SetVitalsEnabled turns the report on or off. It is on unless the person
// turned it off, in the app or with BRIDGE_VITALS=false.
func (b *Bridge) SetVitalsEnabled(on bool) {
	b.vitalsOff.Store(!on)
}

// VitalsEnabled reports whether the app is sending its report.
func (b *Bridge) VitalsEnabled() bool { return !b.vitalsOff.Load() }

// publishVitals sends the snapshot, retained, so the dashboard has it even
// when it looks between reports. It does nothing when reports are off or the
// connection is down.
func (b *Bridge) publishVitals() {
	if b.vitalsOff.Load() {
		return
	}
	b.mu.RLock()
	mqtt, id := b.mqtt, b.id
	b.mu.RUnlock()
	if mqtt == nil || !mqtt.IsConnected() {
		return
	}

	payload, err := json.Marshal(b.snapshot(time.Now()))
	if err != nil {
		return
	}
	mqtt.PublishRetained(fmt.Sprintf("bridges/%s/vitals", id), payload)
}

func (b *Bridge) vitalsLoop() {
	b.publishVitals()

	ticker := time.NewTicker(vitalsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-ticker.C:
			b.publishVitals()
		}
	}
}
