package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
	"github.com/daybeam/vortex/tools"
)

type scheduleHistoryHub struct {
	h       *APIHandler
	app     *tools.App
	backend store.IScheduleRunHistoryBackend
}

func newScheduleHistoryHub(t *testing.T) *scheduleHistoryHub {
	t.Helper()
	db, err := store.InitDB(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	backend := store.NewSQLiteScheduleRunHistoryBackend(db)
	ss := store.NewScheduleStore(filepath.Join(t.TempDir(), "schedules.json"), nil)
	for _, sch := range []*schemas.Schedule{
		{ID: "alice-sched", OwnerID: "alice", Status: schemas.ScheduleActive, Name: "alice", Type: schemas.ScheduleInterval, Interval: "1h"},
		{ID: "bob-sched", OwnerID: "bob", Status: schemas.ScheduleActive, Name: "bob", Type: schemas.ScheduleInterval, Interval: "1h"},
	} {
		if err := ss.Set(sch); err != nil {
			t.Fatal(err)
		}
	}

	app := &tools.App{
		OwnerIsolation:  true,
		Tier:            tools.TierPublic,
		SStore:          ss,
		ScheduleHistory: backend,
		DB:              db,
	}
	hub := &scheduleHistoryHub{h: &APIHandler{App: app}, app: app, backend: backend}

	now := time.Now().Add(-time.Minute).Truncate(time.Second)
	records := []*schemas.ScheduleRunRecord{
		{ID: "alice-run", ScheduleID: "alice-sched", TaskID: "task-a", Trigger: schemas.ScheduleRunTriggerManual,
			OwnerID: "alice", Status: schemas.ScheduleRunStatusCompleted, StartedAt: now, ResultSummary: "a"},
		{ID: "bob-run", ScheduleID: "bob-sched", TaskID: "task-b", Trigger: schemas.ScheduleRunTriggerScheduled,
			OwnerID: "bob", Status: schemas.ScheduleRunStatusFailed, StartedAt: now.Add(time.Second), Error: "boom"},
	}
	for _, rec := range records {
		if err := backend.Save(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	return hub
}

func historyCtx(owner, tier string) context.Context {
	ctx := context.WithValue(context.Background(), tools.AuthOwnerKey, owner)
	return context.WithValue(ctx, tools.AuthTierKey, tier)
}

func getHistory(t *testing.T, h *APIHandler, ctx context.Context, path string) (*httptest.ResponseRecorder, *schemas.ScheduleRunHistoryResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ScheduleHistoryHandler(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
	var resp schemas.ScheduleRunHistoryResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec, &resp
}

func TestScheduleHistoryHandler_OwnerScope(t *testing.T) {
	hub := newScheduleHistoryHub(t)

	rec, resp := getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history")
	if rec.Code != http.StatusOK {
		t.Fatalf("alice status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resp.Total != 1 || len(resp.Items) != 1 || resp.Items[0].OwnerID != "alice" {
		t.Fatalf("alice got %+v", resp)
	}

	rec, resp = getHistory(t, hub.h, historyCtx("bob", tools.TierPublic), "/api/schedules/history?limit=10&offset=0")
	if rec.Code != http.StatusOK || resp.Total != 1 || len(resp.Items) != 1 || resp.Items[0].OwnerID != "bob" {
		t.Fatalf("bob status=%d got %+v", rec.Code, resp)
	}

	// Admin sees both owners.
	rec, resp = getHistory(t, hub.h, historyCtx("", tools.TierAdmin), "/api/schedules/history")
	if rec.Code != http.StatusOK || resp.Total != 2 || len(resp.Items) != 2 {
		t.Fatalf("admin status=%d got %+v", rec.Code, resp)
	}
	if resp.Items[0].ID != "bob-run" {
		t.Fatalf("want newest first, got %s", resp.Items[0].ID)
	}
}

func TestScheduleHistoryHandler_InvalidTimeIsBadRequest(t *testing.T) {
	hub := newScheduleHistoryHub(t)
	for _, q := range []string{"?from=not-a-time", "?to=2026-11-28", "?from=2026-11-28T00:00:00Z&to=nope"} {
		rec, _ := getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history"+q)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", q, rec.Code, rec.Body.String())
		}
	}
	// Valid RFC3339 still works.
	rec, resp := getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history?from=2020-01-01T00:00:00Z")
	if rec.Code != http.StatusOK || resp.Total != 1 {
		t.Fatalf("valid RFC3339 status=%d got %+v", rec.Code, resp)
	}
}

func TestScheduleHistoryHandler_LimitCapAndDefaults(t *testing.T) {
	hub := newScheduleHistoryHub(t)
	rec, resp := getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history?limit=500&offset=-3")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resp.Limit != 200 || resp.Offset != 0 {
		t.Fatalf("limit/offset = %d/%d, want 200/0", resp.Limit, resp.Offset)
	}
	rec, resp = getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history")
	if rec.Code != http.StatusOK || resp.Limit != 50 || resp.Offset != 0 {
		t.Fatalf("defaults = %+v (status %d)", resp, rec.Code)
	}
}

func TestScheduleHistoryHandler_InvisibleScheduleIs404(t *testing.T) {
	hub := newScheduleHistoryHub(t)
	rec, _ := getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history?schedule_id=bob-sched")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s, want 404", rec.Code, rec.Body.String())
	}
	// A schedule the caller can see returns only that schedule's runs.
	rec, resp := getHistory(t, hub.h, historyCtx("alice", tools.TierPublic), "/api/schedules/history?schedule_id=alice-sched")
	if rec.Code != http.StatusOK || resp.Total != 1 || resp.Items[0].ID != "alice-run" {
		t.Fatalf("visible schedule status=%d got %+v", rec.Code, resp)
	}
}

func TestScheduleHistoryHandler_NilBackendReturnsEmpty(t *testing.T) {
	h := &APIHandler{App: &tools.App{OwnerIsolation: true, Tier: tools.TierPublic, SStore: store.NewScheduleStore(filepath.Join(t.TempDir(), "schedules.json"), nil)}}
	rec, resp := getHistory(t, h, historyCtx("alice", tools.TierPublic), "/api/schedules/history")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resp.Total != 0 || resp.Items == nil || len(resp.Items) != 0 || resp.Limit != 50 {
		t.Fatalf("nil backend must return empty items, got %+v", resp)
	}
}
