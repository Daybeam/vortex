package core

// confirmation_decision_test.go — covers the hop that turns a
// ConfirmationContext into the human_approval_required payload the host
// renders. This hop had no test at all, which is exactly how `preview` was
// silently dropped: the gate ran the dry-run, ApprovalCard had markup to show
// it, and nothing carried it across.
//
// The assertions stay on the encoded payload (map[string]any) rather than the
// struct, because the map IS the contract: human_rejection_deposit.go and
// scheduler_status.go both type-assert dec.Context["confirmation"] to
// map[string]any and read its keys. Marshalling the struct instead would break
// them.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

// newConfirmationTestEngine builds the minimum engine emitConfirmationDecision
// needs: addDecision publishes an event through s.logger, so a zero-value
// logger panics on the RWMutex inside Log. No registry, no spawner, no audit
// logger — the decision payload must be complete without any of them.
//
// outputBase is set explicitly: addDecision calls persistGraph, which writes to
// filepath.Join(outputBase, taskID). Left empty that resolves relative to the
// package directory and drops a `<task-id>/` folder into core/ on every test run.
//
// The paths sit under os.TempDir() rather than t.TempDir(): obs.NewLogger keeps
// the day's log file open, and Windows refuses to RemoveAll a directory holding
// an open handle, which fails the test during cleanup.
func newConfirmationTestEngine(t *testing.T) *DirectedEngine {
	t.Helper()
	root := filepath.Join(os.TempDir(), "orch-confirmation-test")
	logger, err := obs.NewLogger(root, nil)
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	return &DirectedEngine{logger: logger, outputBase: filepath.Join(root, "outputs")}
}

func confirmationPayload(t *testing.T, dec *schemas.Decision) map[string]any {
	t.Helper()
	conf, ok := dec.Context["confirmation"].(map[string]any)
	if !ok {
		t.Fatalf("decision context has no confirmation map: %#v", dec.Context)
	}
	return conf
}

func TestEmitApprovalDecision_RoutesToolConfirmationNotMountGate(t *testing.T) {
	eng := newConfirmationTestEngine(t)
	graph := &schemas.TaskGraph{TaskID: "task-approval-routing", Status: schemas.GraphRunning}
	step := &schemas.Step{ID: "step-1"}

	eng.emitApprovalDecision(graph, step, &schemas.SubagentOutput{
		Status: schemas.StatusApprovalRequired,
		ConfirmationRequired: &schemas.ConfirmationContext{
			ToolName: "dangerous_write",
			MCPID:    "fake-danger",
			ArgsHash: "abc123",
			Template: "destructive_action",
			Risk:     "high",
		},
	})

	if len(graph.PendingDecisions) != 1 {
		t.Fatalf("expected exactly 1 pending decision, got %d", len(graph.PendingDecisions))
	}
	dec := graph.PendingDecisions[0]
	if dec.Type != schemas.DecisionHumanApprovalRequired {
		t.Fatalf("expected human_approval_required, got %s", dec.Type)
	}
	conf := confirmationPayload(t, dec)
	if conf["tool_name"] != "dangerous_write" || conf["mcp_id"] != "fake-danger" {
		t.Fatalf("confirmation context was not carried: %#v", conf)
	}
	if _, ok := dec.Context["approval_required_mounts"]; ok {
		t.Fatal("a tool confirmation must not be rendered as a mount approval")
	}
}

func TestEmitApprovalDecision_RoutesMountGateWithoutConfirmation(t *testing.T) {
	eng := newConfirmationTestEngine(t)
	graph := &schemas.TaskGraph{TaskID: "task-mount-routing", Status: schemas.GraphRunning}
	step := &schemas.Step{ID: "step-1"}

	eng.emitApprovalDecision(graph, step, &schemas.SubagentOutput{
		Status:                 schemas.StatusApprovalRequired,
		ApprovalRequiredMounts: []string{"fake-danger"},
	})

	if len(graph.PendingDecisions) != 1 {
		t.Fatalf("expected exactly 1 pending decision, got %d", len(graph.PendingDecisions))
	}
	dec := graph.PendingDecisions[0]
	mounts, _ := dec.Context["approval_required_mounts"].([]string)
	if len(mounts) != 1 || mounts[0] != "fake-danger" {
		t.Fatalf("mount ids missing: %#v", dec.Context)
	}
	if _, ok := dec.Context["confirmation"]; ok {
		t.Fatal("a mount gate must not carry a tool confirmation context")
	}
}

