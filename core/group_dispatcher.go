package core

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

// GroupDispatcher expands a RoleGroup into a TaskGraph and submits it to the
// DirectedEngine.  It is the bridge between the high-level "group_id" concept
// and the low-level []StepInput DAG that Submit() understands.
type GroupDispatcher struct {
	engine         *DirectedEngine
	registry       *config.Registry
	sessionRoleIDs map[string]bool // set during DispatchGroup so roleExists can see session roles
}

// NewGroupDispatcher constructs a GroupDispatcher wired to the given engine and registry.
func NewGroupDispatcher(engine *DirectedEngine, registry *config.Registry) *GroupDispatcher {
	return &GroupDispatcher{engine: engine, registry: registry}
}

// DispatchGroup expands the named RoleGroup into a TaskGraph and submits it.
// - groupID: must match a registered RoleGroup ID.
// - task: the human-language task description provided by the caller.
// - contextRefs: optional key→value references passed through to all steps.
// - roles/skills: optional session-scoped IR to augment the group's execution.
// Returns the TaskGraph ID on success.
func (gd *GroupDispatcher) DispatchGroup(
	groupID string,
	task string,
	contextRefs map[string]string,
	sessionRoles []*config.Role,
	sessionSkills []*config.Skill,
	sessionProviders []*config.ProviderConfig,
	mainProviderID string,
	submitterIsAdmin bool,
	ownerID string,
) (string, error) {
	gd.registry.Mu.RLock()
	group := gd.registry.RoleGroups[groupID]
	gd.registry.Mu.RUnlock()

	if group == nil {
		return "", fmt.Errorf("role group %q not found", groupID)
	}
	if len(group.Members) == 0 && group.Policy != config.GroupPolicySOP {
		return "", fmt.Errorf("role group %q has no members", groupID)
	}

	// Build session role ID set so roleExists can see session-scoped roles
	// that are not in the global registry.
	gd.sessionRoleIDs = make(map[string]bool, len(sessionRoles))
	for _, r := range sessionRoles {
		gd.sessionRoleIDs[r.ID] = true
	}

	inputs, err := gd.expandGroup(group, task, contextRefs)
	gd.sessionRoleIDs = nil
	if err != nil {
		return "", fmt.Errorf("expanding group %q: %w", groupID, err)
	}

	// Propagate the submitter tier onto the expanded steps so the mount gate
	// (core.mount_gate.go) sees the real caller, not a fail-closed default.
	for i := range inputs {
		inputs[i].SubmitterIsAdmin = submitterIsAdmin
		inputs[i].OwnerID = ownerID
	}

	return gd.engine.SubmitWithSessionIR(inputs, sessionRoles, sessionSkills, sessionProviders, mainProviderID, "", "", 0, 0, ownerID)
}

// expandGroup converts a RoleGroup + task string into a concrete []StepInput
// DAG according to the group's Policy.
func (gd *GroupDispatcher) expandGroup(
	group *config.RoleGroup,
	task string,
	contextRefs map[string]string,
) ([]schemas.StepInput, error) {
	switch group.Policy {
	case config.GroupPolicySequential:
		return gd.expandSequential(group, task, contextRefs)
	case config.GroupPolicyParallel:
		return gd.expandParallel(group, task, contextRefs)
	case config.GroupPolicyVoting:
		return gd.expandVoting(group, task, contextRefs)
	case config.GroupPolicyChainOfThought:
		return gd.expandChainOfThought(group, task, contextRefs)
	case config.GroupPolicySOP:
		return gd.expandSOP(group, task, contextRefs)
	default:
		// Fallback to sequential for unrecognised/empty policy
		return gd.expandSequential(group, task, contextRefs)
	}
}

// ─── Policy implementations ───────────────────────────────────────────────

