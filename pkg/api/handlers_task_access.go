package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/daybeam/vortex/tools"
)

func (h *APIHandler) denyTaskAccess(w http.ResponseWriter, r *http.Request, taskID string) bool {
	if h.App == nil || h.App.Scheduler == nil {
		http.Error(w, "scheduler not available", http.StatusServiceUnavailable)
		return true
	}
	if tools.DenyIfNotOwner(r.Context(), h.App, taskID) {
		http.Error(w, "task not found", http.StatusNotFound)
		return true
	}
	return false
}

// TaskListHandler returns only tasks visible to the authenticated caller.
func (h *APIHandler) TaskListHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.App == nil || h.App.Scheduler == nil {
		http.Error(w, "scheduler not available", http.StatusServiceUnavailable)
		return
	}

	graphs := h.App.Scheduler.ListGraphs()
	visible := make([]map[string]any, 0, len(graphs))
	for _, graph := range graphs {
		taskID, _ := graph["task_id"].(string)
		if tools.CheckTaskOwnership(r.Context(), h.App.Scheduler.GetTaskOwner(taskID)) {
			visible = append(visible, graph)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(visible)
}

// TaskStatusHandler serves GET /api/tasks/:id/status with the same owner guard
// used by task-scoped MCP tools.
func (h *APIHandler) TaskStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 5 || parts[4] != "status" {
		http.NotFound(w, r)
		return
	}
	taskID := parts[3]
	if h.denyTaskAccess(w, r, taskID) {
		return
	}

	view := r.URL.Query().Get("view")
	if view == "" {
		view = "summary"
	}
	status, ok := h.App.Scheduler.GetStatus(taskID, view)
	if !ok {
		http.Error(w, "task not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}
