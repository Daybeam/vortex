package store

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

type FileExperienceBackend struct {
	dir string
}

func (b *FileExperienceBackend) Save(ctx context.Context, data map[string]any) error {
	for k, v := range data {
		path := filepath.Join(b.dir, k+".json")
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, b, 0644); err != nil {
			return err
		}
	}
	return nil
}

func (b *FileExperienceBackend) Load(ctx context.Context) (map[string]any, error) {
	data := make(map[string]any)
	return data, nil
}

func (b *FileExperienceBackend) SaveDecisionOutcome(ctx context.Context, do *DecisionOutcome) error {
	return nil
}

func (b *FileExperienceBackend) SaveTaskPattern(ctx context.Context, p *TaskPattern) error {
	return nil
}

func (b *FileExperienceBackend) SaveRoleProfile(ctx context.Context, rp *RoleProfile) error {
	return nil
}

func (b *FileExperienceBackend) SaveRouteWeight(ctx context.Context, rw *RouteWeight) error {
	return nil
}

func (b *FileExperienceBackend) SaveGeneratedSkill(ctx context.Context, gs *GeneratedSkill) error {
	return nil
}

func (b *FileExperienceBackend) SaveGeneratedTerm(ctx context.Context, gt *GeneratedTerm) error {
	return nil
}

func (b *FileExperienceBackend) SaveSkillAffinity(ctx context.Context, sa *SkillAffinity) error {
	return nil
}

func (b *FileExperienceBackend) SaveEnvironmentIssue(ctx context.Context, ei *EnvironmentIssue) error {
	return nil
}

func (b *FileExperienceBackend) SaveRoleAffinity(ctx context.Context, roleID, taskType string, score float64) error {
	return nil
}

func (b *FileExperienceBackend) SaveDecisionPrecedent(ctx context.Context, node *schemas.DecisionNode) error {
	return nil
}

func (b *FileExperienceBackend) SaveStatePotential(ctx context.Context, sp *StatePotential) error {
	return nil
}

func (b *FileExperienceBackend) SaveCooccurrence(ctx context.Context, c *CooccurrenceEntry) error {
	return nil
}

func (b *FileExperienceBackend) GetCompoundCandidates(ctx context.Context, minCount int, minSuccessRate float64) ([]*CooccurrenceEntry, error) {
	return nil, nil
}

func (b *FileExperienceBackend) GetCooccurrencePartners(ctx context.Context, toolA string, minCount int) ([]*CooccurrenceEntry, error) {
	return nil, nil
}

func (b *FileExperienceBackend) SaveExperienceNode(ctx context.Context, node *ExperienceNode) error {
	return nil
}

func (b *FileExperienceBackend) SaveExperienceEdge(ctx context.Context, edge ExperienceEdge) error {
	return nil
}

func (b *FileExperienceBackend) LoadExperienceNodes(ctx context.Context) (map[string]*ExperienceNode, error) {
	return nil, nil
}

func (b *FileExperienceBackend) LoadExperienceEdges(ctx context.Context) ([]ExperienceEdge, error) {
	return nil, nil
}

func (b *FileExperienceBackend) SavePromotionAuditLog(ctx context.Context, log *PromotionAuditLog) error {
	return nil
}

func (b *FileExperienceBackend) LoadPromotionAuditLogs(ctx context.Context) ([]PromotionAuditLog, error) {
	return nil, nil
}

// SaveExperienceBatch for the file backend is a no-op (file writes happen
// via writeBytes in PersistAll). Implemented to satisfy IExperienceBackend.
func (b *FileExperienceBackend) SaveExperienceBatch(ctx context.Context, nodes []*ExperienceNode, edges []ExperienceEdge, logs []PromotionAuditLog) error {
	return nil
}

