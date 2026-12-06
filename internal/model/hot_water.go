package model

import (
	"maps"
	"slices"
	"time"
)

// The hot water figures are washhouse's estimates (sweeney/washhouse,
// docs/WIRE.md), relayed and never judged by statehouse. Each is a snapshot:
// a reading replaces the device's whole object, so a figure washhouse turns
// to null (unknown) is null here too, never the last known value. Unknown
// is null on the wire, never 0.

// HotWaterSystem is the hot water system as a whole: washhouse's
// {base}/state, the cylinders' totals.
type HotWaterSystem struct {
	// The tanks summed; all null while any cylinder is blind.
	StoredKWh    *float64 `json:"stored_kwh"`
	UsableL40    *float64 `json:"usable_l40"`
	UsableL40Low *float64 `json:"usable_l40_low"`
	// LowHotWater is washhouse's verdict, with its hysteresis. Null when it
	// can't tell; never true from a partial.
	LowHotWater *bool `json:"low_hot_water"`
	// Partial is the known cylinders' totals while one or more are blind:
	// lower bounds, never folded into the totals above. Null otherwise.
	Partial *HotWaterPartial `json:"partial"`
	// State is washhouse's verdict on the whole system, a closed vocabulary
	// by precedence: "drawing" (the meter's draw), "heating", "cold",
	// "cooling" or "unknown" (washhouse WIRE.md, System state). Null from a
	// washhouse older than wire v0.3.0, which gives none. Relayed, never
	// derived here, and never device activity: hot_water_system counts as
	// an active device, so it would count draws twice (they are already a
	// signal) and count timer reheats as occupancy.
	State *string `json:"state"`
	// StateSince is when State last changed, in washhouse's event time; a
	// change to drawing is dated at the draw's first litre. Null until
	// washhouse first judges a change after it starts or reloads.
	StateSince *time.Time `json:"state_since"`
	// ContinuousFlow is creep through the meter (a dribbling tap, the loop
	// circulating) while it lasts; null otherwise. Never occupancy.
	ContinuousFlow *ContinuousFlow `json:"continuous_flow"`
}

// HotWaterPartial is the known cylinders' totals while Missing are blind.
type HotWaterPartial struct {
	Missing      []string `json:"missing"`
	StoredKWh    float64  `json:"stored_kwh"`
	UsableL40    float64  `json:"usable_l40"`
	UsableL40Low float64  `json:"usable_l40_low"`
}

// ContinuousFlow is a span of creep: slow lone litres.
type ContinuousFlow struct {
	Since       time.Time `json:"since"`
	Last        time.Time `json:"last"`
	Litres      float64   `json:"litres"`
	FlowLPerMin float64   `json:"flow_l_min"`
}

// HotWaterCylinder is one cylinder: washhouse's {base}/tank/{device_id}.
// These are washhouse's estimates, not probe readings; tanktemp's probes
// are their own devices. UsableL40 is an upper bound: plan on UsableL40Low.
type HotWaterCylinder struct {
	// State is washhouse's tank state, a closed vocabulary: "heating",
	// "drawing", "cooling" or "unknown".
	State string `json:"state"`
	// HeatSource is "hw" or "ch" while heating, null otherwise.
	HeatSource *string `json:"heat_source"`
	// SweepAt is the tanktemp sweep these figures come from; null before
	// the first. Freshness is judged on it, not on when washhouse sent it.
	SweepAt      *time.Time `json:"sweep_at"`
	StoredKWh    *float64   `json:"stored_kwh"`
	MeanC        *float64   `json:"mean_c"`
	TopC         *float64   `json:"top_c"`
	HotL         *float64   `json:"hot_l"`
	UsableL40    *float64   `json:"usable_l40"`
	UsableL40Low *float64   `json:"usable_l40_low"`
	PowerKW      *float64   `json:"power_kw"`
	ProbesOK     *int       `json:"probes_ok"`
	ProbesTotal  *int       `json:"probes_total"`
	// Fault is why the cylinder is or was blind; null when it isn't. A
	// blind cylinder stays online, with null figures and this set.
	Fault *HotWaterFault `json:"fault"`
}

// HotWaterFault is why a cylinder is blind, since when, tanktemp's error
// codes in its latest sweep, counted, and when it was declared lost (null
// until then). It holds until the cylinder is restored.
type HotWaterFault struct {
	Reason string         `json:"reason"`
	Since  time.Time      `json:"since"`
	Errors map[string]int `json:"errors"`
	LostAt *time.Time     `json:"lost_at"`
}

// Clone is a deep copy, so a stored snapshot shares nothing with its source.
func (s *HotWaterSystem) Clone() *HotWaterSystem {
	if s == nil {
		return nil
	}
	c := *s
	c.StoredKWh, c.UsableL40, c.UsableL40Low = clonePtr(s.StoredKWh), clonePtr(s.UsableL40), clonePtr(s.UsableL40Low)
	c.LowHotWater = clonePtr(s.LowHotWater)
	if s.Partial != nil {
		p := *s.Partial
		p.Missing = slices.Clone(s.Partial.Missing)
		c.Partial = &p
	}
	c.State, c.StateSince = clonePtr(s.State), clonePtr(s.StateSince)
	c.ContinuousFlow = clonePtr(s.ContinuousFlow)
	return &c
}

// Clone is a deep copy, so a stored snapshot shares nothing with its source.
func (t *HotWaterCylinder) Clone() *HotWaterCylinder {
	if t == nil {
		return nil
	}
	c := *t
	c.HeatSource, c.SweepAt = clonePtr(t.HeatSource), clonePtr(t.SweepAt)
	c.StoredKWh, c.MeanC, c.TopC, c.HotL = clonePtr(t.StoredKWh), clonePtr(t.MeanC), clonePtr(t.TopC), clonePtr(t.HotL)
	c.UsableL40, c.UsableL40Low, c.PowerKW = clonePtr(t.UsableL40), clonePtr(t.UsableL40Low), clonePtr(t.PowerKW)
	c.ProbesOK, c.ProbesTotal = clonePtr(t.ProbesOK), clonePtr(t.ProbesTotal)
	if t.Fault != nil {
		f := *t.Fault
		f.Errors = maps.Clone(t.Fault.Errors)
		f.LostAt = clonePtr(t.Fault.LostAt)
		c.Fault = &f
	}
	return &c
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
