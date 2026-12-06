package washhouse

import (
	"encoding/json"
	"testing"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"
)

// The system state (washhouse#25, statehouse#106): washhouse's verdict on
// the whole system, relayed onto the hot_water_system reading as given and
// never judged here. state_since is washhouse's event time.
func TestSystemStateRelayed(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary)
	r.online()

	r.state(golden(t, "state-draw.golden"), true)
	s := r.readings(systemPrimary)[0].HotWaterSystem
	if s.State == nil || *s.State != "drawing" {
		t.Fatalf("state = %v, want drawing", s.State)
	}
	if want := time.Date(2001, 1, 1, 0, 10, 10, 308e6, time.UTC); s.StateSince == nil || !s.StateSince.Equal(want) {
		t.Errorf("state_since = %v, want %v", s.StateSince, want)
	}

	// unknown before washhouse's first judgement: state_since is null.
	r.state(golden(t, "state-unknown.golden"), false)
	rs := r.readings(systemPrimary)
	u := rs[len(rs)-1].HotWaterSystem
	if u.State == nil || *u.State != "unknown" || u.StateSince != nil {
		t.Errorf("unknown snapshot: state %v since %v, want unknown and null", u.State, u.StateSince)
	}
}

// A washhouse older than wire v0.3.0 gives no state: null here, never "",
// and never a state of statehouse's own making.
func TestSystemStateFromOlderProducerIsNull(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary)
	r.online()
	r.state(golden(t, "v0.2/state-draw.golden"), true)
	s := r.readings(systemPrimary)[0].HotWaterSystem
	if s.State != nil || s.StateSince != nil {
		t.Errorf("state %v since %v from a v0.2 State, want both null", s.State, s.StateSince)
	}
	b, _ := json.Marshal(s)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if v, ok := m["state"]; !ok || v != nil {
		t.Errorf(`JSON "state" = %v (present %v), want an explicit null`, v, ok)
	}
}

// A change of state alone is written at once, not held for the heartbeat:
// the throttle compares whole snapshots, and state is part of one.
func TestSystemStateChangeIsWrittenAtOnce(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary)
	r.online()
	base, err := wire.DecodeState(golden(t, "state-draw.golden"))
	if err != nil {
		t.Fatal(err)
	}
	send := func(st wire.SystemState, since time.Time) {
		t.Helper()
		s := base
		s.State, s.StateSince = st, &wire.Time{Time: since}
		b, err := wire.EncodeState(s)
		if err != nil {
			t.Fatal(err)
		}
		r.state(b, false)
	}
	send(wire.SystemCooling, at(time.Minute))
	r.f.set(at(time.Hour + time.Second)) // well inside the heartbeat
	send(wire.SystemCold, at(2*time.Minute))
	rs := r.readings(systemPrimary)
	if len(rs) != 2 {
		t.Fatalf("readings = %d, want 2: a state change must not wait for the heartbeat", len(rs))
	}
	if got := rs[1].HotWaterSystem; got.State == nil || *got.State != "cold" || !got.StateSince.Equal(at(2*time.Minute)) {
		t.Errorf("second snapshot: state %v since %v", got.State, got.StateSince)
	}
}

// system_state_changed is not acted on: State carries the state (retained,
// so a restart recovers it), and the system state is never occupancy. No
// signal, no activity record, no reading, no warning.
func TestSystemStateChangedEventIgnored(t *testing.T) {
	r := newRig(t, at(time.Hour))
	r.configure(systemPrimary)
	r.online()
	r.events(golden(t, "event-system-state-changed.golden"))
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if len(r.f.signals) != 0 || len(r.f.records) != 0 || r.f.ingests != 0 {
		t.Errorf("signals %d, records %d, ingests %d; want none", len(r.f.signals), len(r.f.records), r.f.ingests)
	}
	if n := len(r.f.readings[systemPrimary]); n != 0 {
		t.Errorf("%d readings from the event; the state comes from State only", n)
	}
}
