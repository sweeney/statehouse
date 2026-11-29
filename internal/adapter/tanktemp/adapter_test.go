package tanktemp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/device"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/state"
	"github.com/sweeney/statehouse/internal/testutil"
)

// The goldens in testdata/ are copied verbatim from tanktemp's
// internal/payload/testdata, which pins the wire contract.

const (
	base        = "water/hot/tanktemp"
	stateTopic  = base + "/hot-water-cylinder/state"
	statusTopic = base + "/status"
)

// Sweep times in the goldens.
var (
	okSweep       = time.Date(2026, 11, 2, 21, 6, 26, 0, time.UTC) // state-ok
	failuresSweep = time.Date(2026, 11, 2, 21, 6, 56, 0, time.UTC) // state-failures
)

func cfg() config.Config {
	no := false
	c := config.Default()
	c.Availability.OfflineDebounce = 30 * time.Second
	c.Devices = map[string]config.DeviceConfig{
		"hot-water-cylinder": {
			Class: "hot_water_cylinder", DisplayName: "Hot water cylinder",
			Telemetry: &no, Room: "first.cupboard",
		},
		"probe_hot-water-cylinder_top": {
			Class: device.ClassApplianceProbe, DisplayName: "Cylinder: top",
			Scheme: SchemeName, Primary: "hot-water-cylinder.top", PartOf: "hot-water-cylinder",
		},
		"probe_hot-water-cylinder_bottom": {
			Class: device.ClassApplianceProbe, DisplayName: "Cylinder: bottom",
			Scheme: SchemeName, Primary: "hot-water-cylinder.bottom", PartOf: "hot-water-cylinder",
		},
	}
	return c
}

type collector struct {
	canonical []model.CanonicalEvent
}

func (c *collector) OnDerivedEvent(model.DerivedEvent)        {}
func (c *collector) OnCanonicalEvent(ev model.CanonicalEvent) { c.canonical = append(c.canonical, ev) }

// temps returns the temperature_c values written, by device id.
func (c *collector) temps() map[string][]float64 {
	out := map[string][]float64{}
	for _, ev := range c.canonical {
		if ev.Attribute == "temperature_c" {
			out[ev.DeviceID] = append(out[ev.DeviceID], ev.Value.(float64))
		}
	}
	return out
}

func mk(t *testing.T, now time.Time) (*Adapter, *state.Engine, *state.Store, *collector, *testutil.FakeClock) {
	t.Helper()
	store := state.NewStore()
	clock := testutil.NewFakeClock(now)
	engine := state.NewEngine(cfg(), store, clock)
	col := &collector{}
	engine.AddCanonicalSink(col)
	return New(engine, base, nil), engine, store, col, clock
}

func golden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".golden"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSubscriptions(t *testing.T) {
	a, _, _, _, _ := mk(t, okSweep)
	got := a.Subscriptions()
	want := []string{base + "/+/state", base + "/status"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Subscriptions() = %v, want %v", got, want)
	}
	if a.Name() != "tanktemp" {
		t.Fatalf("Name() = %q", a.Name())
	}
}

func TestDefaultBase(t *testing.T) {
	if got := New(nil, "", nil).Subscriptions()[1]; got != "water/hot/tanktemp/status" {
		t.Fatalf("default status topic = %q", got)
	}
}

func TestStateOK_OneDevicePerProbe(t *testing.T) {
	a, _, store, col, _ := mk(t, okSweep.Add(5*time.Second))
	a.HandleMessage(stateTopic, golden(t, "state-ok"), false)

	temps := col.temps()
	if got := temps["probe_hot-water-cylinder_bottom"]; len(got) != 1 || got[0] != 12.0625 {
		t.Errorf("bottom = %v, want [12.0625]", got)
	}
	if got := temps["probe_hot-water-cylinder_top"]; len(got) != 1 || got[0] != 61.185 {
		t.Errorf("top = %v, want [61.185] (temp_c, which already includes the calibration)", got)
	}
	for _, ev := range col.canonical {
		if !ev.Timestamp.Equal(okSweep) {
			t.Errorf("reading at %v, want the sweep timestamp %v", ev.Timestamp, okSweep)
		}
	}
	devs := store.Devices()
	top := devs["probe_hot-water-cylinder_top"]
	if top.Class != device.ClassApplianceProbe {
		t.Errorf("top class = %q, want appliance_probe", top.Class)
	}
	if top.Identity.Scheme != "tanktemp" || top.Identity.Primary != "hot-water-cylinder.top" {
		t.Errorf("top identity = %+v", top.Identity)
	}
	if top.Availability != model.AvailabilityOnline {
		t.Errorf("top availability = %q, want online", top.Availability)
	}
	if _, ok := devs["hot-water-cylinder"]; ok {
		t.Error("the cylinder (telemetry: false) must never become an engine device")
	}
	if len(devs) != 2 {
		t.Errorf("devices = %d, want the two probes", len(devs))
	}
}

