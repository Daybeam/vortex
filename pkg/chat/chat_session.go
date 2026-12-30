package chat

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	chatEventBufferSize = 256
	maxSeenMsgEntries   = 10000 // cap on idempotency key set; clearing is safe (worst case: a very old retry gets reprocessed)
	maxCachedSessions   = 1000  // cap on in-memory session cache; sessions are persisted to disk/SQLite so eviction is safe
	maxChatMessages     = 5000  // audit P-MED-9: cap on in-memory messages; persisted to disk/SQLite so eviction is safe
)

// AwaitingReplyInfo records that a user message is awaiting an assistant
// reply. Set on turn start, cleared on turn completion. Persisted to the
// chat_pending_replies table so the startup scan can detect turns
// interrupted by a crash. See docs/completed/2026-11-21/CHAT_REPLY_FAULT_RECOVERY_PLAN.md.
type AwaitingReplyInfo struct {
	MessageID string    `json:"message_id"`
	Content   string    `json:"content"`
	StartedAt time.Time `json:"started_at"`
}

// ChatSession holds a chat thread's messages as a tree (map by ID) and its
// in-memory event ring buffer (ephemeral, used for SSE Last-Event-ID resume).
// Messages form a tree via ChatMessage.ParentID; ActiveLeafID points at the
// current branch tip. RootID is the first message (tree root).
type ChatSession struct {
	ID           string                  `json:"id"`
	Messages     map[string]*ChatMessage `json:"messages"`
	RootID       string                  `json:"root_id,omitempty"`
	ActiveLeafID string                  `json:"active_leaf_id,omitempty"`
	ActiveRoleID string                  `json:"active_role_id,omitempty"`
	CreatedAt    time.Time               `json:"created_at"`

	// Live Co-pilot shared session fields (ADDED 2026-10-28).
	// OwnerID is the session owner's user ID. For shared sessions, guest
	// requests are routed through the owner's approval pipeline by overriding
	// AuthOwnerKey with this value. See docs/completed/2026-10-30/LIVE_COPILOT_SHARED_SESSION_DESIGN.md.
	OwnerID string `json:"owner_id,omitempty"`
	Shared  bool   `json:"shared,omitempty"`

	// GroupWatermark tracks the last-read message ID per group chat for the
	// observe loop. Keyed by chatID (as string for JSON). See
	// docs/completed/2026-12-02/GROUP_CHAT_BEHAVIOR_DESIGN.md §2.3.2.
	GroupWatermark map[string]int64 `json:"group_watermark,omitempty"`

	// AwaitingReply is non-nil while a user message is awaiting an assistant
	// reply. Persisted to chat_pending_replies for crash recovery.
	// See docs/completed/2026-11-21/CHAT_REPLY_FAULT_RECOVERY_PLAN.md.
	AwaitingReply *AwaitingReplyInfo `json:"awaiting_reply,omitempty"`

	mu         sync.RWMutex
	events     []ChatEvent
	nextSeq    int64
	seenMsg    map[string]bool
	dirtyMsgs  []string // message IDs added since last Persist (audit PERF-6: avoid re-saving all messages)
	lastAccess time.Time
	// Event subscription (Phase 2): subscribers receive a notification when
	// AddEvent or Clear is called, replacing the 300ms polling loop.
	// See docs/completed/2026-11-30/CHAT_MODALITY_AND_ACTOR_DESIGN.md §7 Phase 2.
	subscribers map[int64]chan struct{}
	nextSubID   int64
	// clientIDs maps caller-supplied message ids (web optimistic ids,
	// Telegram message ids) to stored message ids. Clients chain later
	// turns onto their own ids, so every inbound reference (parent_id,
	// reply_to) must be resolved through this map — otherwise the stored
	// tree contains dangling parents and the active path breaks on reload.
	// Rebuilt from the persisted client_id column on load.
	clientIDs map[string]string

	// actors is the Actor registry for this session (Phase 3).
	// Actors are long-lived execution containers attached to a session.
	// Nil-safe: lazy-initialized on first access via Actors().
	// See docs/completed/2026-11-30/CHAT_MODALITY_AND_ACTOR_DESIGN.md §2.3.
	actors *ActorRegistry
}

// GetActiveRoleID returns the session's active role ID (thread-safe).
// regression for audit LOGIC-1: ActiveRoleID was accessed without mutex.
func (s *ChatSession) GetActiveRoleID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ActiveRoleID
}

// SetActiveRoleID sets the session's active role ID (thread-safe).
// regression for audit LOGIC-1: ActiveRoleID was written without mutex.
func (s *ChatSession) SetActiveRoleID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ActiveRoleID = id
}

