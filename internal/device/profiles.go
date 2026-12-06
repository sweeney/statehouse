package device

import (
	"sort"
	"strings"

	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/energy"
	"github.com/sweeney/statehouse/internal/model"
)

// Known device class identifiers. New classes can be added without
// touching this file by extending config.DeviceClasses, but the engine
// only understands these canonical V1 classes for state-machine
// behaviour.
const (
	ClassShortBurst = "short_burst_power_device"
	ClassCyclePower = "cycle_power_device"
	ClassContinuous = "continuous_power_device"
	ClassMedia      = "media_power_device"
	// ClassBinaryState covers devices whose telemetry is a direct
	// ON/OFF state rather than a power reading: a boiler relay, a
	// contact sensor, a motion sensor, a smart switch reporting
	// state without power. Activity derives from State, not PowerW.
	ClassBinaryState = "binary_state_device"
	// ClassScheduledBinary is a binary-state device switched by a timer, not
	// by people: a boiler programmer's hot water and heating channels. It
	// behaves exactly as ClassBinaryState (activity and cycles from State)
	// but is never occupancy-relevant and never counts as an active device,
	// so a timed run doesn't look like someone home (#97 phase 5).
	ClassScheduledBinary = "scheduled_binary_device"
	// ClassEnvironmentalSensor covers measurement-only devices (climate,
	// air quality, illuminance, Zigbee TH sensors) that have no
	// behavioural state. Activity stays at "reporting" once the engine
	// has seen at least one reading. No cycles, no hysteresis, no
	// occupancy contribution.
	ClassEnvironmentalSensor = "environmental_sensor"
	// ClassUPSSensor covers uninterruptible power supply devices. Like
	// ClassEnvironmentalSensor they are measurement-only (no cycles, no
	// hysteresis, no occupancy contribution), but carry UPS-specific
	// fields (on_battery, low_battery, battery_runtime_mins).
	ClassUPSSensor = "ups_sensor"
	// ClassEnergyMeter covers whole-home electricity meters and IHD
	// devices. Measurement-only: reports cumulative kWh, import/export,
	// and instantaneous power. No cycles, no occupancy contribution.
	ClassEnergyMeter = "energy_meter"
	// ClassFireAlarm covers Zigbee smoke/heat detectors (e.g. HEIMAN
	// HS1SA-E-PLUS). It is a thin alias of ClassEnvironmentalSensor:
	// measurement-only passive behaviour (no cycles, no activity machine,
	// no occupancy contribution, default staleness) so the onboard
	// temperature/battery flow cleanly and the change-driven 30–45 min
	// idle gaps are never flagged stale. It exists as its own class only
	// to tag safety alarms distinctly from TH sensors; the alarm signal
	// itself rides on the device payload, not on class behaviour. A fire
	// alarm must NOT be a binary_state_device — that would feed occupancy
	// and apply debounce semantics that fight the latched re-broadcast.
	ClassFireAlarm = "fire_alarm"
	// ClassApplianceProbe covers temperature probes that measure the inside
	// of another appliance: a fridge, a freezer or a wine cooler, or a hot
	// water cylinder. How the probe is mounted does not matter. A fridge
	// probe may be potted in a thermal ballast, so that it tracks the
	// contents rather than the air and a door opening does not show as a
	// spike. A cylinder probe sits in a dry pocket, or on the surface under
	// the insulation. Like ClassEnvironmentalSensor they are
	// measurement-only: no cycles, no hysteresis, no occupancy contribution.
	//
	// It is a separate class rather than an environmental_sensor because a
	// probe's readings describe an appliance interior, not the room it
	// stands in. Consumers aggregating ambient conditions by room need to
	// exclude these, or a freezer interior drags the room average down and
	// a hot water cylinder drags it up. The probe's room is necessarily the
	// appliance's room, so the room cannot tell them apart; the class can.
	//
	// part_of (github.com/sweeney/common/devices v0.2.0) is the second
	// handle, relayed since #83: it names the appliance the probe is inside,
	// so a cylinder probe can be told from a fridge probe. The class still
	// says the reading is not ambient; part_of says which appliance it
	// describes. Neither replaces the other.
	//
	// A probe does NOT inherit its appliance's room through part_of. It
	// declares its own room or has none (decided on #83). See Profile.PartOf.
	ClassApplianceProbe = "appliance_probe"
	ClassUnclassified   = "unclassified"

	// ClassHotWaterSystem is washhouse's hot water system as a whole: the
	// cylinders' totals and low_hot_water (scheme washhouse, primary
	// "system"). ClassHotWaterCylinder is one cylinder's estimates (primary
	// washhouse's device_id). Both are passive: never occupancy-relevant,
	// never counted active. Hot water draws reach occupancy as activity
	// signals instead (internal/adapter/washhouse).
	ClassHotWaterSystem   = "hot_water_system"
	ClassHotWaterCylinder = "hot_water_cylinder"
)

