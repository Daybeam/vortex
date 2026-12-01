package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
)

func newTestDB(t *testing.T) (*Store, func()) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "compactor_test.db")
	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	s, err := NewStore(t.TempDir(), t.TempDir(), "", &config.SystemSettings{}, db)
	if err != nil {
		db.Close()
		t.Fatalf("NewStore: %v", err)
	}
	return s, func() { db.Close() }
}

func TestNewStorageCompactorFromSettings_HeadlessDefaults(t *testing.T) {
	c := NewStorageCompactorFromSettings(nil, nil)
	if c.config.TaskHistoryDays != 30 {
		t.Errorf("TaskHistoryDays default = %d, want 30", c.config.TaskHistoryDays)
	}
	if c.config.StagingTTLHours != 168 {
		t.Errorf("StagingTTLHours default = %d, want 168", c.config.StagingTTLHours)
	}
	if c.config.MaxCompletedTasks != 1000 {
		t.Errorf("MaxCompletedTasks default = %d, want 1000", c.config.MaxCompletedTasks)
	}
	if c.config.MaxPromotionAuditLogs != 1000 {
		t.Errorf("MaxPromotionAuditLogs default = %d, want 1000", c.config.MaxPromotionAuditLogs)
	}
	if c.config.AutoVacuumIntervalDays != 7 {
		t.Errorf("AutoVacuumIntervalDays default = %d, want 7", c.config.AutoVacuumIntervalDays)
	}
}

func TestNewStorageCompactorFromSettings_RespectsExplicitValues(t *testing.T) {
	sys := &config.SystemSettings{
		Retention: config.RetentionSettings{
			TaskHistoryDays:        7,
			MaxCompletedTasks:      100,
			MaxPromotionAuditLogs:  50,
			AutoVacuumIntervalDays: 3,
			VacuumOnStartup:        true,
		},
	}
	c := NewStorageCompactorFromSettings(nil, sys)
	if c.config.TaskHistoryDays != 7 {
		t.Errorf("TaskHistoryDays = %d, want 7", c.config.TaskHistoryDays)
	}
	if c.config.MaxCompletedTasks != 100 {
		t.Errorf("MaxCompletedTasks = %d, want 100", c.config.MaxCompletedTasks)
	}
	if c.config.MaxPromotionAuditLogs != 50 {
		t.Errorf("MaxPromotionAuditLogs = %d, want 50", c.config.MaxPromotionAuditLogs)
	}
	if !c.config.VacuumOnStartup {
		t.Error("VacuumOnStartup = false, want true")
	}
}