// GetOwnerID returns the session owner's user ID (thread-safe).
// For shared sessions, this is used to override AuthOwnerKey for guest users.
func (s *ChatSession) GetOwnerID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.OwnerID
}

// SetOwnerID sets the session owner's user ID (thread-safe).
func (s *ChatSession) SetOwnerID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.OwnerID = id
}

// IsShared returns whether this session is shared with public users (thread-safe).
func (s *ChatSession) IsShared() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Shared
}

// SetShared marks the session as shared or not shared (thread-safe).
func (s *ChatSession) SetShared(shared bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Shared = shared
}

// Actors returns the session's Actor registry, initializing it on first
// access (lazy). Thread-safe.
func (s *ChatSession) Actors() *ActorRegistry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actors == nil {
		s.actors = NewActorRegistry()
	}
	return s.actors
}

// StopActors stops all actors attached to this session. Called during
// session teardown. Nil-safe: no-op if no actors were ever registered.
func (s *ChatSession) StopActors() error {
	s.mu.Lock()
	registry := s.actors
	s.actors = nil
	s.mu.Unlock()
	if registry == nil {
		return nil
	}
	return registry.StopAll()
}

// GetAwaitingReply returns the pending reply info, or nil if no turn is
// outstanding (thread-safe).
func (s *ChatSession) GetAwaitingReply() *AwaitingReplyInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.AwaitingReply == nil {
		return nil
	}
	cp := *s.AwaitingReply
	return &cp
}

// SetAwaitingReply marks that a user message is awaiting an assistant reply
// (thread-safe). Called on turn start.
func (s *ChatSession) SetAwaitingReply(info *AwaitingReplyInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AwaitingReply = info
}

// ClearAwaitingReply clears the pending reply mark (thread-safe). Called on
// turn completion.
func (s *ChatSession) ClearAwaitingReply() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AwaitingReply = nil
}

// AddEvent assigns the next sequence number and appends to the ring buffer.
func (s *ChatSession) AddEvent(ev ChatEvent) ChatEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	ev.Seq = s.nextSeq
	s.events = append(s.events, ev)
	if len(s.events) > chatEventBufferSize {
		s.events = s.events[len(s.events)-chatEventBufferSize:]
	}
	s.notifySubscribersLocked()
	return ev
}

// EventsAfter returns all events with Seq > lastSeq (for SSE resume).
func (s *ChatSession) EventsAfter(lastSeq int64) []ChatEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ChatEvent, 0, len(s.events))
	for _, e := range s.events {
		if e.Seq > lastSeq {
			out = append(out, e)
		}
	}
	return out
}

// AppendUserMessage adds a user message, deduplicating by messageID.
// parentID selects the branch point: empty means continue from ActiveLeafID.
// replyTo references a quoted message (Mode 2, may be on any branch).
// All three references may be caller-supplied ids (web optimistic ids,
// Telegram message ids); they are resolved to stored ids via the session's
// clientIDs map before use.
// forkedFrom is computed here (not by the caller): when the resolved
// parentID is NOT the previous active leaf, the message forks the tree and
// parentID is recorded as the fork origin so the UI can draw a connector.
// Returns false if messageID was already processed.
func (s *ChatSession) AppendUserMessage(messageID, content, parentID, replyTo, senderID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenMsg == nil {
		s.seenMsg = make(map[string]bool)
	}
	if s.Messages == nil {
		s.Messages = make(map[string]*ChatMessage)
	}
	if s.clientIDs == nil {
		s.clientIDs = make(map[string]string)
	}
	if messageID != "" {
		if s.seenMsg[messageID] {
			return false
		}
		s.seenMsg[messageID] = true
		// Cap the idempotency key set to prevent unbounded growth.
		// Clearing is safe: the worst case is a very old retry gets
		// reprocessed, which just appends a duplicate message.
		if len(s.seenMsg) > maxSeenMsgEntries {
			// audit P-MED-8: partial eviction instead of full clear to prevent cache stampede
			i := 0
			for k := range s.seenMsg {
				i++
				if i%4 == 0 {
					delete(s.seenMsg, k)
				}
			}
			s.seenMsg[messageID] = true
		}
	}
	// Resolve caller-supplied ids to stored ids BEFORE any topology
	// decision (fork detection below) and before persisting the links.
	parentID = s.resolveClientIDLocked(parentID)
	replyTo = s.resolveClientIDLocked(replyTo)
	// Mode 1 fork marker: appending onto anything other than the current
	// active leaf means the conversation jumped back to an earlier point.
	forkedFrom := ""
	if parentID != "" && parentID != s.ActiveLeafID {
		forkedFrom = parentID
	}
	if parentID == "" {
		parentID = s.ActiveLeafID
	}
	msg := &ChatMessage{
		ID:         uuid.New().String(),
		ClientID:   messageID,
		ParentID:   parentID,
		ReplyTo:    replyTo,
		ForkedFrom: forkedFrom,
		SenderID:   senderID,
		Role:       "user",
		Content:    content,
		CreatedAt:  time.Now(),
	}
	s.Messages[msg.ID] = msg
	if messageID != "" {
		s.clientIDs[messageID] = msg.ID
	}
	// audit P-MED-9: cap in-memory messages to prevent unbounded growth.
	// Messages are persisted to disk/SQLite, so eviction is safe.
	if len(s.Messages) > maxChatMessages {
		type msgTime struct {
			id string
			ts time.Time
		}
		all := make([]msgTime, 0, len(s.Messages))
		for id, m := range s.Messages {
			all = append(all, msgTime{id, m.CreatedAt})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].ts.Before(all[j].ts) })
		evict := len(all) / 4 // evict oldest 25%
		for i := 0; i < evict; i++ {
			delete(s.Messages, all[i].id)
		}
	}
	s.dirtyMsgs = append(s.dirtyMsgs, msg.ID) // audit PERF-6: track new messages for incremental persist
	if s.RootID == "" {
		s.RootID = msg.ID
	}
	s.ActiveLeafID = msg.ID
	return true
}

