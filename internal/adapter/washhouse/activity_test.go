package washhouse

import (
	"fmt"
	"testing"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"
)

// Continuous flow (creep) is an activity record only: never a signal, so
// never occupancy. Keyed on its since, so a QoS 1 redelivery or an
// ended-without-started still makes one record (#97 phase 3).
func TestContinuousFlowRecordOnly(t *testing.T) {
	r := newRig(t, at(4*time.Minute))
	r.events(golden(t, "event-continuous-flow-started.golden"))
	r.events(golden(t, "event-continuous-flow-started.golden")) // redelivered
	id := continuousFlowID(time.Date(2001, 1, 1, 0, 1, 5, 217e6, time.UTC))
	rec := r.f.record(t, id)
	if rec.Type != typeContinuousFlow || rec.EndedAt != nil || rec.Meta["litres"] != 2.0 {
		t.Errorf("started record = %+v", rec)
	}
	if len(r.f.signals) != 0 || !r.f.last().IsZero() {
		t.Errorf("continuous flow touched the signals: %v, last %v", r.f.signals, r.f.last())
	}

	r.f.set(at(2 * time.Hour))
	r.events(golden(t, "event-continuous-flow-ended.golden"))
	rec = r.f.record(t, id)
	last := time.Date(2001, 1, 1, 1, 14, 11, 903e6, time.UTC)
	if rec.EndedAt == nil || !rec.EndedAt.Equal(last) || rec.Meta["litres"] != 6.0 || rec.Meta["flow_l_min"] != 0.082 {
		t.Errorf("ended record = %+v", rec)
	}
	if len(r.f.signals) != 0 || !r.f.last().IsZero() {
		t.Error("continuous flow touched the signals")
	}

	// Ended for a span statehouse never saw start: one record, ended.
	r2 := newRig(t, at(2*time.Hour))
	r2.events(golden(t, "event-continuous-flow-ended.golden"))
	if rec := r2.f.record(t, id); rec.EndedAt == nil {
		t.Errorf("ended-only record = %+v", rec)
	}
}

// tank_lost and tank_restored make one record per blind spell, keyed on
// the cylinder and its fault since (tank_restored's lost_since).
func TestTankLostAndRestoredRecords(t *testing.T) {
	r := newRig(t, at(30*time.Minute))
	r.events(golden(t, "event-tank-lost.golden"))
	r.events(golden(t, "event-tank-lost.golden")) // redelivered
	since := time.Date(2001, 1, 1, 0, 30, 17, 0, time.UTC)
	id := tankLostID(right, since)
	rec := r.f.record(t, id)
	if rec.Type != typeTankLost || !rec.StartedAt.Equal(since) || rec.EndedAt != nil ||
		rec.Meta["device_id"] != right || rec.Meta["reason"] != "probes" || rec.Meta["errors"] != "not_present=5" {
		t.Errorf("lost record = %+v", rec)
	}
	if rec.Location != "" {
		t.Errorf("location %q: placement is the devices namespace's, never derived", rec.Location)
	}

	// 46 h blind, with other events (and their pruning) meanwhile.
	for h := 3; h < 47; h += 3 {
		r.f.set(at(time.Duration(h) * time.Hour))
		r.events(ended(t, fmt.Sprintf("other-%d", h), r.f.Now().Add(-2*time.Minute), r.f.Now().Add(-time.Minute), 1))
	}
	r.f.set(at(47 * time.Hour))
	r.events(golden(t, "event-tank-restored.golden"))
	rec = r.f.record(t, id) // still one record
	// tank_restored is dated at the first good sweep + 2 min; the spell ends
	// at lost_since + duration_s.
	restored := since.Add(166986 * time.Second)
	if rec.EndedAt == nil || !rec.EndedAt.Equal(restored) || rec.Meta["duration_s"] != 166986.0 {
		t.Errorf("restored record = %+v", rec)
	}
	if len(r.f.signals) != 0 {
		t.Error("tank events touched the signals")
	}

	// Restored with no lost seen (statehouse started mid-spell): one record.
	r2 := newRig(t, at(47*time.Hour))
	r2.events(golden(t, "event-tank-restored.golden"))
	if rec := r2.f.record(t, id); rec.EndedAt == nil || !rec.StartedAt.Equal(since) {
		t.Errorf("restored-only record = %+v", rec)
	}
}

func lostMsg(t *testing.T, since time.Time) []byte {
	return eventMsg(t, wire.Event{Event: wire.EventTankLost, Timestamp: wt(since.Add(5 * time.Minute)),
		TankLost: &wire.TankLost{DeviceID: right, Reason: wire.FaultProbes, Errors: map[string]int{"not_present": 5}, Since: wt(since)}})
}