// ExperienceStore manages experience data using a backend.
type ExperienceStore struct {
	Mu           sync.RWMutex
	dir          string
	backend      IExperienceBackend
	taskStore    ITaskStore
	System       *config.SystemSettings
	TaskPatterns map[string]TaskPattern
	// sequenceKeyIndex maps SequenceKey → patternID for O(1) lookup in
	// upsertTaskPattern and jit_candidate_ops, replacing O(N) full scans
	// (audit M-6). Not JSON-serialized — rebuilt on load.
	sequenceKeyIndex map[string]string
	// familyKeyStats holds coarse-grained statistics aggregated by FamilyKey,
	// stable under temperature-driven variance. Spec: docs/completed/2026-11-27/MEMORY_TWO_TIER_KEY.md §3
	// Not JSON-serialized — rebuilt on load from TaskPatterns.
	familyKeyStats map[string]*FamilyStats
	RoleProfiles     map[string]*RoleProfile
	DecisionOutcomes []*DecisionOutcome
	SkillAffinities  map[string]*SkillAffinity
	// skillAffinityBySkill maps AddedSkill → list of SkillAffinities keys
	// for O(skills_for_this_skill) lookup in experienceScore's similarity
	// smoothing, replacing O(total_affinities) full scan (audit M-5).
	// Not JSON-serialized — rebuilt on load.
	skillAffinityBySkill map[string][]string
	GeneratedSkills      map[string]*GeneratedSkill
	ArchivedSkills       map[string]*GeneratedSkill
	GeneratedTerms       map[string]*GeneratedTerm
	ArchivedTerms        map[string]*GeneratedTerm
	// RoutingMatrix indices: [RoleID][ModelID][Capability][SkillID]
	RoutingMatrix      map[string]map[string]map[string]map[string]*RouteWeight
	EnvironmentIssues  map[string]*EnvironmentIssue
	DecisionPrecedents map[string]*schemas.DecisionNode // ADDED (2026-08-26)
	// AntiPatternStore persists structural dev pitfalls for subagent injection.
	AntiPatternStore *AntiPatternStore // ADDED (2026-08-27)

	// Experience Graph Nodes (ADDED 2026-09-06 for FMC)
	Nodes map[string]*ExperienceNode `json:"nodes"`
	Edges []ExperienceEdge           `json:"edges"`

	// nodeIndex is a secondary index for O(1) Tier 1 experience retrieval
	// keyed by FailureMode + "\x00" + Capability (audit PERF-3: was O(N) scan).
	// Not JSON-serialized — rebuilt on load.
	nodeIndex map[string][]*ExperienceNode

	// patternTokensCache caches tokenized TaskPatterns for BM25 scoring in
	// QuerySimilarPatterns, avoiding O(N) re-tokenization of all patterns on
	// every query (audit P-5). Invalidated on upsertTaskPattern.
	// Not JSON-serialized — rebuilt lazily.
	patternTokensCache map[string]map[string]int

	// bm25StatsCache caches corpus-level BM25 statistics (termDocFreqs and
	// avgdl) derived from patternTokensCache, avoiding O(N) recomputation on
	// every query (audit H9). Invalidated together with patternTokensCache.
	// Not JSON-serialized — rebuilt lazily.
	bm25TermDocFreqsCache map[string]int
	bm25AvgdlCache        float64

	// JIT Promotion Audit (ADDED 2026-09-06)
	JITCandidates      map[string]*JITCandidate `json:"jit_candidates"`
	PromotionAuditLogs []PromotionAuditLog      `json:"promotion_audit_logs"`

	// queryRelevantAntiPatterns is a helper on the store struct that scans
	// the AntiPatternStore for precedents matching the task intent keywords.
	RoleAffinities map[string]map[string]float64

	// StatePotentials: empirical success rate per environment state.
	// ADDED (2026-09-08) for State-Potential Dynamic Routing.
	StatePotentials map[string]*StatePotential

	embeddingClient IEmbeddingClient

	// skillExposures maps "taskID/stepID" to generated skill IDs attached to
	// that step's prompt. Dynamic skills are attached only to the spawn
	// prompt, never to the graph step's AdditionalSkills, so without this
	// handoff they never reach StepRecord.Skills and UsageCount stays 0
	// forever (the promotion gate becomes unreachable).
	skillExposures map[string][]string

	// skillLiveness reports whether the tool backing a generated skill is
	// still registered. Nil = no filtering (stores built without a registry).
	// A JIT tool expires after its TTL while its GeneratedSkill record lives
	// on, so retrieval must not keep injecting dead ids into spawn prompts.
	skillLiveness func(skillID string) bool

	// rerankerClient provides System One semantic reranking of coarse retrieval
	// candidates. When nil, RetrieveRelevantExperience returns coarse order.
	// Scores are runtime-only — never persisted (whitepaper §1.3).
	rerankerClient IRerankerClient

	// persistInFlight prevents unbounded goroutine spawn from
	// RecordTaskCompletion's fire-and-forget persist. If a persist
	// is already running, the next one is skipped — the subsequent
	// persist will pick up all accumulated changes.
	persistInFlight atomic.Bool

	// stateSaveInFlight prevents unbounded goroutine spawn from
	// updateStatePotentialsLocked's fire-and-forget DB save. If a save
	// is already running, the next one is skipped — the subsequent
	// persist (PersistAll) will pick up all accumulated changes from
	// memory. Same debounce pattern as persistInFlight (audit M5).
	stateSaveInFlight atomic.Bool

	// saveWg tracks fire-and-forget DB save goroutines (StatePotential,
	// Cooccurrence) so shutdown can wait for them to drain before closing
	// the backend (audit H10).
	saveWg sync.WaitGroup

	// embeddingWg tracks async embedding goroutines (DecisionPrecedent).
	// PersistAll waits on this before snapshotting so the first persist
	// after an upsert includes the embedding (DB-audit P1 timing fix).
	embeddingWg sync.WaitGroup

	// lifecycleCtx is used as parent for async embedding goroutines
	// (audit C-13). When nil, context.Background() is used.
	lifecycleCtx context.Context
}

// SetLifecycleContext sets the parent context for async operations (audit C-13).
func (es *ExperienceStore) SetLifecycleContext(ctx context.Context) {
	es.Mu.Lock()
	es.lifecycleCtx = ctx
	es.Mu.Unlock()
}

// WaitAsyncSaves blocks until all fire-and-forget DB save goroutines
// (StatePotential, Cooccurrence) and async embedding goroutines
// (DecisionPrecedent) have completed. Call before closing the backend
// to prevent "database is closed" errors (audit H10).
func (es *ExperienceStore) WaitAsyncSaves() {
	es.saveWg.Wait()
	es.embeddingWg.Wait()
}

type EnvironmentIssue struct {
	Command    string    `json:"command"`
	Message    string    `json:"message"`
	Count      int       `json:"count"`
	LastSeen   time.Time `json:"last_seen"`
	IsResolved bool      `json:"is_resolved"`
}

