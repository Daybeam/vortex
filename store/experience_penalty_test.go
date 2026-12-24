package store

import (
	"context"
	"testing"
)

// NOTE: RecordTaskCompletion applies affinities synchronously, under es.Mu, and
// ApplyTaskFailurePenalty does the same, so these assertions need no wait. A
// 50ms sleep used to sit here on the assumption that the update was async.
//
// Contract change (2026-12-22): the task-level penalty is no longer applied
// from inside RecordTaskCompletion. It used to be, over whatever slice the
// caller passed — and core/reflection.go passes an OK/Skipped-only slice — so
// a failed task penalized the skills of steps that had just succeeded while the
// failing steps' skills were not in the list at all. The penalty now has its
// own entry point so the caller can hand it the complete record set.

// TestApplyTaskFailurePenalty_NudgesEverySkillOnce is the core regression test
// for the 2026-08-07 light credit-assignment feature, in its corrected form:
// every skill used anywhere in the failed task gets one small negative sample.
func TestApplyTaskFailurePenalty_NudgesEverySkillOnce(t *testing.T) {
	es := newTestStore(t)
	records := []StepRecord{
		{RoleID: "role_a", ModelID: "model_v1", Skills: []string{"skill_x"}, Capability: "cap_a", Confidence: 0.8, Status: "ok"},
	}

	if err := es.RecordTaskCompletion(context.Background(), "task_1", records, 0.2, nil, false, true); err != nil {
		t.Fatalf("RecordTaskCompletion: %v", err)
	}
	// The aggregate call alone must leave the penalty out: 1 local sample.
	if sa := es.SkillAffinities["cap_a:skill_x"]; sa == nil || sa.SampleCount != 1 {
		t.Fatalf("expected 1 local sample before the penalty call, got %+v", sa)
	}

	es.ApplyTaskFailurePenalty(records)

	sa := es.SkillAffinities["cap_a:skill_x"]
	if sa == nil {
		t.Fatal("expected a SkillAffinity entry to exist")
	}
	// 2 samples: the step's own local 0.8 confidence, plus one penalty sample.
	if sa.SampleCount != 2 {
		t.Fatalf("expected SampleCount 2 (local update + penalty), got %d", sa.SampleCount)
	}
}

// TestApplyTaskFailurePenalty_ReachesFailingStepsSkills is the defect this
// change fixes: the skill of the step that actually failed must be the one
// nudged. Under the old placement it was invisible (the filtered slice drops
// failed steps) while the passing step's skill took the hit.
func TestApplyTaskFailurePenalty_ReachesFailingStepsSkills(t *testing.T) {
	es := newTestStore(t)
	records := []StepRecord{
		{RoleID: "role_a", Skills: []string{"skill_ok"}, Capability: "cap_a", Confidence: 0.9, Status: "ok"},
		{RoleID: "role_b", Skills: []string{"skill_bad"}, Capability: "cap_b", Confidence: 0.1, Status: "failed"},
	}

	// What reflection hands the aggregate path: OK/Skipped only.
	if err := es.RecordTaskCompletion(context.Background(), "task_1",
		[]StepRecord{records[0]}, 0.2, nil, false, true); err != nil {
		t.Fatalf("RecordTaskCompletion: %v", err)
	}
	es.ApplyTaskFailurePenalty(records)

	okSa := es.SkillAffinities["cap_a:skill_ok"]
	if okSa == nil || okSa.SampleCount != 2 {
		t.Fatalf("passing skill should get its local sample + 1 penalty, got %+v", okSa)
	}
	badSa := es.SkillAffinities["cap_b:skill_bad"]
	if badSa == nil {
		t.Fatal("the failing step's skill must be reachable by the penalty — it was not before this fix")
	}
	if badSa.SampleCount != 1 {
		t.Fatalf("failing skill should get exactly 1 penalty sample, got %d", badSa.SampleCount)
	}
	if badSa.ConfidenceDelta != lightFailurePenaltyDelta {
		t.Errorf("failing skill delta = %v, want %v", badSa.ConfidenceDelta, lightFailurePenaltyDelta)
	}
}

// TestApplyTaskFailurePenalty_SkipsSkippedStepSkills: a skipped step never ran
// its skills, so there is nothing to demote. Before, skipped steps sat in the
// filtered slice and were penalized like any other.
func TestApplyTaskFailurePenalty_SkipsSkippedStepSkills(t *testing.T) {
	es := newTestStore(t)
	records := []StepRecord{
		{RoleID: "role_a", Skills: []string{"skill_never_ran"}, Capability: "cap_a", Status: "skipped"},
	}
	es.ApplyTaskFailurePenalty(records)
	if sa, ok := es.SkillAffinities["cap_a:skill_never_ran"]; ok {
		t.Fatalf("skipped step's skill must not be penalized, got %+v", sa)
	}
}

// TestApplyTaskFailurePenalty_DedupesSameSkillAcrossOneTask ensures a skill used
// in two different steps of the same failed task only gets the supplementary
// penalty once, not once per step it appeared in.
func TestApplyTaskFailurePenalty_DedupesSameSkillAcrossOneTask(t *testing.T) {
	es := newTestStore(t)
	records := []StepRecord{
		{RoleID: "role_a", Skills: []string{"skill_x"}, Capability: "cap_a", Confidence: 0.7, Status: "ok"},
		{RoleID: "role_a", Skills: []string{"skill_x"}, Capability: "cap_a", Confidence: 0.6, Status: "failed"},
	}

	if err := es.RecordTaskCompletion(context.Background(), "task_1", records, 0.2, nil, false, true); err != nil {
		t.Fatalf("RecordTaskCompletion: %v", err)
	}
	es.ApplyTaskFailurePenalty(records)

	sa := es.SkillAffinities["cap_a:skill_x"]
	// 2 local updates (one per step) + 1 penalty (deduped across the task) = 3.
	if sa.SampleCount != 3 {
		t.Fatalf("expected SampleCount 3 (2 local + 1 deduped penalty), got %d", sa.SampleCount)
	}
}

