package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/sieve"
	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/store"
	"github.com/daybeam/vortex/tools"
)

func NewChatHandler(app *tools.App) *ChatHandler {
	var chatBackend store.IChatBackend
	var outbox store.IChatOutbox
	var wakeStore store.IWakeStore
	if app.DB != nil {
		chatBackend = store.NewSQLiteChatBackend(app.DB)
		outbox = store.NewSQLiteChatOutbox(app.DB)
		wakeStore = store.NewSQLiteWakeStore(app.DB)
	}
	sessionDir := ""
	if app.RootDir != "" {
		sessionDir = filepath.Join(app.RootDir, "outputs", "chat")
	}
	chatStore := chat.NewChatSessionStore(sessionDir, chatBackend)

	chatMemWindowSize := 10
	if app.Registry != nil && app.Registry.System.ChatMemoryWindowSize > 0 {
		chatMemWindowSize = app.Registry.System.ChatMemoryWindowSize
	}
	chatMem := chat.NewRollingWindowMemory(chatMemWindowSize)
	if app.Registry != nil && app.Registry.System.ChatMemoryMaxTokens > 0 {
		chatMem.MaxTokens = app.Registry.System.ChatMemoryMaxTokens
	}
	// Wire MemoryBank for settled-preference reads (replaces synchronous
	// FactCache extraction). Spec: docs/completed/2026-11-27/USER_PROFILE_INCREMENTAL_INDEXER.md §5.2
	chatMem.MemoryBank = mbStoreForHarness(app)

	// Topic segmentation (G1 of CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY.md).
	//
	// The engine has been complete and tested since 2026-10-10; what was missing was
	// this line of assembly, which is why indexTurn's `if h.Segments != nil` branch
	// had never taken its true arm in production. No LLM is involved in
	// segmentation (Jaccard + optional cosine), so wiring it changes no cost.
	//
	// MaxSealed is set because this manager is process-wide: without a cap the sealed
	// list grows for the life of the process, one entry per topic change in every
	// session ever seen. The task-side FoldEngine deliberately runs unbounded (it
	// indexes into the same list with a FoldBaseline).
	segments := core.NewSegmentManager(chatSegmentsPath(sessionDir))
	segments.MaxSealed = chatSealedSegmentsRetained
	segments.SetEmbeddingClient(app.EmbedClient)
	// Seal-time summaries are deterministic and anchor-carrying (chat.SegmentSummarizer):
	// no model is called, so a topic change costs nothing and a summary that does not
	// change keeps the prompt prefix cacheable. chatMem reads these back through
	// Segments instead of re-summarising the whole history every turn.
	segments.SetSummarizer(chat.SegmentSummarizer)
	chatMem.Segments = segments

	chatMaxTurns := chat.DefaultMaxTurns
	if app.Registry != nil {
		if t := app.Registry.System.MaxToolTurns; t > 0 {
			chatMaxTurns = t
		}
		if t := app.Registry.System.ChatMaxTurns; t > 0 {
			chatMaxTurns = t
		}
	}
	chatMaxOutputTokens := 2048
	if app.Registry != nil && app.Registry.System.ChatMaxOutputTokens > 0 {
		chatMaxOutputTokens = app.Registry.System.ChatMaxOutputTokens
	}
	wakeReserve := chat.DefaultWakeReserve
	wakeReserveRatio := chat.DefaultWakeReserveRatio
	if app.Registry != nil {
		// 0 = package default; negative = reserve disabled (off switch).
		// Forward anything non-zero, not just positive values.
		if v := app.Registry.System.WakeReserve; v != 0 {
			wakeReserve = v
		}
		if v := app.Registry.System.WakeReserveRatio; v != 0 {
			wakeReserveRatio = v
		}
	}
	chatSessionRoot := os.Getenv("HARNESSBENCH_WORKSPACE")

	_ = wakeContractMode()

	harness := &chat.ChatHarness{
		Archive:           app.Archive,
		MemoryBank:        mbStoreForHarness(app),
		Embed:             app.EmbedClient,
		OutputBase:        "outputs",
		MaxTurns:          chatMaxTurns,
		WakeReserve:       wakeReserve,
		WakeReserveRatio:  wakeReserveRatio,
		MaxOutputTokens:   chatMaxOutputTokens,
		SessionRoot:       chatSessionRoot,
		Sieve:             sieve.NewSieve(100),
		Memory:            chatMem,
		Segments:          segments,
		MemoryItemTTL:     chatMemoryItemTTL(app.Registry),
		PatternCandidates: chat.NewPatternCandidateTracker(),
		ReadinessGateSoft: app.Registry.System.ReadinessGateSoft,
		SkillQuickPath: func(query string) *chat.QuickPathMatch {
			if app.ExpStore == nil || query == "" {
				return nil
			}
			qctx, qcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer qcancel()
			ids := app.ExpStore.QueryRelevantSkills(qctx, query, 1)
			if len(ids) == 0 {
				return nil
			}
			gs, ok := app.ExpStore.GetGeneratedSkill(ids[0])
			if !ok || !gs.IsVerified {
				return nil
			}
			return &chat.QuickPathMatch{
				SkillID:   gs.ID,
				ToolName:  gs.ID,
				Signature: gs.Signature,
			}
		},
		DelegateStatus: func(taskID string, wait time.Duration) (map[string]any, bool) {
			if app.Scheduler == nil {
				return nil, false
			}
			if wait > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), wait+2*time.Second)
				defer cancel()
				return app.Scheduler.WaitTask(ctx, taskID, wait, "full")
			}
			return app.Scheduler.GetStatus(taskID, "full")
		},
	}

	if pc := app.Registry.ResolveProviderConfig(&config.Role{}); pc != nil {
		if p, err := providers.Get(pc, app.Registry.ExternalRuntimes); err == nil {
			harness.Provider = p
			harness.Model = pc.Model
			harness.MaxContextWindow = pc.MaxContextWindow
		}
	}
	// The chat foreground sends prompts straight to a provider, so it needs the
	// same egress seam the spawn loop and the side paths got in S4. Resolved by
	// provider NAME rather than by this config: a role-bound harness runs on a
	// different provider, and "trusted provider" has to mean the one actually
	// being called. WrapEgressProviderByName is a no-op when sanitization is off,
	// when the provider is trusted, or when no sanitizer was published.
	harness.EgressSanitizer = func(ctx context.Context, p providers.Provider, taskID string) (context.Context, providers.Provider) {
		return core.WrapEgressProviderByName(ctx, p, app.Registry, p.Name(), taskID)
	}

	handler := &ChatHandler{
		App:               app,
		Harness:           harness,
		Store:             chatStore,
		Outbox:            outbox,
		WakeStore:         wakeStore,
		hookRunner:        core.NewHookRunner(app.Registry.System.Hooks, app.Registry.ExternalRuntimes, app.Logger),
		delegWatchStop:    make(chan struct{}),
	}

	// ChannelAuthGate (enterprise) removed in open-core; channels use
	// whitelist-only auth.

	if app.Scheduler != nil {
		app.Scheduler.SetEmitEventFunc(func(sessionID, eventType, data string, meta map[string]any) error {
			session := chatStore.Get(sessionID)
			if session == nil {
				return fmt.Errorf("chat session not found: %s", sessionID)
			}
			session.AddEvent(chat.ChatEvent{Type: eventType, Data: data, Meta: meta})
			return nil
		})
	}

	// Wire UserProfileIndexer for async preference extraction.
	// Spec: docs/completed/2026-11-27/USER_PROFILE_INCREMENTAL_INDEXER.md §2
	if mbStore := mbStoreForHarness(app); mbStore != nil {
		threshold := app.Registry.System.UserProfileIndexerThreshold
		interval := parseUserProfileIndexerInterval(app.Registry.System.UserProfileIndexerInterval)
		handler.profileIndexer = chat.NewUserProfileIndexer(mbStore, threshold, interval)
		go handler.profileIndexer.Start(app.LifecycleCtx)
	}

	handler.WireTaskCompletionCallbacks()
	return handler
}

