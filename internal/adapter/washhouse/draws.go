package washhouse

import (
	"maps"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/adapter/timeutil"
	"github.com/sweeney/statehouse/internal/model"
)

// Draws as occupancy (#97 phase 1).
//
// A draw is presence from started_at to ended_at, as an activity signal
// keyed on draw_id, with an activity record under the same id. After it
// ends, the house's own quiet_after and empty_after windows apply; the
// adapter adds no tail. Everything is keyed on draw_id, never on arrival
// order: paho delivers concurrently, and MQTT doesn't order across topics.
//
// A draw cut by a washhouse restart, shutdown or reload gets no
// draw_ended. It is ended at its last known last_litre_at, never by the
// signal's expiry, which SignalStore.Prune would date at ExpiresAt: about
// half an hour of false occupancy.

const (
	// signalType is the draws' signal and activity record type.
	signalType = "hot_water_draw"
	// location: a draw is house-wide (the meter is on the merged outlet).
	location = "house"

	// drawTTL is the signal's safety expiry past its last litre. Draws are
	// closed explicitly; this only bounds a draw that is never closed.
	drawTTL = 30 * time.Minute
	// refreshEvery: a signal's expiry is pushed on only when it would move
	// at least this far, since State goes out at every litre.
	refreshEvery = time.Minute
	// runningWithin: on a State for a draw statehouse doesn't know, the
	// draw is running if its last litre is within this of the State's own
	// timestamp. Both are washhouse's event time. It follows washhouse's
	// meter.draw_end (60 s): a draw ends that long after its last litre.
	runningWithin = 60 * time.Second
	// nullEndAfter: a State with no active_draw ends an open draw only
	// once it is this far past the draw's last litre. Confirmation comes by
	// the next tanktemp sweep (about 30 s at most), and a real end is
	// meter.draw_end (60 s) after the last litre anyway.
	nullEndAfter = 45 * time.Second
	// stateFresh: a State older than this by statehouse's clock is stale.
	// State refreshes about every 30 s (tanktemp's sweep), but washhouse
	// can hold it for thermal.stale_after (2 min); this is that plus 30 s.
	// Both constants should follow those washhouse namespace keys.
	stateFresh = 150 * time.Second
	// keepEnded: how long an ended draw is remembered, for a late
	// draw_ended, draw_updated or State replay. draw_balanced comes 8-10
	// min after the end and only updates the record.
	keepEnded = 2 * time.Hour
	// staleStateAfter: a State older than this by statehouse's clock is
	// ignored (a retained one frozen since washhouse stopped). It is judged
	// on washhouse's clock and pruning on statehouse's, so it sits well
	// inside keepEnded: a frozen State stops counting before its ended draw
	// is forgotten, for any clock skew under 10 min.
	staleStateAfter = keepEnded - 10*time.Minute
)

// Why a draw was ended without its draw_ended.
const (
	closedByState   = "state"             // active_draw moved on
	closedByOffline = "washhouse_offline" // SHUTDOWN or LWT
	closedByRestart = "washhouse_restart" // STARTUP
	closedStale     = "not_running"       // found ended on a State
)

const (
	msgDrawCut      = "washhouse draw ended without draw_ended; closed at its last litre"
	msgDrawReopened = "washhouse draw continues after it was closed; reopened"
)

// washhouseStatus is what washhouse's status says about judging draws.
type washhouseStatus int

const (
	statusUnknown washhouseStatus = iota // not heard, or online but not ready
	statusOnline
	statusOffline
)

type draw struct {
	startedAt   time.Time
	lastLitreAt time.Time
	expiresAt   time.Time // the signal's, while open
	open        bool      // the signal is held
	ended       bool      // closed, by draw_ended or by reconciliation
	byEvent     bool      // closed by draw_ended: final, never reopened
	recorded    bool      // an activity record exists
	endedSeen   time.Time // statehouse's clock when it ended, for pruning
}

// drawTracker is the adapter's draw state. Its methods must be called with
// Adapter.drawMu held.
type drawTracker struct {
	draws       map[string]*draw
	status      washhouseStatus
	pending     *wire.State // a State held until status is known
	lastStateAt time.Time   // newest State timestamp applied
	extras      extraRecords
	lostOpen    map[string]time.Time // an open lost spell's since, by cylinder
}

