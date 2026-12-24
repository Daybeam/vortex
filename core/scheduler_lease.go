package core

// Task lease: the time-bounded half of task ownership.
//
// The fence (core/scheduler_fence.go) answers "who may WRITE this task's state"
// and is complete: fence_owner/fence_seq, single-transaction CAS, and every
// persist re-checks the pair. It does not answer "who may RUN this task", and
// deliberately so — a claim there is preemption. Two live instances therefore
// both execute the same task; both fire external MCP calls; only the loser's
// writes are refused, one persist later. The tokens and the side effects are
// gone by then.
//
// The lease closes that window. Before an executor starts, it takes a
// time-bounded lease on the task (store/task_lease.go). If another instance
// holds an unexpired lease, this one does not start at all. Two identities make
// that work without breaking crash recovery:
//
//	instance — stable across restarts, read from <dataDir>/instance-id. A
//	           restarted process therefore recognises its OWN unfinished tasks
//	           and resumes them immediately; its own lease is never "someone
//	           else's", no matter how much TTL is left. This is the point of a
//	           stable id: recovery must not wait out a lease.
//	nonce    — per process. Exists only because a stable id has one blind spot:
//	           two processes sharing a data directory present the same instance,
//	           so each would read the lease as its own. With the nonce, that
//	           case is reported (task_lease_identity_conflict) instead of
//	           silently double-running.
//
// Deliberately not done here: no leader election, no HA. Two instances still
// both run the tasks they each created; the lease only stops them from both
// running the SAME task. Leader election is a single-active-instance concern and
// belongs to pkg/ha (docs/plan/HUB_HA_PRIMARY_STANDBY_DESIGN.md).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/store"
)

// Lease timings. Heartbeat well inside the TTL so a slow tick is not a lost
// lease: 60s beats against a 300s expiry tolerates four missed renewals before
// anyone can take the task. Both are operator-tunable because the right numbers
// depend on task length and DB latency — tune them from the event stream, not
// from a guess: a non-zero rate of task_lease_expired means the TTL is short,
// a non-zero rate of task_lease_renew_failed means the heartbeat is too tight
// or the DB is stalling.
const (
	defaultLeaseHeartbeat = 60 * time.Second
	defaultLeaseTTL       = 300 * time.Second
)

func leaseHeartbeat() time.Duration {
	return envSeconds("VORTEX_LEASE_HEARTBEAT_SECONDS", defaultLeaseHeartbeat)
}

func leaseTTL() time.Duration {
	return envSeconds("VORTEX_LEASE_TTL_SECONDS", defaultLeaseTTL)
}

func envSeconds(name string, fallback time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return fallback
}

var leaseNonceSeq atomic.Int64

// resolveInstanceID returns this engine's durable identity.
//
// It lives in a file rather than in the process because the whole point is
// surviving a restart: <dataDir>/instance-id is created once, with O_EXCL so two
// processes booting simultaneously cannot disagree about its contents, and read
// back by every later boot. VORTEX_INSTANCE_ID overrides it for deployments that
// want the identity to come from the orchestrator (containers with an ephemeral
// data dir, tests that need a fixed name).
//
// Resolved per engine, not once per process: two engines built in one process can
// legitimately point at different data dirs (tests, and the in-process
// multi-workspace host the fence comments anticipate), and a package-level
// sync.Once would silently give the second one the first one's identity.
//
// A read-only or unwritable data dir is not fatal: the identity falls back to
// host-pid-nanotime, which is exactly the pre-lease fence token — losing
// restart-recognition is a degradation, never a reason to refuse to boot.
func resolveInstanceID(dataDir string) string {
	if v := strings.TrimSpace(os.Getenv("VORTEX_INSTANCE_ID")); v != "" {
		return v
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknownhost"
	}
	id, ok := readOrCreateInstanceFile(dataDir)
	if !ok {
		return fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())
	}
	return host + "#" + id
}

func readOrCreateInstanceFile(dataDir string) (string, bool) {
	if dataDir == "" {
		return "", false
	}
	path := filepath.Join(dataDir, "instance-id")
	if data, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id, true
		}
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", false
	}
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", false
	}
	id := hex.EncodeToString(buf)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		// Lost the create race (or the dir is read-only): re-read, because the
		// winner's id is the right answer for this deployment.
		if data, readErr := os.ReadFile(path); readErr == nil {
			if existing := strings.TrimSpace(string(data)); existing != "" {
				return existing, true
			}
		}
		return "", false
	}
	defer f.Close()
	if _, err := f.WriteString(id + "\n"); err != nil {
		return "", false
	}
	return id, true
}

// leaseNonce names this engine, not merely this process: the counter keeps two
// engines built inside one process distinguishable (tests, in-process hosts),
// while the pid+nanotime keeps them distinguishable from an earlier process when
// the pid is reused after a restart.
func leaseNonce() string {
	return fmt.Sprintf("%d-%d-%d", os.Getpid(), time.Now().UnixNano(), leaseNonceSeq.Add(1))
}

