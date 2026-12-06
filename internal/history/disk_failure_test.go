package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// #118: disk failures in the recent log, designed with washhouse.

var errInjected = errors.New("injected")

func restoreSeams(t *testing.T) {
	t.Helper()
	o, w, tr, st, rn := openFile, writeFile, truncateFile, statFile, renameFile
	t.Cleanup(func() { openFile, writeFile, truncateFile, statFile, renameFile = o, w, tr, st, rn })
}

// checkInvariant (tanktemp's review of #119): the Log's bookkeeping matches
// the file. While the size is known, bytesWritten is the file's real size
// (a truncate back to it is safe); fileLines is its count of newlines (a
// fragment, once followed by a fresh line, counts as a line of its own).
func checkInvariant(t *testing.T, l *Log, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if l.sizeKnown && int64(len(b)) != l.bytesWritten {
		t.Errorf("file is %d bytes, bytesWritten %d", len(b), l.bytesWritten)
	}
	if nl := bytes.Count(b, []byte("\n")); nl != l.fileLines {
		t.Errorf("file has %d lines, fileLines %d", nl, l.fileLines)
	}
}

func appendNames(t *testing.T, l *Log, names ...string) {
	t.Helper()
	for _, n := range names {
		_ = l.Append("x", payload{TS: time.Now().UTC(), Name: n})
	}
}

// reopenNames restarts the log and returns the names it warms, oldest first.
func reopenNames(t *testing.T, path string, limit int) []string {
	t.Helper()
	l, err := Open(path, 72, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var out []string
	for _, e := range l.Recent(limit) {
		var p payload
		if err := json.Unmarshal(e.Payload, &p); err == nil {
			out = append([]string{p.Name}, out...)
		}
	}
	return out
}

// Path 1: after a compaction the temp file's handle, renamed into place, is
// the live log; there is no reopen to fail and no unlinked inode.
func TestCompactionKeepsTheTempHandleAsTheLog(t *testing.T) {
	const n = 4
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	before := inode(t, path)
	for i := range 2 * n {
		appendNames(t, l, fmt.Sprint(i))
	}
	if inode(t, path) == before {
		t.Fatal("no compaction happened: the test doesn't reach its case")
	}
	hi, err := l.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	pi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(hi, pi) {
		t.Error("after a compaction the log's handle isn't the file at its path")
	}
	appendNames(t, l, "after")
	l.Close()
	if got := reopenNames(t, path, 2*n); got[len(got)-1] != "after" {
		t.Errorf("after a restart the newest is %q, want after", got[len(got)-1])
	}
}

// Path 1: a compaction that fails before its rename leaves the old file the
// live log: later appends land in it, survive a restart, and the temp file
// is removed.
func TestAFailedRenameKeepsAppendingToTheLiveFile(t *testing.T) {
	restoreSeams(t)
	const n = 4
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	renameFile = func(string, string) error { return errInjected }
	for i := range 2 * n {
		appendNames(t, l, fmt.Sprint(i))
	}
	appendNames(t, l, "after")
	l.Close()
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left behind: %v", err)
	}
	if got := reopenNames(t, path, 4*n); got[len(got)-1] != "after" {
		t.Errorf("after a restart the newest is %q, want after", got[len(got)-1])
	}
}

// Path 2: a write that fails part-way is truncated back, so the next event
// isn't written onto the fragment and survives a restart.
func TestAShortWriteLeavesNoFragment(t *testing.T) {
	restoreSeams(t)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, 16)
	if err != nil {
		t.Fatal(err)
	}
	appendNames(t, l, "one")
	writeFile = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, errInjected
	}
	appendNames(t, l, "failed")
	writeFile = osWrite
	appendNames(t, l, "two")
	checkInvariant(t, l, path)
	l.Close()
	// The truncate leaves no trace: exactly the two good lines, each whole
	// (the newline fallback would leave a third, fragment line).
	b, _ := os.ReadFile(path)
	ls := bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
	if len(ls) != 2 || name(t, ls[0]) != "one" || name(t, ls[1]) != "two" {
		t.Errorf("file holds %d lines, want exactly [one two]: %q", len(ls), b)
	}
	if got := reopenNames(t, path, 16); fmt.Sprint(got) != fmt.Sprint([]string{"one", "two"}) {
		t.Errorf("after a restart %q, want [one two]", got)
	}
}

// Path 2: if the truncate fails too, the next line starts with a newline,
// so the fragment is its own line, skipped at warm-up, and the next event
// survives.
func TestAShortWriteWithAFailedTruncateStartsTheNextLineFresh(t *testing.T) {
	restoreSeams(t)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, 16)
	if err != nil {
		t.Fatal(err)
	}
	appendNames(t, l, "one")
	writeFile = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, errInjected
	}
	truncateFile = func(*os.File, int64) error { return errInjected }
	appendNames(t, l, "failed")
	writeFile = osWrite
	appendNames(t, l, "two")
	checkInvariant(t, l, path) // three lines: one, the fragment, two
	l.Close()
	if got := reopenNames(t, path, 16); fmt.Sprint(got) != fmt.Sprint([]string{"one", "two"}) {
		t.Errorf("after a restart %q, want [one two]", got)
	}
}

