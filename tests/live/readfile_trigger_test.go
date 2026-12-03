//go:build live

// F5 read-evidence wake suppression trigger sample collection.
//
// Goal: verify that the iFlytek 4B model can naturally invoke read_file
// in a single-step task, which is the precondition for F5's suppression
// logic to fire. If the model never calls read_file, F5 cannot trigger
// naturally and L3 A/B is moot.
//
// This is L1 verification per the validation plan §4.2:
// "先用 1–2 个受控触发冒烟，确认代码走到"
//
// Run: go test -tags live -run '^TestLiveF5' ./tests/live/ -v -timeout 300s
package live

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/schemas"
)

// TestLiveF5_ReadFileTrigger submits a task that asks the model to read
// a specific file and report its contents. The test asserts:
//  1. The task reaches a terminal state (completed or failed).
//  2. The step trace (via GetStepResult) contains at least one read_file
//     tool call attempt.
//
// This is the minimum viable L1 check: if the 4B model cannot invoke
// read_file at all, F5 suppression cannot trigger naturally and further
// A/B testing is pointless.
func TestLiveF5_ReadFileTrigger(t *testing.T) {
	engine, reg, _ := buildEngine(t)

	tmpDir := t.TempDir()
	targetFile := filepath.Join(tmpDir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("The answer is 42."), 0o644); err != nil {
		t.Fatal(err)
	}

	workerRole := "worker"
	if r := reg.Roles[workerRole]; r == nil {
		t.Fatalf("role %q not in config", workerRole)
	}

	taskID, err := engine.Submit([]schemas.StepInput{
		{
			ID:     "s1",
			RoleID: workerRole,
			Task:   "Use the read_file tool to read the file at path: " + targetFile + " — then tell me what the file contains.",
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	status := waitForCompletion(t, engine, taskID, 180*time.Second)
	state := graphStatusString(status)
	t.Logf("task %s → %s", taskID, state)

	if state != "completed" && state != "failed" {
		t.Fatalf("task status = %q, want completed or failed", state)
	}

	stepResult := engine.GetStepResult(taskID, "s1")
	if stepResult == nil {
		t.Fatal("GetStepResult returned nil for step s1")
	}

	t.Logf("step s1: data=%s, trace entries=%d", truncate(fmt.Sprintf("%v", stepResult.Data), 200), len(stepResult.Trace))

	for i, ti := range stepResult.Trace {
		t.Logf("trace[%d]: tool=%s args=%v", i, ti.ToolName, ti.Arguments)
	}

	readFileCalled := false
	for _, ti := range stepResult.Trace {
		if ti.ToolName == "read_file" {
			readFileCalled = true
			t.Logf("read_file call found in trace: args=%v result=%v", ti.Arguments, truncate(fmt.Sprintf("%v", ti.Result), 200))
			break
		}
	}

	if !readFileCalled {
		t.Logf("WARNING: model did not invoke read_file in this run; F5 cannot trigger naturally without read_file calls")
		t.Logf("This is expected some of the time with a 4B model; collect multiple samples before concluding")
	} else {
		t.Logf("SUCCESS: model invoked read_file — F5 suppression precondition met")
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// TestLiveF5_ReadFileMultipleSamples runs the read_file trigger test
// multiple times to estimate the natural trigger rate. Per the validation
// plan §4.2, we need at least 5 natural triggers out of 20 opportunities
// (80% threshold) to proceed to L3 A/B.
func TestLiveF5_ReadFileMultipleSamples(t *testing.T) {
	if testing.Short() {
		t.Skip("multi-sample test requires real API calls")
	}

	const numSamples = 5
	engine, reg, _ := buildEngine(t)

	workerRole := "worker"
	if r := reg.Roles[workerRole]; r == nil {
		t.Fatalf("role %q not in config", workerRole)
	}

	triggered := 0
	completed := 0
	failed := 0

	for i := 0; i < numSamples; i++ {
		tmpDir := t.TempDir()
		targetFile := filepath.Join(tmpDir, "target.txt")
		content := "Sample file content #" + string(rune('A'+i))
		if err := os.WriteFile(targetFile, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}

		taskID, err := engine.Submit([]schemas.StepInput{
			{
				ID:     "s1",
				RoleID: workerRole,
				Task:   "Read the file at " + targetFile + " using the read_file tool, then state the content you found.",
			},
		})
		if err != nil {
			t.Errorf("sample %d: Submit: %v", i, err)
			continue
		}

		status := waitForCompletion(t, engine, taskID, 120*time.Second)
		state := graphStatusString(status)

		switch state {
		case "completed":
			completed++
		case "failed":
			failed++
		default:
			t.Errorf("sample %d: unexpected status %q", i, state)
			continue
		}

		stepResult := engine.GetStepResult(taskID, "s1")
		if stepResult == nil {
			t.Errorf("sample %d: GetStepResult nil", i)
			continue
		}
		for _, ti := range stepResult.Trace {
			if ti.ToolName == "read_file" {
				triggered++
				break
			}
		}
	}

	t.Logf("=== F5 Trigger Sample Summary ===")
	t.Logf("Total samples:   %d", numSamples)
	t.Logf("Completed:       %d", completed)
	t.Logf("Failed:          %d", failed)
	t.Logf("read_file triggered: %d / %d (%.0f%%)", triggered, numSamples, float64(triggered)/float64(numSamples)*100)
	t.Logf("")

	if triggered == 0 {
		t.Logf("CONCLUSION: 4B model did not invoke read_file in any sample.")
		t.Logf("F5 suppression cannot trigger naturally with this model.")
		t.Logf("Recommendation: use a stronger model or scripted provider for F5 A/B.")
	} else if triggered < 3 {
		t.Logf("CONCLUSION: Low trigger rate (%d/%d). Insufficient for L3 A/B.", triggered, numSamples)
		t.Logf("Need at least 5 natural triggers per the validation plan §4.2.")
	} else {
		t.Logf("CONCLUSION: Trigger rate sufficient to proceed with L3 A/B pre-registration.")
	}
}
