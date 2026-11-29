package tools

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// The bridge delegates GET /api/schedules/history to this action, so it must
// return the same shape and enforce the same owner scope as the REST handler.
func TestScheduleHistoryAction_OwnerScopeAndShape(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	backend := store.NewSQLiteScheduleRunHistoryBackend(db)
	ss := store.NewScheduleStore(filepath.Join(t.TempDir(), "schedules.json"), nil)
	for _, sch := range []*schemas.Schedule{
		{ID: "alice-sched", OwnerID: "alice", Name: "alice", Type: schemas.ScheduleInterval, Interval: "1h"},
		{ID: "bob-sched", OwnerID: "bob", Name: "bob", Type: schemas.ScheduleInterval, Interval: "1h"},
	} {
		if err := ss.Set(sch); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Add(-time.Minute)
	for _, rec := range []*schemas.ScheduleRunRecord{
		{ID: "a", ScheduleID: "alice-sched", OwnerID: "alice", Status: schemas.ScheduleRunStatusCompleted, StartedAt: now},
		{ID: "b", ScheduleID: "bob-sched", OwnerID: "bob", Status: schemas.ScheduleRunStatusFailed, StartedAt: now.Add(time.Second)},
	} {
		if err := backend.Save(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}

	app := &App{Tier: TierPublic, OwnerIsolation: true, SStore: ss, ScheduleHistory: backend}
	registerScheduleSubsystem(app)
	ctx := context.WithValue(context.Background(), AuthTierKey, TierPublic)
	ctx = context.WithValue(ctx, AuthOwnerKey, "alice")

	out, err := registry.Invoke(ctx, app, "schedule", "history", map[string]any{"limit": "10", "offset": "0"})
	if err != nil {
		t.Fatal(err)
	}
	resp, ok := out.(*schemas.ScheduleRunHistoryResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", out)
	}
	if resp.Total != 1 || len(resp.Items) != 1 || resp.Items[0].ID != "a" || resp.Limit != 10 {
		t.Fatalf("history action = %+v", resp)
	}
	if _, err := registry.Invoke(ctx, app, "schedule", "history", map[string]any{"from": "bad"}); err == nil {
		t.Fatal("invalid RFC3339 must fail")
	}
	if _, err := registry.Invoke(ctx, app, "schedule", "history", map[string]any{"schedule_id": "bob-sched"}); err == nil {
		t.Fatal("invisible schedule must be denied")
	}
}