// chatSealedSegmentsRetained bounds the chat path's in-memory sealed segments.
//
// Sized against use, not against storage: the chat manager serves every session in
// the process, and a segment seals on a topic change, so a few thousand is many
// conversations' worth. Past that, the oldest are dropped in favour of recall of
// recent history — which is the same trade the sliding window itself makes.
const chatSealedSegmentsRetained = 512

// chatSegmentsPath returns the JSONL file sealed chat segments append to, or "" when
// there is no data directory.
//
// Returning "" rather than a bare filename matters: filepath.Join("", "segments.jsonl")
// is "segments.jsonl", which would be written into whatever the process's working
// directory happens to be. SegmentManager treats "" as "do not persist".
func chatSegmentsPath(sessionDir string) string {
	if sessionDir == "" {
		return ""
	}
	return filepath.Join(sessionDir, "segments.jsonl")
}

// chatMemoryItemTTL resolves the chat memory retention policy.
//
// Empty means the default (90 days); an explicit "0" or a negative duration means
// "keep forever", which is what a deployment that predates the field expects and what
// an operator who does not want automatic deletion needs to be able to say.
func chatMemoryItemTTL(reg *config.Registry) time.Duration {
	if reg == nil {
		return chat.DefaultChatMemoryItemTTL
	}
	s := reg.System.ChatMemoryItemTTL
	if s == "" {
		return chat.DefaultChatMemoryItemTTL
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return chat.DefaultChatMemoryItemTTL
	}
	if d <= 0 {
		return 0
	}
	return d
}

// parseUserProfileIndexerInterval parses the config string (e.g. "1h", "30m")
// into a time.Duration. Empty or invalid → default 1h.
func parseUserProfileIndexerInterval(s string) time.Duration {
	if s == "" {
		return chat.DefaultUserProfileIndexerInterval
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return chat.DefaultUserProfileIndexerInterval
	}
	return d
}