func tankMsg(t *testing.T, sweep time.Time, faultSince *time.Time) []byte {
	tk, err := wire.DecodeTank(golden(t, "tank-cooling.golden"))
	if err != nil {
		t.Fatal(err)
	}
	tk.Timestamp, tk.SweepAt = wt(sweep), &wire.Time{Time: sweep}
	if faultSince != nil {
		ft, _ := wire.DecodeTank(golden(t, "tank-fault.golden"))
		ft.Timestamp, ft.SweepAt = wt(sweep), &wire.Time{Time: sweep}
		ft.Fault.Since, ft.Fault.LostAt = wt(*faultSince), nil
		tk = ft
	}
	b, err := wire.EncodeTank(tk)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A washhouse restart sends no tank_restored, and a cylinder still blind
// gets a new since. The orphaned spell is closed when the cylinder shows a
// new spell (tank_lost or a fault with another since, at that since) or a
// sweep with no fault (at its sweep_at), so it never stays open (#102).
func TestOrphanedLostSpellClosed(t *testing.T) {
	a, b := at(time.Minute), at(3*time.Hour)
	for _, c := range []struct {
		name string
		next func(r *rig)
		end  time.Time
		by   string
	}{
		{"new tank_lost", func(r *rig) { r.events(lostMsg(t, b)) }, b, "new_spell"},
		{"fault with another since", func(r *rig) { r.tank(tankMsg(t, b.Add(time.Minute), &b), false) }, b, "new_spell"},
		{"sweep with no fault", func(r *rig) { r.tank(tankMsg(t, b, nil), false) }, b, "fault_cleared"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, at(4*time.Hour))
			r.events(lostMsg(t, a))
			r.tank(tankMsg(t, at(10*time.Minute), &a), true) // the same spell: nothing closes
			c.next(r)
			rec := r.f.record(t, tankLostID(right, a))
			if rec.EndedAt == nil || !rec.EndedAt.Equal(c.end) || rec.Meta["closed_by"] != c.by {
				t.Errorf("orphaned spell = %+v", rec)
			}
		})
	}
}

// A continuous flow cut by washhouse stopping or restarting gets no
// continuous_flow_ended: SHUTDOWN, LWT or STARTUP ends it at its last
// litre, so it isn't left open (#102).
func TestContinuousFlowCutByStatus(t *testing.T) {
	last := time.Date(2001, 1, 1, 0, 14, 11, 903e6, time.UTC)
	for name, msg := range map[string]func(*testing.T) []byte{
		"lwt":     func(*testing.T) []byte { return wire.LWT() },
		"startup": func(t *testing.T) []byte { return statusMsg(t, wire.StatusStartup, true, true, at(time.Hour)) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, at(time.Hour))
			r.events(golden(t, "event-continuous-flow-started.golden"))
			r.status(msg(t), false)
			rec := r.f.record(t, continuousFlowID(time.Date(2001, 1, 1, 0, 1, 5, 217e6, time.UTC)))
			if rec.EndedAt == nil || !rec.EndedAt.Equal(last) || rec.Meta["closed_by"] == nil {
				t.Errorf("cut continuous flow = %+v", rec)
			}
		})
	}
}

// A tank message from before the spell (no fault yet, or an older since),
// handled after tank_lost since paho doesn't order across topics, must not
// close it; a later fault-free sweep still does (#102).
func TestLateTankMessageDoesNotCloseSpell(t *testing.T) {
	a := at(time.Minute)
	older := a.Add(-time.Hour)
	for name, late := range map[string][]byte{
		"no fault, before since": tankMsg(t, a.Add(-30*time.Second), nil),
		"an older since":         tankMsg(t, a.Add(-30*time.Second), &older),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, at(time.Hour))
			r.events(lostMsg(t, a))
			r.tank(late, false)
			id := tankLostID(right, a)
			if rec := r.f.record(t, id); rec.EndedAt != nil {
				t.Fatalf("closed by a message from before it began: %+v", rec)
			}
			r.f.set(at(3 * time.Hour))
			r.tank(tankMsg(t, at(2*time.Hour), nil), false)
			if rec := r.f.record(t, id); rec.EndedAt == nil || !rec.EndedAt.Equal(at(2*time.Hour)) {
				t.Errorf("later fault-free sweep didn't close it: %+v", rec)
			}
		})
	}
}

// An open spell past openRecordLimit is forgotten whole: a later orphan
// close must not append a blank record (#102).
func TestPrunedSpellLeavesNoBlankRecord(t *testing.T) {
	a := at(time.Minute)
	r := newRig(t, at(time.Hour))
	r.events(lostMsg(t, a))
	r.f.set(a.Add(openRecordLimit + time.Hour))
	r.events(golden(t, "event-continuous-flow-started.golden")) // prunes
	r.f.mu.Lock()
	r.f.records = nil // the bounded log has long since evicted it
	r.f.mu.Unlock()
	r.tank(tankMsg(t, r.f.Now(), nil), false)
	for _, rec := range r.f.records {
		if rec.Type == "" || rec.StartedAt.IsZero() {
			t.Errorf("blank record appended: %+v", rec)
		}
	}
}