func NewExperienceStore(dir string, ts ITaskStore, sys *config.SystemSettings, expBackend IExperienceBackend, apBackend IAntiPatternBackend) (*ExperienceStore, error) {
	backend := expBackend
	if backend == nil {
		backend = &FileExperienceBackend{dir: dir}
	}
	es := &ExperienceStore{
		dir:                  dir,
		backend:              backend,
		taskStore:            ts,
		System:               sys,
		TaskPatterns:         make(map[string]TaskPattern),
		sequenceKeyIndex:     make(map[string]string),
		familyKeyStats:       make(map[string]*FamilyStats),
		RoleProfiles:         make(map[string]*RoleProfile),
		SkillAffinities:      make(map[string]*SkillAffinity),
		skillAffinityBySkill: make(map[string][]string),
		GeneratedSkills:      make(map[string]*GeneratedSkill),
		ArchivedSkills:       make(map[string]*GeneratedSkill),
		GeneratedTerms:       make(map[string]*GeneratedTerm),
		ArchivedTerms:        make(map[string]*GeneratedTerm),
		RoutingMatrix:        make(map[string]map[string]map[string]map[string]*RouteWeight),
		EnvironmentIssues:    make(map[string]*EnvironmentIssue),
		DecisionPrecedents:   make(map[string]*schemas.DecisionNode),
		AntiPatternStore:     NewAntiPatternStore(nil, apBackend),
		Nodes:                make(map[string]*ExperienceNode),
		Edges:                make([]ExperienceEdge, 0),
		JITCandidates:        make(map[string]*JITCandidate),
		PromotionAuditLogs:   make([]PromotionAuditLog, 0),
		RoleAffinities:       make(map[string]map[string]float64),
		StatePotentials:      make(map[string]*StatePotential),
	}
	es.load()
	es.loadSeeds()
	es.SeedDomainTerms()
	return es, nil
}

func (s *ExperienceStore) SetEmbeddingClient(cli IEmbeddingClient) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.embeddingClient = cli
	// DB-audit P1 (VECTOR_EMPTY): propagate embedding client to AntiPatternStore
	// so Upsert computes embeddings. Previously the embedder resolver was nil
	// (NewAntiPatternStore(nil, ...)), so anti_patterns.embedding was always empty.
	if s.AntiPatternStore != nil {
		s.AntiPatternStore.embedder = func() IEmbeddingClient { return cli }
	}
}

// SetRerankerClient wires a System One reranker for experience retrieval.
// When set, RetrieveRelevantExperience applies RRF fusion of coarse retrieval
// order with fine reranker scores (whitepaper §3). Pass nil to disable.
func (s *ExperienceStore) SetRerankerClient(cli IRerankerClient) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.rerankerClient = cli
}

func (es *ExperienceStore) load() {
	es.Mu.Lock()
	defer es.Mu.Unlock()

	readJSON(filepath.Join(es.dir, "task_patterns.json"), &es.TaskPatterns)
	readJSON(filepath.Join(es.dir, "role_profiles.json"), &es.RoleProfiles)
	readJSON(filepath.Join(es.dir, "skill_affinity.json"), &es.SkillAffinities)
	readJSON(filepath.Join(es.dir, "routing_matrix.json"), &es.RoutingMatrix)
	readJSON(filepath.Join(es.dir, "generated_skills.json"), &es.GeneratedSkills)
	readJSON(filepath.Join(es.dir, "archived_skills.json"), &es.ArchivedSkills)
	readJSON(filepath.Join(es.dir, "generated_terms.json"), &es.GeneratedTerms)
	readJSON(filepath.Join(es.dir, "archived_terms.json"), &es.ArchivedTerms)
	readJSON(filepath.Join(es.dir, "environment_issues.json"), &es.EnvironmentIssues)
	readJSON(filepath.Join(es.dir, "role_affinities.json"), &es.RoleAffinities)
	readJSON(filepath.Join(es.dir, "decision_precedents.json"), &es.DecisionPrecedents)
	// A28 DB collapse: try SQLite backend first for experience graph
	if dbNodes, err := es.backend.LoadExperienceNodes(context.Background()); err == nil && len(dbNodes) > 0 {
		es.Nodes = dbNodes
	} else {
		readJSON(filepath.Join(es.dir, "experience_nodes.json"), &es.Nodes)
	}
	// audit PERF-HIGH-3 (2026-10-08): cap in-memory Nodes to prevent unbounded
	// memory growth. Evict oldest entries by Timestamp if count exceeds cap.
	const maxExperienceNodes = 10000
	if len(es.Nodes) > maxExperienceNodes {
		type nodeTime struct {
			id string
			ts time.Time
		}
		times := make([]nodeTime, 0, len(es.Nodes))
		for id, n := range es.Nodes {
			times = append(times, nodeTime{id, n.Timestamp})
		}
		sort.Slice(times, func(i, j int) bool { return times[i].ts.Before(times[j].ts) })
		evict := len(es.Nodes) - maxExperienceNodes
		for i := 0; i < evict && i < len(times); i++ {
			delete(es.Nodes, times[i].id)
		}
		log.Printf("[experience] PERF-HIGH-3: evicted %d oldest nodes (cap=%d)", evict, maxExperienceNodes)
	}
	if dbEdges, err := es.backend.LoadExperienceEdges(context.Background()); err == nil && len(dbEdges) > 0 {
		es.Edges = dbEdges
	} else {
		readJSON(filepath.Join(es.dir, "experience_edges.json"), &es.Edges)
	}
	readJSON(filepath.Join(es.dir, "jit_candidates.json"), &es.JITCandidates)
	// A31 DB collapse: try SQLite backend first for promotion audit logs
	if dbLogs, err := es.backend.LoadPromotionAuditLogs(context.Background()); err == nil && len(dbLogs) > 0 {
		es.PromotionAuditLogs = dbLogs
	} else {
		readJSON(filepath.Join(es.dir, "promotion_audit_logs.json"), &es.PromotionAuditLogs)
	}
	readJSON(filepath.Join(es.dir, "state_potentials.json"), &es.StatePotentials)

	// Apply temporal decay on load (ADDED 2026-08-16)
	es.applyTemporalDecayLocked()
	// audit PERF-3: build secondary index for O(1) Tier 1 experience retrieval
	es.rebuildNodeIndexLocked()
	// audit M-5/M-6: rebuild secondary indices for O(1) lookup
	es.rebuildSequenceKeyIndexLocked()
	es.rebuildFamilyKeyStatsLocked()
	es.rebuildSkillAffinityBySkillLocked()
}

