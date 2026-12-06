package history

import (
	"bufio"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Entry is the wire format of one line in the JSONL recent log.
type Entry struct {
	Timestamp time.Time       `json:"ts"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

// Log is a bounded JSONL event log. It keeps the newest memoryLimit
// entries in memory for /events/recent, and persists them to disk so a
// restart can warm the same window back.
//
// The file only has to hold what memory holds: nothing ever reads an
// entry older than the newest memoryLimit (statehouse#108). Appends add a
// line; when the file reaches twice memoryLimit lines it is rewritten from
// memory to the newest memoryLimit. That is one small rewrite per
// memoryLimit appends, and never a read of the file. (The old byte cap
// trimmed to just under max_size_mb, so every append at the cap re-read
// and rewrote the whole file: about 93% CPU in prod.)
type Log struct {
	mu        sync.Mutex
	path      string
	retention time.Duration

	bytesWritten int64
	fileLines    int        // lines in the file now
	memory       *list.List // most-recent-last
	memoryLimit  int

	file *os.File
}

// Open creates or opens the JSONL log. Path may be empty, in which case
// only the in-memory window is kept. An existing file is read once to
// warm memory with its newest memoryLimit entries within retention, and
// rewritten to those if it holds more (a file the old byte-capped log
// left can be hundreds of MB).
func Open(path string, retentionHours, memoryLimit int) (*Log, error) {
	l := &Log{
		path:        path,
		retention:   time.Duration(retentionHours) * time.Hour,
		memory:      list.New(),
		memoryLimit: memoryLimit,
	}
	if l.memoryLimit <= 0 {
		l.memoryLimit = 2048
	}
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	if stat, err := f.Stat(); err == nil {
		l.bytesWritten = stat.Size()
	}
	l.file = f
	if err := l.warmFromDisk(); err != nil {
		return nil, fmt.Errorf("warm memory: %w", err)
	}
	if l.fileLines > l.memoryLimit {
		if err := l.compactLocked(); err != nil {
			return nil, fmt.Errorf("compact log: %w", err)
		}
	}
	return l, nil
}

// Append serialises payload as JSON and writes it to the log.
func (l *Log) Append(kind string, payload any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	entry := Entry{Timestamp: time.Now().UTC(), Kind: kind, Payload: raw}
	if t, ok := timestampOf(payload); ok && !t.IsZero() {
		entry.Timestamp = t.UTC()
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	l.memory.PushBack(entry)
	if l.memory.Len() > l.memoryLimit {
		l.memory.Remove(l.memory.Front())
	}
	if err := l.writeLine(line); err != nil {
		return err
	}
	if l.file != nil && l.fileLines >= 2*l.memoryLimit {
		return l.compactLocked()
	}
	return nil
}

// Recent returns up to limit most-recent entries newest-first.
func (l *Log) Recent(limit int) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit <= 0 || limit > l.memory.Len() {
		limit = l.memory.Len()
	}
	out := make([]Entry, 0, limit)
	for e := l.memory.Back(); e != nil && len(out) < limit; e = e.Prev() {
		out = append(out, e.Value.(Entry))
	}
	return out
}

// Stats returns the number of events held in the in-memory window and
// the size of the on-disk log file (0 when path-less).
func (l *Log) Stats() (events int, bytesWritten int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.memory.Len(), l.bytesWritten
}

// Close releases the underlying file.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Rotate rewrites the file from memory now, dropping entries past the
// retention window. Exposed for tests.
func (l *Log) Rotate() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.compactLocked()
}

func (l *Log) writeLine(line []byte) error {
	if l.file == nil {
		return nil
	}
	buf := make([]byte, 0, len(line)+1)
	buf = append(append(buf, line...), '\n')
	if _, err := l.file.Write(buf); err != nil {
		return err
	}
	l.bytesWritten += int64(len(buf))
	l.fileLines++
	return nil
}

// dropExpiredLocked removes entries past the retention window from the
// front of memory (oldest first).
func (l *Log) dropExpiredLocked() {
	if l.retention <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-l.retention)
	for e := l.memory.Front(); e != nil && e.Value.(Entry).Timestamp.Before(cutoff); e = l.memory.Front() {
		l.memory.Remove(e)
	}
}

// compactLocked rewrites the file as exactly the entries in memory (the
// newest memoryLimit, within retention), via a temp file and a rename, so
// a crash leaves either the old file or the new one.
func (l *Log) compactLocked() error {
	if l.file == nil {
		return nil
	}
	l.dropExpiredLocked()
	tmpPath := l.path + ".tmp"
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(tmp)
	var written int64
	n := 0
	for e := l.memory.Front(); e != nil; e = e.Next() {
		line, err := json.Marshal(e.Value.(Entry))
		if err != nil {
			tmp.Close()
			return err
		}
		line = append(line, '\n')
		if _, err := w.Write(line); err != nil {
			tmp.Close()
			return err
		}
		written += int64(len(line))
		n++
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, l.path); err != nil {
		return err
	}
	if err := l.file.Close(); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		l.file = nil
		return err
	}
	l.file = f
	l.bytesWritten, l.fileLines = written, n
	return nil
}

// warmFromDisk reads the file once, keeping its newest memoryLimit entries
// within retention in memory, and counts its lines.
func (l *Log) warmFromDisk() error {
	if l.file == nil {
		return nil
	}
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	cutoff := time.Now().UTC().Add(-l.retention)
	scanner := bufio.NewScanner(l.file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		l.fileLines++
		var e Entry
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			continue
		}
		if l.retention > 0 && e.Timestamp.Before(cutoff) {
			continue
		}
		l.memory.PushBack(e)
		if l.memory.Len() > l.memoryLimit {
			l.memory.Remove(l.memory.Front())
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	// Restore file position to end for appends.
	if _, err := l.file.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	return nil
}

// timestampOf optionally extracts a typed timestamp from common
// payload shapes so the JSONL line records when the underlying event
// happened, not when it was logged.
func timestampOf(payload any) (time.Time, bool) {
	type hasTS interface {
		GetTimestamp() time.Time
	}
	if v, ok := payload.(hasTS); ok {
		return v.GetTimestamp(), true
	}
	// Reflection-light: try common fields via marshalling.
	type generic struct {
		TS time.Time `json:"ts"`
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return time.Time{}, false
	}
	var g generic
	if err := json.Unmarshal(raw, &g); err == nil && !g.TS.IsZero() {
		return g.TS, true
	}
	return time.Time{}, false
}