// state-failures: a crc failure, a not_present probe, a suspect 85 °C and
// clock_synced false.
func TestStateFailures_WritesOnlyValues(t *testing.T) {
	// Received well after the published sweep, so the receive time is
	// distinguishable from it.
	now := failuresSweep.Add(10 * time.Minute)
	a, _, store, col, _ := mk(t, now)
	a.HandleMessage(stateTopic, golden(t, "state-failures"), false)

	temps := col.temps()
	if len(temps) != 1 {
		t.Fatalf("wrote temperatures for %v, want only the top probe", temps)
	}
	if got := temps["probe_hot-water-cylinder_top"]; len(got) != 1 || got[0] != 85 {
		t.Errorf("top = %v, want the suspect 85 written as is", got)
	}
	// clock_synced false: the receive time, not the published timestamp.
	if ts := col.canonical[0].Timestamp; !ts.Equal(now) {
		t.Errorf("reading at %v, want receive time %v", ts, now)
	}
	// Failing probes are registered but have no value, never 0.
	devs := store.Devices()
	bottom, ok := devs["probe_hot-water-cylinder_bottom"]
	if !ok {
		t.Fatalf("failing bottom probe not registered; have %d devices", len(devs))
	}
	if bottom.Latest.TemperatureC != nil {
		t.Errorf("bottom temperature = %v, want none", *bottom.Latest.TemperatureC)
	}
	if len(devs) != 3 {
		t.Errorf("devices = %d, want all three probes, failing or not", len(devs))
	}
}

func TestReplayNotWrittenTwice(t *testing.T) {
	a, _, _, col, clock := mk(t, okSweep.Add(5*time.Second))
	a.HandleMessage(stateTopic, golden(t, "state-ok"), false)
	clock.Advance(10 * time.Second)
	a.HandleMessage(stateTopic, golden(t, "state-ok"), true) // reconnect replay
	if n := len(col.temps()["probe_hot-water-cylinder_top"]); n != 1 {
		t.Fatalf("top written %d times, want once", n)
	}
}

func TestRetainedState(t *testing.T) {
	cases := []struct {
		name string
		age  time.Duration
		want int
	}{
		{"fresh", 60 * time.Second, 1},
		{"at the limit", staleAfter, 1},
		{"stale", staleAfter + time.Second, 0},
		{"a day old", 24 * time.Hour, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, store, col, _ := mk(t, okSweep.Add(tc.age))
			a.HandleMessage(stateTopic, golden(t, "state-ok"), true)
			if n := len(col.temps()["probe_hot-water-cylinder_top"]); n != tc.want {
				t.Fatalf("readings = %d, want %d", n, tc.want)
			}
			if _, ok := store.Devices()["probe_hot-water-cylinder_top"]; !ok {
				t.Error("probe not registered from a retained state")
			}
		})
	}
}

func TestRetainedUnsyncedStateDropped(t *testing.T) {
	// Four seconds after the sweep: fresh, were its clock trusted.
	a, _, _, col, _ := mk(t, failuresSweep.Add(4*time.Second))
	a.HandleMessage(stateTopic, golden(t, "state-failures"), true)
	if len(col.canonical) != 0 {
		t.Fatalf("a retained state with an unsynced clock has no trustworthy age; wrote %v", col.temps())
	}
}

func TestRejects(t *testing.T) {
	ok := string(golden(t, "state-ok"))
	one := func(position, temp string) string {
		return `{"device_id":"hot-water-cylinder","timestamp":"2026-11-02T21:06:26Z","clock_synced":true,"sensors":[{"position":"` +
			position + `","temp_c":` + temp + `,"error":null}]}`
	}
	cases := []struct {
		name, topic, payload string
		// registers: the message still names a valid probe, so it is
		// registered even though nothing is written.
		registers bool
	}{
		{"device_id differs from topic", base + "/other/state", ok, false},
		{"bad device_id in topic", base + "/Bad.Id/state", ok, false},
		{"other prefix", "test/water/hot/tanktemp/hot-water-cylinder/state", ok, false},
		{"deeper topic", base + "/hot-water-cylinder/x/state", ok, false},
		// tanktemp's raw meter topic shares the base; it is not a probe state.
		{"meter topic", base + "/meter", ok, false},
		{"not json", stateTopic, "{", false},
		{"bad position", stateTopic, one("Top.x", "60"), false},
		{"far out of range", stateTopic, one("top", "300"), true},
		{"just below the DS18B20 range", stateTopic, one("top", "-55.0625"), true},
		{"just above the DS18B20 range", stateTopic, one("top", "125.0625"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, store, col, _ := mk(t, okSweep.Add(5*time.Second))
			a.HandleMessage(tc.topic, []byte(tc.payload), false)
			if len(col.canonical) != 0 {
				t.Fatalf("wrote %v", col.temps())
			}
			want := 0
			if tc.registers {
				want = 1
			}
			if n := len(store.Devices()); n != want {
				t.Errorf("registered %d devices, want %d", n, want)
			}
		})
	}
}

