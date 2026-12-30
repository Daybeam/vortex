package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/daybeam/vortex/core/capability"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/cost"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/core/redact"
	"github.com/daybeam/vortex/core/sop"
	"github.com/daybeam/vortex/pkg/bootmetrics"
	ci "github.com/daybeam/vortex/pkg/codeintel/tools"
	"github.com/daybeam/vortex/store"
)

// authTierKeyType is the unexported context key type for the caller's auth tier.
type authTierKeyType struct{}

// AuthTierKey is the context key used to propagate the caller's auth tier.
var AuthTierKey = authTierKeyType{}

// authTokenKeyType is the unexported context key type for the actual token used.
type authTokenKeyType struct{}

// AuthTokenKey is the context key used to propagate the actual token used for auth.
var AuthTokenKey = authTokenKeyType{}

// authOwnerKeyType is the unexported context key type for the caller's owner ID.
type authOwnerKeyType struct{}

// AuthOwnerKey is the context key used to propagate the caller's resolved OwnerID.
// When APIKeys is not configured, this is "" and all ownership checks are no-ops.
var AuthOwnerKey = authOwnerKeyType{}

// CallerOwnerID extracts the OwnerID from a context. Returns "" if unset.
func CallerOwnerID(ctx context.Context) string {
	if v, ok := ctx.Value(AuthOwnerKey).(string); ok {
		return v
	}
	return ""
}

// EffectiveTier resolves the caller's auth tier for permission checks.
//
// The context is authoritative: HTTP transports put the authenticated tier
// there, and loggedHandler injects TierAdmin for trusted local transports
// (stdio) that never traverse HTTP auth middleware. app.Tier is only the
// process-level fallback for code paths that reach a handler without going
// through loggedHandler (background jobs, direct unit-test calls).
//
// Resolving through one helper keeps every permission decision consistent:
// previously CheckTaskOwnership read the context while isActionAllowed and
// subsystems_discovery read app.Tier, so a stdio caller was admin for
// ownership checks yet fell into the Tier1 allowlist for subsystem actions
// (app.Tier is "" on the stdio apps built in main.go).
func EffectiveTier(ctx context.Context, app *App) string {
	if v, ok := ctx.Value(AuthTierKey).(string); ok {
		return v
	}
	if app != nil {
		return app.Tier
	}
	return ""
}

// CallerIdentity returns the effective caller identity for ownership checks.
// It composes the per-key OwnerID with the per-connection MCP SessionID
// (from the SSE/StreamableHTTP transport) to produce a composite identity.
// This lets a single API key distinguish concurrent SSE sessions:
//   - Both OwnerID and SessionID present → "owner:sessionID" (per-connection isolation)
//   - Only OwnerID present → "owner" (per-key isolation, Phase 1 behavior)
//   - Only SessionID present → "sessionID" (per-connection, no key)
//   - Neither present → "" (no isolation, backward compat)
func CallerIdentity(ctx context.Context) string {
	owner := CallerOwnerID(ctx)
	if cs := server.ClientSessionFromContext(ctx); cs != nil {
		return composeIdentity(owner, cs.SessionID())
	}
	return owner
}

// composeIdentity combines a per-key OwnerID with a per-connection SessionID.
// Exported for testing.
func composeIdentity(ownerID, sessionID string) string {
	if sessionID != "" {
		if ownerID != "" {
			return ownerID + ":" + sessionID
		}
		return sessionID
	}
	return ownerID
}

// CheckTaskOwnership returns true if the caller may access a task with the
// given owner. Admin tier always passes. Empty task owner always passes
// (backward compat with single-operator deployments). Otherwise the caller's
// OwnerID must match the task's OwnerID.
func CheckTaskOwnership(ctx context.Context, taskOwner string) bool {
	tier, _ := ctx.Value(AuthTierKey).(string)
	if tier == TierAdmin {
		return true
	}
	if taskOwner == "" {
		return true
	}
	return taskOwner == CallerIdentity(ctx)
}

