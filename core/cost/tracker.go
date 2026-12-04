package cost

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

type CostTracker struct {
	db *sql.DB
}

type CostRecord struct {
	Timestamp        time.Time
	Model            string
	TaskID           string
	StepID           string
	InputTokens      int
	OutputTokens     int
	CacheWriteTokens int
	CacheReadTokens  int
}

func NewCostTracker(dbPath string) (*CostTracker, error) {
	if dbPath == "" {
		return nil, nil
	}
	dir := filepath.Dir(dbPath)
	if dir != "." && dir != "" {
		os.MkdirAll(dir, 0755)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("cost_tracker: open db: %w", err)
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("cost_tracker: ping: %w", err)
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS cost_records (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		ts         TEXT    NOT NULL,
		model      TEXT    NOT NULL,
		task_id    TEXT    NOT NULL,
		step_id    TEXT    NOT NULL,
		input_tokens  INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens  INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("cost_tracker: create table: %w", err)
	}
	if err := ensureCostLedgerColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("cost_tracker: migrate table: %w", err)
	}
	return &CostTracker{db: db}, nil
}

func ensureCostLedgerColumns(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(cost_records)`)
	if err != nil {
		return err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, column := range []string{"cache_write_tokens", "cache_read_tokens"} {
		if !columns[column] {
			if _, err := db.Exec(`ALTER TABLE cost_records ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
	}
	return nil
}

func (ct *CostTracker) Record(model, taskID, stepID string, inputTokens, outputTokens, cacheWriteTokens, cacheReadTokens int) error {
	if ct == nil || ct.db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := ct.db.ExecContext(ctx,
		`INSERT INTO cost_records (ts, model, task_id, step_id, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano), model, taskID, stepID, inputTokens, outputTokens, cacheWriteTokens, cacheReadTokens,
	)
	return err
}

func (ct *CostTracker) GetTotalSpend() (map[string]int, error) {
	if ct == nil || ct.db == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := ct.db.QueryContext(ctx, `SELECT model, SUM(input_tokens + output_tokens) FROM cost_records GROUP BY model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]int)
	for rows.Next() {
		var model string
		var total int
		if err := rows.Scan(&model, &total); err != nil {
			return nil, err
		}
		result[model] = total
	}
	return result, nil
}

func (ct *CostTracker) Close() {
	if ct != nil && ct.db != nil {
		ct.db.Close()
	}
}

func (ct *CostTracker) DB() *sql.DB {
	if ct == nil {
		return nil
	}
	return ct.db
}
