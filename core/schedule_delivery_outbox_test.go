package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Regression (SCHEDULE_DELIVERY_TARGETS_DESIGN §4/P0): completion callbacks
// must leave durable delivery work, and a failed or busy session must retry
// without dropping the result or waking the user twice.
func newScheduleDeliveryOutbox(t *testing.T) (*ScheduleManager, *sql.DB) {
	t.Helper()
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	outbox := store.NewSQLiteChatOutbox(db)
	sm := &ScheduleManager{logger: newTestLogger(t), deliveryOutbox: outbox, httpClient: http.DefaultClient}
	return sm, db
}

func deliveryCount(t *testing.T, db *sql.DB, kind string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM chat_outbox WHERE kind = ?`, kind).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", kind, err)
	}
	return count
}

func TestScheduleDeliveryOutbox_DeduplicatesProducers(t *testing.T) {
	sm, db := newScheduleDeliveryOutbox(t)
	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_1", OwnerID: "user_1",
		Target: schemas.DeliverTarget{Mode: "session_current", SessionID: "session_1", OnMissing: "inbox"},
	}
	result := map[string]any{"status": "completed", "summary": "report ready"}
	for i := 0; i < 2; i++ {
		if err := sm.QueueCompletedDelivery(delivery, "task_1", result); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if got := deliveryCount(t, db, scheduleSessionKind); got != 1 {
		t.Fatalf("duplicate completion producers queued %d rows, want 1", got)
	}
	if deliveryCount(t, db, "task_callback") != 0 {
		t.Fatal("schedule marker leaked into the ordinary callback queue")
	}
}

func TestScheduleDeliveryOutbox_WebhookSuccessConfirms(t *testing.T) {
	sm, db := newScheduleDeliveryOutbox(t)
	delivered := 0
	sm.httpClient = &http.Client{Transport: &mockTransport{fn: func(req *http.Request) (*http.Response, error) {
		delivered++
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	}}}
	delivery := schemas.ScheduleDelivery{ScheduleID: "sched_web", Target: schemas.DeliverTarget{
		Mode: "webhook", WebhookURL: "https://192.0.2.1/hook",
	}}
	if err := sm.QueueCompletedDelivery(delivery, "task_web", map[string]any{"status": "completed"}); err != nil {
		t.Fatal(err)
	}
	sm.deliverQueuedResults()
	var status string
	if err := db.QueryRow(`SELECT status FROM chat_outbox WHERE kind = ?`, scheduleWebhookKind).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || delivered != 1 {
		t.Fatalf("status=%s delivered=%d, want delivered/1", status, delivered)
	}
}

func TestScheduleDeliveryOutbox_WebhookFailureRetries(t *testing.T) {
	sm, db := newScheduleDeliveryOutbox(t)
	attempts := 0
	sm.httpClient = &http.Client{Transport: &mockTransport{fn: func(req *http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return &http.Response{StatusCode: 502, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	}}}
	delivery := schemas.ScheduleDelivery{ScheduleID: "sched_retry", Target: schemas.DeliverTarget{
		Mode: "webhook", WebhookURL: "https://192.0.2.1/hook",
	}}
	if err := sm.QueueCompletedDelivery(delivery, "task_retry", map[string]any{"status": "completed"}); err != nil {
		t.Fatal(err)
	}
	sm.deliverQueuedResults()
	var status string
	var count int
	if err := db.QueryRow(`SELECT status, attempts FROM chat_outbox WHERE kind = ?`, scheduleWebhookKind).Scan(&status, &count); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || count != 1 {
		t.Fatalf("after failure status=%s attempts=%d, want pending/1", status, count)
	}
	sm.deliverQueuedResults()
	if err := db.QueryRow(`SELECT status, attempts FROM chat_outbox WHERE kind = ?`, scheduleWebhookKind).Scan(&status, &count); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || count != 2 || attempts != 2 {
		t.Fatalf("after retry status=%s attempts=%d requests=%d", status, count, attempts)
	}
}

func TestScheduleDeliveryOutbox_BusyRetriesAndMissingFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		kind string
	}{
		{name: "busy", err: ErrSessionBusy, kind: scheduleSessionKind},
		{name: "missing", err: ErrSessionMissing, kind: scheduleInboxKind},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, db := newScheduleDeliveryOutbox(t)
			sm.sessionDeliverer = &mockSessionDeliverer{err: tc.err}
			s := &schemas.Schedule{ID: "sched_session", Deliver: schemas.DeliverTarget{
				Mode: "session_current", SessionID: "session_gone", OnMissing: "inbox",
			}}
			if err := sm.QueueCompletedDelivery(scheduleDeliveryFor(s), "task_session", map[string]any{"status": "completed"}); err != nil {
				t.Fatal(err)
			}
			sm.deliverQueuedResults()
			var status string
			if err := db.QueryRow(`SELECT status FROM chat_outbox WHERE kind = ?`, tc.kind).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != "pending" {
				t.Fatalf("status=%s, want durable pending", status)
			}
			if tc.kind == scheduleSessionKind && deliveryCount(t, db, scheduleInboxKind) != 0 {
				t.Fatal("busy session incorrectly downgraded to inbox")
			}
			if tc.kind == scheduleInboxKind && deliveryCount(t, db, scheduleSessionKind) != 1 {
				t.Fatal("fallback consumed or duplicated the original delivery row")
			}
		})
	}
}

func TestScheduleDeliveryOutbox_InboxReadIsOwnerScopedAndNonDestructive(t *testing.T) {
	sm, db := newScheduleDeliveryOutbox(t)
	for _, owner := range []string{"alice", "bob"} {
		delivery := schemas.ScheduleDelivery{ScheduleID: "sched_" + owner, OwnerID: owner,
			Target: schemas.DeliverTarget{Mode: "inbox", SessionID: "session_" + owner}}
		payload, err := json.Marshal(scheduleDeliveryPayload{Delivery: delivery, TaskID: "task_" + owner,
			Result: map[string]any{"status": "completed"}, Reason: "session missing"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sm.deliveryOutbox.Enqueue(context.Background(), store.OutboxItem{
			OwnerID: owner, Kind: scheduleInboxKind, DedupeKey: "schedule_inbox|" + owner, Text: string(payload),
		}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := sm.ListPendingInbox(context.Background(), "alice", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].OwnerID != "alice" || entries[0].TaskID != "task_alice" {
		t.Fatalf("owner inbox = %+v", entries)
	}
	if got := deliveryCount(t, db, scheduleInboxKind); got != 2 {
		t.Fatalf("reading inbox changed pending rows: got %d, want 2", got)
	}
}

type legacyInboxReader struct {
	store.IChatOutbox
}

func (r legacyInboxReader) ListPendingKinds(ctx context.Context, kinds []string, limit int) ([]store.OutboxItem, error) {
	return r.IChatOutbox.(interface {
		ListPendingKinds(context.Context, []string, int) ([]store.OutboxItem, error)
	}).ListPendingKinds(ctx, kinds, limit)
}

// Regression: docs/completed/2026-11-27/OWNER_ISOLATION_SCHEDULE_SESSION_INBOX.md — filtering an
// unscoped page after LIMIT can hide the caller's rows. Owner reads must fail
// closed when the backend cannot scope before pagination; admin/local reads may
// still use the legacy full-page capability.
func TestScheduleDeliveryOutbox_OwnerInboxRequiresScopedReader(t *testing.T) {
	sm, _ := newScheduleDeliveryOutbox(t)
	for _, owner := range []string{"bob", "alice"} {
		delivery := schemas.ScheduleDelivery{ScheduleID: "sched_" + owner, OwnerID: owner,
			Target: schemas.DeliverTarget{Mode: "inbox", SessionID: "session_" + owner}}
		payload, err := json.Marshal(scheduleDeliveryPayload{Delivery: delivery, TaskID: "task_" + owner,
			Result: map[string]any{"status": "completed"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sm.deliveryOutbox.Enqueue(context.Background(), store.OutboxItem{
			OwnerID: owner, Kind: scheduleInboxKind, DedupeKey: "schedule_inbox|" + owner, Text: string(payload),
		}); err != nil {
			t.Fatal(err)
		}
	}
	sm.deliveryOutbox = legacyInboxReader{IChatOutbox: sm.deliveryOutbox}
	if _, err := sm.ListPendingInbox(context.Background(), "alice", 1); err == nil {
		t.Fatal("owner inbox accepted a reader that cannot filter before LIMIT")
	}
	entries, err := sm.ListPendingInboxForScope(context.Background(), "alice", true, 1)
	if err != nil || len(entries) != 1 {
		t.Fatalf("admin/local legacy read = %+v, %v", entries, err)
	}
}

func TestValidatedWebhookDialContext_RejectsDNSRebinding(t *testing.T) {
	original := webhookLookupIP
	t.Cleanup(func() { webhookLookupIP = original })
	lookups := 0
	webhookLookupIP = func(ctx context.Context, network, host string) ([]net.IP, error) {
		lookups++
		if lookups == 1 {
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	if err := validateWebhookURL("https://rebind.example/hook"); err != nil {
		t.Fatalf("public positive control rejected: %v", err)
	}
	conn, err := validatedWebhookDialContext(context.Background(), "tcp", "rebind.example:443")
	if conn != nil {
		conn.Close()
		t.Fatal("dial returned a connection to a rebound private address")
	}
	if err == nil {
		t.Fatal("dial-time DNS rebinding to loopback was accepted")
	}
}

func TestDeliverWebhook_RejectsRedirectToPrivateNetwork(t *testing.T) {
	sm := &ScheduleManager{logger: newTestLogger(t), httpClient: &http.Client{Transport: &mockTransport{
		fn: func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://127.0.0.1/admin"}},
				Body:       http.NoBody,
			}, nil
		},
	}}}
	s := &schemas.Schedule{ID: "sched_redirect", Deliver: schemas.DeliverTarget{
		Mode: "webhook", WebhookURL: "https://192.0.2.1/hook",
	}}
	if err := sm.deliverWebhook(context.Background(), s, map[string]any{}); err == nil {
		t.Fatal("redirect to loopback was accepted")
	}
}

func TestValidateWebhookURL_RejectsLinkLocalAndCredentials(t *testing.T) {
	for _, raw := range []string{
		"https://169.254.169.254/latest",
		"https://[fe80::1]/hook",
		"https://user:password@192.0.2.1/hook",
	} {
		if err := validateWebhookURL(raw); err == nil {
			t.Errorf("validateWebhookURL(%q) unexpectedly succeeded", raw)
		}
	}
}

// Regression for F9-D01/后续验证 未覆盖项: 进程在 terminal durable 写入后、
// producer 入队前崩溃时，启动扫描从终态 task registry 记录补建 outbox。
func TestRecoverScheduleDeliveries_RebuildsFromTerminalTasks(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	outbox := store.NewSQLiteChatOutbox(db)
	tr := store.NewSQLiteTaskBackend(db)
	sm := &ScheduleManager{
		logger:         newTestLogger(t),
		deliveryOutbox: outbox,
		taskRegistry:   tr,
		httpClient:     http.DefaultClient,
	}

	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_recover",
		OwnerID:    "user_recover",
		Target:     schemas.DeliverTarget{Mode: "session_current", SessionID: "session_recover", OnMissing: "inbox"},
	}
	statusData := map[string]any{
		"task_id":      "task_recover",
		"status":       "completed",
		"delivery":     delivery,
		"completed_at": "2026-11-29T10:00:00Z",
	}
	graphJSON, _ := json.Marshal(statusData)
	if err := tr.SaveTask(context.Background(), "task_recover", "completed", graphJSON); err != nil {
		t.Fatalf("SaveTask: %v", err)
	}

	recovered, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil {
		t.Fatalf("RecoverScheduleDeliveries: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("recovered = %d, want 1", recovered)
	}
	if got := deliveryCount(t, db, scheduleSessionKind); got != 1 {
		t.Fatalf("after recovery, outbox rows = %d, want 1", got)
	}

	recovered2, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil {
		t.Fatalf("second RecoverScheduleDeliveries: %v", err)
	}
	if recovered2 != 0 {
		t.Fatalf("second recovery should be idempotent, recovered = %d, want 0", recovered2)
	}
}

func TestRecoverScheduleDeliveries_SkipsNonTerminalAndNoDelivery(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	outbox := store.NewSQLiteChatOutbox(db)
	tr := store.NewSQLiteTaskBackend(db)
	sm := &ScheduleManager{
		logger:         newTestLogger(t),
		deliveryOutbox: outbox,
		taskRegistry:   tr,
		httpClient:     http.DefaultClient,
	}

	runningStatus := map[string]any{"task_id": "task_running", "status": "running"}
	runningJSON, _ := json.Marshal(runningStatus)
	tr.SaveTask(context.Background(), "task_running", "running", runningJSON)

	completedNoDelivery := map[string]any{"task_id": "task_no_delivery", "status": "completed"}
	noDeliveryJSON, _ := json.Marshal(completedNoDelivery)
	tr.SaveTask(context.Background(), "task_no_delivery", "completed", noDeliveryJSON)

	recovered, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil {
		t.Fatalf("RecoverScheduleDeliveries: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("recovered = %d, want 0 (running task and completed task without delivery)", recovered)
	}
}

func TestRecoverScheduleDeliveries_NilSafe(t *testing.T) {
	sm := &ScheduleManager{logger: newTestLogger(t)}
	recovered, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil || recovered != 0 {
		t.Fatalf("nil-safe: recovered=%d err=%v, want 0/nil", recovered, err)
	}
}
