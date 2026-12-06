package washhouse

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/device"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/state"
	"github.com/sweeney/statehouse/internal/testutil"
)

const (
	left  = "hot_water_cylinder_left"
	right = "hot_water_cylinder_right"
)

func (r *rig) configure(primaries ...string) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for _, p := range primaries {
		r.f.configured[p] = true
	}
}

func (r *rig) readings(primary string) []model.Reading {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	return append([]model.Reading(nil), r.f.readings[primary]...)
}

func (r *rig) availability(primary string) model.Availability {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	return r.f.avail[primary]
}

func (r *rig) tank(b []byte, ret bool) {
	var head struct {
		DeviceID string `json:"device_id"`
	}
	mustJSON(r.t, b, &head)
	r.a.HandleMessage(base+"/tank/"+head.DeviceID, b, ret)
}

// A device the devices namespace doesn't have is never reported: it would
// get a sticky derived id and no class. Logged once.
func TestUnconfiguredDeviceNotReported(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.online()
	r.state(golden(t, "state-draw.golden"), true)
	r.state(stateMsg(t, at(time.Hour), nil), false)
	r.tank(golden(t, "tank-cooling.golden"), true)
	if n := len(r.readings(systemPrimary)) + len(r.readings(right)); n != 0 {
		t.Fatalf("%d readings for unconfigured devices", n)
	}
	if n := r.logs.count(msgNotConfigured); n != 2 {
		t.Errorf("not-configured logged %d times, want once per device (2)", n)
	}
	// Once configured (a SIGHUP), it is reported.
	r.configure(right)
	r.tank(golden(t, "tank-fault.golden"), false)
	if len(r.readings(right)) != 1 {
		t.Error("configured cylinder not reported")
	}
}

func TestSystemDevice(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary)
	r.online()
	r.state(golden(t, "state-draw.golden"), true)
	rs := r.readings(systemPrimary)
	if len(rs) != 1 {
		t.Fatalf("readings = %d", len(rs))
	}
	s := rs[0].HotWaterSystem
	if s == nil || *s.StoredKWh != 21.79 || *s.UsableL40Low != 303.45 || *s.LowHotWater != false || s.Partial != nil {
		t.Fatalf("snapshot = %+v", s)
	}
	if want := time.Date(2001, 1, 1, 0, 17, 43, 0, time.UTC); !rs[0].Timestamp.Equal(want) {
		t.Errorf("timestamp %v, want the State's %v", rs[0].Timestamp, want)
	}

	// The same figures again, under the heartbeat: not written. The
	// golden's draw keeps the system drawing since its first litre (t0),
	// so the system state is unchanged too.
	gs, err := wire.DecodeState(golden(t, "state-draw.golden"))
	if err != nil {
		t.Fatal(err)
	}
	r.f.set(at(time.Hour + 30*time.Second))
	r.state(stateMsg(t, at(8*time.Minute), gs.ActiveDraw), false)
	if n := len(r.readings(systemPrimary)); n != 1 {
		t.Errorf("readings = %d after an unchanged State, want 1", n)
	}
	// The heartbeat.
	r.f.set(at(time.Hour + systemHeartbeat + time.Minute))
	r.state(stateMsg(t, at(9*time.Minute), gs.ActiveDraw), false)
	if n := len(r.readings(systemPrimary)); n != 2 {
		t.Errorf("readings = %d past the heartbeat, want 2", n)
	}

	// A blind cylinder: the totals go null, never kept, and the partial is
	// its own object.
	r.state(golden(t, "state-partial.golden"), false)
	rs = r.readings(systemPrimary)
	p := rs[len(rs)-1].HotWaterSystem
	if p.StoredKWh != nil || p.UsableL40 != nil || p.Partial == nil || p.Partial.UsableL40Low != 261.214 ||
		len(p.Partial.Missing) != 1 || p.Partial.Missing[0] != right {
		t.Errorf("partial snapshot = %+v / %+v", p, p.Partial)
	}
}

func TestSystemContinuousFlow(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary)
	r.online()
	s, err := wire.DecodeState(golden(t, "state-draw.golden"))
	if err != nil {
		t.Fatal(err)
	}
	s.Meter.ContinuousFlow = &wire.ContinuousFlow{Since: wt(t0), Last: wt(at(time.Minute)), Litres: 3, FlowLPerMin: 0.4}
	b, err := wire.EncodeState(s)
	if err != nil {
		t.Fatal(err)
	}
	r.state(b, false)
	cf := r.readings(systemPrimary)[0].HotWaterSystem.ContinuousFlow
	if cf == nil || cf.Litres != 3 || !cf.Since.Equal(t0) {
		t.Errorf("continuous_flow = %+v", cf)
	}
}

