package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/store"
)

// The store half of the chat session model: it owns the in-memory session map,
// the LRU eviction, the DB/JSON persistence and the pending-reply rows.
//
// Split out of chat_session.go, which keeps ChatSession itself (the message
// tree, branching, events, client-id resolution). They were already separate
// concerns touching only through GetOrCreate/Persist, and the store half is the
// one that has to think about locks across I/O.
// ChatSessionStore owns in-memory sessions and persists each to a JSON file
// and/or SQLite backend (A20 DB collapse).
type ChatSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*ChatSession
	dir      string
	backend  store.IChatBackend

	// lifecycleCtx is used as the parent context for DB operations
	// (audit C-12). When nil, context.Background() is used.
	lifecycleCtx context.Context
}

func NewChatSessionStore(dir string, backend store.IChatBackend) *ChatSessionStore {
	if dir == "" {
		dir = filepath.Join("outputs", "chat")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Printf("WARN: chat_session: failed to create session dir %s: %v", dir, err)
	}
	return &ChatSessionStore{sessions: make(map[string]*ChatSession), dir: dir, backend: backend}
}

// SetLifecycleContext sets the parent context for DB operations (audit C-12).
// When set, DB saves can be cancelled by shutdown via this context.
func (st *ChatSessionStore) SetLifecycleContext(ctx context.Context) {
	st.mu.Lock()
	st.lifecycleCtx = ctx
	st.mu.Unlock()
}

// dbCtx returns the context to use for DB operations (audit C-12).
func (st *ChatSessionStore) dbCtx() (context.Context, context.CancelFunc) {
	parent := st.lifecycleCtx
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, 30*time.Second)
}

// ListPendingReplies returns all sessions with an outstanding pending reply
// mark from the DB backend. Returns nil if no backend is configured.
// Used by the startup scan for crash recovery.
func (st *ChatSessionStore) ListPendingReplies(ctx context.Context) ([]store.PendingReplyRow, error) {
	st.mu.Lock()
	backend := st.backend
	st.mu.Unlock()
	if backend == nil {
		return nil, nil
	}
	return backend.ListPendingReplies(ctx)
}

// ClearPendingReply removes the pending reply mark for a session from the
// DB backend. No-op if no backend is configured.
func (st *ChatSessionStore) ClearPendingReply(ctx context.Context, sessionID string) error {
	st.mu.Lock()
	backend := st.backend
	st.mu.Unlock()
	if backend == nil {
		return nil
	}
	return backend.ClearPendingReply(ctx, sessionID)
}

func (st *ChatSessionStore) getOrCreateLocked(id, ownerID string) (*ChatSession, bool) {
	now := time.Now()
	if s, ok := st.sessions[id]; ok {
		s.lastAccess = now
		return s, false
	}
	s := &ChatSession{
		ID:         id,
		OwnerID:    ownerID,
		Messages:   make(map[string]*ChatMessage),
		CreatedAt:  now,
		seenMsg:    make(map[string]bool),
		lastAccess: now,
	}
	found := st.loadLocked(s)
	st.sessions[id] = s
	st.evictLocked()
	return s, !found
}

func (st *ChatSessionStore) evictLocked() {
	if len(st.sessions) <= maxCachedSessions {
		return
	}
	var oldestID string
	var oldestTime time.Time
	for sid, ss := range st.sessions {
		if oldestID == "" || ss.lastAccess.Before(oldestTime) {
			oldestID = sid
			oldestTime = ss.lastAccess
		}
	}
	delete(st.sessions, oldestID)
}

// GetOrCreate is for internal/test/background callers that do not represent an
// authenticated resource request. Request paths use GetOrCreateOwned instead.
func (st *ChatSessionStore) GetOrCreate(id string) *ChatSession {
	st.mu.Lock()
	s, _ := st.getOrCreateLocked(id, "")
	st.mu.Unlock()
	return s
}

// GetOrCreateOwned atomically loads/creates a session and authorizes an existing
// one. authorize runs under the store lock, closing the load/check race. A new
// owner is never applied over persisted metadata.
// See docs/completed/2026-11-27/OWNER_ISOLATION_SCHEDULE_SESSION_INBOX.md.
func (st *ChatSessionStore) GetOrCreateOwned(id, ownerID string, ownerRequired bool, authorize func(*ChatSession) error) (*ChatSession, error) {
	st.mu.Lock()
	s, created := st.getOrCreateLocked(id, ownerID)
	if created && ownerRequired && ownerID == "" {
		delete(st.sessions, id)
		st.mu.Unlock()
		return nil, fmt.Errorf("owner identity is required")
	}
	if authorize != nil {
		if err := authorize(s); err != nil {
			if created {
				delete(st.sessions, id)
			}
			st.mu.Unlock()
			return nil, err
		}
	}
	st.mu.Unlock()
	if created {
		if err := st.Persist(s); err != nil {
			log.Printf("WARN: chat_session: initial Persist failed for %s: %v", id, err)
		}
	}
	return s, nil
}

