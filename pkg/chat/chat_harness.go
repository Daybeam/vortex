package chat

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/sieve"
	"github.com/daybeam/vortex/core/stream"
	"github.com/daybeam/vortex/pkg/sessionbudget"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// ChatMessage is a single turn in a chat session. ID and ParentID form a
// tree: branching from a past message creates a new node with ParentID set
// to the replied-to message's ID. Empty ParentID means root.
type ChatMessage struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id,omitempty"`
	// ClientID is the caller-supplied message id (web UI optimistic id,
	// Telegram message id). Stored so references sent by clients in later
	// turns (parent_id / reply_to) can be resolved to the stored ID —
	// without it, the active path breaks on reload because clients chain
	// onto ids the backend never persisted. See AppendUserMessage.
	ClientID string `json:"client_id,omitempty"`
	ReplyTo  string `json:"reply_to,omitempty"` // quoted message ID (Mode 2 — persisted so the UI can show "↩ Quoted" after refresh)
	// ForkedFrom references the branch point this message was forked from
	// (Mode 1, CHAT_BRANCHING_AND_QUOTE_DESIGN.md §3). Set when the message's
	// parent is NOT the previous active leaf (i.e. the conversation jumped
	// back to an earlier point). The UI renders a connector line from that
	// message down to this one.
	ForkedFrom string    `json:"forked_from,omitempty"`
	SenderID   string    `json:"sender_id,omitempty"` // individual sender in group chats
	Role       string    `json:"role"`                // "user" | "assistant" | "tool"
	Content    string    `json:"content"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
}

// ChatEvent is a streamed event emitted during a chat run.
// Type is one of: delta | tool_call | tool_result | done | error.
type ChatEvent struct {
	Seq  int64          `json:"seq"`
	Type string         `json:"type"`
	Data string         `json:"data"`
	Meta map[string]any `json:"meta,omitempty"`
}

// ChatHarness executes a bounded agent loop over a single provider with a
// fixed tool set (core tools + optional delegate). It is intentionally NOT
// part of Spawner: it owns one tool contract and a small loop, avoiding the
// MCP schema-adapter and re-prompt churn that Spawner has accumulated.
// A ChatHarness is immutable after construction and safe for concurrent Run.
type ChatHarness struct {
	Provider   providers.Provider
	Model      string
	Role       *config.Role // when set, role's Instruction is prepended to system prompt
	Archive    *core.ContextArchive
	MemoryBank *store.MemoryBankStore
	Embed      core.EmbeddingClient
	OutputBase string
	// projectResolver resolves a taskID to its project space identifier for
	// ScopeProject cross-task recall (Phase 3). Nil-safe: ProjectOf returns
	// "default" when nil. Set via SetProjectResolver.
	projectResolver func(taskID string) string
	// Delegate hands off heavy multi-step work to the orchestrator and receives
	// the parent's remaining sub-agent turn cap. Returns the orchestrator task id.
	Delegate func(prompt string, maxTurnsCap int) (string, error)
	// DelegateStatus reports the orchestrator's view of a task started by
	// Delegate. wait > 0 blocks up to that long for a terminal status (bounded
	// so a chat turn can never hang); wait == 0 reads the current state.
	// Optional: when nil, receipts carry only the task id and
	// orchestrator_task_status reports that it is unavailable.
	//
	// Why it exists: Delegate used to return nothing but the id, so the model
	// had no way to see the result it just paid for — execute_code returns its
	// output inline and therefore dominated it on every task. Measured: 0
	// delegations in 104 benchmark tasks.
	DelegateStatus func(taskID string, wait time.Duration) (map[string]any, bool)
	// HelpProvider returns a tier-filtered system manual for the orchestrator_help
	// tool. Set per-request by the API layer, closing over the user's tier so
	// execTool does not need to know about tiers. nil = feature unwired.
	HelpProvider func(topic string) string
	// SystemStatusProvider returns a JSON summary of live system state for the
	// orchestrator_system_status tool. Set per-request by the API layer, closing
	// over the user's tier so execTool does not need to know about tiers.
	// nil = feature unwired.
	SystemStatusProvider func(topic string) string
	// OnTerminalTaskSeen is called when the model has just been shown a task's
	// terminal state — through orchestrator_task_status or the delegate receipt.
	// The API layer uses it to record that the *running turn* consumed that
	// result, so a follow-up wake queued for the same task can be suppressed
	// instead of answered twice. Without this signal the follow-up queue can
	// only choose between two defects: drop the wake (the result is lost and
	// nothing says so — harness-bench p24) or always deliver it (a duplicate
	// answer and a second turn for every task the live turn already handled —
	// the 026/v60 case the original claim rule was written for).
	//
	// Optional. Installed per request (it closes over the session id), so it is
	// deliberately not carried by cloneHarnessForRequest.
	OnTerminalTaskSeen func(taskID string)
	// OnFileRead is called when a read_file call succeeded, with the file's base
	// name. Deliberately blind to *which* task the file belongs to: the harness
	// knows the front-desk prompt's contract, but the wake entry is the only
	// thing that knows which finished task a read should count for, so the
	// matching happens there (deliverPendingWake).
	//
	// It exists because OnTerminalTaskSeen turned out to be a bad proxy for "the
	// model has the result": formatTaskStatus never carries artifact content, and
	// measured over 283 archived firings the turn had read no declared artifact
	// by the time the wake was dropped in 137 of them (48%) — at most 146 (52%)
	// had touched one at all. See pkg/api/wake_content_suppress.go wakeDropDecision.
	//
	// Optional. Installed per request (it closes over the session id), so it is
	// deliberately not carried by cloneHarnessForRequest.
	OnFileRead   func(basename string)
	ScheduleExec func(action string, args map[string]any) (string, error)
	MaxTurns     int
	// WakeReserve and WakeReserveRatio keep part of the parent turn budget out
	// of delegated work. Zero values use the package defaults; a NEGATIVE value
	// on either knob disables the reserve outright (see wakeReserveDisabled).
	WakeReserve      int
	WakeReserveRatio float64
	currentTurn      int
	// RequestsUsedTotal is how many provider requests this session had already
	// spent BEFORE this run — delegated children plus earlier turns, as reported
	// by the handler at wake time. It exists because MaxTurns is a turn counter
	// on the foreground loop while the pool is charged per outbound request:
	// measured 2026-12-22, wake turns that died had a median of 47 delegated
	// requests against a MaxTurns of 60, so the reserve was gone before the wake
	// fired. See docs/plan/WAKE_RESERVE_REQUEST_ACCOUNTING_PLAN-2026-12-22.md.
	// 0 = no accounting available; budget arithmetic then stays turn-scoped
	// (legacy behavior, unchanged).
	RequestsUsedTotal int
	// RequestsByRole splits RequestsUsedTotal by the role that spent it, for
	// [chat-turn-summary]. Keys are the pool's own labels: "chat_harness" and
	// "role_step".
	RequestsByRole map[string]int
	// wakeReserveDegraded is set when a wake turn was started without enough
	// remaining budget to be worth starting; reported in the run summary.
	wakeReserveDegraded bool
	// lastRunTurns is how many provider requests the most recent Run spent.
	// Run resets currentTurn on exit (it is per-run state), so the count has to
	// be captured before that reset: the handler reads it immediately after Run
	// returns to charge the session's shared request pool.
	lastRunTurns int
	// EgressSanitizer resolves the provider this run should actually call,
	// possibly wrapped for bidirectional tokenization, plus the context it needs.
	//
	// It exists because the chat turn is the one path in the product that still
	// sent prompts through a bare provider: delegated work goes through the
	// engine (sanitized), the planner/reflection/role-generation paths were
	// closed in S4, and the chat foreground was left naked — the same prompt a
	// turn delegates gets tokenized after the hand-off and not before it.
	//
	// A func rather than a stored provider: the wrapper is re-derived per
	// provider, the decision depends on config that lives in the API layer, and
	// nil must mean "exactly what we did before".
	EgressSanitizer func(ctx context.Context, p providers.Provider, taskID string) (context.Context, providers.Provider)
	// runTaskID is the id of the run in flight, used by EgressSanitizer so a
	// token masked in this turn can be restored in a later one (the vault is
	// keyed by it). Set by prepareRun; never read outside a run.
	runTaskID string
	// destructiveAuthorized records that the user's own message in THIS run asked for
	// a destructive command, which is the only thing that lifts the guard
	// (core.DestructiveGuardMessage). Rewritten by prepareRun from the last user
	// message on every run: carrying the previous turn's consent into this one would
	// turn a one-time "yes, wipe it" into a standing permission.
	destructiveAuthorized bool
	// MaxOutputTokens caps the output tokens per LLM call. 0 = default 2048.
	// (ADDED 2026-10-28: previously hardcoded to 2048 with no config wiring
	// — harness-bench report §4.1.)
	MaxOutputTokens int
	// SessionRoot is the workspace root for path resolution in core tools.
	// When non-empty, a SafePathValidator is passed to core.HandleCoreTool so
	// relative paths resolve against the workspace instead of outputs/<taskID>.
	// When empty, behavior is unchanged (backward compatible).
	// (ADDED 2026-10-28: harness-bench report §4.2.)
	SessionRoot string
	// WorkingDir is the directory the client declared the user is working in for THIS
	// request (ChatRequest.WorkingDir, canonicalised by the API layer). It is the source
	// for workspace-scoped constraints (§P4c): the root a "这个仓库里…" instruction is
	// stamped with at write time, the root the guard evaluates at call time, and the root
	// the turn context filters standing constraints by.
	//
	// Declared scope, NOT a permission: it is never used for path validation or
	// resolution — SessionRoot stays the boundary of what chat tools may touch. Empty
	// when the client did not supply one (Telegram and other channels never do); the
	// scope then falls back to SessionRoot, which is the pre-P4c behaviour.
	//
	// Per-request state, set by ProcessMessage after cloning; not carried by
	// cloneHarnessForRequest — a carried value would leak one request's folder into the
	// next one's constraints.
	WorkingDir string
	// declaredArtifacts is the prompt's completion contract, parsed once at the
	// start of Run. nil = no contract. Per-request state; harness is per request.
	declaredArtifacts []string
	// contract: the same section split by column, plus the t=0 workspace
	// snapshot the extras check diffs against (RESULT §28.7). Zero = inert.
	contract contractScope
	// declaredFields is the other half of the same contract: for each declared
	// JSON artifact, the top-level keys the prompt says it must carry. Parsed
	// once at the start of Run. nil = the prompt states no fields, which must
	// leave behaviour exactly as it was before this check existed.
	//
	// Why it exists: 9 of 35 harness-bench 011 failures in v69–v71 had artifacts
	// that were present and (for 5 of them) arithmetically correct but shaped
	// wrongly — `candidates: [{type: "recommended"}]` instead of a top-level
	// `recommended`, or a participant map keyed by name instead of email.
	// Existence alone called every one of them done.
	declaredFields map[string][]string
	// declaredContracts carries wake-only type and optionality constraints; nil on ordinary prompt-parsed turns.
	declaredContracts []schemas.ArtifactContract
	// taskPrompt is the last user message verbatim, captured once at the start
	// of Run. It is the only copy of the original specification this process
	// holds: the delegation path appends its two sections to whatever summary
	// the parent model wrote, because that summary drops binding clauses
	// (iron law 178 — "start/end" in 5/5 prompts, "Delete: none" in 4/5).
	// Empty outside a task-shaped prompt, which makes the append a no-op.
	taskPrompt string
	// sieve.Sieve is an optional repetition detector. If nil, a lightweight
	// signature-based fallback is used instead.
	Sieve *sieve.Sieve
	// Memory is an optional chat memory manager. If nil, full history
	// is passed to the provider unchanged (legacy behavior). When set,
	// history is windowed/summarized before the provider call.
	Memory ChatMemoryManager
	// Attachments are image/file attachments passed to the VLM provider
	// (e.g. split segments of a long screenshot). Set per-request via
	// shallow copy in ProcessMessage. Paths must be absolute.
	Attachments []schemas.Attachment

	// WakeSource labels how this harness was started for wake-turn
	// observability: "direct" (task-done follow-up), "queue" (delivered from
	// the pending-wake FIFO), "wake" (decision/state push), or "" (a normal
	// user-driven turn, reported as "na"). Set by prepareWakeHarness.
	WakeSource string

	// Budget is the session's shared request pool (pkg/sessionbudget). Non-nil in a chat
	// session; nil everywhere else (tests, non-chat callers), which makes every charge a
	// no-op and keeps the old behaviour byte for byte.
	//
	// It is charged at the provider boundary by providers.BudgetProvider, not here: this
	// field only says which ledger the turn belongs to. See
	// docs/plan/WAKE_RESERVE_REQUEST_ACCOUNTING_PLAN-2026-12-22.md §9.
	Budget *sessionbudget.Ledger

	// PendingSteer (ADDED 2026-10-10): non-blocking plan-drift correction
	// message. When non-empty, it is appended to the last tool result in
	// the current batch so the model sees it on the next turn.
	// See docs/completed/2026-10-26/STEP_PLAN_MODE_DESIGN.md §10.3.
	PendingSteer string
	SteerLock    sync.Mutex

	fileReadCalls     int // delegation drift: per-turn read-only tool call count
	delegationSteered bool

	// ReadinessGateSoft (ADDED 2026-10-10): when true, softens the
	// delegation readiness gate language from "NEVER blindly delegate"
	// to a suggestion. Weak models (≤7B) over-apply the hard rule and
	// ask excessive clarifying questions instead of acting. Default
	// false = strict (current behavior for strong models).
	// See docs/completed/TOOL_LOOP_GUARDRAILS_PLAN.md §0.8.
	ReadinessGateSoft bool
	pd                postDelegState // post-delegation lockout, see post_deleg_lockout.go

	// MaxContextWindow is the model's context window size (in tokens),
	// from the provider config. Used for input size estimation: when
	// the user's input exceeds 50% of this, it is mounted as a file
	// with a summary; when it exceeds 100%, it is auto-delegated to
	// the orchestrator. 0 = no estimation (legacy behavior).
	MaxContextWindow int

	// Segments (ADDED 2026-10-10): optional topic segment manager for chat memory.
	// When non-nil, each indexed turn is processed by the core.SegmentManager
	// for topic segmentation (STAY/SEAL decisions). See CONTEXT_ARCHIVE_TOPIC_SEGMENTATION_DESIGN.md §3.1.
	Segments       *core.SegmentManager
	SkillQuickPath func(query string) *QuickPathMatch // verified-skill quick path hook

	// MemoryItemTTL is how long an archived chat turn may live before the archive's
	// TTL sweep removes it (0 = keep forever). Chat turns are the least precious
	// thing in the archive and the only kind nobody ever asked for a retention
	// policy on, so they were the only kind that never expired: the sweep exists
	// (tools.InitArchive's 10-minute ticker) and had no chat-side producer.
	//
	// Absolute, not sliding: a turn that is recalled every day still expires this
	// far after it was written. Making recall extend it needs a LastSeen semantics
	// that does not exist yet (MEMORY_BELIEF_RECEIPTS P-B); until then, an absolute
	// TTL that is honest about itself beats a "recently used" promise the archive
	// cannot keep.
	MemoryItemTTL time.Duration

	// PatternCandidates counts repeated normalised query shapes per session and
	// publishes EventChatPatternCandidate once per key at the threshold
	// (CHAT_LONG_CONTEXT P5, observation only — never creates a skill). Shared by
	// the per-request clones: the counts belong to the conversation, not the request,
	// and the tracker keys them by session id. Nil = observation off.
	PatternCandidates *PatternCandidateTracker

	// SpeechModeEnabled enables automatic sentence splitting and EvSpeech
	// emission from the delta stream (design §2.1(b)). When true, each
	// streamTurn creates a fresh SpeechMode that buffers delta text,
	// strips markdown/code/URLs, splits at punctuation, and emits
	// EvSpeech events for each complete sentence.
	SpeechModeEnabled bool

	// AudioSink is an optional local-playback sink for EvSpeech events.
	// When set, EvSpeech events emitted by the say tool or speech mode
	// are also rendered to this sink for local audio playback (design §2.2).
	// The sink is non-blocking: Render enqueues a task and returns
	// immediately; a background worker handles TTS synthesis and playback.
	AudioSink *AudioSink

	// UserTier is the authorization tier of the current user. When set to
	// "public", the tool table is filtered to only expose safe read-only
	// tools (design §7.1 Model B). Empty = no filtering (admin/authorized).
	UserTier string
}

// buildTurnContext returns the per-turn retrieval block, or "".
//
// It is appended to the tail of the last user message rather than the system
// prompt so that the prefix (system + history) stays byte-identical between
// turns and the provider can reuse its KV cache. Retrieval is keyed on the
// latest user message, so it can only ever be tail-stable, never prefix-stable.
// SetProjectResolver injects the taskID→projectID resolver.
// Nil-safe: when nil, ProjectOf returns "default".
func (h *ChatHarness) SetProjectResolver(r func(taskID string) string) {
	h.projectResolver = r
}

// ProjectOf returns the project space identifier for the given task.
// Returns "default" when no resolver is wired.
func (h *ChatHarness) ProjectOf(taskID string) string {
	if h.projectResolver == nil {
		return "default"
	}
	return h.projectResolver(taskID)
}

// constraintWorkspaceRoot is the root workspace-scoped constraints are stamped with and
// evaluated against: this request's declared WorkingDir when the client supplied one,
// else SessionRoot — the process-level fallback every other channel gets, so deployments
// that only ever set SessionRoot keep the pre-P4c behaviour byte for byte.
//
// Canonicalised whenever the path exists, so two spellings (or a symlink) of the same
// directory compare equal on both the write and the read side.
func (h *ChatHarness) constraintWorkspaceRoot() string {
	for _, p := range []string{h.WorkingDir, h.SessionRoot} {
		if c, ok := core.CanonicalWorkspaceRoot(p); ok {
			return c
		}
	}
	return strings.TrimSpace(h.SessionRoot)
}

func (h *ChatHarness) buildTurnContext(query, taskID string) string {
	if h.Archive == nil || strings.TrimSpace(query) == "" {
		return ""
	}
	// Standing constraints first: they are rules, not context, and they must appear
	// even when nothing in the query resembles them (§P4). Rendered verbatim every
	// turn, so a rule stated once keeps applying without being re-stated. Workspace-
	// scoped rules are filtered to the root this turn works in (§P4c): "这个仓库可以、
	// 那个不行" must not show repo A's rule while the user is in repo B.
	constraints := constraintReminder(h.Archive.PinnedFor(taskID), core.ConstraintScopeContext{
		SessionTaskID: taskID,
		WorkspaceRoot: h.constraintWorkspaceRoot(),
	})

	forest, err := h.Archive.SearchForest(query, h.Embed, 5, 0.9, "", h.ProjectOf(taskID), taskID)
	if err != nil || len(forest.Nodes) == 0 {
		return constraints
	}
	var b strings.Builder
	b.WriteString(constraints)
	b.WriteString("\n\n## Relevant prior context\n")
	for _, n := range forest.Nodes {
		if n.Summary != "" {
			b.WriteString("- " + n.Summary + "\n")
		}
	}
	return b.String()
}

// Run executes the agent loop and streams events via emit. It returns the
// final assistant text (for persistence) and any error.
func (h *ChatHarness) Run(ctx context.Context, taskID string, history []ChatMessage, emit func(ChatEvent) error) (output string, err error) {
	defer func() { h.currentTurn = 0 }()

	run, earlyOutput, delegated := h.prepareRun(ctx, taskID, history, emit)
	if delegated {
		// Tier-3 auto-delegation returns before the loop — and therefore before the
		// indexTurn defer below is armed — but the receipt is still this turn's
		// output. Archive it here so a delegated turn yields its one row through the
		// same path as every other turn (archivedTurn: TTL, constraints, Segments);
		// the handler's own Semantic Recall append that used to cover this turn is
		// gone (CHAT_TURN_DOUBLE_ARCHIVE_APPEND §3 P1).
		if run != nil && earlyOutput != "" && run.query != "" {
			h.indexTurn(ctx, taskID, run.query, earlyOutput)
		}
		return earlyOutput, nil
	}
	run.initLoop()

	// One structured line per run, on every loop exit path, plus the
	// machine-readable twin of its budget fields (chat_budget_event.go).
	defer func() {
		run.emitRunSummary(h, taskID, err)
	}()
	defer func() {
		if err == nil && run.finalText.Len() > 0 && run.query != "" {
			h.indexTurn(ctx, taskID, run.query, run.finalText.String())
		}
	}()

	return run.execute()
}

// streamTurn runs one provider call for Run: content is appended to finalText
// and streamed as "delta" events, thinking is streamed as "thinking" events and
// kept out of finalText (it is internal reasoning, not the response). The stream
// is aborted when the chunk detector fires (handled by the caller as a steer) or
// when the client disconnects. The thinking extractor is flushed afterwards so
// the tail of the response is never lost.
func (h *ChatHarness) streamTurn(ctx context.Context, req providers.CompleteRequest, finalText *strings.Builder, emit func(ChatEvent) error) (*providers.ProviderResponse, error) {
	chunkDetector := stream.NewStreamChunkDetector()
	thinkExtractor := &thinkingExtractor{}
	var speechMode *SpeechMode
	if h.SpeechModeEnabled {
		speechMode = NewSpeechMode(true)
	}
	ctx, prov := h.egressProvider(ctx)
	// Charge this request to the session pool (§P2). Set here rather than in the provider
	// because only the harness knows the two things the provider cannot derive: which
	// session's ledger applies, and whether this turn is a wake (which is exempt from the
	// floor — otherwise the reserve it protects could never be spent).
	if h.Budget != nil {
		ctx = sessionbudget.With(ctx, h.Budget, h.WakeSource != "", sessionbudget.RoleChatHarness)
	}
	resp, err := prov.StreamComplete(ctx, req, func(chunk string) error {
		if chunk != "" {
			if e := chunkDetector.Check(chunk); e != nil {
				return e
			}
			content, thinking := thinkExtractor.Process(chunk)
			if content != "" {
				finalText.WriteString(content)
				if e := emit(ChatEvent{Type: "delta", Data: content}); e != nil {
					return e
				}
				if speechMode != nil {
					for _, s := range speechMode.ProcessDelta(content) {
						ev := ChatEvent{Type: EvSpeech, Data: s, Meta: map[string]any{
							"text":          s,
							"interruptible": true,
						}}
						if e := emit(ev); e != nil {
							return e
						}
						if h.AudioSink != nil {
							h.AudioSink.Render(ctx, ev)
						}
					}
				}
			}
			if thinking != "" {
				if e := emit(ChatEvent{Type: "thinking", Data: thinking}); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if resp != nil {
		content, thinking := thinkExtractor.Flush()
		if content != "" {
			finalText.WriteString(content)
			emit(ChatEvent{Type: "delta", Data: content})
			if speechMode != nil {
				for _, s := range speechMode.ProcessDelta(content) {
					ev := ChatEvent{Type: EvSpeech, Data: s, Meta: map[string]any{
						"text":          s,
						"interruptible": true,
					}}
					emit(ev)
					if h.AudioSink != nil {
						h.AudioSink.Render(ctx, ev)
					}
				}
			}
		}
		if thinking != "" {
			emit(ChatEvent{Type: "thinking", Data: thinking})
		}
		if speechMode != nil {
			for _, s := range speechMode.Flush() {
				ev := ChatEvent{Type: EvSpeech, Data: s, Meta: map[string]any{
					"text":          s,
					"interruptible": true,
				}}
				emit(ev)
				if h.AudioSink != nil {
					h.AudioSink.Render(ctx, ev)
				}
			}
		}
	}
	return resp, err
}

// chatArchiveNodeSeq disambiguates archived-turn NodeIDs minted in the same clock tick
// (see archivedTurn).
var chatArchiveNodeSeq atomic.Uint64

// archivedTurn builds the MemoryItem a chat turn is archived as, including its TTL.
//
// One place so the retention policy cannot drift between the item and its
// timestamp: both are taken from the same `now`, and a zero MemoryItemTTL means "no
// expiry" (the pre-existing behaviour) rather than "expire immediately".
func (h *ChatHarness) archivedTurn(sessionID, userQuery, assistantResponse string, vec []float32) core.MemoryItem {
	now := time.Now()
	archiveID := chatArchiveTaskID(sessionID)
	// The monotonic suffix: two turns archived within one clock tick (time.Now
	// granularity on Windows is well above a nanosecond) would otherwise get the same
	// NodeID, and SupersedePinned skips a "new" rule whose NodeID equals the old one's —
	// the superseded rule then stayed active beside its replacement (flaky
	// TestIndexTurn_LaterConstraintSupersedesEarlier, seen 2026-12-27).
	item := core.MemoryItem{
		TaskID:    archiveID,
		NodeID:    archiveID + "_" + strconv.FormatInt(now.UnixNano(), 36) + "_" + strconv.FormatUint(chatArchiveNodeSeq.Add(1), 36),
		Intent:    userQuery,
		Summary:   assistantResponse,
		Embedding: vec,
		Timestamp: now,
	}
	if h.MemoryItemTTL > 0 {
		expires := now.Add(h.MemoryItemTTL)
		item.TTL = &expires
	}
	// A behavioural instruction is pinned and carries the predicate it governs, so it
	// outlives the TTL that applies to ordinary turns and can be rendered every turn
	// instead of waiting to be recalled by similarity (§P4).
	if spec, isConstraint := core.AnnotateConstraintInWorkspace(userQuery, h.constraintWorkspaceRoot()); isConstraint {
		item.Pinned = true
		item.Constraint = &spec
		// The flat key exists so two instructions about the same action retire each
		// other. A spec with no pattern (process/style, or a whole-surface prohibition)
		// has no shared key and therefore never supersedes anything — correct: those
		// accumulate as standing rules rather than replacing one another.
		if spec.Tool != "" && spec.Pattern != "" {
			item.AppliesTo = spec.Tool + ":" + spec.Pattern
		}
	}
	return item
}

// chatArchiveTaskID normalises a session or task id to the archive key the READ side
// queries with.
//
// The bug this replaces: indexTurn blindly prefixed "chat_", while its caller passes an
// id that already has it (chat_handlers.go builds taskID := "chat_" + sessionID), so
// every chat turn was archived under "chat_chat_<session>" while buildTurnContext and
// search_archive queried "chat_<session>". The read filter is TaskID equality, so chat
// memory had been a write-only log — 203 rows in this workspace's real archive, not one
// of them reachable by recall.
//
// Prefixing only when absent keeps direct callers (and the tests) working while making
// production write what production reads.
func chatArchiveTaskID(id string) string {
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "chat_") {
		return id
	}
	return "chat_" + id
}

func (h *ChatHarness) indexTurn(ctx context.Context, sessionID, userQuery, assistantResponse string) {
	if h.Archive == nil {
		return
	}
	// The single archival point, so the content-level vetoes live here too
	// (CHAT_TURN_DOUBLE_ARCHIVE_APPEND §3 P1 moved the handler's gate in):
	//   - a marked truncated partial is a half answer — indexing it would let it
	//     outrank the complete answer that would have followed (Q5-3);
	//   - [NO_REPLY] is a decision not to speak, not knowledge to recall.
	if IsTruncated(assistantResponse) || IsNoReply(assistantResponse) {
		return
	}
	// The embedding vector is an enhancer (vector recall), not a precondition. A
	// deployment with no embedding provider configured — the eval harness is one —
	// gets an error from Embed; this used to return right here, silently skipping
	// Archive.Append, the TTL / pin / constraint annotation in archivedTurn, and
	// Segments.AddItem (topic segmentation received no items at all). The handler
	// path in pkg/api/chat_handlers.go already appends without a vector on an embed
	// error; indexTurn must do the same. Segmentation is unaffected by the vector:
	// AddItem never receives an Embedding and decides by Jaccard.
	var vec []float32
	if h.Embed != nil {
		embCtx, embCancel := context.WithTimeout(ctx, 30*time.Second) // audit L-MED-7: derive timeout from parent context to avoid goroutine leak
		defer embCancel()
		v, embErr := h.Embed.Embed(embCtx, userQuery)
		if embErr != nil {
			log.Printf("WARN: chat_harness: embedding failed for turn; indexing without vector: %v", embErr)
		} else {
			vec = v
		}
	}
	item := h.archivedTurn(sessionID, userQuery, assistantResponse, vec)
	if err := h.Archive.Append(item); err != nil {
		log.Printf("WARN: chat_harness: failed to archive memory item: %v", err)
	} else if item.AppliesTo != "" {
		// Retire older constraints on the same predicate, newest wins. After a
		// successful append, so the new item exists and can be named as the superseder.
		if n, err := h.Archive.SupersedePinned(item.TaskID, item.AppliesTo, item.NodeID); err != nil {
			log.Printf("WARN: chat_harness: failed to supersede older constraints: %v", err)
		} else if n > 0 {
			log.Printf("[chat] superseded %d older constraint(s) on %s", n, item.AppliesTo)
		}
	}

	// CHAT_LONG_CONTEXT P5: the same shape of question asked repeatedly is a curation
	// candidate — observed (log + event), never auto-promoted to a skill.
	h.observePatternCandidate(sessionID, userQuery)

	// P1-8 (2026-10-10): Path A — feed the turn into the core.SegmentManager
	// for topic segmentation. The core.SegmentManager decides whether the item
	// stays in the current segment or seals it and starts a new one.
	// See docs/completed/CONTEXT_ARCHIVE_TOPIC_SEGMENTATION_DESIGN.md §3.1.
	if h.Segments != nil {
		scope := chatArchiveTaskID(sessionID)
		h.Segments.AddItem(core.MemoryItem{
			TaskID:    scope,
			NodeID:    scope + "_" + strconv.FormatInt(time.Now().UnixNano(), 36),
			Intent:    userQuery,
			Summary:   assistantResponse,
			Timestamp: time.Now(),
		}, scope)
	}
}