func TestRunCompaction_PruneOldTasksByDays(t *testing.T) {
	s, cleanup := newTestDB(t)
	defer cleanup()
	db := s.DB

	old := time.Now().AddDate(0, 0, -40).Format("2006-01-02 15:04:05")
	_, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES ('old_task', 'completed', ?)`, old)
	if err != nil {
		t.Fatalf("insert old task: %v", err)
	}
	_, err = db.Exec(`INSERT INTO tasks (task_id, status) VALUES ('fresh_task', 'completed')`)
	if err != nil {
		t.Fatalf("insert fresh task: %v", err)
	}
	_, err = db.Exec(`INSERT INTO task_steps (task_id, step_id) VALUES ('old_task', 's1')`)
	if err != nil {
		t.Fatalf("insert old step: %v", err)
	}
	for _, row := range []struct{ kind, key, task string }{
		{"schedule_session", "schedule_old", "old_task"},
		{"schedule_webhook", "schedule_fresh", "fresh_task"},
		{"task_callback", "chat_old", "old_task"},
	} {
		if _, err := db.Exec(`INSERT INTO chat_outbox (kind, dedupe_key, text, status) VALUES (?, ?, ?, 'delivered')`,
			row.kind, row.key, `{"task_id":"`+row.task+`"}`); err != nil {
			t.Fatalf("insert outbox %s: %v", row.key, err)
		}
	}

	c := NewStorageCompactor(db, RetentionConfig{TaskHistoryDays: 30, MaxCompletedTasks: 1000})
	if err := c.RunCompaction(context.Background()); err != nil {
		t.Fatalf("RunCompaction: %v", err)
	}

	var count int
	// fixes audit T-C17: original swallowed Scan errors — if Scan failed,
	// count stayed 0 and the assertion passed trivially.
	if err := db.QueryRow("SELECT COUNT(*) FROM tasks WHERE task_id = 'old_task'").Scan(&count); err != nil {
		t.Fatalf("query old task count: %v", err)
	}
	if count != 0 {
		t.Error("old task should have been pruned")
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM tasks WHERE task_id = 'fresh_task'").Scan(&count); err != nil {
		t.Fatalf("query fresh task count: %v", err)
	}
	if count != 1 {
		t.Error("fresh task should remain")
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM task_steps WHERE task_id = 'old_task'").Scan(&count); err != nil {
		t.Fatalf("query orphaned steps count: %v", err)
	}
	if count != 0 {
		t.Error("orphaned task_steps should have been cascade-deleted")
	}
	for _, tc := range []struct {
		key  string
		want int
	}{
		{key: "schedule_old", want: 0},
		{key: "schedule_fresh", want: 1},
		{key: "chat_old", want: 1},
	} {
		if err := db.QueryRow("SELECT COUNT(*) FROM chat_outbox WHERE dedupe_key = ?", tc.key).Scan(&count); err != nil {
			t.Fatalf("query outbox %s: %v", tc.key, err)
		}
		if count != tc.want {
			t.Errorf("outbox %s count = %d, want %d", tc.key, count, tc.want)
		}
	}
}

// Regression for F9-D22: task timestamps are written by SQLite CURRENT_TIMESTAMP
// in UTC; formatting a local-time cutoff shifts it on non-UTC hosts and prunes
// tasks before the configured retention boundary.
func TestRunCompaction_UsesUTCCutoffForSQLiteTimestamps(t *testing.T) {
	originalLocal := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = originalLocal })

	s, cleanup := newTestDB(t)
	defer cleanup()
	db := s.DB
	now := time.Now().UTC().Truncate(time.Second)
	cutoff := now.AddDate(0, 0, -30)
	for _, task := range []struct {
		id        string
		updatedAt time.Time
	}{
		{id: "old_task", updatedAt: cutoff.Add(-time.Hour)},
		{id: "boundary_task", updatedAt: cutoff.Add(time.Hour)},
	} {
		if _, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES (?, 'completed', ?)`,
			task.id, task.updatedAt.Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}
	}

	c := NewStorageCompactor(db, RetentionConfig{TaskHistoryDays: 30, MaxCompletedTasks: 1000})
	if err := c.RunCompaction(context.Background()); err != nil {
		t.Fatalf("RunCompaction: %v", err)
	}

	for _, tc := range []struct {
		id   string
		want int
	}{
		{id: "old_task", want: 0},
		{id: "boundary_task", want: 1},
	} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE task_id = ?`, tc.id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != tc.want {
			t.Errorf("%s count = %d, want %d", tc.id, count, tc.want)
		}
	}
}

// Regressions for F9-D18/F9-D19: completed_with_skips and cancelled are
// persisted terminal tasks and must obey the same retention bounds as completed,
// including removal of their schedule outbox dedupe markers after task deletion.
func TestRunCompaction_TerminalStatusesUseTerminalRetention(t *testing.T) {
	for _, status := range []string{"completed_with_skips", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				cfg  RetentionConfig
			}{
				{name: "by age", cfg: RetentionConfig{TaskHistoryDays: 30, MaxCompletedTasks: 1000}},
				{name: "by count", cfg: RetentionConfig{TaskHistoryDays: 0, MaxCompletedTasks: 2}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s, cleanup := newTestDB(t)
					defer cleanup()
					db := s.DB
					old := time.Now().AddDate(0, 0, -40).Format("2006-01-02 15:04:05")
					fresh := time.Now().Format("2006-01-02 15:04:05")
					taskID := "task_terminal_old"
					markerKey := "schedule_terminal_old"

					if _, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES (?, ?, ?)`,
						taskID, status, old); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec(`INSERT INTO chat_outbox (kind, dedupe_key, text, status) VALUES (?, ?, ?, 'delivered')`,
						"schedule_session", markerKey, fmt.Sprintf(`{"task_id":%q}`, taskID)); err != nil {
						t.Fatal(err)
					}
					for i, controlStatus := range []string{"completed", "failed"} {
						updatedAt := fresh
						if tc.name == "by count" && i == 0 {
							updatedAt = time.Now().Add(-time.Minute).Format("2006-01-02 15:04:05")
						}
						if _, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES (?, ?, ?)`,
							fmt.Sprintf("task_control_%d", i), controlStatus, updatedAt); err != nil {
							t.Fatal(err)
						}
					}

					c := NewStorageCompactor(db, tc.cfg)
					if err := c.RunCompaction(context.Background()); err != nil {
						t.Fatalf("RunCompaction: %v", err)
					}

					var count int
					if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE task_id = ?`, taskID).Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count != 0 {
						t.Errorf("old %s task bypassed terminal retention", status)
					}
					if err := db.QueryRow(`SELECT COUNT(*) FROM chat_outbox WHERE dedupe_key = ?`, markerKey).Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count != 0 {
						t.Errorf("schedule dedupe marker outlived its compacted %s task", status)
					}
					if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE task_id LIKE 'task_control_%'`).Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count != 2 {
						t.Errorf("terminal control tasks retained = %d, want 2", count)
					}
				})
			}
		})
	}
}

// Regression for F9-D20: task compaction may remove terminal task history while
// a schedule delivery is still pending or claimed. Only delivered/dropped rows
// are dedupe markers; deleting retryable rows would silently lose the delivery.
func TestRunCompaction_KeepsUndeliveredScheduleOutboxAfterTaskDeletion(t *testing.T) {
	s, cleanup := newTestDB(t)
	defer cleanup()
	db := s.DB
	old := time.Now().AddDate(0, 0, -40).Format("2006-01-02 15:04:05")
	if _, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES ('task_compacted', 'completed', ?)`, old); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		status string
		want   int
	}{
		{status: "pending", want: 1},
		{status: "claimed", want: 1},
		{status: "delivered", want: 0},
		{status: "dropped", want: 0},
	}
	for _, tc := range cases {
		key := "schedule_" + tc.status
		if _, err := db.Exec(`INSERT INTO chat_outbox (kind, dedupe_key, text, status) VALUES (?, ?, ?, ?)`,
			"schedule_webhook", key, `{"task_id":"task_compacted"}`, tc.status); err != nil {
			t.Fatal(err)
		}
	}

	c := NewStorageCompactor(db, RetentionConfig{TaskHistoryDays: 30, MaxCompletedTasks: 1000})
	if err := c.RunCompaction(context.Background()); err != nil {
		t.Fatalf("RunCompaction: %v", err)
	}

	var taskCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE task_id = 'task_compacted'`).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if taskCount != 0 {
		t.Fatal("old task was not compacted")
	}

	for _, tc := range cases {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM chat_outbox WHERE dedupe_key = ?`,
			"schedule_"+tc.status).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != tc.want {
			t.Errorf("schedule outbox %s rows = %d, want %d", tc.status, count, tc.want)
		}
	}

	outbox := NewSQLiteChatOutbox(db)
	items, err := outbox.ClaimPendingKinds(context.Background(), "d20", 1, time.Minute, []string{"schedule_webhook"})
	if err != nil {
		t.Fatalf("claim retained delivery: %v", err)
	}
	if len(items) != 1 || items[0].DedupeKey != "schedule_pending" {
		t.Fatalf("retained pending delivery was not claimable: %+v", items)
	}
	if ok, err := outbox.MarkDelivered(context.Background(), items[0].ID, "d20"); err != nil || !ok {
		t.Fatalf("mark retained delivery delivered: ok=%v err=%v", ok, err)
	}
	if _, err := db.Exec(`UPDATE chat_outbox SET status = 'delivered' WHERE status = 'claimed'`); err != nil {
		t.Fatal(err)
	}
	if err := c.RunCompaction(context.Background()); err != nil {
		t.Fatalf("second RunCompaction: %v", err)
	}
	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM chat_outbox WHERE kind LIKE 'schedule_%'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("terminal schedule markers remained after delivery and compaction: %d", remaining)
	}
}