// DenyIfNotOwner checks task ownership and logs a cross_owner_denied audit
// event if access is denied. Returns true if the caller should be denied
// (handler should return "not found"). Centralizes the guard+log pattern
// for the 5 task-scoped tool handlers.
func DenyIfNotOwner(ctx context.Context, app *App, taskID string) bool {
	owner := app.Scheduler.GetTaskOwner(taskID)
	if !CheckTaskOwnership(ctx, owner) {
		if app.Logger != nil {
			app.Logger.Log("cross_owner_denied", taskID, "", map[string]any{
				"caller_identity": CallerIdentity(ctx),
				"task_owner":      owner,
			})
		}
		return true
	}
	return false
}

const (
	// TierAdmin grants access to all tools including privileged subsystems.
	TierAdmin = "admin"
	// TierPublic grants access to safe read/submit tools only.
	TierPublic = "public"
)

// App holds all dependencies injected into tool handlers.
type App struct {
	Registry  *config.Registry
	Scheduler *core.DirectedEngine
	TaskStore store.ITaskStore
	ExpStore  store.IExperienceStore
	Schedule  *core.ScheduleManager
	SStore    *store.ScheduleStore
	// ScheduleHistory is nil in file mode; the history endpoint then returns
	// an empty list instead of an error.
	ScheduleHistory   store.IScheduleRunHistoryBackend
	JIT               *jit.JITManager
	Logger            *obs.Logger
	CodeIntel         *ci.Handler
	Navigator         *capability.CapabilityNavigator
	ConfigPath        string
	RootDir           string // project root dir for absolute path resolution (desktop: walked-up config dir)
	Tier              string
	OwnerIsolation    bool // explicit multi-user mode for auth systems without named API keys (for example OAuth)
	ResourceLoader    *core.ResourceLoader
	IntentRouter      *core.IntentRouter
	EmbedClient       core.EmbeddingClient
	MemoryBankStore   *store.MemoryBankStore
	CapProfile        *store.CapabilityProfileStore // same instance the spawner records routing telemetry into; nil = this process never wired it, which exp.get_capability_profile reports as "not wired" rather than an empty list (Q5-1 / O7)
	Archive           *core.ContextArchive
	Promoter          *Promoter // Optional usage-driven hot-promoter for invoke actions
	SOPManager        *sop.SOPManager
	BudgetGate        *core.BudgetGate
	QualityTracker    *core.QualityTracker
	PendingSkillGC    *core.PendingSkillGC
	CostTracker       *cost.CostTracker
	DB                *sql.DB
	LifecycleCtx      context.Context // cancelled on shutdown; passed to subsystems for cancellable background work
	editionSubsystems []EditionSubsystem
	archiveStop       chan struct{} // stops the TTL pruning goroutine (audit: was goroutine leak)
	// shadowWg tracks background shadow-learning goroutines from the proxy
	// subsystem so Shutdown can wait for them to drain (audit R2).
	shadowWg sync.WaitGroup
	// handlerWg tracks subsystem handler goroutines started by Invoke so
	// Shutdown can wait for in-flight handlers to drain (audit RL-1).
	handlerWg sync.WaitGroup
}

// WireQualityTracker creates a QualityTracker, assigns it to app, and returns
// the unsubscribe closure to be deferred by the caller. Keeps caller bodies
// short (size-gate friendly). Design §2.4 scheme D.
func (app *App) WireQualityTracker() func() {
	qt := core.NewQualityTracker()
	app.QualityTracker = qt
	return qt.Wire()
}

