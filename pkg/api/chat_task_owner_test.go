package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/tools"
)

// Regression for F9-D08/F9-D09 in docs/completed/2026-11-29/F9_VALIDATION_DEFECT_RECORD.md:
// chat submissions used connection identity or no owner, and slash commands
// exposed or mutated task objects without checking their durable owner.
func TestChatTaskOwner_DirectSubmissionUsesStableOwner(t *testing.T) {
	for _, inputDir := range []string{"", "uploads"} {
		t.Run("input_dir="+inputDir, func(t *testing.T) {
			h := newTestChatHandler(t)
			h.App.OwnerIsolation = true
			resp := h.ProcessMessage(ownerAuthContext("alice", tools.TierPublic), ChatRequest{
				SessionID:  "direct-" + inputDir,
				MessageID:  "msg-" + inputDir,
				Content:    "inspect the report",
				InputDir:   inputDir,
				DirectTask: true,
				CallerID:   "alice:connection-1",
				OwnerID:    "alice",
				UserTier:   TierAuthorized,
			})
			if resp.StatusCode != 0 || resp.Error != "" || !resp.DirectTask {
				t.Fatalf("direct submission failed: %+v", resp)
			}
			h.Shutdown()

			graphs := h.App.Scheduler.ListGraphs()
			if len(graphs) != 1 {
				t.Fatalf("submitted graphs = %d, want 1", len(graphs))
			}
			if got := h.App.Scheduler.GetTaskOwner(graphs[0]["task_id"].(string)); got != "alice" {
				t.Fatalf("task owner = %q, want stable owner alice (not connection identity or empty)", got)
			}
		})
	}
}

type taskOwnerProvider struct {
	calls int
}

func (p *taskOwnerProvider) Complete(ctx context.Context, req schemas.CompleteRequest) (*schemas.ProviderResponse, error) {
	return p.StreamComplete(ctx, req, func(string) error { return nil })
}

func (p *taskOwnerProvider) StreamComplete(ctx context.Context, req schemas.CompleteRequest, onChunk func(string) error) (*schemas.ProviderResponse, error) {
	p.calls++
	if p.calls == 1 {
		return &schemas.ProviderResponse{ToolCalls: []schemas.ToolCall{{
			Name:      "delegate_to_orchestrator",
			Arguments: map[string]any{"prompt": "inspect the report"},
		}}}, nil
	}
	onChunk("done")
	return &schemas.ProviderResponse{Text: "done"}, nil
}

func (p *taskOwnerProvider) Embed(context.Context, string) ([]float32, error) { return nil, nil }
func (p *taskOwnerProvider) CountTokens(context.Context, string) (int, error) { return 0, nil }
func (p *taskOwnerProvider) Name() string                                     { return "task-owner-test" }

func TestChatTaskOwner_ModelDelegationUsesStableOwner(t *testing.T) {
	h := newTestChatHandler(t)
	h.App.OwnerIsolation = true
	provider := &taskOwnerProvider{}
	h.Harness = &chat.ChatHarness{Provider: provider, Model: "task-owner-test", MaxTurns: 3}

	resp := h.ProcessMessage(ownerAuthContext("alice", tools.TierPublic), ChatRequest{
		SessionID: "model-delegate", MessageID: "msg-delegate", Content: "inspect the report",
		OwnerID: "alice", UserTier: TierAuthorized,
	})
	if resp.StatusCode != 0 || resp.Error != "" {
		t.Fatalf("model turn failed: %+v", resp)
	}
	h.Shutdown()

	graphs := h.App.Scheduler.ListGraphs()
	if len(graphs) != 1 {
		t.Fatalf("delegated graphs = %d, want 1", len(graphs))
	}
	if got := h.App.Scheduler.GetTaskOwner(graphs[0]["task_id"].(string)); got != "alice" {
		t.Fatalf("delegated task owner = %q, want alice", got)
	}
}

func TestChatTaskOwner_SlashDelegateUsesStableOwner(t *testing.T) {
	h := newTestChatHandler(t)
	h.App.OwnerIsolation = true
	h.Harness = &chat.ChatHarness{}
	session := &chat.ChatSession{ID: "slash-delegate"}

	handled, response := h.handleSlashCommandForOwner("/delegate inspect the report", session, session.ID, TierAuthorized, "alice")
	if !handled || !strings.Contains(response, "Delegated to orchestrator task") {
		t.Fatalf("slash delegation failed: %q", response)
	}
	graphs := h.App.Scheduler.ListGraphs()
	if len(graphs) != 1 {
		t.Fatalf("slash delegated graphs = %d, want 1", len(graphs))
	}
	if got := h.App.Scheduler.GetTaskOwner(graphs[0]["task_id"].(string)); got != "alice" {
		t.Fatalf("slash delegated task owner = %q, want alice", got)
	}
}

