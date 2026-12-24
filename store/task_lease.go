package store

import (
	"context"
	"database/sql"
	"time"
)

// Task ownership has two halves and they answer different questions.
//
// The FENCE (store/interfaces.go FenceStore, core/scheduler_fence.go) answers
// "who may write this task's state": fence_owner + fence_seq, claimed by a
// single-transaction CAS, and every persist re-checks the pair before writing.
// It is about not corrupting the ledger.
//
// The LEASE (this file) answers "who may RUN this task": a time-bounded claim
// that another instance can see and respect. It is about not duplicating work.
//
// Fencing alone does not stop a duplicate run. A claim is preemption by design —
// the claimer writes seq+1 and starts driving without consulting the holder — so
// two live instances both execute the same task, both fire external MCP calls,
// and only one of them has its writes rejected afterwards. The losing executor
// does get cancelled (recordFenceLoss), but the tokens and the side effects are
// already spent. A lease closes that window: with an unexpired lease held by
// someone else, the second instance does not start at all.
//
// Stability across restarts matters here, which is why the lease carries an
// instance id rather than a process token:
//
//   - Instance ("who am I, durably") is read from <dataDir>/instance-id, so a
//     restarted process recognises its own unfinished tasks and resumes them
//     immediately — its own lease is never "someone else's", no matter how much
//     of the TTL is left. That is the whole point of asking for a stable id:
//     crash recovery must not wait out a lease.
//   - Nonce ("which process, right now") is per process. It exists only because
//     a stable id creates one blind spot: two processes sharing one data
//     directory would present the same instance and each would think the lease
//     is its own. With the nonce, "same instance, different process" is
//     detectable and reported instead of silently double-running.
//
// Both are advisory in the same sense the fence is: a holder that cannot renew
// (DB down) keeps running until its executor notices, because the alternative —
// self-terminating on a failed write — is worse than a short duplicate.

