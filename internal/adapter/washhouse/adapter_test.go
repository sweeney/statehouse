package washhouse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
		base + "/tanktemp/hot_water_cylinder_left/state",
		base + "/tanktemp/status",
		// The tanktemp topic washhouse itself reads.
		base + "/tanktemp/meter",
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

// A refused retained message comes back at every republish (about every
// 30 s). It warns once per topic, whatever the error, then logs at debug
// until the topic decodes again, which is logged at info; a later refusal
// warns again.
func TestRefusalWarnsOncePerTopic(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	bad := []byte(`{"schema":"net.swee.washhouse.state.v1"}`)
	state := base + "/state"

	a.HandleMessage(state, bad, true)
	a.HandleMessage(state, bad, true)
	a.HandleMessage(state, bad, true)
	if n := len(logs.atLeast(slog.LevelWarn)); n != 1 {
		t.Fatalf("warnings = %d after three identical refusals, want 1: %v", n, logs.all())
	}
	if logs.count(msgRefused) != 3 {
		t.Errorf("refusals logged = %d, want 3 (the repeats at debug)", logs.count(msgRefused))
	}

	// Another topic's refusal is its own.
	a.HandleMessage(base+"/status", []byte("{"), true)
	if n := len(logs.atLeast(slog.LevelWarn)); n != 2 {
		t.Errorf("warnings = %d, want 2 once status is refused too", n)
	}

	// Another error on the same topic doesn't warn again: some refusals
	// embed values or times, so the text can change at every republish.
	a.HandleMessage(state, []byte("{"), true)
	if n := len(logs.atLeast(slog.LevelWarn)); n != 2 {
		t.Errorf("warnings = %d, want still 2 after another error on state", n)
	}

	// Recovery is logged at info, once.
	good := golden(t, "state-draw.golden")
	a.HandleMessage(state, good, true)
	a.HandleMessage(state, good, true)
	if logs.count(msgRecovered) != 1 || logs.level(msgRecovered) != slog.LevelInfo {
		t.Errorf("recoveries = %d, want one info %q", logs.count(msgRecovered), msgRecovered)
	}
	if got := logs.attr(msgRecovered, "topic"); got != state {
		t.Errorf("recovered topic = %q", got)
	}

	// A refusal after recovery warns again.
	a.HandleMessage(state, bad, true)
	if n := len(logs.atLeast(slog.LevelWarn)); n != 3 {
		t.Errorf("warnings = %d, want 3 after refusing again", n)
	}
}

// Tank topics are open (tank/+), so junk topics must not grow the record
// of refused topics without bound. Past the cap a refusal is logged at
// debug only.
func TestRefusedTopicsCapped(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	for i := 0; i < maxRefusedTopics+50; i++ {
		a.HandleMessage(fmt.Sprintf("%s/tank/junk%d", base, i), []byte("{"), true)
	}
	a.mu.Lock()
	n := len(a.tankRefused)
	a.mu.Unlock()
	if n > maxRefusedTopics {
		t.Errorf("tracked %d refused topics, want at most %d", n, maxRefusedTopics)
	}
	if w := len(logs.atLeast(slog.LevelWarn)); w > maxRefusedTopics+1 {
		t.Errorf("warnings = %d, want at most %d", w, maxRefusedTopics+1)
	}
	if logs.count(msgRefusedFull) != 1 || logs.level(msgRefusedFull) != slog.LevelWarn {
		t.Errorf("cap-full warnings = %d, want one, saying why the warnings stop", logs.count(msgRefusedFull))
	}
	if logs.count(msgRefused) != maxRefusedTopics+50 {
		t.Errorf("refusals logged = %d, want every one at some level", logs.count(msgRefused))
	}
}

// Refusals arrive from paho's goroutines concurrently.
func TestRefusalConcurrent(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.HandleMessage(base+"/state", []byte("{"), true)
		}()
	}
	wg.Wait()
	if n := len(logs.atLeast(slog.LevelWarn)); n != 1 {
		t.Errorf("warnings = %d, want 1", n)
	}
}

// The fixed topics are exempt from the cap: junk under tank/+ can't make a
// real refusal of state, events or status quiet.
func TestFixedTopicsWarnPastCap(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	for i := 0; i < maxRefusedTopics; i++ {
		a.HandleMessage(fmt.Sprintf("%s/tank/junk%d", base, i), []byte("{"), true)
	}
	for _, topic := range []string{base + "/state", base + "/events", base + "/status"} {
		before := len(logs.atLeast(slog.LevelWarn))
		a.HandleMessage(topic, []byte("{"), true)
		if len(logs.atLeast(slog.LevelWarn)) != before+1 {
			t.Errorf("%s refused past the cap did not warn", topic)
		}
	}
}

// Whether a topic is a tank topic comes from routing, not from its text: a
// base containing "/tank/" mustn't make state count against the cap (#98).
func TestFixedTopicsWarnPastCapWithTankInBase(t *testing.T) {
	const b = "site/tank/hot"
	logs := &captureHandler{}
	a := New(nil, b, slog.New(logs))
	for i := 0; i < maxRefusedTopics; i++ {
		a.HandleMessage(fmt.Sprintf("%s/tank/j%d", b, i), []byte("{"), true)
	}
	before := len(logs.atLeast(slog.LevelWarn))
	a.HandleMessage(b+"/state", []byte("{"), true)
	if r, _ := logs.first(msgRefused); logs.count(msgRefusedFull) != 0 || len(logs.atLeast(slog.LevelWarn)) != before+1 {
		t.Errorf("state refused past the cap: warnings %d -> %d, cap-full %d (first %v)",
			before, len(logs.atLeast(slog.LevelWarn)), logs.count(msgRefusedFull), r)
	}
	if last := logs.all()[len(logs.all())-1]; last.msg != msgRefused || last.level != slog.LevelWarn {
		t.Errorf("last log = %v, want a warn refusal of state", last)
	}
}

// The cap-full warning comes once per process, however often a tank topic
// recovers and junk refills the freed slot.
func TestRefusedFullAnnouncedOnce(t *testing.T) {
	logs := &captureHandler{}
	a := New(nil, base, slog.New(logs))
	right := base + "/tank/hot_water_cylinder_right" // tank-cooling's
	good := golden(t, "tank-cooling.golden")
	a.HandleMessage(right, []byte("{"), true)
	for i := 1; i < maxRefusedTopics; i++ {
		a.HandleMessage(fmt.Sprintf("%s/tank/junk%d", base, i), []byte("{"), true)
	}
	for i := 0; i < 5; i++ {
		a.HandleMessage(fmt.Sprintf("%s/tank/over%d", base, i), []byte("{"), true) // past the cap
		a.HandleMessage(right, good, true)                                         // frees a slot
		a.HandleMessage(right, []byte("{"), true)                                  // takes it again
	}
	if n := logs.count(msgRefusedFull); n != 1 {
		t.Errorf("cap-full warnings = %d, want 1", n)
	}
	if n := logs.count(msgRecovered); n != 5 {
		t.Errorf("recoveries = %d, want 5", n)
	}
}
