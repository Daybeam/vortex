package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/daybeam/vortex/tools"
)

// ScheduleHistoryHandler serves GET /api/schedules/history. Both the filter
// parsing and the owner-scoped query are shared with the schedule.history MCP
// action, so the bridge-backed route and this route cannot drift apart.
func (h *APIHandler) ScheduleHistoryHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	args := make(map[string]any, len(r.URL.Query()))
	for key, values := range r.URL.Query() {
		if len(values) > 0 {
			args[key] = values[0]
		}
	}
	filter, err := tools.ParseScheduleHistoryArgs(args)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	resp, err := tools.QueryScheduleHistory(r.Context(), h.App, filter)
	if errors.Is(err, tools.ErrScheduleHistoryNotFound) {
		http.Error(w, "schedule not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to read schedule history: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}