func TestFinalizeSmartRoutedAfterDecision_DoesNotFinalizePendingStep(t *testing.T) {
	eng := newConfirmationTestEngine(t)
	graph := &schemas.TaskGraph{
		TaskID:        "task-smart-routed-pending",
		Status:        schemas.GraphRunning,
		IsSmartRouted: true,
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", Status: schemas.StepPending},
		},
	}
	unlocked := false
	if eng.finalizeSmartRoutedAfterDecision(graph, graph.TaskID, "s1", &unlocked) {
		t.Fatal("a pending step must be resumed by the executor, not finalized")
	}
	if unlocked {
		t.Fatal("the function must leave the lock held when it declines to finalize")
	}
	if graph.Status != schemas.GraphRunning {
		t.Fatalf("graph status changed to %s while a step is pending", graph.Status)
	}
}

func TestEmitConfirmationDecision_CarriesPreview(t *testing.T) {
	eng := newConfirmationTestEngine(t)
	graph := &schemas.TaskGraph{TaskID: "task-preview", Status: schemas.GraphRunning}
	step := &schemas.Step{ID: "step-1"}

	eng.emitConfirmationDecision(graph, step, &schemas.ConfirmationContext{
		ToolName:  "update_row",
		MCPID:     "db-mcp",
		ArgsHash:  "abc123",
		Template:  "generic",
		Risk:      "medium",
		Arguments: map[string]any{"id": 7},
		Preview: &schemas.ConfirmationPreviewResult{
			Tool:   "preview_update_row",
			Result: map[string]any{"rows_affected": 1},
		},
	})

	if len(graph.PendingDecisions) != 1 {
		t.Fatalf("expected exactly 1 pending decision, got %d", len(graph.PendingDecisions))
	}
	dec := graph.PendingDecisions[0]
	if dec.Type != schemas.DecisionHumanApprovalRequired {
		t.Fatalf("expected human_approval_required, got %s", dec.Type)
	}

	// The dry-run result is what lets an operator judge the call before
	// authorising it. Losing it silently degrades the gate into a yes/no box.
	conf := confirmationPayload(t, dec)
	preview, ok := conf["preview"].(*schemas.ConfirmationPreviewResult)
	if !ok || preview == nil {
		t.Fatalf("preview was dropped before reaching the host: %#v", conf["preview"])
	}
	if preview.Tool != "preview_update_row" {
		t.Fatalf("preview tool lost: %s", preview.Tool)
	}
	if got := preview.Result["rows_affected"]; got != 1 {
		t.Fatalf("preview result lost: %#v", preview.Result)
	}
}

func TestEmitConfirmationDecision_NoPreviewStaysEmpty(t *testing.T) {
	eng := newConfirmationTestEngine(t)
	graph := &schemas.TaskGraph{TaskID: "task-nopreview", Status: schemas.GraphRunning}
	step := &schemas.Step{ID: "step-1"}

	eng.emitConfirmationDecision(graph, step, &schemas.ConfirmationContext{
		ToolName:  "create_draft",
		MCPID:     "mail-mcp",
		ArgsHash:  "def456",
		Template:  "generic",
		Risk:      "medium",
		Arguments: map[string]any{},
	})

	if len(graph.PendingDecisions) != 1 {
		t.Fatalf("expected 1 pending decision, got %d", len(graph.PendingDecisions))
	}
	// A nil pointer stored under an `any` key is not a nil interface, so the
	// check must go through the typed value rather than comparing to nil.
	conf := confirmationPayload(t, graph.PendingDecisions[0])
	if p, ok := conf["preview"].(*schemas.ConfirmationPreviewResult); ok && p != nil {
		t.Fatalf("expected no usable preview, got %#v", p)
	}
}

func TestEmitConfirmationDecision_ReversibilityReachesHost(t *testing.T) {
	eng := newConfirmationTestEngine(t)
	graph := &schemas.TaskGraph{TaskID: "task-rev", Status: schemas.GraphRunning}
	step := &schemas.Step{ID: "step-1"}

	// A reversible write must say so explicitly. ApprovalCard prints the
	// "This action is irreversible" banner on a literal false, so a dropped
	// key silently suppresses the warning and a spurious false raises one.
	eng.emitConfirmationDecision(graph, step, &schemas.ConfirmationContext{
		ToolName:   "append_note",
		MCPID:      "notes-mcp",
		ArgsHash:   "ghi789",
		Template:   "generic",
		Risk:       "medium",
		Reversible: true,
		Arguments:  map[string]any{},
	})

	conf := confirmationPayload(t, graph.PendingDecisions[0])
	if rev, ok := conf["reversible"].(bool); !ok || !rev {
		t.Fatalf("expected reversible=true to reach the host, got %#v", conf["reversible"])
	}
	// args_hash is the nonce-binding key: scheduler_status.go marks the call
	// approved with it, and a different hash invalidates the approval.
	if hash, _ := conf["args_hash"].(string); hash != "ghi789" {
		t.Fatalf("args_hash must survive for nonce binding, got %q", hash)
	}
	if tmpl, _ := conf["template"].(string); tmpl != "generic" {
		t.Fatalf("template must survive for the card label, got %q", tmpl)
	}
}