func TestChatTaskOwner_FollowUpDelegationInheritsOwner(t *testing.T) {
	h := newTestChatHandler(t)
	h.App.OwnerIsolation = true
	h.Harness = &chat.ChatHarness{}
	resp := h.ProcessMessage(ownerAuthContext("alice", tools.TierPublic), ChatRequest{
		SessionID: "wake-delegate", MessageID: "msg-wake", Content: "/help",
		OwnerID: "alice", UserTier: TierAuthorized,
	})
	if resp.StatusCode != 0 || !resp.SlashCommand {
		t.Fatalf("owner-bearing session setup failed: %+v", resp)
	}
	provider := &taskOwnerProvider{}
	h.Harness.Provider = provider
	h.Harness.Model = "task-owner-test"
	h.Harness.MaxTurns = 3
	if !h.startFollowUpTurn("wake-delegate", "task-finished", "[Task Notification] done") {
		t.Fatal("follow-up did not start")
	}
	h.Shutdown()

	graphs := h.App.Scheduler.ListGraphs()
	if len(graphs) != 1 {
		t.Fatalf("follow-up delegated graphs = %d, want 1", len(graphs))
	}
	if got := h.App.Scheduler.GetTaskOwner(graphs[0]["task_id"].(string)); got != "alice" {
		t.Fatalf("follow-up delegated task owner = %q, want inherited alice", got)
	}
}

// Regression for F9-D14: progress forwarding trusted Graph.SessionID without
// comparing the task owner, letting Bob write events into Alice's live SSE ring.
func TestChatTaskOwner_ProgressRejectsForeignSessionBinding(t *testing.T) {
	for _, tc := range []struct {
		name      string
		taskOwner string
		want      int
	}{
		{name: "foreign owner", taskOwner: "bob", want: 0},
		{name: "matching owner positive control", taskOwner: "alice", want: 1},
		{name: "legacy ownerless positive control", taskOwner: "", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestChatHandler(t)
			t.Cleanup(h.Shutdown)
			session := h.Store.GetOrCreate("alice-session")
			session.SetOwnerID("alice")
			h.App.Scheduler.RegisterGraphForTest(&schemas.TaskGraph{
				TaskID: "task-progress", SessionID: session.ID, OwnerID: tc.taskOwner,
				Status: schemas.GraphRunning, Steps: map[string]*schemas.Step{},
			})

			h.forwardTaskProgress(obs.NewAgentEvent("task-progress", "s1", string(obs.EventTaskSubmitted), nil))

			var progress int
			for _, ev := range session.EventsAfter(-1) {
				if ev.Type == "progress" {
					progress++
				}
			}
			if progress != tc.want {
				t.Fatalf("progress events in Alice's session = %d, want %d", progress, tc.want)
			}
		})
	}
}

func registerChatTaskOwnerGraph(h *ChatHandler, taskID, owner, decisionID string) {
	h.App.Scheduler.RegisterGraphForTest(&schemas.TaskGraph{
		TaskID:  taskID,
		OwnerID: owner,
		Status:  schemas.GraphRunning,
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", Status: schemas.StepBlocked},
		},
		PendingDecisions: []*schemas.Decision{
			{ID: decisionID, StepID: "s1", Type: schemas.DecisionStepFailed, Options: []string{"retry", "skip", "abort"}},
		},
	})
}

