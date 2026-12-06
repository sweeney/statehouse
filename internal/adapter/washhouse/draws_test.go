package washhouse

import (
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"testing"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/model"
)

// fakeEngine keeps signals the way state.SignalStore does: lastAt is a
// high-water mark advanced by Upsert's Since and by ClearAt's time.
type fakeEngine struct {
	mu      sync.Mutex
	now     time.Time
	signals map[string]model.ActivitySignal
	lastAt  time.Time
	records []model.ActivityRecord
	ingests int
	clears  map[string][]time.Time

	configured map[string]bool
	readings   map[string][]model.Reading
	avail      map[string]model.Availability
}

func newFake(now time.Time) *fakeEngine {
	return &fakeEngine{now: now, signals: map[string]model.ActivitySignal{}, clears: map[string][]time.Time{},
		configured: map[string]bool{}, readings: map[string][]model.Reading{}, avail: map[string]model.Availability{}}
}

// The device side: configured primaries, readings and availability by
// primary.
func (f *fakeEngine) Configured(id model.DeviceIdentity) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return id.Scheme == SchemeName && f.configured[id.Primary]
}

func (f *fakeEngine) IngestReading(id model.DeviceIdentity, _ string, r model.Reading) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readings[id.Primary] = append(f.readings[id.Primary], r)
	f.avail[id.Primary] = model.AvailabilityOnline
}

func (f *fakeEngine) SetAvailability(id model.DeviceIdentity, _ string, a model.Availability) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.avail[id.Primary] = a
}

func (f *fakeEngine) DeclareAvailabilitySource(model.DeviceIdentity, string) {}

func (f *fakeEngine) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeEngine) set(t time.Time) {
	f.mu.Lock()
	f.now = t
	f.mu.Unlock()
}

func (f *fakeEngine) IngestSignal(s model.ActivitySignal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signals[s.ID] = s
	f.ingests++
	if s.Since.After(f.lastAt) {
		f.lastAt = s.Since
	}
}

func (f *fakeEngine) ClearSignal(id string, ts time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.signals, id)
	f.clears[id] = append(f.clears[id], ts)
	if ts.After(f.lastAt) {
		f.lastAt = ts
	}
}

func (f *fakeEngine) RecordActivity(r model.ActivityRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, r)
}

func (f *fakeEngine) UpdateActivity(id string, fn func(*model.ActivityRecord)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.records) - 1; i >= 0; i-- {
		if f.records[i].ID == id {
			fn(&f.records[i])
			return
		}
	}
}

func (f *fakeEngine) UpsertActivity(r model.ActivityRecord, fn func(*model.ActivityRecord)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.records) - 1; i >= 0; i-- {
		if f.records[i].ID == r.ID {
			fn(&f.records[i])
			return
		}
	}
	f.records = append(f.records, r)
}

func (f *fakeEngine) signal(id string) (model.ActivitySignal, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.signals[id]
	return s, ok
}

func (f *fakeEngine) last() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastAt
}

// record is the one record for id; it fails if there are none or several.
func (f *fakeEngine) record(t *testing.T, id string) model.ActivityRecord {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.ActivityRecord
	for _, r := range f.records {
		if r.ID == id {
			out = append(out, r)
		}
	}
	if len(out) != 1 {
		t.Fatalf("records for %s = %d, want 1: %+v", id, len(out), out)
	}
	return out[0]
}

// The goldens' fake epoch.
var t0 = time.Date(2001, 1, 1, 0, 10, 10, 308e6, time.UTC)

const drawID = "20001231T235443Z-76"

func at(d time.Duration) time.Time { return t0.Add(d) }
func wt(t time.Time) wire.Time     { return wire.Time{Time: t} }
func num(x float64) *wire.Num      { n := wire.Num(x); return &n }

func active(id string, start, last time.Time, litres float64) wire.ActiveDraw {
	return wire.ActiveDraw{DrawID: id, StartedAt: wt(start), LastLitreAt: wt(last),
		Litres: wire.Num(litres), FlowLPerMin: num(6), Kind: wire.KindShower}
}

