// Package ups is the adapter for Network UPS Tools (NUT) devices
// publishing an aggregated state topic:
//
//	ups/{upsname}/state
//
// A reading carries a "variables" map of raw NUT metrics plus a
// pre-computed "computed" block with derived values. The adapter reads
// from "computed" where possible to avoid re-implementing NUT maths.
//
// The same topic also says when the UPS can't be read (ups-mqtt #35,
// statehouse #104): {"online":false,…} is ups-mqtt's LWT or clean-shutdown
// notice, and {"ups_reachable":false,"unreachable_since":…,"cause":…} means
// ups-mqtt is up but NUT isn't answering. Neither is a reading: the UPS goes
// offline, its last figures stand and go stale, and the next reading brings
// it back.
package ups

import (
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/sweeney/statehouse/internal/adapter/timeutil"
	"github.com/sweeney/statehouse/internal/adapter/validate"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/state"
)

const SchemeName = "ups"

const (
	msgUnreachable = "ups unreachable"
	msgDaemonGone  = "ups-mqtt gone"
	msgReadable    = "ups readable again"
)

// Adapter implements adapter.Adapter for NUT-via-MQTT UPS devices.
type Adapter struct {
	engine *state.Engine
	base   string
	logger *slog.Logger

	mu sync.Mutex
	// down is, per UPS label, why it can't be read: the unreachable
	// episode's unreachable_since, or "gone" for the LWT. Absent while
	// readable. It only keeps the log to one line per episode.
	down map[string]string
}

// New returns an Adapter watching the given base topic prefix
// (typically "ups"). Logger may be nil.
func New(engine *state.Engine, base string, logger *slog.Logger) *Adapter {
	if base == "" {
		base = "ups"
	}
	return &Adapter{engine: engine, base: base, logger: logger, down: map[string]string{}}
}

func (a *Adapter) Name() string { return SchemeName }

// Subscriptions uses a single-level wildcard so we match
// ups/{upsname}/state for any UPS name without picking up the
// individual scalar topics (ups/{name}/battery/charge etc.).
func (a *Adapter) Subscriptions() []string {
	return []string{a.base + "/+/state"}
}

type upsComputed struct {
	LoadWatts                *float64 `json:"load_watts"`
	BatteryRuntimeMins       *float64 `json:"battery_runtime_mins"`
	OnBattery                *bool    `json:"on_battery"`
	LowBattery               *bool    `json:"low_battery"`
	InputVoltageDeviationPct *float64 `json:"input_voltage_deviation_pct"`
}

type upsPayload struct {
	Timestamp string            `json:"timestamp"`
	UPSName   string            `json:"ups_name"`
	Variables map[string]string `json:"variables"`
	Computed  *upsComputed      `json:"computed"`

	// Online is false on ups-mqtt's LWT and clean-shutdown notice; it is
	// never sent true.
	Online *bool `json:"online"`
	// UPSReachable is true on a reading and false when NUT isn't
	// answering. A publisher older than ups-mqtt #35 sends neither key.
	UPSReachable     *bool  `json:"ups_reachable"`
	UnreachableSince string `json:"unreachable_since"`
	Cause            string `json:"cause"`
}

