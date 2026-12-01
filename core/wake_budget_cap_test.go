package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

type fixedBudgetDecider struct{}

func (fixedBudgetDecider) Decide(PolicySignals, *SpawnRequest, *config.Role) PolicyDecision {
	return PolicyDecision{MaxTurns: 20}
}

// Regression (BUDGET_POOL_ISOLATION_DESIGN §6/P0): the parent chat ceiling must
// remain authoritative after adaptive policy and resume bonuses are applied.
func TestCalculateMaxTurns_AppliesParentWakeCapLast(t *testing.T) {
	role := &config.Role{}
	tests := []struct {
		name    string
		spawner *Spawner
		cap     int
		want    int
	}{
		{"policy plus bonus capped", &Spawner{signalCollector: &fixedSignalCollector{}, policyDecider: fixedBudgetDecider{}}, 7, 7},
		{"policy plus bonus uncapped", &Spawner{signalCollector: &fixedSignalCollector{}, policyDecider: fixedBudgetDecider{}}, 0, 25},
		{"smaller policy is not raised", &Spawner{signalCollector: &fixedSignalCollector{}, policyDecider: fixedBudgetDecider{}}, 30, 25},
		{"nil-safe fallback capped", &Spawner{registry: &config.Registry{System: config.SystemSettings{MaxToolTurns: 50}}}, 7, 7},
		{"nil-safe fallback uncapped", &Spawner{registry: &config.Registry{System: config.SystemSettings{MaxToolTurns: 50}}}, 0, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &SpawnRequest{Task: "work", TurnsBudgetBonus: 5, MaxTurnsCap: tt.cap}
			if got := tt.spawner.calculateMaxTurns(context.Background(), req, role); got != tt.want {
				t.Fatalf("calculateMaxTurns() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestWakeBudgetCap_InternalPropagatedAndTerminalOnly(t *testing.T) {
	original := schemas.StepInput{ID: "original", Task: "report", MaxTurnsCap: 17}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var external map[string]any
	if err := json.Unmarshal(encoded, &external); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"MaxTurnsCap", "max_turns_cap"} {
		if _, exists := external[key]; exists {
			t.Fatalf("API caller can forge the parent budget ceiling: %s", encoded)
		}
	}

	planned := []schemas.StepInput{
		{ID: "fetch", Task: "fetch"},
		{ID: "finish", Task: "finish", DependsOn: []string{"fetch"}},
	}
	inheritCallerSettings(planned, original)
	if planned[0].MaxTurnsCap != 0 {
		t.Fatal("intermediate planned step inherited the terminal budget ceiling")
	}
	if planned[1].MaxTurnsCap != 17 {
		t.Fatalf("terminal planned step lost budget ceiling: %d", planned[1].MaxTurnsCap)
	}

	s, _ := newAbortTestEngine(t)
	defer s.Stop()
	taskID, err := s.Submit([]schemas.StepInput{
		{ID: "fetch", Task: "fetch"},
		{ID: "finish", Task: "finish", DependsOn: []string{"fetch"}, MaxTurnsCap: 17},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	graph := s.GetTaskGraph(taskID)
	if graph == nil {
		t.Fatal("submitted graph was not retained")
	}
	caps := []int{graph.Steps["fetch"].MaxTurnsCap, graph.Steps["finish"].MaxTurnsCap}
	if !reflect.DeepEqual(caps, []int{0, 17}) {
		t.Fatalf("graph step caps = %v, want [0 17]", caps)
	}
}

type wakePressureProvider struct {
	*ctx51Stub
	mu    sync.Mutex
	calls int
}

func (p *wakePressureProvider) StreamComplete(_ context.Context, _ schemas.CompleteRequest, _ func(string) error) (*schemas.ProviderResponse, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	return &schemas.ProviderResponse{ToolCalls: []schemas.ToolCall{{
		Name: "read_file", CallID: fmt.Sprintf("pressure-%d", n),
		Arguments: map[string]any{"path": fmt.Sprintf("missing-%d.txt", n)},
	}}}, nil
}

func (p *wakePressureProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F2: the chat wake
// reserve must reach the real child spawn loop, not merely survive in graph
// metadata. A tool-calling stub keeps the child busy until MaxTurnsCap stops it.
type sharedQuotaProxy struct {
	mu       sync.Mutex
	arrived  int
	rejected int
	release  chan struct{}
}

func (p *sharedQuotaProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.arrived++
	arrived := p.arrived
	if arrived == 2 {
		p.rejected++
	}
	p.mu.Unlock()

	if arrived == 1 {
		<-p.release
	} else if arrived == 2 {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"shared quota exhausted"}}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
}

// Regression boundary for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F2:
// per-parent turn reserves are not reservations in an external shared quota.
func TestWakeBudgetCap_SharedProxyQuotaIsNotReservedByTurnCaps(t *testing.T) {
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)
	proxy := &sharedQuotaProxy{release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(proxy.release) }) }
	t.Cleanup(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(w, r)
		proxy.mu.Lock()
		ready := proxy.arrived >= 4
		proxy.mu.Unlock()
		if ready {
			release()
		}
	}))
	defer srv.Close()

	reg := &config.Registry{
		DefaultProvider: "shared_quota",
		Providers: map[string]*config.ProviderConfig{
			"shared_quota": {Provider: "quota-client", Protocol: "openai", Model: "mock", BaseURL: srv.URL, APIKeyEnv: "WAKE_QUOTA_TEST_KEY"},
		},
		Roles: map[string]*config.Role{
			"worker": {ID: "worker", Provider: "shared_quota", CoreTools: []string{"read_file"}},
		},
		System: config.SystemSettings{ConfidenceThreshold: 0.7},
	}
	hub := NewContextHub(reg, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		logger := mustNewLogger(t, mkdirTemp(t), &reg.System)
		t.Cleanup(logger.Close)
		ts := store.NewTaskStore(&mockBackend{data: make(map[string][]byte)})
		s := NewSpawner(reg, ts, nil, logger, nil, mkdirTemp(t))
		go func() {
			<-start
			_, err := s.doSpawn(ctx, &SpawnRequest{
				TaskID: fmt.Sprintf("quota-task-%d", i), StepID: "s1", RoleID: "worker",
				Task: "finish", Hub: hub, MaxTurnsCap: 6,
			})
			results <- err
		}()
	}
	close(start)
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("spawn failed after quota recovered: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for quota recovery")
		}
	}
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	if proxy.rejected != 1 {
		t.Fatalf("external quota rejections = %d, want 1 despite two caps of 6", proxy.rejected)
	}
	if proxy.arrived < 3 {
		t.Fatalf("proxy requests = %d, want at least 2 initial plus 1 retry", proxy.arrived)
	}
	t.Logf("shared proxy admitted completion traffic but rejected %d of 2 initial requests; total requests=%d", proxy.rejected, proxy.arrived)
}