// The DS18B20's rated range is inclusive at both ends.
func TestRangeEdgesAccepted(t *testing.T) {
	for _, v := range []string{"-55", "125"} {
		t.Run(v, func(t *testing.T) {
			a, _, _, col, _ := mk(t, okSweep.Add(5*time.Second))
			a.HandleMessage(stateTopic, sweepMsg(okSweep, "true", "28-a", v), false)
			if n := len(col.temps()[topID]); n != 1 {
				t.Fatalf("%s °C: %d readings, want 1", v, n)
			}
		})
	}
}

func TestOfflineMarksProbesOffline(t *testing.T) {
	for _, name := range []string{"lwt", "status-shutdown"} {
		t.Run(name, func(t *testing.T) {
			a, engine, store, _, clock := mk(t, okSweep.Add(5*time.Second))
			a.HandleMessage(stateTopic, golden(t, "state-ok"), false)
			a.HandleMessage(statusTopic, golden(t, name), true)
			clock.Advance(31 * time.Second)
			engine.Tick()
			for id, d := range store.Devices() {
				if d.Availability != model.AvailabilityOffline {
					t.Errorf("%s availability = %q, want offline", id, d.Availability)
				}
			}
		})
	}
}

func TestOnlineStatusChangesNothing(t *testing.T) {
	for _, name := range []string{"status-startup", "status-heartbeat"} {
		t.Run(name, func(t *testing.T) {
			a, _, store, col, _ := mk(t, okSweep.Add(5*time.Second))
			a.HandleMessage(statusTopic, golden(t, name), true)
			// Publisher health (unexpected ROMs, startup problems) never
			// creates devices.
			if n := len(store.Devices()); n != 0 {
				t.Errorf("status created %d devices", n)
			}
			if len(col.canonical) != 0 {
				t.Errorf("status wrote readings")
			}
		})
	}
}