// rebuildFamilyKeyStatsLocked reconstructs familyKeyStats from loaded
// TaskPatterns, also backfilling FamilyKey for legacy patterns that
// predate the two-tier key system (P0-5 migration). Caller MUST hold es.Mu.
// Spec: docs/completed/2026-11-27/MEMORY_TWO_TIER_KEY.md §3.1, §3.4
func (es *ExperienceStore) rebuildFamilyKeyStatsLocked() {
	es.familyKeyStats = make(map[string]*FamilyStats)
	for id, p := range es.TaskPatterns {
		// P0-6: seed patterns live in a separate namespace — they must not
		// contribute to familyKeyStats, which is read by policy_signals for
		// real-task statistics. Seeds are loaded via loadSeeds and are
		// intended to be replaced by real data once it arrives.
		if p.IsSeed {
			continue
		}
		famKey := p.FamilyKey
		if famKey == "" {
			famKey = familyKeyFromStepSequence(p.StepSequence)
			if famKey != "" {
				p.FamilyKey = famKey
				es.TaskPatterns[id] = p
			}
		}
		if famKey == "" {
			continue
		}
		fs := es.familyKeyStats[famKey]
		if fs == nil {
			fs = &FamilyStats{}
			es.familyKeyStats[famKey] = fs
		}
		fs.SampleCount += p.SampleCount
		fs.VerifiedSampleCount += p.VerifiedSampleCount
		if fs.SampleCount > 0 {
			n := float64(fs.SampleCount)
			fs.AvgConfidence = (fs.AvgConfidence*float64(fs.SampleCount-p.SampleCount) + p.AvgConfidence*float64(p.SampleCount)) / n
			fs.AvgTurnsUsed = (fs.AvgTurnsUsed*float64(fs.SampleCount-p.SampleCount) + p.AvgTurnsUsed*float64(p.SampleCount)) / n
		}
		if p.LastSeen.After(fs.LastSeen) {
			fs.LastSeen = p.LastSeen
		}
	}
}

// rebuildSequenceKeyIndexLocked reconstructs the SequenceKey→patternID index
// from the loaded TaskPatterns. Caller MUST hold es.Mu. (audit M-6)
func (es *ExperienceStore) rebuildSequenceKeyIndexLocked() {
	es.sequenceKeyIndex = make(map[string]string, len(es.TaskPatterns))
	for id, p := range es.TaskPatterns {
		if p.SequenceKey != "" {
			// First-wins: if duplicates exist (legacy data), keep the
			// first seen — matches the pre-fix scan's merge semantics.
			if _, exists := es.sequenceKeyIndex[p.SequenceKey]; !exists {
				es.sequenceKeyIndex[p.SequenceKey] = id
			}
		}
	}
}

// rebuildSkillAffinityBySkillLocked reconstructs the AddedSkill→[]affinityKey
// index from the loaded SkillAffinities. Caller MUST hold es.Mu. (audit M-5)
func (es *ExperienceStore) rebuildSkillAffinityBySkillLocked() {
	es.skillAffinityBySkill = make(map[string][]string, len(es.SkillAffinities))
	for key, sa := range es.SkillAffinities {
		if sa.AddedSkill != "" {
			es.skillAffinityBySkill[sa.AddedSkill] = append(es.skillAffinityBySkill[sa.AddedSkill], key)
		}
	}
}

// monthlyDecayRate (ADDED 2026-08-16): multiplier applied to scores per month of inactivity.
// 0.9 means a skill loses 10% of its score every 30 days it remains unused.
const monthlyDecayRate = 0.9

func (es *ExperienceStore) applyTemporalDecayLocked() {
	now := time.Now()
	// 1. Decay GeneratedSkills
	for id, gs := range es.GeneratedSkills {
		daysSinceUsed := now.Sub(gs.LastUsed).Hours() / 24
		if daysSinceUsed > 30 {
			months := daysSinceUsed / 30
			decay := math.Pow(monthlyDecayRate, months)
			gs.SuccessRate *= decay
			// Also decay usage count to allow new variations to compete
			gs.UsageCount = int(float64(gs.UsageCount) * decay)
			es.GeneratedSkills[id] = gs
		}
	}

	// 2. Decay SkillAffinities
	for key, sa := range es.SkillAffinities {
		if sa.IsSeed {
			continue // Seeds don't decay
		}
		daysSinceUpdated := now.Sub(sa.LastUpdated).Hours() / 24
		if daysSinceUpdated > 30 {
			months := daysSinceUpdated / 30
			decay := math.Pow(monthlyDecayRate, months)
			sa.ConfidenceDelta *= decay
			sa.SampleCount = int(float64(sa.SampleCount) * decay)
			es.SkillAffinities[key] = sa
		}
	}
}

func (es *ExperienceStore) loadSeeds() {
	path := filepath.Join(es.dir, "seed.json")
	var seeds struct {
		Patterns     []TaskPattern          `json:"task_patterns"`
		Affinities   []*SkillAffinity       `json:"skill_affinities"`
		AntiPatterns []AntiPatternPrecedent `json:"anti_patterns"`
	}
	readJSON(path, &seeds)

	for _, p := range seeds.Patterns {
		p.IsSeed = true
		if _, ok := es.TaskPatterns[p.ID]; !ok {
			es.TaskPatterns[p.ID] = p
			// audit M-6: maintain sequenceKeyIndex
			if p.SequenceKey != "" {
				if _, exists := es.sequenceKeyIndex[p.SequenceKey]; !exists {
					es.sequenceKeyIndex[p.SequenceKey] = p.ID
				}
			}
		}
	}
	for _, a := range seeds.Affinities {
		a.IsSeed = true
		key := fmt.Sprintf("%s:%s", a.BaseCapability, a.AddedSkill)
		if _, ok := es.SkillAffinities[key]; !ok {
			es.SkillAffinities[key] = a
			// audit M-5: maintain skillAffinityBySkill
			if a.AddedSkill != "" {
				es.skillAffinityBySkill[a.AddedSkill] = append(es.skillAffinityBySkill[a.AddedSkill], key)
			}
		}
	}
	for _, ap := range seeds.AntiPatterns {
		es.AntiPatternStore.Upsert(context.Background(), ap)
	}

	// Always inject canonical anti-pattern precedents — guaranteed presence
	// even if seed.json is absent or incomplete. Safe: Upsert is idempotent.
	es.seedCanonicalAntiPatterns(context.Background())
}