func TestCylinderDevice(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(right)
	r.online()
	r.tank(golden(t, "tank-cooling.golden"), true)
	rs := r.readings(right)
	if len(rs) != 1 {
		t.Fatalf("readings = %d", len(rs))
	}
	c := rs[0].HotWaterCylinder
	if c == nil || c.State != "cooling" || *c.StoredKWh != 8.315 || c.Fault != nil {
		t.Fatalf("snapshot = %+v", c)
	}
	sweep := time.Date(2001, 1, 1, 0, 36, 32, 0, time.UTC)
	if !rs[0].Timestamp.Equal(sweep) || rs[0].UndatedReplay {
		t.Errorf("timestamp %v (undated %t), want the sweep's %v", rs[0].Timestamp, rs[0].UndatedReplay, sweep)
	}

	// The same sweep republished with a later washhouse timestamp: not
	// written, since freshness is the sweep's.
	tk, _ := wire.DecodeTank(golden(t, "tank-cooling.golden"))
	tk.Timestamp = wt(sweep.Add(20 * time.Second))
	b, _ := wire.EncodeTank(tk)
	r.tank(b, false)
	if n := len(r.readings(right)); n != 1 {
		t.Errorf("readings = %d after a re-send of the same sweep, want 1", n)
	}
	// A new sweep is.
	tk.SweepAt = &wire.Time{Time: sweep.Add(30 * time.Second)}
	b, _ = wire.EncodeTank(tk)
	r.tank(b, false)
	if n := len(r.readings(right)); n != 2 {
		t.Errorf("readings = %d after a new sweep, want 2", n)
	}
}

// No sweep yet: the figures are recorded, but say nothing about now.
func TestCylinderWithoutSweepUndated(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(left)
	r.tank(golden(t, "tank-unknown.golden"), true)
	rs := r.readings(left)
	if len(rs) != 1 || !rs[0].UndatedReplay || rs[0].HotWaterCylinder.SweepAt != nil {
		t.Errorf("readings = %+v", rs)
	}
}

// A cylinder declared lost is logged once, naming the error codes; its
// restoration once. The device stays reported throughout.
func TestCylinderLostAndRestored(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(right)
	r.online()
	r.tank(golden(t, "tank-fault.golden"), true)
	r.tank(golden(t, "tank-fault.golden"), true) // a reconnect's replay
	if r.logs.count(msgCylinderLost) != 1 || r.logs.attr(msgCylinderLost, "errors") != "not_present=5" ||
		r.logs.attr(msgCylinderLost, "reason") != "probes" {
		t.Errorf("lost logs = %v", r.logs.all())
	}
	c := r.readings(right)[0].HotWaterCylinder
	if c.Fault == nil || c.Fault.LostAt == nil || c.StoredKWh != nil {
		t.Errorf("blind cylinder = %+v", c)
	}
	if r.availability(right) != model.AvailabilityOnline {
		t.Error("a blind cylinder must stay online")
	}
	r.tank(golden(t, "tank-cooling.golden"), false)
	if r.logs.count(msgCylinderBack) != 1 {
		t.Errorf("restored logged %d times", r.logs.count(msgCylinderBack))
	}
}

// Availability follows washhouse's status: offline on SHUTDOWN or LWT,
// keeping the figures; online again when online && ready.
func TestDeviceAvailabilityFollowsStatus(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary, right)
	r.online()
	r.state(golden(t, "state-draw.golden"), true)
	r.tank(golden(t, "tank-cooling.golden"), true)
	r.status(wire.LWT(), false)
	for _, p := range []string{systemPrimary, right} {
		if r.availability(p) != model.AvailabilityOffline {
			t.Errorf("%s = %s after LWT", p, r.availability(p))
		}
	}
	// Up but not ready: left alone.
	r.status(statusMsg(t, wire.StatusStartup, true, false, at(time.Hour)), false)
	if r.availability(right) != model.AvailabilityOffline {
		t.Errorf("right = %s after a not-ready STARTUP", r.availability(right))
	}
	r.status(statusMsg(t, wire.StatusHeartbeat, true, true, at(time.Hour)), false)
	for _, p := range []string{systemPrimary, right} {
		if r.availability(p) != model.AvailabilityOnline {
			t.Errorf("%s = %s after ready", p, r.availability(p))
		}
	}
}

// Statehouse restarting while washhouse is down: the retained LWT, then the
// retained tank. The figures are recorded, but the device is offline.
func TestRetainedTankAfterLWTOffline(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(right)
	r.status(wire.LWT(), true)
	r.tank(golden(t, "tank-cooling.golden"), true)
	if len(r.readings(right)) != 1 || r.availability(right) != model.AvailabilityOffline {
		t.Errorf("readings %d, availability %s", len(r.readings(right)), r.availability(right))
	}
}

