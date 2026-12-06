package washhouse

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/model"
)

// Devices (#97 phase 2).
//
// The hot water system is one device (class hot_water_system, scheme
// washhouse, primary "system") carrying State's totals, low_hot_water,
// partial and continuous_flow. Each cylinder is another (class
// hot_water_cylinder, primary washhouse's device_id, which is tanktemp's
// too: scheme plus primary is the identity, so tanktemp's probes, primary
// "<cylinder>.<position>", don't clash). Their figures are snapshots
// (model.HotWaterSystem): a reading replaces the whole object.
//
// A device is reported only once the devices namespace has an entry for it.
// An unconfigured one would get a derived id, which is sticky, and an
// unclassified profile; the adapter may well be on (for draws) before the
// namespace is updated.
//
// Availability follows washhouse alone: online && ready makes the devices
// online, SHUTDOWN or LWT offline, keeping the last figures. A blind
// cylinder stays online, with null figures and its fault.

const (
	systemPrimary = "system"
	// systemHeartbeat: the system device is written on any change, and at
	// least this often while washhouse is publishing: well inside the
	// class staleness (180 s), so an unchanged system never reads stale.
	systemHeartbeat = time.Minute
)

const (
	msgNotConfigured = "washhouse device not in the devices namespace; not reported"
	msgCylinderLost  = "washhouse cylinder lost"
	msgCylinderBack  = "washhouse cylinder restored"
)

// deviceTracker is the adapter's device state. Its fields are guarded by
// Adapter.devMu.
type deviceTracker struct {
	online      washhouseStatus
	known       map[string]model.DeviceIdentity // reported, by primary
	unconfigOK  map[string]bool                 // "not configured" logged
	cylinderKey map[string]string               // last written, by device_id
	lostSince   map[string]time.Time            // a lost cylinder's fault.since
	systemLast  string                          // last written snapshot
	systemAt    time.Time                       // when it was written
}

func newDeviceTracker() deviceTracker {
	return deviceTracker{
		known: map[string]model.DeviceIdentity{}, unconfigOK: map[string]bool{},
		cylinderKey: map[string]string{}, lostSince: map[string]time.Time{},
	}
}

// report ingests a reading for primary if the devices namespace has it,
// marking the device's availability as washhouse's own.
func (a *Adapter) report(primary, topic string, r model.Reading) {
	dt := &a.devices
	id := model.DeviceIdentity{Scheme: SchemeName, Primary: primary}
	if !a.engine.Configured(id) {
		if !dt.unconfigOK[primary] {
			dt.unconfigOK[primary] = true
			a.logger.Info(msgNotConfigured, "scheme", SchemeName, "primary", primary)
		}
		return
	}
	delete(dt.unconfigOK, primary) // log again if it is removed later
	if _, ok := dt.known[primary]; !ok {
		a.engine.DeclareAvailabilitySource(id, topic)
		dt.known[primary] = id
	}
	a.engine.IngestReading(id, topic, r)
	if dt.online == statusOffline {
		// A retained message from a washhouse that is gone: the figures
		// stand, but the device isn't online.
		a.engine.SetAvailability(id, topic, model.AvailabilityOffline)
	}
}

func (a *Adapter) deviceState(s wire.State, topic string) {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	now := a.engine.Now()
	snap := systemSnapshot(s)
	b, _ := json.Marshal(snap) // plain values: can't fail
	key := string(b)
	dt := &a.devices
	if key == dt.systemLast && now.Sub(dt.systemAt) < systemHeartbeat {
		return
	}
	dt.systemLast, dt.systemAt = key, now
	a.report(systemPrimary, topic, model.Reading{Timestamp: clamp(s.Timestamp.Time, now), HotWaterSystem: snap})
}

func (a *Adapter) deviceTank(t wire.Tank, topic string) {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	now := a.engine.Now()
	c := cylinderSnapshot(t)
	a.noteFault(t)
	// Written on a new sweep, state, heat source or fault: not on
	// washhouse's own timestamp, which moves without new figures.
	key := fmt.Sprintf("%v|%s|%v|%s", ptrVal(t.SweepAt), t.State, ptrVal(t.HeatSource), faultKey(t.Fault))
	dt := &a.devices
	if key == dt.cylinderKey[t.DeviceID] {
		return
	}
	dt.cylinderKey[t.DeviceID] = key
	r := model.Reading{HotWaterCylinder: c}
	if t.SweepAt != nil {
		// Freshness is the sweep's, not washhouse's send time.
		r.Timestamp = clamp(t.SweepAt.Time, now)
	} else {
		// No sweep yet: the figures stand, but say nothing about now.
		r.Timestamp, r.UndatedReplay = now, true
	}
	a.report(t.DeviceID, topic, r)
}