func TestChatTaskOwner_SlashReadsFilterAndDeny(t *testing.T) {
	h := newTestChatHandler(t)
	h.App.OwnerIsolation = true
	registerChatTaskOwnerGraph(h, "alice-task", "alice", "alice-decision")
	registerChatTaskOwnerGraph(h, "bob-task", "bob", "bob-decision")
	registerChatTaskOwnerGraph(h, "legacy-task", "", "legacy-decision")
	logger, err := obs.NewLogger(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logger.Close() })
	h.App.Logger = logger
	h.App.Logger.Log("alice-secret", "alice-task", "", map[string]any{"detail": "alice-secret"})
	deadline := time.Now().Add(time.Second)
	for {
		events, err := h.App.Logger.ReadTaskLogs("alice-task")
		if err != nil {
			t.Fatal(err)
		}
		if len(events) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("logger did not flush the positive-control event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	session := &chat.ChatSession{ID: "bob-session"}

	for _, command := range []string{"/status alice-task", "/pending alice-task", "/logs alice-task"} {
		t.Run(command, func(t *testing.T) {
			handled, response := h.handleSlashCommandForOwner(command, session, "bob-session", TierAuthorized, "bob")
			if !handled || !strings.Contains(response, "not found") || strings.Contains(response, "alice-secret") {
				t.Fatalf("cross-owner read = handled:%v response:%q", handled, response)
			}
		})
	}
	for _, command := range []string{"/tasks", "/pending"} {
		t.Run(command, func(t *testing.T) {
			handled, response := h.handleSlashCommandForOwner(command, session, "bob-session", TierAuthorized, "bob")
			if !handled || strings.Contains(response, "alice-task") || !strings.Contains(response, "bob-task") {
				t.Fatalf("owner-filtered list = handled:%v response:%q", handled, response)
			}
		})
	}

	handled, response := h.handleSlashCommandForOwner("/status alice-task", session, "alice-session", TierAuthorized, "alice")
	if !handled || !strings.Contains(response, "alice-task") {
		t.Fatalf("owner positive control failed: %q", response)
	}
	handled, response = h.handleSlashCommandForOwner("/logs alice-task", session, "alice-session", TierAuthorized, "alice")
	if !handled || !strings.Contains(response, "alice-secret") {
		t.Fatalf("owner log positive control failed: %q", response)
	}
	handled, response = h.handleSlashCommandForOwner("/status legacy-task", session, "bob-session", TierAuthorized, "bob")
	if !handled || !strings.Contains(response, "legacy-task") {
		t.Fatalf("legacy ownerless compatibility failed: %q", response)
	}
	handled, response = h.handleSlashCommandForOwner("/tasks", session, "admin-session", TierAdmin, "admin")
	if !handled || !strings.Contains(response, "alice-task") || !strings.Contains(response, "bob-task") {
		t.Fatalf("admin positive control failed: %q", response)
	}
}

// Regression for F9-D08/D11/D14 未覆盖项: 提交时仍接受未知/foreign session_id。
// D11/D14 在通知消费点阻断了跨 owner 注入，但提交时没有校验 session_id 归属。
// 本测试验证提交阶段就拒绝 foreign session binding，而不是等任务完成后才丢弃通知。
func TestChatTaskOwner_SubmitRejectsForeignSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sessionID  string
		ownerID    string
		wantErr    bool
		wantErrSub string
	}{
		{name: "foreign session rejected", sessionID: "alice-session", ownerID: "bob", wantErr: true, wantErrSub: "does not belong"},
		{name: "matching owner allowed", sessionID: "alice-session", ownerID: "alice", wantErr: false},
		{name: "legacy ownerless session allowed", sessionID: "legacy-session", ownerID: "bob", wantErr: false},
		{name: "unknown session allowed", sessionID: "nonexistent", ownerID: "bob", wantErr: false},
		{name: "empty session allowed", sessionID: "", ownerID: "bob", wantErr: false},
		{name: "empty owner allowed", sessionID: "alice-session", ownerID: "", wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestChatHandler(t)
			t.Cleanup(h.Shutdown)
			aliceSession := h.Store.GetOrCreate("alice-session")
			aliceSession.SetOwnerID("alice")
			h.Store.GetOrCreate("legacy-session")

			_, err := h.submitChatTask([]schemas.StepInput{{
				ID: "s1", Task: "inspect the report",
			}}, tc.sessionID, tc.ownerID)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error for foreign session binding")
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

// Regression for F9-D08/D11/D14: InputDir != "" 分支也必须校验 session_id 归属。
// 该分支直接调用 SubmitWithSessionIR 绕过 submitChatTask，需要独立验证。
// 注意：ProcessMessage 的 prepareChatSession 已在更早阶段拒绝跨 owner session，
// 此测试直接调用 validateSessionOwner 验证 InputDir 分支的防御纵深。
func TestChatTaskOwner_DirectTaskInputDirValidatesSessionOwner(t *testing.T) {
	h := newTestChatHandler(t)
	t.Cleanup(h.Shutdown)
	aliceSession := h.Store.GetOrCreate("alice-session")
	aliceSession.SetOwnerID("alice")

	if err := h.validateSessionOwner("alice-session", "bob"); err == nil {
		t.Fatal("validateSessionOwner should reject foreign session")
	}
	if err := h.validateSessionOwner("alice-session", "alice"); err != nil {
		t.Fatalf("validateSessionOwner should allow matching owner: %v", err)
	}
}

func TestChatTaskOwner_SlashDecisionsDenyBeforeMutation(t *testing.T) {
	for _, command := range []string{
		"/decision alice-task alice-decision skip",
		"/approve alice-task alice-decision",
	} {
		t.Run(command, func(t *testing.T) {
			h := newTestChatHandler(t)
			h.App.OwnerIsolation = true
			registerChatTaskOwnerGraph(h, "alice-task", "alice", "alice-decision")
			session := &chat.ChatSession{ID: "bob-session"}

			handled, response := h.handleSlashCommandForOwner(command, session, "bob-session", TierAuthorized, "bob")
			if !handled || !strings.Contains(response, "not found") {
				t.Fatalf("cross-owner decision = handled:%v response:%q", handled, response)
			}
			status, ok := h.App.Scheduler.GetStatus("alice-task", "full")
			if !ok {
				t.Fatal("alice task disappeared")
			}
			if decisions, _ := status["pending_decisions"].([]map[string]any); len(decisions) != 1 {
				t.Fatalf("cross-owner decision mutated pending state: %+v", decisions)
			}

			handled, response = h.handleSlashCommandForOwner(command, session, "alice-session", TierAuthorized, "alice")
			if !handled || strings.Contains(response, "failed") || strings.Contains(response, "not found") {
				t.Fatalf("owner decision positive control failed: %q", response)
			}
			status, _ = h.App.Scheduler.GetStatus("alice-task", "full")
			if decisions, _ := status["pending_decisions"].([]map[string]any); len(decisions) != 0 {
				t.Fatalf("owner decision did not apply: %+v", decisions)
			}
		})
	}
}
