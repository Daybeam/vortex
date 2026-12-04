package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

const maxWakeAttempts = 5
const defaultWakeLease = 60 * time.Second

type SQLiteWakeStore struct {
	db *sql.DB
}

func NewSQLiteWakeStore(db *sql.DB) *SQLiteWakeStore {
	return &SQLiteWakeStore{db: db}
}

var _ IWakeStore = (*SQLiteWakeStore)(nil)

func (w *SQLiteWakeStore) EnqueueWake(ctx context.Context, item WakeQueueItem) (bool, error) {
	payloadJSON, err := json.Marshal(item.Payload)
	if err != nil {
		return false, err
	}
	res, err := w.db.ExecContext(ctx, `
		INSERT INTO wake_queue (session_id, task_id, reason, text, payload_json, dedupe_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(dedupe_key) DO NOTHING
	`, item.SessionID, item.TaskID, item.Reason, item.Text, string(payloadJSON), item.DedupeKey, time.Now().UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

const wakeClaimablePredicate = `(status = 'pending' OR (status = 'claimed' AND claim_expires_at < ?)) AND attempts < ?`

func (w *SQLiteWakeStore) ClaimPendingWake(ctx context.Context, holder string, limit int, lease time.Duration) ([]WakeQueueItem, error) {
	if limit <= 0 {
		limit = 1
	}
	if lease <= 0 {
		lease = defaultWakeLease
	}
	now := time.Now().Unix()

	if _, err := w.db.ExecContext(ctx, `
		UPDATE wake_queue SET status = 'dropped', last_error = 'attempts exhausted'
		WHERE attempts >= ? AND (status = 'pending' OR (status = 'claimed' AND claim_expires_at < ?))
	`, maxWakeAttempts, now); err != nil {
		return nil, err
	}

	args := []any{holder, now + int64(lease.Seconds()), now, maxWakeAttempts, limit, now, maxWakeAttempts}
	rows, err := w.db.QueryContext(ctx, `
		UPDATE wake_queue
		SET status = 'claimed', claim_holder = ?, claim_expires_at = ?, attempts = attempts + 1
		WHERE id IN (
			SELECT id FROM wake_queue
			WHERE `+wakeClaimablePredicate+`
			ORDER BY id LIMIT ?
		)
		AND `+wakeClaimablePredicate+`
		RETURNING id, session_id, task_id, reason, text, payload_json, dedupe_key, attempts, created_at
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []WakeQueueItem
	for rows.Next() {
		var item WakeQueueItem
		var payloadJSON string
		var createdAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.SessionID, &item.TaskID, &item.Reason,
			&item.Text, &payloadJSON, &item.DedupeKey, &item.Attempts, &createdAt); err != nil {
			return out, err
		}
		if err := json.Unmarshal([]byte(payloadJSON), &item.Payload); err != nil {
			return out, err
		}
		item.CreatedAt = createdAt.Time
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

func (w *SQLiteWakeStore) MarkWakeDelivered(ctx context.Context, id int64, holder string) (bool, error) {
	res, err := w.db.ExecContext(ctx, `
		UPDATE wake_queue SET status = 'delivered', delivered_at = ?, claim_expires_at = 0, last_error = ''
		WHERE id = ? AND status = 'claimed' AND claim_holder = ?
	`, time.Now().UTC(), id, holder)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (w *SQLiteWakeStore) MarkWakeDeliveredByDedupeKey(ctx context.Context, dedupeKey string) error {
	_, err := w.db.ExecContext(ctx, `
		UPDATE wake_queue SET status = 'delivered', delivered_at = ?, claim_expires_at = 0, last_error = ''
		WHERE dedupe_key = ? AND status IN ('pending', 'claimed')
	`, time.Now().UTC(), dedupeKey)
	return err
}

func (w *SQLiteWakeStore) MarkWakeFailed(ctx context.Context, id int64, holder, reason string) error {
	_, err := w.db.ExecContext(ctx, `
		UPDATE wake_queue
		SET status = CASE WHEN attempts >= ? THEN 'dropped' ELSE 'pending' END,
		    claim_holder = '', claim_expires_at = 0, last_error = ?
		WHERE id = ? AND status = 'claimed' AND claim_holder = ?
	`, maxWakeAttempts, reason, id, holder)
	return err
}

func (w *SQLiteWakeStore) ListPendingWake(ctx context.Context, limit int) ([]WakeQueueItem, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := w.db.QueryContext(ctx, `
		SELECT id, session_id, task_id, reason, text, payload_json, dedupe_key, attempts, created_at
		FROM wake_queue WHERE status = 'pending'
		ORDER BY id LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WakeQueueItem
	for rows.Next() {
		var item WakeQueueItem
		var payloadJSON string
		var createdAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.SessionID, &item.TaskID, &item.Reason,
			&item.Text, &payloadJSON, &item.DedupeKey, &item.Attempts, &createdAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payloadJSON), &item.Payload); err != nil {
			return nil, err
		}
		item.CreatedAt = createdAt.Time
		out = append(out, item)
	}
	return out, rows.Err()
}

func (w *SQLiteWakeStore) PurgeWakeQueue(ctx context.Context, before time.Time) (int, error) {
	res, err := w.db.ExecContext(ctx, `
		DELETE FROM wake_queue
		WHERE status IN ('delivered', 'dropped')
		  AND created_at < ?
	`, before.UTC())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

func (w *SQLiteWakeStore) GetWakeState(ctx context.Context, taskID string) (*WakeStateRecord, error) {
	var rec WakeStateRecord
	var lastWake sql.NullTime
	err := w.db.QueryRowContext(ctx, `
		SELECT task_id, total, last_wake FROM wake_state WHERE task_id = ?
	`, taskID).Scan(&rec.TaskID, &rec.Total, &lastWake)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.LastWake = lastWake.Time
	return &rec, nil
}

func (w *SQLiteWakeStore) SaveWakeState(ctx context.Context, taskID string, total int, lastWake time.Time) error {
	_, err := w.db.ExecContext(ctx, `
		INSERT INTO wake_state (task_id, total, last_wake, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET total = excluded.total, last_wake = excluded.last_wake, updated_at = excluded.updated_at
	`, taskID, total, lastWake.UTC(), time.Now().UTC())
	return err
}

func (w *SQLiteWakeStore) DeleteWakeState(ctx context.Context, taskID string) error {
	_, err := w.db.ExecContext(ctx, `DELETE FROM wake_state WHERE task_id = ?`, taskID)
	return err
}
