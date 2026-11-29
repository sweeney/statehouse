// Package washhouse is the adapter for sweeney/washhouse, which turns
// tanktemp's probes and meter into hot water draws and the cylinders'
// estimates. The contract is washhouse's docs/WIRE.md (normative), decoded
// with github.com/sweeney/common/wire/washhouse; the plan is statehouse
// issue #97.
//
// washhouse publishes four topics under {base} ("water/hot"):
//
//	{base}/state          — retained; the system totals, the meter and
//	                        active_draw
//	{base}/tank/{device}  — retained; one cylinder's estimates and fault
//	{base}/events         — QoS 1, not retained; draws, continuous flow,
//	                        tank state changes, tank_lost / tank_restored
//	{base}/status         — retained; STARTUP, HEARTBEAT, SHUTDOWN, and the
//	                        last will {"online":false,"event":"LWT"}
//
// It subscribes to exactly those, never {base}/#: {base}/tanktemp/ belongs
// to tanktemp and the tanktemp adapter.
//
// Draws are occupancy (#97 phase 1, draws.go): each draw is an activity
// signal and record keyed on draw_id. Events and status are subscribed at
// QoS 1, as washhouse publishes them; the session is clean, so a gap while
// disconnected is covered by reconciling from the retained State.
//
// A message the strict decoders refuse is dropped and logged at warn once
// per topic, then at debug until the topic decodes again, since a retained
// one comes back at every republish. At most 64 refused tank topics are
// remembered, as tank/+ is open. An event type it doesn't know
// (ErrUnknownEvent, additive in v1) is logged at debug.
//
// The hot water system and its cylinders are devices (#97 phase 2,
// devices.go), reported once the devices namespace has them.
package washhouse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/model"
)

// Engine is the subset of state.Engine the adapter needs, an interface so
// tests can use a fake. Now comes from the engine so the two agree on the
// time.
type Engine interface {
	Now() time.Time
	Configured(identity model.DeviceIdentity) bool
	IngestReading(identity model.DeviceIdentity, sourceTopic string, reading model.Reading)
	SetAvailability(identity model.DeviceIdentity, sourceTopic string, a model.Availability)
	DeclareAvailabilitySource(identity model.DeviceIdentity, sourceTopic string)
	IngestSignal(s model.ActivitySignal)
	ClearSignal(id string, ts time.Time)
	RecordActivity(r model.ActivityRecord)
	UpdateActivity(id string, fn func(*model.ActivityRecord))
	UpsertActivity(r model.ActivityRecord, fn func(*model.ActivityRecord))
}

const (
	// SchemeName is the adapter's name and its devices' identity scheme.
	SchemeName = "washhouse"
	// DefaultBase is washhouse's default topic prefix. config mirrors it.
	DefaultBase = "water/hot"
)

const (
	msgReceived     = "washhouse message decoded"
	msgRefused      = "washhouse message refused"
	msgUnknownEvent = "washhouse event not known; ignored"
	msgRecovered    = "washhouse topic decoding again"
	msgRefusedFull  = "washhouse refused-topic memory full; further new tank refusals at debug"
)

// maxRefusedTopics caps how many refused tank topics are remembered.
const maxRefusedTopics = 64

// Adapter implements adapter.Adapter for washhouse.
type Adapter struct {
	engine Engine
	base   string
	logger *slog.Logger

	mu sync.Mutex
	// fixedRefused and tankRefused hold each refused topic's last error,
	// so a retained message that keeps being republished warns once, not
	// every 30 s. tankRefused holds at most maxRefusedTopics.
	fixedRefused  map[string]string
	tankRefused   map[string]string
	announcedFull bool // the tank cap's warning, once per process

	// drawMu serialises draw handling: paho calls HandleMessage
	// concurrently, and the tracker's rules need one order.
	drawMu  sync.Mutex
	tracker drawTracker

	// devMu guards the device side (devices.go).
	devMu   sync.Mutex
	devices deviceTracker
}

