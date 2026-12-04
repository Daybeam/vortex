package chat

// Event subscription mechanism (Phase 2).
//
// Replaces the 300ms/200ms polling loops in forwardEventsWithSink and
// streamHandlerWithSink with a push notification: AddEvent broadcasts to
// all subscribers, who then call EventsAfter to read the actual events.
//
// EventsAfter remains the SSOT — the subscription is only a wake-up
// signal, not a second event bus.
//
// See docs/completed/2026-11-30/CHAT_MODALITY_AND_ACTOR_DESIGN.md §7 Phase 2.

// Subscribe returns a channel that receives a notification when new events
// are added to the session. After each notification, the subscriber should
// call EventsAfter(lastSeq) to read the actual events.
//
// The channel is buffered (size 1) so AddEvent never blocks on a slow
// subscriber. If the buffer is full, the notification is dropped — the
// subscriber will still pick up the events on its next EventsAfter call.
//
// Unsubscribe cancels the subscription and closes the channel.
func (s *ChatSession) Subscribe() (id int64, ch <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subscribers == nil {
		s.subscribers = make(map[int64]chan struct{})
	}
	s.nextSubID++
	id = s.nextSubID
	notifyCh := make(chan struct{}, 1)
	s.subscribers[id] = notifyCh
	return id, notifyCh
}

// Unsubscribe removes a subscription and closes its notification channel.
// Safe to call multiple times; subsequent calls are no-ops.
func (s *ChatSession) Unsubscribe(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.subscribers[id]; ok {
		delete(s.subscribers, id)
		close(ch)
	}
}

// notifySubscribersLocked sends a non-blocking notification to all
// subscribers. Caller must hold s.mu.
func (s *ChatSession) notifySubscribersLocked() {
	for _, ch := range s.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
