package washhouse

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The goldens in testdata/ are copied verbatim from the pinned
// github.com/sweeney/common/wire/washhouse testdata, which pins the wire
// contract. TestGoldensMatchPinnedModule keeps them in step with go.mod.

const base = "water/hot"

func golden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// topicFor is where washhouse publishes each golden.
func topicFor(t *testing.T, name string, payload []byte) string {
	switch {
	case strings.HasPrefix(name, "state-"):
		return base + "/state"
	case strings.HasPrefix(name, "tank-"):
		var tank struct {
			DeviceID string `json:"device_id"`
		}
		if err := json.Unmarshal(payload, &tank); err != nil || tank.DeviceID == "" {
			t.Fatalf("%s: no device_id", name)
		}
		return base + "/tank/" + tank.DeviceID
	case strings.HasPrefix(name, "event-"):
		return base + "/events"
	default: // status-*, lwt
		return base + "/status"
	}
}

func TestSubscriptions(t *testing.T) {
	a := New(nil, "", slog.New(&captureHandler{}))
	want := []string{
		"water/hot/state",
		"water/hot/tank/+",
		"water/hot/events",
		"water/hot/status",
	}
	got := a.Subscriptions()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("Subscriptions() = %v, want %v", got, want)
	}
	for _, f := range got {
		if strings.HasSuffix(f, "#") || strings.HasPrefix(f, base+"/tanktemp") {
			t.Errorf("filter %q reaches tanktemp's topics", f)
		}
	}
	if a.Name() != "washhouse" {
		t.Errorf("Name() = %q", a.Name())
	}
}

func TestCustomBase(t *testing.T) {
	a := New(nil, "test/water/hot/", slog.New(&captureHandler{}))
	if got := a.Subscriptions()[0]; got != "test/water/hot/state" {
		t.Errorf("Subscriptions()[0] = %q", got)
	}
}

// Every golden is a valid message: it must decode on its own topic with no
// warning.
func TestGoldensDecodeWithoutWarning(t *testing.T) {
	names, _ := filepath.Glob(filepath.Join("testdata", "*.golden"))
	if len(names) == 0 {
		t.Fatal("no goldens")
	}
	for _, p := range names {
		name := filepath.Base(p)
		t.Run(name, func(t *testing.T) {
			logs := &captureHandler{}
			a := New(nil, base, slog.New(logs))
			b := golden(t, name)
			a.HandleMessage(topicFor(t, name, b), b, true)
			if w := logs.atLeast(slog.LevelWarn); len(w) > 0 {
				t.Errorf("logged %v", w)
			}
			if logs.count(msgReceived) != 1 {
				t.Errorf("not decoded: %v", logs.all())
			}
		})
	}
}

func TestRefusedMessageWarns(t *testing.T) {
	for _, c := range []struct{ name, topic, payload string }{
		{"not json", base + "/state", "{"},
		{"wrong schema", base + "/state", `{"schema":"net.swee.washhouse.tank.v1"}`},
		{"tank on state", base + "/state", string(golden(t, "tank-cooling.golden"))},
		{"bad lwt", base + "/status", `{"online":false,"event":"LWT","extra":1}`},
		{"missing key", base + "/events", `{"schema":"net.swee.washhouse.event.v1","event":"draw_started"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := &captureHandler{}
			a := New(nil, base, slog.New(logs))
			a.HandleMessage(c.topic, []byte(c.payload), false)
			if logs.count(msgRefused) != 1 {
				t.Fatalf("logs = %v, want one %q", logs.all(), msgRefused)
			}
			if lvl := logs.level(msgRefused); lvl != slog.LevelWarn {
				t.Errorf("level = %v, want WARN", lvl)
			}
			if got := logs.attr(msgRefused, "topic"); got != c.topic {
				t.Errorf("topic attr = %q", got)
			}
		})
	}
}

// A new event type is additive in v1: ignored at debug, never a warning.
func TestUnknownEventIgnored(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	a.HandleMessage(base+"/events",
		[]byte(`{"schema":"net.swee.washhouse.event.v1","event":"kettle_boiled","timestamp":"2001-01-01T00:00:00.000Z"}`), false)
	if w := logs.atLeast(slog.LevelWarn); len(w) > 0 {
		t.Errorf("logged %v", w)
	}
	if logs.count(msgUnknownEvent) != 1 || logs.level(msgUnknownEvent) != slog.LevelDebug {
		t.Errorf("logs = %v, want one debug %q", logs.all(), msgUnknownEvent)
	}
}

// An empty payload clears a retained topic; it is not a refusal.
func TestEmptyPayloadIgnored(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	for _, topic := range []string{base + "/state", base + "/tank/x", base + "/events", base + "/status"} {
		a.HandleMessage(topic, nil, true)
	}
	if w := logs.atLeast(slog.LevelWarn); len(w) > 0 {
		t.Errorf("logged %v", w)
	}
}

// Topics outside the four, tanktemp's among them, are not this adapter's.
func TestForeignTopicsIgnored(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	for _, topic := range []string{
		base + "/tanktemp/hot-water-cylinder-left/state",
		base + "/tanktemp/status",
		base + "/tank/a/b",
		base + "/tank/",
		base + "/statex",
		"water/cold/state",
	} {
		a.HandleMessage(topic, golden(t, "state-draw.golden"), false)
	}
	if n := len(logs.all()); n != 0 {
		t.Errorf("logged %v, want nothing", logs.all())
	}
}

// A tank topic's device_id must match the payload's.
func TestTankTopicMismatchRefused(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	// tank-cooling is the right cylinder's.
	a.HandleMessage(base+"/tank/hot_water_cylinder_left", golden(t, "tank-cooling.golden"), true)
	if logs.count(msgRefused) != 1 {
		t.Errorf("logs = %v, want one %q", logs.all(), msgRefused)
	}
}

// The goldens are copies; this keeps them equal to the pinned module's.
func TestGoldensMatchPinnedModule(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/sweeney/common/wire").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	dir := filepath.Join(strings.TrimSpace(string(out)), "washhouse", "testdata")
	want, _ := filepath.Glob(filepath.Join(dir, "*.golden"))
	got, _ := filepath.Glob(filepath.Join("testdata", "*.golden"))
	if len(want) == 0 || len(want) != len(got) {
		t.Fatalf("module has %d goldens, testdata has %d", len(want), len(got))
	}
	for _, w := range want {
		wb, _ := os.ReadFile(w)
		gb, err := os.ReadFile(filepath.Join("testdata", filepath.Base(w)))
		if err != nil || !bytes.Equal(wb, gb) {
			t.Errorf("%s differs from the pinned module's copy", filepath.Base(w))
		}
	}
}

type record struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureHandler struct {
	mu   sync.Mutex
	recs []record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()
		return true
	})
	h.recs = append(h.recs, record{r.Level, r.Message, m})
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) all() []record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]record(nil), h.recs...)
}

func (h *captureHandler) count(msg string) int {
	n := 0
	for _, r := range h.all() {
		if r.msg == msg {
			n++
		}
	}
	return n
}

func (h *captureHandler) first(msg string) (record, bool) {
	for _, r := range h.all() {
		if r.msg == msg {
			return r, true
		}
	}
	return record{}, false
}

func (h *captureHandler) level(msg string) slog.Level {
	r, _ := h.first(msg)
	return r.level
}

func (h *captureHandler) attr(msg, key string) string {
	r, _ := h.first(msg)
	return r.attrs[key]
}

func (h *captureHandler) atLeast(l slog.Level) []record {
	var out []record
	for _, r := range h.all() {
		if r.level >= l {
			out = append(out, r)
		}
	}
	return out
}
