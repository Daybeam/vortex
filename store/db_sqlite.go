package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"github.com/daybeam/vortex/pkg/bootmetrics"
	_ "modernc.org/sqlite"
)

// InitDB initializes a pure-Go SQLite database with WAL mode enabled.
func InitDB(dbPath string) (*sql.DB, error) {
	if dbPath == "" {
		dbPath = "orchestrator_runtime.db"
	}

	// Ensure parent directory exists
	dir := filepath.Dir(dbPath)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create db directory: %w", err)
		}
	}

	// Journal mode: WAL is the default for concurrency, but it is UNSAFE on a
	// cross-VM filesystem (Docker Desktop / OrbStack / Podman host bind mounts
	// exposed as virtiofs or 9p). SQLite WAL's -shm file must be coherent shared
	// memory for every opener; across the VM boundary it is not, and the failure
	// is SILENT (zero-filled pages) — so WAL must be refused BEFORE the pragma,
	// not reacted to after corruption. On such mounts fall back to journal_mode=DELETE
	// (single-writer, rollback journal, no shared memory). Port of hermes_state_wal.py.
	journalMode := "WAL"
	if onCrossVMFilesystem(dbPath) {
		journalMode = "DELETE"
	}

	// Open connection. DELETE mode trades concurrency for crash-consistency on
	// cross-VM mounts; WAL supports concurrent readers and a single writer.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(%s)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", dbPath, journalMode)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite db: %w", err)
	}

	// WAL mode supports concurrent readers and a single writer. Allow a small
	// pool of connections so concurrent step goroutines don't serialize on DB
	// reads. The busy_timeout pragma (5000ms) handles writer contention safely.
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)

	if err := db.Ping(); err != nil {
		db.Close() // audit MEDIUM-007: release the pool opened by sql.Open on the error path
		return nil, fmt.Errorf("failed to ping sqlite db: %w", err)
	}

	// Backfill columns added to a CREATE TABLE IF NOT EXISTS whose table already
	// exists on disk: the CREATE silently skips it, so the column never lands.
	// This must precede runMigrations — idx_exp_nodes_domain lives inside that
	// one multi-statement Exec, and its failure aborts the whole schema, making
	// InitDB return nil and every entry point fall back to file mode with a nil
	// task registry (measured on the live hub 2026-11-10). The best-effort block
	// below runs after runMigrations, so it can only carry columns no index
	// needs. Errors are ignored: on a fresh DB these tables do not exist yet and
	// the CREATE defines the columns anyway.
	_, _ = db.Exec(`ALTER TABLE experience_nodes ADD COLUMN domain TEXT`)
	// MEMORY_BELIEF_RECEIPTS P-B (2026-12-26): last retrieval hit, so eviction
	// orders by "last touched" instead of "last written".
	_, _ = db.Exec(`ALTER TABLE experience_nodes ADD COLUMN last_seen DATETIME`)
	// MEMORY_BELIEF_RECEIPTS P-C (2026-12-27): CCR injection attribution counters.
	_, _ = db.Exec(`ALTER TABLE experience_nodes ADD COLUMN injected_count INTEGER DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE experience_nodes ADD COLUMN injected_failure_count INTEGER DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE generated_skills ADD COLUMN token_cost_total INTEGER DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE generated_skills ADD COLUMN avg_latency_ms REAL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE generated_skills ADD COLUMN metabolic_roi REAL DEFAULT 1.0`)
	_, _ = db.Exec(`ALTER TABLE generated_skills ADD COLUMN skill_status TEXT DEFAULT 'active'`)
	_, _ = db.Exec(`ALTER TABLE chat_outbox ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`)

	// Run schema migrations
	if err := runMigrations(db); err != nil {
		db.Close() // audit M8: prevent connection pool leak on migration failure
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	// Migrations (2026-10-24/26): best-effort ALTER TABLE for existing DBs.
	_, _ = db.Exec(`ALTER TABLE chat_messages ADD COLUMN reply_to TEXT`)
	_, _ = db.Exec(`ALTER TABLE chat_messages ADD COLUMN forked_from TEXT`)
	_, _ = db.Exec(`ALTER TABLE chat_messages ADD COLUMN client_id TEXT`)

	// Migration (2026-11-26): durable session ownership. Existing rows remain
	// ownerless; see docs/completed/2026-11-27/OWNER_ISOLATION_SCHEDULE_SESSION_INBOX.md.
	_, _ = db.Exec(`ALTER TABLE chat_sessions ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE chat_sessions ADD COLUMN shared INTEGER NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_chat_sessions_owner_created ON chat_sessions(owner_id, created_at DESC)`)

	// Migration (2026-11-26): inbox ownership is indexed separately from the
	// delivery payload so list filtering happens before LIMIT. Backfill only the
	// explicit JSON owner; ownerless legacy rows are never guessed or claimed.
	_, _ = db.Exec(`ALTER TABLE chat_outbox ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_chat_outbox_owner_pending ON chat_outbox(kind, status, owner_id, id)`)
	_, _ = db.Exec(`UPDATE chat_outbox SET owner_id = CASE WHEN json_valid(text) THEN json_extract(text, '$.delivery.owner_id') ELSE '' END
		WHERE kind = 'schedule_inbox' AND owner_id = '' AND json_valid(text) AND json_extract(text, '$.delivery.owner_id') IS NOT NULL`)

	// Migration (2026-11-01): add project_id to tasks for project space support.
	_, _ = db.Exec(`ALTER TABLE tasks ADD COLUMN project_id TEXT DEFAULT 'default'`)

	// Migration (2026-12-05): fence token moves from fence.json into the tasks
	// table so claim is a single-transaction CAS (TOCTOU closure, register O33).
	_, _ = db.Exec(`ALTER TABLE tasks ADD COLUMN fence_owner TEXT`)
	_, _ = db.Exec(`ALTER TABLE tasks ADD COLUMN fence_seq INTEGER DEFAULT 0`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_project ON tasks(project_id)`)

	// Migration (2026-12-22): task lease — the time-bounded half of ownership.
	// The fence above stops a second instance from WRITING; it does not stop it
	// from RUNNING (a claim is preemption, so both drive and only the loser's
	// writes are refused after the side effects fired). These three columns let
	// an instance see a live claim and not start at all. See store/task_lease.go.
	// owner_instance is stable across restarts (<dataDir>/instance-id) so a
	// restarted process recognises its own unfinished tasks; lease_nonce is per
	// process so "same instance, different process" is detectable instead of
	// silently double-running. DEFAULT 0 means "never leased" and reads as
	// expired, so tasks written before this migration stay adoptable.
	_, _ = db.Exec(`ALTER TABLE tasks ADD COLUMN owner_instance TEXT`)
	_, _ = db.Exec(`ALTER TABLE tasks ADD COLUMN lease_nonce TEXT`)
	_, _ = db.Exec(`ALTER TABLE tasks ADD COLUMN lease_expires_at INTEGER DEFAULT 0`)

	// Migration (2026-11-22): add schema_hashes_json to anti_patterns for
	// schema fingerprint binding (§C Expiry anti-corruption).
	_, _ = db.Exec(`ALTER TABLE anti_patterns ADD COLUMN schema_hashes_json TEXT`)

	// Migration (2026-11-25): preserve the complete schedule contract and runtime
	// ledger; the legacy columns cannot represent delivery targets or run quotas.
	_, _ = db.Exec(`ALTER TABLE schedules ADD COLUMN schedule_json TEXT`)

	bootmetrics.Mark("db")
	return db, nil
}

func runMigrations(db *sql.DB) error {
	_, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS roles_meta (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		base_capability TEXT NOT NULL,
		provider TEXT,
		model TEXT,
		raw_json TEXT NOT NULL,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	-- mcp_configs table removed (DB-audit P2: dead schema, configs are file-based).
	-- Existing databases may still have the table; it is harmless and unused.

	CREATE TABLE IF NOT EXISTS task_steps (
		task_id    TEXT NOT NULL,
		step_id    TEXT NOT NULL,
		status     TEXT DEFAULT 'pending', -- pending | running | done | failed
		result_json BLOB,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (task_id, step_id)
	);
	CREATE INDEX IF NOT EXISTS idx_task_steps_task ON task_steps(task_id);

	-- Task-level state (graph lifecycle). task_steps stores per-step results only;
	-- without this table GetStatus() has nothing to fall back to when the graph is
	-- not in the in-process map (e.g. Master/Proxy split, or after a restart).
	CREATE TABLE IF NOT EXISTS tasks (
		task_id    TEXT PRIMARY KEY,
		status     TEXT NOT NULL DEFAULT 'running',
		graph_json BLOB,
		fence_owner TEXT,
		fence_seq  INTEGER DEFAULT 0,
		owner_instance   TEXT,
		lease_nonce      TEXT,
		lease_expires_at INTEGER DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);

	-- Project spaces (1-to-many with tasks). Enables cross-task knowledge
	-- sharing via ScopeProject memory items.
	CREATE TABLE IF NOT EXISTS projects (
		project_id TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		root_path  TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	-- P1 ExperienceStore Tables
	CREATE TABLE IF NOT EXISTS task_patterns (
		id TEXT PRIMARY KEY,
		task_type TEXT,
		sequence_key TEXT,
		sample_count INTEGER DEFAULT 1,
		avg_confidence REAL DEFAULT 0,
		last_seen DATETIME,
		is_seed BOOLEAN DEFAULT FALSE,
		source_text TEXT,
		embedding BLOB,
		embedding_model TEXT,
		raw_json TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS role_profiles (
		role_id TEXT PRIMARY KEY,
		total_runs INTEGER DEFAULT 0,
		success_count INTEGER DEFAULT 0,
		partial_count INTEGER DEFAULT 0,
		failure_count INTEGER DEFAULT 0,
		avg_confidence REAL DEFAULT 0,
		raw_json TEXT NOT NULL,
		last_updated DATETIME
	);

	CREATE TABLE IF NOT EXISTS route_weights (
		role_id TEXT NOT NULL,
		model_id TEXT NOT NULL,
		capability TEXT NOT NULL,
		skill_id TEXT NOT NULL,
		total_runs INTEGER DEFAULT 0,
		success_count INTEGER DEFAULT 0,
		avg_score REAL DEFAULT 0,
		weight REAL DEFAULT 0.5,
		last_updated DATETIME,
		PRIMARY KEY (role_id, model_id, capability, skill_id)
	);

	CREATE TABLE IF NOT EXISTS generated_skills (
		id TEXT PRIMARY KEY,
		capability TEXT NOT NULL,
		description TEXT,
		usage_count INTEGER DEFAULT 0,
		success_rate REAL DEFAULT 0,
		is_verified BOOLEAN DEFAULT FALSE,
		criticality REAL DEFAULT 0,
		parent_id TEXT,
		os TEXT,
		arch TEXT,
		shell TEXT,
		failure_signal TEXT,
		source_text TEXT,
		embedding BLOB,
		embedding_model TEXT,
		last_used DATETIME,
		token_cost_total INTEGER DEFAULT 0,
		avg_latency_ms REAL DEFAULT 0,
		metabolic_roi REAL DEFAULT 1.0,
		skill_status TEXT DEFAULT 'active'
	);

	CREATE TABLE IF NOT EXISTS generated_terms (
		id TEXT PRIMARY KEY,
		parent_id TEXT,
		usage_count INTEGER DEFAULT 0,
		is_verified BOOLEAN DEFAULT FALSE,
		embedding BLOB,
		alias_of TEXT
	);

	CREATE TABLE IF NOT EXISTS decision_outcomes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		decision_type TEXT,
		role_id TEXT,
		capability TEXT,
		choice TEXT,
		resolved BOOLEAN DEFAULT FALSE,
		final_confidence REAL,
		timestamp DATETIME
	);

	CREATE TABLE IF NOT EXISTS skill_affinities (
		base_capability TEXT NOT NULL,
		added_skill TEXT NOT NULL,
		confidence_delta REAL DEFAULT 0,
		sample_count INTEGER DEFAULT 0,
		last_updated DATETIME,
		is_seed BOOLEAN DEFAULT FALSE,
		PRIMARY KEY (base_capability, added_skill)
	);

	CREATE TABLE IF NOT EXISTS environment_issues (
		command TEXT PRIMARY KEY,
		message TEXT,
		count INTEGER DEFAULT 1,
		last_seen DATETIME,
		is_resolved BOOLEAN DEFAULT FALSE
	);

	CREATE TABLE IF NOT EXISTS decision_precedents (
		id TEXT PRIMARY KEY,
		raw_json TEXT NOT NULL,
		embedding BLOB,
		embedding_model TEXT,
		created_at DATETIME
	);

	CREATE TABLE IF NOT EXISTS role_affinities (
		role_id TEXT NOT NULL,
		task_type TEXT NOT NULL,
		score REAL DEFAULT 0,
		PRIMARY KEY (role_id, task_type)
	);

	-- P2 Schedules and MemoryBank Tables
	CREATE TABLE IF NOT EXISTS schedules (
		id TEXT PRIMARY KEY,
		name TEXT,
		cron TEXT,
		task_request_json TEXT,
		last_run DATETIME,
		next_run DATETIME,
		is_enabled BOOLEAN DEFAULT TRUE,
		created_at DATETIME,
		schedule_json TEXT
	);

	-- Per-run history for schedules (2026-11-28). New table, so CREATE IF NOT
	-- EXISTS is enough for existing databases — no ALTER backfill required.
	CREATE TABLE IF NOT EXISTS schedule_run_history (
		id TEXT PRIMARY KEY,
		schedule_id TEXT NOT NULL,
		task_id TEXT,
		trigger TEXT,
		owner_id TEXT,
		status TEXT,
		started_at DATETIME,
		finished_at DATETIME,
		duration_ms INTEGER,
		error TEXT,
		result_summary TEXT,
		created_at DATETIME
	);
	CREATE INDEX IF NOT EXISTS idx_schedule_run_history_schedule_started ON schedule_run_history(schedule_id, started_at DESC);
	CREATE INDEX IF NOT EXISTS idx_schedule_run_history_owner_started ON schedule_run_history(owner_id, started_at DESC);

	CREATE TABLE IF NOT EXISTS memory_bank (
		category TEXT,
		key TEXT,
		content TEXT,
		metadata_json TEXT,
		embedding BLOB,
		embedding_model TEXT,
		last_updated DATETIME,
		PRIMARY KEY (category, key)
	);

	CREATE TABLE IF NOT EXISTS anti_patterns (
		id TEXT PRIMARY KEY,
		anti_pattern TEXT,
		correct_pattern TEXT,
		trigger_condition TEXT,
		symptom TEXT,
		category TEXT,
		confidence REAL,
		tags_json TEXT,
		source_text TEXT,
		embedding BLOB,
		embedding_model TEXT,
		schema_hashes_json TEXT,
		last_seen DATETIME,
		created_at DATETIME
	);

	-- P3 State Potential Table (ADDED 2026-09-08)
	CREATE TABLE IF NOT EXISTS state_potentials (
		state_hash TEXT PRIMARY KEY,
		tool_id TEXT,
		total_runs INTEGER DEFAULT 0,
		success_count INTEGER DEFAULT 0,
		potential REAL DEFAULT 0,
		last_updated DATETIME
	);

	-- P4 Tool Co-occurrence Table (ADDED 2026-09-13)
	-- Tracks consecutive tool/capability pairs within the same task for
	-- Compound Skill auto-crystallization. See docs/completed/2026-09-13/COMPOUND_SKILLS_DESIGN.md
	CREATE TABLE IF NOT EXISTS tool_cooccurrence (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		tool_a TEXT NOT NULL,
		tool_b TEXT NOT NULL,
		co_count INTEGER DEFAULT 1,
		success_count INTEGER DEFAULT 1,
		avg_latency_ms REAL DEFAULT 0,
		last_updated DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(tool_a, tool_b)
	);

	-- P5 Experience Graph Tables (ADDED 2026-09-15 for A28 DB collapse)
	-- Stores execution trace nodes and their directed relationships.
	-- Replaces experience_nodes.json / experience_edges.json file persistence.
	CREATE TABLE IF NOT EXISTS experience_nodes (
		node_id       TEXT PRIMARY KEY,
		task_id       TEXT NOT NULL,
		step_id       TEXT,
		role_id       TEXT,
		capability    TEXT,
		strategy      TEXT,
		action        TEXT,
		outcome       TEXT,
		error_signal  TEXT,
		model_id      TEXT,
		failure_mode  TEXT,
		critique      TEXT,
		confidence    REAL DEFAULT 0,
		domain        TEXT,
		source_text   TEXT,
		embedding     BLOB,
		embedding_model TEXT,
		timestamp     DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_seen     DATETIME,
		injected_count INTEGER DEFAULT 0,
		injected_failure_count INTEGER DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_exp_nodes_task ON experience_nodes(task_id);
	CREATE INDEX IF NOT EXISTS idx_exp_nodes_capability ON experience_nodes(capability);
	CREATE INDEX IF NOT EXISTS idx_exp_nodes_outcome ON experience_nodes(outcome);
	CREATE INDEX IF NOT EXISTS idx_exp_nodes_domain ON experience_nodes(domain);

	CREATE TABLE IF NOT EXISTS experience_edges (
		source_id TEXT NOT NULL,
		target_id TEXT NOT NULL,
		relation  TEXT NOT NULL,
		PRIMARY KEY (source_id, target_id, relation)
	);
	CREATE INDEX IF NOT EXISTS idx_exp_edges_source ON experience_edges(source_id);
	CREATE INDEX IF NOT EXISTS idx_exp_edges_target ON experience_edges(target_id);

	-- P6 Chat Session Tables (ADDED 2026-09-15 for A20 DB collapse)
	-- Replaces file-per-session JSON persistence for chat history.
	CREATE TABLE IF NOT EXISTS chat_sessions (
		id             TEXT PRIMARY KEY,
		root_id        TEXT,
		active_leaf_id TEXT,
		owner_id       TEXT NOT NULL DEFAULT '',
		shared         INTEGER NOT NULL DEFAULT 0,
		created_at     DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS chat_messages (
		id         TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		parent_id  TEXT,
		client_id  TEXT,
		reply_to   TEXT,
		forked_from TEXT,
		role       TEXT NOT NULL,
		content    TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_chat_messages_session ON chat_messages(session_id);
	CREATE INDEX IF NOT EXISTS idx_chat_messages_parent ON chat_messages(parent_id);

	-- Chat outbox (ADDED 2026-11-07): durable outbound notifications.
	-- A delegated task can finish in a hub that does not hold the Telegram bot
	-- token, and a notification must survive a restart of the hub that does.
	-- Rows are handed out with the same guarded-UPDATE claim idiom as
	-- task_steps (SQLiteTaskBackend.Claim), so several hubs -- processes on one
	-- host, pods on k3s -- can share this table without delivering twice; see
	-- store.IChatOutbox. claim_expires_at is unix seconds, not a DATETIME, so
	-- lease comparisons stay numeric on both sides.
	CREATE TABLE IF NOT EXISTS chat_outbox (
		id               INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id       TEXT NOT NULL DEFAULT '',
		owner_id         TEXT NOT NULL DEFAULT '',
		kind             TEXT NOT NULL,
		dedupe_key       TEXT NOT NULL UNIQUE,
		text             TEXT NOT NULL,
		meta_json        TEXT NOT NULL DEFAULT '',
		created_at       DATETIME,
		status           TEXT NOT NULL DEFAULT 'pending', -- pending | claimed | delivered | dropped
		claim_holder     TEXT NOT NULL DEFAULT '',
		claim_expires_at INTEGER NOT NULL DEFAULT 0,
		delivered_at     DATETIME,
		attempts         INTEGER NOT NULL DEFAULT 0,
		last_error       TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_chat_outbox_claimable ON chat_outbox(status, claim_expires_at, id);
	CREATE INDEX IF NOT EXISTS idx_chat_outbox_owner_pending ON chat_outbox(kind, status, owner_id, id);

	-- Chat Pending Replies (ADDED 2026-11-19 for chat reply fault recovery)
	-- Tracks user messages that are awaiting an assistant reply. On crash/restart,
	-- the startup scan finds rows here and either clears them (if the reply was
	-- already delivered via the outbox) or enqueues a chat_interrupted notice.
	-- See docs/completed/2026-11-21/CHAT_REPLY_FAULT_RECOVERY_PLAN.md
	CREATE TABLE IF NOT EXISTS chat_pending_replies (
		session_id  TEXT PRIMARY KEY,
		message_id  TEXT NOT NULL,
		content     TEXT NOT NULL,
		started_at  DATETIME NOT NULL
	);

	-- P7 Promotion Audit Log (ADDED 2026-09-15 for A31 DB collapse)
	CREATE TABLE IF NOT EXISTS promotion_audit (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		candidate_id TEXT NOT NULL,
		action       TEXT NOT NULL,
		auditor      TEXT,
		reason       TEXT,
		timestamp    DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_promo_audit_candidate ON promotion_audit(candidate_id);

	-- P8 Replay Mutation Records (ADDED 2026-09-18 for offline replay self-optimization)
	-- See docs/completed/2026-09-19/OFFLINE_REPLAY_SELF_OPTIMIZATION_DESIGN.md
	CREATE TABLE IF NOT EXISTS replay_mutation_records (
		id               TEXT PRIMARY KEY,
		source_task_id   TEXT NOT NULL,
		source_step_id   TEXT,
		mutation_type    TEXT NOT NULL,
		mutation_payload TEXT,
		verifier_result  TEXT,
		verifier_reason  TEXT,
		candidate_id     TEXT,
		timestamp        DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_replay_mut_source ON replay_mutation_records(source_task_id);
	CREATE INDEX IF NOT EXISTS idx_replay_mut_candidate ON replay_mutation_records(candidate_id);

	-- P9 Model Capability Profiles (ADDED 2026-09-19 for intelligent routing)
	-- See docs/completed/2026-09-19/MODEL_CAPABILITY_AND_INTELLIGENT_ROUTING_ROADMAP.md
	CREATE TABLE IF NOT EXISTS model_capability_profiles (
		model_id       TEXT NOT NULL,
		capability     TEXT NOT NULL,
		total_runs     INTEGER DEFAULT 0,
		success_count  INTEGER DEFAULT 0,
		avg_turns_used REAL DEFAULT 0,
		avg_latency_ms REAL DEFAULT 0,
		avg_token_cost REAL DEFAULT 0,
		theta          REAL DEFAULT 0,
		last_updated   DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (model_id, capability)
	);

	-- P10 Baseline Version Pinning (ADDED 2026-10-03)
	-- See docs/completed/2026-10-06/BASELINE_VERSION_PINNING_DESIGN.md
	-- SOP version archive: immutable per-version snapshots for runtime pinning.
	CREATE TABLE IF NOT EXISTS sop_versions (
		id                TEXT NOT NULL,
		version           TEXT NOT NULL,
		author            TEXT NOT NULL DEFAULT 'system',
		mutable_by_agent  BOOLEAN DEFAULT FALSE,
		raw_json          TEXT NOT NULL,
		created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (id, version)
	);
	CREATE INDEX IF NOT EXISTS idx_sop_versions_id ON sop_versions(id);

	-- P10 Role version archive: extends roles_meta with versioning.
	CREATE TABLE IF NOT EXISTS role_versions (
		id                TEXT NOT NULL,
		version           TEXT NOT NULL,
		author            TEXT NOT NULL DEFAULT 'system',
		mutable_by_agent  BOOLEAN DEFAULT FALSE,
		raw_json          TEXT NOT NULL,
		created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (id, version)
	);
	CREATE INDEX IF NOT EXISTS idx_role_versions_id ON role_versions(id);

	-- P10 Task baseline pinning: records which SOP/Role version a task was
	-- created against, so resume uses the pinned version instead of the live registry.
	CREATE TABLE IF NOT EXISTS task_baselines (
		task_id        TEXT PRIMARY KEY,
		sop_id         TEXT,
		sop_version    TEXT,
		role_id        TEXT,
		role_version   TEXT,
		config_snapshot TEXT,
		created_at     DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_task_baselines_sop ON task_baselines(sop_id, sop_version);

	-- Per-user OAuth tokens for outbound MCP connections (Gap 1+2 of
	-- OAUTH_SHARED_MCP_MULTI_TENANT_DESIGN.md §4 L2). Each user (owner_id)
	-- has their own access/refresh token per OAuth client config.
	-- owner_id="" means operator-level (shared, backward-compatible).
	CREATE TABLE IF NOT EXISTS oauth_tokens (
		owner_id       TEXT NOT NULL DEFAULT '',
		client_id      TEXT NOT NULL,
		token_endpoint TEXT NOT NULL,
		access_token   TEXT NOT NULL,
		refresh_token  TEXT,
		expires_at     DATETIME NOT NULL,
		updated_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (owner_id, client_id, token_endpoint)
	);

	-- Wake queue (ADDED 2026-12-01 for F3 durable model wake persistence).
	-- Stores pending wake entries that survive process restart. Independent
	-- from chat_outbox: chat_outbox delivers user-facing notifications
	-- (Telegram/HTTP); wake_queue delivers model-facing follow-up turns.
	-- Same claim/dedupe/lease idiom as chat_outbox but separate table and
	-- separate pump. See docs/completed/2026-12-02/F3_DURABLE_WAKE_DESIGN-2026-12-01.md.
	CREATE TABLE IF NOT EXISTS wake_queue (
		id               INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id       TEXT NOT NULL,
		task_id          TEXT NOT NULL,
		reason           TEXT NOT NULL,
		text             TEXT NOT NULL,
		payload_json     TEXT NOT NULL DEFAULT '{}',
		dedupe_key       TEXT NOT NULL UNIQUE,
		status           TEXT NOT NULL DEFAULT 'pending',
		claim_holder     TEXT NOT NULL DEFAULT '',
		claim_expires_at INTEGER NOT NULL DEFAULT 0,
		attempts         INTEGER NOT NULL DEFAULT 0,
		created_at       DATETIME,
		delivered_at     DATETIME,
		last_error       TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_wake_queue_claimable ON wake_queue(status, claim_expires_at, id);
	CREATE INDEX IF NOT EXISTS idx_wake_queue_session ON wake_queue(session_id, status);

	-- Wake state (ADDED 2026-12-01 for F3): per-task wake budget tracking.
	-- Survives restart so a task that already used 2/3 wakes cannot get 3
	-- more after a crash. Cleaned up when the task reaches a terminal state.
	CREATE TABLE IF NOT EXISTS wake_state (
		task_id    TEXT PRIMARY KEY,
		total      INTEGER NOT NULL DEFAULT 0,
		last_wake  DATETIME,
		updated_at DATETIME NOT NULL
	);
	`)
	if err != nil {
		return err
	}

	// DB-audit P2: record schema version (idempotent via INSERT OR IGNORE).
	_, err = db.Exec(`INSERT OR IGNORE INTO schema_migrations (version) VALUES (1)`)
	return err
}
