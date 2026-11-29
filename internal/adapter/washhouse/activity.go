package washhouse

import (
	"maps"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/model"
)

// Activity log extras (#97 phase 3): continuous flow, and a cylinder lost
// and restored. Both are activity records only, never signals: creep is
// not a person, and a blind cylinder is a fault. A QoS 1 redelivery, or an
// end seen without its start (statehouse started mid-span), still makes
// one record, keyed on washhouse's own start time.

const (
	typeContinuousFlow = "hot_water_continuous_flow"
	typeTankLost       = "hot_water_cylinder_lost"
)

func continuousFlowID(since time.Time) string {
	return "continuous_flow:" + since.UTC().Format(wire.TimeLayout)
}

func tankLostID(deviceID string, since time.Time) string {
	return "cylinder_lost:" + deviceID + ":" + since.UTC().Format(wire.TimeLayout)
}

// extraRecords holds the adapter's own copy of each open extra record. The
// activity log is bounded (state.ActivityLogSize) and a cylinder can be
// lost for days, so draws in between can evict the record; the copy lets
// the end re-append it whole (Engine.UpsertActivity) rather than lose it.
// An entry goes when its record ends, or after openRecordLimit.
// Guarded by Adapter.drawMu.
type extraRecords map[string]model.ActivityRecord

// openRecordLimit bounds an open record that never sees its end (a
// continuous flow cut by a washhouse restart).
const openRecordLimit = 14 * 24 * time.Hour

// upsertRecord applies update to record id, creating it from rec the first
// time, and keeps the adapter's copy until ended.
func (a *Adapter) upsertRecord(id string, rec model.ActivityRecord, ended bool, now time.Time, update func(*model.ActivityRecord)) {
	ex := a.tracker.extras
	cp, ok := ex[id]
	if !ok {
		cp = rec
		cp.ID = id
	}
	// Our copy's Meta is ours alone: the log clones what it stores.
	cp.Meta = maps.Clone(cp.Meta)
	update(&cp)
	a.engine.UpsertActivity(cp, update)
	if ended {
		delete(ex, id)
	} else {
		ex[id] = cp
	}
	for k, r := range ex {
		if now.Sub(r.StartedAt) > openRecordLimit {
			delete(ex, k)
			for dev, since := range a.tracker.lostOpen {
				if k == tankLostID(dev, since) {
					delete(a.tracker.lostOpen, dev)
				}
			}
		}
	}
}

func (a *Adapter) continuousFlow(cf wire.ContinuousFlow, ended bool, now time.Time) {
	since := clamp(cf.Since.Time, now)
	a.upsertRecord(continuousFlowID(cf.Since.Time),
		model.ActivityRecord{Source: SchemeName, Location: location, Type: typeContinuousFlow, StartedAt: since},
		ended, now, func(r *model.ActivityRecord) {
			mergeMeta(r, map[string]any{"litres": float64(cf.Litres), "flow_l_min": float64(cf.FlowLPerMin),
				"last": cf.Last.Time})
			if ended {
				end := clamp(cf.Last.Time, now)
				r.EndedAt = &end
			}
		})
}

func (a *Adapter) tankLost(l wire.TankLost, now time.Time) {
	// A tank_lost with a new since for a cylinder whose spell is still open
	// means washhouse restarted (no tank_restored): close the old one.
	a.closeOrphan(l.DeviceID, &l.Since.Time, time.Time{}, now)
	// No Location: the cylinder's room is the devices namespace's to say.
	a.upsertRecord(tankLostID(l.DeviceID, l.Since.Time),
		model.ActivityRecord{Source: SchemeName, Type: typeTankLost, StartedAt: clamp(l.Since.Time, now)},
		false, now, func(r *model.ActivityRecord) {
			mergeMeta(r, map[string]any{"device_id": l.DeviceID, "reason": string(l.Reason),
				"errors": errorCodes(l.Errors)})
		})
	a.tracker.lostOpen[l.DeviceID] = l.Since.Time
}

