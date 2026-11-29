package schemas

import "time"

// Schedule run history. Trigger and status are plain strings on purpose: the
// history table is append-mostly and the values are written by the schedule
// manager, so a typed enum would add ceremony without preventing anything.
const (
	ScheduleRunTriggerScheduled = "schedule_triggered"
	ScheduleRunTriggerManual    = "schedule_manual_trigger"
)

const (
	ScheduleRunStatusRunning      = "running"
	ScheduleRunStatusCompleted    = "completed"
	ScheduleRunStatusFailed       = "failed"
	ScheduleRunStatusSubmitFailed = "submit_failed"
	ScheduleRunStatusCancelled    = "cancelled"
	ScheduleRunStatusTimeout      = "timeout"
)

// ScheduleRunRecord is one row in the schedule_run_history table. A run is
// created at submit time (running / submit_failed) and finished once by
// ScheduleRunHistoryBackend.Finish when the task reaches a terminal state.
type ScheduleRunRecord struct {
	ID            string     `json:"id"`
	ScheduleID    string     `json:"schedule_id"`
	TaskID        string     `json:"task_id"`
	Trigger       string     `json:"trigger"`
	OwnerID       string     `json:"owner_id"`
	Status        string     `json:"status"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	DurationMS    int64      `json:"duration_ms"`
	Error         string     `json:"error"`
	ResultSummary string     `json:"result_summary"`
}

// ScheduleRunHistoryResponse is the shared response shape for both
// GET /api/schedules/history and the schedule.history MCP action.
type ScheduleRunHistoryResponse struct {
	Items  []*ScheduleRunRecord `json:"items"`
	Total  int                  `json:"total"`
	Limit  int                  `json:"limit"`
	Offset int                  `json:"offset"`
}
