package model

import (
	"math"
	"time"
)

// Availability tracks whether the engine is currently in contact with
// the device. It is separate from activity; a device can be online but
// idle, or offline_pending while a debounce timer runs.
type Availability string

const (
	AvailabilityUnknown        Availability = "unknown"
	AvailabilityOnline         Availability = "online"
	AvailabilityOfflinePending Availability = "offline_pending"
	AvailabilityOffline        Availability = "offline"
)

// DeviceActivityState is the device's current behavioural state. The values
// used by any given device depend on its class; cycle_power_device
// uses idle/starting/running/finishing/finished_recently, etc.
type DeviceActivityState string

const (
	ActivityUnknown          DeviceActivityState = "unknown"
	ActivityIdle             DeviceActivityState = "idle"
	ActivityActive           DeviceActivityState = "active"
	ActivityStarting         DeviceActivityState = "starting"
	ActivityRunning          DeviceActivityState = "running"
	ActivityFinishing        DeviceActivityState = "finishing"
	ActivityFinishedRecently DeviceActivityState = "finished_recently"
	ActivityStandby          DeviceActivityState = "standby"
	ActivityNormalIdle       DeviceActivityState = "normal_idle"
	ActivityActiveCycle      DeviceActivityState = "active_cycle"
	// ActivityReporting describes measurement-only devices (climate
	// sensors, air-quality, illuminance) that have no behavioural
	// state — they just transmit readings periodically. Activity
	// transitions unknown→reporting on first contact and stays there.
	ActivityReporting DeviceActivityState = "reporting"
)

// Activity is the activity sub-state of a device.
type Activity struct {
	State       DeviceActivityState `json:"state"`
	Since       time.Time           `json:"since"`
	LastChanged time.Time           `json:"last_changed"`
	Confidence  float64             `json:"confidence"`
}

// Latest carries the last observed values, regardless of whether the
// device is currently active. nil-able fields keep the
// "absent vs zero" distinction.
type Latest struct {
	// Power / energy
	PowerW    *float64 `json:"power_w,omitempty"`
	VoltageV  *float64 `json:"voltage_v,omitempty"`
	EnergyKWh *float64 `json:"energy_kwh,omitempty"`

	// Environment
	TemperatureC   *float64 `json:"temperature_c,omitempty"`
	HumidityPct    *float64 `json:"humidity_pct,omitempty"`
	PressureHPa    *float64 `json:"pressure_hpa,omitempty"`
	WindSpeedMS    *float64 `json:"wind_speed_ms,omitempty"`
	WindDirDeg     *float64 `json:"wind_dir_deg,omitempty"`
	RainfallMM     *float64 `json:"rainfall_mm,omitempty"`
	IlluminanceLux *float64 `json:"illuminance_lux,omitempty"`
	UVIndex        *float64 `json:"uv_index,omitempty"`

	// UPS
	BatteryRuntimeMins *float64 `json:"battery_runtime_mins,omitempty"`
	OnBattery          *bool    `json:"on_battery,omitempty"`
	LowBattery         *bool    `json:"low_battery,omitempty"`

	// Safety alarm (smoke/heat detectors)
	Smoke  *bool `json:"smoke,omitempty"`
	Tamper *bool `json:"tamper,omitempty"`

	// Device health
	BatteryPct  *float64 `json:"battery_pct,omitempty"`
	LinkQuality *int     `json:"linkquality,omitempty"`
	RSSI        *int     `json:"rssi_dbm,omitempty"`

	// Hot water (washhouse), replaced whole by each reading that carries it.
	HotWaterSystem   *HotWaterSystem   `json:"hot_water_system,omitempty"`
	HotWaterCylinder *HotWaterCylinder `json:"hot_water_cylinder,omitempty"`

	LastSeen time.Time `json:"last_seen"`
}

// Extremum records a single all-time min or max for one measurement,
// along with the timestamp at which it was observed.
type Extremum struct {
	Value float64   `json:"value"`
	At    time.Time `json:"at"`
}

