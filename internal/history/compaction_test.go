package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