// Lease is the observable state of one task's claim.
type Lease struct {
	Instance  string    `json:"instance"`
	Nonce     string    `json:"nonce"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Expired reports whether the lease has lapsed at now. A zero ExpiresAt means
// "no lease has ever been taken" and counts as expired, so a task written before
// this code existed is adoptable exactly as it was.
func (l Lease) Expired(now time.Time) bool {
	return l.ExpiresAt.IsZero() || !l.ExpiresAt.After(now)
}

// HeldByOther reports whether a live lease belongs to a different instance.
func (l Lease) HeldByOther(instance string, now time.Time) bool {
	return !l.Expired(now) && l.Instance != "" && l.Instance != instance
}

// LeaseRefusal says why a lease was not granted, in terms the caller can log
// without re-reading the state.
type LeaseRefusal string

const (
	LeaseGranted          LeaseRefusal = ""
	LeaseHeldElsewhere    LeaseRefusal = "held_elsewhere"    // live lease, another instance
	LeaseIdentityConflict LeaseRefusal = "identity_conflict" // same instance, different process
)

// LeaseResult is the outcome of AcquireLease.
type LeaseResult struct {
	Lease
	Acquired bool
	Reason   LeaseRefusal
	// TookOver is true when the acquisition replaced an EXPIRED lease that
	// belonged to someone else. The caller emits a distinct event for it: a
	// takeover means an instance died mid-task (or stalled past the TTL), which
	// is exactly the signal an operator tunes the TTL with.
	TookOver bool
}

// LeaseStore is implemented by a task backend that can hold a per-task lease.
// Detected by type assertion (same pattern as FenceStore): a backend without it
// runs unleased, which is the pre-lease behaviour.
type LeaseStore interface {
	// AcquireLease claims the lease for (instance, nonce) for ttl.
	//
	// It succeeds when no lease exists, when the current lease has expired, or
	// when the lease is already this process's. It refuses when another
	// instance holds an unexpired lease (LeaseHeldElsewhere) or when the same
	// instance is held by a different process (LeaseIdentityConflict) — the
	// second case is a misconfiguration the caller must surface, not retry.
	AcquireLease(ctx context.Context, taskID, instance, nonce string, ttl time.Duration) (LeaseResult, error)

	// RenewLease extends an existing lease. Returns false when the lease is no
	// longer this process's (taken over, released, or the row is gone): that is
	// a lost lease, and the caller must stop driving rather than keep renewing.
	RenewLease(ctx context.Context, taskID, instance, nonce string, ttl time.Duration) (bool, error)

	// LeaseState reads the current lease without changing it.
	LeaseState(ctx context.Context, taskID string) (Lease, error)

	// ReleaseLease drops the lease if this process still holds it, so a
	// finished task does not keep its slot for the rest of the TTL.
	ReleaseLease(ctx context.Context, taskID, instance, nonce string) error
}

// AcquireLease implements LeaseStore. One transaction: read the current lease,
// decide, then CAS on the value that was read, so a claim landing in between
// loses instead of overwriting.
func (b *SQLiteTaskBackend) AcquireLease(ctx context.Context, taskID, instance, nonce string, ttl time.Duration) (LeaseResult, error) {
	now := time.Now()
	expiry := now.Add(ttl)

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return LeaseResult{}, err
	}
	defer tx.Rollback()

	var haveInstance, haveNonce sql.NullString
	var haveExpires sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT owner_instance, lease_nonce, lease_expires_at FROM tasks WHERE task_id=?`, taskID).
		Scan(&haveInstance, &haveNonce, &haveExpires)
	switch {
	case err == sql.ErrNoRows:
		// No row yet: nobody has written this task, so nobody can hold it. The
		// lease is recorded on the first write (SaveTaskFenced claims the fence,
		// which stamps the row); refusing here would block adoption of a task
		// that only exists as a manifest on disk.
		return LeaseResult{Lease: Lease{Instance: instance, Nonce: nonce, ExpiresAt: expiry}, Acquired: true}, nil
	case err != nil:
		return LeaseResult{}, err
	}

	current := Lease{Instance: haveInstance.String, Nonce: haveNonce.String}
	if haveExpires.Valid && haveExpires.Int64 > 0 {
		current.ExpiresAt = time.Unix(0, haveExpires.Int64)
	}

	if current.HeldByOther(instance, now) {
		return LeaseResult{Lease: current, Reason: LeaseHeldElsewhere}, nil
	}
	if !current.Expired(now) && current.Instance == instance && current.Nonce != "" && current.Nonce != nonce {
		return LeaseResult{Lease: current, Reason: LeaseIdentityConflict}, nil
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE tasks SET owner_instance=?, lease_nonce=?, lease_expires_at=?
		WHERE task_id=? AND COALESCE(owner_instance,'')=? AND COALESCE(lease_expires_at,0)=?`,
		instance, nonce, expiry.UnixNano(), taskID, current.Instance, haveExpires.Int64)
	if err != nil {
		return LeaseResult{}, err
	}
	if rows, _ := res.RowsAffected(); rows != 1 {
		// Lost the CAS: somebody wrote the lease between the read and the
		// update. Report it as held elsewhere regardless of who won — the
		// caller's next cycle re-reads and decides again.
		return LeaseResult{Lease: current, Reason: LeaseHeldElsewhere}, nil
	}
	if err := tx.Commit(); err != nil {
		return LeaseResult{}, err
	}

	tookOver := current.Expired(now) && current.Instance != "" && current.Instance != instance
	return LeaseResult{
		Lease:    Lease{Instance: instance, Nonce: nonce, ExpiresAt: expiry},
		Acquired: true,
		TookOver: tookOver,
	}, nil
}

// RenewLease implements LeaseStore. Conditional on the nonce so a process whose
// identity was taken over by a sibling cannot extend the sibling's lease.
func (b *SQLiteTaskBackend) RenewLease(ctx context.Context, taskID, instance, nonce string, ttl time.Duration) (bool, error) {
	expiry := time.Now().Add(ttl)
	res, err := b.db.ExecContext(ctx,
		`UPDATE tasks SET lease_expires_at=? WHERE task_id=? AND owner_instance=? AND lease_nonce=?`,
		expiry.UnixNano(), taskID, instance, nonce)
	if err != nil {
		return false, err
	}
	rows, _ := res.RowsAffected()
	return rows == 1, nil
}

// LeaseState implements LeaseStore.
func (b *SQLiteTaskBackend) LeaseState(ctx context.Context, taskID string) (Lease, error) {
	var instance, nonce sql.NullString
	var expires sql.NullInt64
	err := b.db.QueryRowContext(ctx,
		`SELECT owner_instance, lease_nonce, lease_expires_at FROM tasks WHERE task_id=?`, taskID).
		Scan(&instance, &nonce, &expires)
	if err == sql.ErrNoRows {
		return Lease{}, nil
	}
	if err != nil {
		return Lease{}, err
	}
	lease := Lease{Instance: instance.String, Nonce: nonce.String}
	if expires.Valid && expires.Int64 > 0 {
		lease.ExpiresAt = time.Unix(0, expires.Int64)
	}
	return lease, nil
}

// ReleaseLease implements LeaseStore. Clearing to 0 rather than NULL keeps the
// COALESCE-based CAS in AcquireLease uniform.
//
// owner_instance is cleared too, and that is load-bearing rather than tidy: the
// next acquirer decides "takeover" by seeing an expired lease that still names
// someone. A released lease names nobody, so finishing a task and dying mid-task
// stay distinguishable — the first is not worth a takeover event, the second is
// the signal the TTL gets tuned with.
func (b *SQLiteTaskBackend) ReleaseLease(ctx context.Context, taskID, instance, nonce string) error {
	_, err := b.db.ExecContext(ctx,
		`UPDATE tasks SET lease_expires_at=0, lease_nonce='', owner_instance='' WHERE task_id=? AND owner_instance=? AND lease_nonce=?`,
		taskID, instance, nonce)
	return err
}