func (st *ChatSessionStore) Get(id string) *ChatSession {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.sessions[id]
	if s != nil {
		s.lastAccess = time.Now()
	}
	return s
}

// Load returns an existing cached or persisted session without creating a
// placeholder. Read endpoints use this so an unknown ID remains a 404.
func (st *ChatSessionStore) Load(id string) *ChatSession {
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.sessions[id]; s != nil {
		s.lastAccess = time.Now()
		return s
	}
	s := &ChatSession{ID: id, Messages: make(map[string]*ChatMessage), CreatedAt: time.Now()}
	if !st.loadLocked(s) {
		return nil
	}
	s.seenMsg = make(map[string]bool)
	s.lastAccess = time.Now()
	st.sessions[id] = s
	st.evictLocked()
	return s
}

// ListSessions returns recent sessions from the backend (DB). If the DB
// returns no sessions, falls back to listing session JSON files from the
// directory. This handles the case where SaveSession silently fails (e.g.
// lifecycle context cancelled) but JSON files were still written.
func (st *ChatSessionStore) ListSessions(ctx context.Context, scope store.SessionScope, limit, offset int) ([]store.ChatSessionRow, error) {
	st.mu.Lock()
	backend := st.backend
	dir := st.dir
	st.mu.Unlock()
	if backend != nil {
		rows, err := backend.ListSessions(ctx, scope, limit, offset)
		if err == nil && len(rows) > 0 {
			return rows, nil
		}
		// DB returned empty or error — fall through using the SAME scope.
	}
	// File-based fallback: read ownership metadata and filter before pagination.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil // dir doesn't exist or unreadable — not an error for caller
	}
	var rows []store.ChatSessionRow
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		row := store.ChatSessionRow{ID: id, CreatedAt: info.ModTime()}
		if raw, err := os.ReadFile(filepath.Join(dir, entry.Name())); err == nil {
			var data chatSessionData
			if json.Unmarshal(raw, &data) == nil {
				row.OwnerID = data.OwnerID
				row.Shared = data.Shared
				row.RootID = data.RootID
				row.ActiveLeafID = data.ActiveLeafID
			}
		}
		if !scope.All && row.OwnerID != scope.Owner {
			continue
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].CreatedAt.After(rows[j].CreatedAt)
	})
	// Apply offset then limit
	if offset > 0 && offset < len(rows) {
		rows = rows[offset:]
	} else if offset > 0 {
		return []store.ChatSessionRow{}, nil
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// chatSessionData is the on-disk format for tree-based sessions.
type chatSessionData struct {
	Messages      map[string]*ChatMessage `json:"messages"`
	RootID        string                  `json:"root_id,omitempty"`
	ActiveLeafID  string                  `json:"active_leaf_id,omitempty"`
	ActiveRoleID  string                  `json:"active_role_id,omitempty"` // regression for audit LOGIC-5: was missing — role lost on restart
	OwnerID       string                  `json:"owner_id,omitempty"`
	Shared        bool                    `json:"shared,omitempty"`
	AwaitingReply *AwaitingReplyInfo      `json:"awaiting_reply,omitempty"` // crash recovery: non-nil = turn interrupted
}

// Persist writes the session's tree to <dir>/<id>.json and/or SQLite backend.
func (st *ChatSessionStore) Persist(s *ChatSession) error {
	s.mu.Lock()
	// audit C-6: deep-copy messages map under lock. data.Messages = s.Messages
	// copies only the map header (same backing map), so post-unlock iteration
	// races with concurrent AppendUserMessage/AppendMessage map writes.
	msgCopy := make(map[string]*ChatMessage, len(s.Messages))
	for k, v := range s.Messages {
		msgCopy[k] = v
	}
	// audit PERF-6: only save new (dirty) messages to DB, not all messages.
	// The JSON file still gets the full snapshot (one write, not N).
	dirtyIDs := s.dirtyMsgs
	s.dirtyMsgs = nil
	// Snapshot AwaitingReply under lock for both JSON and DB persistence.
	awaiting := s.AwaitingReply
	data := chatSessionData{
		Messages:      msgCopy,
		RootID:        s.RootID,
		ActiveLeafID:  s.ActiveLeafID,
		ActiveRoleID:  s.ActiveRoleID, // regression for audit LOGIC-5: persist active role
		OwnerID:       s.OwnerID,
		Shared:        s.Shared,
		AwaitingReply: awaiting,
	}
	s.mu.Unlock()

	// A20 DB collapse: save to SQLite backend when available
	if st.backend != nil {
		ctx, cancel := st.dbCtx()
		if err := st.backend.SaveSession(ctx, s.ID, data.RootID, data.ActiveLeafID, data.OwnerID, data.Shared, s.CreatedAt); err != nil {
			log.Printf("WARN: chat_session: SaveSession failed for %s: %v (file fallback will cover listing)", s.ID, err)
		}
		// audit PERF-6: was iterating ALL messages (O(T×M) over a conversation).
		// Now only saves messages added since last persist.
		for _, id := range dirtyIDs {
			if msg := msgCopy[id]; msg != nil {
				row := &store.ChatMessageRow{
					ID:         msg.ID,
					SessionID:  s.ID,
					ParentID:   msg.ParentID,
					ClientID:   msg.ClientID,
					ReplyTo:    msg.ReplyTo,
					ForkedFrom: msg.ForkedFrom,
					Role:       msg.Role,
					Content:    msg.Content,
					CreatedAt:  msg.CreatedAt,
				}
				if err := st.backend.SaveMessage(ctx, row); err != nil {
					log.Printf("WARN: chat_session: SaveMessage failed for %s/%s: %v", s.ID, msg.ID, err)
				}
			}
		}
		// Sync pending reply mark to DB for crash recovery.
		// See docs/completed/2026-11-21/CHAT_REPLY_FAULT_RECOVERY_PLAN.md §3.4–3.5.
		if awaiting != nil {
			if err := st.backend.SavePendingReply(ctx, store.PendingReplyRow{
				SessionID: s.ID,
				MessageID: awaiting.MessageID,
				Content:   awaiting.Content,
				StartedAt: awaiting.StartedAt,
			}); err != nil {
				log.Printf("WARN: chat_session: SavePendingReply failed for %s: %v", s.ID, err)
			}
		} else {
			if err := st.backend.ClearPendingReply(ctx, s.ID); err != nil {
				log.Printf("WARN: chat_session: ClearPendingReply failed for %s: %v", s.ID, err)
			}
		}
		cancel()
	}

	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	// Self-heal the session dir before writing. NewChatSessionStore calls
	// MkdirAll at init, but that is a one-shot — if it failed (only logged
	// a warning) or the dir was removed after init (temp cleanup, external
	// rm), every persist would fail with "path not found". MkdirAll is
	// idempotent (cheap no-op if the dir exists), so calling it here makes
	// persist robust across the session lifetime.
	if err := os.MkdirAll(st.dir, 0755); err != nil {
		return fmt.Errorf("create session dir %s: %w", st.dir, err)
	}
	return os.WriteFile(filepath.Join(st.dir, s.ID+".json"), raw, 0644)
}

func (st *ChatSessionStore) loadLocked(s *ChatSession) bool {
	// A20 DB collapse: try SQLite backend first.
	dbLoaded := false
	if st.backend != nil {
		ctx, cancel := st.dbCtx()
		rootID, leafID, ownerID, shared, msgs, err := st.backend.LoadSession(ctx, s.ID)
		cancel()
		if err == nil {
			s.RootID = rootID
			s.ActiveLeafID = leafID
			s.OwnerID = ownerID
			s.Shared = shared
			dbLoaded = true
			if len(msgs) > 0 {
				s.Messages = make(map[string]*ChatMessage, len(msgs))
				for id, row := range msgs {
					s.Messages[id] = &ChatMessage{
						ID:         row.ID,
						ParentID:   row.ParentID,
						ClientID:   row.ClientID,
						ReplyTo:    row.ReplyTo,
						ForkedFrom: row.ForkedFrom,
						Role:       row.Role,
						Content:    row.Content,
						CreatedAt:  row.CreatedAt,
					}
				}
				s.rebuildClientIDsLocked()
				return true
			}
		}
	}

	data, err := os.ReadFile(filepath.Join(st.dir, s.ID+".json"))
	if err != nil {
		return dbLoaded
	}
	// Try tree-based format first.
	var tsd chatSessionData
	if json.Unmarshal(data, &tsd) == nil && tsd.Messages != nil {
		s.Messages = tsd.Messages
		s.RootID = tsd.RootID
		s.ActiveLeafID = tsd.ActiveLeafID
		s.ActiveRoleID = tsd.ActiveRoleID // regression for audit LOGIC-5: restore active role
		if !dbLoaded {
			s.OwnerID = tsd.OwnerID
			s.Shared = tsd.Shared
		}
		s.AwaitingReply = tsd.AwaitingReply
		s.rebuildClientIDsLocked()
		return true
	}
	// Fallback: old flat array format — convert to tree with sequential IDs.
	var oldMsgs []ChatMessage
	if json.Unmarshal(data, &oldMsgs) != nil {
		return dbLoaded
	}
	s.Messages = make(map[string]*ChatMessage)
	var prevID string
	for i := range oldMsgs {
		m := oldMsgs[i]
		if m.ID == "" {
			m.ID = uuid.New().String()
		}
		m.ParentID = prevID
		if m.CreatedAt.IsZero() {
			m.CreatedAt = s.CreatedAt
		}
		s.Messages[m.ID] = &m
		if i == 0 {
			s.RootID = m.ID
		}
		prevID = m.ID
	}
	s.ActiveLeafID = prevID
	s.rebuildClientIDsLocked()
	return true
}
