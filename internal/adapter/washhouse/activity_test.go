package washhouse

import (
	"fmt"
	"testing"
	"time"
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
	restored := time.Date(2001, 1, 2, 22, 55, 23, 0, time.UTC)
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