// tankRestored ends the spell when the cylinder came back: lost_since plus
// duration_s. The event itself is dated at washhouse's decision, the first
// good sweep plus tank_restore_after.
func (a *Adapter) tankRestored(tr wire.TankRestored, now time.Time) {
	end := clamp(tr.LostSince.Add(time.Duration(float64(tr.DurationS)*float64(time.Second))), now)
	a.upsertRecord(tankLostID(tr.DeviceID, tr.LostSince.Time),
		model.ActivityRecord{Source: SchemeName, Type: typeTankLost, StartedAt: clamp(tr.LostSince.Time, now)},
		true, now, func(r *model.ActivityRecord) {
			r.EndedAt = &end
			delete(r.Meta, "closed_by")
			mergeMeta(r, map[string]any{"device_id": tr.DeviceID, "duration_s": float64(tr.DurationS)})
		})
	if since, ok := a.tracker.lostOpen[tr.DeviceID]; ok && since.Equal(tr.LostSince.Time) {
		delete(a.tracker.lostOpen, tr.DeviceID)
	}
}

// tankActivity closes a lost spell a washhouse restart left open, from the
// cylinder's own tank message: a fault with another since is a new spell
// (closed at that since), and a sweep with no fault means it is back
// (closed at that sweep). A behaviour reload keeps the since, and
// tank_restored comes as normal.
func (a *Adapter) tankActivity(t wire.Tank) {
	a.drawMu.Lock()
	defer a.drawMu.Unlock()
	now := a.engine.Now()
	switch {
	case t.Fault != nil:
		a.closeOrphan(t.DeviceID, &t.Fault.Since.Time, time.Time{}, now)
	case t.SweepAt != nil:
		a.closeOrphan(t.DeviceID, nil, t.SweepAt.Time, now)
	}
}

// closeOrphan closes deviceID's open lost spell unless it is the spell
// starting at since: at since if a new spell started, otherwise (since nil)
// at clearedAt, when the fault cleared.
func (a *Adapter) closeOrphan(deviceID string, since *time.Time, clearedAt, now time.Time) {
	open, ok := a.tracker.lostOpen[deviceID]
	if !ok {
		return
	}
	// Only something after the open spell began can end it: a tank message
	// from before the spell (no fault yet, or an older since) can be handled
	// after tank_lost, since paho doesn't order across topics.
	if (since != nil && !since.After(open)) || (since == nil && !clearedAt.After(open)) {
		return
	}
	if _, kept := a.tracker.extras[tankLostID(deviceID, open)]; !kept {
		delete(a.tracker.lostOpen, deviceID) // its copy is gone: nothing to close
		return
	}
	end, by := clearedAt, "fault_cleared"
	if since != nil {
		end, by = *since, "new_spell"
	}
	end = clamp(end, now)
	a.upsertRecord(tankLostID(deviceID, open), model.ActivityRecord{}, true, now, func(r *model.ActivityRecord) {
		r.EndedAt = &end
		mergeMeta(r, map[string]any{"closed_by": by})
	})
	delete(a.tracker.lostOpen, deviceID)
}

// closeContinuousFlows ends every open continuous flow at its last litre:
// washhouse stopped or restarted (SHUTDOWN, LWT or STARTUP), so no
// continuous_flow_ended will come for it.
func (a *Adapter) closeContinuousFlows(by string, now time.Time) {
	for id, r := range a.tracker.extras {
		if r.Type != typeContinuousFlow {
			continue
		}
		last, _ := r.Meta["last"].(time.Time)
		if last.IsZero() {
			last = r.StartedAt
		}
		end := clamp(last, now)
		a.upsertRecord(id, r, true, now, func(rec *model.ActivityRecord) {
			rec.EndedAt = &end
			mergeMeta(rec, map[string]any{"closed_by": by})
		})
	}
}
