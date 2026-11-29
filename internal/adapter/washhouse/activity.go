package washhouse

import (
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

// extraRecords remembers which extra records exist: an open one until it
// ends (a cylinder can be lost for days), an ended one for keepEnded after.
// Guarded by Adapter.drawMu.
type extraRecords map[string]extraRecord

type extraRecord struct {
	ended   bool
	endedAt time.Time // statehouse's clock
}

// upsertRecord creates the record id the first time and updates it after.
func (a *Adapter) upsertRecord(id string, rec model.ActivityRecord, ended bool, now time.Time, update func(*model.ActivityRecord)) {
	ex := a.tracker.extras
	if _, ok := ex[id]; !ok {
		rec.ID = id
		update(&rec)
		a.engine.RecordActivity(rec)
	} else {
		a.engine.UpdateActivity(id, update)
	}
	if ended {
		ex[id] = extraRecord{ended: true, endedAt: now}
	} else if _, ok := ex[id]; !ok {
		ex[id] = extraRecord{}
	}
	for k, x := range ex {
		if x.ended && now.Sub(x.endedAt) > keepEnded {
			delete(ex, k)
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
	// No Location: the cylinder's room is the devices namespace's to say.
	a.upsertRecord(tankLostID(l.DeviceID, l.Since.Time),
		model.ActivityRecord{Source: SchemeName, Type: typeTankLost, StartedAt: clamp(l.Since.Time, now)},
		false, now, func(r *model.ActivityRecord) {
			mergeMeta(r, map[string]any{"device_id": l.DeviceID, "reason": string(l.Reason),
				"errors": errorCodes(l.Errors)})
		})
}

func (a *Adapter) tankRestored(tr wire.TankRestored, at, now time.Time) {
	a.upsertRecord(tankLostID(tr.DeviceID, tr.LostSince.Time),
		model.ActivityRecord{Source: SchemeName, Type: typeTankLost, StartedAt: clamp(tr.LostSince.Time, now)},
		true, now, func(r *model.ActivityRecord) {
			end := clamp(at, now)
			r.EndedAt = &end
			mergeMeta(r, map[string]any{"device_id": tr.DeviceID, "duration_s": float64(tr.DurationS)})
		})
}
