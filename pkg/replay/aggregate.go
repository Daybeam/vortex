package replay

import (
	"math"
	"sort"
)

// Step aggregation: raw event rows in, one Step per id out.
//
// This is the part of replay building that has to be defensive about the log:
// events can arrive out of order, duplicated (dispatch and completion for the
// same step), or with several plausible timestamps. stepAgg keeps every
// candidate and the accessors below pick the one that makes a coherent span,
// which is why they are all here rather than next to buildRun.
//
// Split out of build.go (file size ratchet).

type stepAgg struct {
	starts      []float64
	dispatchAts []stepDispatch
	doneAt      float64
	failAt      float64
	lastEvent   float64
	role        string
	thought     string
	errText     string
	confidence  *float64
	tools       int
}

// stepDispatch is one re-dispatch of a step, with the error that caused it when
// telemetry recorded one.
type stepDispatch struct {
	at  float64
	err string
}

// appendDispatch records the instant a step was dispatched again, keeping one
// entry per re-dispatch even when both telemetry paths report it.
func (a *stepAgg) appendDispatch(at float64, err string) {
	if at <= 0 {
		return
	}
	for index, existing := range a.dispatchAts {
		if math.Abs(existing.at-at) < dispatchMergeWindow {
			if existing.err == "" {
				a.dispatchAts[index].err = err
			}
			return
		}
	}
	a.dispatchAts = append(a.dispatchAts, stepDispatch{at: at, err: err})
	sort.Slice(a.dispatchAts, func(i, j int) bool { return a.dispatchAts[i].at < a.dispatchAts[j].at })
}

func (a *stepAgg) retries() int {
	return len(a.dispatchAts)
}

func (a *stepAgg) execStart() float64 {
	if len(a.starts) > 1 {
		return a.starts[1]
	}
	if len(a.starts) == 1 {
		return a.starts[0]
	}
	return 0
}

func (a *stepAgg) firstStart() float64 {
	if len(a.starts) > 0 {
		return a.starts[0]
	}
	return 0
}

type stepIndex struct {
	list        []Step
	byID        map[string]*Step
	execStart   map[string]float64
	dispatchAts map[string][]stepDispatch
}

func aggregateSteps(events []rawEvent, runStart float64) stepIndex {
	order := make([]string, 0, 8)
	aggs := make(map[string]*stepAgg, 8)
	subtasks := make(map[string]string, 8)
	// One span id per dispatch, so a step that was sent out again shows up as a
	// second entry instead of silently extending the first attempt.
	spans := make(map[string]map[string]float64, 8)

	for _, event := range events {
		if event.StepID == "" {
			continue
		}
		if event.Event == "audit_entry" || event.Event == "EventRoleGenerationStarted" {
			if _, ok := subtasks[event.StepID]; !ok {
				task := detailString(event.Detail, "task")
				if task == "" {
					task = detailString(event.Detail, "task_description")
				}
				if task != "" {
					subtasks[event.StepID] = oneLine(stripReference(task), 400)
				}
			}
			if event.Event == "audit_entry" {
				span := detailString(event.Detail, "span_id")
				if span != "" {
					if spans[event.StepID] == nil {
						spans[event.StepID] = make(map[string]float64, 2)
					}
					if at, seen := spans[event.StepID][span]; !seen || event.TS < at {
						spans[event.StepID][span] = event.TS
					}
				}
			}
			continue
		}
		agg, ok := aggs[event.StepID]
		if !ok {
			agg = &stepAgg{}
			aggs[event.StepID] = agg
			order = append(order, event.StepID)
		}
		if event.TS > agg.lastEvent {
			agg.lastEvent = event.TS
		}
		applyStepEvent(agg, event)
	}

	sort.SliceStable(order, func(i, j int) bool {
		left := startOf(aggs[order[i]])
		right := startOf(aggs[order[j]])
		if left != right {
			return left < right
		}
		return order[i] < order[j]
	})

	for _, id := range order {
		heads := sortedSpanTimes(spans[id])
		// The first span is the original dispatch; everything after it is a
		// re-run of the same step.
		for _, at := range heads[min(1, len(heads)):] {
			aggs[id].appendDispatch(at, "")
		}
	}

	index := stepIndex{
		list:        make([]Step, 0, len(order)),
		byID:        make(map[string]*Step, len(order)),
		execStart:   make(map[string]float64, len(order)),
		dispatchAts: make(map[string][]stepDispatch, len(order)),
	}
	for position, id := range order {
		agg := aggs[id]
		step := buildStep(id, position+1, agg, subtasks[id], runStart)
		index.list = append(index.list, step)
		index.byID[id] = &index.list[len(index.list)-1]
		index.execStart[id] = stepTime(agg.execStart(), agg.firstStart(), agg.lastEvent)
		index.dispatchAts[id] = append([]stepDispatch(nil), agg.dispatchAts...)
	}
	return index
}