// The data-line fault from tanktemp's STATEHOUSE.md: good, bus_low,
// not_present, good. Only the two good sweeps write anything.
func TestDataLineFault(t *testing.T) {
	// cyl.left, cyl.middle and cyl.right are not in cfg(), so they resolve
	// as unclassified. That doesn't matter here: this is about what gets
	// written, not how the probes are classified.
	start := time.Date(2026, 11, 2, 16, 51, 0, 0, time.UTC)
	a, _, _, col, clock := mk(t, start)
	sweep := func(i int, vals [3]string, errCode string) {
		ts := start.Add(time.Duration(i) * 30 * time.Second)
		clock.Set(ts.Add(4 * time.Second))
		p := fmt.Sprintf(`{"device_id":"cyl","timestamp":%q,"clock_synced":true,"sweep_ms":4000,"sensors":[`, ts.Format(time.RFC3339))
		for j, pos := range []string{"left", "middle", "right"} {
			if j > 0 {
				p += ","
			}
			e := "null"
			if errCode != "" {
				e = fmt.Sprintf("%q", errCode)
			}
			p += fmt.Sprintf(`{"position":%q,"order":%d,"height_mm":null,"rom":"28-00000000000%d","temp_c":%s,"raw_c":%s,"offset_c":0,"error":%s,"suspect":null}`,
				pos, j+1, j, vals[j], vals[j], e)
		}
		a.HandleMessage(base+"/cyl/state", []byte(p+"]}"), false)
	}
	sweep(0, [3]string{"20.5625", "20.3125", "20.25"}, "")
	sweep(1, [3]string{"null", "null", "null"}, "bus_low")
	sweep(2, [3]string{"null", "null", "null"}, "not_present")
	sweep(3, [3]string{"20.5625", "20.25", "20.1875"}, "")

	// Exactly the two good sweeps' values, in order: nothing for the bad
	// ones, never 0.
	want := map[string][]float64{
		"cyl.left":   {20.5625, 20.5625},
		"cyl.middle": {20.3125, 20.25},
		"cyl.right":  {20.25, 20.1875},
	}
	got := map[string][]float64{}
	for _, ev := range col.canonical {
		if ev.Attribute == "temperature_c" {
			got[ev.Identity.Primary] = append(got[ev.Identity.Primary], ev.Value.(float64))
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("written = %v, want %v", got, want)
	}
}

// sweepMsg builds a one-cylinder state message. synced is the raw JSON for
// clock_synced ("true", "false"), or "" to leave the key out.
func sweepMsg(ts time.Time, synced string, rom string, tempC string) []byte {
	p := `{"device_id":"hot-water-cylinder","timestamp":"` + ts.Format(time.RFC3339) + `",`
	if synced != "" {
		p += `"clock_synced":` + synced + `,`
	}
	p += `"sweep_ms":4000,"sensors":[{"position":"top","order":1,"height_mm":1500,"rom":"` + rom +
		`","temp_c":` + tempC + `,"raw_c":` + tempC + `,"offset_c":0,"error":null,"suspect":null}]}`
	return []byte(p)
}

const topID = "probe_hot-water-cylinder_top"

func availability(t *testing.T, store *state.Store, id string) model.Availability {
	t.Helper()
	d, ok := store.Devices()[id]
	if !ok {
		t.Fatalf("%s not registered", id)
	}
	return d.Availability
}

// A clock that jumped forward and was then corrected must not stop the
// cylinder's readings: the future sweep is re-stamped, and the corrected
// sweeps after it are written.
func TestFutureTimestampDoesNotPoisonReplayGuard(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	a, _, _, col, clock := mk(t, now)
	a.HandleMessage(stateTopic, sweepMsg(now.Add(6*time.Hour), "true", "28-a", "60"), false)
	clock.Advance(30 * time.Second)
	a.HandleMessage(stateTopic, sweepMsg(clock.Now(), "true", "28-a", "61"), false)

	if got := col.temps()[topID]; len(got) != 2 {
		t.Fatalf("top = %v, want both sweeps written", got)
	}
	if ts := col.canonical[0].Timestamp; !ts.Equal(now) {
		t.Errorf("future sweep stamped %v, want the receive time %v", ts, now)
	}
}

// A sweep older than the last one written is still new: only an exact
// repeat is a replay.
func TestOlderSweepIsNotAReplay(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	a, _, _, col, _ := mk(t, now)
	a.HandleMessage(stateTopic, sweepMsg(now.Add(60*time.Second), "true", "28-a", "60"), false)
	a.HandleMessage(stateTopic, sweepMsg(now, "true", "28-a", "61"), false)
	if got := col.temps()[topID]; len(got) != 2 {
		t.Fatalf("top = %v, want both sweeps written", got)
	}
}

// WIRE.md has every key always present; a missing clock_synced is treated
// as unsynced.
func TestClockSyncedAbsent(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	sweep := now.Add(-10 * time.Second)

	t.Run("live takes the receive time", func(t *testing.T) {
		a, _, _, col, _ := mk(t, now)
		a.HandleMessage(stateTopic, sweepMsg(sweep, "", "28-a", "60"), false)
		if len(col.canonical) != 1 || !col.canonical[0].Timestamp.Equal(now) {
			t.Fatalf("got %v, want one reading at %v", col.canonical, now)
		}
	})
	t.Run("retained is dropped", func(t *testing.T) {
		a, _, _, col, _ := mk(t, now)
		a.HandleMessage(stateTopic, sweepMsg(sweep, "", "28-a", "60"), true)
		if len(col.canonical) != 0 {
			t.Fatalf("wrote %v", col.temps())
		}
	})
}

func TestUnparseableSyncedTimestamp(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	msg := []byte(`{"device_id":"hot-water-cylinder","timestamp":"yesterday","clock_synced":true,"sensors":[{"position":"top","rom":"28-a","temp_c":60,"error":null}]}`)

	a, _, _, col, _ := mk(t, now)
	a.HandleMessage(stateTopic, msg, false)
	if len(col.canonical) != 1 || !col.canonical[0].Timestamp.Equal(now) {
		t.Fatalf("live: got %v, want one reading at the receive time", col.canonical)
	}
	a, _, _, col, _ = mk(t, now)
	a.HandleMessage(stateTopic, msg, true)
	if len(col.canonical) != 0 {
		t.Fatalf("retained: wrote %v", col.temps())
	}
}

// Probes come back online from readings, never from HEARTBEAT.
func TestBackOnlineOnlyFromReadings(t *testing.T) {
	a, engine, store, _, clock := mk(t, okSweep.Add(5*time.Second))
	a.HandleMessage(stateTopic, golden(t, "state-ok"), false)
	if got := availability(t, store, topID); got != model.AvailabilityOnline {
		t.Fatalf("after state-ok: %q, want online", got)
	}

	a.HandleMessage(statusTopic, golden(t, "status-shutdown"), true)
	clock.Advance(31 * time.Second)
	engine.Tick()
	if got := availability(t, store, topID); got != model.AvailabilityOffline {
		t.Fatalf("after shutdown: %q, want offline", got)
	}

	a.HandleMessage(statusTopic, golden(t, "status-heartbeat"), false)
	engine.Tick()
	if got := availability(t, store, topID); got != model.AvailabilityOffline {
		t.Fatalf("after heartbeat: %q, want still offline (HEARTBEAT is the publisher, not a probe)", got)
	}

	clock.Advance(30 * time.Second)
	a.HandleMessage(stateTopic, sweepMsg(clock.Now(), "true", "28-0000117287e6", "60"), false)
	if got := availability(t, store, topID); got != model.AvailabilityOnline {
		t.Fatalf("after a fresh sweep: %q, want online", got)
	}
}

// On a statehouse restart the retained LWT can arrive before the retained
// (stale) state. The probes must still end up offline, not unknown.
func TestRetainedLWTBeforeStaleState(t *testing.T) {
	a, engine, store, col, clock := mk(t, okSweep.Add(24*time.Hour))
	a.HandleMessage(statusTopic, golden(t, "lwt"), true)
	a.HandleMessage(stateTopic, golden(t, "state-ok"), true)
	clock.Advance(31 * time.Second)
	engine.Tick()

	if len(col.canonical) != 0 {
		t.Fatalf("a day-old retained state wrote %v", col.temps())
	}
	for _, id := range []string{topID, "probe_hot-water-cylinder_bottom"} {
		if got := availability(t, store, id); got != model.AvailabilityOffline {
			t.Errorf("%s: %q, want offline", id, got)
		}
	}
}

// The identity is the position, not the ROM: a probe replaced in place
// continues its series, and the swap is logged.
func TestROMSwapKeepsIdentity(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	store := state.NewStore()
	clock := testutil.NewFakeClock(now)
	engine := state.NewEngine(cfg(), store, clock)
	col := &collector{}
	engine.AddCanonicalSink(col)
	logs := &captureHandler{}
	a := New(engine, base, slog.New(logs))

	a.HandleMessage(stateTopic, sweepMsg(now, "true", "28-old", "60"), false)
	clock.Advance(30 * time.Second)
	a.HandleMessage(stateTopic, sweepMsg(clock.Now(), "true", "28-new", "61"), false)

	if got := col.temps()[topID]; len(got) != 2 {
		t.Fatalf("top = %v, want both readings under the same device", got)
	}
	if n := len(store.Devices()); n != 1 {
		t.Errorf("devices = %d, want 1", n)
	}
	if !logs.has("tanktemp probe replaced") {
		t.Error("ROM swap was not logged")
	}
}

type captureHandler struct {
	mu    sync.Mutex
	msgs  []string
	attrs []map[string]string // one per message, same order
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = append(h.msgs, r.Message)
	m := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()
		return true
	})
	h.attrs = append(h.attrs, m)
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) has(msg string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.msgs {
		if m == msg {
			return true
		}
	}
	return false
}

