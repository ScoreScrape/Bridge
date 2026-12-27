package bridge

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/user"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// fakeBroker stands in for the paho client: it records what is published.
type fakeBroker struct {
	mqtt.Client
	mu        sync.Mutex
	connected bool
	sent      []sentMessage
}

type sentMessage struct {
	topic    string
	retained bool
	payload  []byte
}

type doneToken struct{}

func (doneToken) Wait() bool                     { return true }
func (doneToken) WaitTimeout(time.Duration) bool { return true }
func (doneToken) Done() <-chan struct{}          { c := make(chan struct{}); close(c); return c }
func (doneToken) Error() error                   { return nil }

func (f *fakeBroker) IsConnected() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.connected }
func (f *fakeBroker) Publish(topic string, _ byte, retained bool, payload interface{}) mqtt.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMessage{topic, retained, append([]byte(nil), payload.([]byte)...)})
	return doneToken{}
}
func (f *fakeBroker) messages() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMessage(nil), f.sent...)
}

func testBridge(connected bool) (*Bridge, *fakeBroker) {
	fb := &fakeBroker{connected: connected}
	return &Bridge{
		id:           "b0000000-0000-0000-0000-000000000001",
		dataTopic:    "bridges/b0000000-0000-0000-0000-000000000001/data",
		stats:        newStats(),
		parser:       NewFrameParser(),
		mqtt:         &MQTTClient{client: fb},
		publishQueue: make(chan []byte, 100),
		stop:         make(chan struct{}),
	}, fb
}

func section(t *testing.T, v map[string]any, name string) map[string]any {
	t.Helper()
	m, ok := v[name].(map[string]any)
	if !ok {
		t.Fatalf("snapshot has no %q object: %v", name, v)
	}
	return m
}

func TestSnapshotShape(t *testing.T) {
	b, _ := testBridge(true)
	now := time.Now()
	b.stats.start = now.Add(-90 * time.Second)
	b.portName, b.baudRate = "/dev/cu.usbserial-1410", 9600

	v := b.snapshot(now)
	if v["v"] != vitalsVersion || v["at"] != now.Unix() || v["uptime_s"] != int64(90) {
		t.Errorf("envelope wrong: v=%v at=%v uptime_s=%v", v["v"], v["at"], v["uptime_s"])
	}
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(v["boot"].(string)) {
		t.Errorf("boot = %v", v["boot"])
	}
	app := section(t, v, "app")
	if app["version"] != GetVersion() || app["os"] == "" || app["arch"] == "" || (app["mode"] != "gui" && app["mode"] != "headless") {
		t.Errorf("app = %v", app)
	}
	proc := section(t, v, "proc")
	if proc["mem"].(uint64) == 0 || proc["goroutines"].(int) < 1 {
		t.Errorf("proc = %v", proc)
	}
	if section(t, v, "serial")["port"] != "cu.usbserial-1410" || section(t, v, "serial")["baud"] != 9600 {
		t.Errorf("serial = %v", section(t, v, "serial"))
	}
	if section(t, v, "cloud")["broker"] != "broker.scorescrape.io" {
		t.Errorf("cloud = %v", section(t, v, "cloud"))
	}

	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	// The database refuses 8 KiB; the report should stay a small fraction of that.
	if len(raw) > 1024 {
		t.Errorf("snapshot is %d bytes", len(raw))
	}
}

