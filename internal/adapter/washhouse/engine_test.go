package washhouse

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/state"
	"github.com/sweeney/statehouse/internal/testutil"
)

// Against the real engine: a draw makes the house occupied, and once it
// ends the house's own quiet_after runs from ended_at, not from when
// draw_ended arrived. No adapter tail (#97 D3).
func TestDrawDrivesHouseOccupancy(t *testing.T) {
	cfg := config.Default()
	store := state.NewStore()
	clock := testutil.NewFakeClock(t0.Add(-time.Hour))
	engine := state.NewEngine(cfg, store, clock)
	a := New(engine, base, nil)

	engine.Tick()
	if got := store.House().Occupancy.State; got == model.OccupancyOccupied {
		t.Fatalf("occupied before any draw: %q", got)
	}

	a.HandleMessage(base+"/status", statusMsg(t, "HEARTBEAT", true, true, t0.Add(-time.Minute)), true)
	clock.Set(t0.Add(time.Second))
	a.HandleMessage(base+"/events", started(t, active(drawID, t0, t0, 1)), false)
	engine.Tick()
	if got := store.House().Occupancy.State; got != model.OccupancyOccupied {
		t.Fatalf("occupancy during a draw = %q, want occupied", got)
	}

	end := t0.Add(4 * time.Minute)
	clock.Set(end.Add(65 * time.Second))
	a.HandleMessage(base+"/events", ended(t, drawID, t0, end, 24), false)
	if got := store.LastSignalAt(); !got.Equal(end) {
		t.Fatalf("LastSignalAt = %v, want ended_at %v", got, end)
	}

	clock.Set(end.Add(cfg.House.QuietAfter - time.Minute))
	engine.Tick()
	if got := store.House().Occupancy.State; got != model.OccupancyOccupied {
		t.Errorf("occupancy within quiet_after of ended_at = %q, want occupied", got)
	}
	clock.Set(end.Add(cfg.House.QuietAfter + time.Minute))
	engine.Tick()
	if got := store.House().Occupancy.State; got == model.OccupancyOccupied {
		t.Errorf("still occupied past quiet_after of ended_at")
	}
	if recs := store.RecentActivity(10); len(recs) != 1 || recs[0].ID != drawID || recs[0].Type != "hot_water_draw" {
		t.Errorf("activity = %+v", recs)
	}
}

// The activity log keeps the last state.ActivityLogSize records. A long
// blind spell outlives its record when draws fill the log meanwhile; the
// restore must still leave exactly one complete, ended record (#102).
func TestLostRecordSurvivesLogEviction(t *testing.T) {
	cfg := config.Default()
	store := state.NewStore()
	clock := testutil.NewFakeClock(time.Date(2001, 1, 1, 0, 36, 0, 0, time.UTC)) // after tank_lost
	engine := state.NewEngine(cfg, store, clock)
	a := New(engine, base, nil)
	a.HandleMessage(base+"/events", golden(t, "event-tank-lost.golden"), false)
	for i := 0; i < state.ActivityLogSize+10; i++ {
		ts := t0.Add(time.Duration(i+1) * 30 * time.Minute)
		clock.Set(ts.Add(time.Minute))
		a.HandleMessage(base+"/events", ended(t, fmt.Sprintf("d-%d", i), ts, ts, 1), false)
	}
	clock.Set(time.Date(2001, 1, 3, 0, 0, 0, 0, time.UTC))
	a.HandleMessage(base+"/events", golden(t, "event-tank-restored.golden"), false)
	var lost []model.ActivityRecord
	for _, r := range store.RecentActivity(state.ActivityLogSize) {
		if r.Type == typeTankLost {
			lost = append(lost, r)
		}
	}
	since := time.Date(2001, 1, 1, 0, 30, 17, 0, time.UTC)
	if len(lost) != 1 || lost[0].EndedAt == nil || !lost[0].StartedAt.Equal(since) ||
		lost[0].Meta["reason"] != "probes" || lost[0].Meta["errors"] != "not_present=5" {
		t.Fatalf("lost records = %+v", lost)
	}
}

// Records' Meta maps must not be shared between the log and its readers:
// a draw updates its record at every litre, and a reader (the HTTP
// handler) encodes Meta outside the log's lock. Run with -race (#102).
func TestActivityMetaNotShared(t *testing.T) {
	cfg := config.Default()
	store := state.NewStore()
	clock := testutil.NewFakeClock(time.Date(2001, 1, 1, 0, 36, 0, 0, time.UTC))
	engine := state.NewEngine(cfg, store, clock)
	a := New(engine, base, nil)
	a.HandleMessage(base+"/status", statusMsg(t, wire.StatusHeartbeat, true, true, clock.Now()), true)
	a.HandleMessage(base+"/events", started(t, active(drawID, t0, t0, 1)), false)
	a.HandleMessage(base+"/events", golden(t, "event-tank-lost.golden"), false)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			for _, r := range store.RecentActivity(state.ActivityLogSize) {
				_, _ = json.Marshal(r.Meta)
			}
		}
	}()
	for i := 0; i < 200; i++ {
		a.HandleMessage(base+"/events", updated(t, active(drawID, t0, t0.Add(time.Duration(i)*time.Second), float64(i))), false)
		a.HandleMessage(base+"/events", golden(t, "event-tank-lost.golden"), false) // redelivered
	}
	<-done
}
