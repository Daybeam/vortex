package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

type mockBackend struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *mockBackend) Save(ctx context.Context, taskID, stepID string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[taskID+":"+stepID] = data
	return nil
}
func (m *mockBackend) Load(ctx context.Context, taskID, stepID string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.data[taskID+":"+stepID]
	if !ok {
		return nil, os.ErrNotExist
	}
	return d, nil
}
func (m *mockBackend) Delete(ctx context.Context, taskID string) (int, error) { return 0, nil }
func (m *mockBackend) Claim(ctx context.Context, taskID, stepID string) (bool, error) {
	return true, nil
}

func TestSpawner_MultimodalFallbackDetection(t *testing.T) {
	// 1. Setup Registry
	//
	// base_url points at a closed local port on purpose. Without it the factory
	// builds a normal OpenAI provider against the default api.openai.com and the
	// test makes a real network call -- the comment at the bottom says "we expect
	// providers.Get to fail", but it does not fail, so the only thing that ever
	// stopped the call was the network refusing it. When the network blackholes
	// instead (observed: TLS handshake stuck for the full -timeout, whole core
	// package reported FAIL after 300 s), this test hangs the gate. Nothing here
	// is about OpenAI: it asserts that a vision request on a text-only role is
	// planned as a fallback, and a refused connection gets us there in ms.
	deadEndpoint := "http://127.0.0.1:1/v1"
	reg := &config.Registry{
		DefaultProvider: "main_model",
		Providers: map[string]*config.ProviderConfig{
			"text_only": {
				Provider:  "openai",
				Model:     "gpt-3.5-turbo",
				APIKeyEnv: "OPENAI_API_KEY",
				BaseURL:   deadEndpoint,
				PoolID:    "text_only",
			},
			"main_model": {
				Provider:  "openai",
				Model:     "gpt-4o",
				APIKeyEnv: "OPENAI_API_KEY",
				BaseURL:   deadEndpoint,
				PoolID:    "main_model",
			},
		},
		Roles: map[string]*config.Role{
			"vision_user": {
				ID:       "vision_user",
				Provider: "text_only",
			},
		},
		System: config.SystemSettings{
			ConfidenceThreshold: 0.7,
		},
	}

	// 2. Setup TaskStore with an attachment
	backend := &mockBackend{data: make(map[string][]byte)}
	ts := store.NewTaskStore(backend)

	taskID := "task1"
	stepID := "step1"

	// Mock CURRENT step with attachment (naive implementation current behavior)
	ts.Set(context.Background(), taskID, stepID, &store.StepResult{
		Attachments: []schemas.Attachment{
			{Path: "test.jpg", MimeType: "image/jpeg", Label: "test"},
		},
	})

	// 3. Setup Logger to capture events
	logDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})

	// 4. Setup Spawner using NewSpawner
	loader := &ResourceLoader{}
	s := NewSpawner(reg, ts, nil, logger, loader, "outputs")

	// 5. Trigger doSpawn (it will fail on provider call, but we check logs before that)
	ctx := context.Background()
	hub := NewContextHub(reg, nil, nil)

	req := &SpawnRequest{
		TaskID: taskID,
		StepID: stepID,
		RoleID: "vision_user",
		Task:   "What is in this image?",
		Hub:    hub,
	}

	// We expect this to fail eventually because providers.Get will fail,
	// but we want to see if it planned the fallback.
	_, _ = s.doSpawn(ctx, req)

	// Flush logs
	logger.Close()

	// 6. Check logs
	date := time.Now().UTC().Format("2006-01-02")
	logFile := filepath.Join(logDir, date, taskID+".jsonl")
	content, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("failed to read log file %s: %v", logFile, err)
	}
	logStr := string(content)

	if !strings.Contains(logStr, "EventMultimodalFallbackPlanned") {
		t.Errorf("expected EventMultimodalFallbackPlanned in logs, but not found. Logs: %s", logStr)
	}
	if !strings.Contains(logStr, "gpt-4o") {
		t.Errorf("expected gpt-4o (main model) to be mentioned in logs as fallback. Logs: %s", logStr)
	}
}
