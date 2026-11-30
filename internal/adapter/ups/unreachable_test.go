package ups

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/state"
	"github.com/sweeney/statehouse/internal/testutil"
)

// ups-mqtt publishes three shapes on ups/<label>/state (#104, ups-mqtt #35):
// a reading, "daemon gone" (its LWT, or the clean-shutdown notice) and "UPS
// unreachable". Only a reading is a reading; the other two say the UPS
// can't be read, so it goes offline and its last figures stand.

var t0 = time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)

const (
	readingNew = `{"timestamp":"2026-11-19T15:00:00Z","ups_name":"office-ups","clock_synced":true,"ups_reachable":true,` +
		`"variables":{"ups.status":"OL","battery.charge":"100","input.voltage":"241"},` +
		`"computed":{"load_watts":72,"battery_runtime_mins":74.5,"on_battery":false,"low_battery":false}}`
	unreachable = `{"timestamp":"2026-11-19T15:01:00Z","ups_name":"office-ups","clock_synced":true,` +
		`"ups_reachable":false,"unreachable_since":"2026-11-19T15:00:30Z","cause":"DRIVER-NOT-CONNECTED"}`
	unreachableAgain = `{"timestamp":"2026-11-19T15:02:00Z","ups_name":"office-ups","clock_synced":true,` +
		`"ups_reachable":false,"unreachable_since":"2026-11-19T15:00:30Z","cause":"DRIVER-NOT-CONNECTED"}`
	daemonGone = `{"online":false,"timestamp":"2026-11-19T14:00:00Z","clock_synced":true}`
	topic      = "ups/office-ups/state"
)

func mkLogged(t *testing.T) (*Adapter, *state.Engine, *state.Store, *testutil.FakeClock, *bytes.Buffer) {
	t.Helper()
	store := state.NewStore()
	clock := testutil.NewFakeClock(t0)
	engine := state.NewEngine(sensorCfg(), store, clock)
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return New(engine, "ups", logger), engine, store, clock, &buf
}

func get(t *testing.T, store *state.Store) model.Device {
	t.Helper()
	d, ok := store.Get("office-ups")
	if !ok {
		t.Fatal("office-ups not in store")
	}
	return d
}

// settle advances past the offline debounce and ticks, so a pending offline
// matures.
func settle(engine *state.Engine, clock *testutil.FakeClock) {
	clock.Advance(31 * time.Second)
	engine.Tick()
}

func TestUnreachable_OfflineKeepsLastFigures(t *testing.T) {
	for name, payload := range map[string]string{"unreachable": unreachable, "daemon gone": daemonGone} {
		t.Run(name, func(t *testing.T) {
			a, engine, store, clock, _ := mkLogged(t)
			a.HandleMessage(topic, []byte(readingNew), false)
			before := get(t, store)
			if before.Availability != model.AvailabilityOnline {
				t.Fatalf("after a reading: availability %q, want online", before.Availability)
			}

			clock.Advance(time.Minute)
			a.HandleMessage(topic, []byte(payload), false)
			settle(engine, clock)

			d := get(t, store)
			if d.Availability != model.AvailabilityOffline {
				t.Errorf("availability %q, want offline", d.Availability)
			}
			if !d.Latest.LastSeen.Equal(before.Latest.LastSeen) {
				t.Errorf("LastSeen moved: %v → %v; a UPS that can't be read wasn't seen", before.Latest.LastSeen, d.Latest.LastSeen)
			}
			if d.Latest.PowerW == nil || *d.Latest.PowerW != 72 {
				t.Errorf("PowerW = %v, want the last good 72", d.Latest.PowerW)
			}
			if d.Latest.BatteryPct == nil || *d.Latest.BatteryPct != 100 {
				t.Errorf("BatteryPct = %v, want the last good 100", d.Latest.BatteryPct)
			}
		})
	}
}

// Republished every poll interval, the unreachable shape must not keep the
// UPS looking alive.
func TestUnreachable_RepeatsStayOffline(t *testing.T) {
	a, engine, store, clock, _ := mkLogged(t)
	a.HandleMessage(topic, []byte(readingNew), false)
	clock.Advance(time.Minute)
	a.HandleMessage(topic, []byte(unreachable), false)
	settle(engine, clock)
	a.HandleMessage(topic, []byte(unreachableAgain), false)
	settle(engine, clock)
	if d := get(t, store); d.Availability != model.AvailabilityOffline {
		t.Errorf("availability %q, want offline", d.Availability)
	}
}

