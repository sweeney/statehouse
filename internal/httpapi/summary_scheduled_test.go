package httpapi

import (
	"testing"

	"github.com/sweeney/statehouse/internal/device"
	"github.com/sweeney/statehouse/internal/model"
)

// The summary's active_count follows the house's own rule: a timed boiler
// channel running is not an active device, so /state's summary and
// house.active_devices agree (#103).
func TestSummaryExcludesScheduledBinary(t *testing.T) {
	devs := map[string]DeviceResponse{
		"hot_water": {Class: device.ClassScheduledBinary, Activity: ActivityResponse{State: model.ActivityActive}},
		"kettle":    {Class: device.ClassShortBurst, Activity: ActivityResponse{State: model.ActivityActive}},
	}
	if got := buildSummary(devs).ActiveCount; got != 1 {
		t.Errorf("active_count = %d, want 1 (the kettle only)", got)
	}
}