func newDrawTracker() drawTracker {
	return drawTracker{draws: map[string]*draw{}, extras: extraRecords{}, lostOpen: map[string]time.Time{}}
}

// clamp keeps a washhouse time sane and never ahead of statehouse's now:
// a future Since or clear time would push the house's last activity ahead.
func clamp(t, now time.Time) time.Time {
	t = timeutil.Sanitise(t, now)
	if t.After(now) {
		return now
	}
	return t
}

func (a *Adapter) handleEvent(e wire.Event) {
	a.drawMu.Lock()
	defer a.drawMu.Unlock()
	now := a.engine.Now()
	switch e.Event {
	case wire.EventDrawStarted, wire.EventDrawUpdated:
		a.drawActive(*e.ActiveDraw, now)
	case wire.EventDrawEnded:
		a.drawEnded(*e.DrawEnded, now)
	case wire.EventDrawBalanced:
		a.drawBalanced(*e.DrawBalanced)
	case wire.EventContinuousFlowStarted, wire.EventContinuousFlowEnded:
		a.continuousFlow(*e.ContinuousFlow, e.Event == wire.EventContinuousFlowEnded, now)
	case wire.EventTankLost:
		a.tankLost(*e.TankLost, now)
	case wire.EventTankRestored:
		a.tankRestored(*e.TankRestored, now)
	}
	a.pruneDraws(now)
}

func (a *Adapter) handleState(s wire.State) {
	a.drawMu.Lock()
	defer a.drawMu.Unlock()
	t := &a.tracker
	if s.Timestamp.Before(t.lastStateAt) {
		return // an older State delivered late
	}
	t.lastStateAt = s.Timestamp.Time
	if t.status == statusUnknown {
		t.pending = &s
		return
	}
	a.applyState(s, a.engine.Now())
}

func (a *Adapter) handleStatus(st wire.Status) {
	a.drawMu.Lock()
	defer a.drawMu.Unlock()
	t := &a.tracker
	now := a.engine.Now()
	switch {
	case st.Event == wire.StatusLWT || !st.Online:
		a.closeAll(closedByOffline, now)
		a.closeContinuousFlows(closedByOffline, now)
		t.status = statusOffline
	case st.Event == wire.StatusStartup:
		// A new washhouse process: the old one's open draws were cut. A
		// behaviour reload also restarts washhouse's engine but sends no
		// STARTUP; the next State's active_draw (null, or a new draw) ends
		// the cut draw instead (applyState).
		a.closeAll(closedByRestart, now)
		a.closeContinuousFlows(closedByRestart, now)
		t.status = statusOf(st)
	default:
		t.status = statusOf(st)
	}
	if t.status != statusUnknown && t.pending != nil {
		s := *t.pending
		t.pending = nil
		a.applyState(s, now)
	}
}

func statusOf(st wire.Status) washhouseStatus {
	if st.Online && st.Ready {
		return statusOnline
	}
	return statusUnknown
}

// applyState reconciles draws with a State's active_draw.
func (a *Adapter) applyState(s wire.State, now time.Time) {
	t := &a.tracker
	if now.Sub(s.Timestamp.Time) > staleStateAfter {
		// A retained State frozen since washhouse stopped, delivered again
		// at each reconnect or restart. Anything it names was recorded long
		// ago, or is gone: recording it again would duplicate it once the
		// ended draw has been forgotten.
		return
	}
	current := ""
	if ad := s.ActiveDraw; ad != nil {
		current = ad.DrawID
		d := t.draws[ad.DrawID]
		switch {
		case d != nil && (d.open || d.byEvent):
			a.drawActive(*ad, now)
		case t.status == statusOffline:
			// A frozen active_draw from a washhouse that is gone.
			a.closeDraw(ad.DrawID, *ad, closedByOffline, now)
		case d != nil && d.ended:
			// Cut, then seen again: drawActive reopens it only on new litres.
			a.drawActive(*ad, now)
		case running(s, *ad, now):
			a.drawActive(*ad, now)
		default:
			a.closeDraw(ad.DrawID, *ad, closedStale, now)
		}
	}
	for id, d := range t.draws {
		if id == current || !d.open || d.byEvent {
			continue
		}
		// A State naming another draw ends this one, if no older than its
		// last litre. A null active_draw ends it only nullEndAfter past the
		// last litre: washhouse confirms a draw a few seconds after its
		// first litre and dates draw_started at that litre, so a State from
		// in between (still null) can be delivered after draw_started.
		since := s.Timestamp.Sub(d.lastLitreAt)
		if (current != "" && since >= 0) || since >= nullEndAfter {
			a.endOpen(id, d, closedByState, now)
		}
	}
	a.pruneDraws(now)
}

