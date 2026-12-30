package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Register O1 regression: Case 2.5 of the tiered audit gate
// (core/scheduler_decision_audit.go) reads step.DeterministicChecks, but until
// 2026-11-04 nothing in the repository could ever write it — SOPStep and
// StepInput had no counterpart field, so a SOP file's "deterministic_checks"
// key was dropped at parse time and the same key in a POST /api/tasks/submit
// body was ignored by the decoder. Case 2.5 was therefore unreachable by
// declaration.
//
// These tests pin the whole declared channel, hop by hop:
// SOP JSON → SOPStep → StepInput → Step (fast path, DAG rebuild, replan
// surgery). They say nothing about what the gate then does with the checks;
// core/verify's own tests cover the verifiers.

const checksProbeSOP = `{
  "id": "checks_probe",
  "version": "1.0",
  "description": "probe SOP that declares deterministic checks",
  "triggers": [{"keywords": ["probe"]}],
  "steps": {
    "s1": {
      "id": "s1",
      "role": "engineer",
      "task": "write the report",
      "exit_criteria": "file:report.md",
      "deterministic_checks": [{"type": "file_exists", "params": {"path": "report.md"}}]
    }
  }
}`

func declaredChecks() []schemas.DeterministicCheck {
	return []schemas.DeterministicCheck{
		{Type: "file_exists", Params: map[string]any{"path": "report.md"}},
	}
}

// assertFileExistsCheck fails unless checks holds exactly one file_exists entry
// carrying the declared path parameter.
func assertFileExistsCheck(t *testing.T, where string, checks []schemas.DeterministicCheck) {
	t.Helper()
	if len(checks) != 1 {
		t.Fatalf("%s: want 1 declared check, got %d (%#v)", where, len(checks), checks)
	}
	if checks[0].Type != "file_exists" {
		t.Fatalf("%s: check type = %q, want file_exists", where, checks[0].Type)
	}
	if path, _ := checks[0].Params["path"].(string); path != "report.md" {
		t.Fatalf("%s: params lost, got %#v", where, checks[0].Params)
	}
}

// Hop 1+2: the SOP file's JSON must reach SOPStep, and expandSOP must carry it
// onto the StepInput it builds for the engine.
// Register O47 regression: SOP audit intent must survive both supported step
// encodings and reach the engine's StepInput.
func TestRequireAudit_SurvivesSOPParseAndExpansion(t *testing.T) {
	for _, steps := range []string{
		`{"s1":{"id":"s1","role":"engineer","task":"t","require_audit":true}}`,
		`[{"id":"s1","role":"engineer","task":"t","require_audit":true}]`,
	} {
		raw := `{"id":"audit_probe","triggers":[],"steps":` + steps + `}`
		var sop schemas.SOP
		if err := json.Unmarshal([]byte(raw), &sop); err != nil {
			t.Fatalf("unmarshal SOP: %v", err)
		}
		reg := &config.Registry{SOPs: map[string]*schemas.SOP{sop.ID: &sop}}
		inputs, err := NewGroupDispatcher(nil, reg).expandSOP(&config.RoleGroup{
			ID: "g_audit", Policy: config.GroupPolicySOP, SOPRef: sop.ID,
		}, "run", nil)
		if err != nil {
			t.Fatalf("expandSOP: %v", err)
		}
		if !inputs[0].RequireAudit {
			t.Fatal("SOP require_audit lost during expansion")
		}
	}
}

func TestDeterministicChecks_SurviveSOPParseAndExpansion(t *testing.T) {
	engine, _ := buildSmartRoutingEngine(t, false)
	defer engine.Stop()

	var sop schemas.SOP
	if err := json.Unmarshal([]byte(checksProbeSOP), &sop); err != nil {
		t.Fatalf("unmarshal probe SOP: %v", err)
	}
	assertFileExistsCheck(t, "SOPStep", sop.Steps["s1"].DeterministicChecks)

	engine.registry.Mu.Lock()
	engine.registry.SOPs[sop.ID] = &sop
	engine.registry.Mu.Unlock()

	gd := NewGroupDispatcher(engine, engine.registry)
	inputs, err := gd.expandSOP(&config.RoleGroup{
		ID:     "g_checks",
		Policy: config.GroupPolicySOP,
		SOPRef: sop.ID,
	}, "run the probe", nil)
	if err != nil {
		t.Fatalf("expandSOP: %v", err)
	}
	if len(inputs) != 1 {
		t.Fatalf("want 1 StepInput, got %d", len(inputs))
	}
	assertFileExistsCheck(t, "StepInput from SOP", inputs[0].DeterministicChecks)
}