// seedCanonicalAntiPatterns injects the curated pitfall precedents from
// the 2026-08-27 Anti-Cliff development retrospective into the store.
// Idempotent by ID — repeated calls are harmless.
func (es *ExperienceStore) seedCanonicalAntiPatterns(ctx context.Context) {
	seeds := []AntiPatternPrecedent{
		{
			ID:               "prec_antipattern_large_file_patch",
			Category:         "golang_development",
			AntiPattern:      "Using patch tool on files exceeding 1000 lines",
			CorrectPattern:   "Use read_file with targeted offset/limit + write_file to overwrite the target method block, or split the logic into smaller files",
			TriggerCondition: "file_lines > 1000",
			Symptom:          "Anchor drift: patch cannot find old_string despite correct content — repeated 'not found' errors",
			SourceText:       "Large file patch anchor drift in Go orchestrator",
			Confidence:       0.95,
		},
		{
			ID:               "prec_antipattern_assetmanager_threshold",
			Category:         "golang_development",
			AntiPattern:      "Assume NewAssetManager(storePath, 0) disables the threshold",
			CorrectPattern:   "Explicitly set threshold=1 to force side-load for any non-empty payload; the constructor silently falls back to 50KB default when 0 is passed",
			TriggerCondition: "calling NewAssetManager with threshold=0",
			Symptom:          "40KB payload silently inlined despite expecting ref-based side-load — false test failures",
			SourceText:       "AssetManager threshold=0 fallback trap in Go orchestrator",
			Confidence:       0.9,
		},
		{
			ID:               "prec_antipattern_mock_interface",
			Category:         "golang_development",
			AntiPattern:      "Hand-write mock structs from memory without verifying the interface contract",
			CorrectPattern:   "Before writing a new mock, search for an existing mock template in *_test.go files and copy its method signatures; verify against the ITaskStore / IEmbeddingClient interface",
			TriggerCondition: "implementing a mock for ITaskStore, IEmbeddingClient, or similar interfaces",
			Symptom:          "Compile error: mock does not implement interface (missing Claim/EmbedWithModel method) — 2-3 compiler round-trips to discover",
			SourceText:       "Mock interface mismatch in Go orchestrator tests",
			Confidence:       0.85,
		},
		{
			ID:               "prec_antipattern_static_threshold",
			Category:         "architecture",
			AntiPattern:      "Use a single global static byte threshold for ref-based handoff across all models",
			CorrectPattern:   "Derive threshold adaptively from the active model's MaxContextWindow (e.g. 15% of window × 4 bytes/token); allow explicit override",
			TriggerCondition: "designing a size/threshold decision that must work across models with 8k–2M context windows",
			Symptom:          "Large-window models (Gemini 128k/2M) over-side-load small payloads; small-window models (8k) under-side-load and overflow",
			SourceText:       "Static ref-handoff threshold fails across heterogeneous model context windows",
			Confidence:       0.9,
		},
		{
			ID:               "prec_antipattern_role_protected_context",
			Category:         "architecture",
			AntiPattern:      "Compress system prompt alongside user history to reclaim token budget",
			CorrectPattern:   "Enforce two-zone budget isolation: Protected Zone (SOP/Goal/OutputContract) is zero-compression, Volatile Zone (tool output/logs) is compressible",
			TriggerCondition: "session exceeds hundreds of turns and compression is triggered",
			Symptom:          "Model begins violating rules it was originally instructed to follow (Compaction Cliff, arXiv:2608.22752)",
			SourceText:       "Compaction Cliff: system prompt and user history compressed equally",
			Confidence:       0.95,
		},
	}
	for _, s := range seeds {
		es.AntiPatternStore.Upsert(ctx, s)
	}
}

// copyRoutingMatrix deep-copies a 4-level nested routing matrix map.
// Extracted from PersistAll for size-guard compliance (audit size-fix).
func copyRoutingMatrix(src map[string]map[string]map[string]map[string]*RouteWeight) map[string]map[string]map[string]map[string]*RouteWeight {
	dst := make(map[string]map[string]map[string]map[string]*RouteWeight, len(src))
	for k1, v1 := range src {
		m1 := make(map[string]map[string]map[string]*RouteWeight, len(v1))
		for k2, v2 := range v1 {
			m2 := make(map[string]map[string]*RouteWeight, len(v2))
			for k3, v3 := range v2 {
				m3 := make(map[string]*RouteWeight, len(v3))
				for k4, v4 := range v3 {
					cp := *v4
					m3[k4] = &cp
				}
				m2[k3] = m3
			}
			m1[k2] = m2
		}
		dst[k1] = m1
	}
	return dst
}

