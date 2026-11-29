package washhouse

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/sweeney/common/wire/washhouse"
)

// testdata/wire/*.wire.gz are washhouse's own wire output for its fake-epoch
// fixtures: one "topic payload" line per message, made in the washhouse
// repo at 3011751 with
//
//	washreplay -config testdata/behaviour.example.json -wire testdata/fixtures/NAME.log.gz
//
// tanktemp-reboot-mid-shower.wire.gz is tanktemp's (#99 review): a real
// shower with a synthetic tanktemp restart in it, through washreplay -wire
// the same way, fake-epoch and scrubbed.
//
// washreplay prints no status, so each replay starts with a HEARTBEAT.

type wireMsg struct {
	topic   string
	payload []byte
	ts      time.Time // the payload's timestamp
}

func loadWire(t *testing.T, name string) []wireMsg {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "wire", name+".wire.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(z)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var out []wireMsg
	for sc.Scan() {
		topic, payload, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			t.Fatalf("bad line %q", sc.Text())
		}
		var head struct {
			Timestamp time.Time `json:"timestamp"`
		}
		if err := json.Unmarshal([]byte(payload), &head); err != nil {
			t.Fatal(err)
		}
		out = append(out, wireMsg{topic, []byte(payload), head.Timestamp})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// replay feeds msgs to the rig, with statehouse's clock a second behind each
// message's own time, never going backwards.
func (r *rig) replay(msgs []wireMsg, retained bool) {
	for _, m := range msgs {
		if now := m.ts.Add(time.Second); now.After(r.f.Now()) {
			r.f.set(now)
		}
		r.a.HandleMessage(m.topic, m.payload, retained)
	}
}

type endedDraw struct {
	id         string
	start, end time.Time
}

func drawsEnded(t *testing.T, msgs []wireMsg) []endedDraw {
	var out []endedDraw
	for _, m := range msgs {
		if !strings.HasSuffix(m.topic, "/events") {
			continue
		}
		e, err := wire.DecodeEvent(m.payload)
		if err == nil && e.Event == wire.EventDrawEnded {
			out = append(out, endedDraw{e.DrawEnded.DrawID, e.DrawEnded.StartedAt.Time, e.DrawEnded.EndedAt.Time})
		}
	}
	return out
}

var replayFixtures = []string{"shower-layered", "bath-87", "bath-in-reheat", "taps-small", "creep-evening", "right-bus-lost", "tanktemp-reboot-mid-shower"}

// Every fixture decodes with no refusal, and every draw it ends is presence
// from started_at to ended_at, in one record with draw_ended's figures.
func TestReplayFixtures(t *testing.T) {
	for _, name := range replayFixtures {
		t.Run(name, func(t *testing.T) {
			if testing.Short() && name == "right-bus-lost" {
				t.Skip("46 h of messages; skipped with -short")
			}
			msgs := loadWire(t, name)
			r := newRig(t, msgs[0].ts)
			r.online()
			r.replay(msgs, false)

			// Nothing refused. (A cylinder lost is a real warning: right-bus-lost
			// has one, and most fixtures end with tanktemp's input stopping.)
			for _, w := range r.logs.atLeast(slog.LevelWarn) {
				if w.msg != msgCylinderLost {
					t.Fatalf("warning: %v", w)
				}
			}
			ends := drawsEnded(t, msgs)
			if len(ends) == 0 {
				t.Fatal("fixture has no draws")
			}
			latest := time.Time{}
			for _, d := range ends {
				rec := r.f.record(t, d.id)
				if rec.EndedAt == nil || !rec.EndedAt.Equal(d.end) || !rec.StartedAt.Equal(d.start) {
					t.Errorf("%s: record %v..%v, want %v..%v", d.id, rec.StartedAt, rec.EndedAt, d.start, d.end)
				}
				if _, cut := rec.Meta["closed_by"]; cut || rec.Meta["provisional"] != false {
					t.Errorf("%s: meta %v", d.id, rec.Meta)
				}
				if _, held := r.f.signal(d.id); held {
					t.Errorf("%s still held", d.id)
				}
				// Every clear is at ended_at, never later.
				for _, c := range r.f.clears[d.id] {
					if c.After(d.end) {
						t.Errorf("%s cleared at %v, after ended_at %v", d.id, c, d.end)
					}
				}
				if d.end.After(latest) {
					latest = d.end
				}
			}
			if len(r.f.signals) == 0 && !r.f.last().Equal(latest) {
				t.Errorf("last activity %v, want the last ended_at %v", r.f.last(), latest)
			}
			draws, extras := 0, map[string]int{}
			for _, rec := range r.f.records {
				if rec.Type == signalType {
					draws++
				} else {
					extras[rec.Type]++
				}
			}
			if draws != len(ends)+len(r.f.signals) {
				t.Errorf("draw records = %d, want one per draw (%d ended, %d open)", draws, len(ends), len(r.f.signals))
			}
			for typ := range extras {
				if typ != typeContinuousFlow && typ != typeTankLost {
					t.Errorf("unexpected record type %q", typ)
				}
			}
			if name == "right-bus-lost" && extras[typeTankLost] != 1 {
				t.Errorf("cylinder-lost records = %d, want 1 for the incident", extras[typeTankLost])
			}
			t.Logf("%d draws; %d closed from State first; extras %v", len(ends), r.logs.count(msgDrawCut), extras)
		})
	}
}

// Statehouse restarting mid-draw, on real draw shapes: start a fresh
// adapter from the retained State part-way through each draw, then carry
// on. The draw is held at once from started_at and ends at ended_at.
func TestReplayRestartMidDraw(t *testing.T) {
	for _, name := range []string{"shower-layered", "bath-87", "taps-small", "tanktemp-reboot-mid-shower"} {
		msgs := loadWire(t, name)
		for _, d := range drawsEnded(t, msgs) {
			mid := d.start.Add(d.end.Sub(d.start) / 2)
			// The last State at or before mid that names the draw.
			cut := -1
			for i, m := range msgs {
				if m.ts.After(mid) {
					break
				}
				if strings.HasSuffix(m.topic, "/state") {
					if s, err := wire.DecodeState(m.payload); err == nil && s.ActiveDraw != nil && s.ActiveDraw.DrawID == d.id {
						cut = i
					}
				}
			}
			if cut < 0 {
				continue // too short to have a State mid-draw
			}
			t.Run(name+"/"+d.id, func(t *testing.T) {
				r := newRig(t, msgs[cut].ts.Add(5*time.Second))
				r.status(statusMsg(t, wire.StatusHeartbeat, true, true, msgs[cut].ts.Add(-time.Minute)), true)
				r.state(msgs[cut].payload, true)
				r.mustOpen(d.id, d.start)
				r.replay(msgs[cut+1:], false)
				if rec := r.f.record(t, d.id); rec.EndedAt == nil || !rec.EndedAt.Equal(d.end) {
					t.Errorf("record ended %v, want %v", rec.EndedAt, d.end)
				}
				if _, held := r.f.signal(d.id); held {
					t.Error("still held")
				}
			})
		}
	}
}