func sortedSpanTimes(heads map[string]float64) []float64 {
	if len(heads) == 0 {
		return nil
	}
	times := make([]float64, 0, len(heads))
	for _, at := range heads {
		times = append(times, at)
	}
	sort.Float64s(times)
	return times
}

func applyStepEvent(agg *stepAgg, event rawEvent) {
	switch event.Event {
	case "step_started":
		agg.starts = append(agg.starts, event.TS)
		if agg.role == "" {
			agg.role = detailString(event.Detail, "role")
		}
	case "EventEphemeralRoleGenerated":
		if agg.role == "" {
			agg.role = detailString(event.Detail, "role_id")
		}
	case "EventCoreToolCall", "EventMCPToolCall":
		agg.tools++
	case "tool_call":
		if detailString(event.Detail, "phase") == "finished" {
			agg.tools++
		}
	case "step_retrying":
		errText := oneLine(detailString(event.Detail, "error"), 200)
		agg.appendDispatch(event.TS, errText)
		if agg.errText == "" {
			agg.errText = errText
		}
	case "EventA3Compensation":
		agg.appendDispatch(event.TS, "compensation")
	case "step_completed":
		agg.doneAt = event.TS
		if event.Confidence != nil {
			agg.confidence = event.Confidence
		} else if value, ok := event.Detail["confidence"].(float64); ok {
			agg.confidence = &value
		}
	case "step_failed":
		agg.failAt = event.TS
		agg.errText = firstNonEmpty(
			oneLine(detailString(event.Detail, "error"), 200),
			oneLine(detailString(event.Detail, "details"), 200),
			agg.errText,
		)
	case "EventStepThought":
		if thought := detailString(event.Detail, "thought"); thought != "" {
			agg.thought = oneLine(thought, 240)
		}
	}
}

func buildStep(id string, position int, agg *stepAgg, task string, runStart float64) Step {
	startAt := stepTime(agg.execStart(), agg.firstStart(), agg.lastEvent)
	endAt := agg.lastEvent
	if agg.doneAt > 0 {
		endAt = agg.doneAt
	}
	if agg.failAt > 0 {
		endAt = agg.failAt
	}
	status := StepRunning
	if agg.doneAt > 0 && (agg.failAt == 0 || agg.doneAt >= agg.failAt) {
		status = StepCompleted
	} else if agg.failAt > 0 {
		status = StepFailed
	}
	return Step{
		ID:         id,
		Index:      position,
		Role:       agg.role,
		Task:       task,
		Status:     status,
		StartMs:    millisBetween(runStart, startAt),
		EndMs:      millisBetween(runStart, math.Max(startAt, endAt)),
		DurationMs: millisBetween(startAt, math.Max(startAt, endAt)),
		Tools:      agg.tools,
		Retries:    agg.retries(),
		Thought:    agg.thought,
		Error:      agg.errText,
		Confidence: agg.confidence,
	}
}

func startOf(agg *stepAgg) float64 {
	return stepTime(agg.execStart(), agg.firstStart(), agg.lastEvent)
}

func stepTime(candidates ...float64) float64 {
	for _, value := range candidates {
		if value > 0 {
			return value
		}
	}
	return 0
}
