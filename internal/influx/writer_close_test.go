package influx

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/device"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/state"
)

// Reproduces the shutdown panic seen in prod on 2026-12-06 (statehouse
// main: publisher.Close, mqttClient.Disconnect, influxWriter.Close, while
// paho handler goroutines are still delivering): a reading that reaches the
// writer after Close panics with "send on closed channel" inside
// WriteAPIImpl.WritePoint, and takes the process down.
func TestWriterAfterCloseDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	store := state.NewStore()
	seedDevice(t, store, "kitchen_dishwasher", device.ClassCyclePower, "kitchen")
	w := New(true, Config{URL: srv.URL, Org: "o", Bucket: "b", Token: "t"}, store, nil)

	w.Close() // shutdown has begun

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a reading after Close panicked: %v", r)
		}
	}()
	// A paho handler goroutine still running after Disconnect returned.
	w.OnCanonicalEvent(model.CanonicalEvent{
		Timestamp: time.Now(), DeviceID: "kitchen_dishwasher",
		Attribute: "power_w", Value: 1840.2, Unit: "W",
	})
}

// Close racing in-flight writes (paho handler goroutines still delivering
// while main shuts down): no write may reach WritePoint once Close has
// started, and Close must wait for any already inside it. Run with -race.
func TestWriterCloseRacingWritesDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	store := state.NewStore()
	seedDevice(t, store, "kitchen_dishwasher", device.ClassCyclePower, "kitchen")
	w := New(true, Config{URL: srv.URL, Org: "o", Bucket: "b", Token: "t"}, store, nil)

	var wg sync.WaitGroup
	panics := make(chan any, 64)
	start := make(chan struct{})
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					panics <- r
				}
			}()
			<-start
			for range 200 {
				w.OnCanonicalEvent(model.CanonicalEvent{
					Timestamp: time.Now(), DeviceID: "kitchen_dishwasher",
					Attribute: "power_w", Value: 1.0, Unit: "W",
				})
				w.OnDerivedEvent(model.DerivedEvent{Type: model.EvtHouseStateChanged, Timestamp: time.Now(),
					Evidence: map[string]any{"occupancy": "occupied", "activity": "quiet", "mode": "day"}})
			}
		}()
	}
	close(start)
	time.Sleep(time.Millisecond)
	w.Close()
	wg.Wait()
	close(panics)
	for r := range panics {
		t.Fatalf("a write racing Close panicked: %v", r)
	}
}
