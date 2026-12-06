package httpapi

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/model"
)

// #111: the seed reads statehouse's own retained house/state/devices/<id>
// messages back. They are BuildDeviceResponse's output, so its latest must
// decode back into the model.Latest it came from: a field whose JSON name
// drifted between LatestResponse and model.Latest would be lost silently.
func TestDeviceMessageLatestRoundTrips(t *testing.T) {
	seen := time.Date(2026, 12, 6, 12, 40, 16, 0, time.UTC)
	f, b, i := 19.5, true, 120
	src := model.Latest{
		PowerW: &f, VoltageV: &f, EnergyKWh: &f,
		TemperatureC: &f, HumidityPct: &f, PressureHPa: &f, WindSpeedMS: &f, WindDirDeg: &f,
		RainfallMM: &f, IlluminanceLux: &f, UVIndex: &f,
		BatteryRuntimeMins: &f, OnBattery: &b, LowBattery: &b,
		Smoke: &b, Tamper: &b,
		BatteryPct: &f, LinkQuality: &i, RSSI: &i,
		HotWaterSystem:   &model.HotWaterSystem{StoredKWh: &f},
		HotWaterCylinder: &model.HotWaterCylinder{State: "cooling"},
		LastSeen:         seen,
	}
	resp := BuildDeviceResponse(model.Device{ID: "x", Class: "environmental_sensor", Latest: src}, seen.Add(time.Hour), nil)
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := DecodeDeviceLatest(raw)
	if !ok {
		t.Fatal("DecodeDeviceLatest refused BuildDeviceResponse's own output")
	}
	if !reflect.DeepEqual(got, src) {
		t.Errorf("round trip lost fields:\n got %+v\nwant %+v", got, src)
	}
}

func TestDecodeDeviceLatestRefusesNoReading(t *testing.T) {
	for name, raw := range map[string]string{
		"empty latest":   `{"id":"x","latest":{"last_seen":null,"last_seen_ago":null,"stale":false}}`,
		"no latest":      `{"id":"x"}`,
		"not json":       `{`,
		"latest not obj": `{"id":"x","latest":3}`,
	} {
		if _, ok := DecodeDeviceLatest([]byte(raw)); ok {
			t.Errorf("%s: decoded as a reading", name)
		}
	}
}

// The seed handler: only retained messages under <prefix>/state/devices/
// (a broker flags only the ones it replays on subscribe; statehouse's own
// live republishes come unflagged and are ignored), keyed by the topic's id.
func TestSeedHandler(t *testing.T) {
	type call struct {
		id   string
		temp float64
	}
	var calls []call
	h := SeedHandler("house", func(id string, l model.Latest) bool {
		calls = append(calls, call{id, *l.TemperatureC})
		return true
	})
	msg := func(temp float64) []byte {
		v := temp
		b, _ := json.Marshal(BuildDeviceResponse(model.Device{ID: "x", Class: "environmental_sensor",
			Latest: model.Latest{TemperatureC: &v, LastSeen: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}}, time.Now(), nil))
		return b
	}
	h("house/state/devices/office_climate", msg(19.5), true)
	h("house/state/devices/office_climate", msg(20.5), false)                              // live: ignored
	h("house/state/devices/", msg(1), true)                                                // no id
	h("house/state/devices/a/b", msg(2), true)                                             // not one level
	h("other/state/devices/office_climate", msg(3), true)                                  // another prefix
	h("house/state/devices/office_climate", []byte(`{"latest":{"last_seen":null}}`), true) // no reading
	if len(calls) != 1 || calls[0] != (call{"office_climate", 19.5}) {
		t.Errorf("restore calls %+v, want one for office_climate at 19.5", calls)
	}
}
