package config

// Provider health surface: the circuit breaker (RecordFailure/RecordSuccess),
// the health predicate that opens it and lets it auto-recover, and the
// cooldown / recovery-transition pair. Kept together because they are one
// state machine: a test that moves the failure threshold without the health
// window, or the cooldown without the recovery transition, reads as if it
// were asserting on something else.
//
// Split out of coverage_test.go (file size ratchet).

import (
	"testing"
	"time"
)

func TestRecordFailure_CircuitBreaker(t *testing.T) {
	r := &Registry{}
	for i := 0; i < 4; i++ {
		r.RecordFailure("p1")
	}
	if !r.IsHealthy("p1") {
		t.Error("expected healthy before 5 failures")
	}
	r.RecordFailure("p1")
	if r.IsHealthy("p1") {
		t.Error("expected unhealthy after 5 failures (circuit open)")
	}
}

func TestIsHealthy_NoHealthData(t *testing.T) {
	r := &Registry{}
	if !r.IsHealthy("p1") {
		t.Error("expected healthy when no health data")
	}
}

func TestIsHealthy_CircuitOpened(t *testing.T) {
	r := &Registry{}
	for i := 0; i < 5; i++ {
		r.RecordFailure("p1")
	}
	if r.IsHealthy("p1") {
		t.Error("expected unhealthy after 5 failures (circuit open)")
	}
}

func TestRecordFailure_BeyondThreshold(t *testing.T) {
	r := &Registry{}
	for i := 0; i < 10; i++ {
		r.RecordFailure("p1")
	}
	if r.IsHealthy("p1") {
		t.Error("expected unhealthy after 10 failures")
	}
}

func TestRecordSuccess_ResetsCircuit(t *testing.T) {
	r := &Registry{}
	for i := 0; i < 5; i++ {
		r.RecordFailure("p1")
	}
	if r.IsHealthy("p1") {
		t.Fatal("expected unhealthy after 5 failures")
	}
	r.RecordSuccess("p1")
	if !r.IsHealthy("p1") {
		t.Error("expected healthy after RecordSuccess resets circuit")
	}
}

func TestRecordSuccess_NoHealthData(t *testing.T) {
	r := &Registry{}
	// Should not panic when ProviderHealth is nil
	r.RecordSuccess("p1")
}

func TestRecordSuccess_NeverFailed(t *testing.T) {
	r := &Registry{ProviderHealth: make(map[string]*ProviderHealth)}
	// Should not panic when provider has no health entry
	r.RecordSuccess("p1")
}

func TestIsHealthy_AutoRecoveryAfter5Min(t *testing.T) {
	r := &Registry{ProviderHealth: make(map[string]*ProviderHealth)}
	// Manually set circuit opened with old LastFailure
	oldTime := time.Now().Add(-10 * time.Minute)
	r.ProviderHealth["p1"] = &ProviderHealth{
		CircuitOpened: true,
		FailureCount:  5,
		LastFailure:   oldTime,
	}
	if !r.IsHealthy("p1") {
		t.Error("expected healthy after 5+ minutes since last failure (auto-recovery)")
	}
}

func TestIsHealthy_Within5Min(t *testing.T) {
	r := &Registry{ProviderHealth: make(map[string]*ProviderHealth)}
	r.ProviderHealth["p1"] = &ProviderHealth{
		CircuitOpened: true,
		FailureCount:  5,
		LastFailure:   time.Now(),
	}
	if r.IsHealthy("p1") {
		t.Error("expected unhealthy within 5 minutes of last failure")
	}
}

func TestSetCooldown_IsCoolingDown(t *testing.T) {
	r := &Registry{}
	r.SetCooldown("p1", 100*time.Millisecond)
	cooling, remaining := r.IsCoolingDown("p1")
	if !cooling {
		t.Error("expected to be cooling down")
	}
	if remaining <= 0 {
		t.Errorf("expected positive remaining, got %v", remaining)
	}
}

func TestSetCooldown_Expired(t *testing.T) {
	r := &Registry{}
	r.SetCooldown("p1", 1*time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	cooling, _ := r.IsCoolingDown("p1")
	if cooling {
		t.Error("expected NOT cooling down after expiry")
	}
}

func TestCheckRecovery_NoCooldown(t *testing.T) {
	r := &Registry{}
	if r.CheckRecovery("p1") {
		t.Error("expected false when no cooldown history")
	}
}

func TestCheckRecovery_TransitionDetected(t *testing.T) {
	r := &Registry{}
	r.SetCooldown("p1", 50*time.Millisecond)
	// First call while still cooling down — sets WasCoolingDown=true, returns false
	if r.CheckRecovery("p1") {
		t.Error("expected false on first call while still cooling down")
	}
	time.Sleep(60 * time.Millisecond)
	// Second call after cooldown expired — WasCoolingDown was true, now recovered → true
	if !r.CheckRecovery("p1") {
		t.Error("expected recovery transition to be detected")
	}
	// Third call: already recovered, no transition → false
	if r.CheckRecovery("p1") {
		t.Error("expected false on third call after recovery already detected")
	}
}
