package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

func TestDebateFields_PropagatedFromStepInput(t *testing.T) {
	reg := &config.Registry{
		Roles:     make(map[string]*config.Role),
		Providers: make(map[string]*config.ProviderConfig),
		System:    config.SystemSettings{},
	}
	logDir := mustTempDir(t, "debate-log")
	outDir := mustTempDir(t, "debate-out")
	logger := mustNewLogger(t, logDir, &reg.System)
	s := NewDirectedEngine(reg, nil, nil, nil, logger, nil, outDir, outDir, nil)
	defer s.Stop()

	taskID, err := s.Submit([]schemas.StepInput{
		{
			ID:              "debate-step",
			RoleID:          "worker",
			Task:            "high-risk task",
			VerifierModel:   "critic-model",
			EnableDebate:    true,
			MaxDebateRounds: 2,
		},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	graph := s.GetTaskGraph(taskID)
	if graph == nil {
		t.Fatalf("graph not found")
	}
	step := graph.Steps["debate-step"]
	if step == nil {
		t.Fatalf("step not found")
	}
	enableDebate := step.EnableDebate
	maxDebateRounds := step.MaxDebateRounds

	if !enableDebate {
		t.Errorf("expected EnableDebate=true on Step")
	}
	if maxDebateRounds != 2 {
		t.Errorf("expected MaxDebateRounds=2, got %d", maxDebateRounds)
	}
}

func TestDebateFields_DefaultZero(t *testing.T) {
	reg := &config.Registry{
		Roles:     make(map[string]*config.Role),
		Providers: make(map[string]*config.ProviderConfig),
		System:    config.SystemSettings{},
	}
	logDir := mustTempDir(t, "debate-log")
	outDir := mustTempDir(t, "debate-out")
	logger := mustNewLogger(t, logDir, &reg.System)
	s := NewDirectedEngine(reg, nil, nil, nil, logger, nil, outDir, outDir, nil)
	defer s.Stop()

	taskID, err := s.Submit([]schemas.StepInput{
		{ID: "plain-step", RoleID: "worker", Task: "normal task"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	graph := s.GetTaskGraph(taskID)
	step := graph.Steps["plain-step"]
	enableDebate := step.EnableDebate
	maxDebateRounds := step.MaxDebateRounds

	if enableDebate {
		t.Errorf("expected EnableDebate=false by default")
	}
	if maxDebateRounds != 0 {
		t.Errorf("expected MaxDebateRounds=0 by default, got %d", maxDebateRounds)
	}
}

func TestDebateRoundCap(t *testing.T) {
	tests := []struct {
		input  int
		expect int
	}{
		{0, 1},
		{-1, 1},
		{1, 1},
		{2, 2},
		{3, 2},
		{99, 2},
	}
	for _, tc := range tests {
		rounds := tc.input
		if rounds <= 0 {
			rounds = 1
		}
		if rounds > 2 {
			rounds = 2
		}
		if rounds != tc.expect {
			t.Errorf("input %d: expected %d rounds, got %d", tc.input, tc.expect, rounds)
		}
	}
}

func TestDebateEventTypesDefined(t *testing.T) {
	if obs.EventDebateStarted == "" {
		t.Errorf("EventDebateStarted not defined")
	}
	if obs.EventDebateCritiqueReceived == "" {
		t.Errorf("EventDebateCritiqueReceived not defined")
	}
	if obs.EventDebateConcluded == "" {
		t.Errorf("EventDebateConcluded not defined")
	}
}

type debateProviderCall struct {
	model  string
	prompt string
}

func newDebateLoopTestEngine(t *testing.T, responses []string) (*DirectedEngine, func() []debateProviderCall) {
	t.Helper()
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)

	var mu sync.Mutex
	calls := make([]debateProviderCall, 0, len(responses))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode provider request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var prompt strings.Builder
		for _, message := range payload.Messages {
			prompt.WriteString(message.Content)
			prompt.WriteByte('\n')
		}

		mu.Lock()
		response := "FAIL: LOGIC: unexpected provider call"
		if len(calls) < len(responses) {
			response = responses[len(calls)]
		}
		calls = append(calls, debateProviderCall{model: payload.Model, prompt: prompt.String()})
		mu.Unlock()

		encoded, err := json.Marshal(map[string]any{
			"status": "ok", "confidence": 1,
			"result": map[string]any{"raw": response},
		})
		if err != nil {
			t.Errorf("encode provider response: %v", err)
			return
		}
		quoted, err := json.Marshal(string(encoded))
		if err != nil {
			t.Errorf("encode provider content: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", quoted)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w, "data: [DONE]")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)

	reg := &config.Registry{
		DefaultProvider: "main",
		Providers: map[string]*config.ProviderConfig{
			"main": {Provider: "openai", Model: "main-model", BaseURL: srv.URL, APIKey: "fake"},
		},
		Roles: map[string]*config.Role{
			"worker":  {ID: "worker", BaseCapability: "text"},
			"auditor": {ID: "auditor", BaseCapability: "text"},
		},
	}
	tmp := t.TempDir()
	logger := mustNewLogger(t, t.TempDir(), &reg.System)
	t.Cleanup(logger.Close)
	ts := store.NewTaskStore(store.NewFileTaskBackend(tmp))
	engine := NewDirectedEngine(reg, ts, nil, nil, logger, nil, tmp, tmp, nil)
	t.Cleanup(engine.Stop)
	return engine, func() []debateProviderCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]debateProviderCall(nil), calls...)
	}
}