// InitArchive wires the ContextArchive (hot-data memory) into the app and
// scheduler, and starts a background TTL pruning goroutine. Called from
// each main_*.go after app creation. Single-task scope only — the
// orchestrator_context_search tool forces task_scope to the caller's task.
func (app *App) InitArchive(outputBase string) {
	app.Archive = core.NewContextArchive(filepath.Join(outputBase, "memory", "context.jsonl"))
	// The constraint guard reads annotated instructions (§P4) out of this archive, so it
	// is wired where the archive is created. RegisterOrReplace because this runs again in
	// tests: a stale guard would hold a previous archive and quietly enforce nothing.
	core.RegisterOrReplaceCommandGuard(core.NewConstraintGuard(app.Archive))
	if app.Scheduler != nil {
		app.Scheduler.SetArchive(app.Archive)
		// Task-side fold (G7 of docs/completed/CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY.md):
		// per-step archive items are fed to one in-memory segment manager keyed by
		// taskID; FoldEngine folds a task's sealed segments into its prompt blocks and
		// answers the decompress tool. No sealed file: a finished task's segments are
		// discarded at terminal cleanup and the archive is the durable store decompress
		// reads back from. The deterministic summarizer is injected so sealed segments
		// and fold blocks carry real text, not the title placeholder.
		taskSegments := core.NewSegmentManager("")
		taskSegments.SetSummarizer(core.SegmentSummarizer)
		app.Scheduler.SetTaskFold(taskSegments, core.NewFoldEngine(taskSegments, app.Archive, app.Logger))
	}
	if app.Registry != nil {
		hub := core.NewContextHub(app.Registry, nil, app.ExpStore)
		app.EmbedClient = core.NewHubEmbeddingClient(hub)
	}
	app.archiveStop = make(chan struct{})
	stop := app.archiveStop
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[archive] pruning ticker panic: %v", r)
			}
		}()
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if pruned, err := app.Archive.PruneExpired(time.Now()); err == nil && pruned > 0 {
					if app.Logger != nil {
						app.Logger.Log("EventPruned", "", "", map[string]any{"count": pruned})
					}
				}
			}
		}
	}()
}

// StopArchive stops the background TTL pruning goroutine (audit: was goroutine leak).
func (app *App) StopArchive() {
	if app.archiveStop != nil {
		close(app.archiveStop)
		app.archiveStop = nil
	}
}

// WaitShadow waits for all pending shadow-learning goroutines to complete
// (audit R2). Call during shutdown to prevent data loss from in-flight
// background learning writes. Bounded by the 10s timeout in each goroutine.
func (app *App) WaitShadow() {
	app.shadowWg.Wait()
}

// WaitIntentRouter waits for the IntentRouter's background embedding refresh
// goroutine to finish (audit FIX 2026-11-24). Nil-safe: when IntentRouter
// is not wired (non-web editions), this is a no-op. Call during shutdown
// to prevent goroutine leaks.
func (app *App) WaitIntentRouter() {
	if app.IntentRouter != nil {
		app.IntentRouter.Wait()
	}
}

// WaitHandlers waits for all in-flight subsystem handler goroutines to
// drain (audit RL-1). Call during shutdown so a handler that ignores its
// context doesn't keep running after the process has started shutting down.
// The handlers are started with a derived timeout context, so even a
// non-cooperative handler will eventually exit when that timeout fires.
func (app *App) WaitHandlers() {
	app.handlerWg.Wait()
}

// jsonOK marshals v and returns a text result.
func jsonOK(v any) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

// jsonOKRedacted marshals v to JSON, then strips known secret patterns from
// the serialized text before it enters the LLM/host context. Used for tool
// outputs whose values are arbitrary structured data (e.g. get_logs events)
// where redacting individual string fields would require a recursive walk.
//
// L2 fix (DELEGATION_HANDOVER_REDESIGN.md §12.6): the redaction patterns
// (sk-…, AKIA…, Bearer …, api_key=…, emails, JWTs) never match JSON structural
// tokens, so running them over the whole JSON text is safe and covers every
// string field uniformly. Toggled by VORTEX_DISABLE_EGRESS_REDACTION.
func jsonOKRedacted(v any) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(redact.RedactEgress(string(data))), nil
}

