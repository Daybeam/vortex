package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// MockHybridProvider implements providers.Provider (interfaces.Provider) for testing
type MockHybridProvider struct {
	response   string
	lastSystem string
	lastUser   string
}

func (m *MockHybridProvider) Name() string { return "mock-hybrid" }
func (m *MockHybridProvider) CountTokens(ctx context.Context, text string) (int, error) {
	return len(text) / 4, nil
}
func (m *MockHybridProvider) Complete(ctx context.Context, req schemas.CompleteRequest) (*schemas.ProviderResponse, error) {
	m.lastSystem = req.System
	m.lastUser = req.User
	return &schemas.ProviderResponse{Text: m.response}, nil
}
func (m *MockHybridProvider) StreamComplete(ctx context.Context, req schemas.CompleteRequest, onChunk func(string) error) (*schemas.ProviderResponse, error) {
	m.lastSystem = req.System
	m.lastUser = req.User
	if onChunk != nil {
		_ = onChunk(m.response)
	}
	return &schemas.ProviderResponse{Text: m.response}, nil
}
func (m *MockHybridProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3}, nil
}

func TestReflectionEngine_ScanForHybridMerge(t *testing.T) {
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)
	tmpDir := t.TempDir()
	logDir := t.TempDir()

	// 1. Setup Registry and Provider
	providerCfg := &config.ProviderConfig{
		Provider: "mock-hybrid",
	}

	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"default": providerCfg,
		},
		DefaultProvider: "default",
		Roles:           make(map[string]*config.Role),
		Skills:          make(map[string]*config.Skill),
		DynamicMCPs:     make(map[string]*config.MCPDef),
	}

	mock := &MockHybridProvider{
		response: "```lua\n-- unified expert skill\nfunction expert() end\n```\n```json\n{\"name\": \"expert\", \"description\": \"unified expert skill\", \"params\": []}\n```",
	}

	// Inject into GlobalRouter and Cache
	providers.GlobalRouter.Register("default", providerCfg, mock)
	t.Cleanup(func() { providers.GlobalRouter.Deregister("default") })

	logger := mustNewLogger(t, logDir, nil)
	jit := jit.NewJITManager(reg, tmpDir)

	// Experience store
	es := mustNewExperienceStore(t, tmpDir, nil, nil, nil, nil)
	re := NewReflectionEngine(es, nil, reg, jit, logger)

	// 2. Prepare two verified variants
	id1, _ := jit.RegisterTool("-- variant 1", "lua", 1*time.Hour, true)
	id2, _ := jit.RegisterTool("-- variant 2", "lua", 1*time.Hour, true)

	es.AddGeneratedSkill(context.Background(), &store.GeneratedSkill{
		ID: id1, Capability: "merge-test", SuccessRate: 1.0, IsVerified: true, UsageCount: 5,
	})
	es.AddGeneratedSkill(context.Background(), &store.GeneratedSkill{
		ID: id2, Capability: "merge-test", SuccessRate: 1.0, IsVerified: true, UsageCount: 5,
	})

	// 3. Trigger Merge
	re.ScanForHybridMerge(context.Background())

	// 4. Verify result
	snapshot := es.GetGeneratedSkillsSnapshot()
	found := false
	for _, gs := range snapshot {
		if strings.Contains(gs.Description, "Unified Expert Skill") && gs.Capability == "merge-test" && gs.IsVerified {
			found = true
			src, _ := jit.GetSource(gs.ID)
			if !strings.Contains(src, "function expert()") {
				t.Errorf("expected expert code, got %q", src)
			}
			if gs.Signature == "" {
				t.Error("expected non-empty signature for merged skill")
			}
			break
		}
	}
	if !found {
		t.Error("Expert skill not found or not verified after hybrid merge")
	}
}

func TestReflectionEngine_CrystallizeStepToSkill_Additive(t *testing.T) {
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)
	tmpDir := t.TempDir()
	logDir := t.TempDir()

	providerCfg := &config.ProviderConfig{
		Provider: "mock-hybrid",
	}
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"default": providerCfg,
		},
		DefaultProvider: "default",
		Roles:           make(map[string]*config.Role),
		Skills:          make(map[string]*config.Skill),
		DynamicMCPs:     make(map[string]*config.MCPDef),
	}

	mock := &MockHybridProvider{
		response: "```lua\n-- additive extension\n```\n```json\n{\"name\": \"addon\", \"description\": \"additive extension\", \"params\": [{\"name\": \"task\", \"type\": \"string\", \"desc\": \"task variant\"}]}\n```",
	}
	providers.GlobalRouter.Register("default", providerCfg, mock)
	t.Cleanup(func() { providers.GlobalRouter.Deregister("default") })

	logger := mustNewLogger(t, logDir, nil)
	jit := jit.NewJITManager(reg, tmpDir)
	es := mustNewExperienceStore(t, tmpDir, nil, nil, nil, nil)

	// Mock TaskStore
	ts := &mockSignalTaskStore{}
	re := NewReflectionEngine(es, ts, reg, jit, logger)

	// 1. Create a baseline skill
	baselineID, _ := jit.RegisterTool("-- baseline", "lua", 1*time.Hour, true)
	es.AddGeneratedSkill(context.Background(), &store.GeneratedSkill{
		ID: baselineID, Capability: "addon-test", SuccessRate: 1.0, IsVerified: true,
	})

	// 2. Simulate a new successful task step for the same capability
	rec := store.StepRecord{
		StepID:     "s1",
		RoleID:     "r1",
		Capability: "addon-test",
		Status:     "OK",
		Confidence: 0.95,
		Task:       "new task variant",
		Trace: []store.ToolInteraction{
			{ToolName: "shell", Arguments: map[string]any{"c": "cmd"}},
		},
	}

	// 3. Crystallize
	re.CrystallizeStepToSkill(context.Background(), rec)

	// 4. Verification
	found := false
	for _, gs := range es.GetGeneratedSkillsSnapshot() {
		if gs.Description == "new task variant" && gs.Capability == "addon-test" {
			found = true
			if gs.Signature == "" {
				t.Error("expected non-empty signature for crystallized skill")
			}
			if !strings.Contains(gs.Signature, "addon") {
				t.Errorf("expected signature to contain 'addon', got %q", gs.Signature)
			}
			break
		}
	}
	if !found {
		t.Error("Skill from additive crystallization not found")
	}
}

func TestExtractCodeBlock(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		lang  string
		want  string
	}{
		{
			name: "lua block",
			text: "```lua\nprint('hello')\n```\n```json\n{\"a\":1}\n```",
			lang: "lua",
			want: "print('hello')",
		},
		{
			name: "json block",
			text: "```lua\nprint('hello')\n```\n```json\n{\"a\":1}\n```",
			lang: "json",
			want: "{\"a\":1}",
		},
		{
			name: "missing block",
			text: "```lua\nprint('hello')\n```",
			lang: "json",
			want: "",
		},
		{
			name: "old format single fence",
			text: "```lua\nprint('hello')\n```",
			lang: "lua",
			want: "print('hello')",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractCodeBlock(tt.text, tt.lang)
			if got != tt.want {
				t.Errorf("extractCodeBlock(%q, %q) = %q, want %q", tt.text, tt.lang, got, tt.want)
			}
		})
	}
}