// expandSequential wires steps so that step[i] depends on step[i-1].
// Members with a dangling role_id are skipped (4.2); their successors
// re-link to the last valid predecessor. Optional members get a skip
// FailurePolicy so the chain continues on their failure (4.1).
func (gd *GroupDispatcher) expandSequential(
	group *config.RoleGroup,
	task string,
	contextRefs map[string]string,
) ([]schemas.StepInput, error) {
	inputs := make([]schemas.StepInput, 0, len(group.Members))
	var prevID string

	for i, m := range group.Members {
		inp := gd.memberStepInput(group, i, m, task, contextRefs)
		if inp == nil {
			continue // dangling role_id — skip, keep prevID unchanged
		}
		if prevID != "" {
			inp.DependsOn = []string{prevID}
		}
		prevID = inp.ID
		inputs = append(inputs, *inp)
	}

	if len(inputs) == 0 {
		return nil, fmt.Errorf("role group %q has no valid members after skipping dangling role_ids", group.ID)
	}

	// Optional aggregator step (only useful when there is more than one member)
	if group.AggregatorRoleID != "" && len(inputs) > 1 {
		aggID := group.ID + "_agg_" + shortID()
		inputs = append(inputs, schemas.StepInput{
			ID:          aggID,
			RoleID:      group.AggregatorRoleID,
			Task:        fmt.Sprintf("Synthesise and summarise all prior results for the following task: %s", task),
			DependsOn:   []string{prevID},
			ContextRefs: cloneContextRefs(contextRefs),
			GroupID:     group.ID,
		})
	}
	return inputs, nil
}

// expandParallel wires all member steps without dependencies (fully concurrent).
// Members with a dangling role_id are skipped (4.2); the aggregator's
// dependency list only includes valid members. Optional members get a skip
// FailurePolicy (4.1).
func (gd *GroupDispatcher) expandParallel(
	group *config.RoleGroup,
	task string,
	contextRefs map[string]string,
) ([]schemas.StepInput, error) {
	memberIDs := make([]string, 0, len(group.Members))
	inputs := make([]schemas.StepInput, 0, len(group.Members)+1)

	for i, m := range group.Members {
		inp := gd.memberStepInput(group, i, m, task, contextRefs)
		if inp == nil {
			continue
		}
		memberIDs = append(memberIDs, inp.ID)
		inputs = append(inputs, *inp)
	}

	if len(inputs) == 0 {
		return nil, fmt.Errorf("role group %q has no valid members after skipping dangling role_ids", group.ID)
	}

	// Optional aggregator that depends on ALL valid parallel steps
	if group.AggregatorRoleID != "" {
		aggID := group.ID + "_agg_" + shortID()
		inputs = append(inputs, schemas.StepInput{
			ID:          aggID,
			RoleID:      group.AggregatorRoleID,
			Task:        fmt.Sprintf("Merge, deduplicate, and summarise all parallel results for: %s", task),
			DependsOn:   memberIDs,
			ContextRefs: cloneContextRefs(contextRefs),
			GroupID:     group.ID,
		})
	}
	return inputs, nil
}

// expandVoting runs all members in parallel and appends a weighted-voting
// aggregator that picks the highest-confidence answer. Members with a
// dangling role_id are skipped (4.2); optional members get a skip
// FailurePolicy (4.1).
func (gd *GroupDispatcher) expandVoting(
	group *config.RoleGroup,
	task string,
	contextRefs map[string]string,
) ([]schemas.StepInput, error) {
	memberIDs := make([]string, 0, len(group.Members))
	inputs := make([]schemas.StepInput, 0, len(group.Members)+1)

	// Build weight map description for the aggregator
	var weightDesc strings.Builder

	for i, m := range group.Members {
		inp := gd.memberStepInput(group, i, m, task, contextRefs)
		if inp == nil {
			continue
		}
		memberIDs = append(memberIDs, inp.ID)

		w := m.Weight
		if w == 0 {
			w = 1.0
		}
		weightDesc.WriteString(fmt.Sprintf("- step %s (role: %s, weight: %.2f)\n", inp.ID, m.RoleID, w))

		inputs = append(inputs, *inp)
	}

	if len(inputs) == 0 {
		return nil, fmt.Errorf("role group %q has no valid members after skipping dangling role_ids", group.ID)
	}

	// The aggregator's role: choose or synthesise best answer using weights
	aggregatorRoleID := group.AggregatorRoleID
	if aggregatorRoleID == "" {
		// Fallback: use the first valid member's role to aggregate
		aggregatorRoleID = inputs[0].RoleID
	}
	aggID := group.ID + "_vote_" + shortID()
	inputs = append(inputs, schemas.StepInput{
		ID:     aggID,
		RoleID: aggregatorRoleID,
		Task: fmt.Sprintf(
			"You are a voting aggregator. Review the outputs from the following parallel agents and select or synthesise the best answer (highest confidence, considering weights):\n%s\nOriginal task: %s",
			weightDesc.String(), task,
		),
		DependsOn:   memberIDs,
		ContextRefs: cloneContextRefs(contextRefs),
		GroupID:     group.ID,
	})
	return inputs, nil
}