// Path 2: a write that wrote nothing leaves nothing to clean up: no
// truncate, and no blank line before the next event.
func TestAFailedWriteOfNothingLeavesNoBlankLine(t *testing.T) {
	restoreSeams(t)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, 16)
	if err != nil {
		t.Fatal(err)
	}
	appendNames(t, l, "one")
	truncates := 0
	truncateFile = func(f *os.File, s int64) error { truncates++; return f.Truncate(s) }
	writeFile = func(*os.File, []byte) (int, error) { return 0, errInjected }
	appendNames(t, l, "failed")
	writeFile = osWrite
	appendNames(t, l, "two")
	checkInvariant(t, l, path)
	l.Close()
	b, _ := os.ReadFile(path)
	if bytes.Contains(b, []byte("\n\n")) || bytes.HasPrefix(b, []byte("\n")) {
		t.Errorf("a blank line in the file: %q", b)
	}
	if truncates != 0 {
		t.Errorf("%d truncates for a write of nothing, want 0", truncates)
	}
}

// Path 2, washhouse's guard: if Open couldn't learn the file's size, a
// failed write must not truncate to a wrong size (0 would wipe the log).
func TestAnUnknownSizeNeverTruncates(t *testing.T) {
	restoreSeams(t)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, 16)
	if err != nil {
		t.Fatal(err)
	}
	appendNames(t, l, "one", "two")
	l.Close()
	statFile = func(*os.File) (os.FileInfo, error) { return nil, errInjected }
	l, err = Open(path, 72, 16)
	if err != nil {
		t.Fatal(err)
	}
	statFile = osStat
	writeFile = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, errInjected
	}
	appendNames(t, l, "failed")
	writeFile = osWrite
	appendNames(t, l, "three")
	checkInvariant(t, l, path)
	l.Close()
	if got := reopenNames(t, path, 16); fmt.Sprint(got) != fmt.Sprint([]string{"one", "two", "three"}) {
		t.Errorf("after a restart %q, want [one two three]", got)
	}
}

// No thrash on a failing disk (#108's lesson): at most one truncate per
// failed write, none per good one, and no compaction per append.
func TestAFailingDiskDoesNotThrash(t *testing.T) {
	restoreSeams(t)
	const n = 8
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	truncates, renames := 0, 0
	truncateFile = func(f *os.File, s int64) error { truncates++; return f.Truncate(s) }
	renameFile = func(a, b string) error { renames++; return os.Rename(a, b) }
	appendNames(t, l, "good1", "good2")
	if truncates != 0 {
		t.Fatalf("%d truncates for good writes, want 0", truncates)
	}
	writeFile = func(f *os.File, b []byte) (int, error) {
		w, _ := f.Write(b[:1])
		return w, errInjected
	}
	const failing = 5 * n
	for i := range failing {
		appendNames(t, l, fmt.Sprint(i))
	}
	if truncates > failing {
		t.Errorf("%d truncates for %d failed writes", truncates, failing)
	}
	if renames > failing/n+1 {
		t.Errorf("%d compactions over %d failing appends: per-append rewriting", renames, failing)
	}
}

// Path 1, washhouse's red test: once Open has returned, any open of the
// log's own path fails. On the old code that was exactly the reopen after a
// compaction's rename, which then left the log writing into the unlinked
// old file, so the events after it were lost at restart. Now compaction
// keeps the temp file's handle and never reopens, so they survive. A
// reopen put back after the rename makes this fail again.
func TestAppendsAfterACompactionSurviveWhenTheLogCantBeReopened(t *testing.T) {
	restoreSeams(t)
	const n = 4
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, 4*n)
	if err != nil {
		t.Fatal(err)
	}
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if name == path {
			return nil, errInjected
		}
		return os.OpenFile(name, flag, perm)
	}
	l.memoryLimit, l.compactAt = n, 2*n // a small window, after Open
	for i := range 2 * n {              // the last append compacts
		appendNames(t, l, fmt.Sprint(i))
	}
	appendNames(t, l, "later1", "later2")
	openFile = os.OpenFile
	l.Close()
	got := reopenNames(t, path, 4*n)
	if len(got) < 2 || got[len(got)-2] != "later1" || got[len(got)-1] != "later2" {
		t.Errorf("after a restart %q; the appends after the compaction were lost", got)
	}
}

// washhouse's review of #119: a compaction makes the size known again
// (written is the true size), so after an Open that couldn't Stat the
// file, a short write following a compaction is truncated, not left.
func TestACompactionMakesTheSizeKnownAgain(t *testing.T) {
	restoreSeams(t)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	statFile = func(*os.File) (os.FileInfo, error) { return nil, errInjected }
	l, err := Open(path, 72, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	statFile = osStat
	appendNames(t, l, "one")
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	truncates := 0
	truncateFile = func(f *os.File, s int64) error { truncates++; return f.Truncate(s) }
	writeFile = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, errInjected
	}
	appendNames(t, l, "failed")
	writeFile = osWrite
	if truncates != 1 {
		t.Errorf("%d truncates after the compaction, want 1 (size known again)", truncates)
	}
	checkInvariant(t, l, path)
}
