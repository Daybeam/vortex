package core

import (
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Persistence-boundary redaction (B1 option (c), 2026-12-23).
//
// The decision, in the user's terms: restoration stays as it is, because
// restoring is what lets a task finish — a tool receives the real password and
// the run succeeds. What changes is what may be WRITTEN. The vault is an
// in-process map that never touches disk, so the live value is already confined
// to the process; the harm was that a restored value could end up in a trace, an
// experience record, or a step result and be read later, by another task, in
// another session, forever.
//
// So: usable in memory, never written in the clear. Every persistence path below
// passes its text through the vault's inverse mapping first, so what lands on
// disk carries the token the provider saw, not the value the tool used.
//
// Not a security boundary and not claimed as one: a process with the vault in
// memory can be dumped. This closes the leak that SURVIVES the process, which is
// the only one that was reachable by other users of the system.

// remaskForPersistence maps any restored value in text back to its token.
//
// A no-op when sanitization is off (no published proxy) or the task has no vault,
// so the pre-existing behaviour is preserved exactly for deployments that never
// turned the feature on.
func remaskForPersistence(taskID, text string) string {
	if text == "" {
		return text
	}
	proxy := egressSanitizer.Load()
	if proxy == nil {
		return text
	}
	if taskID == "" {
		// Callers that cannot name the task (experience records are keyed by task
		// family) fall back to searching every vault. Slower, still correct.
		return proxy.RemaskAny(text)
	}
	return proxy.Remask(text, taskID)
}

// remaskValue walks a decoded JSON value and remasks every string in it.
//
// A deep walk rather than a JSON round-trip: these values have already been
// decoded, and re-encoding each one on the persistence path would cost more than
// the walk. The copy is deliberate — the caller may still be holding the live
// value for the current turn, and redacting in place would break the run that is
// still executing.
func remaskValue(v any, taskID string) any {
	switch typed := v.(type) {
	case string:
		return remaskForPersistence(taskID, typed)
	case map[string]any:
		if typed == nil {
			return typed
		}
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[k] = remaskValue(val, taskID)
		}
		return out
	case []any:
		if typed == nil {
			return typed
		}
		out := make([]any, len(typed))
		for i, val := range typed {
			out[i] = remaskValue(val, taskID)
		}
		return out
	case []string:
		if typed == nil {
			return typed
		}
		out := make([]string, len(typed))
		for i, s := range typed {
			out[i] = remaskForPersistence(taskID, s)
		}
		return out
	default:
		return v
	}
}

// remaskTrace returns a copy of the trace with arguments and results remasked.
//
// Tool arguments are where a restored credential actually appears (a read_file
// that fetched a config, an MCP call carrying a bearer token), and the result is
// where it comes back. ToolName is left alone: it is an identifier, not data.
func remaskTrace(trace []store.ToolInteraction, taskID string) []store.ToolInteraction {
	if len(trace) == 0 {
		return trace
	}
	out := make([]store.ToolInteraction, len(trace))
	for i, ti := range trace {
		out[i] = ti
		if ti.Arguments != nil {
			out[i].Arguments = remaskValue(ti.Arguments, taskID).(map[string]any)
		}
		out[i].Result = remaskValue(ti.Result, taskID)
		if ti.Meta != nil {
			meta := *ti.Meta
			meta.DataShape = remaskForPersistence(taskID, meta.DataShape)
			out[i].Meta = &meta
		}
	}
	return out
}

// remaskStepResult prepares a step result for the store, in place.
//
// In place is safe here and only here: this runs immediately before the write, on
// a value the caller has already snapshotted for persistence (see
// scheduler_status.go's "snapshot the data needed for DB write"). The turn that
// produced it has finished with it.
func remaskStepResult(res *store.StepResult, taskID string) *store.StepResult {
	if res == nil {
		return res
	}
	res.Data = remaskValue(res.Data, taskID)
	res.Trace = remaskTrace(res.Trace, taskID)
	if len(res.MissingContext) > 0 {
		res.MissingContext = remaskValue(res.MissingContext, taskID).([]string)
	}
	return res
}

// remaskStepRecords prepares experience records for the store.
//
// This is the highest-value site of the three: experience crosses task boundaries
// by design (a later task retrieves what an earlier one learned), so a credential
// that lands here is not merely persisted, it is *recalled* into other runs.
func remaskStepRecords(records []store.StepRecord, taskID string) []store.StepRecord {
	if len(records) == 0 {
		return records
	}
	out := make([]store.StepRecord, len(records))
	for i, rec := range records {
		out[i] = rec
		out[i].Trace = remaskTrace(rec.Trace, taskID)
		out[i].Task = remaskForPersistence(taskID, rec.Task)
		out[i].LastError = remaskForPersistence(taskID, rec.LastError)
		if len(rec.MissingContext) > 0 {
			out[i].MissingContext = remaskValue(rec.MissingContext, taskID).([]string)
		}
	}
	return out
}

// persistenceRedactionActive reports whether the remask pass can do anything.
//
// Checked once per persistence call so the cost of the feature — one deep copy of
// the workspace plus a substring pass per string — is paid only by deployments
// that turned sanitization on. Everything else keeps the exact pre-existing path.
func persistenceRedactionActive() bool {
	return egressSanitizer.Load() != nil
}

