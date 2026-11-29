package adapter

import "testing"

type plain struct{}

func (plain) Name() string                       { return "plain" }
func (plain) Subscriptions() []string            { return []string{"a/#"} }
func (plain) HandleMessage(string, []byte, bool) {}

type picky struct{ plain }

func (picky) QoS(filter string) byte {
	if filter == "a/events" {
		return 1
	}
	return 0
}

func TestQoSFor(t *testing.T) {
	if got := QoSFor(plain{}, "a/#"); got != 0 {
		t.Errorf("plain adapter: QoS %d, want 0", got)
	}
	if got := QoSFor(picky{}, "a/events"); got != 1 {
		t.Errorf("picky adapter, events: QoS %d, want 1", got)
	}
	if got := QoSFor(picky{}, "a/state"); got != 0 {
		t.Errorf("picky adapter, state: QoS %d, want 0", got)
	}
	// MQTT has no QoS above 2; anything higher is clamped.
	if got := QoSFor(greedy{}, "x"); got != 2 {
		t.Errorf("greedy adapter: QoS %d, want 2", got)
	}
}

type greedy struct{ plain }

func (greedy) QoS(string) byte { return 7 }