func captureDebateLoopEvents(t *testing.T, taskID, stepID string) func() []obs.AgentEvent {
	t.Helper()
	var mu sync.Mutex
	var events []obs.AgentEvent
	unsubscribe := obs.DefaultBus.SubscribeWithCancel("*", func(event obs.AgentEvent) error {
		if event.TaskID != taskID || event.StepID != stepID {
			return nil
		}
		switch event.EventType {
		case string(obs.EventDebateStarted), string(obs.EventDebateCritiqueReceived), string(obs.EventDebateConcluded):
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
		}
		return nil
	})
	t.Cleanup(unsubscribe)
	return func() []obs.AgentEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]obs.AgentEvent(nil), events...)
	}
}

func assertDebateEventSequence(t *testing.T, events []obs.AgentEvent, want ...string) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("debate events = %v, want %v", events, want)
	}
	for i, eventType := range want {
		if events[i].EventType != eventType {
			t.Fatalf("event %d = %q, want %q", i, events[i].EventType, eventType)
		}
	}
}

// Audit P4 regression coverage: zero MaxDebateRounds executes one real critic
// pass and records the debate lifecycle without invoking synthesis.
func TestExecuteDebateAndAudit_DefaultRoundPasses(t *testing.T) {
	engine, calls := newDebateLoopTestEngine(t, []string{"PASS"})
	const taskID = "debate-loop-default-pass"
	step := &schemas.Step{
		ID: "step", RoleID: "worker", ProviderOverride: "main", Task: "produce output",
		ExitCriteria: "evidence required", VerifierProvider: "main", VerifierModel: "critic-model",
		EnableDebate: true,
	}
	graph := &schemas.TaskGraph{
		TaskID: taskID, Steps: map[string]*schemas.Step{step.ID: step},
		DecisionHistory: map[string]*schemas.DecisionNode{},
	}
	events := captureDebateLoopEvents(t, taskID, step.ID)
	result := &SpawnResult{Output: schemas.SubagentOutput{Result: map[string]any{"raw": "draft v1"}}}

	passed, reason, failType := engine.executeDebateAndAudit(context.Background(), graph, step, result)
	if !passed || reason != "" || failType != schemas.FailureNone {
		t.Fatalf("debate result = %v/%q/%v, want true/empty/none", passed, reason, failType)
	}
	if got := calls(); len(got) != 1 || got[0].model != "critic-model" {
		t.Fatalf("provider calls = %#v, want one critic call", got)
	}
	if content, ok := result.Output.Result["debate_content"].(string); !ok || !strings.Contains(content, "draft v1") {
		t.Fatalf("debate_content = %#v", result.Output.Result["debate_content"])
	}
	gotEvents := events()
	assertDebateEventSequence(t, gotEvents,
		string(obs.EventDebateStarted),
		string(obs.EventDebateCritiqueReceived),
		string(obs.EventDebateConcluded),
	)
	if gotEvents[1].Payload["passed"] != true || gotEvents[2].Payload["outcome"] != "pass" || gotEvents[2].Payload["consensus_round"] != 1 {
		t.Fatalf("unexpected debate event details: %#v", gotEvents)
	}
}

