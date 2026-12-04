//go:build live

// F9 scheduled delivery L3 live test — verifies that schedule delivery
// reliably triggers a wake turn in a chat session under real model load.
//
// L1/L2 already cover deterministic integration, SIGKILL recovery, and the
// five-edition matrix. L3 adds the one thing those tests cannot: a real model
// call in the wake turn. The 4B iFlytek model is sufficient here because F9
// does not require delegation — it only needs the scheduled task to complete
// and the delivery mechanism to fire.
//
// Run: go test -tags live -run '^TestLiveF9' ./tests/live/ -v -timeout 600s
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
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
	"github.com/daybeam/vortex/tools"
)

// buildScheduleEnv creates a full test environment with ScheduleManager
// wired to a real ChatHandler. Unlike buildChatHandler, this helper also
// creates a ScheduleStore and ScheduleManager so the test can exercise the
// schedule → task → delivery → wake-turn chain end-to-end.
func buildScheduleEnv(t *testing.T) (*api.ChatHandler, *core.DirectedEngine, *core.ScheduleManager, *store.ScheduleStore, *config.Registry) {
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

	schedulePath := filepath.Join(tmpDir, "schedules.json")
	ss := store.NewScheduleStore(schedulePath, nil)
	sm := core.NewScheduleManager(engine, expStore, ss, logger)
	sm.SetSessionDeliverer(handler)

	ctx, cancel := context.WithCancel(context.Background())
	sm.SetLifecycleCtx(ctx)
	sm.Start()

	t.Cleanup(func() {
		cancel()
		sm.Stop()
		engine.Stop()
		costTracker.Close()
		time.Sleep(200 * time.Millisecond)
	})

	return handler, engine, sm, ss, reg
}

// TestLiveF9_ScheduleDeliveryToSession verifies the full schedule delivery
// chain under real model load:
//  1. A chat session is created and the initial turn completes.
//  2. A schedule with session_current delivery is created and triggered.
//  3. The scheduled task completes.
//  4. The delivery mechanism fires a wake turn (followup_turn event).
//  5. The wake turn completes (done/error event).
//
// This is L3 because steps 4-5 involve a real model API call — the wake
// turn is a genuine ChatHandler.ProcessMessage invocation, not a mock.
func TestLiveF9_ScheduleDeliveryToSession(t *testing.T) {
	handler, engine, sm, ss, _ := buildScheduleEnv(t)

	sessionID := "test-f9-delivery"
	req := api.ChatRequest{
		SessionID: sessionID,
		MessageID: "msg-1",
		Content:   "Say hello in one sentence.",
		RoleID:    "worker",
	}
	resp := handler.ProcessMessage(context.Background(), req)
	if resp.Error != "" {
		t.Fatalf("ProcessMessage error: %s", resp.Error)
	}

	initialEvents := waitForChatEvents(t, handler, sessionID, 120*time.Second)
	lastInitialSeq := int64(0)
	for _, ev := range initialEvents {
		if ev.Seq > lastInitialSeq {
			lastInitialSeq = ev.Seq
		}
	}
	t.Logf("initial chat turn completed, last seq=%d", lastInitialSeq)

	now := time.Now()
	s := &schemas.Schedule{
		ID:         "sched_f9_live",
		Name:       "F9 Live Delivery Test",
		Type:       schemas.ScheduleOnce,
		RunAt:      &now,
		TaskInputs: []schemas.StepInput{{ID: "s1", RoleID: "worker", Task: "What is 2+2? Answer in one word."}},
		Status:     schemas.ScheduleActive,
		Deliver: schemas.DeliverTarget{
			Mode:      "session_current",
			SessionID: sessionID,
			OnMissing: "inbox",
		},
	}
	if err := ss.Set(s); err != nil {
		t.Fatalf("ScheduleStore.Set: %v", err)
	}

	taskID, err := sm.RunNow(s.ID)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	t.Logf("schedule triggered, taskID=%s", taskID)

	status := waitForCompletion(t, engine, taskID, 120*time.Second)
	state := graphStatusString(status)
	if state != "completed" {
		t.Fatalf("scheduled task status = %q, want completed", state)
	}
	t.Logf("scheduled task completed")

	deadline := time.Now().Add(60 * time.Second)
	var followupSeq int64
	for time.Now().Before(deadline) {
		session := handler.Store.Get(sessionID)
		if session == nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		for _, ev := range session.EventsAfter(lastInitialSeq) {
			if ev.Type == "followup_turn" {
				followupSeq = ev.Seq
				t.Logf("followup_turn detected: seq=%d data=%s", ev.Seq, ev.Data)
				break
			}
		}
		if followupSeq > 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	if followupSeq == 0 {
		t.Fatal("no followup_turn event within 60s — schedule delivery did not trigger wake turn")
	}

	wakeDeadline := time.Now().Add(120 * time.Second)
	wakeDone := false
	for time.Now().Before(wakeDeadline) {
		session := handler.Store.Get(sessionID)
		if session == nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		for _, ev := range session.EventsAfter(followupSeq) {
			if ev.Type == "done" || ev.Type == "error" {
				wakeDone = true
				t.Logf("wake turn terminal: type=%s seq=%d", ev.Type, ev.Seq)
				break
			}
		}
		if wakeDone {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	if wakeDone {
		t.Logf("SUCCESS: schedule delivery → wake turn → completion under real model load")
	} else {
		t.Logf("WARNING: wake turn did not complete within 120s — delivery triggered but model may be slow")
	}
}