// IsPassiveSensor reports whether class is a measurement-only sensor
// class that has no active/idle state machine — currently
// ClassEnvironmentalSensor, ClassUPSSensor, ClassEnergyMeter,
// ClassFireAlarm and ClassApplianceProbe.
//
// A measurement-only class MUST be listed here. Classes are otherwise
// declared in the remote config namespace, so a new sensor class can be
// configured, resolved and have its readings stored without any code
// change — but activity is decided here. A passive class missing from
// this list falls through to the power-based dispatcher, finds no
// PowerW, and is pinned at "unknown" with zero confidence for the
// lifetime of the process.
func IsPassiveSensor(class string) bool {
	return class == ClassEnvironmentalSensor || class == ClassUPSSensor ||
		class == ClassEnergyMeter || class == ClassFireAlarm ||
		class == ClassApplianceProbe ||
		class == ClassHotWaterSystem || class == ClassHotWaterCylinder
}

// IsQuietSensor reports whether class is a measurement-only sensor that
// reports on change and can go hours between reports, and carries no
// power: environment sensors, fire alarms and appliance probes. After a
// restart statehouse restores their last reading from its own retained
// message, and doesn't publish one with no reading over that message
// (#111).
func IsQuietSensor(class string) bool {
	return class == ClassEnvironmentalSensor || class == ClassFireAlarm || class == ClassApplianceProbe
}

// IsBinaryState reports whether class drives activity off Reading.State
// (ON/OFF) rather than power.
func IsBinaryState(class string) bool {
	return class == ClassBinaryState || class == ClassScheduledBinary
}

// CountsAsActiveDevice reports whether a device of class, while active,
// counts towards the house's active devices (house.active_devices and the
// summary's active_count). A fridge's compressor cycles are background
// operation, and a boiler channel runs on a timer.
func CountsAsActiveDevice(class string) bool {
	return class != ClassContinuous && class != ClassScheduledBinary
}

// Resolution describes which config path classified this device.
type Resolution string

const (
	ResolutionDeviceConfig Resolution = "device_config" // explicit entry in cfg.Devices
	ResolutionNameHint     Resolution = "name_hint"     // display-name matched a class hint
	ResolutionUnclassified Resolution = "unclassified"  // no match found
)

// Place returns the room this device sits in: its Room when the devices namespace
// has been republished, otherwise its deprecated Location. Mirrors
// config.DeviceConfig.Place and model.Device.Place so the two spellings resolve
// identically whichever type a reader holds.
func (p Profile) Place() string {
	if p.Room != "" {
		return p.Room
	}
	if p.Location == config.CoverageHouse {
		return ""
	}
	return p.Location
}