func eventMsg(t *testing.T, e wire.Event) []byte {
	t.Helper()
	b, err := wire.EncodeEvent(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func started(t *testing.T, ad wire.ActiveDraw) []byte {
	return eventMsg(t, wire.Event{Event: wire.EventDrawStarted, Timestamp: ad.StartedAt, ActiveDraw: &ad})
}

func updated(t *testing.T, ad wire.ActiveDraw) []byte {
	return eventMsg(t, wire.Event{Event: wire.EventDrawUpdated, Timestamp: ad.LastLitreAt, ActiveDraw: &ad})
}

func ended(t *testing.T, id string, start, end time.Time, litres float64) []byte {
	return eventMsg(t, wire.Event{Event: wire.EventDrawEnded, Timestamp: wt(end.Add(time.Minute)),
		DrawEnded: &wire.DrawEnded{DrawID: id, StartedAt: wt(start), EndedAt: wt(end),
			DurationS: wire.Num(end.Sub(start).Seconds()), Litres: wire.Num(litres),
			VolumeKind: wire.VolumeMetered, FlowLPerMin: num(6.3), Kind: wire.KindShower,
			MeterFrom: wire.MeterRef{CountingSince: wt(t0), Seq: 1},
			MeterTo:   wire.MeterRef{CountingSince: wt(t0), Seq: 2}}})
}

// stateMsg is state-draw.golden at ts with the given active_draw.
func stateMsg(t *testing.T, ts time.Time, ad *wire.ActiveDraw) []byte {
	t.Helper()
	s, err := wire.DecodeState(golden(t, "state-draw.golden"))
	if err != nil {
		t.Fatal(err)
	}
	s.Timestamp = wt(ts)
	s.Meter.Timestamp = &wire.Time{Time: ts}
	s.ActiveDraw = ad
	// The system state as washhouse would give it (WIRE.md, System
	// state): drawing exactly while active_draw is set, dated at its first
	// litre; else cooling. state_since is never after the State.
	s.State, s.StateSince = wire.SystemCooling, &wire.Time{Time: ts}
	if ad != nil {
		s.State = wire.SystemDrawing
		if ad.StartedAt.Before(ts) {
			s.StateSince = &wire.Time{Time: ad.StartedAt.Time}
		}
	}
	b, err := wire.EncodeState(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func statusMsg(t *testing.T, ev wire.StatusEvent, online, ready bool, ts time.Time) []byte {
	t.Helper()
	if ev == wire.StatusLWT {
		return wire.LWT()
	}
	s := wire.Status{Online: online, Event: ev, Timestamp: wt(ts), Version: "test",
		Ready: ready, Tanks: []string{"hot_water_cylinder_left", "hot_water_cylinder_right"}}
	if ev == wire.StatusShutdown {
		r := "signal"
		s.Reason = &r
	}
	b, err := wire.EncodeStatus(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type rig struct {
	t    *testing.T
	a    *Adapter
	f    *fakeEngine
	logs *captureHandler
}

func newRig(t *testing.T, now time.Time) *rig {
	t.Helper()
	f := newFake(now)
	logs := &captureHandler{}
	return &rig{t: t, a: New(f, base, slog.New(logs)), f: f, logs: logs}
}

func (r *rig) events(b []byte)          { r.a.HandleMessage(base+"/events", b, false) }
func (r *rig) state(b []byte, ret bool) { r.a.HandleMessage(base+"/state", b, ret) }
func (r *rig) status(b []byte, ret bool) {
	r.a.HandleMessage(base+"/status", b, ret)
}
func (r *rig) online() { r.status(statusMsg(r.t, wire.StatusHeartbeat, true, true, r.f.Now()), true) }

func (r *rig) mustOpen(id string, since time.Time) model.ActivitySignal {
	r.t.Helper()
	s, ok := r.f.signal(id)
	if !ok {
		r.t.Fatalf("signal %s not held", id)
	}
	if !s.Since.Equal(since) {
		r.t.Errorf("signal since %v, want %v", s.Since, since)
	}
	if s.Source != "washhouse" || s.Type != "hot_water_draw" || s.Location != "house" || s.Confidence != 1 {
		r.t.Errorf("signal = %+v", s)
	}
	return s
}

func (r *rig) mustClosed(id string, lastAt time.Time) {
	r.t.Helper()
	if _, ok := r.f.signal(id); ok {
		r.t.Errorf("signal %s still held", id)
	}
	if got := r.f.last(); !got.Equal(lastAt) {
		r.t.Errorf("last activity %v, want %v", got, lastAt)
	}
}

func TestQoS(t *testing.T) {
	a := New(nil, base, nil)
	for _, c := range []struct {
		filter string
		want   byte
	}{
		{base + "/events", 1}, {base + "/status", 1}, {base + "/state", 0}, {base + "/tank/+", 0},
	} {
		if got := a.QoS(c.filter); got != c.want {
			t.Errorf("QoS(%s) = %d, want %d", c.filter, got, c.want)
		}
	}
}

// A draw is presence from started_at to ended_at, never the events' own
// later timestamps.
func TestDrawLifecycle(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	ad := active(drawID, t0, t0, 1)
	r.events(started(t, ad))
	s := r.mustOpen(drawID, t0)
	if !s.ExpiresAt.Equal(t0.Add(drawTTL)) {
		t.Errorf("expires %v, want last litre + 30 min", s.ExpiresAt)
	}
	if rec := r.f.record(t, drawID); rec.EndedAt != nil || rec.Meta["provisional"] != true {
		t.Errorf("record on start = %+v", rec)
	}

	r.f.set(at(5 * time.Minute))
	r.events(updated(t, active(drawID, t0, at(5*time.Minute), 30)))
	if s := r.mustOpen(drawID, t0); !s.ExpiresAt.Equal(at(5*time.Minute + drawTTL)) {
		t.Errorf("expiry not refreshed: %v", s.ExpiresAt)
	}
	if rec := r.f.record(t, drawID); rec.Meta["litres"] != 30.0 {
		t.Errorf("litres = %v", rec.Meta["litres"])
	}

	end := at(7*time.Minute + 36300*time.Millisecond)
	r.f.set(end.Add(70 * time.Second))
	r.events(ended(t, drawID, t0, end, 50))
	r.mustClosed(drawID, end)
	rec := r.f.record(t, drawID)
	if rec.EndedAt == nil || !rec.EndedAt.Equal(end) || !rec.StartedAt.Equal(t0) {
		t.Errorf("record times = %v .. %v", rec.StartedAt, rec.EndedAt)
	}
	if rec.Meta["litres"] != 50.0 || rec.Meta["provisional"] != false || rec.Meta["kind"] != "shower" {
		t.Errorf("record meta = %v", rec.Meta)
	}
	if _, cut := rec.Meta["closed_by"]; cut {
		t.Error("a draw with its draw_ended was marked cut")
	}
}

// A one-litre draw: draw_started, then draw_ended about 65 s later with
// ended_at == started_at. It is cleared at started_at.
func TestOneLitreDraw(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	r.f.set(at(65 * time.Second))
	r.events(ended(t, drawID, t0, t0, 1))
	r.mustClosed(drawID, t0)
}

// draw_ended for a draw statehouse never saw start still counts.
func TestDrawEndedUnknownCounts(t *testing.T) {
	end := at(3 * time.Minute)
	r := newRig(t, end.Add(time.Minute))
	r.events(ended(t, drawID, t0, end, 12))
	r.mustClosed(drawID, end)
	if rec := r.f.record(t, drawID); rec.EndedAt == nil || !rec.StartedAt.Equal(t0) {
		t.Errorf("record = %+v", rec)
	}
}

// State's active_draw moving on closes the draw at State's last litre, which
// is fresher than draw_updated's. The draw_ended that follows (a different
// topic, so in any order) updates the record and never reopens the draw.
func TestStateClosesDrawThenDrawEndedFinalises(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	last := at(2 * time.Minute)
	r.f.set(last)
	ad := active(drawID, t0, last, 12)
	r.state(stateMsg(t, last, &ad), false)
	r.f.set(last.Add(61 * time.Second))
	r.state(stateMsg(t, last.Add(61*time.Second), nil), false)
	r.mustClosed(drawID, last)
	if rec := r.f.record(t, drawID); rec.Meta["closed_by"] != closedByState || rec.EndedAt == nil {
		t.Errorf("record = %+v", rec)
	}

	r.f.set(last.Add(70 * time.Second))
	r.events(ended(t, drawID, t0, last, 12))
	r.mustClosed(drawID, last)
	rec := r.f.record(t, drawID)
	if _, cut := rec.Meta["closed_by"]; cut || rec.Meta["provisional"] != false {
		t.Errorf("draw_ended didn't finalise the record: %v", rec.Meta)
	}

	// A late draw_updated, or the retained State replayed, reopens nothing.
	r.events(updated(t, ad))
	r.state(stateMsg(t, last.Add(80*time.Second), &ad), false)
	if _, ok := r.f.signal(drawID); ok {
		t.Error("an ended draw was reopened")
	}
}

// draw_ended can arrive before the last draw_updated: still never reopened.
func TestUpdateAfterEndIgnored(t *testing.T) {
	r := newRig(t, at(2*time.Minute))
	r.online()
	r.events(ended(t, drawID, t0, at(time.Minute), 6))
	r.events(updated(t, active(drawID, t0, at(time.Minute), 6)))
	r.events(started(t, active(drawID, t0, t0, 1)))
	r.mustClosed(drawID, at(time.Minute))
	// Even one claiming later litres: draw_ended is final.
	r.events(updated(t, active(drawID, t0, at(90*time.Second), 7)))
	r.mustClosed(drawID, at(time.Minute))
}

// A State from before a draw's last litre can't end it: State is QoS 0 on
// another topic and can arrive after a newer draw_started.
func TestOldStateDoesNotEndNewerDraw(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	r.state(stateMsg(t, t0.Add(-time.Second), nil), false)
	r.mustOpen(drawID, t0)
}

// A State older than one already applied is ignored.
func TestOutOfOrderStateIgnored(t *testing.T) {
	r := newRig(t, at(time.Minute))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	ad := active(drawID, t0, at(time.Minute), 5)
	r.state(stateMsg(t, at(2*time.Minute), &ad), false)
	// Newer than the last litre, but older than the State already applied.
	r.state(stateMsg(t, at(90*time.Second), nil), false)
	r.mustOpen(drawID, t0)
}

// Two draws overlap in delivery: the next draw's draw_started can arrive just
// before the last one's draw_ended. Each is keyed on its own id.
func TestOverlappingDraws(t *testing.T) {
	const next = "20001231T235443Z-99"
	r := newRig(t, at(time.Minute))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	r.events(started(t, active(next, at(50*time.Second), at(50*time.Second), 1)))
	r.events(ended(t, drawID, t0, at(10*time.Second), 3))
	if _, ok := r.f.signal(drawID); ok {
		t.Error("first draw still held")
	}
	r.mustOpen(next, at(50*time.Second))
}

// SHUTDOWN, LWT and STARTUP each end an open draw at its last litre.
func TestStatusEndsCutDraw(t *testing.T) {
	for _, c := range []struct {
		name string
		msg  func(*testing.T, time.Time) []byte
		by   string
	}{
		{"shutdown", func(t *testing.T, ts time.Time) []byte {
			return statusMsg(t, wire.StatusShutdown, false, false, ts)
		}, closedByOffline},
		{"lwt", func(t *testing.T, ts time.Time) []byte { return wire.LWT() }, closedByOffline},
		{"startup", func(t *testing.T, ts time.Time) []byte {
			return statusMsg(t, wire.StatusStartup, true, false, ts)
		}, closedByRestart},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, at(time.Second))
			r.online()
			r.events(started(t, active(drawID, t0, t0, 1)))
			last := at(40 * time.Second)
			r.events(updated(t, active(drawID, t0, last, 4)))
			r.f.set(at(10 * time.Minute))
			r.status(c.msg(t, r.f.Now()), false)
			r.mustClosed(drawID, last)
			if rec := r.f.record(t, drawID); rec.Meta["closed_by"] != c.by {
				t.Errorf("closed_by = %v, want %s", rec.Meta["closed_by"], c.by)
			}
			if r.logs.count(msgDrawCut) != 1 {
				t.Errorf("cut draws logged = %d, want 1", r.logs.count(msgDrawCut))
			}
		})
	}
}

// Statehouse restarting mid-draw: the retained State's active_draw, gated
// on the retained status, in either arrival order.
func TestRestartRetainedActiveDraw(t *testing.T) {
	last := at(5 * time.Minute)
	for _, c := range []struct {
		name     string
		stateAt  time.Time // the State's timestamp
		now      time.Time
		online   bool
		wantOpen bool
		by       string
	}{
		{"running", last.Add(20 * time.Second), last.Add(30 * time.Second), true, true, ""},
		{"meter ended it", last.Add(61 * time.Second), last.Add(65 * time.Second), true, false, closedStale},
		{"stale state", last.Add(20 * time.Second), last.Add(20*time.Second + stateFresh + time.Second), true, false, closedStale},
		{"washhouse offline", last.Add(20 * time.Second), last.Add(30 * time.Second), false, false, closedByOffline},
	} {
		for _, statusFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/status first %t", c.name, statusFirst), func(t *testing.T) {
				r := newRig(t, c.now)
				ad := active(drawID, t0, last, 30)
				st := statusMsg(t, wire.StatusHeartbeat, true, true, c.now.Add(-time.Minute))
				if !c.online {
					st = wire.LWT()
				}
				if statusFirst {
					r.status(st, true)
				}
				r.state(stateMsg(t, c.stateAt, &ad), true)
				if !statusFirst {
					if _, ok := r.f.signal(drawID); ok {
						t.Fatal("opened before status was known")
					}
					r.status(st, true)
				}
				if c.wantOpen {
					r.mustOpen(drawID, t0)
					return
				}
				r.mustClosed(drawID, last)
				if rec := r.f.record(t, drawID); rec.Meta["closed_by"] != c.by || rec.EndedAt == nil {
					t.Errorf("record = %+v", rec)
				}
			})
		}
	}
}