// Audit P4 regression coverage: a failed critique reaches synthesis, the revised
// output reaches the next critic, and consensus is recorded on round two.
func TestExecuteDebateAndAudit_RevisesThenPasses(t *testing.T) {
	engine, calls := newDebateLoopTestEngine(t, []string{
		"FAIL: LOGIC: missing evidence",
		"REVISED: evidence attached",
		"PASS",
	})
	const taskID = "debate-loop-revise-pass"
	step := &schemas.Step{
		ID: "step", RoleID: "worker", ProviderOverride: "main", Task: "produce output",
		ExitCriteria: "evidence required", VerifierProvider: "main", VerifierModel: "critic-model",
		EnableDebate: true, MaxDebateRounds: 2,
	}
	graph := &schemas.TaskGraph{
		TaskID: taskID, Steps: map[string]*schemas.Step{step.ID: step},
		DecisionHistory: map[string]*schemas.DecisionNode{},
	}
	events := captureDebateLoopEvents(t, taskID, step.ID)
	result := &SpawnResult{Output: schemas.SubagentOutput{Result: map[string]any{"raw": "draft v1"}}}

	passed, reason, failType := engine.executeDebateAndAudit(context.Background(), graph, step, result)
	if !passed || reason != "" || failType != schemas.FailureNone {
		t.Fatalf("debate result = %v/%q/%v, want true/empty/none", passed, reason, failType)
	}
	gotCalls := calls()
	if len(gotCalls) != 3 {
		t.Fatalf("provider calls = %#v, want critic/synthesizer/critic", gotCalls)
	}
	for i, wantModel := range []string{"critic-model", "main-model", "critic-model"} {
		if gotCalls[i].model != wantModel {
			t.Fatalf("call %d model = %q, want %q", i, gotCalls[i].model, wantModel)
		}
	}
	if !strings.Contains(gotCalls[0].prompt, "draft v1") ||
		!strings.Contains(gotCalls[1].prompt, "FAIL: LOGIC: missing evidence") ||
		!strings.Contains(gotCalls[2].prompt, "REVISED: evidence attached") {
		t.Fatalf("debate prompts did not carry critique/revision: %#v", gotCalls)
	}
	if content, ok := result.Output.Result["debate_content"].(string); !ok || !strings.Contains(content, "REVISED: evidence attached") {
		t.Fatalf("debate_content = %#v", result.Output.Result["debate_content"])
	}
	gotEvents := events()
	assertDebateEventSequence(t, gotEvents,
		string(obs.EventDebateStarted),
		string(obs.EventDebateCritiqueReceived),
		string(obs.EventDebateCritiqueReceived),
		string(obs.EventDebateConcluded),
	)
	if gotEvents[1].Payload["passed"] != false || gotEvents[2].Payload["passed"] != true ||
		gotEvents[3].Payload["outcome"] != "pass" || gotEvents[3].Payload["consensus_round"] != 2 {
		t.Fatalf("unexpected debate event details: %#v", gotEvents)
	}
}

// Audit P4 regression coverage: the real loop honors the two-round hard cap,
// performs only one synthesis, and returns the final critique and failure class.
func TestExecuteDebateAndAudit_ExhaustsRounds(t *testing.T) {
	engine, calls := newDebateLoopTestEngine(t, []string{
		"FAIL: LOGIC: missing evidence",
		"REVISED: still incomplete",
		"FAIL: SCHEMA: wrong shape",
	})
	const taskID = "debate-loop-exhausted"
	step := &schemas.Step{
		ID: "step", RoleID: "worker", ProviderOverride: "main", Task: "produce output",
		ExitCriteria: "evidence required", VerifierProvider: "main", VerifierModel: "critic-model",
		EnableDebate: true, MaxDebateRounds: 99,
	}
	graph := &schemas.TaskGraph{
		TaskID: taskID, Steps: map[string]*schemas.Step{step.ID: step},
		DecisionHistory: map[string]*schemas.DecisionNode{},
	}
	events := captureDebateLoopEvents(t, taskID, step.ID)
	result := &SpawnResult{Output: schemas.SubagentOutput{Result: map[string]any{"raw": "draft v1"}}}

	passed, reason, failType := engine.executeDebateAndAudit(context.Background(), graph, step, result)
	if passed || reason != "FAIL: SCHEMA: wrong shape" || failType != schemas.FailureSchemaViolation {
		t.Fatalf("debate result = %v/%q/%v, want final schema failure", passed, reason, failType)
	}
	if got := calls(); len(got) != 3 {
		t.Fatalf("provider calls = %#v, want two critics and one synthesizer", got)
	}
	if content, ok := result.Output.Result["debate_content"].(string); !ok || !strings.Contains(content, "REVISED: still incomplete") {
		t.Fatalf("debate_content = %#v", result.Output.Result["debate_content"])
	}
	gotEvents := events()
	assertDebateEventSequence(t, gotEvents,
		string(obs.EventDebateStarted),
		string(obs.EventDebateCritiqueReceived),
		string(obs.EventDebateCritiqueReceived),
		string(obs.EventDebateConcluded),
	)
	if gotEvents[3].Payload["outcome"] != "fail" || fmt.Sprint(gotEvents[3].Payload["rounds"]) != "2" ||
		gotEvents[3].Payload["last_critique"] != "FAIL: SCHEMA: wrong shape" {
		t.Fatalf("unexpected conclusion: %#v", gotEvents[3])
	}
}
