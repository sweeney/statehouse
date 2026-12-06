package history

import (
	"bufio"
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sweeney/statehouse/internal/model"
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
// memoryLimit appends, and never a read of the file.
//
// retention_hours bounds what is kept on disk and warmed at a restart; it
// is applied at warm-up and at each compaction. Between those, Recent can
// serve an entry older than retention when events are rare. (The old byte cap
// trimmed to just under max_size_mb, so every append at the cap re-read
// and rewrote the whole file: about 93% CPU in prod.)
type Log struct {
	mu        sync.Mutex
	path      string
	retention time.Duration

	bytesWritten int64
	fileLines    int // lines in the file now
	compactAt    int // rewrite once fileLines reaches this
	// sizeKnown: bytesWritten is the file's real size, so a failed write
	// can be truncated back to it. needsNewline: a fragment is at the end
	// of the file, so the next line must start with a newline (#118).
	sizeKnown, needsNewline bool
	memory                  *list.List // most-recent-last
	memoryLimit             int

	file *os.File

	errors uint64 // failed appends, read with Errors (atomic)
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
	l.compactAt = 2 * l.memoryLimit
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	f, err := openFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	if stat, err := statFile(f); err == nil {
		l.bytesWritten, l.sizeKnown = stat.Size(), true
	}
	l.file = f
	if err := l.warmFromDisk(); err != nil {
		l.file.Close()
		return nil, fmt.Errorf("warm memory: %w", err)
	}
	// Compact an oversized file, or one whose last line is partial (a
	// crash mid-write): appending after it would glue the next event onto
	// that line and lose it too. Memory already holds the good entries.
	if l.fileLines > l.memoryLimit || !l.endsInNewline() {
		if err := l.compactLocked(); err != nil {
			if l.file != nil {
				l.file.Close()
			}
			return nil, fmt.Errorf("compact log: %w", err)
		}
	}
	return l, nil
}

// Append serialises payload as JSON and writes it to the log. A failure is
// counted (Errors): a write that failed, or a compaction that failed after
// the line was written. The in-memory window keeps working either way; a
// payload that can't be marshalled is in neither memory nor the file.
func (l *Log) Append(kind string, payload any) (err error) {
	defer func() {
		if err != nil {
			atomic.AddUint64(&l.errors, 1)
		}
	}()
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	entry := Entry{Timestamp: time.Now().UTC(), Kind: kind, Payload: raw}
	if t, ok := timestampOf(payload, raw); ok && !t.IsZero() {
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
	if l.file != nil && l.fileLines >= l.compactAt {
		if err := l.compactLocked(); err != nil {
			// Retry only after another window of appends: retrying on
			// every append (a full disk) would bring back #108's cost.
			l.compactAt = l.fileLines + l.memoryLimit
			return err
		}
	}
	return nil
}

// Errors is how many appends have failed since Open (#115): a write that
// failed, or a compaction that failed after the line was written.
func (l *Log) Errors() uint64 { return atomic.LoadUint64(&l.errors) }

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

// writeLine appends line and its newline. A write that fails part-way
// (a full disk) would leave a fragment that the next line is written onto,
// losing both at warm-up (#118). So the fragment is truncated away, which
// is only safe while bytesWritten is the file's real size (sizeKnown);
// failing that, the next line starts with a newline, making the fragment a
// line of its own that warm-up skips. (A fragment that is a whole line bar
// its newline then parses as a real event, which is also in memory:
// harmless.) A write of nothing leaves nothing to clean up. None of this
// costs anything per append, so a failing disk can't bring back #108.
func (l *Log) writeLine(line []byte) error {
	if l.file == nil {
		return nil
	}
	buf := make([]byte, 0, len(line)+2)
	if l.needsNewline {
		buf = append(buf, '\n')
	}
	buf = append(append(buf, line...), '\n')
	n, err := writeFile(l.file, buf)
	if err != nil {
		if n > 0 {
			if l.sizeKnown && truncateFile(l.file, l.bytesWritten) == nil {
				// The fragment is gone; the next line starts cleanly.
			} else {
				l.bytesWritten += int64(n)
				l.needsNewline = true
			}
		}
		return err
	}
	if l.needsNewline {
		// The fragment is now a line of its own. (If an earlier failed
		// write left only its leading newline and the truncate failed too,
		// this makes an empty line, which warm-up skips; harmless.)
		l.fileLines++
	}
	l.needsNewline = false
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
// newest memoryLimit, within retention), via a synced temp file and a
// rename, so a crash or power cut leaves either the old file or the new
// one.
func (l *Log) compactLocked() error {
	if l.file == nil {
		return nil
	}
	l.dropExpiredLocked()
	tmpPath := l.path + ".tmp"
	// The temp file is opened as a log (read-write, append), and after the
	// rename its handle is kept as l.file: a descriptor follows its inode
	// through a rename, so there is no reopen to fail and no unlinked file
	// to write into (#118, washhouse's design). Anything that fails before
	// the rename removes the temp file and leaves the old file the live
	// log, so appending to it stays correct.
	tmp, err := openFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	w := bufio.NewWriter(tmp)
	var written int64
	n := 0
	for e := l.memory.Front(); e != nil; e = e.Next() {
		line, err := json.Marshal(e.Value.(Entry))
		if err != nil {
			return fail(err)
		}
		line = append(line, '\n')
		if _, err := w.Write(line); err != nil {
			return fail(err)
		}
		written += int64(len(line))
		n++
	}
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := renameFile(tmpPath, l.path); err != nil {
		return fail(err)
	}
	// Make the rename durable too: on ext4 it can otherwise reach the disk
	// before or without the directory entry. Best effort.
	if d, err := os.Open(filepath.Dir(l.path)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	old := l.file
	l.file = tmp
	l.bytesWritten, l.fileLines, l.compactAt = written, n, 2*l.memoryLimit
	l.sizeKnown, l.needsNewline = true, false
	// The compaction has succeeded: closing the replaced file's handle can
	// only fail harmlessly, and isn't a failed append.
	_ = old.Close()
	return nil
}

// endsInNewline reports whether the file is empty or its last byte is a
// newline, i.e. the next append starts a line of its own.
func (l *Log) endsInNewline() bool {
	fi, err := l.file.Stat()
	if err != nil || fi.Size() == 0 {
		return true
	}
	last := make([]byte, 1)
	if _, err := l.file.ReadAt(last, fi.Size()-1); err != nil {
		return false
	}
	return last[0] == '\n'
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
	r := bufio.NewReaderSize(l.file, 64*1024)
	for {
		line, err := readLine(r, maxLineBytes)
		if err == io.EOF {
			break
		}
		if err != nil && !errors.Is(err, errLineTooLong) {
			return err
		}
		l.fileLines++
		if err != nil {
			continue // over-long: skipped, never fatal (tanktemp's review of #110)
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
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
	// Restore file position to end for appends.
	if _, err := l.file.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	return nil
}

// maxLineBytes is the longest line warm-up reads; a longer one is skipped.
const maxLineBytes = 1 << 20

var errLineTooLong = errors.New("history: line too long")

// readLine returns the next line without its newline. A line longer than
// max is consumed and reported as errLineTooLong; io.EOF ends the file (a
// final line without a newline is still returned first).
func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	tooLong := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(chunk) > max+1 {
				tooLong, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err == io.EOF:
			// A last line has no newline, so the +1 above doesn't apply.
			if tooLong || len(buf) > max {
				return nil, errLineTooLong
			}
			if len(buf) == 0 {
				return nil, io.EOF
			}
			return buf, nil
		case err != nil:
			return nil, err
		}
		if tooLong {
			return nil, errLineTooLong
		}
		return bytes.TrimSuffix(buf, []byte("\n")), nil
	}
}

// timestampOf finds when the event behind payload happened, so the line
// records that rather than when it was logged. The two event types the
// Sink sends carry it directly (a nil pointer has none); anything else is
// read from raw, the payload already marshalled once by Append, never
// marshalled again (#116).
func timestampOf(payload any, raw []byte) (time.Time, bool) {
	switch v := payload.(type) {
	case model.CanonicalEvent:
		return v.Timestamp, true
	case *model.CanonicalEvent:
		if v == nil {
			return time.Time{}, false
		}
		return v.Timestamp, true
	case model.DerivedEvent:
		return v.Timestamp, true
	case *model.DerivedEvent:
		if v == nil {
			return time.Time{}, false
		}
		return v.Timestamp, true
	}
	var g struct {
		TS time.Time `json:"ts"`
	}
	if err := json.Unmarshal(raw, &g); err == nil && !g.TS.IsZero() {
		return g.TS, true
	}
	return time.Time{}, false
}

// Seams for the disk-failure tests (#118); production uses the os calls.
// Tests swap these package-level vars, which is only race-free because the
// package's tests don't use t.Parallel: keep it that way.
var (
	openFile     = os.OpenFile
	writeFile    = osWrite
	truncateFile = func(f *os.File, size int64) error { return f.Truncate(size) }
	statFile     = osStat
	renameFile   = os.Rename
)

func osWrite(f *os.File, b []byte) (int, error) { return f.Write(b) }
func osStat(f *os.File) (os.FileInfo, error)    { return f.Stat() }
