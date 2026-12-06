package httpapi

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/sweeney/statehouse/internal/model"
)

// DecodeDeviceLatest reads the latest reading out of one of statehouse's own
// house/state/devices/<id> messages (BuildDeviceResponse's output), for
// Engine.RestoreLatest at start (#111). LatestResponse and model.Latest share
// their JSON names, so the reading decodes straight back; the computed
// last_seen_ago and stale are ignored. ok is false when the message carries
// no reading (an empty latest, as an unseeded restart publishes) or isn't one.
func DecodeDeviceLatest(raw []byte) (model.Latest, bool) {
	var msg struct {
		Latest *struct {
			model.Latest
			LastSeen *time.Time `json:"last_seen"`
		} `json:"latest"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil || msg.Latest == nil || msg.Latest.LastSeen == nil {
		return model.Latest{}, false
	}
	l := msg.Latest.Latest
	l.LastSeen = *msg.Latest.LastSeen
	return l, true
}

// SeedHandler is the MQTT handler for <prefix>/state/devices/+ at start
// (#111): each retained device message, statehouse's own from before the
// restart, goes to restore. Unflagged messages are statehouse's live
// republishes, which a broker forwards without the retain flag: ignored.
func SeedHandler(prefix string, restore func(id string, l model.Latest) bool) func(topic string, payload []byte, retained bool) {
	base := prefix + "/state/devices/"
	return func(topic string, payload []byte, retained bool) {
		if !retained || !strings.HasPrefix(topic, base) {
			return
		}
		id := strings.TrimPrefix(topic, base)
		if id == "" || strings.Contains(id, "/") {
			return
		}
		if l, ok := DecodeDeviceLatest(payload); ok {
			restore(id, l)
		}
	}
}
