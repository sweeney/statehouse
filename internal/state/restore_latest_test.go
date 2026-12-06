package state

import (
	"sync"
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/testutil"
)

// #111: after a restart statehouse knows its devices (configured, or from
// the z2m bridge list) before their first reading, and republished them
// with an empty latest over the last good retained message. RestoreLatest
// seeds that last reading back, for quiet sensors only, and never over a
// real reading.
func mkRestoreEngine(t *testing.T) (*Engine, *Store, *collector, *testutil.FakeClock) {
	t.Helper()
	cfg := config.Default()
	cfg.Devices = map[string]config.DeviceConfig{
		"office_climate": {Scheme: "zigbee", Primary: "0xc1", Class: "environmental_sensor", DisplayName: "Office climate"},
		"office_alarm":   {Scheme: "zigbee", Primary: "0xa1", Class: "fire_alarm", DisplayName: "Office alarm"},
		"fridge_probe":   {Scheme: "tanktemp", Primary: "fridge.top", Class: "appliance_probe", DisplayName: "Fridge probe"},
		"kitchen_kettle": {Scheme: "zigbee", Primary: "0xk1", Class: "short_burst_power_device", DisplayName: "Kettle"},
		"house_meter":    {Scheme: "meter", Primary: "m1", Class: "energy_meter", DisplayName: "Meter"},
	}
	store := NewStore()
	clock := testutil.NewFakeClock(time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC))
	e := NewEngine(cfg, store, clock)
	col := &collector{}
	e.AddDerivedSink(col)
	e.AddCanonicalSink(col)
	return e, store, col, clock
}

func TestRestoreLatestSeedsAQuietSensorWithNoReading(t *testing.T) {
	e, store, col, clock := mkRestoreEngine(t)
	e.EnsureDiscovered(zid("0xc1", "office_climate"), "zigbee2mqtt/bridge/devices")
	col.canonical, col.derived = nil, nil // discovery's own events aren't the restore's
	seen := clock.Now().Add(-90 * time.Minute)
	if !e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), HumidityPct: ptr(48.0), LastSeen: seen}) {
		t.Fatal("RestoreLatest refused a quiet sensor with no reading")
	}
	d, _ := store.Get("office_climate")
	if d.Latest.TemperatureC == nil || *d.Latest.TemperatureC != 19.5 || !d.Latest.LastSeen.Equal(seen) {
		t.Fatalf("latest = %+v, want 19.5 °C last seen %v (its own time, not now)", d.Latest, seen)
	}
	if len(col.canonical) != 0 || len(col.derived) != 0 {
		t.Errorf("restoring emitted %d canonical and %d derived events; want none (not a reading)", len(col.canonical), len(col.derived))
	}
	if d.Activity.State != model.ActivityUnknown && d.Activity.State != "" {
		t.Errorf("activity %q after a restore; a restore is not a sign of life", d.Activity.State)
	}
}

func TestRestoreLatestNeverOverwritesAReading(t *testing.T) {
	e, store, _, clock := mkRestoreEngine(t)
	now := clock.Now()
	e.IngestReading(zid("0xc1", "office_climate"), "zigbee2mqtt/office_climate",
		model.Reading{Timestamp: now, TemperatureC: ptr(21.0)})
	if e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), LastSeen: now.Add(-time.Hour)}) {
		t.Error("RestoreLatest accepted over a real reading")
	}
	if d, _ := store.Get("office_climate"); *d.Latest.TemperatureC != 21.0 || !d.Latest.LastSeen.Equal(now) {
		t.Errorf("latest = %+v, want the real reading kept", d.Latest)
	}
}

func TestRestoreLatestOnlyForQuietSensorClasses(t *testing.T) {
	e, store, _, clock := mkRestoreEngine(t)
	seen := clock.Now().Add(-time.Minute)
	for _, c := range []struct {
		id    string
		ident model.DeviceIdentity
		want  bool
	}{
		{"office_alarm", zid("0xa1", "office_alarm"), true},
		{"fridge_probe", model.DeviceIdentity{Scheme: "tanktemp", Primary: "fridge.top"}, true},
		// A stale power figure would leak into the house electricity sums.
		{"kitchen_kettle", zid("0xk1", "kitchen_kettle"), false},
		{"house_meter", model.DeviceIdentity{Scheme: "meter", Primary: "m1"}, false},
	} {
		e.EnsureDiscovered(c.ident, "test")
		got := e.RestoreLatest(c.id, model.Latest{PowerW: ptr(2000.0), TemperatureC: ptr(4.0), LastSeen: seen})
		if got != c.want {
			t.Errorf("%s: restored %v, want %v", c.id, got, c.want)
		}
		if d, _ := store.Get(c.id); !c.want && !d.Latest.LastSeen.IsZero() {
			t.Errorf("%s: latest changed though refused", c.id)
		}
	}
}

func TestRestoreLatestRefusesUnknownOrEmpty(t *testing.T) {
	e, _, _, clock := mkRestoreEngine(t)
	if e.RestoreLatest("nope", model.Latest{TemperatureC: ptr(1.0), LastSeen: clock.Now()}) {
		t.Error("restored a device the store doesn't have")
	}
	e.EnsureDiscovered(zid("0xc1", "office_climate"), "test")
	if e.RestoreLatest("office_climate", model.Latest{}) {
		t.Error("restored a latest with no last_seen (nothing to restore)")
	}
}

