package history

import (
	"log/slog"
	"sync"
	"time"

	"github.com/sweeney/statehouse/internal/model"
)

// sinkErrorEvery is the most often the Sink logs a failed append: it runs
// once per canonical event, so a full disk would otherwise flood the log.
const sinkErrorEvery = 10 * time.Minute

// Sink is an adapter that implements state.EventSink and
// state.CanonicalSink on top of a Log, so derived events and
// canonical events both go through the bounded JSONL file.
//
// A failed write or compaction (a full disk, a lost mount) is counted by
// the Log and logged at WARN: the first at once, then at most one per
// sinkErrorEvery with how many were suppressed (#115). The in-memory
// window keeps working either way, so without this the file would stop
// being kept unseen. Logger may be nil.
type Sink struct {
	Log    *Log
	Logger *slog.Logger

	now        func() time.Time // for tests; nil is time.Now
	mu         sync.Mutex
	lastLogged time.Time
	suppressed int
}

func (s *Sink) OnDerivedEvent(ev model.DerivedEvent) {
	if s == nil || s.Log == nil {
		return
	}
	s.note(s.Log.Append("derived_event", ev))
}

func (s *Sink) OnCanonicalEvent(ev model.CanonicalEvent) {
	if s == nil || s.Log == nil {
		return
	}
	s.note(s.Log.Append("canonical_event", ev))
}

func (s *Sink) note(err error) {
	if err == nil || s.Logger == nil {
		return
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	s.mu.Lock()
	if !s.lastLogged.IsZero() && now.Sub(s.lastLogged) < sinkErrorEvery {
		s.suppressed++
		s.mu.Unlock()
		return
	}
	suppressed := s.suppressed
	s.lastLogged, s.suppressed = now, 0
	s.mu.Unlock()
	s.Logger.Warn("recent log write or compaction failed; the in-memory window keeps working, the file may not be kept",
		"error", err, "suppressed", suppressed, "total_errors", s.Log.Errors())
}
