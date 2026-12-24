package core

import (
	"fmt"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

// Broken-arguments guard.
//
// Providers hand back a tool call whose JSON arguments failed to parse as
// Arguments == nil (see schemas.ToolCall.ArgumentsBroken). nil is otherwise
// indistinguishable from "the model sent no arguments", and every dispatch path
// in this file turns nil into an empty map — so the tool ran with `{}` and
// failed with whatever its own validation says first ("missing argument path",
// "missing argument code"), pointing the model at the wrong repair. Measured on
// a malformed-arguments sample: the model re-emitted the same broken JSON three
// times, because nothing in the reply ever mentioned JSON.
//
// Refusing the call and quoting the model's own (truncated) text is the honest
// behaviour: the tool is not invoked, no side effect happens, and the error
// names the actual defect.
//
// Coverage, stated because the guard is only as wide as the flag it reads:
// ArgumentsBroken is set by the OpenAI comp/stream parsers, which are the paths
// where the model's arguments arrive as a JSON *string* that has to be parsed
// separately from the envelope (providers/openai.go, openai_stream_frame.go). The
// Gemini wire format carries arguments as a structured object inside the envelope,
// so malformed arguments there fail the envelope parse and surface as a stream
// error rather than as a nil Args map — a different failure mode, handled by a
// different path. Do not read this guard as "all providers are covered".

// maxBrokenArgEcho bounds how much of the model's raw arguments is echoed back.
// Long enough to show where the JSON broke, short enough not to re-inject a
// whole file into the next turn's context.
const maxBrokenArgEcho = 240

// prepareToolArguments enforces the argument contract for one tool call.
//
// Returns false when the call must not be executed. On the happy path it keeps
// the previous behaviour exactly: a nil Arguments map becomes an empty one so
// InputMapping injection and the idempotency key have something to write to.
func (s *Spawner) prepareToolArguments(call *schemas.ToolCall, state *toolExecState) bool {
	if call == nil {
		return false
	}
	if call.ArgumentsBroken {
		raw := strings.TrimSpace(call.ArgumentsRaw)
		if len(raw) > maxBrokenArgEcho {
			raw = raw[:maxBrokenArgEcho] + "…(truncated)"
		}
		if raw == "" {
			raw = "(empty)"
		}
		state.toolResults = append(state.toolResults, fmt.Sprintf(
			"[%s] Not executed: the arguments were not valid JSON, so this call was refused "+
				"instead of running with no arguments. Raw arguments received: %s\n"+
				"Re-emit the call with a single JSON object as its arguments.",
			call.Name, raw))
		// Counted as a tool failure so the existing repeated-failure levers
		// (nudge, then hard cap) see it: a model that keeps emitting broken
		// JSON must be steered the same way as one whose tool keeps erroring.
		// The maps are created by newSpawnLoopState; guard against a state
		// built by a test or a future caller that skipped that.
		if state.toolFailCount == nil {
			state.toolFailCount = make(map[string]int)
		}
		state.toolFailCount[call.Name]++
		return false
	}
	if call.Arguments == nil {
		call.Arguments = make(map[string]any)
	}
	return true
}