// A draw cut by an LWT that continues after washhouse comes back (same
// draw_id, new litres) is reopened, in its one record.
func TestCutDrawContinuesAfterReconnect(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	r.f.set(at(time.Minute))
	r.status(wire.LWT(), false)
	r.mustClosed(drawID, t0)

	r.f.set(at(90 * time.Second))
	r.status(statusMsg(t, wire.StatusStartup, true, true, r.f.Now()), false)
	// The same litres again: a replay, not a continuation.
	same := active(drawID, t0, t0, 1)
	r.state(stateMsg(t, at(85*time.Second), &same), false)
	if _, ok := r.f.signal(drawID); ok {
		t.Fatal("reopened on a replay")
	}
	more := active(drawID, t0, at(88*time.Second), 9)
	r.state(stateMsg(t, at(89*time.Second), &more), false)
	r.mustOpen(drawID, t0)
	rec := r.f.record(t, drawID)
	if rec.EndedAt != nil {
		t.Error("reopened record still ended")
	}
	if _, cut := rec.Meta["closed_by"]; cut {
		t.Error("reopened record still marked cut")
	}
	if r.logs.count(msgDrawReopened) != 1 {
		t.Errorf("reopen logged %d times", r.logs.count(msgDrawReopened))
	}
}

func TestDrawBalanced(t *testing.T) {
	r := newRig(t, at(30*time.Minute))
	r.events(ended(t, drawID, t0, at(7*time.Minute), 50))
	r.events(golden(t, "event-draw-balanced.golden"))
	rec := r.f.record(t, drawID)
	shares, ok := rec.Meta["shares"].(map[string]any)
	if !ok || len(shares) != 2 || rec.Meta["masked_by_reheat"] != false {
		t.Fatalf("meta = %v", rec.Meta)
	}
	if _, ok := r.f.signal(drawID); ok {
		t.Error("draw_balanced opened a signal")
	}

	// Masked: no shares, the reasons kept.
	const masked = "20001231T150913Z-1784"
	r.events(ended(t, masked, t0, at(6*time.Minute), 80))
	r.events(golden(t, "event-draw-balanced-masked.golden"))
	m := r.f.record(t, masked).Meta
	if _, has := m["shares"]; has || m["masked_by_reheat"] != true {
		t.Errorf("masked meta = %v", m)
	}
	if rs, _ := m["reasons"].([]string); len(rs) != 4 {
		t.Errorf("reasons = %v", m["reasons"])
	}
	// One for a draw statehouse has no record of is a no-op.
	r.f.records = nil
	r.events(golden(t, "event-draw-balanced.golden"))
	if len(r.f.records) != 0 {
		t.Error("draw_balanced made a record")
	}
}

