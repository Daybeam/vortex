//go:build !web && !dev && !desktop && !android

package main

import (
	"github.com/daybeam/vortex/core/capability"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/cost"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/core/sop"
	"github.com/daybeam/vortex/pkg/acp"
	"github.com/daybeam/vortex/pkg/api"
	"github.com/daybeam/vortex/pkg/featureflags"
	"github.com/daybeam/vortex/pkg/registry"
	"github.com/daybeam/vortex/pkg/runenv"
	"github.com/daybeam/vortex/pkg/shutdown"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/store"
	"github.com/daybeam/vortex/tools"

	ci_analyzer "github.com/daybeam/vortex/pkg/codeintel/analyzer"
	ci_overlay "github.com/daybeam/vortex/pkg/codeintel/overlay"
	ci_tools "github.com/daybeam/vortex/pkg/codeintel/tools"
	"github.com/daybeam/vortex/pkg/telemetry"
)

func resolveStartupPaths(configFlag string) (root, configPath, outputBase, tmpBase, logDir, expDir, schedulePath string) {
	var err error
	root, err = runenv.ResolveDataRoot()
	if err != nil {
		log.Fatalf("无法解析数据根：%v；请设置 VORTEX_ROOT 环境变量", err)
	}

	configPath = filepath.Join(root, "config.json")
	if configFlag != "" {
		configPath = configFlag
	} else if envConfig := os.Getenv("VORTEX_CONFIG"); envConfig != "" {
		configPath = envConfig
	} else {
		osConfig := filepath.Join(root, "config_"+runtime.GOOS+".json")
		if _, err := os.Stat(osConfig); err == nil {
			configPath = osConfig
		}
	}
	outputBase = filepath.Join(root, "outputs")
	tmpBase = filepath.Join(root, "tmp")
	logDir = runenv.LogsDir(root)
	expDir = filepath.Join(root, "experience")
	schedulePath = filepath.Join(expDir, "schedules.json")
	return root, configPath, outputBase, tmpBase, logDir, expDir, schedulePath
}