// expandChainOfThought runs members sequentially and automatically threads
// each step's output ref into the next step's ContextRefs. Members with a
// dangling role_id are skipped (4.2); optional members get a skip
// FailurePolicy (4.1).
func (gd *GroupDispatcher) expandChainOfThought(
	group *config.RoleGroup,
	task string,
	contextRefs map[string]string,
) ([]schemas.StepInput, error) {
	inputs := make([]schemas.StepInput, 0, len(group.Members))
	var prevID string

	for i, m := range group.Members {
		inp := gd.memberStepInput(group, i, m, task, contextRefs)
		if inp == nil {
			continue
		}

		// Build step task: append chain instruction after the first step
		stepTask := inp.Task
		if prevID != "" {
			stepTask = fmt.Sprintf(
				"%s\n\n[Chain context: build upon the output of step %s; its result is available in context_refs[\"prev_step_output\"]]",
				stepTask, prevID,
			)
		}

		// Thread previous step's output ref into this step's context
		refs := cloneContextRefs(contextRefs)
		if prevID != "" {
			refs["prev_step_output"] = prevID
		}

		inp.Task = stepTask
		inp.DependsOn = dependsOnSlice(prevID)
		inp.ContextRefs = refs
		prevID = inp.ID
		inputs = append(inputs, *inp)
	}

	if len(inputs) == 0 {
		return nil, fmt.Errorf("role group %q has no valid members after skipping dangling role_ids", group.ID)
	}

	// Optional aggregator
	if group.AggregatorRoleID != "" && len(inputs) > 1 {
		aggID := group.ID + "_agg_" + shortID()
		refs := cloneContextRefs(contextRefs)
		refs["chain_output"] = prevID
		inputs = append(inputs, schemas.StepInput{
			ID:          aggID,
			RoleID:      group.AggregatorRoleID,
			Task:        fmt.Sprintf("Produce the final, polished answer for: %s", task),
			DependsOn:   []string{prevID},
			ContextRefs: refs,
			GroupID:     group.ID,
		})
	}
	return inputs, nil
}

