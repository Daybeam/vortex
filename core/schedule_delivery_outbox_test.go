package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// Regression for F9-D21: legacy/corrupt-but-valid JSON may omit result or set it
// to null; delivery must normalize it instead of panicking the outbox loop.
func TestScheduleDeliveryOutbox_MissingResultDoesNotPanic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
	}{
		{name: "omitted"},
		{name: "null", result: `,"result":null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, db := newScheduleDeliveryOutbox(t)
			var body struct {
				TaskResult map[string]any `json:"task_result"`
			}
			sm.httpClient = &http.Client{Transport: &mockTransport{fn: func(req *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode webhook: %v", err)
				}
				return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
			}}}
			text := fmt.Sprintf(`{"delivery":{"schedule_id":"sched_legacy","target":{"mode":"webhook","webhook_url":"https://192.0.2.1/hook"}},"task_id":"task_legacy"%s}`, tc.result)
			if _, err := db.Exec(`INSERT INTO chat_outbox (kind, dedupe_key, text, status) VALUES (?, ?, ?, 'pending')`,
				scheduleWebhookKind, "schedule_legacy|task_legacy|schedule_webhook", text); err != nil {
				t.Fatal(err)
			}

			sm.deliverQueuedResults()

			if body.TaskResult["task_id"] != "task_legacy" {
				t.Fatalf("webhook task_id = %v, want task_legacy", body.TaskResult["task_id"])
			}
			var status string
			if err := db.QueryRow(`SELECT status FROM chat_outbox WHERE kind = ?`, scheduleWebhookKind).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != "delivered" {
				t.Fatalf("outbox status = %s, want delivered", status)
			}
		})
	}
}

type claimRecordingOutbox struct {
	store.IChatOutbox
	holder string
	limit  int
	lease  time.Duration
}

func (o *claimRecordingOutbox) ClaimPendingKinds(_ context.Context, holder string, limit int, lease time.Duration, _ []string) ([]store.OutboxItem, error) {
	o.holder, o.limit, o.lease = holder, limit, lease
	return nil, nil
}

// Regression for F9-D17: a batch claim must not leave later rows leased while
// earlier deliveries run, and its holder must distinguish processes on one host.
func TestScheduleDeliveryOutbox_ClaimContractKeepsLeaseLive(t *testing.T) {
	outbox := &claimRecordingOutbox{}
	sm := &ScheduleManager{logger: newTestLogger(t), deliveryOutbox: outbox}
	sm.deliverQueuedResults()
	if outbox.limit != 1 {
		t.Errorf("claim limit = %d, want 1 so unstarted rows are not leased behind a slow send", outbox.limit)
	}
	if outbox.lease < 2*deliveryOpTimeout {
		t.Errorf("claim lease = %s, want at least %s to cover delivery and confirmation", outbox.lease, 2*deliveryOpTimeout)
	}
	if !strings.Contains(outbox.holder, fmt.Sprintf("pid=%d", os.Getpid())) {
		t.Errorf("claim holder = %q, want a process-unique holder", outbox.holder)
	}
}

type blockingSessionDeliverer struct {
	started chan struct{}
	release chan struct{}
}

func (d *blockingSessionDeliverer) DeliverToSession(context.Context, string, string, string, map[string]any) error {
	d.started <- struct{}{}
	<-d.release
	return nil
}

// Regression for F9-D17: while the first send is blocked, no second row may be
// reserved under the same short lease and taken over by another hub.
func TestScheduleDeliveryOutbox_DoesNotLeaseQueuedRowsBehindSlowSend(t *testing.T) {
	sm, db := newScheduleDeliveryOutbox(t)
	deliverer := &blockingSessionDeliverer{started: make(chan struct{}, 2), release: make(chan struct{})}
	sm.sessionDeliverer = deliverer
	delivery := schemas.ScheduleDelivery{ScheduleID: "sched_slow", Target: schemas.DeliverTarget{
		Mode: "session_current", SessionID: "session_1", OnMissing: "inbox",
	}}
	for _, taskID := range []string{"task_slow_1", "task_slow_2"} {
		if err := sm.QueueCompletedDelivery(delivery, taskID, map[string]any{"status": "completed"}); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan struct{})
	go func() {
		sm.deliverQueuedResults()
		close(done)
	}()
	select {
	case <-deliverer.started:
	case <-time.After(5 * time.Second):
		close(deliverer.release)
		<-done
		t.Fatal("first delivery did not start")
	}
	var claimed int
	queryErr := db.QueryRow(`SELECT COUNT(*) FROM chat_outbox WHERE status = 'claimed'`).Scan(&claimed)
	close(deliverer.release)
	<-done
	if queryErr != nil {
		t.Fatal(queryErr)
	}
	if claimed != 1 {
		t.Fatalf("claimed rows while first send was blocked = %d, want 1", claimed)
	}
	sm.deliverQueuedResults()
	var delivered int
	if err := db.QueryRow(`SELECT COUNT(*) FROM chat_outbox WHERE status = 'delivered'`).Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if delivered != 2 {
		t.Fatalf("delivered rows after draining = %d, want 2", delivered)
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

// Regression for F9-D23: special-use ranges are not globally routable and must
// be rejected before a webhook can reach services behind them.
func TestValidateWebhookURL_RejectsSpecialUseRanges(t *testing.T) {
	for _, raw := range []string{
		"https://100.64.0.1/hook",
		"https://198.18.0.1/hook",
		"https://240.0.0.1/hook",
	} {
		if err := validateWebhookURL(raw); err == nil {
			t.Errorf("validateWebhookURL(%q) unexpectedly succeeded", raw)
		}
	}
	if err := validateWebhookURL("https://8.8.8.8/hook"); err != nil {
		t.Errorf("public positive control rejected: %v", err)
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

// Regression for F9-D24: cancelled tasks are terminal and their normal event
// producer can be missed if the process dies after the durable status write.
func TestRecoverScheduleDeliveries_RebuildsCancelledTask(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tr := store.NewSQLiteTaskBackend(db)
	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_cancelled_recover", OwnerID: "user_recover",
		Target: schemas.DeliverTarget{Mode: "session_current", SessionID: "session_recover"},
	}
	graphJSON, err := json.Marshal(map[string]any{
		"task_id": "task_cancelled_recover", "status": "cancelled", "delivery": delivery,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.SaveTask(context.Background(), "task_cancelled_recover", "cancelled", graphJSON); err != nil {
		t.Fatal(err)
	}
	sm := &ScheduleManager{
		logger: newTestLogger(t), deliveryOutbox: store.NewSQLiteChatOutbox(db), taskRegistry: tr,
	}
	recovered, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 1 {
		t.Fatalf("recovered = %d, want 1 for cancelled terminal task", recovered)
	}
}

// An aborted ledger row means a human discarded the task; startup must not
// resurrect a user-visible delivery for it.
func TestRecoverScheduleDeliveries_SkipsAbortedTask(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tr := store.NewSQLiteTaskBackend(db)
	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_aborted_recover", OwnerID: "user_recover",
		Target: schemas.DeliverTarget{Mode: "session_current", SessionID: "session_recover"},
	}
	graphJSON, err := json.Marshal(map[string]any{
		"task_id": "task_aborted_recover", "status": "running", "delivery": delivery,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.SaveTask(context.Background(), "task_aborted_recover", "aborted", graphJSON); err != nil {
		t.Fatal(err)
	}
	sm := &ScheduleManager{
		logger: newTestLogger(t), deliveryOutbox: store.NewSQLiteChatOutbox(db), taskRegistry: tr,
	}
	recovered, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 0 {
		t.Fatalf("recovered = %d, want 0 for discarded task", recovered)
	}
}

// Regression for F9-D15: startup recovery scanned only the newest 1000 tasks.
func TestRecoverScheduleDeliveries_ScansBeyondNewest1000(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_recover_old",
		OwnerID:    "user_recover",
		Target:     schemas.DeliverTarget{Mode: "session_current", SessionID: "session_recover", OnMissing: "inbox"},
	}
	graphJSON, err := json.Marshal(map[string]any{
		"task_id": "task_recover_old", "status": "completed", "delivery": delivery,
	})
	if err != nil {
		t.Fatal(err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO tasks (task_id, status, graph_json, updated_at) VALUES (?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := 0; i < 1000; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("task_fresh_%04d", i), "running", []byte(`{}`), "2026-11-30 10:00:00"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stmt.Exec("task_recover_old", "completed", graphJSON, "2000-01-01 00:00:00"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	sm := &ScheduleManager{
		logger:         newTestLogger(t),
		deliveryOutbox: store.NewSQLiteChatOutbox(db),
		taskRegistry:   store.NewSQLiteTaskBackend(db),
	}
	recovered, err := sm.RecoverScheduleDeliveries(context.Background())
	if err != nil {
		t.Fatalf("RecoverScheduleDeliveries: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("recovered = %d, want 1 for the terminal task older than the 1000-task scan window", recovered)
	}
	if got := deliveryCount(t, db, scheduleSessionKind); got != 1 {
		t.Fatalf("after recovery, outbox rows = %d, want 1", got)
	}
}

// Regression for F9-D16: purging delivered rows must not erase schedule dedupe.
func TestRecoverScheduleDeliveries_DoesNotRequeueAfterOutboxPurge(t *testing.T) {
	sm, db := newScheduleDeliveryOutbox(t)
	sm.SetTaskRegistry(store.NewSQLiteTaskBackend(db))
	ctx := context.Background()
	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_recover_purge",
		OwnerID:    "user_recover",
		Target:     schemas.DeliverTarget{Mode: "session_current", SessionID: "session_recover"},
	}
	graphJSON, err := json.Marshal(map[string]any{
		"task_id": "task_recover_purge", "status": "completed", "delivery": delivery,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.taskRegistry.SaveTask(ctx, "task_recover_purge", "completed", graphJSON); err != nil {
		t.Fatal(err)
	}
	if recovered, err := sm.RecoverScheduleDeliveries(ctx); err != nil || recovered != 1 {
		t.Fatalf("initial recovery: recovered=%d err=%v", recovered, err)
	}

	items, err := sm.deliveryOutbox.ClaimPendingKinds(ctx, "hub-A", 10, time.Minute, []string{scheduleSessionKind})
	if err != nil || len(items) != 1 {
		t.Fatalf("claim schedule delivery: items=%v err=%v", items, err)
	}
	if confirmed, err := sm.deliveryOutbox.MarkDelivered(ctx, items[0].ID, "hub-A"); err != nil || !confirmed {
		t.Fatalf("mark schedule delivered: confirmed=%v err=%v", confirmed, err)
	}
	purged, err := sm.deliveryOutbox.Purge(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if purged != 0 {
		t.Fatalf("Purge removed %d schedule dedupe rows, want 0", purged)
	}
	if recovered, err := sm.RecoverScheduleDeliveries(ctx); err != nil || recovered != 0 {
		t.Fatalf("recovery after purge: recovered=%d err=%v, want 0", recovered, err)
	}
	if got := deliveryCount(t, db, scheduleSessionKind); got != 1 {
		t.Fatalf("schedule outbox rows after purge = %d, want 1", got)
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

type concurrentRecoveryRegistry struct {
	store.TaskRegistry
	db      *sql.DB
	target  string
	updated bool
}

func (r *concurrentRecoveryRegistry) advanceTarget(ctx context.Context, updatedAt string) error {
	if r.updated {
		return nil
	}
	r.updated = true
	_, err := r.db.ExecContext(ctx, `UPDATE tasks SET status='completed', updated_at=? WHERE task_id=?`, updatedAt, r.target)
	return err
}

func (r *concurrentRecoveryRegistry) ListTasksAfter(ctx context.Context, afterUpdatedAt, afterTaskID string, limit int) ([]store.TaskRow, error) {
	rows, err := r.TaskRegistry.ListTasksAfter(ctx, afterUpdatedAt, afterTaskID, limit)
	if err == nil && len(rows) == limit {
		err = r.advanceTarget(ctx, rows[len(rows)-1].UpdatedAt)
	}
	return rows, err
}

func (r *concurrentRecoveryRegistry) ListTasksByTaskIDAfter(ctx context.Context, afterTaskID string, limit int) ([]store.TaskRow, error) {
	rows, err := r.TaskRegistry.(store.TaskIDLister).ListTasksByTaskIDAfter(ctx, afterTaskID, limit)
	if err == nil && len(rows) == limit {
		err = r.advanceTarget(ctx, rows[len(rows)-1].UpdatedAt)
	}
	return rows, err
}

// Regression for F9-D26: second-resolution update timestamps can move a row
// before an (updated_at, task_id) cursor while a recovery scan is paginating.
func TestRecoverScheduleDeliveries_ConcurrentUpdateDoesNotSkipTask(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	delivery := schemas.ScheduleDelivery{
		ScheduleID: "sched_cursor_probe", OwnerID: "user_recover",
		Target: schemas.DeliverTarget{Mode: "session_current", SessionID: "session_recover"},
	}
	graphJSON, _ := json.Marshal(map[string]any{"task_id": "z_target", "status": "completed", "delivery": delivery})
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO tasks (task_id, status, graph_json, updated_at) VALUES (?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := 0; i < 500; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("m%04d", i+500), "running", []byte(`{}`), "2026-11-30 12:00:00"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stmt.Exec("z_target", "completed", graphJSON, "2000-01-01 00:00:00"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	registry := &concurrentRecoveryRegistry{TaskRegistry: store.NewSQLiteTaskBackend(db), db: db, target: "z_target"}
	sm := &ScheduleManager{logger: newTestLogger(t), deliveryOutbox: store.NewSQLiteChatOutbox(db), taskRegistry: registry}
	recovered, err := sm.RecoverScheduleDeliveries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !registry.updated {
		t.Fatal("probe did not update the target during pagination")
	}
	if recovered != 1 {
		t.Fatalf("single recovery scan recovered %d deliveries, want 1", recovered)
	}
}