// running reports whether a State's active_draw is a running draw: its last
// litre within runningWithin of the State, and the State fresh.
func running(s wire.State, ad wire.ActiveDraw, now time.Time) bool {
	return s.Timestamp.Sub(ad.LastLitreAt.Time) <= runningWithin &&
		now.Sub(s.Timestamp.Time) <= stateFresh
}

// drawActive applies a running draw's figures, from draw_started,
// draw_updated or State. It opens the signal if needed, but never reopens a
// draw that draw_ended closed, and reopens a cut one only on new litres.
func (a *Adapter) drawActive(ad wire.ActiveDraw, now time.Time) {
	t := &a.tracker
	d := t.draws[ad.DrawID]
	if d == nil {
		d = &draw{startedAt: ad.StartedAt.Time}
		t.draws[ad.DrawID] = d
	}
	if d.byEvent {
		return // draw_ended's figures are final
	}
	newer := ad.LastLitreAt.After(d.lastLitreAt)
	if d.ended && !newer {
		return // a replay of a draw already cut
	}
	if ad.StartedAt.Before(d.startedAt) {
		d.startedAt = ad.StartedAt.Time
	}
	if newer {
		d.lastLitreAt = ad.LastLitreAt.Time
	}
	meta := activeMeta(ad)
	if !d.open {
		reopened := d.ended
		if reopened {
			a.logger.Info(msgDrawReopened, "draw_id", ad.DrawID, "last_litre_at", d.lastLitreAt)
		}
		d.open, d.ended = true, false
		a.ingest(ad.DrawID, d, now)
		if !d.recorded {
			a.engine.RecordActivity(model.ActivityRecord{
				ID: ad.DrawID, Source: SchemeName, Location: location, Type: signalType,
				StartedAt: clamp(d.startedAt, now), Meta: meta,
			})
			d.recorded = true
			return
		}
		a.engine.UpdateActivity(ad.DrawID, func(r *model.ActivityRecord) {
			r.EndedAt = nil
			if reopened {
				delete(r.Meta, "closed_by")
			}
			mergeMeta(r, meta)
		})
		return
	}
	if clamp(d.lastLitreAt, now).Add(drawTTL).Sub(d.expiresAt) >= refreshEvery {
		a.ingest(ad.DrawID, d, now)
	}
	a.engine.UpdateActivity(ad.DrawID, func(r *model.ActivityRecord) { mergeMeta(r, meta) })
}

// ingest asserts (or refreshes) a draw's signal.
func (a *Adapter) ingest(id string, d *draw, now time.Time) {
	d.expiresAt = clamp(d.lastLitreAt, now).Add(drawTTL)
	a.engine.IngestSignal(model.ActivitySignal{
		ID: id, Source: SchemeName, Location: location, Type: signalType,
		Confidence: 1, Since: clamp(d.startedAt, now), ExpiresAt: d.expiresAt,
	})
}

// drawEnded is the meter's account of an ended draw: final. It always
// clears at ended_at, even for a draw statehouse never saw start, so the
// house's last activity moves to when the water stopped.
func (a *Adapter) drawEnded(de wire.DrawEnded, now time.Time) {
	t := &a.tracker
	d := t.draws[de.DrawID]
	if d == nil {
		d = &draw{startedAt: de.StartedAt.Time}
		t.draws[de.DrawID] = d
	}
	end := clamp(de.EndedAt.Time, now)
	a.engine.ClearSignal(de.DrawID, end)
	d.open, d.ended, d.byEvent, d.endedSeen = false, true, true, now
	d.lastLitreAt = de.EndedAt.Time
	meta := map[string]any{
		"litres": float64(de.Litres), "duration_s": float64(de.DurationS),
		"kind": string(de.Kind), "provisional": false,
	}
	if de.FlowLPerMin != nil {
		meta["flow_l_min"] = float64(*de.FlowLPerMin)
	}
	if !d.recorded {
		a.engine.RecordActivity(model.ActivityRecord{
			ID: de.DrawID, Source: SchemeName, Location: location, Type: signalType,
			StartedAt: clamp(de.StartedAt.Time, now), EndedAt: &end, Meta: meta,
		})
		d.recorded = true
		return
	}
	a.engine.UpdateActivity(de.DrawID, func(r *model.ActivityRecord) {
		r.StartedAt = clamp(de.StartedAt.Time, now)
		r.EndedAt = &end
		delete(r.Meta, "closed_by")
		mergeMeta(r, meta)
	})
}

