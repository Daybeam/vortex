package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// ErrScheduleHistoryNotFound keeps the 404 decision in one place: the REST
// handler and the MCP action must both hide schedules the caller cannot see.
var ErrScheduleHistoryNotFound = errors.New("schedule not found")

// ParseScheduleHistoryArgs accepts the same keys for the REST query string and
// the MCP action args. Values may be strings (URL query / bridge), numbers
// (MCP client) or []string (url.Values), so all three shapes are normalized.
func ParseScheduleHistoryArgs(args map[string]any) (store.ScheduleRunHistoryFilter, error) {
	f := store.ScheduleRunHistoryFilter{Limit: 50, Offset: 0}
	f.ScheduleID = historyArgString(args, "schedule_id")
	f.Trigger = historyArgString(args, "trigger")
	f.Status = historyArgString(args, "status")

	if s := historyArgString(args, "from"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return f, fmt.Errorf("invalid from: %w", err)
		}
		f.From = &t
	}
	if s := historyArgString(args, "to"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return f, fmt.Errorf("invalid to: %w", err)
		}
		f.To = &t
	}
	if n, ok := historyArgInt(args, "limit"); ok {
		if n > 200 {
			n = 200
		}
		if n <= 0 {
			n = 50
		}
		f.Limit = n
	}
	if n, ok := historyArgInt(args, "offset"); ok {
		if n < 0 {
			n = 0
		}
		f.Offset = n
	}
	return f, nil
}

// QueryScheduleHistory applies owner isolation, the optional schedule
// visibility check, and returns the shared API response shape. A nil backend
// (file mode) yields an empty items array rather than an error.
func QueryScheduleHistory(ctx context.Context, app *App, f store.ScheduleRunHistoryFilter) (*schemas.ScheduleRunHistoryResponse, error) {
	f.OwnerID = CallerOwnerID(ctx)
	f.IncludeAll = ResourceScopeIsUnrestricted(ctx, app)

	if f.ScheduleID != "" && GetVisibleSchedule(ctx, app, f.ScheduleID) == nil {
		return nil, ErrScheduleHistoryNotFound
	}

	resp := &schemas.ScheduleRunHistoryResponse{
		Items:  []*schemas.ScheduleRunRecord{},
		Limit:  f.Limit,
		Offset: f.Offset,
	}
	if app == nil || app.ScheduleHistory == nil {
		return resp, nil
	}
	items, total, err := app.ScheduleHistory.List(ctx, f)
	if err != nil {
		return nil, err
	}
	resp.Items = items
	resp.Total = total
	return resp, nil
}

func historyArgString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	switch v := args[key].(type) {
	case string:
		return v
	case []string:
		if len(v) > 0 {
			return v[0]
		}
	case fmt.Stringer:
		return v.String()
	}
	return ""
}

func historyArgInt(args map[string]any, key string) (int, bool) {
	if args == nil {
		return 0, false
	}
	switch v := args[key].(type) {
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	}
	return 0, false
}