// The report is about the app. Nothing that names the computer or its owner may be in it.
func TestSnapshotSaysNothingAboutTheComputerOrItsOwner(t *testing.T) {
	b, _ := testBridge(true)
	b.portName = `C:\Users\max.broomfield\Desktop\COM3`
	b.stats.lost(errors.New("read tcp 192.168.1.23:54021->18.4.5.6:8883: i/o timeout"))
	raw, _ := json.Marshal(b.snapshot(time.Now()))
	out := string(raw)

	secrets := []string{"192.168.1.23", "18.4.5.6", "54021", "max.broomfield", "Users", "Desktop"}
	if h, err := os.Hostname(); err == nil && len(h) > 3 {
		secrets = append(secrets, h)
	}
	if u, err := user.Current(); err == nil && len(u.Username) > 2 {
		secrets = append(secrets, u.Username)
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 3 {
		secrets = append(secrets, home)
	}
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Errorf("snapshot contains %q: %s", s, out)
		}
	}
	if regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`).MatchString(out) {
		t.Errorf("snapshot contains an address: %s", out)
	}
}

func TestSnapshotLeavesOutWhatItDoesNotKnow(t *testing.T) {
	b, _ := testBridge(true)
	v := b.snapshot(time.Now())
	serial, cloud := section(t, v, "serial"), section(t, v, "cloud")
	for _, k := range []string{"port", "baud", "idle_s", "rx_bps"} {
		if _, has := serial[k]; has {
			t.Errorf("serial.%s was sent before anything was known", k)
		}
	}
	for _, k := range []string{"session_s", "error"} {
		if _, has := cloud[k]; has {
			t.Errorf("cloud.%s was sent before anything was known", k)
		}
	}
}

func TestSerialRateAndIdle(t *testing.T) {
	b, _ := testBridge(true)
	t0 := time.Now()
	b.snapshot(t0) // the first report has nothing to compare with

	b.stats.rxBytes.Add(1000)
	b.stats.lastRx.Store(t0.Add(7 * time.Second).UnixNano())
	serial := section(t, b.snapshot(t0.Add(10*time.Second)), "serial")
	if serial["rx_bytes"] != uint64(1000) || serial["rx_bps"] != uint64(100) || serial["idle_s"] != int64(3) {
		t.Errorf("serial = %v", serial)
	}

	// no new data: a rate of zero is a real reading, not an unknown
	serial = section(t, b.snapshot(t0.Add(20*time.Second)), "serial")
	if serial["rx_bps"] != uint64(0) {
		t.Errorf("rx_bps = %v", serial["rx_bps"])
	}
}

func TestConnectionCounters(t *testing.T) {
	s := newStats()
	now := time.Now()

	s.connected(now) // first connection
	s.lost(errors.New("EOF"))
	s.retried()
	s.retried()
	s.retried() // two failed, the third got through
	s.connected(now.Add(time.Minute))
	s.connectFailed(errors.New("dial tcp: lookup broker.scorescrape.io: no such host"))

	b, _ := testBridge(true)
	b.stats = s
	cloud := section(t, b.snapshot(now.Add(2*time.Minute)), "cloud")
	if cloud["connects"] != uint64(2) || cloud["connect_fails"] != uint64(3) {
		t.Errorf("connects=%v connect_fails=%v, want 2 and 3", cloud["connects"], cloud["connect_fails"])
	}
	if cloud["error"] != "Name lookup failed" {
		t.Errorf("error = %v", cloud["error"])
	}
	if cloud["session_s"] != int64(60) {
		t.Errorf("session_s = %v, want 60 (the second session began a minute in)", cloud["session_s"])
	}

	s.lost(errors.New("EOF"))
	if _, has := section(t, b.snapshot(now), "cloud")["session_s"]; has {
		t.Error("session_s is still sent after the connection was lost")
	}
}

func TestCloudErrorNamesTheProblemNotTheComputer(t *testing.T) {
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: timeoutErr{}}
	tests := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{timeout, "Timed out"},
		{errors.New("read tcp 192.168.1.23:5->1.2.3.4:8883: i/o timeout"), "Timed out"},
		{errors.New("dial tcp: lookup broker.scorescrape.io on 192.168.1.1:53: no such host"), "Name lookup failed"},
		{errors.New("dial tcp 1.2.3.4:8883: connect: connection refused"), "Connection refused"},
		{errors.New("dial tcp: connect: network is unreachable"), "Network unreachable"},
		{errors.New("tls: failed to verify certificate: x509: certificate has expired"), "Secure connection failed"},
		{errors.New("not Authorized"), "Not authorized"},
		{io.EOF, "Closed by the server"},
		{errors.New("something nobody planned for at 10.0.0.7"), "Connection lost"},
	}
	for _, tt := range tests {
		if got := cloudError(tt.err); got != tt.want {
			t.Errorf("cloudError(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestPublishVitals(t *testing.T) {
	b, fb := testBridge(true)
	b.publishVitals()

	msgs := fb.messages()
	if len(msgs) != 1 {
		t.Fatalf("%d messages", len(msgs))
	}
	m := msgs[0]
	if m.topic != "bridges/b0000000-0000-0000-0000-000000000001/vitals" {
		t.Errorf("topic %q", m.topic)
	}
	if !m.retained {
		t.Error("not retained: the dashboard would see nothing between reports")
	}
	var got map[string]any
	if err := json.Unmarshal(m.payload, &got); err != nil || got["v"] != float64(1) {
		t.Errorf("payload %s (%v)", m.payload, err)
	}
}

func TestVitalsCanBeTurnedOff(t *testing.T) {
	b, fb := testBridge(true)
	b.SetVitalsEnabled(false)
	b.publishVitals()
	if n := len(fb.messages()); n != 0 {
		t.Fatalf("%d messages sent with reports off", n)
	}
	b.SetVitalsEnabled(true)
	b.publishVitals()
	if n := len(fb.messages()); n != 1 {
		t.Fatalf("%d messages after turning reports back on", n)
	}
}

func TestVitalsWaitForAConnection(t *testing.T) {
	b, fb := testBridge(false)
	b.publishVitals()
	b.mqtt = nil
	b.publishVitals()
	if n := len(fb.messages()); n != 0 {
		t.Errorf("%d messages sent without a connection", n)
	}
}

func TestVitalsLoopReportsAtOnceAndStops(t *testing.T) {
	b, fb := testBridge(true)
	done := make(chan struct{})
	go func() { b.vitalsLoop(); close(done) }()

	waitFor(t, "the first report", func() bool { return len(fb.messages()) == 1 })
	close(b.stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the loop kept running after the bridge stopped")
	}
}

func TestRelayedFramesAreCounted(t *testing.T) {
	b, fb := testBridge(true)
	go b.publishLoop()
	defer close(b.stop)

	b.publishQueue <- []byte("12345")
	b.publishQueue <- []byte("678")
	waitFor(t, "two frames", func() bool { return b.stats.txMsgs.Load() == 2 })
	if got := b.stats.txBytes.Load(); got != 8 {
		t.Errorf("tx_bytes = %d, want 8", got)
	}
	if n := len(fb.messages()); n != 2 {
		t.Errorf("%d frames reached the broker", n)
	}

	fb.mu.Lock()
	fb.connected = false
	fb.mu.Unlock()
	b.publishQueue <- []byte("lost")
	waitFor(t, "a failed send", func() bool { return b.stats.txFailed.Load() == 1 })
	if b.stats.txMsgs.Load() != 2 {
		t.Error("a frame that was never sent was counted as sent")
	}
}

func TestSerialBytesAreCounted(t *testing.T) {
	b, _ := testBridge(true)
	pr, pw := io.Pipe()
	b.serial = &SerialPort{reader: bufio.NewReader(pr)}

	done := make(chan error, 1)
	go func() { done <- b.Start(nil) }()

	pw.Write([]byte("hello"))
	waitFor(t, "5 bytes", func() bool { return b.stats.rxBytes.Load() == 5 })
	if b.stats.lastRx.Load() == 0 {
		t.Error("the time of the last byte was not recorded")
	}
	pw.Write([]byte("!!"))
	waitFor(t, "7 bytes", func() bool { return b.stats.rxBytes.Load() == 7 })

	close(b.stop)
	pw.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return")
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