// remaskGraphForPersistence returns the graph as it may be written to disk.
//
// The fourth persistence site, and the one the original B1-(c) change missed: the
// task store and the experience store were covered, but persistGraph writes a
// RICHER copy of the same data — manifest.json is json.Marshal of this struct, so
// GlobalWorkspace (where a step's result lands unchanged, see AutoDepositResult)
// and every Step.LastError went to disk in the clear.
//
// Returns graph itself when the feature is off, so callers do not branch.
//
// What is walked and what is not, stated so the next reader does not have to
// re-derive it:
//   - GlobalWorkspace: the primary carrier. A tool result — the thing a restored
//     credential appears in — is deposited here verbatim.
//   - Step.LastError: a tool's error text is where a 401 body or a connection
//     string echoes the value back.
//   - RootCause: summarised from failures, same class as LastError.
//   - PendingDecisions[].Context: the payload a decision shows a human; it can
//     embed step data.
//   - Step.Task: on the delegated/fastpath submit path this is the caller's
//     prompt, which can carry a credential restored on the chat side (A5
//     delegated probe, 2026-12-26); it reached manifest.json in the clear.
//   - ContextNode.Intent/Goal/Summary/Metadata: context_tree.root.intent is
//     seeded from the same prompt, so the same restored value lands here.
//
// Deliberately NOT walked: DecisionNode.Reasoning/Outcome, and
// SessionRoles/Skills/Providers. Reasoning/Outcome is model-authored text,
// which carries the tokens the provider saw rather than restored values;
// configuration has no vault entries. If either stops being true, this is the
// list to revisit.
//
// Note: the FIRST persistGraph on submit runs before any provider call has
// created the task's vault, so it cannot remask Step.Task yet; the terminal
// persist overwrites manifest.json once the vault exists. A task that never
// reaches a terminal persist can therefore still leave its initial manifest in
// the clear.
//
// The copy is shallow on purpose: Steps and PendingDecisions get fresh maps and
// structs because their fields are rewritten, while the pointer/slice fields that
// are not (Trace, Artifacts, DecisionHistory) stay shared — persistGraph marshals
// under the read lock that already guards them.
func remaskGraphForPersistence(graph *schemas.TaskGraph, taskID string) *schemas.TaskGraph {
	if graph == nil || !persistenceRedactionActive() {
		return graph
	}
	out := graph.CloneForPersistence()

	if graph.GlobalWorkspace != nil {
		out.GlobalWorkspace = remaskValue(graph.GlobalWorkspace, taskID).(map[string]any)
	}
	out.RootCause = remaskForPersistence(taskID, graph.RootCause)

	if graph.Steps != nil {
		steps := make(map[string]*schemas.Step, len(graph.Steps))
		for id, step := range graph.Steps {
			if step == nil {
				steps[id] = nil
				continue
			}
			copied := *step
			copied.Task = remaskForPersistence(taskID, step.Task)
			copied.LastError = remaskForPersistence(taskID, step.LastError)
			steps[id] = &copied
		}
		out.Steps = steps
	}

	if len(graph.ContextTree) > 0 {
		nodes := make(map[string]*schemas.ContextNode, len(graph.ContextTree))
		for id, node := range graph.ContextTree {
			if node == nil {
				nodes[id] = nil
				continue
			}
			copied := *node
			copied.Intent = remaskForPersistence(taskID, node.Intent)
			copied.Goal = remaskForPersistence(taskID, node.Goal)
			copied.Summary = remaskForPersistence(taskID, node.Summary)
			if node.Metadata != nil {
				copied.Metadata = remaskValue(node.Metadata, taskID).(map[string]any)
			}
			if node.LocalSymbolIndex != nil {
				copied.LocalSymbolIndex = remaskValue(node.LocalSymbolIndex, taskID).(map[string]any)
			}
			nodes[id] = &copied
		}
		out.ContextTree = nodes
	}

	if len(graph.PendingDecisions) > 0 {
		decs := make([]*schemas.Decision, len(graph.PendingDecisions))
		for i, dec := range graph.PendingDecisions {
			if dec == nil {
				continue
			}
			copied := *dec
			if dec.Context != nil {
				copied.Context = remaskValue(dec.Context, taskID).(map[string]any)
			}
			decs[i] = &copied
		}
		out.PendingDecisions = decs
	}

	return out
}

// remaskStatusPayload is the same rule applied to what SaveTask writes.
//
// The task registry row is built from graph.ToStatusDict(), which carries
// global_workspace and last_error — so fixing only the manifest would have left
// the ledger holding the value the manifest no longer had. Applied to the dict
// rather than the struct so the remask does not depend on how many fields the
// status view learns to include later.
func remaskStatusPayload(dict map[string]any, taskID string) map[string]any {
	if len(dict) == 0 || !persistenceRedactionActive() {
		return dict
	}
	out, ok := remaskValue(dict, taskID).(map[string]any)
	if !ok {
		return dict
	}
	return out
}
