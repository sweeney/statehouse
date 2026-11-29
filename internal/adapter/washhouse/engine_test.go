package washhouse

import (
	"testing"
	"time"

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