// leaseStore returns the task registry as a LeaseStore, or nil when the backend
// cannot hold leases (file-mode deployments, test registries). A nil store means
// "run unleased" — the same graceful degradation FenceStore has.
func (s *DirectedEngine) leaseStore() store.LeaseStore {
	ls, ok := s.taskRegistry().(store.LeaseStore)
	if !ok {
		return nil
	}
	return ls
}

// leaseIdentity is this engine's (instance, nonce) pair.
func (s *DirectedEngine) leaseIdentity() (string, string) {
	return s.instanceID, s.leaseNonce
}

// admitTask is the pre-execution gate. Returns false when another live instance
// holds the task, in which case the caller must not adopt or drive it.
//
// This is the "skip, do not preempt" half of the decision: preemption is what
// the fence already does, and doing it here would re-create the double-run
// window the lease exists to remove. The cost is bounded by the TTL and only
// applies to a dead RIVAL — this instance's own tasks are never refused.
func (s *DirectedEngine) admitTask(taskID string) bool {
	ls := s.leaseStore()
	if ls == nil {
		return true // unleased backend: keep pre-lease behaviour
	}
	instance, nonce := s.leaseIdentity()
	res, err := ls.AcquireLease(s.lifecycleCtx, taskID, instance, nonce, leaseTTL())
	if err != nil {
		// Fail-open by design: a DB error must not stop this instance from
		// running its own work. The fence still protects the ledger.
		s.logLeaseEvent(obs.EventTaskLeaseRenewFailed, taskID, map[string]any{
			"reason": "acquire_error", "error": err.Error(),
		})
		return true
	}
	if res.Acquired {
		if res.TookOver {
			s.logLeaseEvent(obs.EventTaskLeaseExpired, taskID, map[string]any{
				"previous_owner": res.Lease.Instance,
				"ttl_s":          int(leaseTTL().Seconds()),
			})
		} else {
			s.logLeaseEvent(obs.EventTaskLeaseAcquired, taskID, map[string]any{
				"ttl_s": int(leaseTTL().Seconds()),
			})
		}
		return true
	}
	switch res.Reason {
	case store.LeaseIdentityConflict:
		s.logLeaseEvent(obs.EventTaskLeaseIdentityConflict, taskID, map[string]any{
			"instance":     res.Lease.Instance,
			"holder_nonce": res.Lease.Nonce,
			"my_nonce":     nonce,
			"action":       "refused: two processes share one instance id (same data dir)",
		})
	case store.LeaseHeldElsewhere:
		s.logLeaseEvent(obs.EventTaskLeaseHeldElsewhere, taskID, map[string]any{
			"holder":       res.Lease.Instance,
			"expires_in_s": int(time.Until(res.Lease.ExpiresAt).Seconds()),
		})
	}
	return false
}

// leaseHeartbeatLoop renews the lease until ctx ends. A failed renewal is
// logged but not fatal on the first miss — a transient DB stall must not kill a
// running task. A renewal that reports the lease is gone (taken over or
// released) does stop it, because continuing would mean two executors.
func (s *DirectedEngine) leaseHeartbeatLoop(ctx context.Context, taskID string) {
	ls := s.leaseStore()
	if ls == nil {
		return
	}
	instance, nonce := s.leaseIdentity()
	ticker := time.NewTicker(leaseHeartbeat())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			held, err := ls.RenewLease(ctx, taskID, instance, nonce, leaseTTL())
			if err != nil {
				s.logLeaseEvent(obs.EventTaskLeaseRenewFailed, taskID, map[string]any{"error": err.Error()})
				continue
			}
			if !held {
				s.logLeaseEvent(obs.EventTaskLeaseRenewFailed, taskID, map[string]any{
					"reason": "lease_lost",
					"action": "executor cancelled",
				})
				if c, ok := s.fenceCancels.Load(taskID); ok {
					if cancel, ok := c.(context.CancelFunc); ok {
						cancel()
					}
				}
				return
			}
		}
	}
}

// releaseTaskLease gives the slot back when this engine stops driving the task,
// so a completed task is not held for the rest of its TTL.
func (s *DirectedEngine) releaseTaskLease(taskID string) {
	ls := s.leaseStore()
	if ls == nil {
		return
	}
	instance, nonce := s.leaseIdentity()
	_ = ls.ReleaseLease(s.lifecycleCtx, taskID, instance, nonce)
}

func (s *DirectedEngine) logLeaseEvent(ev obs.EventType, taskID string, ctx map[string]any) {
	if s.logger == nil {
		return
	}
	ctx["heartbeat_s"] = int(leaseHeartbeat().Seconds())
	s.logger.Log(ev, taskID, "", ctx)
}