// Lifetime holds all-time aggregates for a device, accumulated in memory
// since process start (not persisted). Distinct from Latest, which is
// only the most recent snapshot. Each field is nil until the relevant
// measurement is first seen, so a device only carries the extremes it
// actually reports — a power plug accumulates MaxPower, a climate sensor
// accumulates the temperature/humidity extremes, and so on.
type Lifetime struct {
	MaxPower       *Extremum `json:"max_power_w,omitempty"`
	MinTemperature *Extremum `json:"min_temperature_c,omitempty"`
	MaxTemperature *Extremum `json:"max_temperature_c,omitempty"`
	MinHumidity    *Extremum `json:"min_humidity_pct,omitempty"`
	MaxHumidity    *Extremum `json:"max_humidity_pct,omitempty"`
}

// ObserveMax ratchets e up to v (recording t) when v exceeds the current
// extreme, seeding it on first observation. The comparison is strict, so on
// ties the earliest observation is retained. Non-finite values (NaN, ±Inf)
// are ignored: a NaN seed would pin the extremum forever and break JSON
// marshalling of the whole device response.
func ObserveMax(e **Extremum, v float64, t time.Time) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	if *e == nil || v > (*e).Value {
		*e = &Extremum{Value: v, At: t}
	}
}

// ObserveMin ratchets e down to v (recording t) when v is below the current
// extreme, seeding it on first observation. The comparison is strict, so on
// ties the earliest observation is retained. Non-finite values (NaN, ±Inf)
// are ignored, for the same reasons as ObserveMax.
func ObserveMin(e **Extremum, v float64, t time.Time) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	if *e == nil || v < (*e).Value {
		*e = &Extremum{Value: v, At: t}
	}
}

// CycleEnergy summarises the two parallel energy estimates for a
// session/cycle. Both values are tracked in parallel; SelectedKWh
// reflects the strategy choice for this device class.
type CycleEnergy struct {
	PrimarySource     string  `json:"primary_source"`
	ReportedKWhDelta  float64 `json:"reported_kwh_delta"`
	IntegratedKWh     float64 `json:"integrated_kwh"`
	SelectedKWh       float64 `json:"selected_kwh"`
	DivergencePct     float64 `json:"divergence_pct"`
	DivergenceWarning bool    `json:"divergence_warning"`
	StaleCounter      bool    `json:"stale_counter,omitempty"`
}

// Cycle represents one in-flight or recently-finished session of a
// power-monitored appliance.
type Cycle struct {
	Active          bool        `json:"active"`
	StartedAt       time.Time   `json:"started_at"`
	FinishedAt      *time.Time  `json:"finished_at,omitempty"`
	DurationSeconds int64       `json:"duration_seconds"`
	Energy          CycleEnergy `json:"energy"`
}

// Device is the canonical, downstream-facing view of one device.
type Device struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	Class       string `json:"class"`
	// Room is the floorplan room id this device sits in, e.g. "groundfloor.kitchen".
	Room string `json:"room,omitempty"`
	// Floor is the floor id the devices namespace declares for this device, e.g.
	// "groundfloor". Declared, never derived from Room — see config.DeviceConfig.Floor.
	Floor string `json:"floor,omitempty"`
	// Covers is what the device's readings describe when that is not its own room:
	// "house", or another room id. Absent means it covers the room it sits in.
	Covers string `json:"covers,omitempty"`
	// PartOf names the device this one is part of, e.g. the hot water cylinder a
	// probe is inside, as the devices namespace declares it. Absent means it is
	// part of nothing. It does not imply a room: a probe that declares no room of
	// its own has none, whatever room its appliance is in (#83).
	PartOf string `json:"part_of,omitempty"`
	// Location is the deprecated free-text place, still carried while a devices
	// namespace that has not been republished supplies it.
	Location     string         `json:"location,omitempty"`
	Identity     DeviceIdentity `json:"identity"`
	Availability Availability   `json:"availability"`
	Activity     Activity       `json:"activity"`
	Latest       Latest         `json:"latest"`
	Lifetime     *Lifetime      `json:"lifetime,omitempty"`
	Cycle        *Cycle         `json:"cycle,omitempty"`
	Unclassified bool           `json:"unclassified,omitempty"`
}

// OccupancyState is the house occupancy dimension.
type OccupancyState string

const (
	OccupancyUnknown  OccupancyState = "unknown"
	OccupancyEmpty    OccupancyState = "empty"
	OccupancyOccupied OccupancyState = "occupied"
)

// HouseActivityState is the house activity dimension.
type HouseActivityState string

