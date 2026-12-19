// Package grant provides a unified authorization registry that consolidates
// four previously disconnected grant mechanisms:
//
//   - mount-policy ApprovalRecord  (schemas/mcp_mount_approval.go)
//   - AgentUIOptInCard session ticket (frontend/optinContract.ts)
//   - OAuth /authorize consent      (pkg/oauth/server.go)
//   - confirmation PolicyMemory     (core/confirmation/policy.go)
//
// Each mechanism had its own storage, TTL semantics, revocation support,
// and visibility. GrantRegistry unifies them behind a single interface
// with consistent TTL, revocation, listing, and audit fields.
//
// This is Step 1 of a 4-step migration:
//   Step 1 — create the abstraction (this package)
//   Step 2 — adapt PolicyMemory to delegate here
//   Step 3 — adapt ApprovalRecord (involves persistence)
//   Step 4 — adapt OAuth consent + AgentUIOptInCard
package grant

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// GrantType classifies the source of an authorization.
type GrantType string

const (
	// GrantTypeMount is for MCP/skill mount approvals (formerly ApprovalRecord).
	GrantTypeMount GrantType = "mount"
	// GrantTypeSession is for AgentUI opt-in session-level tickets.
	GrantTypeSession GrantType = "session"
	// GrantTypeOAuth is for OAuth scope consent grants.
	GrantTypeOAuth GrantType = "oauth"
	// GrantTypeTool is for confirmation "always allow" per-tool grants.
	GrantTypeTool GrantType = "tool"
	// GrantTypeChannel is for chat input channel user authorization
	// (Telegram admin IDs, Bilibili admin OpenIDs). The grant's Scope
	// field stores the user's tier (admin|authorized). Subject format:
	// "{channel}:user:{userID}".
	GrantTypeChannel GrantType = "channel"
)

// DefaultTTL bounds every grant that does not declare its own expiry.
// A grant without a TTL is a permanent permission held in memory that the
// operator can neither see nor revoke — that is a bug with a checkbox on top.
const DefaultTTL = 24 * time.Hour

// Grant is the unified authorization record.
type Grant struct {
	ID           string    `json:"id"`                      // grant_id (UUID)
	Type         GrantType `json:"type"`                    // mount/session/oauth/tool
	Subject      string    `json:"subject"`                 // mcp_id / skill_id / tool_name / oauth_scope
	Scope        string    `json:"scope,omitempty"`         // human-readable scope description
	IssuedAt     time.Time `json:"issued_at"`               // when the grant was created
	ExpiresAt    time.Time `json:"expires_at"`              // when the grant expires (zero = use DefaultTTL)
	RevokedAt    time.Time `json:"revoked_at,omitempty"`    // when the grant was revoked (zero = not revoked)
	ApproverID   string    `json:"approver_id,omitempty"`   // who approved
	Channel      string    `json:"channel,omitempty"`       // web|telegram|mcp|admin
	AdminCeiling string    `json:"admin_ceiling,omitempty"` // admin-imposed upper bound
	AuditRef     string    `json:"audit_ref,omitempty"`     // audit log reference
	TaskID       string    `json:"task_id,omitempty"`       // associated task (mount type)
}

// IsExpired reports whether the grant has passed its expiry.
func (g Grant) IsExpired(now time.Time) bool {
	if g.ExpiresAt.IsZero() {
		return false
	}
	return now.After(g.ExpiresAt)
}

// IsRevoked reports whether the grant has been revoked.
func (g Grant) IsRevoked() bool {
	return !g.RevokedAt.IsZero()
}

// IsActive reports whether the grant is still valid (not expired, not revoked).
func (g Grant) IsActive(now time.Time) bool {
	return !g.IsRevoked() && !g.IsExpired(now)
}

// Registry is the unified authorization management interface.
type Registry interface {
	// Grant creates an authorization record and returns its ID.
	// If ExpiresAt is zero, DefaultTTL is applied from IssuedAt (or now).
	Grant(ctx context.Context, g Grant) (string, error)

	// Revoke marks a grant as revoked by its ID.
	Revoke(ctx context.Context, grantID string) error

	// RevokeBySubject revokes all active grants matching the type+subject.
	// Returns the number of grants revoked.
	RevokeBySubject(ctx context.Context, grantType GrantType, subject string) (int, error)

	// IsGranted reports whether an active grant exists for the type+subject.
	IsGranted(ctx context.Context, grantType GrantType, subject string) bool

	// List returns all active (non-expired, non-revoked) grants of the given type.
	// If grantType is empty, returns all active grants regardless of type.
	List(ctx context.Context, grantType GrantType) ([]Grant, error)

	// ListAll returns all grants including expired and revoked ones (for audit).
	ListAll(ctx context.Context) ([]Grant, error)

	// CleanupExpired removes expired grants from the in-memory store.
	// Returns the number of grants removed.
	CleanupExpired(ctx context.Context) int
}

// NewRegistry creates a new in-memory Registry with the system clock.
func NewRegistry() Registry {
	return NewRegistryWithClock(time.Now)
}

// NewRegistryWithClock creates a Registry whose time checks use the provided
// clock function. This allows callers (e.g. confirmation.PolicyMemory) to
// inject their own nowFunc so test-time clock manipulation propagates here.
func NewRegistryWithClock(now func() time.Time) Registry {
	return &memoryRegistry{
		grants: make(map[string]*Grant),
		now:    now,
	}
}

// memoryRegistry is the default in-memory implementation.
// Grants do not survive a restart, which is the intended narrow blast radius.
type memoryRegistry struct {
	mu     sync.RWMutex
	grants map[string]*Grant
	now    func() time.Time
}

func (r *memoryRegistry) Grant(ctx context.Context, g Grant) (string, error) {
	if g.ID == "" {
		g.ID = uuid.NewString()
	}
	if g.IssuedAt.IsZero() {
		g.IssuedAt = r.now()
	}
	if g.ExpiresAt.IsZero() {
		g.ExpiresAt = g.IssuedAt.Add(DefaultTTL)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.grants[g.ID] = &g
	return g.ID, nil
}

func (r *memoryRegistry) Revoke(ctx context.Context, grantID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.grants[grantID]
	if !ok || g.IsRevoked() {
		return nil
	}
	g.RevokedAt = r.now()
	return nil
}

func (r *memoryRegistry) RevokeBySubject(ctx context.Context, grantType GrantType, subject string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	count := 0
	for _, g := range r.grants {
		if g.Type == grantType && g.Subject == subject && g.IsActive(now) {
			g.RevokedAt = now
			count++
		}
	}
	return count, nil
}

func (r *memoryRegistry) IsGranted(ctx context.Context, grantType GrantType, subject string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := r.now()
	for _, g := range r.grants {
		if g.Type == grantType && g.Subject == subject && g.IsActive(now) {
			return true
		}
	}
	return false
}

func (r *memoryRegistry) List(ctx context.Context, grantType GrantType) ([]Grant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := r.now()
	out := make([]Grant, 0)
	for _, g := range r.grants {
		if !g.IsActive(now) {
			continue
		}
		if grantType == "" || g.Type == grantType {
			out = append(out, *g)
		}
	}
	return out, nil
}

func (r *memoryRegistry) ListAll(ctx context.Context) ([]Grant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Grant, 0, len(r.grants))
	for _, g := range r.grants {
		out = append(out, *g)
	}
	return out, nil
}

func (r *memoryRegistry) CleanupExpired(ctx context.Context) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	count := 0
	for id, g := range r.grants {
		if g.IsExpired(now) && !g.IsRevoked() {
			delete(r.grants, id)
			count++
		}
	}
	return count
}
