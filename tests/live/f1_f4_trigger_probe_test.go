//go:build live

package live

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/api"
	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/store"
	"github.com/daybeam/vortex/tools"
)

func buildChatHandler(t *testing.T) (*api.ChatHandler, *core.DirectedEngine, *config.Registry) {
	t.Helper()

	cfgPath := configPath
	if p := os.Getenv("XFYUN_CONFIG"); p != "" {
		cfgPath = p
	}

	reg, err := config.NewRegistry(cfgPath)
	if err != nil {
		t.Fatalf("NewRegistry(%s): %v", cfgPath, err)
	}

	if p := reg.Providers[reg.DefaultProvider]; p != nil {
		checkEndpointReachable(t, p.BaseURL)
	}

	tmpDir := t.TempDir()
	logDir := filepath.Join(tmpDir, "logs")
	outDir := filepath.Join(tmpDir, "outputs")

	logger, err := obs.NewLogger(logDir, &reg.System)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	backend := store.NewFileTaskBackend(filepath.Join(tmpDir, "tasks"))
	ts := store.NewTaskStore(backend)

	expDir := filepath.Join(tmpDir, "experience")
	expStore, err := store.NewExperienceStore(expDir, ts, &reg.System, nil, nil)
	if err != nil {
		t.Fatalf("NewExperienceStore: %v", err)
	}

	jitDir := filepath.Join(tmpDir, "jit")
	jitMgr := jit.NewJITManager(reg, jitDir)

	engine := core.NewDirectedEngine(reg, ts, expStore, jitMgr, logger, nil, outDir, outDir, nil)
	costTracker, err := core.NewCostTracker(filepath.Join(tmpDir, "cost.db"))
	if err != nil {
		t.Fatalf("NewCostTracker: %v", err)
	}
	engine.SetCostTracker(costTracker)

	app := &tools.App{
		Registry:    reg,
		Scheduler:   engine,
		Logger:      logger,
		RootDir:     tmpDir,
		TaskStore:   ts,
		ExpStore:    expStore,
		JIT:         jitMgr,
		CostTracker: costTracker,
	}

	handler := api.NewChatHandler(app)

	t.Cleanup(func() {
		engine.Stop()
		costTracker.Close()
	})

	return handler, engine, reg
}

func waitForChatEvents(t *testing.T, handler *api.ChatHandler, sessionID string, timeout time.Duration) []chat.ChatEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastSeq int64

	for time.Now().Before(deadline) {
		session := handler.Store.Get(sessionID)
		if session == nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}

		events := session.EventsAfter(lastSeq)
		for _, ev := range events {
			if ev.Type == "done" || ev.Type == "error" {
				return session.EventsAfter(0)
			}
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
			}
		}

		time.Sleep(500 * time.Millisecond)
	}

	session := handler.Store.Get(sessionID)
	if session != nil {
		return session.EventsAfter(0)
	}
	t.Fatalf("chat turn did not complete within %v", timeout)
	return nil
}

func hasToolCall(events []chat.ChatEvent, toolName string) bool {
	for _, ev := range events {
		if ev.Type == "tool_call" && ev.Data == toolName {
			return true
		}
		if ev.Meta != nil {
			if name, ok := ev.Meta["name"].(string); ok && name == toolName {
				return true
			}
		}
	}
	return false
}

func TestLiveXFyun_F1F4_DelegationProbe(t *testing.T) {
	t.Setenv("VORTEX_DELEG_ETA", "on")
	t.Setenv("VORTEX_DELEG_WATCHDOG", "on")
	t.Setenv("VORTEX_POST_DELEG_LOCKOUT", "soft")
	t.Setenv("VORTEX_POST_DELEG_POLL", "wake")

	handler, _, _ := buildChatHandler(t)

	sessionID := "test-f1-f4-probe"
	req := api.ChatRequest{
		SessionID: sessionID,
		MessageID: "msg-1",
		Content: "I need you to analyze data across multiple files. " +
			"Please read data from three different CSV files (sales_q1.csv, sales_q2.csv, sales_q3.csv), " +
			"cross-reference the results, identify trends, and produce a summary report. " +
			"This is a complex multi-step task that spans several files and requires careful analysis.",
		RoleID: "worker",
	}

	resp := handler.ProcessMessage(context.Background(), req)
	if resp.Error != "" {
		t.Fatalf("ProcessMessage error: %s", resp.Error)
	}

	events := waitForChatEvents(t, handler, sessionID, 120*time.Second)

	delegated := hasToolCall(events, "delegate_to_orchestrator")
	t.Logf("delegate_to_orchestrator called: %v", delegated)
	t.Logf("total events: %d", len(events))

	for _, ev := range events {
		t.Logf("  event: seq=%d type=%s data=%s meta=%v", ev.Seq, ev.Type, ev.Data, ev.Meta)
	}

	if delegated {
		t.Logf("F1/F4 L1 probe: model naturally called delegate_to_orchestrator")
	} else {
		t.Logf("F1/F4 L1 probe: model did NOT call delegate_to_orchestrator; " +
			"this is a valid finding — 4B model may not delegate naturally")
	}
}