// AppendMessage adds a non-user message (assistant / tool) as a child of
// the active leaf (or parentID if non-empty).
func (s *ChatSession) AppendMessage(msg ChatMessage, parentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Messages == nil {
		s.Messages = make(map[string]*ChatMessage)
	}
	if parentID == "" {
		parentID = s.ActiveLeafID
	}
	if msg.ID == "" {
		msg.ID = uuid.New().String()
	}
	msg.ParentID = parentID
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	m := msg
	s.Messages[m.ID] = &m
	// Register the client-supplied id for non-user messages too. The web client
	// creates assistant messages with a deterministic ClientID ("asst_"+
	// <user message_id>) and quotes that id; without registration here
	// resolveClientIDLocked cannot map it to the persisted UUID, so every quote
	// to an assistant message breaks after a history reload (2026-11-22).
	if m.ClientID != "" {
		if s.clientIDs == nil {
			s.clientIDs = make(map[string]string)
		}
		s.clientIDs[m.ClientID] = m.ID
	}
	s.dirtyMsgs = append(s.dirtyMsgs, m.ID) // audit PERF-6: track new messages for incremental persist
	if s.RootID == "" {
		s.RootID = m.ID
	}
	s.ActiveLeafID = m.ID
}

// getPathLocked walks the ParentID chain from msgID to root, returning
// the ordered path (root first). Caller must hold s.mu.
func (s *ChatSession) getPathLocked(msgID string) []ChatMessage {
	var path []ChatMessage
	cur := s.Messages[msgID]
	for cur != nil {
		path = append(path, *cur)
		if cur.ParentID == "" {
			break
		}
		cur = s.Messages[cur.ParentID]
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path
}

// GetPath returns the ordered message path from root to msgID.
func (s *ChatSession) GetPath(msgID string) []ChatMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getPathLocked(msgID)
}

// resolveClientIDLocked maps a caller-supplied message reference to the
// stored message id. Values that are already stored ids pass through
// unchanged; unknown values are returned as-is (cross-branch quotes and
// stale ids degrade gracefully in the UI). Caller must hold s.mu.
func (s *ChatSession) resolveClientIDLocked(ref string) string {
	if ref == "" {
		return ""
	}
	if _, ok := s.Messages[ref]; ok {
		return ref // already a stored id (e.g. after a history reload)
	}
	if stored, ok := s.clientIDs[ref]; ok {
		return stored
	}
	return ref
}

// ListBranches returns all message IDs that are direct children of parentID.
// Useful for discovering sibling branches ("information after the branch point").
func (s *ChatSession) ListBranches(parentID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var children []string
	for id, m := range s.Messages {
		if m.ParentID == parentID {
			children = append(children, id)
		}
	}
	return children
}

// GetMessage returns a copy of the message with the given ID, or nil if not found.
// Thread-safe. Used for exact reference lookup (e.g. reply-to).
func (s *ChatSession) GetMessage(msgID string) *ChatMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.Messages[msgID]
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

// MessageMeta is the lightweight metadata returned by GetMessagesMeta.
type MessageMeta struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Preview string `json:"preview"`
}

