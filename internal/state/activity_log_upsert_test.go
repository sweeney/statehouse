package state

import (
	"fmt"
	"testing"

	"github.com/sweeney/statehouse/internal/model"
)

// Upsert updates a record still in the log, and re-appends the caller's
// copy of one the bounded log has evicted, so an update is never lost.
func TestActivityLogUpsert(t *testing.T) {
	l := newActivityLog()
	mark := func(r *model.ActivityRecord) { r.Type = "updated" }

	// Absent: appended as given, fn not applied.
	l.Upsert(model.ActivityRecord{ID: "a", Type: "new"}, mark)
	if got := l.Recent(0); len(got) != 1 || got[0].Type != "new" {
		t.Fatalf("after create: %+v", got)
	}
	// Present: fn applied in place, the copy ignored, nothing appended.
	l.Upsert(model.ActivityRecord{ID: "a", Type: "ignored"}, mark)
	if got := l.Recent(0); len(got) != 1 || got[0].Type != "updated" {
		t.Fatalf("present record not updated in place: %+v", got)
	}

	for i := 0; i < ActivityLogSize; i++ { // evict "a"
		l.Append(model.ActivityRecord{ID: fmt.Sprint(i)})
	}
	l.Upsert(model.ActivityRecord{ID: "a", Type: "copy"}, mark)
	got := l.Recent(1)
	if got[0].ID != "a" || got[0].Type != "copy" {
		t.Errorf("evicted record not re-appended from the copy: %+v", got[0])
	}
}