func TestUnreachable_NextReadingBringsItBack(t *testing.T) {
	for name, payload := range map[string]string{"unreachable": unreachable, "daemon gone": daemonGone} {
		t.Run(name, func(t *testing.T) {
			a, engine, store, clock, _ := mkLogged(t)
			a.HandleMessage(topic, []byte(readingNew), false)
			clock.Advance(time.Minute)
			a.HandleMessage(topic, []byte(payload), false)
			settle(engine, clock)

			clock.Advance(time.Minute)
			back := strings.Replace(readingNew, "2026-11-19T15:00:00Z", clock.Now().Format(time.RFC3339), 1)
			back = strings.Replace(back, `"load_watts":72`, `"load_watts":80`, 1)
			a.HandleMessage(topic, []byte(back), false)

			d := get(t, store)
			if d.Availability != model.AvailabilityOnline {
				t.Errorf("availability %q, want online", d.Availability)
			}
			if d.Latest.PowerW == nil || *d.Latest.PowerW != 80 {
				t.Errorf("PowerW = %v, want 80", d.Latest.PowerW)
			}
		})
	}
}

// statehouse starting while a ups-mqtt is gone sees only the retained LWT:
// the UPS is known, and offline, never online.
func TestUnreachable_FirstWordIsOffline(t *testing.T) {
	for name, payload := range map[string]string{"unreachable": unreachable, "daemon gone": daemonGone} {
		t.Run(name, func(t *testing.T) {
			a, engine, store, clock, _ := mkLogged(t)
			a.HandleMessage(topic, []byte(payload), true)
			settle(engine, clock)
			d := get(t, store)
			if d.Availability != model.AvailabilityOffline {
				t.Errorf("availability %q, want offline", d.Availability)
			}
			if !d.Latest.LastSeen.IsZero() {
				t.Errorf("LastSeen = %v, want zero: nothing has been read", d.Latest.LastSeen)
			}
		})
	}
}

// A UPS has no availability signal of its own besides these shapes, so the
// silence rule (#93) still has to apply to it: a ups-mqtt that hangs with
// its connection up sends nothing and fires no LWT.
func TestUnreachable_SilenceRuleStillApplies(t *testing.T) {
	a, engine, store, clock, _ := mkLogged(t)
	a.HandleMessage(topic, []byte(readingNew), false)
	clock.Advance(time.Minute)
	a.HandleMessage(topic, []byte(unreachable), false)
	settle(engine, clock)
	clock.Advance(time.Minute)
	back := strings.Replace(readingNew, "2026-11-19T15:00:00Z", clock.Now().Format(time.RFC3339), 1)
	a.HandleMessage(topic, []byte(back), false)

	clock.Advance(11 * time.Hour) // past ups_sensor's silence window (3600 s × 10)
	engine.Tick()
	if d := get(t, store); d.Availability != model.AvailabilityUnknown {
		t.Errorf("availability %q after silence, want unknown", d.Availability)
	}
}

// While ups-mqtt says the UPS is offline, silence doesn't soften that to
// unknown: the daemon-gone shape is sent once and then nothing follows.
func TestUnreachable_OfflineOutlastsSilence(t *testing.T) {
	a, engine, store, clock, _ := mkLogged(t)
	a.HandleMessage(topic, []byte(readingNew), false)
	clock.Advance(time.Minute)
	a.HandleMessage(topic, []byte(daemonGone), false)
	settle(engine, clock)
	clock.Advance(11 * time.Hour)
	engine.Tick()
	if d := get(t, store); d.Availability != model.AvailabilityOffline {
		t.Errorf("availability %q, want offline", d.Availability)
	}
}

func TestUnreachable_IdentityFromTopic(t *testing.T) {
	a, engine, store, clock, _ := mkLogged(t)
	spoof := strings.Replace(unreachable, `"ups_name":"office-ups"`, `"ups_name":"network-ups"`, 1)
	a.HandleMessage(topic, []byte(spoof), false)
	settle(engine, clock)
	if _, ok := store.Get("network-ups"); ok {
		t.Error("payload ups_name created a device; identity must come from the topic (#5)")
	}
	if d := get(t, store); d.Availability != model.AvailabilityOffline {
		t.Errorf("availability %q, want offline", d.Availability)
	}
}