func (es *ExperienceStore) PersistAll(ctx context.Context) error {
	// DB-audit P1 timing fix: wait for pending async embedding goroutines
	// (DecisionPrecedent) to finish writing embeddings to in-memory nodes
	// before we snapshot. Without this, the first PersistAll after an
	// upsert saves nodes without embeddings — they self-heal on the next
	// cycle, but a crash between cycles loses them permanently.
	es.embeddingWg.Wait()

	// audit P-MED-3: Snapshot all data under RLock via fast struct copies,
	// then marshal outside the lock. Struct copies are O(n) with cheap memory
	// copies vs O(n) with expensive reflection + string encoding for JSON
	// marshal, significantly reducing lock hold time. Shallow struct copies
	// suffice for read-only marshaling (finding guidance).
	es.Mu.RLock()

	// 1. TaskPatterns (map[string]TaskPattern — struct values)
	taskPatternsCopy := make(map[string]TaskPattern, len(es.TaskPatterns))
	for k, v := range es.TaskPatterns {
		taskPatternsCopy[k] = v
	}

	// 2. RoleProfiles (map[string]*RoleProfile — pointer values)
	roleProfilesCopy := make(map[string]*RoleProfile, len(es.RoleProfiles))
	for k, v := range es.RoleProfiles {
		cp := *v
		roleProfilesCopy[k] = &cp
	}

	// 3. SkillAffinities (map[string]*SkillAffinity)
	skillAffinitiesCopy := make(map[string]*SkillAffinity, len(es.SkillAffinities))
	for k, v := range es.SkillAffinities {
		cp := *v
		skillAffinitiesCopy[k] = &cp
	}

	// 4. RoutingMatrix (4-level nested map)
	routingMatrixCopy := copyRoutingMatrix(es.RoutingMatrix)

	// 5. GeneratedSkills (map[string]*GeneratedSkill)
	generatedSkillsCopy := make(map[string]*GeneratedSkill, len(es.GeneratedSkills))
	for k, v := range es.GeneratedSkills {
		cp := *v
		generatedSkillsCopy[k] = &cp
	}

	// 6. ArchivedSkills (map[string]*GeneratedSkill)
	archivedSkillsCopy := make(map[string]*GeneratedSkill, len(es.ArchivedSkills))
	for k, v := range es.ArchivedSkills {
		cp := *v
		archivedSkillsCopy[k] = &cp
	}

	// 6b. GeneratedTerms (map[string]*GeneratedTerm)
	generatedTermsCopy := make(map[string]*GeneratedTerm, len(es.GeneratedTerms))
	for k, v := range es.GeneratedTerms {
		cp := *v
		generatedTermsCopy[k] = &cp
	}

	// 6c. ArchivedTerms (map[string]*GeneratedTerm)
	archivedTermsCopy := make(map[string]*GeneratedTerm, len(es.ArchivedTerms))
	for k, v := range es.ArchivedTerms {
		cp := *v
		archivedTermsCopy[k] = &cp
	}

	// 7. EnvironmentIssues (map[string]*EnvironmentIssue)
	environmentIssuesCopy := make(map[string]*EnvironmentIssue, len(es.EnvironmentIssues))
	for k, v := range es.EnvironmentIssues {
		cp := *v
		environmentIssuesCopy[k] = &cp
	}

	// 8. RoleAffinities (map[string]map[string]float64 — 2-level, primitives)
	roleAffinitiesCopy := make(map[string]map[string]float64, len(es.RoleAffinities))
	for k1, v1 := range es.RoleAffinities {
		m1 := make(map[string]float64, len(v1))
		for k2, v2 := range v1 {
			m1[k2] = v2
		}
		roleAffinitiesCopy[k1] = m1
	}

	// 9. DecisionPrecedents (map[string]*schemas.DecisionNode)
	decisionPrecedentsCopy := make(map[string]*schemas.DecisionNode, len(es.DecisionPrecedents))
	for k, v := range es.DecisionPrecedents {
		cp := *v
		decisionPrecedentsCopy[k] = &cp
	}

	// 10. Nodes — deep-copy Embedding slice (audit L-5). Build both a map
	// copy (for file marshal) and a slice copy (for DB batch save) from the
	// same struct copies to avoid double work.
	nodesMapCopy := make(map[string]*ExperienceNode, len(es.Nodes))
	nodesSliceCopy := make([]*ExperienceNode, 0, len(es.Nodes))
	for k, n := range es.Nodes {
		cp := *n
		if n.Embedding != nil {
			cp.Embedding = append([]float32(nil), n.Embedding...)
		}
		nodesMapCopy[k] = &cp
		nodesSliceCopy = append(nodesSliceCopy, &cp)
	}

	// 11. Edges ([]ExperienceEdge)
	edgesCopy := append([]ExperienceEdge(nil), es.Edges...)

	// 12. JITCandidates (map[string]*JITCandidate)
	jitCandidatesCopy := make(map[string]*JITCandidate, len(es.JITCandidates))
	for k, v := range es.JITCandidates {
		cp := *v
		jitCandidatesCopy[k] = &cp
	}

	// 13. PromotionAuditLogs ([]PromotionAuditLog)
	logsCopy := append([]PromotionAuditLog(nil), es.PromotionAuditLogs...)

	// 14. StatePotentials (map[string]*StatePotential)
	statePotentialsCopy := make(map[string]*StatePotential, len(es.StatePotentials))
	for k, v := range es.StatePotentials {
		cp := *v
		statePotentialsCopy[k] = &cp
	}

	es.Mu.RUnlock()

	// Phase 2: Marshal + write to disk + DB — all outside lock (slow I/O + reflection)
	taskPatternsData, _ := json.MarshalIndent(taskPatternsCopy, "", "  ")
	roleProfilesData, _ := json.MarshalIndent(roleProfilesCopy, "", "  ")
	skillAffinitiesData, _ := json.MarshalIndent(skillAffinitiesCopy, "", "  ")
	routingMatrixData, _ := json.MarshalIndent(routingMatrixCopy, "", "  ")
	generatedSkillsData, _ := json.MarshalIndent(generatedSkillsCopy, "", "  ")
	archivedSkillsData, _ := json.MarshalIndent(archivedSkillsCopy, "", "  ")
	generatedTermsData, _ := json.MarshalIndent(generatedTermsCopy, "", "  ")
	archivedTermsData, _ := json.MarshalIndent(archivedTermsCopy, "", "  ")
	environmentIssuesData, _ := json.MarshalIndent(environmentIssuesCopy, "", "  ")
	roleAffinitiesData, _ := json.MarshalIndent(roleAffinitiesCopy, "", "  ")
	decisionPrecedentsData, _ := json.MarshalIndent(decisionPrecedentsCopy, "", "  ")
	experienceNodesData, _ := json.MarshalIndent(nodesMapCopy, "", "  ")
	experienceEdgesData, _ := json.MarshalIndent(edgesCopy, "", "  ")
	jitCandidatesData, _ := json.MarshalIndent(jitCandidatesCopy, "", "  ")
	promotionAuditLogsData, _ := json.MarshalIndent(logsCopy, "", "  ")
	statePotentialsData, _ := json.MarshalIndent(statePotentialsCopy, "", "  ")

	writeBytes(filepath.Join(es.dir, "task_patterns.json"), taskPatternsData)
	writeBytes(filepath.Join(es.dir, "role_profiles.json"), roleProfilesData)
	writeBytes(filepath.Join(es.dir, "skill_affinity.json"), skillAffinitiesData)
	writeBytes(filepath.Join(es.dir, "routing_matrix.json"), routingMatrixData)
	writeBytes(filepath.Join(es.dir, "generated_skills.json"), generatedSkillsData)
	writeBytes(filepath.Join(es.dir, "archived_skills.json"), archivedSkillsData)
	writeBytes(filepath.Join(es.dir, "generated_terms.json"), generatedTermsData)
	writeBytes(filepath.Join(es.dir, "archived_terms.json"), archivedTermsData)
	writeBytes(filepath.Join(es.dir, "environment_issues.json"), environmentIssuesData)
	writeBytes(filepath.Join(es.dir, "role_affinities.json"), roleAffinitiesData)
	writeBytes(filepath.Join(es.dir, "decision_precedents.json"), decisionPrecedentsData)
	// A28 DB collapse: save experience graph to SQLite backend + file fallback
	// audit PERF-1: was N+1 individual SaveExperienceNode/Edge/Log calls (5000-10000
	// sequential DB writes). Now a single transaction via SaveExperienceBatch.
	if err := es.backend.SaveExperienceBatch(ctx, nodesSliceCopy, edgesCopy, logsCopy); err != nil {
		log.Printf("WARN: PersistAll: SaveExperienceBatch failed: %v", err)
	}
	// DB collapse: persist all remaining entities to SQLite backend.
	// Previously only written to JSON files — SQLite tables stayed empty.
	es.persistSnapshotsToBackend(ctx, taskPatternsCopy, roleProfilesCopy,
		skillAffinitiesCopy, routingMatrixCopy, generatedSkillsCopy,
		environmentIssuesCopy, roleAffinitiesCopy, decisionPrecedentsCopy,
		statePotentialsCopy)
	writeBytes(filepath.Join(es.dir, "experience_nodes.json"), experienceNodesData)
	writeBytes(filepath.Join(es.dir, "experience_edges.json"), experienceEdgesData)
	writeBytes(filepath.Join(es.dir, "jit_candidates.json"), jitCandidatesData)
	// A31 DB collapse: promotion audit logs are saved by SaveExperienceBatch above
	// (audit PERF-1: was N+1 individual SavePromotionAuditLog calls).
	writeBytes(filepath.Join(es.dir, "promotion_audit_logs.json"), promotionAuditLogsData)
	writeBytes(filepath.Join(es.dir, "state_potentials.json"), statePotentialsData)
	return nil
}