// Profile is the resolved per-device configuration used at runtime.
type Profile struct {
	ID          string
	Class       string
	DisplayName string
	// Room is the floorplan room id; Location is its deprecated free-text form.
	Room string
	// Floor is the floor id as declared by the devices namespace, never derived
	// from Room. See config.DeviceConfig.Floor.
	Floor  string
	Covers string
	// PartOf names the device this one is part of, as the devices namespace
	// declares it: the cylinder for a cylinder probe, the fridge for a fridge
	// probe. Relayed, never resolved further.
	//
	// In particular it is NOT used to fill Room. devices.PlaceOf would give a
	// probe that declares no room its parent's room; statehouse deliberately
	// does not call it (#83), because room is relayed and never derived. A
	// probe declares its own room or has none. config.PartOfRoomNotInheritedProblems
	// warns about namespace records that rely on the inheritance.
	PartOf       string
	Location     string
	Thresholds   config.Thresholds
	Strategy     energy.Strategy
	Unclassified bool
	Resolution   Resolution
}

// Resolver provides classification + threshold lookup for devices.
// Overrides are keyed by canonical "scheme:primary" or
// "scheme:display" — adapter-agnostic so a single overrides block
// covers Z2M, Tasmota, Shelly, raw-topic, etc.
type Resolver struct {
	classes map[string]config.DeviceClassConfig
	// byPrimary keys configured overrides by "scheme:primary".
	byPrimary map[string]config.DeviceConfig
	// byDisplay keys configured overrides by "scheme:display" (lowercased display).
	byDisplay   map[string]config.DeviceConfig
	idByPrimary map[string]string
	idByDisplay map[string]string
}

// NewResolver builds a resolver from the loaded config. Device entries
// in config.Devices are normalised by the remote config fetcher, so this
// resolver sees canonical Scheme/Primary/Display fields even when the
// devices namespace uses the legacy ieee_address/friendly_name shorthand.
func NewResolver(cfg config.Config) *Resolver {
	r := &Resolver{
		classes:     cfg.DeviceClasses,
		byPrimary:   make(map[string]config.DeviceConfig),
		byDisplay:   make(map[string]config.DeviceConfig),
		idByPrimary: make(map[string]string),
		idByDisplay: make(map[string]string),
	}
	for id, d := range cfg.Devices {
		if d.Scheme != "" && d.Primary != "" {
			k := d.Scheme + ":" + strings.ToLower(d.Primary)
			r.byPrimary[k] = d
			r.idByPrimary[k] = id
		}
		if d.Scheme != "" && d.Display != "" {
			k := d.Scheme + ":" + strings.ToLower(d.Display)
			r.byDisplay[k] = d
			r.idByDisplay[k] = id
		}
	}
	return r
}

// Resolve produces a Profile for a discovered device. If a configured
// override matches by (scheme, primary) or (scheme, display) it wins.
// Otherwise the resolver attempts name-hint classification against
// the Display, falling back to unclassified.
func (r *Resolver) Resolve(identity model.DeviceIdentity) Profile {
	p := Profile{
		Class:        ClassUnclassified,
		DisplayName:  identity.Display,
		Unclassified: true,
		Resolution:   ResolutionUnclassified,
	}
	// 1. Explicit override by scheme:primary.
	if d, ok := r.byPrimary[primaryKey(identity)]; ok {
		p = profileFromOverride(d, r.classes)
		if id, ok := r.idByPrimary[primaryKey(identity)]; ok {
			p.ID = id
		}
		if p.DisplayName == "" {
			p.DisplayName = identity.Display
		}
		p.Resolution = ResolutionDeviceConfig
		return p
	}
	// 2. Override by scheme:display.
	if d, ok := r.byDisplay[displayKey(identity)]; ok {
		p = profileFromOverride(d, r.classes)
		if id, ok := r.idByDisplay[displayKey(identity)]; ok {
			p.ID = id
		}
		if p.DisplayName == "" {
			p.DisplayName = identity.Display
		}
		p.Resolution = ResolutionDeviceConfig
		return p
	}
	// 3. Name-hint classification against display name.
	if class, ok := r.classifyByHints(identity.Display); ok {
		p.Class = class
		p.Unclassified = false
		p.Thresholds = r.classes[class].DefaultThresholds
		p.Strategy = strategyFor(r.classes[class].EnergyStrategy)
		p.Resolution = ResolutionNameHint
	}
	return p
}

