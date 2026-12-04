package chat

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// ActorRegistry manages the set of Actors attached to a ChatSession.
// Actors are registered on Start and unregistered on Stop. The registry
// provides lookup (for Command routing), bulk Stop (for session teardown),
// and bulk Snapshot (for crash recovery).
//
// Thread-safe: all methods take the registry's mutex.
type ActorRegistry struct {
	mu     sync.Mutex
	actors map[string]Actor
}

func NewActorRegistry() *ActorRegistry {
	return &ActorRegistry{actors: make(map[string]Actor)}
}

// Register adds an actor to the registry. Returns an error if an actor
// with the same ID is already registered.
func (r *ActorRegistry) Register(a Actor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.actors[a.ID()]; exists {
		return fmt.Errorf("actor %s already registered", a.ID())
	}
	r.actors[a.ID()] = a
	return nil
}

// Get returns the actor with the given ID, or (nil, false) if not found.
func (r *ActorRegistry) Get(id string) (Actor, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[id]
	return a, ok
}

// Unregister removes an actor from the registry. Does not call Stop —
// the caller is responsible for stopping the actor first.
func (r *ActorRegistry) Unregister(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.actors, id)
}

// IDs returns the IDs of all registered actors.
func (r *ActorRegistry) IDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.actors))
	for id := range r.actors {
		ids = append(ids, id)
	}
	return ids
}

// StopAll stops every registered actor and clears the registry.
// Each actor gets a 5-second timeout. An actor that doesn't stop in time
// is logged and skipped — it will be orphaned, but the registry moves on
// so that a stuck actor doesn't block session teardown.
func (r *ActorRegistry) StopAll() error {
	r.mu.Lock()
	actors := make([]Actor, 0, len(r.actors))
	for _, a := range r.actors {
		actors = append(actors, a)
	}
	r.actors = make(map[string]Actor)
	r.mu.Unlock()

	var firstErr error
	for _, a := range actors {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := a.Stop(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
		cancel()
	}
	return firstErr
}

// SnapshotAll captures snapshots from all registered actors. Returns a
// map of actorID → snapshot bytes. Actors that fail to snapshot are
// omitted from the result (their entry is nil).
func (r *ActorRegistry) SnapshotAll() (map[string][]byte, error) {
	r.mu.Lock()
	actors := make([]Actor, 0, len(r.actors))
	for _, a := range r.actors {
		actors = append(actors, a)
	}
	r.mu.Unlock()

	result := make(map[string][]byte, len(actors))
	for _, a := range actors {
		snap, err := a.Snapshot()
		if err != nil {
			continue
		}
		result[a.ID()] = snap
	}
	return result, nil
}
