package history

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func lines(t *testing.T, path string) [][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

func name(t *testing.T, line []byte) string {
	t.Helper()
	var e Entry
	if err := json.Unmarshal(line, &e); err != nil {
		t.Fatal(err)
	}
	var p payload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.Name
}

// statehouse#108: the file only has to hold what memory holds, the newest
// memoryLimit entries, which are all /events/recent and a warm restart
// ever read. It is rewritten from memory only when it reaches twice that,
// so a rewrite comes once per memoryLimit appends, never on every append
// (prod rewrote a 256 MB file per event and sat at ~93% CPU).
func TestCompactionIsOncePerMemoryLimitAppends(t *testing.T) {
	const n = 64
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const appends = 20 * n
	rewrites, last := 0, inode(t, path)
	for i := range appends {
		if err := l.Append("canonical", payload{TS: time.Now().UTC(), Name: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
		if ino := inode(t, path); ino != last {
			rewrites, last = rewrites+1, ino
		}
		if got := len(lines(t, path)); got > 2*n {
			t.Fatalf("after %d appends the file holds %d lines, over 2×%d", i+1, got, n)
		}
	}
	// One rewrite per n appends once the file first reaches 2n.
	if want := appends/n - 1; rewrites < want-1 || rewrites > want+1 {
		t.Errorf("%d rewrites over %d appends, want about %d (one per %d)", rewrites, appends, want, n)
	}
}

// A rewrite keeps the newest memoryLimit entries, oldest first, and a
// restart reads them back: /events/recent survives a restart.
func TestCompactionKeepsTheNewestAndARestartReadsThem(t *testing.T) {
	const n = 8
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 * n { // exactly the compaction point
		if err := l.Append("canonical", payload{TS: time.Now().UTC(), Name: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	ls := lines(t, path)
	if len(ls) != n || name(t, ls[0]) != fmt.Sprint(n) || name(t, ls[n-1]) != fmt.Sprint(2*n-1) {
		t.Fatalf("after compaction: %d lines, %q..%q; want %d lines, %d..%d",
			len(ls), name(t, ls[0]), name(t, ls[len(ls)-1]), n, n, 2*n-1)
	}
	l.Close()

	l2, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	got := l2.Recent(n)
	if len(got) != n {
		t.Fatalf("restart: %d recent entries, want %d", len(got), n)
	}
	var p payload
	_ = json.Unmarshal(got[0].Payload, &p)
	if p.Name != fmt.Sprint(2*n-1) {
		t.Errorf("restart: newest is %q, want %d", p.Name, 2*n-1)
	}
}

// A file left by the old byte-capped log (prod's, up to max_size_mb) is
// shrunk once at Open to the newest memoryLimit entries.
func TestOpenShrinksAnOversizedFile(t *testing.T) {
	const n = 8
	path := filepath.Join(t.TempDir(), "events.jsonl")
	var b bytes.Buffer
	for i := range 10 * n {
		raw, _ := json.Marshal(payload{TS: time.Now().UTC(), Name: fmt.Sprint(i)})
		line, _ := json.Marshal(Entry{Timestamp: time.Now().UTC(), Kind: "canonical", Payload: raw})
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ls := lines(t, path)
	if len(ls) != n || name(t, ls[0]) != fmt.Sprint(9*n) {
		t.Fatalf("after Open: %d lines starting %q; want %d starting %d", len(ls), name(t, ls[0]), n, 9*n)
	}
	// And appends carry on from there.
	if err := l.Append("canonical", payload{TS: time.Now().UTC(), Name: "next"}); err != nil {
		t.Fatal(err)
	}
	if ls := lines(t, path); len(ls) != n+1 || name(t, ls[n]) != "next" {
		t.Errorf("after an append: %d lines, last %q", len(ls), name(t, ls[len(ls)-1]))
	}
}

func entryLine(t *testing.T, ts time.Time, name string) []byte {
	t.Helper()
	raw, _ := json.Marshal(payload{TS: ts, Name: name})
	line, err := json.Marshal(Entry{Timestamp: ts, Kind: "canonical", Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}

// tanktemp's review of #110: a line too long for the scanner (one over
// 1 MiB, from the old file or a big payload since) is skipped, never fatal.
// A failed Open runs statehouse with no persistence, and since the file is
// then never compacted, every later restart fails the same way.
func TestOpenSkipsAnOverlongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	now := time.Now().UTC()
	var b bytes.Buffer
	b.Write(entryLine(t, now, "before"))
	b.Write(bytes.Repeat([]byte("x"), 2<<20)) // 2 MiB, one line
	b.WriteByte('\n')
	b.Write(entryLine(t, now, "after"))
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, 72, 8)
	if err != nil {
		t.Fatalf("Open failed on an over-long line: %v", err)
	}
	defer l.Close()
	got := l.Recent(8)
	if len(got) != 2 {
		t.Fatalf("%d entries warmed, want the 2 good ones", len(got))
	}
	var p payload
	_ = json.Unmarshal(got[0].Payload, &p)
	if p.Name != "after" {
		t.Errorf("newest warmed %q, want after", p.Name)
	}
}

// Retention applies at warm-up even when the file is too small to be
// compacted: an expired entry is never served after a restart.
func TestWarmUpDropsExpiredEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	now := time.Now().UTC()
	var b bytes.Buffer
	b.Write(entryLine(t, now.Add(-2*time.Hour), "old"))
	b.Write(entryLine(t, now, "new"))
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, 1, 8) // 1 h retention; 2 lines, so no compaction
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := l.Recent(8)
	if len(got) != 1 {
		t.Fatalf("%d entries served, want only the unexpired one", len(got))
	}
}

// A compaction that fails (a full disk) is not retried on every append,
// which would bring back the per-event cost #108 removed: it waits for
// another memoryLimit appends.
func TestAFailedCompactionBacksOff(t *testing.T) {
	const n = 8
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// Make the temp file impossible to create: a directory in its place.
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	failures := 0
	for i := range 4 * n {
		if err := l.Append("canonical", payload{TS: time.Now().UTC(), Name: fmt.Sprint(i)}); err != nil {
			failures++
		}
	}
	// First attempt at 2n lines, the next n appends later, and so on.
	if failures > 3 {
		t.Errorf("%d appends failed to compact out of %d, want a retry only every %d", failures, 4*n, n)
	}
	if failures == 0 {
		t.Error("no compaction failed: the test doesn't reach its case")
	}
}

// readLine: a final line without a newline is still read, and an
// over-long line is consumed whole so the next line reads cleanly.
func TestReadLine(t *testing.T) {
	in := "a\n" + strings.Repeat("x", 50) + "\nb\nlast"
	r := bufio.NewReaderSize(strings.NewReader(in), 16)
	var got []string
	for {
		line, err := readLine(r, 20)
		if err == io.EOF {
			break
		}
		if errors.Is(err, errLineTooLong) {
			got = append(got, "<long>")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(line))
	}
	if want := "a <long> b last"; strings.Join(got, " ") != want {
		t.Errorf("lines %q, want %q", strings.Join(got, " "), want)
	}
}

// washhouse's review of #110: a crash mid-write leaves a last line with no
// newline. The next append must not be written onto the end of it, which
// would lose that event too.
func TestAPartialLastLineDoesNotSwallowTheNextEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	now := time.Now().UTC()
	var b bytes.Buffer
	b.Write(entryLine(t, now, "one"))
	b.Write(entryLine(t, now, "two"))
	b.WriteString(`{"ts":"2026-12-06T13:00:00Z","kind":"canonical","payl`) // the crash
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, 72, 8)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append("canonical", payload{TS: now, Name: "three"}); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l2, err := Open(path, 72, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	got := l2.Recent(8)
	if len(got) != 3 {
		t.Fatalf("after a restart: %d entries, want 3 (one, two, three)", len(got))
	}
	var p payload
	_ = json.Unmarshal(got[0].Payload, &p)
	if p.Name != "three" {
		t.Errorf("newest %q, want three", p.Name)
	}
}

// #114: after a failed compaction backs off, the next successful one puts
// the threshold back to 2×memoryLimit. Without the reset, one failure would
// leave the file compacting only at the backed-off point for good.
func TestASuccessfulCompactionResetsTheBackOff(t *testing.T) {
	const n = 8
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Open(path, 72, n)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	appendN := func(k int) {
		t.Helper()
		for range k {
			_ = l.Append("canonical", payload{TS: time.Now().UTC(), Name: "x"})
		}
	}
	if err := os.Mkdir(path+".tmp", 0o700); err != nil { // compaction fails
		t.Fatal(err)
	}
	appendN(2 * n) // reaches 2n: fails, backs off to 3n
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	appendN(n) // reaches 3n: succeeds, file back to n lines
	if got := len(lines(t, path)); got != n {
		t.Fatalf("after the retry: %d lines, want %d", got, n)
	}
	// Now the threshold must be 2n again: n more appends reach it.
	appendN(n)
	if got := len(lines(t, path)); got != n {
		t.Errorf("%d lines at 2×%d after a good compaction; the back-off wasn't reset (want a compaction back to %d)", got, n, n)
	}
}

// #114: readLine keeps a line of exactly max bytes and skips one longer,
// with or without the trailing newline (the last line may lack one).
func TestReadLineBoundary(t *testing.T) {
	const max = 32
	exact, over := strings.Repeat("a", max), strings.Repeat("b", max+1)
	for _, c := range []struct {
		name, in string
		want     []string
	}{
		{"exact, newline", exact + "\nz\n", []string{exact, "z"}},
		{"exact, last line", "z\n" + exact, []string{"z", exact}},
		{"over, newline", over + "\nz\n", []string{"<long>", "z"}},
		{"over, last line", "z\n" + over, []string{"z", "<long>"}},
	} {
		r := bufio.NewReaderSize(strings.NewReader(c.in), 16)
		var got []string
		for {
			line, err := readLine(r, max)
			if err == io.EOF {
				break
			}
			if errors.Is(err, errLineTooLong) {
				got = append(got, "<long>")
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, string(line))
		}
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
