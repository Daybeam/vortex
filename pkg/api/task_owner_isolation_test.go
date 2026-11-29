package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/tools"
)

func taskAccessContext(owner, tier string) context.Context {
	ctx := context.WithValue(context.Background(), tools.AuthOwnerKey, owner)
	return context.WithValue(ctx, tools.AuthTierKey, tier)
}

func newTaskAccessHandler(t *testing.T) *APIHandler {
	t.Helper()
	reg, err := config.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "task-access-*")
	if err != nil {
		t.Fatal(err)
	}
	logger, err := obs.NewLogger(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := core.NewDirectedEngine(reg, nil, nil, nil, logger, nil, dir, dir, nil)
	t.Cleanup(func() {
		engine.Stop()
		logger.Close()
		_ = os.RemoveAll(dir)
	})
	return &APIHandler{App: &tools.App{Scheduler: engine, OwnerIsolation: true}}
}

func registerTaskAccessGraph(t *testing.T, h *APIHandler, taskID, owner string) {
	t.Helper()
	h.App.Scheduler.RegisterGraphForTest(&schemas.TaskGraph{
		TaskID:  taskID,
		OwnerID: owner,
		Status:  schemas.GraphRunning,
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", Status: schemas.StepBlocked},
		},
	})
}

// Regression for the F9 dual-owner E2E: every task-scoped HTTP surface must
// enforce the same owner guard as the MCP tools.
func TestTaskHTTPOwnerIsolation_CrossOwnerDenied(t *testing.T) {
	h := newTaskAccessHandler(t)
	registerTaskAccessGraph(t, h, "alice-task", "alice")

	tests := []struct {
		name    string
		method  string
		path    string
		body    string
		handler http.HandlerFunc
	}{
		{"status", http.MethodGet, "/api/tasks/alice-task/status?view=full", "", h.TaskStatusHandler},
		{"cancel", http.MethodPost, "/api/tasks/cancel", `{"task_id":"alice-task"}`, h.TaskCancelHandler},
		{"resume", http.MethodPost, "/api/tasks/resume", `{"task_id":"alice-task"}`, h.TaskResumeHandler},
		{"suspend", http.MethodPost, "/api/tasks/suspend", `{"task_id":"alice-task"}`, h.TaskSuspendHandler},
		{"decision", http.MethodPost, "/api/tasks/alice-task/decision", `{"decision_id":"d1","choice":"skip"}`, h.TaskDecisionHandler},
		{"public decision", http.MethodPost, "/api/tasks/alice-task/decision", `{"decision_id":"d1","choice":"approve"}`, h.PublicTaskDecisionHandler},
		{"step result", http.MethodGet, "/api/tasks/alice-task/steps/s1/result", "", h.StepResultHandler},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(taskAccessContext("bob", tools.TierPublic))
			rr := httptest.NewRecorder()
			tc.handler(rr, req)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("cross-owner %s = %d, want 404: %s", tc.name, rr.Code, rr.Body.String())
			}
		})
	}
}

func TestTaskHTTPOwnerIsolation_StatusAndListPositiveControls(t *testing.T) {
	h := newTaskAccessHandler(t)
	registerTaskAccessGraph(t, h, "alice-task", "alice")
	registerTaskAccessGraph(t, h, "bob-task", "bob")

	for _, tc := range []struct {
		owner string
		tier  string
		task  string
		want  int
	}{
		{"alice", tools.TierPublic, "alice-task", http.StatusOK},
		{"admin", tools.TierAdmin, "alice-task", http.StatusOK},
		{"bob", tools.TierPublic, "alice-task", http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks/"+tc.task+"/status", nil).WithContext(taskAccessContext(tc.owner, tc.tier))
		rr := httptest.NewRecorder()
		h.TaskStatusHandler(rr, req)
		if rr.Code != tc.want {
			t.Fatalf("status owner=%s tier=%s = %d, want %d: %s", tc.owner, tc.tier, rr.Code, tc.want, rr.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil).WithContext(taskAccessContext("bob", tools.TierPublic))
	rr := httptest.NewRecorder()
	h.TaskListHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rr.Code, rr.Body.String())
	}
	var tasks []map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &tasks); err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0]["task_id"] != "bob-task" {
		t.Fatalf("bob task list = %+v, want only bob-task", tasks)
	}

	registerTaskAccessGraph(t, h, "legacy-task", "")
	req = httptest.NewRequest(http.MethodGet, "/api/tasks/legacy-task/status", nil).WithContext(taskAccessContext("bob", tools.TierPublic))
	rr = httptest.NewRecorder()
	h.TaskStatusHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("ownerless backward-compatible status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
}