func (h *captureHandler) count(msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.msgs {
		if m == msg {
			n++
		}
	}
	return n
}

func mkLogged(t *testing.T, now time.Time) (*Adapter, *testutil.FakeClock, *captureHandler) {
	t.Helper()
	clock := testutil.NewFakeClock(now)
	engine := state.NewEngine(cfg(), state.NewStore(), clock)
	logs := &captureHandler{}
	return New(engine, base, slog.New(logs)), clock, logs
}

func sweepMsgMs(ts time.Time, sweepMs int) []byte {
	return []byte(fmt.Sprintf(`{"device_id":"hot-water-cylinder","timestamp":%q,"clock_synced":true,`+
		`"sweep_ms":%d,"sensors":[{"position":"top","order":1,"height_mm":1500,"rom":"28-a",`+
		`"temp_c":60,"raw_c":60,"offset_c":0,"error":null,"suspect":null}]}`,
		ts.Format(time.RFC3339), sweepMs))
}

// A sweep far slower than the usual ~4.4 s is the first sign of a bus held
// low (over 13 s while its probes read bus_low). It is logged when it starts
// and when it ends, not on every sweep. The lines name no topic: sweep_ms
// covers both cylinders.
func TestSlowSweepLoggedOnTransition(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	a, clock, logs := mkLogged(t, now)

	a.HandleMessage(stateTopic, sweepMsgMs(clock.Now(), 4400), false)
	if logs.count(msgSweepSlow) != 0 {
		t.Fatal("a normal sweep was logged as slow")
	}
	clock.Advance(30 * time.Second)
	a.HandleMessage(stateTopic, sweepMsgMs(clock.Now(), 13700), false)
	clock.Advance(30 * time.Second)
	a.HandleMessage(stateTopic, sweepMsgMs(clock.Now(), 13900), false)
	if n := logs.count(msgSweepSlow); n != 1 {
		t.Fatalf("slow sweep logged %d times, want once", n)
	}
	clock.Advance(30 * time.Second)
	a.HandleMessage(stateTopic, sweepMsgMs(clock.Now(), 4300), false)
	if n := logs.count(msgSweepNormal); n != 1 {
		t.Fatalf("recovery logged %d times, want once", n)
	}
	for _, m := range []string{msgSweepSlow, msgSweepNormal} {
		if _, ok := logs.first(m)["topic"]; ok {
			t.Errorf("%q names a topic, but sweep_ms is publisher-wide", m)
		}
	}
}

