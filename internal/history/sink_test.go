package history

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sweeney/statehouse/internal/model"
)

// brokenLog is a Log whose file can no longer be written: every Append
// fails, as on a full disk or a lost mount.
func brokenLog(t *testing.T) *Log {
	t.Helper()
	l, err := Open(filepath.Join(t.TempDir(), "events.jsonl"), 72, 8)
	if err != nil {
		t.Fatal(err)
	}
	// Closed behind the Log's back, so l.file stays set and every write
	// fails. Its Close would now return "file already closed"; these
	// tests never call it.
	l.file.Close()
	return l
}

// #115: the Log counts its failed appends, for /metrics.
func TestAppendErrorsAreCounted(t *testing.T) {
	l := brokenLog(t)
	for range 3 {
		if err := l.Append("canonical", payload{TS: time.Now().UTC()}); err == nil {
			t.Fatal("an append to a closed file succeeded: the test doesn't reach its case")
		}
	}
	if got := l.Errors(); got != 3 {
		t.Errorf("Errors() = %d, want 3", got)
	}
}

// #115: the Sink no longer discards Append errors. The first is logged at
// WARN; after that at most one line per window, carrying how many were
// suppressed, since Append runs once per canonical event.
func TestSinkLogsAppendErrorsRateLimited(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	s := &Sink{
		Log:    brokenLog(t),
		Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		now:    func() time.Time { return now },
	}
	warns := func() []string {
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if strings.Contains(line, "level=WARN") {
				out = append(out, line)
			}
		}
		return out
	}
	for range 5 {
		s.OnCanonicalEvent(model.CanonicalEvent{Timestamp: now, DeviceID: "d"})
	}
	s.OnDerivedEvent(model.DerivedEvent{Timestamp: now, Type: model.EvtHouseStateChanged})
	if w := warns(); len(w) != 1 {
		t.Fatalf("%d warnings for 6 failures inside one window, want 1:\n%s", len(w), buf.String())
	}
	now = now.Add(sinkErrorEvery + time.Second)
	s.OnCanonicalEvent(model.CanonicalEvent{Timestamp: now, DeviceID: "d"})
	w := warns()
	if len(w) != 2 {
		t.Fatalf("%d warnings after the window, want 2:\n%s", len(w), buf.String())
	}
	if !strings.Contains(w[1], "suppressed=5") {
		t.Errorf("second warning doesn't count the 5 suppressed: %s", w[1])
	}
}

// A Sink with no Logger still works (tests, and any caller that doesn't
// wire one): errors are counted by the Log and otherwise dropped.
func TestSinkWithoutLoggerIsSafe(t *testing.T) {
	s := &Sink{Log: brokenLog(t)}
	s.OnCanonicalEvent(model.CanonicalEvent{Timestamp: time.Now()})
	if s.Log.Errors() != 1 {
		t.Errorf("Errors() = %d, want 1", s.Log.Errors())
	}
}

// countingPayload counts how often it is marshalled.
type countingPayload struct {
	TS    time.Time
	calls *int
}

func (c countingPayload) MarshalJSON() ([]byte, error) {
	*c.calls++
	return []byte(`{"ts":"` + c.TS.Format(time.RFC3339Nano) + `"}`), nil
}

// #116: Append marshals a payload once. timestampOf used to marshal it a
// second time (and unmarshal that) just to find its ts.
func TestAppendMarshalsOnce(t *testing.T) {
	l, err := Open("", 72, 8)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ts := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if err := l.Append("x", countingPayload{TS: ts, calls: &calls}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("payload marshalled %d times, want 1", calls)
	}
	if got := l.Recent(1)[0].Timestamp; !got.Equal(ts) {
		t.Errorf("entry timestamp %v, want the payload's ts %v", got, ts)
	}
}

// #116: both event types the Sink sends are dated by their own Timestamp,
// value or pointer.
func TestAppendDatesEventsByTheirTimestamp(t *testing.T) {
	l, err := Open("", 72, 8)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	for _, p := range []any{
		model.CanonicalEvent{Timestamp: ts, DeviceID: "d"},
		&model.CanonicalEvent{Timestamp: ts, DeviceID: "d"},
		model.DerivedEvent{Timestamp: ts, Type: model.EvtHouseStateChanged},
		&model.DerivedEvent{Timestamp: ts, Type: model.EvtHouseStateChanged},
	} {
		if err := l.Append("x", p); err != nil {
			t.Fatal(err)
		}
		if got := l.Recent(1)[0].Timestamp; !got.Equal(ts) {
			t.Errorf("%T dated %v, want %v", p, got, ts)
		}
	}
}

// washhouse's review of #117: a typed nil event pointer must not panic in
// timestampOf (it read v.Timestamp before checking v). Marshalling a typed
// nil gives "null" and succeeds, so Append reaches timestampOf with it.
func TestAppendOfATypedNilEventDoesNotPanic(t *testing.T) {
	l, err := Open("", 72, 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []any{(*model.CanonicalEvent)(nil), (*model.DerivedEvent)(nil)} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("Append(%T(nil)) panicked: %v", p, r)
				}
			}()
			_ = l.Append("x", p)
		}()
	}
}

// washhouse's review of #117: Errors counts failures only. A compaction
// that fails counts once; the successful appends after it don't.
func TestErrorsCountsOnlyFailures(t *testing.T) {
	const n = 4
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Mkdir(path+".tmp", 0o700); err != nil { // the compaction at 2n fails
		t.Fatal(err)
	}
	for i := range 2*n + n - 1 { // past the failure, short of the backed-off retry
		_ = l.Append("x", payload{TS: time.Now().UTC(), Name: fmt.Sprint(i)})
	}
	if got := l.Errors(); got != 1 {
		t.Errorf("Errors() = %d, want 1 (the failed compaction only)", got)
	}
}
