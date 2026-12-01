package store

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/schemas"
)

// ToolMetadata holds optional execution telemetry returned by tools or MCP servers.
// Used by the Sieve truncation guardian (InspectTruncationArtifact) to prevent
// weak models from over-generalizing (e.g., claiming "all" results) when the
// tool output was truncated.
type ToolMetadata struct {
	Total     int    `json:"total,omitempty"`      // full count (if applicable)
	Returned  int    `json:"returned,omitempty"`   // actual count returned this call
	Truncated bool   `json:"truncated,omitempty"`  // whether output was truncated
	Hint      string `json:"hint,omitempty"`       // server-side follow-up guidance
	DataShape string `json:"data_shape,omitempty"` // data schema tag (e.g., "futures_dominant_daily")
}

// ToolInteraction holds one step's output in the task-scoped KV store.
type ToolInteraction struct {
	ToolName  string         `json:"tool_name"`
	Arguments map[string]any `json:"arguments"`
	Result    any            `json:"result"`
	Meta      *ToolMetadata  `json:"meta,omitempty"` // structured metadata (Phase 1)
}

type StepResult struct {
	Data           any                  `json:"data"`
	Confidence     float64              `json:"confidence"`
	MissingContext []string             `json:"missing_context"`
	Capability     string               `json:"capability"`
	ProviderID     string               `json:"provider_id,omitempty"`
	ModelID        string               `json:"model_id,omitempty"`
	Attachments    []schemas.Attachment `json:"attachments"`
	Trace          []ToolInteraction    `json:"trace"`
	DecisionIDs    []string             `json:"decision_ids,omitempty"`   // Link to structured decisions
	StatesVisited  []string             `json:"states_visited,omitempty"` // PGPO: Visited environment states (ADDED 2026-09-08)
	CreatedAt      time.Time            `json:"created_at"`
}

// FileTaskBackend implements ITaskBackend using the local filesystem.
type FileTaskBackend struct {
	baseDir string
}

func NewFileTaskBackend(baseDir string) *FileTaskBackend {
	// audit L-N14: was swallowing MkdirAll error. Log warning on failure so
	// the operator knows task persistence will fail (tasks exist in memory only).
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		log.Printf("[WARN] FileTaskBackend: failed to create base dir %s: %v — tasks will not persist", baseDir, err)
	}
	return &FileTaskBackend{baseDir: baseDir}
}

func (b *FileTaskBackend) Save(ctx context.Context, taskID, stepID string, data []byte) error {
	dir := filepath.Join(b.baseDir, taskID)
	_ = os.MkdirAll(dir, 0755)
	return os.WriteFile(filepath.Join(dir, stepID+".json"), data, 0644)
}

func (b *FileTaskBackend) Load(ctx context.Context, taskID, stepID string) ([]byte, error) {
	return os.ReadFile(filepath.Join(b.baseDir, taskID, stepID+".json"))
}

func (b *FileTaskBackend) Delete(ctx context.Context, taskID string) (int, error) {
	dir := filepath.Join(b.baseDir, taskID)
	files, err := os.ReadDir(dir)
	if err != nil {
		// audit L-N3: return the error instead of silently swallowing it.
		// "not exist" is a valid idempotent-delete case (already deleted
		// or never existed) — return success. All other errors (permission
		// denied, I/O) must propagate so Clear() can detect failures.
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	count := len(files)
	if err := os.RemoveAll(dir); err != nil {
		return 0, err
	}
	return count, nil
}

func (b *FileTaskBackend) Claim(ctx context.Context, taskID, stepID string) (bool, error) {
	return true, nil
}

// TaskStore is a task-scoped KV store using an ITaskBackend.
type TaskStore struct {
	Mu      sync.RWMutex
	backend ITaskBackend
}

var _ ITaskStore = (*TaskStore)(nil)

func NewTaskStore(backend ITaskBackend) *TaskStore {
	return &TaskStore{backend: backend}
}

// TaskRegistry exposes the task-level ledger when the backing store has one.
func (ts *TaskStore) TaskRegistry() TaskRegistry {
	registry, _ := ts.backend.(TaskRegistry)
	return registry
}

func (ts *TaskStore) Set(ctx context.Context, taskID, stepID string, result *StepResult) error {
	// audit M3 (2026-11-05): removed Mu.Lock — the backend (sql.DB or
	// file-based) is thread-safe and TaskStore has no mutable state.
	// Holding the lock across json.Marshal + backend.Save serialized all
	// access and blocked readers during writes.
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return ts.backend.Save(ctx, taskID, stepID, data)
}

func (ts *TaskStore) Get(ctx context.Context, taskID, stepID string) (*StepResult, error) {
	// audit M3 (2026-11-05): removed Mu.RLock — backend is thread-safe.
	data, err := ts.backend.Load(ctx, taskID, stepID)
	if err != nil {
		return nil, err
	}

	var res StepResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// GetBatch fetches multiple step results in a single call (audit P-H1-H4).
// If the backend supports batchLoader, uses a single SQL query; otherwise
// falls back to N sequential Load calls.
func (ts *TaskStore) GetBatch(ctx context.Context, taskID string, stepIDs []string) (map[string]*StepResult, error) {
	// audit M3 (2026-11-05): removed Mu.RLock — backend is thread-safe.
	result := make(map[string]*StepResult, len(stepIDs))
	if len(stepIDs) == 0 {
		return result, nil
	}

	// Fast path: backend supports true batch loading (e.g. SQLiteTaskBackend).
	if bl, ok := ts.backend.(batchLoader); ok {
		batch, err := bl.LoadBatch(ctx, taskID, stepIDs)
		if err != nil {
			return nil, err
		}
		for sid, data := range batch {
			var res StepResult
			if json.Unmarshal(data, &res) == nil {
				result[sid] = &res
			}
		}
		return result, nil
	}

	// Fallback: loop over Load (still under single RLock — better than N separate Get calls).
	for _, sid := range stepIDs {
		data, err := ts.backend.Load(ctx, taskID, sid)
		if err != nil {
			continue
		}
		var res StepResult
		if json.Unmarshal(data, &res) == nil {
			result[sid] = &res
		}
	}
	return result, nil
}

func (ts *TaskStore) GetByRef(ctx context.Context, ref string) (*StepResult, error) {
	parts := strings.SplitN(ref, ":", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	return ts.Get(ctx, parts[0], parts[1])
}

func (ts *TaskStore) ClearTask(ctx context.Context, taskID string) (int, error) {
	// audit M3 (2026-11-05): removed Mu.Lock — backend is thread-safe.
	return ts.backend.Delete(ctx, taskID)
}

func (ts *TaskStore) Claim(ctx context.Context, taskID, stepID string) (bool, error) {
	// audit M3 (2026-11-05): removed Mu.Lock — backend is thread-safe.
	return ts.backend.Claim(ctx, taskID, stepID)
}