// Hop 3a: a single step with no dependencies takes the inline fast path in
// SubmitWithSessionIR, which builds its own schemas.Step literal.
func TestDeterministicChecks_ReachGraphStepFastPath(t *testing.T) {
	engine, _ := buildSmartRoutingEngine(t, false)
	defer engine.Stop()

	taskID, err := engine.Submit([]schemas.StepInput{{
		ID:                  "s1",
		RoleID:              "engineer",
		Task:                "write report.md",
		DeterministicChecks: declaredChecks(),
	}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	graph := waitForGraph(t, engine, taskID, nil)
	if graph == nil {
		t.Fatal("fast-path task has no graph entry")
	}

	engine.Mu.RLock()
	step := graph.Steps["s1"]
	var checks []schemas.DeterministicCheck
	if step != nil {
		checks = append(checks, step.DeterministicChecks...)
	}
	engine.Mu.RUnlock()

	if step == nil {
		t.Fatal("step s1 missing from fast-path graph")
	}
	assertFileExistsCheck(t, "Step from fast path", checks)
}

// Hop 3b: a multi-step graph takes the DAG rebuild literal instead.
func TestDeterministicChecks_ReachGraphStepDAG(t *testing.T) {
	engine, _ := buildSmartRoutingEngine(t, false)
	defer engine.Stop()

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "s1", RoleID: "engineer", Task: "draft report.md"},
		{ID: "s2", RoleID: "engineer", Task: "audit report.md",
			DependsOn: []string{"s1"}, DeterministicChecks: declaredChecks()},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	graph := waitForGraph(t, engine, taskID, func(g *schemas.TaskGraph) bool {
		return len(g.Steps) >= 2
	})
	if graph == nil {
		t.Fatal("DAG task did not build 2 steps")
	}

	engine.Mu.RLock()
	step := graph.Steps["s2"]
	var checks []schemas.DeterministicCheck
	if step != nil {
		checks = append(checks, step.DeterministicChecks...)
	}
	engine.Mu.RUnlock()

	if step == nil {
		t.Fatal("step s2 missing from DAG graph")
	}
	assertFileExistsCheck(t, "Step from DAG rebuild", checks)
}

// Hop 4: a replan decision rebuilds steps through the surgery literal, so
// declared checks must survive a topology change too — otherwise the gate's
// input would be lost exactly when the plan is rewritten.
func TestDeterministicChecks_SurviveReplanSurgery(t *testing.T) {
	s, _ := newPlannerTestEngine(t)
	defer s.Stop()

	steps := []schemas.StepInput{
		{ID: "r1", RoleID: "appworld_agent", Task: "replanned part A",
			DeterministicChecks: declaredChecks()},
	}
	payload, err := json.Marshal(map[string]any{"replacement_steps": steps})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	graph := fixtureGraph(t, string(payload))
	injectTestGraph(t, s, graph)

	if err := s.SubmitDecisionWithPayload(graph.TaskID, "dec-1", "replan", ""); err != nil {
		t.Fatalf("replan: %v", err)
	}

	g := s.GetTaskGraph(graph.TaskID)
	step := g.Steps["r1"]
	var checks []schemas.DeterministicCheck
	if step != nil {
		checks = append(checks, step.DeterministicChecks...)
	}

	if step == nil {
		t.Fatal("replanned step r1 not injected")
	}
	assertFileExistsCheck(t, "Step from replan surgery", checks)
}

// The decoder boundary: POST /api/tasks/submit hands the body straight to
// []schemas.StepInput, so the JSON key has to bind without a bespoke mapping.
func TestDeterministicChecks_BindFromSubmitRequestBody(t *testing.T) {
	var inputs []schemas.StepInput
	body := `[{"id":"s1","task":"t","deterministic_checks":[{"type":"command_pass","params":{"command":"go vet ./..."}}]}]`
	if err := json.Unmarshal([]byte(body), &inputs); err != nil {
		t.Fatalf("decode submit body: %v", err)
	}
	if len(inputs) != 1 {
		t.Fatalf("want 1 step, got %d", len(inputs))
	}
	if got := inputs[0].DeterministicChecks; len(got) != 1 || got[0].Type != "command_pass" {
		t.Fatalf("submit body key not bound: %#v", got)
	}
}

// ── Register O66 regression: checks-only steps must trigger the audit gate ──
//
// The channel tests above end where O1 stopped: the checks REACH the step.
// They said nothing about whether the gate then RUNS them — and it did not:
// both call sites gated verifyExitCriteria on the O47 triplet
// (exit_criteria / require_audit / verifier_model), omitting
// len(DeterministicChecks) > 0, so a checks-only step skipped its own checks
// and passed unverified — while the planner contract (hard rule 8) promises
// exactly that zero-token path.

// Every verification intent must independently arm the shared gate predicate.
func TestAuditGateNeeded_AllFourVerificationIntents(t *testing.T) {
	if auditGateNeeded(&schemas.Step{}) {
		t.Fatal("bare step must not trigger the audit gate")
	}
	intents := map[string]func(*schemas.Step){
		"exit_criteria":  func(s *schemas.Step) { s.ExitCriteria = "json" },
		"require_audit":  func(s *schemas.Step) { s.RequireAudit = true },
		"verifier_model": func(s *schemas.Step) { s.VerifierModel = "any-model" },
		"deterministic_checks": func(s *schemas.Step) {
			s.DeterministicChecks = []schemas.DeterministicCheck{
				{Type: "file_exists", Params: map[string]any{"path": "report.md"}},
			}
		},
	}
	for name, arm := range intents {
		step := &schemas.Step{}
		arm(step)
		if !auditGateNeeded(step) {
			t.Fatalf("%s alone must arm the audit gate (O66)", name)
		}
	}
}

// Source-text guard (TestPlannerPrompt_AllowsAuditIntent precedent): both gate
// call sites must route through auditGateNeeded and must not re-grow an inline
// condition — the duplication is how the fourth field was missed.
func TestAuditGate_BothCallSitesUseSharedPredicate(t *testing.T) {
	for _, file := range []string{
		"scheduler_dag_exec_success.go",
		"scheduler_submit_fastpath.go",
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		src := string(raw)
		if !strings.Contains(src, "auditGateNeeded(step)") {
			t.Fatalf("%s: audit gate must call auditGateNeeded (O66)", file)
		}
		if strings.Contains(src, `step.ExitCriteria != "" || step.RequireAudit`) {
			t.Fatalf("%s: inline gate condition re-introduced (O66) — add new verification fields to auditGateNeeded, not at call sites", file)
		}
	}
}

// Behavioral end of the O66 seam: a checks-only step that enters
// verifyExitCriteria must run its checks (zero tokens) — fail when the check
// fails, pass when it passes. Before the fix this path could not even be
// reached from the completion handlers.
func TestVerifyExitCriteria_ChecksOnlyStep(t *testing.T) {
	reg := &config.Registry{
		Roles: map[string]*config.Role{
			"worker": {ID: "worker", BaseCapability: "text"},
		},
	}
	tmp := t.TempDir()
	logger := mustNewLogger(t, mustTempDir(t, "checks-only-log"), &reg.System)
	t.Cleanup(func() { logger.Close() })
	ts := store.NewTaskStore(store.NewFileTaskBackend(tmp))
	engine := NewDirectedEngine(reg, ts, nil, nil, logger, nil, tmp, tmp, nil)
	defer engine.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "checks-only-task",
		Steps:  map[string]*schemas.Step{},
	}
	step := &schemas.Step{
		ID: "s1", RoleID: "worker", Task: "produce report.md",
		DeterministicChecks: []schemas.DeterministicCheck{
			{Type: "file_exists", Params: map[string]any{"path": "report.md"}},
		},
	}
	result := &SpawnResult{
		Output: schemas.SubagentOutput{Result: map[string]any{"content": "done"}},
	}

	// report.md does not exist yet → the check must fail the step.
	if ok, _, _ := engine.verifyExitCriteria(context.Background(), graph, step, result); ok {
		t.Fatal("checks-only step with a failing check passed the gate (O66)")
	}

	// Create the artifact at the gate's task-relative location → must pass.
	p := engine.taskRelativePath(graph.TaskID, "report.md")
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatalf("mkdir task dir: %v", err)
	}
	if err := os.WriteFile(p, []byte("report body"), 0644); err != nil {
		t.Fatalf("write report: %v", err)
	}
	ok, reason, _ := engine.verifyExitCriteria(context.Background(), graph, step, result)
	if !ok || reason != "" {
		t.Fatalf("checks-only step with passing check = %v/%q, want true/empty", ok, reason)
	}
}
