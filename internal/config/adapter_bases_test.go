package config

import (
	"fmt"
	"strings"
	"testing"
)

// tanktemp and washhouse share a prefix, and their base_topics are set
// independently. Some pairs make one adapter read the other's topics: with
// equal bases the tanktemp adapter takes washhouse's SHUTDOWN or LWT on
// {base}/status as tanktemp's and marks every probe offline. The behaviour
// document is refused for those pairs while both adapters are on (#98).
func TestOverlappingHotWaterBasesRefused(t *testing.T) {
	doc := func(tanktemp, washhouse string, washOn bool) []byte {
		return []byte(fmt.Sprintf(`{"adapters":{
			"tanktemp":{"enabled":true,"base_topic":%q},
			"washhouse":{"enabled":%t,"base_topic":%q}}}`, tanktemp, washOn, washhouse))
	}
	for _, c := range []struct {
		name, tanktemp, washhouse string
		washOn, refused           bool
	}{
		{"live pair", "water/hot/tanktemp", "water/hot", true, false},
		{"elsewhere", "tanks", "water/hot", true, false},
		{"equal", "water/hot", "water/hot", true, true},
		{"equal, trailing slash", "water/hot/", "water/hot", true, true},
		// washhouse's {base}/tank/+ matches tanktemp's status and meter.
		{"tanktemp is washhouse's tank", "water/hot/tank", "water/hot", true, true},
		// tanktemp's {base}/+/state matches washhouse's state.
		{"tanktemp a parent", "water", "water/hot", true, true},
		{"tanktemp a grandparent", "water", "water/hot/x", true, true},
		{"prefix but not a parent", "water/ho", "water/hot", true, false},
		{"washhouse off", "water/hot", "water/hot", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := overlayBehaviour(Default(), doc(c.tanktemp, c.washhouse, c.washOn))
			if c.refused {
				if err == nil {
					t.Fatal("accepted; want the document refused")
				}
				for _, want := range []string{"adapters", "tanktemp", "washhouse"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not mention %q", err, want)
					}
				}
			} else if err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

// Both on with no base_topic: the defaults (water/hot/tanktemp under
// water/hot) are filled before validation and pass.
func TestHotWaterDefaultBasesAccepted(t *testing.T) {
	doc := []byte(`{"adapters":{"tanktemp":{"enabled":true},"washhouse":{"enabled":true}}}`)
	cfg, err := overlayBehaviour(Default(), doc)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if cfg.Adapters.Washhouse.BaseTopic != "water/hot" || cfg.Adapters.Tanktemp.BaseTopic != "water/hot/tanktemp" {
		t.Errorf("bases = %q, %q", cfg.Adapters.Tanktemp.BaseTopic, cfg.Adapters.Washhouse.BaseTopic)
	}
}