func main() {
	mode := flag.String("mode", "hub", "run mode: hub | worker")
	execTool := flag.String("exec", "", "one-off tool execution (e.g., orchestrator_discover)")
	execArgs := flag.String("args", "{}", "JSON arguments for the tool")
	execFile := flag.String("file", "", "JSON file containing arguments for the tool")
	configFlag := flag.String("c", "", "path to config file (overrides VORTEX_CONFIG env var and defaults)")
	flag.Parse()

	root, configPath, outputBase, tmpBase, logDir, expDir, schedulePath := resolveStartupPaths(*configFlag)

	// ── Load Environment ──────────────────────────────────────────────────
	loadDotEnv(filepath.Join(root, ".env"))

	// ── Registry ───────────────────────────────────────────────────────────
	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	reg, err := config.NewRegistry(configPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// Register .env hot-reload hook before StartWatcher.
	// See docs/plan/ENV_MIGRATION_HOT_RELOAD_DESIGN.md §change 5.
	envPath := filepath.Join(root, ".env")
	reg.SetEnvReloadHook(func() { loadDotEnvForReload(envPath) })

	reg.StartWatcher(rootCtx)
	reg.StartCompactor(rootCtx)

	// Push feature flags to package-level atomics + register hot-reload callback.
	// See docs/plan/ENV_MIGRATION_HOT_RELOAD_DESIGN.md.
	featureflags.Sync(reg)
	bootstrapRuntime(reg)

	// Override outputBase from config if specified (LE-2 fix)
	outputBase = filepath.Join(root, reg.System.OutputDirOrDefault())

	// FIX (2026-07-11): eagerly register any opt-in multi-instance provider
	// failover slots (ProviderConfig.Instances) into providers.GlobalRouter.
	// Must happen before any task is spawned, since GlobalRouter's normal
	// registration path is reactive (only on first use via a role), which
	// would leave a dedicated backup instance unregistered until some role
	// happened to reference it directly -- defeating the point of a backup.
	providers.RegisterConfiguredInstances(reg, reg.ExternalRuntimes, func(msg string) {
		log.Printf("[provider-instances] %s", msg)
	})

	// ── Logger ────────────────────────────────────────────────────────────
	logger, err := obs.NewLogger(logDir, &reg.System)
	if err != nil {
		log.Fatalf("failed to init logger: %v", err)
	}
	defer logger.Close()

	logger.StartPurgeTicker(rootCtx, 24*time.Hour)

	rotWriter, rwErr := obs.NewRotatingWriter(logDir,
		reg.System.MaxLogSizeMB,
		reg.System.LogRetentionDays,
		reg.System.LogTotalSizeCapMB)
	if rwErr != nil {
		log.Printf("[warning] failed to init rotating stderr capture: %v (continuing without)", rwErr)
	} else {
		defer rotWriter.Close()
		log.SetOutput(rotWriter)
		restoreStderr := rotWriter.StartStderrCapture()
		defer restoreStderr()
		fmt.Fprintln(rotWriter, "[vortex] stderr capture enabled")
	}

	// ── Runtime DB (SQLite) ───────────────────────────────────────────────
	dbPath := getenv("VORTEX_DB_PATH", filepath.Join(root, "orchestrator_runtime.db"))
	db, err := store.InitDB(dbPath)
	if err != nil {
		log.Printf("[warning] %s", store.FileFallbackWarning(err))
		db = nil
	}
	if db != nil {
		defer db.Close()
	}
	setOAuthTokenStore(db) // DB-backed per-user OAuth token persistence.

	// ── Store initialization ──────────────────────────────────────────────
	s, err := store.NewStore(root, expDir, schedulePath, &reg.System, db)
	if err != nil {
		log.Fatalf("failed to init store: %v", err)
	}

	// ── Storage Compactor (SQLite retention + VACUUM) ─────────────────────
	if db != nil {
		compactor := store.NewStorageCompactorFromSettings(db, &reg.System)
		if reg.System.Retention.VacuumOnStartup {
			if err := compactor.RunCompaction(rootCtx); err != nil {
				log.Printf("[warning] startup compaction failed: %v", err)
			}
		}
		go compactor.Start(rootCtx)
	}

	// ── Seed Built-ins (non-destructive) ───────────────────────────────────
	rolesDir := filepath.Join(root, "workspace", "roles")
	sopsDir := filepath.Join(root, "workspace", "sops")
	skillsDir := filepath.Join(root, "workspace", "skills")
	if err := reg.SeedBuiltins(rolesDir, sopsDir, skillsDir); err != nil {
		log.Printf("[warning] seed builtins failed: %v", err)
	}

	// ── Bootstrap Config (File-First) ─────────────────────────────────────
	if s.Config != nil {
		_ = os.MkdirAll(rolesDir, 0755)
		syncedRoles, err := store.BootstrapConfigSync(s.Config, rolesDir)
		if err == nil {
			// Update registry with synced roles from DB/Disk
			reg.Mu.Lock()
			for id, role := range syncedRoles {
				reg.Roles[id] = role
			}
			reg.Mu.Unlock()
		} else {
			log.Printf("[warning] bootstrap config sync failed: %v", err)
		}
		if err := s.Config.SyncSOPsToDB(reg.SOPs); err != nil {
			log.Printf("[warning] SOP version archive sync failed: %v", err)
		}
	}

	if *mode == "worker" {
		log.Fatal("worker mode not available in open core")
	} else if *execTool != "" {
		argsJSON := *execArgs
		if *execFile != "" {
			data, err := os.ReadFile(*execFile)
			if err != nil {
				log.Fatalf("failed to read args file: %v", err)
			}
			argsJSON = string(data)
		}
		runExec(reg, logger, root, outputBase, tmpBase, logDir, expDir, schedulePath, configPath, *execTool, argsJSON, s)
	} else {
		runHub(reg, logger, root, outputBase, tmpBase, logDir, expDir, schedulePath, configPath, s, db, rootCtx, rootCancel)
	}
}

// bootstrapRuntime registers post-registry startup wiring: the config
// hot-reload callback (see docs/plan/ENV_MIGRATION_HOT_RELOAD_DESIGN.md) and
// the agentskills.io standard discovery-path import (G4, project-level
// CWD/.agents/skills/ + user-level ~/.agents/skills/). Imported skills land
// in PendingSkills staging — discoverable only after promote_skill.
// See docs/plan/AGENTIC_SKILL_EXPLORATION_DESIGN.md.
func bootstrapRuntime(reg *config.Registry) {
	// Sync global fallback provider chain from config.
	initOAuthTokenManager()
	syncGlobalFallback(reg)

	reg.OnReload(func() {
		featureflags.Sync(reg)
		core.InvalidateMCPEnvCache()
		invalidateOAuthTokens()
		syncGlobalFallback(reg)
	})

	if projectDir, err := os.Getwd(); err == nil {
		userDir, _ := os.UserHomeDir()
		if n := core.ImportStandardDiscoveryPaths(reg, projectDir, userDir); n > 0 {
			log.Printf("[skills] imported %d skill(s) from .agents/skills/ discovery paths (pending promotion)", n)
		}
	}
}

func runExec(reg *config.Registry, logger *obs.Logger, root, outputBase, tmpBase, logDir, expDir, schedulePath, configPath string, toolName, argsJSON string, s *store.Store) {
	ts := s.Tasks
	es := s.Experience
	ss := s.Schedules
	mbStore := s.MemoryBank
	jitMgr := jit.NewJITManager(reg, root)

	loader := core.NewResourceLoader()
	cookbookDir := filepath.Join(root, "store", "cookbooks")
	loader.SetCache(cookbookDir, reg.System.CookbookCacheEnabled)

	sf := core.NewSignalField(0.95, 10*time.Second)
	scheduler := core.NewDirectedEngine(reg, ts, es, jitMgr, logger, sf, outputBase, tmpBase, loader)
	scheduler.SetMemoryBankStore(mbStore)

	// Wire capability-aware routing: Pareto frontier selection + IRT theta
	// turn budgeting + model registry for context-window fallback.
	var capProfileStore *store.CapabilityProfileStore
	if s.DB != nil {
		capProfileStore = store.NewCapabilityProfileStore(s.DB)
	}
	modelRegistry := registry.NewModelRegistry()
	scheduler.WireCapabilityRouting(capProfileStore, modelRegistry)
	scheduler.WireHooks(reg.System.Hooks, reg.ExternalRuntimes)
	core.RegisterExternalGuards(reg.System.CommandGuards, reg.ExternalRuntimes)

	scheduler.JITSessions = jit.NewJITSessionManager(reg, filepath.Join(root, "scripts"))
	scheduler.SetTaskRegistry(s.TaskRegistry)
	if s.DB != nil {
		scheduler.BaselineStore = store.NewBaselineStore(s.DB)
	}
	scheduler.Sessions = core.NewSessionManager(reg.System.Sandbox.AllowedWorkspaces, 0)
	sm := core.NewScheduleManager(scheduler, es, ss, logger)

	ciAnalyzer := ci_analyzer.NewGoAnalyzer("")
	ciOverlay := ci_overlay.NewManager(ciAnalyzer, "")
	ciHandler := ci_tools.NewHandler(ciAnalyzer, ciOverlay)
	navigator := capability.NewCapabilityNavigator(reg)
	sopsDir := filepath.Join(config.ConfigDir(configPath), "workspace/sops/")
	sopMgr := sop.NewSOPManager(reg, sopsDir)

	app := &tools.App{
		Registry:        reg,
		Scheduler:       scheduler,
		TaskStore:       ts,
		ExpStore:        es,
		Schedule:        sm,
		SStore:          ss,
		JIT:             jitMgr,
		Logger:          logger,
		CodeIntel:       ciHandler,
		Navigator:       navigator,
		SOPManager:      sopMgr,
		ConfigPath:      configPath,
		ResourceLoader:  loader,
		MemoryBankStore: mbStore,
		CapProfile:      capProfileStore,
		DB:              s.DB,
	}
	app.InitArchive(outputBase)

	// Internal MCP Server for tool resolution
	mcpServer := server.NewMCPServer("exec", "1.0.0")
	tools.RegisterAll(mcpServer, app)

	var args map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		log.Fatalf("invalid args JSON: %v", err)
	}

	callReq := mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      toolName,
			Arguments: args,
		},
	}

	// Set ID for the JSON-RPC message
	msgID := 1
	rawReq, _ := json.Marshal(map[string]any{
		"jsonrpc": mcp.JSONRPC_VERSION,
		"method":  string(mcp.MethodToolsCall),
		"id":      msgID,
		"params":  callReq.Params,
	})

	res := mcpServer.HandleMessage(context.Background(), rawReq)

	data, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(data))
}