// loggedHandler wraps an MCP tool handler with structured logging for observability.
func (app *App) loggedHandler(name string, handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// stdio transport doesn't go through HTTP auth middleware, so AuthTierKey
		// is not set in the context. stdio is a trusted local pipe — inject
		// TierAdmin when the tier is missing (don't override explicit settings).
		// This matches the "Dev Mode (No keys configured)" semantic in
		// main_web.go:855-861. Without this, stdio tool calls fail with
		// cross_owner_denied because CheckTaskOwnership sees tier="" (not
		// admin) and the caller identity doesn't match the task owner.
		//
		// SECURITY FIX (2026-10-19): loggedHandler wraps ALL transports, not
		// just stdio. If an SSE/HTTP path fails to set AuthTierKey, the request
		// silently became admin → cross-tenant access via CheckTaskOwnership.
		// Now only inject when the app itself is not public. For public apps,
		// a missing tier stays empty → CheckTaskOwnership denies (safe default).
		if _, ok := ctx.Value(AuthTierKey).(string); !ok && app.Tier != TierPublic {
			ctx = context.WithValue(ctx, AuthTierKey, TierAdmin)
		}

		if app.Logger == nil {
			return handler(ctx, req)
		}

		start := time.Now()
		taskID := strArg(req.Params.Arguments, "task_id")

		effectiveTier := EffectiveTier(ctx, app)

		app.Logger.Log(obs.EventToolCall, taskID, "", map[string]any{
			"tool": name,
			// Bounded and redacted like every other tool-call record. This used
			// to log req.Params.Arguments raw: no size cap, no redaction, on the
			// one path where the parent agent hands over whole prompts and
			// session-level parameters. submit_task alone can carry a multi-KB
			// task body.
			"args":   core.ToolArgsLogString(name, req.Params.Arguments),
			"tier":   effectiveTier,
			"caller": CallerIdentity(ctx),
			"phase":  "started",
		})

		res, err := handler(ctx, req)

		duration := time.Since(start).Seconds()
		detail := map[string]any{
			"tool":     name,
			"duration": duration,
			"phase":    "finished",
			"tier":     effectiveTier,
			"caller":   CallerIdentity(ctx),
		}

		if err != nil {
			detail["error"] = err.Error()
		} else if res != nil && res.IsError {
			detail["error"] = "tool execution failed"
		}

		app.Logger.Log(obs.EventToolCall, taskID, "", detail)
		return res, err
	}
}

// register adds a tool to s and wraps its handler with logging.
func (app *App) register(s *server.MCPServer, tool mcp.Tool, handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) {
	s.AddTool(tool, app.loggedHandler(tool.Name, handler))
}

func (app *App) registerTier2(s *server.MCPServer, tool mcp.Tool, handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) {
	app.register(s, tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if EffectiveTier(ctx, app) != TierAdmin {
			return errResult("permission denied: tool requires admin tier")
		}
		return handler(ctx, req)
	})
}

func errResult(msg string) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultError(msg), nil
}

func strArg(rawArgs any, key string) string {
	args, _ := rawArgs.(map[string]any)
	if args == nil {
		return ""
	}
	v, _ := args[key].(string)
	return v
}

func strSliceArg(rawArgs any, key string) []string {
	args, _ := rawArgs.(map[string]any)
	if args == nil {
		return nil
	}
	raw, ok := args[key]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case string:
		if v == "" {
			return nil
		}
		return splitQuotedCSV(v)
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func intArg(rawArgs any, key string, def int) int {
	args, _ := rawArgs.(map[string]any)
	if args == nil {
		return def
	}
	v, ok := args[key]
	if !ok {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return def
}

func int64Arg(rawArgs any, key string, def int64) int64 {
	args, _ := rawArgs.(map[string]any)
	if args == nil {
		return def
	}
	v, ok := args[key]
	if !ok {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	}
	return def
}

// RegisterAll registers all tools on s (full admin-tier access).
func RegisterAll(s *server.MCPServer, app *App) {
	RegisterTier1(s, app)
	RegisterTier2(s, app)
	bootmetrics.Mark("tools")
}

// RegisterTier1 registers public-safe tools.
func RegisterTier1(s *server.MCPServer, app *App) {
	RegisterSubsystems(app)
	registerTaskList(s, app)
	RegisterResources(s, app)
	registerSkillsListTool(s, app)
	registerSkillsGetTool(s, app)
	registerTasksListTool(s, app)
	registerPutFileTool(s, app)
}

// RegisterTier2 registers admin-only tools.
func RegisterTier2(s *server.MCPServer, app *App) {
	registerAdminTools(s, app)
	registerCommandList(s, app)
	registerGetCommandResult(s, app)
}

func splitQuotedCSV(s string) []string {
	var result []string
	var current strings.Builder
	inDoubleQuote := false
	inSingleQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' && !inSingleQuote:
			inDoubleQuote = !inDoubleQuote
			current.WriteByte(c)
		case c == '\'' && !inDoubleQuote:
			inSingleQuote = !inSingleQuote
			current.WriteByte(c)
		case c == ',' && !inDoubleQuote && !inSingleQuote:
			result = append(result, strings.TrimSpace(current.String()))
			current.Reset()
		default:
			current.WriteByte(c)
		}
	}
	result = append(result, strings.TrimSpace(current.String()))
	return result
}
