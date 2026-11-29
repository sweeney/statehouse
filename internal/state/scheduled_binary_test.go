package state

import (
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/device"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/testutil"
)

// A boiler's hot water and heating channels are switched by its timer, not
// by people: a timed run must not look like occupancy, nor count as an
// active device (#97 phase 5). They behave as binary-state devices in every
// other way: activity and cycles from Reading.State.
func TestScheduledBinaryNotOccupancy(t *testing.T) {
	now := time.Date(2026, 11, 30, 6, 30, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Devices = map[string]config.DeviceConfig{
		"hot_water": {Class: device.ClassScheduledBinary, DisplayName: "Hot Water", Scheme: "boiler", Primary: "hw"},
	}
	store := NewStore()
	clock := testutil.NewFakeClock(now)
	engine := NewEngine(cfg, store, clock)
	id := model.DeviceIdentity{Scheme: "boiler", Primary: "hw"}
	on, off := "ON", "OFF"

	engine.IngestReading(id, "energy/boiler/sensor/events", model.Reading{Timestamp: now, State: &off})
	clock.Set(now.Add(time.Minute))
	engine.IngestReading(id, "energy/boiler/sensor/events", model.Reading{Timestamp: now.Add(time.Minute), State: &on})
	engine.Tick()

	d, _ := store.Get("hot_water")
	if d.Activity.State != model.ActivityActive {
		t.Fatalf("activity = %s, want active: it still behaves as a binary-state device", d.Activity.State)
	}
	h := store.House()
	if h.Occupancy.State == model.OccupancyOccupied {
		t.Errorf("a timed hot water run made the house occupied")
	}
	if len(h.ActiveDevices) != 0 {
		t.Errorf("active devices = %v, want none", h.ActiveDevices)
	}

	clock.Set(now.Add(31 * time.Minute))
	engine.IngestReading(id, "energy/boiler/sensor/events", model.Reading{Timestamp: now.Add(31 * time.Minute), State: &off})
	d, _ = store.Get("hot_water")
	if d.Activity.State == model.ActivityActive || store.House().Occupancy.State == model.OccupancyOccupied {
		t.Errorf("after the run: activity %s, occupancy %s", d.Activity.State, store.House().Occupancy.State)
	}
}

func TestScheduledBinaryIsBinaryState(t *testing.T) {
	for _, c := range []string{device.ClassBinaryState, device.ClassScheduledBinary} {
		if !device.IsBinaryState(c) {
			t.Errorf("IsBinaryState(%s) = false", c)
		}
	}
	if device.StalenessSecondsForClass(device.ClassScheduledBinary, nil) != device.StalenessSecondsForClass(device.ClassBinaryState, nil) {
		t.Error("staleness differs from binary_state_device")
	}
}
