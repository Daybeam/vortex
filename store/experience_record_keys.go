package store

import (
	"sort"
	"strings"
)

// Task identity keys - the two-tier design in one place.
//
//	familyKey  : coarse, stable under temperature-driven variance (sorted
//	             capability multiset + sorted role set). Used for statistical
//	             aggregation, so tool order and step decomposition must NOT
//	             change it.
//	stepSequenceKey : exact composition (role triple + the concrete tool-call
//	             sequence). Used for JIT candidate judgment, where "the same
//	             tools in the same order" is the whole question.
//
// Both return "" for "no evidence", and upsertTaskPattern treats "" as "never
// merge": merging without evidence is the failure mode these keys exist to
// prevent. Spec: docs/completed/2026-11-27/MEMORY_TWO_TIER_KEY.md.
//
// Split out of experience_record.go (file size ratchet).

// stepSequenceKey builds a canonical, order-preserving signature of what a
// run actually DID, for exact-composition matching.
//
// The signature is derived from the role triple (role_id + capability +
// sorted skills) PLUS the concrete tool-call sequence recorded in each
// step's Trace. The tool sequence is the load-bearing part. Without it the
// key describes the org chart rather than the work: any orchestrator that
// routes every task through the same agent/auditor pair yields an identical
// role triple for every task, so all of them collapse onto one pattern and
// its SampleCount is inflated by runs that shared nothing but their
// reporting line. That is not a hypothetical -- it made a single pattern
// accumulate 8 unrelated tasks and then get injected into all of them as
// "this composition has been executed repeatedly before".
//
// Tool names are deduplicated preserving first-occurrence order, so
// A,B,A,C and A,B,C both sign as "A>B>C". Calling a tool extra times is a
// variation in how the same composition was carried out, not a different
// composition.
//
// Returns "" when there is no evidence of an actual composition: no steps,
// or no recorded tool calls anywhere. upsertTaskPattern treats "" as "never
// merge", which is the safe default -- merging without evidence is exactly
// the failure mode this function exists to prevent. This is deliberately
// stricter than the BM25 text matching QuerySimilarPatterns uses for
// retrieval: QueryJITCandidates cares about "is this the literal same fixed
// tool composition", not "is this a similar-sounding task".
// familyKey builds a coarse-grained signature for statistical aggregation,
// designed to be stable under temperature-driven variance (tool order,
// step decomposition, skills injection jitter).
//
// The signature is: sorted capability multiset + sorted role set.
// Tool sequences, step order, and skills are deliberately excluded —
// they belong to the fine-grained SequenceKey (JIT candidate judgment).
//
// Spec: docs/completed/2026-11-27/MEMORY_TWO_TIER_KEY.md §3.1
func familyKey(records []StepRecord) string {
	if len(records) == 0 {
		return ""
	}
	caps := make([]string, 0, len(records))
	roles := make(map[string]bool)
	for _, r := range records {
		caps = append(caps, r.Capability)
		if r.RoleID != "" {
			roles[r.RoleID] = true
		}
	}
	sort.Strings(caps)
	roleList := make([]string, 0, len(roles))
	for r := range roles {
		roleList = append(roleList, r)
	}
	sort.Strings(roleList)
	return "cap:" + strings.Join(caps, ",") + "|role:" + strings.Join(roleList, ",")
}

// familyKeyFromStepSequence computes a FamilyKey from a persisted
// TaskPattern.StepSequence ([]map[string]any), used for backfilling
// legacy patterns that predate the two-tier key system.
func familyKeyFromStepSequence(steps []map[string]any) string {
	if len(steps) == 0 {
		return ""
	}
	caps := make([]string, 0, len(steps))
	roles := make(map[string]bool)
	for _, s := range steps {
		cap, _ := s["capability"].(string)
		if cap != "" {
			caps = append(caps, cap)
		}
		role, _ := s["role_id"].(string)
		if role != "" {
			roles[role] = true
		}
	}
	if len(caps) == 0 {
		return ""
	}
	sort.Strings(caps)
	roleList := make([]string, 0, len(roles))
	for r := range roles {
		roleList = append(roleList, r)
	}
	sort.Strings(roleList)
	return "cap:" + strings.Join(caps, ",") + "|role:" + strings.Join(roleList, ",")
}

func stepSequenceKey(records []StepRecord) string {
	if len(records) == 0 {
		return ""
	}
	parts := make([]string, len(records))
	sawToolEvidence := false
	for i, r := range records {
		var skillsStr string
		if len(r.Skills) > 0 {
			sorted := append([]string(nil), r.Skills...)
			sort.Strings(sorted)
			skillsStr = strings.Join(sorted, ",")
		}
		toolsStr := dedupToolNamesInOrder(r.Trace)
		if toolsStr != "" {
			sawToolEvidence = true
		}
		parts[i] = r.RoleID + "|" + r.Capability + "|" + skillsStr + "|" + toolsStr
	}
	if !sawToolEvidence {
		return ""
	}
	return strings.Join(parts, ">>")
}

// dedupToolNamesInOrder joins the distinct tool names of a trace with ">",
// keeping the order of first occurrence. Empty names are skipped so a
// partially-populated trace still yields a usable signature.
func dedupToolNamesInOrder(trace []ToolInteraction) string {
	if len(trace) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(trace))
	names := make([]string, 0, len(trace))
	for _, t := range trace {
		if t.ToolName == "" || seen[t.ToolName] {
			continue
		}
		seen[t.ToolName] = true
		names = append(names, t.ToolName)
	}
	return strings.Join(names, ">")
}