// deviceStatus applies washhouse's availability to every device reported.
func (a *Adapter) deviceStatus(st wire.Status, topic string) {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	dt := &a.devices
	var to model.Availability
	switch {
	case st.Event == wire.StatusLWT || !st.Online:
		dt.online, to = statusOffline, model.AvailabilityOffline
	case st.Ready:
		dt.online, to = statusOnline, model.AvailabilityOnline
	default:
		dt.online = statusUnknown // up but not ready: leave availability
		return
	}
	for _, p := range slices.Sorted(maps.Keys(dt.known)) {
		a.engine.SetAvailability(dt.known[p], topic, to)
	}
}

// noteFault logs a cylinder declared lost (its retained fault's lost_at)
// and its restoration, naming tanktemp's error codes. Each blind spell is
// keyed on fault.since, which washhouse holds per spell until the cylinder
// is restored: retained tank messages are QoS 0 and a reconnect delivers
// only the latest, so a restore can be missed, and a fault with another
// since is a new spell. A statehouse restart while a cylinder is lost logs
// "lost" again from the retained message: the same spell, not a new loss.
func (a *Adapter) noteFault(t wire.Tank) {
	dt := &a.devices
	since, was := dt.lostSince[t.DeviceID]
	if was && (t.Fault == nil || !t.Fault.Since.Equal(since)) {
		a.logger.Info(msgCylinderBack, "device_id", t.DeviceID, "lost_since", since)
		delete(dt.lostSince, t.DeviceID)
		was = false
	}
	if f := t.Fault; f != nil && f.LostAt != nil && !was {
		a.logger.Warn(msgCylinderLost, "device_id", t.DeviceID, "reason", string(f.Reason),
			"since", f.Since.Time, "lost_at", f.LostAt.Time, "errors", errorCodes(f.Errors))
		dt.lostSince[t.DeviceID] = f.Since.Time
	}
}

func errorCodes(m map[string]int) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ",")
}

func faultKey(f *wire.Fault) string {
	if f == nil {
		return ""
	}
	return fmt.Sprintf("%s %v %v %s", f.Reason, f.Since.Time, ptrVal(f.LostAt), errorCodes(f.Errors))
}

func systemSnapshot(s wire.State) *model.HotWaterSystem {
	out := &model.HotWaterSystem{
		StoredKWh: numPtr(s.StoredKWh), UsableL40: numPtr(s.UsableL40), UsableL40Low: numPtr(s.UsableL40Low),
		LowHotWater: clonePtr(s.LowHotWater),
	}
	// The system state, as washhouse judged it. "" is a washhouse older than
	// wire v0.3.0, which gives none: null, never a state of our own.
	if s.State != "" {
		st := string(s.State)
		out.State = &st
	}
	if s.StateSince != nil {
		v := s.StateSince.Time
		out.StateSince = &v
	}
	if p := s.Partial; p != nil {
		out.Partial = &model.HotWaterPartial{Missing: slices.Clone(p.Missing),
			StoredKWh: float64(p.StoredKWh), UsableL40: float64(p.UsableL40), UsableL40Low: float64(p.UsableL40Low)}
	}
	if cf := s.Meter.ContinuousFlow; cf != nil {
		out.ContinuousFlow = &model.ContinuousFlow{Since: cf.Since.Time, Last: cf.Last.Time,
			Litres: float64(cf.Litres), FlowLPerMin: float64(cf.FlowLPerMin)}
	}
	return out
}

func cylinderSnapshot(t wire.Tank) *model.HotWaterCylinder {
	out := &model.HotWaterCylinder{
		State: string(t.State), StoredKWh: numPtr(t.StoredKWh), MeanC: numPtr(t.MeanC), TopC: numPtr(t.TopC),
		HotL: numPtr(t.HotL), UsableL40: numPtr(t.UsableL40), UsableL40Low: numPtr(t.UsableL40Low),
		PowerKW: numPtr(t.PowerKW), ProbesOK: clonePtr(t.ProbesOK), ProbesTotal: clonePtr(t.ProbesTotal),
	}
	if t.HeatSource != nil {
		s := string(*t.HeatSource)
		out.HeatSource = &s
	}
	if t.SweepAt != nil {
		v := t.SweepAt.Time
		out.SweepAt = &v
	}
	if f := t.Fault; f != nil {
		out.Fault = &model.HotWaterFault{Reason: string(f.Reason), Since: f.Since.Time, Errors: maps.Clone(f.Errors)}
		if out.Fault.Errors == nil {
			out.Fault.Errors = map[string]int{}
		}
		if f.LostAt != nil {
			v := f.LostAt.Time
			out.Fault.LostAt = &v
		}
	}
	return out
}

func numPtr(n *wire.Num) *float64 {
	if n == nil {
		return nil
	}
	v := float64(*n)
	return &v
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ptrVal renders a pointer's value for a change key; nil is "<nil>".
func ptrVal[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}
