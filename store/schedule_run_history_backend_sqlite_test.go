package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/schemas"
)

func newTestHistoryBackend(t *testing.T) *SQLiteScheduleRunHistoryBackend {
	t.Helper()
	db, err := InitDB(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewSQLiteScheduleRunHistoryBackend(db)
}

func TestScheduleRunHistory_SaveAndFinishIdempotent(t *testing.T) {
	ctx := context.Background()
	b := newTestHistoryBackend(t)
	started := time.Now().Add(-3 * time.Second).Truncate(time.Second)
	finished := started.Add(3 * time.Second)

	rec := &schemas.ScheduleRunRecord{
		ID: "run-1", ScheduleID: "sch-1", TaskID: "task-1",
		Trigger: schemas.ScheduleRunTriggerScheduled, OwnerID: "alice",
		Status: schemas.ScheduleRunStatusRunning, StartedAt: started,
	}
	if err := b.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}

	items, total, err := b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("after Save total=%d items=%d err=%v", total, len(items), err)
	}
	if items[0].Status != schemas.ScheduleRunStatusRunning || items[0].FinishedAt != nil {
		t.Fatalf("running record wrong: %+v", items[0])
	}

	if err := b.Finish(ctx, "run-1", schemas.ScheduleRunStatusCompleted, "", "all good", finished); err != nil {
		t.Fatal(err)
	}
	items, _, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true})
	got := items[0]
	if got.Status != schemas.ScheduleRunStatusCompleted {
		t.Fatalf("status = %q, want completed", got.Status)
	}
	if got.FinishedAt == nil || !got.FinishedAt.Equal(finished) {
		t.Fatalf("finished_at = %v, want %v", got.FinishedAt, finished)
	}
	if got.DurationMS != 3000 {
		t.Fatalf("duration_ms = %d, want 3000", got.DurationMS)
	}
	if got.ResultSummary != "all good" || got.Error != "" {
		t.Fatalf("summary/error = %q/%q", got.ResultSummary, got.Error)
	}

	// Late duplicate Finish (e.g. cancel arriving after a terminal result)
	// must not overwrite the completed record.
	if err := b.Finish(ctx, "run-1", schemas.ScheduleRunStatusCancelled, "late cancel", "late", finished.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	items, _, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true})
	got = items[0]
	if got.Status != schemas.ScheduleRunStatusCompleted || got.Error != "" || got.ResultSummary != "all good" {
		t.Fatalf("Finish was not idempotent: %+v", got)
	}

	// Finishing an unknown run is a no-op, not an error.
	if err := b.Finish(ctx, "does-not-exist", schemas.ScheduleRunStatusFailed, "x", "", finished); err != nil {
		t.Fatalf("Finish on unknown id: %v", err)
	}
}