// An absent sweep_ms (an older tanktemp) is not a slow sweep.
func TestSweepMsAbsentIgnored(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	a, _, logs := mkLogged(t, now)
	p := `{"device_id":"hot-water-cylinder","timestamp":"` + now.Format(time.RFC3339) +
		`","clock_synced":true,"sensors":[]}`
	a.HandleMessage(stateTopic, []byte(p), false)
	if logs.count(msgSweepSlow)+logs.count(msgSweepNormal) != 0 {
		t.Fatal("absent sweep_ms was logged")
	}
}

// unexpected (a probe swapped or added) and startup_problems are logged when
// they change, not on every HEARTBEAT; an LWT, which carries neither, leaves
// them as they were.
func TestStatusHealthLoggedOnChange(t *testing.T) {
	now := time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC)
	a, _, logs := mkLogged(t, now)

	hb := golden(t, "status-heartbeat") // unexpected: one ROM
	a.HandleMessage(statusTopic, hb, true)
	a.HandleMessage(statusTopic, hb, false)
	if n := logs.count(msgUnexpected); n != 1 {
		t.Fatalf("unexpected logged %d times, want once", n)
	}
	a.HandleMessage(statusTopic, golden(t, "lwt"), false)
	a.HandleMessage(statusTopic, hb, false)
	if n := logs.count(msgUnexpected); n != 1 {
		t.Fatalf("after an LWT, unexpected logged %d times, want still once", n)
	}

	problems := `{"online":true,"event":"STARTUP","ready":true,"unexpected":[],"startup_problems":[{"rom":null,"code":"w1_bus_missing","message":"no 1-Wire bus on GPIO17"}]}`
	a.HandleMessage(statusTopic, []byte(problems), false)
	if logs.count(msgUnexpectedCleared) != 1 {
		t.Error("unexpected clearing was not logged")
	}
	if logs.count(msgStartupProblems) != 1 {
		t.Error("startup problems were not logged")
	}
	clean := `{"online":true,"event":"HEARTBEAT","ready":true,"unexpected":[],"startup_problems":[]}`
	a.HandleMessage(statusTopic, []byte(clean), false)
	a.HandleMessage(statusTopic, []byte(clean), false)
	if n := logs.count(msgStartupCleared); n != 1 {
		t.Errorf("startup problems cleared logged %d times, want once", n)
	}
	if n := logs.count(msgUnexpectedCleared); n != 1 {
		t.Errorf("unexpected cleared logged %d times, want once", n)
	}
}

// A clean first status logs nothing: there is no change to report.
func TestCleanFirstStatusSilent(t *testing.T) {
	a, _, logs := mkLogged(t, time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC))
	clean := `{"online":true,"event":"HEARTBEAT","ready":true,"unexpected":[],"startup_problems":[]}`
	a.HandleMessage(statusTopic, []byte(clean), true)
	for _, m := range []string{msgUnexpected, msgUnexpectedCleared, msgStartupProblems, msgStartupCleared} {
		if logs.count(m) != 0 {
			t.Errorf("%q logged for a clean status", m)
		}
	}
}

// STARTUP carries unexpected: null (no sweep yet), which is unknown rather
// than empty, so it doesn't clear a set already logged.
func TestStartupNullUnexpectedLeavesItAlone(t *testing.T) {
	a, _, logs := mkLogged(t, time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC))
	a.HandleMessage(statusTopic, golden(t, "status-heartbeat"), true)
	a.HandleMessage(statusTopic, golden(t, "status-startup"), false)
	if logs.count(msgUnexpectedCleared) != 0 {
		t.Error("a null unexpected was taken as cleared")
	}
	if logs.count(msgStartupProblems) != 1 {
		t.Error("the startup golden's problems were not logged")
	}
}

func (h *captureHandler) first(msg string) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, m := range h.msgs {
		if m == msg {
			return h.attrs[i]
		}
	}
	return nil
}

func (h *captureHandler) all(msg string) []map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]string
	for i, m := range h.msgs {
		if m == msg {
			out = append(out, h.attrs[i])
		}
	}
	return out
}

