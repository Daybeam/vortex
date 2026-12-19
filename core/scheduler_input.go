package core

import (
	"context"
	"fmt"

	"github.com/daybeam/vortex/core/confirmation"
	"github.com/daybeam/vortex/schemas"
)

// inputAnswer is delivered from SubmitDecisionWithPayload to the tool goroutine
// blocked on an MCP MRTR input_required result.
type inputAnswer struct {
	choice  string
	payload string
	err     error
}

// requestMCPInput parks a DecisionInputRequired on the graph and blocks the
// current tool call until the host answers it. Unlike ordinary form decisions,
// the answer is handed back to the in-flight call and retried with
// inputResponses; the step is never re-run from the top.
func (s *DirectedEngine) requestMCPInput(
	ctx context.Context,
	taskID, stepID, toolName, mcpID string,
	env *confirmation.MCPInputEnvelope,
) (string, string, error) {
	if env == nil {
		return "", "", fmt.Errorf("empty MCP input request")
	}
	if env.Unsupported != "" {
		return "", "", fmt.Errorf("unsupported MRTR request: %s", env.Unsupported)
	}

	s.Mu.Lock()
	graph := s.getOrReloadGraphLocked(taskID)
	var step *schemas.Step
	if graph != nil {
		step = graph.Steps[stepID]
	}
	s.Mu.Unlock()
	if graph == nil || step == nil {
		return "", "", fmt.Errorf("task %q step %q not found", taskID, stepID)
	}

	ctxMap := map[string]any{
		"message":       env.Message(),
		"tool_name":     toolName,
		"mcp_id":        mcpID,
		"mrtr":          true,
		"request_state": env.RequestState,
	}
	if schema := env.DecisionSchema(); schema != nil {
		ctxMap["response_schema"] = schema
	}
	dec := s.addInputDecision(graph, step, schemas.DecisionInputRequired, ctxMap, env.Options())
	if dec == nil {
		return "", "", fmt.Errorf("could not create input decision for task %q", taskID)
	}

	ch := make(chan inputAnswer, 1)
	s.inputMu.Lock()
	if s.inputWaiters == nil {
		s.inputWaiters = make(map[string]chan inputAnswer)
	}
	s.inputWaiters[dec.ID] = ch
	s.inputMu.Unlock()

	select {
	case answer := <-ch:
		if answer.err != nil {
			return "", "", answer.err
		}
		return answer.choice, answer.payload, nil
	case <-ctx.Done():
		s.inputMu.Lock()
		delete(s.inputWaiters, dec.ID)
		s.inputMu.Unlock()
		s.removePendingDecision(taskID, dec.ID)
		return "", "", fmt.Errorf("MCP input request %s cancelled: %w", dec.ID, ctx.Err())
	}
}

func (s *DirectedEngine) takeInputWaiter(decisionID string) (chan inputAnswer, bool) {
	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	ch, ok := s.inputWaiters[decisionID]
	if ok {
		delete(s.inputWaiters, decisionID)
	}
	return ch, ok
}

// removePendingDecision is the timeout path: the tool call is gone, so its
// parked decision must not remain visible/answerable.
func (s *DirectedEngine) removePendingDecision(taskID, decisionID string) {
	s.Mu.Lock()
	graph := s.getOrReloadGraphLocked(taskID)
	if graph == nil {
		s.Mu.Unlock()
		return
	}
	filtered := graph.PendingDecisions[:0]
	for _, dec := range graph.PendingDecisions {
		if dec.ID != decisionID {
			filtered = append(filtered, dec)
		}
	}
	graph.PendingDecisions = filtered
	s.Mu.Unlock()
	s.persistGraph(graph)
	s.Broadcast()
}