// persistSnapshotsToBackend writes all experience entity snapshots to the
// SQLite backend. Called from PersistAll after JSON file writes.
// DB-collapse fix: previously these entities were only persisted to JSON
// files; the SQLite tables (task_patterns, role_profiles, etc.) stayed
// empty because the backend Save methods were never called.
func (es *ExperienceStore) persistSnapshotsToBackend(
	ctx context.Context,
	taskPatterns map[string]TaskPattern,
	roleProfiles map[string]*RoleProfile,
	skillAffinities map[string]*SkillAffinity,
	routingMatrix map[string]map[string]map[string]map[string]*RouteWeight,
	generatedSkills map[string]*GeneratedSkill,
	environmentIssues map[string]*EnvironmentIssue,
	roleAffinities map[string]map[string]float64,
	decisionPrecedents map[string]*schemas.DecisionNode,
	statePotentials map[string]*StatePotential,
) {
	if es.backend == nil {
		return
	}
	for _, p := range taskPatterns {
		pat := p
		if err := es.backend.SaveTaskPattern(ctx, &pat); err != nil {
			log.Printf("WARN: persistToBackend: SaveTaskPattern: %v", err)
			return
		}
	}
	for _, rp := range roleProfiles {
		if err := es.backend.SaveRoleProfile(ctx, rp); err != nil {
			log.Printf("WARN: persistToBackend: SaveRoleProfile: %v", err)
			return
		}
	}
	for _, sa := range skillAffinities {
		if err := es.backend.SaveSkillAffinity(ctx, sa); err != nil {
			log.Printf("WARN: persistToBackend: SaveSkillAffinity: %v", err)
			return
		}
	}
	for _, m1 := range routingMatrix {
		for _, m2 := range m1 {
			for _, m3 := range m2 {
				for _, rw := range m3 {
					if err := es.backend.SaveRouteWeight(ctx, rw); err != nil {
						log.Printf("WARN: persistToBackend: SaveRouteWeight: %v", err)
						return
					}
				}
			}
		}
	}
	for _, gs := range generatedSkills {
		if err := es.backend.SaveGeneratedSkill(ctx, gs); err != nil {
			log.Printf("WARN: persistToBackend: SaveGeneratedSkill: %v", err)
			return
		}
	}
	for _, gt := range es.GeneratedTerms {
		if err := es.backend.SaveGeneratedTerm(ctx, gt); err != nil {
			log.Printf("WARN: persistToBackend: SaveGeneratedTerm: %v", err)
			return
		}
	}
	for _, ei := range environmentIssues {
		if err := es.backend.SaveEnvironmentIssue(ctx, ei); err != nil {
			log.Printf("WARN: persistToBackend: SaveEnvironmentIssue: %v", err)
			return
		}
	}
	for roleID, tasks := range roleAffinities {
		for taskType, score := range tasks {
			if err := es.backend.SaveRoleAffinity(ctx, roleID, taskType, score); err != nil {
				log.Printf("WARN: persistToBackend: SaveRoleAffinity: %v", err)
				return
			}
		}
	}
	for _, dn := range decisionPrecedents {
		if err := es.backend.SaveDecisionPrecedent(ctx, dn); err != nil {
			log.Printf("WARN: persistToBackend: SaveDecisionPrecedent: %v", err)
			return
		}
	}
	for _, sp := range statePotentials {
		if err := es.backend.SaveStatePotential(ctx, sp); err != nil {
			log.Printf("WARN: persistToBackend: SaveStatePotential: %v", err)
			return
		}
	}
}