// cylMsg builds a state message for cylinder id with one probe per entry of
// errs: "" is a good reading, anything else that probe's error code.
func cylMsg(id string, ts time.Time, sweepMs int, errs ...string) []byte {
	p := fmt.Sprintf(`{"device_id":%q,"timestamp":%q,"clock_synced":true,"sweep_ms":%d,"sensors":[`,
		id, ts.Format(time.RFC3339), sweepMs)
	for i, e := range errs {
		if i > 0 {
			p += ","
		}
		temp, code := "60", "null"
		if e != "" {
			temp, code = "null", fmt.Sprintf("%q", e)
		}
		p += fmt.Sprintf(`{"position":"p%d","order":%d,"height_mm":null,"rom":"28-%d","temp_c":%s,`+
			`"raw_c":%s,"offset_c":0,"error":%s,"suspect":null}`, i+1, i+1, i, temp, temp, code)
	}
	return []byte(p + "]}")
}

const (
	leftTopic  = base + "/left/state"
	rightTopic = base + "/right/state"
)

// The durable signal for a blind cylinder: the set of probes in error,
// logged per cylinder when it changes. For a bus held low that is the onset
// (all bus_low), one change (all not_present) and the recovery.
func TestProbeErrorsLoggedOnChange(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	a, clock, logs := mkLogged(t, now)
	step := func(right ...string) {
		a.HandleMessage(leftTopic, cylMsg("left", clock.Now(), 4400, "", ""), false)
		a.HandleMessage(rightTopic, cylMsg("right", clock.Now(), 4400, right...), false)
		clock.Advance(30 * time.Second)
	}
	step("", "")
	step("bus_low", "bus_low")
	step("bus_low", "bus_low")
	step("not_present", "not_present")
	step("not_present", "not_present")
	step("", "")
	step("", "")

	failing := logs.all(msgProbeErrors)
	if len(failing) != 2 {
		t.Fatalf("probe errors logged %d times, want 2 (onset, then the code change)", len(failing))
	}
	for _, f := range failing {
		if f["cylinder"] != "right" {
			t.Errorf("probe errors name cylinder %q, want right", f["cylinder"])
		}
	}
	if got := failing[0]["errors"]; got != "[p1:bus_low p2:bus_low]" {
		t.Errorf("onset errors = %s", got)
	}
	cleared := logs.all(msgProbeErrorsCleared)
	if len(cleared) != 1 || cleared[0]["cylinder"] != "right" {
		t.Fatalf("cleared = %v, want once, for right", cleared)
	}
}

// paho runs handlers concurrently (SetOrderMatters(false)), so both
// cylinders' messages from one slow sweep may be handled at once, in either
// order. The slow line is logged exactly once.
func TestSlowSweepConcurrentCylinders(t *testing.T) {
	for i := 0; i < 50; i++ {
		now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
		a, _, logs := mkLogged(t, now)
		var wg sync.WaitGroup
		for _, m := range []struct {
			topic, id string
		}{{leftTopic, "left"}, {rightTopic, "right"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a.HandleMessage(m.topic, cylMsg(m.id, now, 13700, ""), false)
			}()
		}
		wg.Wait()
		if n := logs.count(msgSweepSlow); n != 1 {
			t.Fatalf("run %d: slow logged %d times, want once", i, n)
		}
	}
}

// A slow sweep handled after a newer normal one is out of date: the flag
// follows the newer sweep, so no spurious slow/normal pair is logged. The
// same holds per cylinder for probe errors.
func TestOutOfOrderSweepIgnored(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	a, _, logs := mkLogged(t, now)
	a.HandleMessage(rightTopic, cylMsg("right", now.Add(30*time.Second), 4400, ""), false)
	a.HandleMessage(rightTopic, cylMsg("right", now, 13700, "bus_low"), false)
	if n := logs.count(msgSweepSlow) + logs.count(msgProbeErrors); n != 0 {
		t.Fatalf("an older sweep handled late was logged (%d lines)", n)
	}
}

// A clock corrected backwards by more than staleAfter is a new time base,
// not an out-of-order sweep, so it is still checked.
func TestClockCorrectionStillChecked(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	a, clock, logs := mkLogged(t, now)
	// A synced timestamp may run up to staleAfter ahead; this one is ahead
	// by 60 s, then the clock steps back 10 min.
	a.HandleMessage(rightTopic, cylMsg("right", now.Add(60*time.Second), 4400, ""), false)
	clock.Advance(30 * time.Second)
	a.HandleMessage(rightTopic, cylMsg("right", now.Add(-10*time.Minute+30*time.Second), 13700, "bus_low"), false)
	if logs.count(msgSweepSlow) != 1 || logs.count(msgProbeErrors) != 1 {
		t.Fatalf("slow=%d errors=%d after a clock step back, want 1 each",
			logs.count(msgSweepSlow), logs.count(msgProbeErrors))
	}
}