// washhouse times ahead of statehouse's clock never push the house's last
// activity into the future.
func TestFutureTimesClamped(t *testing.T) {
	now := at(time.Minute)
	r := newRig(t, now)
	r.online()
	r.events(started(t, active(drawID, now.Add(time.Hour), now.Add(time.Hour), 1)))
	r.mustOpen(drawID, now)
	r.events(ended(t, drawID, now.Add(time.Hour), now.Add(2*time.Hour), 1))
	r.mustClosed(drawID, now)
}

// State goes out at every litre; the signal is refreshed at most once a
// minute of expiry, not per litre.
func TestRefreshThrottled(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	for i := 1; i <= 30; i++ { // a litre every 6 s for 3 min
		ts := at(time.Duration(i) * 6 * time.Second)
		r.f.set(ts)
		ad := active(drawID, t0, ts, float64(i))
		r.state(stateMsg(t, ts, &ad), false)
	}
	if n := r.f.ingests; n < 3 || n > 5 {
		t.Errorf("signal asserted %d times over 3 min, want about one a minute", n)
	}
}

func TestEndedDrawsForgotten(t *testing.T) {
	r := newRig(t, at(time.Minute))
	r.events(ended(t, drawID, t0, t0, 1))
	r.f.set(at(keepEnded + 2*time.Minute))
	r.events(ended(t, "other", at(keepEnded), at(keepEnded), 1))
	r.a.drawMu.Lock()
	_, kept := r.a.tracker.draws[drawID]
	r.a.drawMu.Unlock()
	if kept {
		t.Error("an ended draw was kept past keepEnded")
	}
}

