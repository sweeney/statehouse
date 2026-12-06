package model

import (
	"reflect"
	"testing"
	"time"
)

// Clone shares nothing with its source: every pointer field of a filled
// HotWaterSystem points somewhere new. Walked by reflection, so a field
// added later without a line in Clone fails here.
func TestHotWaterSystemCloneSharesNoPointers(t *testing.T) {
	f, b, s, ts := 1.5, true, "cold", time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	src := &HotWaterSystem{
		StoredKWh: &f, UsableL40: &f, UsableL40Low: &f, LowHotWater: &b,
		Partial: &HotWaterPartial{Missing: []string{"x"}},
		State:   &s, StateSince: &ts,
		ContinuousFlow: &ContinuousFlow{Litres: 1},
	}
	c := src.Clone()
	sv, cv := reflect.ValueOf(src).Elem(), reflect.ValueOf(c).Elem()
	for i := range sv.NumField() {
		name := sv.Type().Field(i).Name
		if sv.Field(i).Kind() != reflect.Pointer {
			continue
		}
		if sv.Field(i).IsNil() {
			t.Fatalf("%s: fill it in this test", name)
		}
		if sv.Field(i).Pointer() == cv.Field(i).Pointer() {
			t.Errorf("%s: the clone shares its source's pointer", name)
		}
		if !reflect.DeepEqual(sv.Field(i).Interface(), cv.Field(i).Interface()) {
			t.Errorf("%s: the clone's value differs", name)
		}
	}
}