const (
	HouseActivityUnknown HouseActivityState = "unknown"
	HouseActivityIdle    HouseActivityState = "idle"
	HouseActivityQuiet   HouseActivityState = "quiet"
	HouseActivityActive  HouseActivityState = "active"
	HouseActivityBusy    HouseActivityState = "busy"
)

// ModeState is the house behavioural mode dimension.
type ModeState string

const (
	ModeUnknown  ModeState = "unknown"
	ModeDay      ModeState = "day"
	ModeNight    ModeState = "night"
	ModeAway     ModeState = "away"
	ModeSleeping ModeState = "sleeping"
)

// OccupancyDimension holds the occupancy inference.
type OccupancyDimension struct {
	State       OccupancyState `json:"state"`
	Confidence  float64        `json:"confidence"`
	LastChanged time.Time      `json:"last_changed"`
}

// HouseActivityDimension holds the house activity inference.
type HouseActivityDimension struct {
	State       HouseActivityState `json:"state"`
	Confidence  float64            `json:"confidence"`
	LastChanged time.Time          `json:"last_changed"`
}

// ModeDimension holds the behavioural mode inference.
type ModeDimension struct {
	State       ModeState `json:"state"`
	Confidence  float64   `json:"confidence"`
	LastChanged time.Time `json:"last_changed"`
}

// ElectricitySummary is the whole-house electricity view: gross (from
// the meter), the sum of per-device power readings (monitored), and
// the residual (unmonitored). Unmonitored and Coverage are exposed raw
// — Coverage may exceed 1 and UnmonitoredW may be negative when the
// device sum briefly overruns the meter (different sample cadences,
// apparent-vs-active power on some plugs). Coverage is also undefined
// for negative gross: SMETS2 meters with solar/battery report net
// export as a negative GrossW, and monitored/negative produces a
// negative ratio that loses its "fraction of consumption" semantics.
// Consumers decide whether to render it; clipping would hide
// misconfiguration.
type ElectricitySummary struct {
	GrossW           float64  `json:"gross_w"`
	MonitoredW       float64  `json:"monitored_w"`
	UnmonitoredW     float64  `json:"unmonitored_w"`
	Coverage         float64  `json:"coverage"`
	StaleDeviceCount int      `json:"stale_device_count"`
	StaleDevices     []string `json:"stale_devices,omitempty"`

	// Authoritative meter period totals, reset by the meter at local
	// midnight / week / month. Nil until a meter reading is seen.
	TodayKWh *float64 `json:"today_kwh,omitempty"`
	WeekKWh  *float64 `json:"week_kwh,omitempty"`
	MonthKWh *float64 `json:"month_kwh,omitempty"`

	// Session is the service-lifetime integration of power readings. It
	// resets whenever the service restarts, so it is a function of
	// uptime — not a true house total.
	Session SessionEnergy `json:"session"`

	ComputedAt time.Time `json:"computed_at"`
}

// SessionEnergy holds the power-integral energy totals accumulated since
// the service started. Since marks the start of the integration window
// (service start); the totals reset to zero on restart.
type SessionEnergy struct {
	Since          time.Time `json:"since"`
	GrossKWh       float64   `json:"gross_kwh"`
	MonitoredKWh   float64   `json:"monitored_kwh"`
	UnmonitoredKWh float64   `json:"unmonitored_kwh"`
}

// House summarises whole-house derived state across three independent
// semantic dimensions: occupancy, activity, and mode.
type House struct {
	Occupancy     OccupancyDimension     `json:"occupancy"`
	Activity      HouseActivityDimension `json:"activity"`
	Mode          ModeDimension          `json:"mode"`
	ActiveDevices []string               `json:"active_devices"`
	Electricity   ElectricitySummary     `json:"electricity"`
}

// Snapshot is the full state-engine view at one instant.
type Snapshot struct {
	GeneratedAt time.Time         `json:"generated_at"`
	House       House             `json:"house"`
	Devices     map[string]Device `json:"devices"`
}

// Place returns the room this device sits in: its Room when the devices namespace has
// been republished, otherwise its deprecated Location. Every reader goes through this
// one function so the two spellings cannot drift apart.
func (d Device) Place() string {
	if d.Room != "" {
		return d.Room
	}
	if d.Location == CoverageHouse {
		return ""
	}
	return d.Location
}

// CoverageHouse is the sentinel meaning the readings describe the whole property.
// It is also a legacy `location` value, and is not a room: see config.CoverageHouse.
const CoverageHouse = "house"