// paho delivers concurrently. Whatever the interleaving, a draw that ended
// is not held, and the race detector sees no unguarded state.
func TestDrawsConcurrent(t *testing.T) {
	for run := 0; run < 20; run++ {
		r := newRig(t, at(10*time.Minute))
		r.online()
		last := at(2 * time.Minute)
		ad := active(drawID, t0, last, 12)
		msgs := []func(){
			func() { r.events(started(t, active(drawID, t0, t0, 1))) },
			func() { r.events(updated(t, ad)) },
			func() { r.state(stateMsg(t, last, &ad), false) },
			func() { r.state(stateMsg(t, last.Add(61*time.Second), nil), false) },
			func() { r.events(ended(t, drawID, t0, last, 12)) },
		}
		rand.Shuffle(len(msgs), func(i, j int) { msgs[i], msgs[j] = msgs[j], msgs[i] })
		var wg sync.WaitGroup
		for _, m := range msgs {
			wg.Add(1)
			go func() { defer wg.Done(); m() }()
		}
		wg.Wait()
		r.mustClosed(drawID, last)
	}
}

// washhouse confirms a draw a few seconds after its first litre and dates
// draw_started at that litre (timestamp == started_at, as in
// event-draw-started.golden). A State published in between has active_draw
// null and a timestamp after started_at; delivered after draw_started (no
// cross-topic order), it must not cut the draw. A null active_draw ends a
// draw only once the State is nullEndAfter past its last litre; a State
// naming another draw ends it at once (#99).
func TestStateBeforeConfirmationDoesNotCut(t *testing.T) {
	r := newRig(t, at(5*time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1))) // timestamp == started_at
	r.state(stateMsg(t, at(2*time.Second), nil), false)
	r.mustOpen(drawID, t0)
	r.f.set(at(35 * time.Second))
	r.state(stateMsg(t, at(30*time.Second), nil), false) // the next sweep
	r.mustOpen(drawID, t0)
	if n := r.logs.count(msgDrawCut); n != 0 {
		t.Errorf("cut logged %d times", n)
	}
	// Past nullEndAfter, a null State ends it, at the last litre.
	r.f.set(at(70 * time.Second))
	r.state(stateMsg(t, at(65*time.Second), nil), false)
	r.mustClosed(drawID, t0)
}