// New returns an adapter for washhouse under base ("" means DefaultBase).
func New(engine Engine, base string, logger *slog.Logger) *Adapter {
	base = strings.TrimSuffix(base, "/")
	if base == "" {
		base = DefaultBase
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Adapter{engine: engine, base: base, logger: logger,
		fixedRefused: map[string]string{}, tankRefused: map[string]string{},
		tracker: newDrawTracker(), devices: newDeviceTracker()}
}

// Name implements adapter.Adapter.
func (a *Adapter) Name() string { return SchemeName }

// Subscriptions implements adapter.Adapter: exactly washhouse's four topics.
func (a *Adapter) Subscriptions() []string {
	return []string{
		wire.StateTopic(a.base),
		wire.TankTopic(a.base, "+"),
		wire.EventsTopic(a.base),
		wire.StatusTopic(a.base),
	}
}

// QoS implements adapter.QoSSubscriber: events and status at QoS 1, as
// washhouse publishes them; state and tank, retained snapshots, at 0.
func (a *Adapter) QoS(filter string) byte {
	if filter == wire.EventsTopic(a.base) || filter == wire.StatusTopic(a.base) {
		return 1
	}
	return 0
}

// HandleMessage implements adapter.Adapter.
func (a *Adapter) HandleMessage(topic string, payload []byte, retained bool) {
	if a == nil {
		return
	}
	kind, deviceID, ok := a.route(topic)
	if !ok {
		return
	}
	if len(payload) == 0 {
		// A cleared retained topic, not a message.
		a.logger.Debug("washhouse retained topic cleared", "topic", topic)
		return
	}

	var (
		err   error
		apply func()
		attrs = []any{"topic", topic, "retained", retained}
	)
	switch kind {
	case "state":
		var s wire.State
		if s, err = wire.DecodeState(payload); err == nil {
			apply = func() { a.handleState(s); a.deviceState(s, topic) }
			attrs = append(attrs, "timestamp", s.Timestamp.Time)
		}
	case "tank":
		var t wire.Tank
		if t, err = wire.DecodeTank(payload); err == nil {
			if t.DeviceID != deviceID {
				err = fmt.Errorf("device_id %q isn't the topic's %q", t.DeviceID, deviceID)
			} else {
				apply = func() { a.deviceTank(t, topic); a.tankActivity(t) }
				attrs = append(attrs, "device_id", t.DeviceID, "state", t.State)
			}
		}
	case "events":
		var e wire.Event
		if e, err = wire.DecodeEvent(payload); err == nil {
			apply = func() { a.handleEvent(e) }
			attrs = append(attrs, "event", e.Event)
		} else if errors.Is(err, wire.ErrUnknownEvent) {
			a.logger.Debug(msgUnknownEvent, "topic", topic, "error", err)
			return
		}
	case "status":
		var s wire.Status
		if s, err = wire.DecodeStatus(payload); err == nil {
			apply = func() { a.handleStatus(s); a.deviceStatus(s, topic) }
			attrs = append(attrs, "event", s.Event, "online", s.Online)
		}
	}
	if err != nil {
		a.noteRefused(kind, topic, err)
		return
	}
	a.noteDecoded(kind, topic)
	a.logger.Debug(msgReceived, attrs...)
	if apply != nil && a.engine != nil {
		apply()
	}
}

// noteRefused warns the first time a topic is refused, and logs later
// refusals of it at debug until it decodes again. It keys on the topic, not
// the error text, which can carry values that change at every republish.
//
// state, events and status are always remembered, so they always warn. Tank
// topics are open (tank/+ lets anything published under it reach here), so
// at most maxRefusedTopics are remembered; past that a new one is logged at
// debug, and the first time that happens a warning says so.
func (a *Adapter) noteRefused(kind, topic string, err error) {
	a.mu.Lock()
	m := a.fixedRefused
	if kind == "tank" {
		m = a.tankRefused
	}
	_, repeat := m[topic]
	full := !repeat && kind == "tank" && len(m) >= maxRefusedTopics
	if !full {
		m[topic] = err.Error()
	}
	announce := full && !a.announcedFull
	if full {
		a.announcedFull = true
	}
	a.mu.Unlock()
	if announce {
		a.logger.Warn(msgRefusedFull, "max", maxRefusedTopics)
	}
	level := slog.LevelWarn
	if repeat || full {
		level = slog.LevelDebug
	}
	a.logger.Log(context.Background(), level, msgRefused, "topic", topic, "error", err)
}

// noteDecoded logs at info when a refused topic decodes again.
func (a *Adapter) noteDecoded(kind, topic string) {
	a.mu.Lock()
	m := a.fixedRefused
	if kind == "tank" {
		m = a.tankRefused
	}
	last, was := m[topic]
	delete(m, topic)
	a.mu.Unlock()
	if was {
		a.logger.Info(msgRecovered, "topic", topic, "last_error", last)
	}
}

// route says which of the four topics this is, and for a tank topic its
// device_id. Anything else, tanktemp's topics included, is not ours.
func (a *Adapter) route(topic string) (kind, deviceID string, ok bool) {
	rest, ok := strings.CutPrefix(topic, a.base+"/")
	if !ok {
		return "", "", false
	}
	switch rest {
	case "state", "events", "status":
		return rest, "", true
	}
	id, ok := strings.CutPrefix(rest, "tank/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", "", false
	}
	return "tank", id, true
}