// The two failures need different fixes, so the log tells them apart; an
// unreachable episode is logged once, keyed on unreachable_since.
func TestUnreachable_Logged(t *testing.T) {
	a, _, _, clock, buf := mkLogged(t)
	a.HandleMessage(topic, []byte(readingNew), false)
	clock.Advance(time.Minute)
	a.HandleMessage(topic, []byte(unreachable), false)
	a.HandleMessage(topic, []byte(unreachableAgain), false)
	out := buf.String()
	if n := strings.Count(out, msgUnreachable); n != 1 {
		t.Errorf("%q logged %d times, want once per episode:\n%s", msgUnreachable, n, out)
	}
	for _, want := range []string{"level=WARN", "cause=DRIVER-NOT-CONNECTED", "unreachable_since=2026-11-19T15:00:30Z", "ups=office-ups"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}

	buf.Reset()
	a.HandleMessage(topic, []byte(daemonGone), false)
	// Info, not warn: the LWT fires on every ups-mqtt reconnect and deploy.
	// The engine's offline transition is the signal if it lasts.
	if out := buf.String(); !strings.Contains(out, msgDaemonGone) || !strings.Contains(out, "level=INFO") {
		t.Errorf("daemon gone not logged at info:\n%s", out)
	}

	buf.Reset()
	clock.Advance(time.Minute)
	back := strings.Replace(readingNew, "2026-11-19T15:00:00Z", clock.Now().Format(time.RFC3339), 1)
	a.HandleMessage(topic, []byte(back), false)
	a.HandleMessage(topic, []byte(back), false)
	if n := strings.Count(buf.String(), msgReadable); n != 1 {
		t.Errorf("%q logged %d times, want once:\n%s", msgReadable, n, buf.String())
	}
}

// A reading from a publisher older than ups-mqtt #35 has neither key.
func TestUnreachable_OldPublisherReadingIsAReading(t *testing.T) {
	a, _, store, _, buf := mkLogged(t)
	a.HandleMessage(topic, []byte(strings.Replace(readingNew, `"ups_reachable":true,`, "", 1)), false)
	d := get(t, store)
	if d.Availability != model.AvailabilityOnline || d.Latest.PowerW == nil {
		t.Errorf("availability %q PowerW %v, want an online reading", d.Availability, d.Latest.PowerW)
	}
	if strings.Contains(buf.String(), msgReadable) {
		t.Errorf("a first reading isn't a recovery:\n%s", buf.String())
	}
}

// ups-mqtt's LWT fires on every reconnect and deploy, with a reading about
// 2 s behind it: inside the offline debounce, the UPS never goes offline.
func TestUnreachable_ReconnectInsideDebounceStaysOnline(t *testing.T) {
	a, engine, store, clock, _ := mkLogged(t)
	a.HandleMessage(topic, []byte(readingNew), false)
	clock.Advance(time.Minute)
	a.HandleMessage(topic, []byte(daemonGone), false)
	if d := get(t, store); d.Availability != model.AvailabilityOfflinePending {
		t.Fatalf("availability %q right after the LWT, want offline_pending", d.Availability)
	}
	clock.Advance(2 * time.Second)
	back := strings.Replace(readingNew, "2026-11-19T15:00:00Z", clock.Now().Format(time.RFC3339), 1)
	a.HandleMessage(topic, []byte(back), false)
	settle(engine, clock)
	if d := get(t, store); d.Availability != model.AvailabilityOnline {
		t.Errorf("availability %q, want online: the reading came inside the debounce", d.Availability)
	}
}

// With no offline debounce the UPS goes offline at once, and the adapter's
// offline must still outlast silence (review of #105).
func TestUnreachable_NoDebounceOfflineOutlastsSilence(t *testing.T) {
	for name, payload := range map[string]string{"unreachable": unreachable, "daemon gone": daemonGone} {
		t.Run(name, func(t *testing.T) {
			cfg := sensorCfg()
			cfg.Availability.OfflineDebounce = 0
			store := state.NewStore()
			clock := testutil.NewFakeClock(t0)
			engine := state.NewEngine(cfg, store, clock)
			a := New(engine, "ups", nil)
			a.HandleMessage(topic, []byte(readingNew), false)
			clock.Advance(time.Minute)
			a.HandleMessage(topic, []byte(payload), false)
			if d := get(t, store); d.Availability != model.AvailabilityOffline {
				t.Fatalf("availability %q, want offline at once", d.Availability)
			}
			for i := 0; i < 15; i++ { // 15 h, past the 10 h silence window
				clock.Advance(time.Hour)
				if payload == unreachable {
					a.HandleMessage(topic, []byte(payload), false)
				}
				engine.Tick()
				if d := get(t, store); d.Availability != model.AvailabilityOffline {
					t.Fatalf("hour %d: availability %q, want offline", i+1, d.Availability)
				}
			}
		})
	}
}
