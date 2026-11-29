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
// Phase 0 of #97: this adapter decodes and logs only. A message the strict
// decoders refuse is dropped and logged at warn, once per topic until it
// decodes again (a retained one comes back at every republish); an event type it doesn't
// know (ErrUnknownEvent, additive in v1) at debug. Draws, devices and
// availability come in later phases.
package washhouse

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	wire "github.com/sweeney/common/wire/washhouse"

	"github.com/sweeney/statehouse/internal/state"
)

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
	msgRefusedFull  = "washhouse refused-topic memory full; further tank refusals at debug"
)

// maxRefusedTopics caps how many refused tank topics are remembered.
const maxRefusedTopics = 64

// Adapter implements adapter.Adapter for washhouse.
type Adapter struct {
	engine *state.Engine
	base   string
	logger *slog.Logger

	mu sync.Mutex
	// refused is each refused topic's last error, so a retained message
	// that keeps being republished warns once, not every 30 s. At most
	// maxRefusedTopics tank topics, plus the three fixed ones.
	refused map[string]string
	// refusedFull is set once the cap has been announced.
	refusedFull bool
}

// New returns an adapter for washhouse under base ("" means DefaultBase).
func New(engine *state.Engine, base string, logger *slog.Logger) *Adapter {
	base = strings.TrimSuffix(base, "/")
	if base == "" {
		base = DefaultBase
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Adapter{engine: engine, base: base, logger: logger, refused: map[string]string{}}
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

	var err error
	attrs := []any{"topic", topic, "retained", retained}
	switch kind {
	case "state":
		var s wire.State
		if s, err = wire.DecodeState(payload); err == nil {
			attrs = append(attrs, "timestamp", s.Timestamp.Time)
		}
	case "tank":
		var t wire.Tank
		if t, err = wire.DecodeTank(payload); err == nil {
			if t.DeviceID != deviceID {
				err = errors.New("device_id " + t.DeviceID + " isn't the topic's " + deviceID)
			} else {
				attrs = append(attrs, "device_id", t.DeviceID, "state", t.State)
			}
		}
	case "events":
		var e wire.Event
		if e, err = wire.DecodeEvent(payload); err == nil {
			attrs = append(attrs, "event", e.Event)
		} else if errors.Is(err, wire.ErrUnknownEvent) {
			a.logger.Debug(msgUnknownEvent, "topic", topic, "error", err)
			return
		}
	case "status":
		var s wire.Status
		if s, err = wire.DecodeStatus(payload); err == nil {
			attrs = append(attrs, "event", s.Event, "online", s.Online)
		}
	}
	if err != nil {
		a.noteRefused(topic, err)
		return
	}
	a.noteDecoded(topic)
	a.logger.Debug(msgReceived, attrs...)
}

// noteRefused warns the first time a topic is refused, and logs later
// refusals of it at debug until it decodes again. It keys on the topic, not
// the error text, which can carry values that change at every republish.
// Past maxRefusedTopics tank topics, a new one isn't remembered and is
// logged at debug only, since tank/+ lets anything published under it reach
// here. state, events and status are exempt, so they always warn.
func (a *Adapter) noteRefused(topic string, err error) {
	a.mu.Lock()
	_, repeat := a.refused[topic]
	// The three fixed topics are always remembered; only tank topics,
	// which are open, count against the cap.
	full := !repeat && strings.Contains(topic, "/tank/") && a.tankRefusals() >= maxRefusedTopics
	if !full {
		a.refused[topic] = err.Error()
	}
	// Say once why the warnings stop; re-armed when a tank topic recovers.
	announce := full && !a.refusedFull
	if full {
		a.refusedFull = true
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

// tankRefusals counts the tank topics remembered. a.mu must be held.
func (a *Adapter) tankRefusals() int {
	n := 0
	for t := range a.refused {
		if strings.Contains(t, "/tank/") {
			n++
		}
	}
	return n
}

// noteDecoded logs at info when a refused topic decodes again.
func (a *Adapter) noteDecoded(topic string) {
	a.mu.Lock()
	last, was := a.refused[topic]
	delete(a.refused, topic)
	if was && a.tankRefusals() < maxRefusedTopics {
		a.refusedFull = false
	}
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