func TestRunCompaction_FIFOPruneExcessTasks(t *testing.T) {
	s, cleanup := newTestDB(t)
	defer cleanup()
	db := s.DB

	for i := 0; i < 5; i++ {
		ts := time.Now().Add(-time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05")
		_, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES (?, 'completed', ?)`, "task_"+itoa(i), ts)
		if err != nil {
			t.Fatalf("insert task %d: %v", i, err)
		}
	}

	c := NewStorageCompactor(db, RetentionConfig{TaskHistoryDays: 0, MaxCompletedTasks: 2})
	if err := c.RunCompaction(context.Background()); err != nil {
		t.Fatalf("RunCompaction: %v", err)
	}

	var count int
	// fixes audit T-C17: check Scan error.
	if err := db.QueryRow("SELECT COUNT(*) FROM tasks WHERE status = 'completed'").Scan(&count); err != nil {
		t.Fatalf("query completed count: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks after FIFO prune, got %d", count)
	}
}

func TestRunCompaction_KeepsRunningTasks(t *testing.T) {
	s, cleanup := newTestDB(t)
	defer cleanup()
	db := s.DB

	old := time.Now().AddDate(0, 0, -40).Format("2006-01-02 15:04:05")
	if _, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES ('old_running', 'running', ?)`, old); err != nil {
		t.Fatalf("setup insert old_running: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (task_id, status, updated_at) VALUES ('old_completed', 'completed', ?)`, old); err != nil {
		t.Fatalf("setup insert old_completed: %v", err)
	}

	c := NewStorageCompactor(db, RetentionConfig{TaskHistoryDays: 30, MaxCompletedTasks: 1000})
	if err := c.RunCompaction(context.Background()); err != nil {
		t.Fatalf("RunCompaction: %v", err)
	}

	var count int
	// fixes audit T-C17: check Scan errors.
	if err := db.QueryRow("SELECT COUNT(*) FROM tasks WHERE task_id = 'old_running'").Scan(&count); err != nil {
		t.Fatalf("query running task count: %v", err)
	}
	if count != 1 {
		t.Error("running task should NOT be pruned regardless of age")
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM tasks WHERE task_id = 'old_completed'").Scan(&count); err != nil {
		t.Fatalf("query completed task count: %v", err)
	}
	if count != 0 {
		t.Error("old completed task should be pruned")
	}
}

func TestAddPromotionAuditLog_FIFOCapping(t *testing.T) {
	sys := &config.SystemSettings{
		Retention: config.RetentionSettings{MaxPromotionAuditLogs: 3},
	}
	es, err := NewExperienceStore(t.TempDir(), nil, sys, nil, nil)
	if err != nil {
		t.Fatalf("NewExperienceStore: %v", err)
	}

	for i := 0; i < 5; i++ {
		es.AddPromotionAuditLog(PromotionAuditLog{Action: "act_" + itoa(i)})
	}

	if len(es.PromotionAuditLogs) != 3 {
		t.Fatalf("expected 3 logs after capping, got %d", len(es.PromotionAuditLogs))
	}
	if es.PromotionAuditLogs[0].Action != "act_2" {
		t.Errorf("expected oldest surviving log act_2, got %s", es.PromotionAuditLogs[0].Action)
	}
	if es.PromotionAuditLogs[2].Action != "act_4" {
		t.Errorf("expected newest log act_4, got %s", es.PromotionAuditLogs[2].Action)
	}
}

func TestGetMaxPromotionAuditLogs_Default(t *testing.T) {
	es := newTestStore(t)
	if got := es.getMaxPromotionAuditLogs(); got != maxPromotionAuditLogsFallback {
		t.Errorf("default = %d, want %d", got, maxPromotionAuditLogsFallback)
	}
}

func TestGetMaxPromotionAuditLogs_FromSettings(t *testing.T) {
	sys := &config.SystemSettings{
		Retention: config.RetentionSettings{MaxPromotionAuditLogs: 42},
	}
	es, err := NewExperienceStore(t.TempDir(), nil, sys, nil, nil)
	if err != nil {
		t.Fatalf("NewExperienceStore: %v", err)
	}
	if got := es.getMaxPromotionAuditLogs(); got != 42 {
		t.Errorf("from settings = %d, want 42", got)
	}
}
