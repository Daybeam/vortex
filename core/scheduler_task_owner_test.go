package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

// Regression for the F9 dual-owner E2E: task ownership must survive process
// restart, otherwise persisted tasks become visible to every owner.
func TestGetTaskOwner_PersistedManifestFallback(t *testing.T) {
	dir := t.TempDir()
	engine := &DirectedEngine{outputBase: dir, lifecycleCtx: context.Background()}
	taskDir := filepath.Join(dir, "task-persisted")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	graph := schemas.TaskGraph{TaskID: "task-persisted", OwnerID: "alice"}
	data, err := json.Marshal(&graph)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := engine.GetTaskOwner("task-persisted"); got != "alice" {
		t.Fatalf("persisted task owner = %q, want alice", got)
	}
	if got := engine.GetTaskOwner("../outside"); got != "" {
		t.Fatalf("invalid task ID resolved owner %q", got)
	}
}