// A State naming a different draw ends the old one at once.
func TestStateNamingNextDrawEndsAtOnce(t *testing.T) {
	r := newRig(t, at(15*time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	next := active("20001231T235443Z-99", at(10*time.Second), at(10*time.Second), 1)
	r.state(stateMsg(t, at(12*time.Second), &next), false)
	if _, ok := r.f.signal(drawID); ok {
		t.Error("old draw still held after a State named the next")
	}
	r.mustOpen(next.DrawID, at(10*time.Second))
}

// washhouse dies mid-draw: the LWT ends the draw, but the retained State
// stays frozen naming it, and every MQTT reconnect redelivers both. Once
// the ended draw is forgotten (keepEnded), that State must not record it
// again (#99).
func TestFrozenRetainedStateRecordsOnce(t *testing.T) {
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	last := at(20 * time.Second)
	ad := active(drawID, t0, last, 3)
	r.f.set(at(25 * time.Second))
	frozen := stateMsg(t, at(25*time.Second), &ad)
	r.state(frozen, false)
	r.status(wire.LWT(), false)
	for i := 1; i <= 4; i++ {
		r.f.set(at(time.Duration(i) * 3 * time.Hour))
		r.events(ended(t, fmt.Sprintf("other-%d", i), r.f.Now().Add(-2*time.Minute), r.f.Now().Add(-time.Minute), 1)) // prunes
		r.status(wire.LWT(), true)
		r.state(frozen, true)
	}
	r.f.record(t, drawID) // exactly one
	if n := r.logs.count(msgDrawCut); n != 1 {
		t.Errorf("cut logged %d times, want 1", n)
	}
}

// The frozen-State ignore is judged on washhouse's clock, the pruning on
// statehouse's. With washhouse a minute ahead, there must be no moment
// where the draw is forgotten but its frozen State still counts (#99).
func TestFrozenRetainedStateWithClockSkew(t *testing.T) {
	const skew = time.Minute // washhouse ahead
	r := newRig(t, at(time.Second))
	r.online()
	r.events(started(t, active(drawID, t0, t0, 1)))
	ad := active(drawID, t0, at(20*time.Second).Add(skew), 3)
	frozen := stateMsg(t, at(25*time.Second).Add(skew), &ad)
	r.f.set(at(25 * time.Second))
	r.state(frozen, false)
	r.status(wire.LWT(), false)
	// Just past the prune: the draw is forgotten.
	r.f.set(at(25*time.Second + keepEnded + time.Second))
	r.events(ended(t, "other", r.f.Now().Add(-2*time.Minute), r.f.Now().Add(-time.Minute), 1))
	r.status(wire.LWT(), true)
	r.state(frozen, true)
	r.f.record(t, drawID) // exactly one
}