func TestWakeBudgetCap_ChildProviderStopsAtInheritedCeiling(t *testing.T) {
	for _, cap := range []int{1, 3, 6} {
		t.Run(fmt.Sprintf("cap_%d", cap), func(t *testing.T) {
			name := fmt.Sprintf("wake-pressure-%d", cap)
			pool := fmt.Sprintf("wake-pressure-pool-%d", cap)
			reg := &config.Registry{
				DefaultProvider: "pressure",
				Providers: map[string]*config.ProviderConfig{
					"pressure": {Provider: name, Model: "mock", PoolID: pool, APIKeyEnv: "WAKE_PRESSURE_TEST_KEY"},
				},
				Roles: map[string]*config.Role{
					"worker": {ID: "worker", Provider: "pressure", CoreTools: []string{"read_file"}},
				},
				System: config.SystemSettings{ConfidenceThreshold: 0.7},
			}
			logger := mustNewLogger(t, mkdirTemp(t), &reg.System)
			t.Cleanup(logger.Close)
			ts := store.NewTaskStore(&mockBackend{data: make(map[string][]byte)})
			s := NewSpawner(reg, ts, nil, logger, nil, mkdirTemp(t))
			hub := NewContextHub(reg, nil, nil)
			pc := hub.GetProviderConfig("pressure")
			if pc == nil {
				t.Fatal("provider config did not resolve")
			}
			stub := &wakePressureProvider{ctx51Stub: &ctx51Stub{name: name}}
			key := fmt.Sprintf("%s::%s::%s::%s", pc.Provider, pc.BaseURL, pc.APIKeyEnv, pc.APIKey)
			providers.GlobalRouter.Register(key, pc, stub)
			t.Cleanup(func() { providers.GlobalRouter.Deregister(key) })

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := s.doSpawn(ctx, &SpawnRequest{
				TaskID: "task-pressure-" + fmt.Sprint(cap), StepID: "s1", RoleID: "worker",
				Task: "keep reading", Hub: hub, MaxTurnsCap: cap,
			})
			if err == nil {
				t.Fatal("tool-only child unexpectedly completed before its turn ceiling")
			}
			if got := stub.callCount(); got != cap {
				t.Fatalf("child provider calls = %d, want inherited ceiling %d (err=%v)", got, cap, err)
			}
		})
	}
}