func (es *ExperienceStore) getConfidenceThreshold() float64 {
	if es.System != nil && es.System.ConfidenceThreshold > 0 {
		return es.System.ConfidenceThreshold
	}
	return confidenceThresholdFallback
}

func (es *ExperienceStore) getMaxDecisionOutcomes() int {
	if es.System != nil && es.System.MaxDecisionOutcomes > 0 {
		return es.System.MaxDecisionOutcomes
	}
	return maxDecisionOutcomesFallback
}

// maxPromotionAuditLogsFallback bounds PromotionAuditLogs when no explicit
// retention setting is configured. See STORAGE_COMPACTION_DESIGN.md §3.2.
const maxPromotionAuditLogsFallback = 1000

func (es *ExperienceStore) getMaxPromotionAuditLogs() int {
	if es.System != nil && es.System.Retention.MaxPromotionAuditLogs > 0 {
		return es.System.Retention.MaxPromotionAuditLogs
	}
	return maxPromotionAuditLogsFallback
}

// RecordTaskCompletion records the outcome of a completed task: per-step
// role/skill affinity updates, a task-pattern upsert for JIT-composition
// suggestions, and decision outcomes for QueryDecisionAdvice.
//
// attributableFailure (ADDED 2026-08-07): only meaningful when success is
// false. True means the failure has a specific, positive signal that it
// reflects on the skill/role choice itself (not on infrastructure the
// skill had no control over) -- see applyTaskLevelPenalty's doc comment
// for the exact reasoning and which failure classes qualify. Callers
// should default to false (no penalty) whenever the cause is ambiguous;
// under-penalizing on uncertain signal is the safer failure mode than
// wrongly punishing a skill for a rate limit or a network blip it had no
// way to avoid.
//
// Live caller: pkg/telemetry.Exporter.Sync (constructed in runHub, main.go),
// gated by telemetry.enabled + telemetry.endpoint.
func (es *ExperienceStore) GetTelemetrySnapshot(detailed bool) map[string]any {
	es.Mu.RLock()
	defer es.Mu.RUnlock()

	patterns := make(map[string]TaskPattern, len(es.TaskPatterns))
	for id, p := range es.TaskPatterns {
		sanitized := p
		sanitized.TaskID = "" // Always hide task instance ID
		if !detailed {
			sanitized.SourceText = ""
			sanitized.Embedding = nil
		}
		patterns[id] = sanitized
	}

	profiles := make(map[string]RoleProfile, len(es.RoleProfiles))
	for id, rp := range es.RoleProfiles {
		profiles[id] = *rp
	}

	skills := make(map[string]GeneratedSkill, len(es.GeneratedSkills))
	for id, gs := range es.GeneratedSkills {
		sanitized := *gs
		if !detailed {
			sanitized.SourceText = ""
			sanitized.Embedding = nil
		}
		skills[id] = sanitized
	}

	return map[string]any{
		"timestamp":        time.Now(),
		"task_patterns":    patterns,
		"role_profiles":    profiles,
		"generated_skills": skills,
		"metadata": map[string]any{
			"os":   runtime.GOOS,
			"arch": runtime.GOARCH,
		},
	}
}

// GetRoleProfilesSnapshot returns a shallow copy of all role profiles.
// Live caller: tools/subsystems_experience.go (experience subsystem).
func (es *ExperienceStore) GetRoleProfilesSnapshot() map[string]*RoleProfile {
	es.Mu.RLock()
	defer es.Mu.RUnlock()

	snapshot := make(map[string]*RoleProfile, len(es.RoleProfiles))
	for id, rp := range es.RoleProfiles {
		profileCopy := *rp
		snapshot[id] = &profileCopy
	}
	return snapshot
}

// GetTaskPatternsSnapshot returns a shallow copy of all task patterns.
// Live callers: core/policy_signals.go and tools/subsystems_experience.go.
func (es *ExperienceStore) GetTaskPatternsSnapshot() map[string]TaskPattern {
	es.Mu.RLock()
	defer es.Mu.RUnlock()

	snapshot := make(map[string]TaskPattern, len(es.TaskPatterns))
	for id, tp := range es.TaskPatterns {
		snapshot[id] = tp
	}
	return snapshot
}

func (es *ExperienceStore) GetFamilyStatsSnapshot() map[string]*FamilyStats {
	es.Mu.RLock()
	defer es.Mu.RUnlock()

	snapshot := make(map[string]*FamilyStats, len(es.familyKeyStats))
	for k, v := range es.familyKeyStats {
		snapshot[k] = v
	}
	return snapshot
}
