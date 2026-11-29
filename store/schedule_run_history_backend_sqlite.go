package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/daybeam/vortex/schemas"
)

// ScheduleRunHistoryFilter is the storage-level query for schedule runs.
// IncludeAll is the admin / no-isolation escape hatch: when false the query is
// confined to OwnerID, so a caller can never enumerate another owner's runs.
type ScheduleRunHistoryFilter struct {
	ScheduleID string
	Trigger    string
	Status     string
	OwnerID    string
	IncludeAll bool
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

// IScheduleRunHistoryBackend is the persistence seam used by both the
// ScheduleManager (writes) and the API / MCP action (reads). Nil in file mode.
type IScheduleRunHistoryBackend interface {
	Save(ctx context.Context, rec *schemas.ScheduleRunRecord) error
	Finish(ctx context.Context, id, status, errText, resultSummary string, finishedAt time.Time) error
	List(ctx context.Context, filter ScheduleRunHistoryFilter) ([]*schemas.ScheduleRunRecord, int, error)
}

type SQLiteScheduleRunHistoryBackend struct {
	db *sql.DB
}

func NewSQLiteScheduleRunHistoryBackend(db *sql.DB) *SQLiteScheduleRunHistoryBackend {
	return &SQLiteScheduleRunHistoryBackend{db: db}
}

const scheduleHistoryWriteTimeout = 5 * time.Second

func (b *SQLiteScheduleRunHistoryBackend) Save(ctx context.Context, rec *schemas.ScheduleRunRecord) error {
	if rec == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, scheduleHistoryWriteTimeout)
	defer cancel()

	var finishedAt any
	if rec.FinishedAt != nil {
		finishedAt = *rec.FinishedAt
	}
	_, err := b.db.ExecContext(ctx, `
		INSERT INTO schedule_run_history
			(id, schedule_id, task_id, trigger, owner_id, status, started_at, finished_at, duration_ms, error, result_summary, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rec.ID, rec.ScheduleID, rec.TaskID, rec.Trigger, rec.OwnerID, rec.Status,
		rec.StartedAt, finishedAt, rec.DurationMS, rec.Error, rec.ResultSummary, time.Now())
	return err
}

// Finish closes a run only while it is still running. The WHERE status='running'
// guard makes repeated / racing calls idempotent: a cancelled or completed
// record can never be overwritten by a late task result.
func (b *SQLiteScheduleRunHistoryBackend) Finish(ctx context.Context, id, status, errText, resultSummary string, finishedAt time.Time) error {
	if id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, scheduleHistoryWriteTimeout)
	defer cancel()

	// Read the stored start time so duration is computed from the persisted
	// value rather than from a caller-supplied guess.
	var startedAt time.Time
	err := b.db.QueryRowContext(ctx, `SELECT started_at FROM schedule_run_history WHERE id = ?`, id).Scan(&startedAt)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	duration := finishedAt.Sub(startedAt).Milliseconds()
	if duration < 0 {
		duration = 0
	}

	_, err = b.db.ExecContext(ctx, `
		UPDATE schedule_run_history
		SET status = ?, finished_at = ?, duration_ms = ?, error = ?, result_summary = ?
		WHERE id = ? AND status = ?
	`, status, finishedAt, duration, errText, resultSummary, id, schemas.ScheduleRunStatusRunning)
	return err
}

func (b *SQLiteScheduleRunHistoryBackend) List(ctx context.Context, filter ScheduleRunHistoryFilter) ([]*schemas.ScheduleRunRecord, int, error) {
	where := []string{"1=1"}
	args := make([]any, 0, 8)
	if !filter.IncludeAll {
		where = append(where, "owner_id = ?")
		args = append(args, filter.OwnerID)
	}
	if filter.ScheduleID != "" {
		where = append(where, "schedule_id = ?")
		args = append(args, filter.ScheduleID)
	}
	if filter.Trigger != "" {
		where = append(where, "trigger = ?")
		args = append(args, filter.Trigger)
	}
	if filter.Status != "" {
		where = append(where, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.From != nil {
		where = append(where, "started_at >= ?")
		args = append(args, *filter.From)
	}
	if filter.To != nil {
		where = append(where, "started_at <= ?")
		args = append(args, *filter.To)
	}
	clause := strings.Join(where, " AND ")

	ctx, cancel := context.WithTimeout(ctx, scheduleHistoryWriteTimeout)
	defer cancel()

	var total int
	if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedule_run_history WHERE `+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	queryArgs := append(append([]any{}, args...), limit, offset)

	rows, err := b.db.QueryContext(ctx, `
		SELECT id, schedule_id, task_id, trigger, owner_id, status, started_at, finished_at, duration_ms, error, result_summary
		FROM schedule_run_history
		WHERE `+clause+`
		ORDER BY started_at DESC
		LIMIT ? OFFSET ?
	`, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items := make([]*schemas.ScheduleRunRecord, 0)
	for rows.Next() {
		var rec schemas.ScheduleRunRecord
		var taskID, trigger, ownerID, status, errText, summary sql.NullString
		var finishedAt sql.NullTime
		if err := rows.Scan(&rec.ID, &rec.ScheduleID, &taskID, &trigger, &ownerID, &status,
			&rec.StartedAt, &finishedAt, &rec.DurationMS, &errText, &summary); err != nil {
			return nil, 0, err
		}
		rec.TaskID = taskID.String
		rec.Trigger = trigger.String
		rec.OwnerID = ownerID.String
		rec.Status = status.String
		rec.Error = errText.String
		rec.ResultSummary = summary.String
		if finishedAt.Valid {
			t := finishedAt.Time
			rec.FinishedAt = &t
		}
		items = append(items, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}