func runHub(reg *config.Registry, logger *obs.Logger, root, outputBase, tmpBase, logDir, expDir, schedulePath, configPath string, s *store.Store, db *sql.DB, rootCtx context.Context, rootCancel context.CancelFunc) {
	fmt.Fprintln(os.Stderr, "[orchestrator] Starting in Hub mode...")
	for _, dir := range []string{outputBase, tmpBase, logDir, expDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Fatalf("failed to create directory %s: %v", dir, err)
		}
	}

	// ── Stores ────────────────────────────────────────────────────────────
	ts := s.Tasks
	es := s.Experience

	// ── System One Reranker (config-driven, hot-reload safe) ────────────
	wireReranker := func() {
		expStore, ok := es.(*store.ExperienceStore)
		if !ok {
			return
		}
		reg.Mu.RLock()
		rc := reg.System.Reranker
		reg.Mu.RUnlock()
		if rc.BaseURL != "" {
			sysOneP := providers.NewSystemOneProvider(&config.ProviderConfig{
				Provider: "systemone",
				Model:    rc.Model,
				BaseURL:  rc.BaseURL,
				APIKey:   rc.APIKey,
			})
			expStore.SetRerankerClient(providers.NewSystemOneReranker(sysOneP))
			log.Printf("[reranker] enabled (endpoint=%s, model=%s)", rc.BaseURL, rc.Model)
		} else {
			expStore.SetRerankerClient(nil)
			log.Printf("[reranker] disabled (no base_url — using coarse tier ranking)")
		}
	}
	wireReranker()
	reg.OnReload(wireReranker)

	ss := s.Schedules
	mbStore := s.MemoryBank

	// ── Telemetry Exporter (Phase 2 Roadmap - 2026-08-22) ──────────────────
	telemetryExporter := telemetry.NewExporter(reg.System.Telemetry, es)
	go telemetryExporter.StartBackgroundSync(rootCtx)

	// ── JIT Manager ───────────────────────────────────────────────────────
	jitMgr := jit.NewJITManager(reg, root)

	// ── Resource Loader (ADDED 2026-07-14) ────────────────────────────────
	loader := core.NewResourceLoader()
	cookbookDir := filepath.Join(root, "store", "cookbooks")
	loader.SetCache(cookbookDir, reg.System.CookbookCacheEnabled)

	// ── Cookbook Syncer (ADDED 2026-07-14) ────────────────────────────────
	syncer := core.NewCookbookSyncer(reg, loader, logger)
	syncer.Start()
	defer syncer.Stop()

	// ── Discovery Syncer ─────────────────────────────────────────────────
	discoverySyncer := core.NewDiscoverySyncer(reg, loader, logger)
	if discoverySyncer.SourceCount() > 0 {
		discoverySyncer.Start()
		defer discoverySyncer.Stop()
		log.Printf("[discovery] %d source(s) configured, syncer started", discoverySyncer.SourceCount())
	}

	// ── Signal Field ──────────────────────────────────────────────────────
	sf := core.NewSignalField(0.95, 10*time.Second)
	sf.Start()
	defer sf.Stop()

	// ── Scheduler ─────────────────────────────────────────────────────────
	scheduler := core.NewDirectedEngine(reg, ts, es, jitMgr, logger, sf, outputBase, tmpBase, loader)
	scheduler.SetMemoryBankStore(mbStore)
	scheduler.SetAuditLogger(core.NewAuditLogger(runenv.AuditChainPath(logDir)))
	ct, ctErr := cost.NewCostTracker(runenv.CostDBPath(logDir))
	if ctErr != nil {
		log.Printf("[warning] cost tracker init failed: %v", ctErr)
	} else {
		defer ct.Close()
	}
	scheduler.SetCostTracker(ct)
	// The hub is the default mode; without this it records no routing
	// telemetry while the other three entrypoints do (O39).
	var capProfileStore *store.CapabilityProfileStore
	if s.DB != nil {
		capProfileStore = store.NewCapabilityProfileStore(s.DB)
	}
	scheduler.WireCapabilityRouting(capProfileStore, registry.NewModelRegistry())
	scheduler.JITSessions = jit.NewJITSessionManager(reg, filepath.Join(root, "scripts"))
	scheduler.SetTaskRegistry(s.TaskRegistry)
	if s.DB != nil {
		scheduler.BaselineStore = store.NewBaselineStore(s.DB)
	}
	scheduler.Sessions = core.NewSessionManager(reg.System.Sandbox.AllowedWorkspaces, 0)

	// ── System One Decision Model (config-driven, hot-reload safe) ─────────
	wireSystemOne := func() {
		reg.Mu.RLock()
		sc := reg.System.SystemOne
		reg.Mu.RUnlock()
		if sc.BaseURL != "" && (sc.EnableDecisionGate || sc.EnableToolRouter || sc.EnableFailureClassify || sc.EnableSieve) {
			sysOneP := providers.NewSystemOneProvider(&config.ProviderConfig{
				Provider: "systemone",
				Model:    sc.Model,
				BaseURL:  sc.BaseURL,
				APIKey:   sc.APIKey,
				Extra:    map[string]any{"envelope": sc.Envelope},
			})
			scheduler.SetSystemOneProvider(sysOneP, sc)
			log.Printf("[systemone] enabled (endpoint=%s, model=%s, gate=%v, router=%v, classify=%v, sieve=%v)",
				sc.BaseURL, sc.Model, sc.EnableDecisionGate, sc.EnableToolRouter, sc.EnableFailureClassify, sc.EnableSieve)
		} else {
			scheduler.SetSystemOneProvider(nil, sc)
			log.Printf("[systemone] disabled (no base_url or no enable flags)")
		}
	}
	wireSystemOne()
	reg.OnReload(wireSystemOne)

	// audit H10: wait for fire-and-forget DB saves to drain before db.Close.
	// Must be deferred BEFORE scheduler.Stop so LIFO order runs it AFTER
	// scheduler.Stop (which cancels lifecycleCtx) but BEFORE db.Close.
	if expStore, ok := es.(*store.ExperienceStore); ok {
		defer expStore.WaitAsyncSaves()
	}
	defer scheduler.Stop() // drain background goroutines on exit

	// ── Global Event Logger (trajectory capture) ─────────────────────────
	// Writes all EventBus events to global_trajectory.jsonl. Passive
	// subscriber — zero risk, immediate value for replay/audit.
	gel, gelErr := obs.NewGlobalEventLogger(logDir)
	if gelErr != nil {
		log.Printf("[event-log] failed to init GlobalEventLogger: %v (continuing without)", gelErr)
	} else {
		gel.HookEventBus(obs.DefaultBus)
		defer gel.Close()
	}

	// ── Offline Replay Scheduler (self-optimization) ──────────────────────
	if s.DB != nil && getenv("VORTEX_REPLAY_ENABLED", "1") != "" {
		replayer := core.NewReplayer(runenv.TrajectoryPath(logDir))
		if expStore, ok := s.Experience.(*store.ExperienceStore); ok {
			replaySched := core.NewReplayScheduler(replayer, nil, expStore, s.DB, nil)
			replaySched.SetCrossFamilyVerifier(
				func() string {
					return scheduler.GetCrossFamilyVerifier(reg.DefaultProviderName())
				},
				scheduler.GetSpawner(),
			)
			go replaySched.Start(rootCtx, 6*time.Hour)
			log.Printf("[replay] offline replay scheduler enabled (6h interval, cross-family verifier wired)")
		}
	}

	// ── Schedule Manager ──────────────────────────────────────────────────
	sm := core.NewScheduleManager(scheduler, es, ss, logger)
	wireScheduleDelivery(rootCtx, sm, s.DB, s.TaskRegistry)
	sm.SetLifecycleCtx(rootCtx)
	sm.Start()
	defer sm.Stop()

	// ── FMC Batch Ticker (ADDED 2026-09-09) ──────────────────────────────
	// Opt-in: no-ops unless registry.System.FMCWeakModel is configured. See
	// core/fmc_ticker.go's doc comment for the full design rationale.
	fmcTicker := core.NewFMCBatchTicker(reg, reg.ExternalRuntimes, es, logger)
	fmcTicker.Start()
	defer fmcTicker.Stop()

	// ── CodeIntel ─────────────────────────────────────────────────────────
	ciAnalyzer := ci_analyzer.NewGoAnalyzer("")
	ciOverlay := ci_overlay.NewManager(ciAnalyzer, "")
	ciHandler := ci_tools.NewHandler(ciAnalyzer, ciOverlay)
	navigator := capability.NewCapabilityNavigator(reg)
	sopsDir := filepath.Join(config.ConfigDir(configPath), "workspace/sops/")
	sopMgr := sop.NewSOPManager(reg, sopsDir)

	// ── MCP Server ────────────────────────────────────────────────────────
	mcpServer := server.NewMCPServer("orchestrator_mcp", "1.0.0", server.WithInstructions(tools.ResolveServerInstructions(reg, false)))

	app := &tools.App{
		Registry:        reg,
		Scheduler:       scheduler,
		TaskStore:       ts,
		ExpStore:        es,
		Schedule:        sm,
		SStore:          ss,
		JIT:             jitMgr,
		Logger:          logger,
		CodeIntel:       ciHandler,
		Navigator:       navigator,
		SOPManager:      sopMgr,
		ConfigPath:      configPath,
		ResourceLoader:  loader,
		MemoryBankStore: mbStore,
		DB:              s.DB,
		CapProfile:      capProfileStore,
		ScheduleHistory: s.ScheduleHistory,
	}
	app.InitArchive(outputBase)
	defer app.StopArchive() // audit M12: stop pruning goroutine on shutdown

	if wh := api.WireTaskWebhook(scheduler, reg.System.Notifications.Routes); wh != nil {
		defer wh()
		fmt.Fprintln(os.Stderr, "[vortex] task webhook callback enabled")
	}

	// Budget Gate: auto-suspend tasks when token usage exceeds configured
	// thresholds. No-op unless budget_gate.enabled is set in config.json.
	bg := core.NewBudgetGate(reg.System.BudgetGate, scheduler)
	if bg != nil {
		defer bg.Wire()()
		fmt.Fprintln(os.Stderr, "[orchestrator] budget gate enabled")
	}
	app.BudgetGate = bg
	app.CostTracker = ct
	defer app.WireQualityTracker()() // design §2.4 scheme D: quality trend observability
	if err := app.SetupSubsystems(mcpServer); err != nil {
		log.Fatalf("failed to init subsystems: %v", err)
	}
	tools.RegisterAll(mcpServer, app)

	// Prune stale JIT experience patterns on startup (audit finding H8 —
	// was only called in main_web.go, not the standard edition).
	if app.ExpStore != nil && app.Registry != nil {
		if pruned := app.ExpStore.PruneStaleJITRefs(app.Registry); pruned > 0 {
			fmt.Fprintf(os.Stderr, "[orchestrator] Pruned %d stale JIT experience patterns\n", pruned)
		}
	}

	// Close all cached MCP subprocesses and JIT sessions on shutdown to
	// prevent orphaned processes (audit findings C2/C3).
	defer scheduler.GetSpawner().CloseMCPConnections()
	if scheduler.JITSessions != nil {
		defer scheduler.JITSessions.CloseAll()
	}

	// ── Transport ─────────────────────────────────────────────────────────
	transport := getenv("VORTEX_TRANSPORT", "stdio")
	switch transport {
	case "sse":
		serveSSE(mcpServer, rootCancel) // audit L4: pass rootCancel so background goroutines stop on shutdown
	case "acp":
		fmt.Fprintln(os.Stderr, "[orchestrator] ACP transport mode (Agent Client Protocol over stdio)")
		if err := acp.ServeACPWithOptions(scheduler, os.Stdin, os.Stdout, acp.ServeACPOptions{Dialect: app.Registry.ACP.Dialect}); err != nil {
			log.Printf("[acp] server error: %v", err)
		}
	default:
		fmt.Fprintln(os.Stderr, "[orchestrator] stdio mode (Claude Desktop)")
		// Graceful shutdown on SIGINT/SIGTERM: run ServeStdio in a goroutine,
		// wait for server done or signal. On signal, rootCancel stops bg goroutines
		// and we return normally so deferred cleanup runs (audit H7).
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(sigCh)

		serverDone := make(chan error, 1)
		go func() {
			serverDone <- server.ServeStdio(mcpServer)
		}()

		if err := shutdown.WaitForServerOrSignal(serverDone, sigCh, rootCancel, os.Stdin); err != nil {
			// audit L7: don't use log.Fatalf — os.Exit skips deferred cleanup
			// (CloseMCPConnections, JITSessions.CloseAll, scheduler.Stop, etc.).
			// Log and return normally so defers run.
			log.Printf("[orchestrator] stdio server error: %v", err)
		}
	}
}

// loadDotEnv is defined in dotenv.go (shared with main_web.go, no build tag).