// TestApplyTaskFailurePenalty_EmptyInput: the reflection path can be handed an
// empty set; the penalty is then a no-op rather than a panic.
func TestApplyTaskFailurePenalty_EmptyInput(t *testing.T) {
	es := newTestStore(t)
	es.ApplyTaskFailurePenalty(nil)
	es.ApplyTaskFailurePenalty([]StepRecord{})
	if len(es.SkillAffinities) != 0 {
		t.Fatalf("expected no affinities, got %v", es.SkillAffinities)
	}
}

// TestRecordTaskCompletion_NoLongerAppliesPenalty pins the contract change in
// the other direction: attributableFailure must not, by itself, nudge
// affinities any more. It still drives familyKeyStats.ConsecutiveFailures.
func TestRecordTaskCompletion_NoLongerAppliesPenalty(t *testing.T) {
	es := newTestStore(t)
	records := []StepRecord{
		{RoleID: "role_a", ModelID: "model_v1", Skills: []string{"skill_x"}, Capability: "cap_a", Confidence: 0.8, Status: "ok"},
	}
	if err := es.RecordTaskCompletion(context.Background(), "task_1", records, 0.2, nil, false, true); err != nil {
		t.Fatalf("RecordTaskCompletion: %v", err)
	}
	sa := es.SkillAffinities["cap_a:skill_x"]
	if sa == nil || sa.SampleCount != 1 {
		t.Fatalf("attributableFailure alone must not add a sample: %+v", sa)
	}
	// The coarse-layer failure counter is still driven by the flag.
	famKey := familyKey(records)
	if fs := es.familyKeyStats[famKey]; fs == nil || fs.ConsecutiveFailures != 1 {
		t.Fatalf("ConsecutiveFailures = %+v, want 1", es.familyKeyStats[famKey])
	}
}

// ── RoleProfile status accounting ─────────────────────────────────────────

// TestUpdateRoleProfile_SkippedIsNotAFailure is the audit finding: the old
// three-branch if/else sent every non-ok, non-partial status to FailureCount,
// so each skipped step manufactured a role failure.
func TestUpdateRoleProfile_SkippedIsNotAFailure(t *testing.T) {
	es := newTestStore(t)
	recs := []StepRecord{
		{RoleID: "r1", Capability: "cap", Status: "ok", Confidence: 0.8},
		{RoleID: "r1", Capability: "cap", Status: "skipped"},
		{RoleID: "r1", Capability: "cap", Status: "skipped"},
	}
	for i := range recs {
		es.updateRoleProfile(&recs[i])
	}
	rp := es.RoleProfiles["r1"]
	if rp.TotalRuns != 1 {
		t.Errorf("TotalRuns = %d, want 1 (skipped steps are not runs)", rp.TotalRuns)
	}
	if rp.SuccessCount != 1 || rp.FailureCount != 0 || rp.PartialCount != 0 {
		t.Errorf("counts = ok:%d partial:%d fail:%d, want 1/0/0", rp.SuccessCount, rp.PartialCount, rp.FailureCount)
	}
	if rp.AvgConfidence != 0.8 {
		t.Errorf("AvgConfidence = %v, want 0.8 (skipped steps must not dilute it)", rp.AvgConfidence)
	}
}

// TestUpdateRoleProfile_FailureStatusesCount asserts the statuses that really
// are failures still land in FailureCount — including "blocked" and the
// "error" the shadow-learning path writes.
func TestUpdateRoleProfile_FailureStatusesCount(t *testing.T) {
	es := newTestStore(t)
	for _, status := range []string{"failed", "blocked", "error"} {
		es.updateRoleProfile(&StepRecord{RoleID: "r1", Capability: "cap", Status: status})
	}
	rp := es.RoleProfiles["r1"]
	if rp.TotalRuns != 3 || rp.FailureCount != 3 {
		t.Fatalf("TotalRuns = %d FailureCount = %d, want 3/3 for failed/blocked/error", rp.TotalRuns, rp.FailureCount)
	}
}

// TestRecordTaskCompletion_SkippedStepContributesNothingToAggregates: the whole
// per-record loop skips skipped steps, so a skipped step's skills must not
// appear as affinity samples either.
func TestRecordTaskCompletion_SkippedStepContributesNothingToAggregates(t *testing.T) {
	es := newTestStore(t)
	records := []StepRecord{
		{RoleID: "r1", Skills: []string{"never_ran"}, Capability: "cap", Status: "skipped", Confidence: 0},
		{RoleID: "r2", Skills: []string{"ran"}, Capability: "cap", Status: "ok", Confidence: 0.7},
	}
	if err := es.RecordTaskCompletion(context.Background(), "t", records, 0.7, nil, true, false); err != nil {
		t.Fatalf("RecordTaskCompletion: %v", err)
	}
	if sa, ok := es.SkillAffinities["cap:never_ran"]; ok {
		t.Errorf("skipped step's skill must not become an affinity sample: %+v", sa)
	}
	if sa, ok := es.SkillAffinities["cap:ran"]; !ok || sa.SampleCount != 1 {
		t.Errorf("executed step's skill should have 1 sample, got %+v", sa)
	}
	if _, ok := es.RoleProfiles["r1"]; ok {
		t.Errorf("skipped step's role must not get a profile: %+v", es.RoleProfiles["r1"])
	}
}
