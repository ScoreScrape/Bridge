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

// About once a minute the app publishes a small report to bridges/<id>/vitals, in
// the same format a Bridge Pro uses, for the Device page in the dashboard.
//
// It runs on people's own computers, so the report stays narrow: what the app is,
// how it's doing and what it has relayed. It leaves out the hostname, user name,
// addresses, other programs and the list of ports. Errors are reduced to a category
// because Go's network errors contain the computer's own address.
//
// A value that isn't known is left out, not sent as zero. Fields are only ever added.

const (
	vitalsVersion  = 1
	vitalsInterval = time.Minute
)

// stats feeds the report. There is one per process, because the GUI makes a new
// Bridge on every connect and these numbers belong to the app, not to one connection.
type stats struct {
	start  time.Time
	bootID string

	rxBytes, txMsgs, txBytes, txFailed atomic.Uint64
	lastRx                             atomic.Int64 // unix nanoseconds, 0 if nothing yet
	sessionStart                       atomic.Int64 // unix nanoseconds, 0 if not connected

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
	rand.Read(id)
	return &stats{start: time.Now(), bootID: hex.EncodeToString(id)}
}

var processStats = newStats()

// connected counts the attempts before this session as failures, all but the last.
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

// cloudError names what went wrong without the error text.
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
			// Memory the app holds, not the whole computer's.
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

// portLabel is the port's name ("COM3", "cu.usbserial-1410") without its path.
// It splits on both kinds of separator, so Windows paths work on any system.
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

// SetVitalsEnabled turns the report on or off. It starts on.
func (b *Bridge) SetVitalsEnabled(on bool) {
	b.vitalsOff.Store(!on)
}

func (b *Bridge) VitalsEnabled() bool { return !b.vitalsOff.Load() }

// publishVitals sends the report retained, so the dashboard has it between reports.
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
