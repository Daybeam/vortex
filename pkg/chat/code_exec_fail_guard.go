package chat

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

// Consecutive failing execute_code guard (opt-in, default off).
//
// cappair-207141 trace analysis (2026-12-20): both tasks burned 49-55 of 60
// main turns on execute_code scripts that crashed with a Python traceback
// (KeyError/IndexError/TypeError) because the model assumed the wrong input
// format and kept retrying. The existing code_exec_guard only counts calls
// since the last write_file and steers once; it cannot tell a crash loop from
// legitimate computation. This guard counts consecutive execute_code results
// that carry a traceback and acts on that failure streak.
//
// Modes (VORTEX_CODE_EXEC_FAIL_GUARD):
//   off      default; inert
//   steer    one correction per failure streak at VORTEX_CODE_EXEC_FAIL_STREAK
//   escalate same steer, then stop the batch at 2*N, end the run at 4*N
const (
	CodeExecFailGuardEnv  = "VORTEX_CODE_EXEC_FAIL_GUARD"
	CodeExecFailStreakEnv = "VORTEX_CODE_EXEC_FAIL_STREAK"

	defaultCodeExecFailStreak = 3
)

// parseCodeExecFailGuardMode differs from parseCodeExecGuardMode in its
// default: an unset value is off, because this guard is a new opt-in and must
// not change baseline behaviour.
func parseCodeExecFailGuardMode(raw string) (codeExecGuardMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off", "none", "quiet":
		return codeExecGuardOff, true
	case "steer":
		return codeExecGuardSteer, true
	case "escalate", "escalation":
		return codeExecGuardEscalate, true
	default:
		return codeExecGuardOff, false
	}
}

func codeExecFailGuardSettings() (codeExecGuardMode, int) {
	mode, ok := parseCodeExecFailGuardMode(os.Getenv(CodeExecFailGuardEnv))
	if !ok {
		log.Printf("[chat-harness] %s=%q is not a known mode; using off",
			CodeExecFailGuardEnv, os.Getenv(CodeExecFailGuardEnv))
	}
	streak := defaultCodeExecFailStreak
	if raw := strings.TrimSpace(os.Getenv(CodeExecFailStreakEnv)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			log.Printf("[chat-harness] %s=%q is not an integer; using %d",
				CodeExecFailStreakEnv, raw, streak)
		} else if n <= 0 {
			mode = codeExecGuardOff
		} else {
			streak = n
		}
	}
	if mode != codeExecGuardOff {
		log.Printf("[chat-harness] code_exec_fail_guard=%s streak=%d", mode, streak)
	}
	return mode, streak
}

// toolResultHasTraceback is the failure marker: Python prints this line for
// every uncaught exception, including the KeyError/IndexError/TypeError shapes
// observed in cappair-207141.
func toolResultHasTraceback(result string) bool {
	return strings.Contains(result, "Traceback (most recent call last)")
}

func codeExecFailSteerText(streak int, missing []string) string {
	msg := fmt.Sprintf("[REPEATED FAILURE] %d consecutive execute_code calls ended with a traceback. "+
		"Do not rerun the same script: check the real input format first (read_file the data file, "+
		"or run the tool's --help), write what you can with write_file, or state what is blocking you.", streak)
	if len(missing) > 0 {
		msg += " Still missing from the workspace: " + strings.Join(missing, ", ") + "."
	}
	return msg
}

func codeExecFailEscalateText(streak int, missing []string) string {
	msg := fmt.Sprintf("[REPEATED FAILURE — ESCALATION] %d consecutive execute_code calls ended with a traceback. "+
		"The remaining tool calls in this turn are skipped. Stop retrying the script: inspect the real "+
		"input format, write the artifacts you can, or report what is blocking you.", streak)
	if len(missing) > 0 {
		msg += " Still missing: " + strings.Join(missing, ", ") + "."
	}
	return msg
}

func codeExecFailExhaustedText(streak int) string {
	return fmt.Sprintf("[REPEATED FAILURE CEILING] %d consecutive execute_code calls ended with a traceback. "+
		"This run is ending; reply with what has been verified and what is blocking you. "+
		"Anything already written stays in the workspace.", streak)
}

// afterFailGuard updates the failure streak for one successful tool call and
// returns the stopping decision (only the escalate arm sets it).
func (h *ChatHarness) afterFailGuard(tc schemas.ToolCall, result *string, g *exploreGuard,
	missing []string, emit func(ChatEvent) error) toolAfterRule {
	if g.failMode == codeExecGuardOff || tc.Name != "execute_code" {
		return toolAfterRule{}
	}
	if !toolResultHasTraceback(*result) {
		g.failStreak = 0
		g.failLevel = 0
		g.failSteered = false
		return toolAfterRule{}
	}
	g.failStreak++
	if g.failStreak > g.failStreakMax {
		g.failStreakMax = g.failStreak
	}
	limit := g.failLimit
	if limit <= 0 {
		limit = defaultCodeExecFailStreak
	}

	if g.failMode != codeExecGuardEscalate {
		if !g.failSteered && g.failStreak >= limit {
			g.failSteered = true
			g.failSteers++
			emit(ChatEvent{Type: "code_exec_fail_steer", Meta: map[string]any{
				"streak": g.failStreak, "mode": g.failMode.String(), "missing": len(missing),
			}})
			if g.failMode == codeExecGuardSteer {
				*result += "\n\n" + codeExecFailSteerText(g.failStreak, missing)
			}
		}
		return toolAfterRule{}
	}

	switch {
	case g.failLevel < 1 && g.failStreak >= limit:
		g.failLevel, g.failSteers = 1, g.failSteers+1
		emit(ChatEvent{Type: "code_exec_fail_escalated", Meta: map[string]any{
			"level": 1, "streak": g.failStreak, "missing": len(missing)}})
		*result += "\n\n" + codeExecFailSteerText(g.failStreak, missing)
	case g.failLevel < 2 && g.failStreak >= 2*limit:
		g.failLevel, g.failSteers = 2, g.failSteers+1
		emit(ChatEvent{Type: "code_exec_fail_escalated", Meta: map[string]any{
			"level": 2, "streak": g.failStreak, "missing": len(missing)}})
		*result += "\n\n" + codeExecFailEscalateText(g.failStreak, missing)
		return toolAfterRule{stopBatch: true}
	case g.failLevel < 3 && g.failStreak >= 4*limit:
		g.failLevel, g.failSteers = 3, g.failSteers+1
		emit(ChatEvent{Type: "code_exec_fail_escalated", Meta: map[string]any{
			"level": 3, "streak": g.failStreak}})
		*result += "\n\n" + codeExecFailExhaustedText(g.failStreak)
		return toolAfterRule{endRun: true}
	}
	return toolAfterRule{}
}