// Against the real engine: the devices take their configured ids and
// classes, a null replaces a value, and they never count for occupancy.
func TestDevicesInEngine(t *testing.T) {
	cfg := config.Default()
	cfg.Devices = map[string]config.DeviceConfig{
		"hot_water_system":         {Class: device.ClassHotWaterSystem, DisplayName: "Hot water", Scheme: SchemeName, Primary: systemPrimary},
		"hot_water_cylinder_right": {Class: device.ClassHotWaterCylinder, DisplayName: "Cylinder (right)", Scheme: SchemeName, Primary: right},
	}
	store := state.NewStore()
	clock := testutil.NewFakeClock(time.Date(2001, 1, 1, 0, 37, 0, 0, time.UTC))
	engine := state.NewEngine(cfg, store, clock)
	sink := &canonicalSink{}
	engine.AddCanonicalSink(sink)
	a := New(engine, base, slog.New(&captureHandler{}))
	a.HandleMessage(base+"/status", statusMsg(t, wire.StatusHeartbeat, true, true, clock.Now()), true)
	a.HandleMessage(base+"/tank/"+right, golden(t, "tank-cooling.golden"), true)
	a.HandleMessage(base+"/state", golden(t, "state-partial.golden"), true)

	d, ok := store.Get("hot_water_cylinder_right")
	if !ok || d.Class != device.ClassHotWaterCylinder || d.Availability != model.AvailabilityOnline {
		t.Fatalf("cylinder = %+v (found %t)", d, ok)
	}
	if c := d.Latest.HotWaterCylinder; c == nil || *c.StoredKWh != 8.315 {
		t.Fatalf("latest = %+v", d.Latest.HotWaterCylinder)
	}
	if d.Activity.State != model.ActivityReporting {
		t.Errorf("activity = %s, want reporting (passive)", d.Activity.State)
	}

	// The next sweep is blind: stored_kwh becomes null, not the old value.
	a.HandleMessage(base+"/tank/"+right, golden(t, "tank-fault.golden"), false)
	clock.Set(clock.Now().Add(time.Second))
	a.HandleMessage(base+"/tank/"+right, func() []byte {
		tk, _ := wire.DecodeTank(golden(t, "tank-fault.golden"))
		tk.SweepAt = &wire.Time{Time: time.Date(2001, 1, 1, 0, 37, 47, 0, time.UTC)}
		b, _ := wire.EncodeTank(tk)
		return b
	}(), false)
	d, _ = store.Get("hot_water_cylinder_right")
	if c := d.Latest.HotWaterCylinder; c.StoredKWh != nil || c.Fault == nil {
		t.Errorf("blind latest = %+v", c)
	}

	sys, ok := store.Get("hot_water_system")
	if !ok || sys.Latest.HotWaterSystem == nil || sys.Latest.HotWaterSystem.Partial == nil {
		t.Fatalf("system = %+v", sys)
	}
	// washhouse is the only writer of hot water figures to Influx (#97 D6):
	// the Influx writer sees only canonical events, and these make none.
	if n := len(sink.events); n != 0 {
		t.Errorf("%d canonical events from hot water readings, want 0: %+v", n, sink.events)
	}
	engine.Tick()
	if h := store.House(); h.Occupancy.State == model.OccupancyOccupied || len(h.ActiveDevices) != 0 {
		t.Errorf("hot water devices counted for occupancy: %+v", h)
	}
}

func mustJSON(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

type canonicalSink struct{ events []model.CanonicalEvent }

func (c *canonicalSink) OnCanonicalEvent(ev model.CanonicalEvent) { c.events = append(c.events, ev) }

// Retained tank messages are QoS 0 and a reconnect delivers only the
// latest, so a restore can be missed. Each blind spell is keyed on
// fault.since, which washhouse holds per spell: lost (since A), restore
// missed, blind again (since B), lost again (since B) logs restored once
// and lost twice (#101).
func TestCylinderLostEpisodesKeyedOnSince(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(right)
	r.online()
	tank := func(since time.Time, lost bool, sweep time.Duration) []byte {
		tk, err := wire.DecodeTank(golden(t, "tank-fault.golden"))
		if err != nil {
			t.Fatal(err)
		}
		tk.SweepAt = &wire.Time{Time: at(sweep)}
		tk.Timestamp = wt(at(sweep))
		tk.Fault.Since = wt(since)
		tk.Fault.LostAt = nil
		if lost {
			tk.Fault.LostAt = &wire.Time{Time: since.Add(5 * time.Minute)}
		}
		b, err := wire.EncodeTank(tk)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	a, b := at(time.Minute), at(3*time.Hour)
	r.tank(tank(a, true, 10*time.Minute), false)
	r.tank(tank(b, false, 3*time.Hour+time.Minute), false)
	r.tank(tank(b, true, 3*time.Hour+6*time.Minute), false)
	if got := r.logs.count(msgCylinderBack); got != 1 {
		t.Errorf("restored logged %d times, want 1", got)
	}
	if got := r.logs.count(msgCylinderLost); got != 2 {
		t.Errorf("lost logged %d times, want 2", got)
	}
}

// The system device is written only on a change or the heartbeat, so the
// heartbeat must come inside the class's staleness window, or an
// unchanged system reads stale (#101).
func TestSystemHeartbeatInsideStaleness(t *testing.T) {
	stale := time.Duration(device.StalenessSecondsForClass(device.ClassHotWaterSystem, nil)) * time.Second
	if systemHeartbeat >= stale/2 {
		t.Errorf("heartbeat %v isn't well inside staleness %v", systemHeartbeat, stale)
	}
}
