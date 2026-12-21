package tools

import (
	"testing"

	"github.com/daybeam/vortex/core"
)

// annotateStdinResult marks an interactive prompt as human-gated so the model
// is told not to answer it, and the spawner can key its takeover suspension.
func TestAnnotateStdinResult(t *testing.T) {
	resp := map[string]any{"status": "stdin_required", "stdout": "Password:"}
	annotateStdinResult(resp, &core.ExecutionResult{Status: "stdin_required", StdinPrompt: "Password:"})

	if resp["requires_human"] != true {
		t.Errorf("requires_human = %v", resp["requires_human"])
	}
	if resp["do_not_supply_input"] != true {
		t.Errorf("do_not_supply_input = %v", resp["do_not_supply_input"])
	}
	if resp["stdin_prompt"] != "Password:" {
		t.Errorf("stdin_prompt = %v", resp["stdin_prompt"])
	}
	tk, ok := resp["takeover"].(map[string]any)
	if !ok || tk["mode"] != "terminal_takeover" || tk["prompt"] != "Password:" {
		t.Errorf("takeover = %#v", resp["takeover"])
	}

	// Never decorate a normal result.
	ok2 := map[string]any{"status": "ok"}
	annotateStdinResult(ok2, &core.ExecutionResult{Status: "ok"})
	if len(ok2) != 1 {
		t.Errorf("ok result was decorated: %#v", ok2)
	}
}