// statehouse restarting mid-incident: the retained sweep, if still current,
// is written and so logged once; one older than staleAfter is not written
// and not logged.
func TestRestartMidIncident(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 5, 0, 0, time.UTC)

	a, _, logs := mkLogged(t, now)
	a.HandleMessage(rightTopic, cylMsg("right", now.Add(-20*time.Second), 13700, "bus_low"), true)
	if logs.count(msgSweepSlow) != 1 || logs.count(msgProbeErrors) != 1 {
		t.Errorf("current retained sweep: slow=%d errors=%d, want 1 each",
			logs.count(msgSweepSlow), logs.count(msgProbeErrors))
	}

	a, _, logs = mkLogged(t, now)
	a.HandleMessage(rightTopic, cylMsg("right", now.Add(-2*staleAfter), 13700, "bus_low"), true)
	if n := logs.count(msgSweepSlow) + logs.count(msgProbeErrors); n != 0 {
		t.Errorf("stale retained sweep logged %d lines, want none", n)
	}
}

const (
	problemsA = `[{"rom":null,"code":"w1_bus_missing","message":"no 1-Wire bus on GPIO17"}]`
	problemsB = `[{"rom":"28-0000117287e6","code":"parasite_power","message":"28-0000117287e6 is in parasite-power mode"}]`
)

func statusMsg(event, problems string) []byte {
	return []byte(`{"online":true,"event":"` + event + `","ready":true,"unexpected":[],"startup_problems":` + problems + `}`)
}

// startup_problems is keyed on code and rom: a reworded message is not a
// change. A STARTUP with different problems is logged, and so is a STARTUP
// with the same ones, since tanktemp restarting with a problem still there
// is worth one line. A HEARTBEAT repeating them is not.
func TestStartupProblemsChanges(t *testing.T) {
	a, _, logs := mkLogged(t, time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC))
	a.HandleMessage(statusTopic, statusMsg("STARTUP", problemsA), false)
	a.HandleMessage(statusTopic, statusMsg("HEARTBEAT", problemsA), false)
	reworded := `[{"rom":null,"code":"w1_bus_missing","message":"no 1-Wire bus on GPIO 17"}]`
	a.HandleMessage(statusTopic, statusMsg("HEARTBEAT", reworded), false)
	if n := logs.count(msgStartupProblems); n != 1 {
		t.Fatalf("after STARTUP and two HEARTBEATs: logged %d times, want once", n)
	}
	a.HandleMessage(statusTopic, statusMsg("STARTUP", problemsB), false)
	if n := logs.count(msgStartupProblems); n != 2 {
		t.Fatalf("STARTUP with different problems: logged %d times, want 2", n)
	}
	a.HandleMessage(statusTopic, statusMsg("STARTUP", problemsB), false)
	if n := logs.count(msgStartupProblems); n != 3 {
		t.Fatalf("STARTUP with the same problems: logged %d times, want 3", n)
	}
}

func failedMsg(event, failed string) []byte {
	return []byte(`{"online":true,"event":"` + event + `","ready":true,"sensors_ok":5,"sensors_failed":` + failed +
		`,"unexpected":[],"startup_problems":[]}`)
}

// sensors_failed holds for the whole of a fault, where sweep_ms only marks
// its start. Logged when it changes; null (before the first sweep, or the
// LWT) changes nothing; a clean first status logs nothing.
func TestSensorsFailedLoggedOnChange(t *testing.T) {
	a, _, logs := mkLogged(t, time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC))
	a.HandleMessage(statusTopic, failedMsg("HEARTBEAT", "0"), true)
	a.HandleMessage(statusTopic, failedMsg("STARTUP", "null"), false)
	if logs.count(msgSensorsFailed)+logs.count(msgSensorsFailedCleared) != 0 {
		t.Fatal("0 or null was logged")
	}
	a.HandleMessage(statusTopic, failedMsg("HEARTBEAT", "5"), false)
	a.HandleMessage(statusTopic, failedMsg("HEARTBEAT", "5"), false)
	a.HandleMessage(statusTopic, golden(t, "lwt"), false)
	a.HandleMessage(statusTopic, failedMsg("HEARTBEAT", "5"), false)
	if n := logs.count(msgSensorsFailed); n != 1 {
		t.Fatalf("sensors_failed 5 logged %d times, want once", n)
	}
	a.HandleMessage(statusTopic, failedMsg("HEARTBEAT", "0"), false)
	a.HandleMessage(statusTopic, failedMsg("HEARTBEAT", "0"), false)
	if n := logs.count(msgSensorsFailedCleared); n != 1 {
		t.Fatalf("back to 0 logged %d times, want once", n)
	}
}