// drawBalanced adds an ended draw's attribution to its record. It never
// touches the signal, and nothing waits for it.
func (a *Adapter) drawBalanced(db wire.DrawBalanced) {
	meta := map[string]any{
		"masked_by_reheat":      db.MaskedByReheat,
		"heat_balance_reliable": db.HeatBalanceReliable,
	}
	if len(db.Reasons) > 0 {
		rs := make([]string, len(db.Reasons))
		for i, r := range db.Reasons {
			rs[i] = string(r)
		}
		meta["reasons"] = rs
	}
	shares := map[string]any{}
	for _, ts := range db.Tanks {
		if ts.Share != nil && ts.Litres != nil {
			shares[ts.DeviceID] = map[string]any{"share": float64(*ts.Share), "litres": float64(*ts.Litres)}
		}
	}
	if len(shares) > 0 {
		meta["shares"] = shares
	}
	a.engine.UpdateActivity(db.DrawID, func(r *model.ActivityRecord) { mergeMeta(r, meta) })
}

// closeDraw ends a draw found already over on a State (washhouse offline,
// or not running) at its last litre, opening no signal. ClearSignal still
// moves the house's last activity to that litre.
func (a *Adapter) closeDraw(id string, ad wire.ActiveDraw, by string, now time.Time) {
	t := &a.tracker
	d := t.draws[id]
	if d == nil {
		d = &draw{startedAt: ad.StartedAt.Time}
		t.draws[id] = d
	}
	if d.ended {
		return
	}
	if ad.LastLitreAt.After(d.lastLitreAt) {
		d.lastLitreAt = ad.LastLitreAt.Time
	}
	if !d.recorded {
		a.engine.RecordActivity(model.ActivityRecord{
			ID: id, Source: SchemeName, Location: location, Type: signalType,
			StartedAt: clamp(d.startedAt, now), Meta: activeMeta(ad),
		})
		d.recorded = true
	}
	a.endOpen(id, d, by, now)
}

// endOpen ends a draw without its draw_ended, at its last litre.
func (a *Adapter) endOpen(id string, d *draw, by string, now time.Time) {
	end := clamp(d.lastLitreAt, now)
	a.engine.ClearSignal(id, end)
	d.open, d.ended, d.endedSeen = false, true, now
	a.engine.UpdateActivity(id, func(r *model.ActivityRecord) {
		r.EndedAt = &end
		if r.Meta == nil {
			r.Meta = map[string]any{}
		}
		r.Meta["closed_by"] = by
	})
	a.logger.Info(msgDrawCut, "draw_id", id, "ended_at", end, "closed_by", by)
}

// closeAll ends every open draw that draw_ended hasn't closed.
func (a *Adapter) closeAll(by string, now time.Time) {
	for id, d := range a.tracker.draws {
		if d.open && !d.byEvent {
			a.endOpen(id, d, by, now)
		}
	}
}

func (a *Adapter) pruneDraws(now time.Time) {
	for id, d := range a.tracker.draws {
		// An open draw nothing ever closed has long expired from the signal
		// store; forget it too.
		if (d.ended && now.Sub(d.endedSeen) > keepEnded) || (d.open && now.Sub(d.expiresAt) > keepEnded) {
			delete(a.tracker.draws, id)
		}
	}
}

func activeMeta(ad wire.ActiveDraw) map[string]any {
	m := map[string]any{"litres": float64(ad.Litres), "kind": string(ad.Kind), "provisional": true}
	if ad.FlowLPerMin != nil {
		m["flow_l_min"] = float64(*ad.FlowLPerMin)
	}
	return m
}

func mergeMeta(r *model.ActivityRecord, m map[string]any) {
	if r.Meta == nil {
		r.Meta = map[string]any{}
	}
	maps.Copy(r.Meta, m)
}