// ConfiguredID returns the engine-facing device id from a configured
// override; empty if not configured.
func (r *Resolver) ConfiguredID(identity model.DeviceIdentity) string {
	if id, ok := r.idByPrimary[primaryKey(identity)]; ok {
		return id
	}
	if id, ok := r.idByDisplay[displayKey(identity)]; ok {
		return id
	}
	return ""
}

func primaryKey(d model.DeviceIdentity) string {
	if d.Scheme == "" || d.Primary == "" {
		return ""
	}
	return d.Scheme + ":" + strings.ToLower(d.Primary)
}

func displayKey(d model.DeviceIdentity) string {
	if d.Scheme == "" || d.Display == "" {
		return ""
	}
	return d.Scheme + ":" + strings.ToLower(d.Display)
}

func (r *Resolver) classifyByHints(name string) (string, bool) {
	n := strings.ToLower(name)
	if n == "" {
		return "", false
	}
	type match struct {
		class   string
		hintLen int
	}
	var matches []match
	for class, cfg := range r.classes {
		for _, hint := range cfg.NameHints {
			if hint == "" {
				continue
			}
			if strings.Contains(n, strings.ToLower(hint)) {
				matches = append(matches, match{class: class, hintLen: len(hint)})
				break // one match per class is enough
			}
		}
	}
	if len(matches) == 0 {
		return "", false
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].hintLen != matches[j].hintLen {
			return matches[i].hintLen > matches[j].hintLen // longer hint wins
		}
		return matches[i].class < matches[j].class // lexicographic tiebreaker
	})
	return matches[0].class, true
}

func profileFromOverride(d config.DeviceConfig, classes map[string]config.DeviceClassConfig) Profile {
	p := Profile{
		Class:       d.Class,
		DisplayName: d.DisplayName,
		Room:        d.Room,
		Floor:       d.Floor,
		Covers:      d.Coverage(),
		PartOf:      d.PartOf,
		Location:    d.Location,
	}
	if cls, ok := classes[d.Class]; ok {
		p.Thresholds = cls.DefaultThresholds
		p.Strategy = strategyFor(cls.EnergyStrategy)
	}
	if d.Thresholds != nil {
		p.Thresholds = mergeThresholds(p.Thresholds, *d.Thresholds)
	}
	// Per-device strategy wins over the class default. This exists to
	// handle devices whose hardware counter ticks at a resolution too
	// coarse for their typical cycle size (e.g. 100 Wh increments on a
	// device that completes cycles in 20–30 Wh). Those devices reliably
	// raise stale_counter every cycle; the fix is to opt that specific
	// device into integration without changing the class for all others.
	if d.EnergyStrategy != "" {
		p.Strategy = strategyFor(d.EnergyStrategy)
	}
	return p
}

func mergeThresholds(base, override config.Thresholds) config.Thresholds {
	out := base
	if override.IdleBelowW != nil {
		out.IdleBelowW = override.IdleBelowW
	}
	if override.ActiveAboveW != nil {
		out.ActiveAboveW = override.ActiveAboveW
	}
	if override.ActiveSustainedFor != nil {
		out.ActiveSustainedFor = override.ActiveSustainedFor
	}
	if override.InactiveSustainedFor != nil {
		out.InactiveSustainedFor = override.InactiveSustainedFor
	}
	if override.CompressorAboveW != nil {
		out.CompressorAboveW = override.CompressorAboveW
	}
	return out
}

func strategyFor(s string) energy.Strategy {
	switch strings.ToLower(s) {
	case "counter":
		return energy.StrategyCounter
	case "integration":
		return energy.StrategyIntegration
	}
	// Sensible default: counter where present (long appliances), but
	// for unset strategies we still let the engine integrate; the
	// engine picks SelectedKWh from whichever path has data.
	return energy.StrategyIntegration
}