// GetMessagesMeta returns lightweight metadata (role + truncated preview)
// for a batch of message IDs. Messages not found in the session are omitted
// from the result. Thread-safe, single lock for the entire batch.
func (s *ChatSession) GetMessagesMeta(ids []string) []MessageMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []MessageMeta
	for _, id := range ids {
		m := s.Messages[id]
		if m == nil {
			continue
		}
		preview := m.Content
		if len(preview) > 60 {
			preview = preview[:60]
		}
		result = append(result, MessageMeta{
			ID:      m.ID,
			Role:    m.Role,
			Preview: preview,
		})
	}
	return result
}

// SnapshotMessages returns the active branch path (root → ActiveLeafID).
func (s *ChatSession) SnapshotMessages() []ChatMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ActiveLeafID == "" {
		return nil
	}
	return s.getPathLocked(s.ActiveLeafID)
}

// SnapshotMessagesWindow returns up to limit messages from the active branch
// path, starting from the newest. If before is non-empty, the window starts
// from the parent of the message with that ID (exclusive of before itself).
// Returns messages in chronological order (oldest first), whether more older
// messages exist beyond this window (hasMore), and the ID of the oldest
// message in the window (oldestID). If limit <= 0, returns all messages
// from the starting point to root.
func (s *ChatSession) SnapshotMessagesWindow(limit int, before string) (msgs []ChatMessage, hasMore bool, oldestID string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ActiveLeafID == "" {
		return nil, false, ""
	}
	startID := s.ActiveLeafID
	if before != "" {
		m := s.Messages[before]
		if m == nil {
			return nil, false, ""
		}
		startID = m.ParentID
		if startID == "" {
			return nil, false, ""
		}
	}
	var path []ChatMessage
	cur := s.Messages[startID]
	for cur != nil {
		path = append(path, *cur)
		if limit > 0 && len(path) >= limit {
			break
		}
		if cur.ParentID == "" {
			break
		}
		cur = s.Messages[cur.ParentID]
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	if len(path) > 0 {
		oldestID = path[0].ID
		hasMore = path[0].ParentID != ""
	}
	return path, hasMore, oldestID
}

// SnapshotMessagesAnchor returns a window of messages centered on targetID
// on the active branch path. If targetID is not on the active path, returns
// an error. The window contains up to limit messages, with the target at the
// center. Returns hasMoreOlder (messages exist before the window), hasMoreNewer
// (messages exist after the window), and oldestID (cursor for loading older).
func (s *ChatSession) SnapshotMessagesAnchor(targetID string, limit int) (msgs []ChatMessage, hasMoreOlder bool, hasMoreNewer bool, oldestID string, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ActiveLeafID == "" {
		return nil, false, false, "", fmt.Errorf("session has no active leaf")
	}
	path := s.getPathLocked(s.ActiveLeafID)
	targetIdx := -1
	for i, m := range path {
		if m.ID == targetID {
			targetIdx = i
			break
		}
	}
	if targetIdx == -1 {
		return nil, false, false, "", fmt.Errorf("target not on active path")
	}
	if limit <= 0 {
		limit = 50
	}
	half := limit / 2
	start := targetIdx - half
	if start < 0 {
		start = 0
	}
	end := targetIdx + half + (limit % 2) - 1
	if end >= len(path) {
		end = len(path) - 1
	}
	window := path[start : end+1]
	hasMoreOlder = start > 0
	hasMoreNewer = end < len(path)-1
	oldestID = window[0].ID
	return window, hasMoreOlder, hasMoreNewer, oldestID, nil
}

// Clear resets the session to an empty state, removing all messages,
// events, and idempotency keys. nextSeq is preserved so that SSE
// Last-Event-ID resume continues to work correctly (new events after
// a clear will have Seq values higher than any pre-clear event).
func (s *ChatSession) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Messages = make(map[string]*ChatMessage)
	s.RootID = ""
	s.ActiveLeafID = ""
	s.ActiveRoleID = ""
	s.AwaitingReply = nil
	s.events = nil
	s.seenMsg = make(map[string]bool)
	s.clientIDs = make(map[string]string)
	s.dirtyMsgs = nil // audit PERF-6: reset dirty tracking on clear
	s.notifySubscribersLocked()
}

// ChatSessionStore, chatSessionData, NewChatSessionStore and the persistence /
// eviction methods moved to chat_session_store.go (file size ratchet).

// rebuildClientIDsLocked recomputes the client-id → stored-id map from the
// loaded messages so references from clients keep resolving after a reload
// or restart. Caller must hold s.mu.
func (s *ChatSession) rebuildClientIDsLocked() {
	s.clientIDs = make(map[string]string, len(s.Messages))
	for id, m := range s.Messages {
		if m != nil && m.ClientID != "" {
			s.clientIDs[m.ClientID] = id
		}
	}
}
