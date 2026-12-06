package history

import (
	"bytes"
	"log/slog"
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
	l.file.Close() // l.file stays set: writes now fail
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
