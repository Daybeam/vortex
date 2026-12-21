package chat

import (
	"strings"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

const tracebackResult = `[ACTION COMPLETED] {"exit_code":1,"stderr":"Traceback (most recent call last):\n  File \"x.py\", line 1\nKeyError: 'body'","stdout":""}`

func failCall(t *testing.T, h *ChatHarness, g *exploreGuard, tool, result string, events *[]string) (toolAfterRule, string) {
	t.Helper()
	out := result
	rule := h.afterToolCall(
		schemas.ToolCall{Name: tool, Arguments: map[string]any{}},
		&out, g, codeExecGuardOff, 0, nil,
		func(ev ChatEvent) error { *events = append(*events, ev.Type); return nil })
	return rule, out
}

func TestParseCodeExecFailGuardMode(t *testing.T) {
	ok := map[string]codeExecGuardMode{
		"":           codeExecGuardOff, // opt-in: unset must stay inert
		"off":        codeExecGuardOff,
		"steer":      codeExecGuardSteer,
		"ESCALATE":   codeExecGuardEscalate,
		"escalation": codeExecGuardEscalate,
	}
	for raw, want := range ok {
		got, parsed := parseCodeExecFailGuardMode(raw)
		if !parsed || got != want {
			t.Errorf("parseCodeExecFailGuardMode(%q) = (%v,%v), want (%v,true)", raw, got, parsed, want)
		}
	}
	if _, parsed := parseCodeExecFailGuardMode("styring"); parsed {
		t.Error("an unrecognised value must not parse as valid")
	}
}

func TestCodeExecFailGuardSettingsDefaultOff(t *testing.T) {
	t.Setenv(CodeExecFailGuardEnv, "")
	t.Setenv(CodeExecFailStreakEnv, "")
	mode, streak := codeExecFailGuardSettings()
	if mode != codeExecGuardOff || streak != defaultCodeExecFailStreak {
		t.Errorf("default settings = (%v,%d), want (off,%d)", mode, streak, defaultCodeExecFailStreak)
	}
	t.Setenv(CodeExecFailGuardEnv, "steer")
	t.Setenv(CodeExecFailStreakEnv, "2")
	mode, streak = codeExecFailGuardSettings()
	if mode != codeExecGuardSteer || streak != 2 {
		t.Errorf("explicit settings = (%v,%d), want (steer,2)", mode, streak)
	}
}

func TestCodeExecFailGuardSteerOncePerStreakAndReset(t *testing.T) {
	h := &ChatHarness{}
	g := newExploreGuard()
	g.failMode, g.failLimit = codeExecGuardSteer, 2
	var events []string

	if _, out := failCall(t, h, g, "execute_code", tracebackResult, &events); strings.Contains(out, "[REPEATED FAILURE]") {
		t.Fatalf("steered before threshold:\n%s", out)
	}
	_, out := failCall(t, h, g, "execute_code", tracebackResult, &events)
	if !strings.Contains(out, "[REPEATED FAILURE]") || !strings.Contains(out, "2 consecutive") {
		t.Errorf("second consecutive traceback must steer:\n%s", out)
	}
	if g.failStreak != 2 || g.failStreakMax != 2 || g.failSteers != 1 {
		t.Errorf("failStreak=%d max=%d steers=%d, want 2/2/1", g.failStreak, g.failStreakMax, g.failSteers)
	}
	// Latched within the same failure streak.
	if _, out := failCall(t, h, g, "execute_code", tracebackResult, &events); strings.Contains(out, "[REPEATED FAILURE]") {
		t.Errorf("steer repeated within the same streak:\n%s", out)
	}
	// A successful execute_code resets the streak and re-arms the steer.
	if _, out := failCall(t, h, g, "execute_code", `[ACTION COMPLETED] {"exit_code":0,"stdout":"ok"}`, &events); out != `[ACTION COMPLETED] {"exit_code":0,"stdout":"ok"}` {
		t.Errorf("clean result was modified: %q", out)
	}
	if g.failStreak != 0 || g.failSteered {
		t.Errorf("clean result must reset: streak=%d steered=%v", g.failStreak, g.failSteered)
	}
	failCall(t, h, g, "execute_code", tracebackResult, &events)
	if _, out := failCall(t, h, g, "execute_code", tracebackResult, &events); !strings.Contains(out, "[REPEATED FAILURE]") {
		t.Errorf("steer must re-arm after a clean result:\n%s", out)
	}
	if g.failSteers != 2 {
		t.Errorf("failSteers=%d, want 2", g.failSteers)
	}
	if got := strings.Count(strings.Join(events, ","), "code_exec_fail_steer"); got != 2 {
		t.Errorf("code_exec_fail_steer events = %d, want 2 (%v)", got, events)
	}
}

func TestCodeExecFailGuardEscalateLevels(t *testing.T) {
	h := &ChatHarness{}
	g := newExploreGuard()
	g.failMode, g.failLimit = codeExecGuardEscalate, 1
	var events []string

	for i := 1; i <= 4; i++ {
		rule, out := failCall(t, h, g, "execute_code", tracebackResult, &events)
		switch i {
		case 1:
			if rule != (toolAfterRule{}) || g.failLevel != 1 || !strings.Contains(out, "[REPEATED FAILURE]") {
				t.Fatalf("call 1: level=%d rule=%+v out=%q", g.failLevel, rule, out)
			}
		case 2:
			if !rule.stopBatch || rule.endRun || g.failLevel != 2 || !strings.Contains(out, "ESCALATION") {
				t.Fatalf("call 2: level=%d rule=%+v out=%q", g.failLevel, rule, out)
			}
		case 3:
			if rule != (toolAfterRule{}) || g.failLevel != 2 {
				t.Fatalf("call 3: level=%d rule=%+v", g.failLevel, rule)
			}
		case 4:
			if !rule.endRun || g.failLevel != 3 || !strings.Contains(out, "CEILING") {
				t.Fatalf("call 4: level=%d rule=%+v out=%q", g.failLevel, rule, out)
			}
		}
	}
	if g.failStreakMax != 4 || g.failSteers != 3 {
		t.Errorf("failStreakMax=%d failSteers=%d, want 4/3", g.failStreakMax, g.failSteers)
	}
	if got := strings.Count(strings.Join(events, ","), "code_exec_fail_escalated"); got != 3 {
		t.Errorf("code_exec_fail_escalated events = %d, want 3 (%v)", got, events)
	}
}

func TestCodeExecFailGuardIgnoresOtherToolsAndOff(t *testing.T) {
	h := &ChatHarness{}
	g := newExploreGuard()
	g.failMode, g.failLimit = codeExecGuardSteer, 1
	var events []string
	// A traceback on another tool is not this guard's business.
	if _, out := failCall(t, h, g, "read_file", tracebackResult, &events); strings.Contains(out, "[REPEATED FAILURE]") || g.failStreak != 0 {
		t.Errorf("non-execute_code call must not count: streak=%d out=%q", g.failStreak, out)
	}
	// Off stays inert.
	g.failMode = codeExecGuardOff
	if _, out := failCall(t, h, g, "execute_code", tracebackResult, &events); out != tracebackResult || g.failStreak != 0 {
		t.Errorf("off arm changed a result: streak=%d out=%q", g.failStreak, out)
	}
	if len(events) != 0 {
		t.Errorf("off arm emitted events: %v", events)
	}
}
