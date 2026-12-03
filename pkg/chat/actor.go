package chat

import (
	"context"
	"time"
)

// Actor is a long-lived, stateful execution container — the counterpart to
// Delegate (which produces a task with a terminal state). An Actor has no
// terminal state: it runs until Stop. It holds process-level state in a
// struct, recovers from Snapshot after crashes, and accepts Commands from
// the main turn or external triggers (web/TG kill switch).
//
// Three hard constraints (CHAT_MODALITY_AND_ACTOR_DESIGN.md §2.3):
//  1. Events MUST go through session.AddEvent — no second bus.
//  2. Snapshot MUST be serializable to outputBase/<session>/actor_snapshots/.
//  3. Stop MUST be idempotent and triggerable from both web and TG.
//
// Relationship to ChatHarness.Run:
//   Run  = one bounded ReAct loop (has MaxTurns, terminal state)
//   Actor = unbounded loop host; each iteration may call Run
//   The Actor's for-loop provides continuity; Run provides one round of reasoning.
type Actor interface {
	// ID returns the actor's unique identifier within its registry.
	ID() string

	// Start launches the actor's long-running loop. The actor emits events
	// through out (which writes to the session's event ring buffer). Start
	// must return immediately after launching the loop — it must NOT block.
	Start(ctx context.Context, out EventSink) error

	// Command sends a non-blocking instruction to the actor. Commands are
	// idempotent (by ID), ordered, and auditable via command_ack events.
	// Returns an error if the command cannot be accepted (unknown actor,
	// invalid action), not if the action itself fails — action results
	// flow back as events.
	Command(ctx context.Context, cmd Command) error

	// Snapshot serializes the actor's current state for crash recovery.
	// Must be safe to call while the actor is running.
	Snapshot() ([]byte, error)

	// Restore replaces the actor's state from a prior Snapshot.
	// Called after crash recovery before Start. The actor must not be
	// running when Restore is called.
	Restore(snapshot []byte) error

	// Stop terminates the actor's loop. Must be idempotent (safe to call
	// multiple times). Must return within a bounded time (e.g. 5s) —
	// kill switch relies on this. The actor should save a final Snapshot
	// before exiting if possible, but must not block on Snapshot if the
	// context is cancelled.
	Stop(ctx context.Context) error
}

// EventSink is the write interface Actors use to emit events. It routes to
// ChatSession.AddEvent, ensuring all actor events are visible through
// EventsAfter — the single source of truth.
type EventSink interface {
	Emit(ev ChatEvent) error
}

// Command is a non-blocking instruction sent to an Actor. Commands are the
// only way the main turn or external triggers can influence a running actor.
//
// Semantics (CHAT_MODALITY_AND_ACTOR_DESIGN.md §2.5.8):
//   - ID is idempotent: duplicate delivery executes only once.
//   - preempt=true: actor saves Snapshot, switches target, returns
//     command_ack{status:"preempted"}.
//   - Results flow back as action events, not through Command return values.
type Command struct {
	ID          string         `json:"id"`           // idempotent key
	Target      string         `json:"target"`       // "actor:desktop"
	Action      string         `json:"action"`       // "press" / "stop" / "snapshot"
	Params      map[string]any `json:"params,omitempty"`
	DeadlineMs  int            `json:"deadline_ms,omitempty"`
	Preempt     bool           `json:"preempt,omitempty"`
	IssuedBy    string         `json:"issued_by"`    // "session:abc" / "web" / "telegram"
	ApprovalRef string         `json:"approval_ref,omitempty"`
}

// CommandAck is the receipt an Actor emits after processing a Command.
// Flows back as a ChatEvent of type "command_ack" with this in Meta.
type CommandAck struct {
	ID     string `json:"id"`
	Status string `json:"status"` // "applied" / "rejected" / "preempted" / "error"
	Detail string `json:"detail,omitempty"`
}

// sessionEventSink adapts ChatSession to the EventSink interface.
// All events emitted through this sink go through AddEvent, which assigns
// the next sequence number and notifies subscribers — ensuring Actors are
// fully integrated with the existing event flow.
type sessionEventSink struct {
	session *ChatSession
}

func NewSessionEventSink(session *ChatSession) EventSink {
	return &sessionEventSink{session: session}
}

func (s *sessionEventSink) Emit(ev ChatEvent) error {
	s.session.AddEvent(ev)
	return nil
}

// KillSwitch provides immediate, unconditional termination of actors.
// It is the highest-priority Command: it bypasses the normal Command queue
// and calls Stop directly. Must be triggerable from both web and TG.
//
// Kill differs from Stop in that Kill does not wait for the current tick
// to complete — it cancels the actor's context immediately. The actor's
// Stop implementation must honor context cancellation.
type KillSwitch struct {
	registry *ActorRegistry
}

func NewKillSwitch(registry *ActorRegistry) *KillSwitch {
	return &KillSwitch{registry: registry}
}

// Kill terminates a specific actor by ID. Returns immediately after
// calling Stop — does not wait for the actor's loop to observe the stop.
func (k *KillSwitch) Kill(actorID string) error {
	actor, ok := k.registry.Get(actorID)
	if !ok {
		return nil // already stopped or never existed — idempotent
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return actor.Stop(ctx)
}

// KillAll terminates all registered actors. Used on session destruction
// or global shutdown.
func (k *KillSwitch) KillAll() error {
	return k.registry.StopAll()
}