func TestScheduleRunHistory_ListOwnerFiltersAndPaging(t *testing.T) {
	ctx := context.Background()
	b := newTestHistoryBackend(t)
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)

	records := []*schemas.ScheduleRunRecord{
		{ID: "r1", ScheduleID: "s1", Trigger: schemas.ScheduleRunTriggerScheduled, Status: schemas.ScheduleRunStatusCompleted, OwnerID: "alice", StartedAt: base},
		{ID: "r2", ScheduleID: "s1", Trigger: schemas.ScheduleRunTriggerManual, Status: schemas.ScheduleRunStatusFailed, OwnerID: "alice", StartedAt: base.Add(time.Minute)},
		{ID: "r3", ScheduleID: "s2", Trigger: schemas.ScheduleRunTriggerScheduled, Status: schemas.ScheduleRunStatusCompleted, OwnerID: "bob", StartedAt: base.Add(2 * time.Minute)},
		{ID: "r4", ScheduleID: "s3", Trigger: schemas.ScheduleRunTriggerScheduled, Status: schemas.ScheduleRunStatusSubmitFailed, OwnerID: "bob", StartedAt: base.Add(3 * time.Minute)},
	}
	for _, rec := range records {
		if err := b.Save(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// Owner scoping: alice sees only alice's rows; unrestricted sees all.
	items, total, err := b.List(ctx, ScheduleRunHistoryFilter{OwnerID: "alice"})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("alice list total=%d items=%d err=%v", total, len(items), err)
	}
	for _, it := range items {
		if it.OwnerID != "alice" {
			t.Fatalf("owner leak: %+v", it)
		}
	}
	_, total, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true})
	if total != 4 {
		t.Fatalf("includeAll total = %d, want 4", total)
	}

	// Negative assertion: an unknown owner sees nothing.
	items, total, _ = b.List(ctx, ScheduleRunHistoryFilter{OwnerID: "carol"})
	if total != 0 || len(items) != 0 {
		t.Fatalf("carol should see no rows, got total=%d items=%d", total, len(items))
	}

	// Trigger + status + schedule_id filtering.
	items, total, err = b.List(ctx, ScheduleRunHistoryFilter{
		IncludeAll: true, ScheduleID: "s1", Trigger: schemas.ScheduleRunTriggerManual,
		Status: schemas.ScheduleRunStatusFailed,
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != "r2" {
		t.Fatalf("filtered list total=%d items=%+v err=%v", total, items, err)
	}
	items, total, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true, Status: schemas.ScheduleRunStatusCompleted})
	if total != 2 || len(items) != 2 {
		t.Fatalf("status filter total=%d items=%d", total, len(items))
	}

	// Time window: inclusive both ends, base+1m only.
	from, to := base.Add(30*time.Second), base.Add(90*time.Second)
	items, total, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true, From: &from, To: &to})
	if total != 1 || len(items) != 1 || items[0].ID != "r2" {
		t.Fatalf("time window total=%d items=%+v", total, items)
	}

	// ORDER BY started_at DESC with LIMIT/OFFSET; total stays unfiltered by page.
	items, total, err = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true, Limit: 2, Offset: 1})
	if err != nil || total != 4 || len(items) != 2 {
		t.Fatalf("paging total=%d items=%d err=%v", total, len(items), err)
	}
	if items[0].ID != "r3" || items[1].ID != "r2" {
		t.Fatalf("wrong page order: %s, %s", items[0].ID, items[1].ID)
	}
	items, _, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true, Limit: 500})
	if len(items) != 4 {
		t.Fatalf("limit must be capped at 200, got %d items", len(items))
	}
	items, _, _ = b.List(ctx, ScheduleRunHistoryFilter{IncludeAll: true, Limit: 2, Offset: -5})
	if len(items) != 2 || items[0].ID != "r4" {
		t.Fatalf("negative offset must clamp to 0, got %+v", items)
	}
}

func TestScheduleRunHistory_SaveSubmitFailed(t *testing.T) {
	ctx := context.Background()
	b := newTestHistoryBackend(t)
	started := time.Now().Add(-time.Second).Truncate(time.Second)
	finished := started.Add(time.Second)
	rec := &schemas.ScheduleRunRecord{
		ID: "submit-fail", ScheduleID: "sch-1", TaskID: "",
		Trigger: schemas.ScheduleRunTriggerManual, OwnerID: "alice",
		Status: schemas.ScheduleRunStatusSubmitFailed, StartedAt: started,
		FinishedAt: &finished, DurationMS: 1000, Error: "submit exploded",
	}
	if err := b.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	items, total, err := b.List(ctx, ScheduleRunHistoryFilter{OwnerID: "alice", Status: schemas.ScheduleRunStatusSubmitFailed})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("submit_failed lookup total=%d items=%d err=%v", total, len(items), err)
	}
	got := items[0]
	if got.TaskID != "" || got.Error != "submit exploded" || got.DurationMS != 1000 || got.FinishedAt == nil {
		t.Fatalf("submit_failed record wrong: %+v", got)
	}
}