func (a *Adapter) HandleMessage(topic string, payload []byte, retained bool) {
	if a == nil || a.engine == nil || len(payload) == 0 {
		return
	}
	upsName := upsNameFromTopic(a.base, topic)
	if upsName == "" {
		return
	}

	var p upsPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		if a.logger != nil {
			a.logger.Debug("ups/state parse failed", "topic", topic, "error", err)
		}
		return
	}
	// The device identity is always derived from the MQTT topic (trusted).
	// A payload-supplied ups_name is informational only; if it disagrees with
	// the topic name, log a warning for diagnostics but never override the
	// topic-derived identity (see issue #5: spoofing / identity confusion).
	if p.UPSName != "" && p.UPSName != upsName {
		if a.logger != nil {
			a.logger.Warn("ups payload ups_name disagrees with topic; ignoring payload name",
				"topic_name", upsName, "payload_name", p.UPSName, "topic", topic)
		}
	}

	id := model.DeviceIdentity{Scheme: SchemeName, Primary: upsName, Display: upsName}
	switch {
	case p.Online != nil && !*p.Online:
		// Info, not warn: the LWT fires on every ups-mqtt reconnect and
		// deploy, a reading close behind. If it lasts, the engine's own
		// offline transition says so.
		a.noteDown(upsName, "gone", func(l *slog.Logger) {
			l.Info(msgDaemonGone, "ups", upsName, "topic", topic, "timestamp", p.Timestamp)
		})
		a.engine.ReportOffline(id, topic)
		return
	case p.UPSReachable != nil && !*p.UPSReachable:
		a.noteDown(upsName, "unreachable "+p.UnreachableSince, func(l *slog.Logger) {
			l.Warn(msgUnreachable, "ups", upsName, "topic", topic,
				"cause", p.Cause, "unreachable_since", p.UnreachableSince)
		})
		a.engine.ReportOffline(id, topic)
		return
	}
	a.noteReadable(upsName)

	// now comes from the engine, never the wall clock: it both sanitises the
	// publisher timestamp and stamps the reading, so it has to share a time
	// base with the engine state derived from it.
	ts, dated := timeutil.RFC3339Dated(p.Timestamp, a.engine.Now())

	r := model.Reading{Timestamp: ts, UndatedReplay: retained && !dated}
	if p.Computed != nil {
		if p.Computed.LoadWatts != nil {
			if validate.FiniteInRange(*p.Computed.LoadWatts, -50_000, 200_000) {
				r.PowerW = p.Computed.LoadWatts
			} else if a.logger != nil {
				a.logger.Warn("adapter: rejected out-of-range field", "field", "load_watts", "value", *p.Computed.LoadWatts, "topic", topic)
			}
		}
		if p.Computed.BatteryRuntimeMins != nil {
			if validate.FiniteInRange(*p.Computed.BatteryRuntimeMins, 0, 100_000) {
				r.BatteryRuntimeMins = p.Computed.BatteryRuntimeMins
			} else if a.logger != nil {
				a.logger.Warn("adapter: rejected out-of-range field", "field", "battery_runtime_mins", "value", *p.Computed.BatteryRuntimeMins, "topic", topic)
			}
		}
		r.OnBattery = p.Computed.OnBattery
		if p.Computed.LowBattery != nil {
			r.LowBattery = p.Computed.LowBattery
		}
	}
	if v, ok := p.Variables["battery.charge"]; ok {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			if validate.FiniteInRange(f, 0, 100) {
				r.Battery = &f
			} else if a.logger != nil {
				a.logger.Warn("adapter: rejected out-of-range field", "field", "battery.charge", "value", f, "topic", topic)
			}
		}
	}
	if v, ok := p.Variables["input.voltage"]; ok {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			if validate.FiniteInRange(f, 0, 600) {
				r.VoltageV = &f
			} else if a.logger != nil {
				a.logger.Warn("adapter: rejected out-of-range field", "field", "input.voltage", "value", f, "topic", topic)
			}
		}
	}

	a.engine.EnsureDiscovered(id, topic)
	a.engine.IngestReading(id, topic, r)
}

// noteDown logs, once per episode, why a UPS can't be read.
func (a *Adapter) noteDown(upsName, why string, log func(*slog.Logger)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down[upsName] == why {
		return
	}
	a.down[upsName] = why
	if a.logger != nil {
		log(a.logger)
	}
}

// noteReadable logs a UPS that can be read again.
func (a *Adapter) noteReadable(upsName string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	why, was := a.down[upsName]
	if !was {
		return
	}
	delete(a.down, upsName)
	if a.logger != nil {
		a.logger.Info(msgReadable, "ups", upsName, "was", why)
	}
}

// upsNameFromTopic extracts the UPS name from base/upsname/state.
// Returns "" if the name does not match the expected identifier format.
func upsNameFromTopic(base, topic string) string {
	prefix := base + "/"
	if !strings.HasPrefix(topic, prefix) {
		return ""
	}
	rest := topic[len(prefix):]
	if !strings.HasSuffix(rest, "/state") {
		return ""
	}
	name := rest[:len(rest)-len("/state")]
	if strings.Contains(name, "/") {
		return "" // more segments than expected
	}
	if !validate.Identifier(name) {
		return ""
	}
	return name
}