// expandSOP builds StepInputs from a registered SOP's steps, preserving
// each step's ID, role, dependencies, skills, MCPs and exit criteria.
// The scheduler receives a fully expanded DAG — there is no synthetic
// step or SOP hint injection (the earlier "single synthetic step" design
// was replaced by step-by-step expansion with DependsOn wiring).
func (gd *GroupDispatcher) expandSOP(
	group *config.RoleGroup,
	task string,
	contextRefs map[string]string,
) ([]schemas.StepInput, error) {
	if group.SOPRef == "" {
		return nil, fmt.Errorf("group %q uses 'sop' policy but has no sop_ref", group.ID)
	}

	gd.registry.Mu.RLock()
	sop := gd.registry.SOPs[group.SOPRef]
	gd.registry.Mu.RUnlock()

	if sop == nil {
		// Graceful degradation: if the SOP is missing but the group has
		// members, fall back to sequential expansion so the group is
		// still usable. If there are no members either, the group has
		// no content to execute — that is a hard error.
		slog.Warn("group sop_ref not found, falling back to members",
			"group", group.ID, "sop_ref", group.SOPRef)
		if len(group.Members) > 0 {
			return gd.expandSequential(group, task, contextRefs)
		}
		return nil, fmt.Errorf("sop_ref %q not found in registry and group %q has no members", group.SOPRef, group.ID)
	}

	// Build StepInputs from the SOP's steps
	inputs := make([]schemas.StepInput, 0, len(sop.Steps))
	for _, s := range sop.Steps {
		stepTask := s.Task
		if stepTask == "" {
			stepTask = task
		}
		inp := schemas.StepInput{
			ID:               s.ID,
			RoleID:           s.Role,
			SOPRef:           group.SOPRef, // 4.5: stamp SOP ref so pinBaseline records the version
			Task:             stepTask,
			DependsOn:        s.DependsOn,
			AdditionalSkills: s.Skills,
			AdditionalMCPs:   s.MCPs,
			ContextRefs:      cloneContextRefs(contextRefs),
			ProviderOverride: s.Provider,
			ExitCriteria:     s.ExitCriteria, // PROPAGATED (ADDED 2026-09-09)
			// Without this line a SOP's declared checks die at the SOP→StepInput hop.
			DeterministicChecks: s.DeterministicChecks,
			RequireAudit:        s.RequireAudit,
			SideEffect:           s.SideEffect,
			GroupID:             group.ID,
		}
		inputs = append(inputs, inp)
	}
	return inputs, nil
}

// ─── Helpers ─────────────────────────────────────────────────────────────

// roleExists checks if a role_id is registered in the registry.
// Nil-safe: if the registry is not wired (e.g. unit tests that only
// verify expansion structure), returns true so members are not skipped.
func (gd *GroupDispatcher) roleExists(roleID string) bool {
	if roleID == "" {
		return false
	}
	if gd.registry == nil {
		return true
	}
	if gd.sessionRoleIDs != nil && gd.sessionRoleIDs[roleID] {
		return true
	}
	gd.registry.Mu.RLock()
	_, ok := gd.registry.Roles[roleID]
	gd.registry.Mu.RUnlock()
	return ok
}

// optionalFailurePolicy returns a FailurePolicy that skips the step on
// failure, used for GroupMember.Optional == true.
var optionalFailurePolicy = &schemas.FailurePolicy{OnFailure: "skip"}

// memberStepInput builds a StepInput for a group member, applying:
// - 4.1 optional: if m.Optional, set FailurePolicy=skip so the group
//   continues when this member's step fails.
// - 4.2 dangling role: if m.RoleID is not in the registry, log a warning
//   and return nil to signal "skip this member".
func (gd *GroupDispatcher) memberStepInput(
	group *config.RoleGroup, idx int, m config.GroupMember,
	task string, contextRefs map[string]string,
) *schemas.StepInput {
	if !gd.roleExists(m.RoleID) {
		slog.Warn("group member role_id not found, skipping member",
			"group", group.ID, "role_id", m.RoleID, "member_index", idx)
		return nil
	}
	inp := schemas.StepInput{
		ID:               groupStepID(group.ID, idx),
		RoleID:           m.RoleID,
		Task:             resolveTemplate(m.TaskTemplate, task),
		ContextRefs:      cloneContextRefs(contextRefs),
		ProviderOverride: m.ProviderOverride,
		GroupID:          group.ID,
	}
	if m.Optional {
		inp.FailurePolicy = optionalFailurePolicy
	}
	return &inp
}

func groupStepID(groupID string, idx int) string {
	return fmt.Sprintf("%s_m%d_%s", groupID, idx, shortID())
}

func shortID() string {
	return uuid.New().String()[:6]
}

// resolveTemplate replaces {{input}} in template with the actual task.
// If template is empty it returns task verbatim.
func resolveTemplate(template, task string) string {
	if template == "" {
		return task
	}
	return strings.ReplaceAll(template, "{{input}}", task)
}

func cloneContextRefs(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func dependsOnSlice(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}