// The seed's retained messages can arrive before the device is discovered
// (the zigbee bridge list comes on its own subscription): kept, and
// applied when the device is discovered.
func TestRestoreLatestBeforeDiscoveryAppliesAtDiscovery(t *testing.T) {
	e, store, _, clock := mkRestoreEngine(t)
	seen := clock.Now().Add(-90 * time.Minute)
	if e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), LastSeen: seen}) {
		t.Fatal("reported as restored before the device exists")
	}
	e.EnsureDiscovered(zid("0xc1", "office_climate"), "zigbee2mqtt/bridge/devices")
	d, _ := store.Get("office_climate")
	if d.Latest.TemperatureC == nil || *d.Latest.TemperatureC != 19.5 || !d.Latest.LastSeen.Equal(seen) {
		t.Fatalf("after discovery latest = %+v, want the seeded reading", d.Latest)
	}
}

// A restored latest is a placeholder: the first real reading replaces it
// whole, so a field the new reading lacks isn't shown as fresh.
func TestFirstRealReadingReplacesARestoredLatest(t *testing.T) {
	e, store, _, clock := mkRestoreEngine(t)
	e.EnsureDiscovered(zid("0xc1", "office_climate"), "test")
	e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), HumidityPct: ptr(48.0), LastSeen: clock.Now().Add(-time.Hour)})
	now := clock.Now()
	e.IngestReading(zid("0xc1", "office_climate"), "zigbee2mqtt/office_climate",
		model.Reading{Timestamp: now, TemperatureC: ptr(21.0)})
	d, _ := store.Get("office_climate")
	if d.Latest.HumidityPct != nil {
		t.Errorf("humidity %v from before the restart is shown as fresh (last_seen %v)", *d.Latest.HumidityPct, d.Latest.LastSeen)
	}
	if d.Latest.TemperatureC == nil || *d.Latest.TemperatureC != 21.0 || !d.Latest.LastSeen.Equal(now) {
		t.Errorf("latest = %+v, want the real reading", d.Latest)
	}
}

// tanktemp's review of #113: z2m's own retained replay (UndatedReplay:
// values, no LastSeen) can be handled before the seed, since paho runs
// each handler on its own goroutine. The seed must not overwrite those
// values with older ones; it takes only its last_seen, which matches the
// other order (seed first, replay merged into the placeholder).
func TestRestoreAfterAnUndatedReplayKeepsTheReplayedValues(t *testing.T) {
	e, store, _, clock := mkRestoreEngine(t)
	e.IngestReading(zid("0xc1", "office_climate"), "zigbee2mqtt/office_climate",
		model.Reading{Timestamp: clock.Now(), UndatedReplay: true, TemperatureC: ptr(21.0)})
	seen := clock.Now().Add(-3 * time.Hour)
	e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), HumidityPct: ptr(48.0), LastSeen: seen})
	d, _ := store.Get("office_climate")
	if d.Latest.TemperatureC == nil || *d.Latest.TemperatureC != 21.0 {
		t.Errorf("temperature %v, want the replayed 21.0 kept", d.Latest.TemperatureC)
	}
	if !d.Latest.LastSeen.Equal(seen) {
		t.Errorf("last_seen %v, want the seed's %v", d.Latest.LastSeen, seen)
	}
	if d.Latest.HumidityPct == nil || *d.Latest.HumidityPct != 48.0 {
		t.Errorf("humidity %v, want the seed's 48 where the replay had none", d.Latest.HumidityPct)
	}
}

// tanktemp's review of #113: a seed and its device's discovery on
// separate goroutines must never lose the seed, whichever goes first.
func TestRestoreAndDiscoveryRacingNeverLoseTheSeed(t *testing.T) {
	for round := range 200 {
		e, store, _, clock := mkRestoreEngine(t)
		seen := clock.Now().Add(-time.Hour)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), LastSeen: seen})
		}()
		go func() {
			defer wg.Done()
			e.EnsureDiscovered(zid("0xc1", "office_climate"), "zigbee2mqtt/bridge/devices")
		}()
		wg.Wait()
		if d, _ := store.Get("office_climate"); !d.Latest.LastSeen.Equal(seen) {
			t.Fatalf("round %d: the seed was lost (latest %+v)", round, d.Latest)
		}
	}
}

// tanktemp's review of #113: a restored old last_seen is now what turns
// the silence rule on for these devices. Ticking past it must not emit
// device events (only the house recompute's own).
func TestTickAfterAnOldRestoreEmitsNoDeviceEvents(t *testing.T) {
	e, _, col, clock := mkRestoreEngine(t)
	e.EnsureDiscovered(zid("0xc1", "office_climate"), "test")
	e.RestoreLatest("office_climate", model.Latest{TemperatureC: ptr(19.5), LastSeen: clock.Now().Add(-48 * time.Hour)})
	col.canonical, col.derived = nil, nil
	e.Tick()
	clock.Advance(time.Hour)
	e.Tick()
	for _, ev := range col.derived {
		if ev.DeviceID != "" {
			t.Errorf("device event %s for %s after an old restore", ev.Type, ev.DeviceID)
		}
	}
	if len(col.canonical) != 0 {
		t.Errorf("%d canonical events from ticking a restored device", len(col.canonical))
	}
}
