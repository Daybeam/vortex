package tools

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/daybeam/vortex/schemas"
)

// decisionFromMap reconstructs a schemas.Decision from the map representation
// returned by GetStatus("full"). The full view serializes decisions as
// map[string]any with fields: id, step_id, type, context, options, created.
func decisionFromMap(m map[string]any) *schemas.Decision {
	d := &schemas.Decision{}
	d.ID, _ = m["id"].(string)
	d.StepID, _ = m["step_id"].(string)
	d.Type = schemas.DecisionType(m["type"].(string))
	if ctx, ok := m["context"].(map[string]any); ok {
		d.Context = ctx
	}
	if opts, ok := m["options"].([]any); ok {
		for _, o := range opts {
			if s, ok := o.(string); ok {
				d.Options = append(d.Options, s)
			}
		}
	}
	if created, ok := m["created"].(string); ok {
		if t, err := time.Parse(time.RFC3339, created); err == nil {
			d.Created = t
		}
	}
	return d
}

// buildElicitationParams derives an ElicitationParams form schema from a
// Decision. The schema presents the decision's options as an enum and
// includes an optional output field for fulfill-type decisions.
func buildElicitationParams(d *schemas.Decision) mcp.ElicitationParams {
	msg := fmt.Sprintf("Decision required for step %q (type: %s).", d.StepID, d.Type)
	if prompt, ok := d.Context["prompt"].(string); ok && prompt != "" {
		msg = prompt
	}

	properties := map[string]any{
		"choice": map[string]any{
			"type":        "string",
			"enum":        d.Options,
			"description": "Select an action for this decision",
		},
	}
	required := []string{"choice"}

	if d.Type == schemas.DecisionDelegationRequired || d.Type == schemas.DecisionStepFailed {
		properties["output"] = map[string]any{
			"type":        "string",
			"description": "Payload for fulfill decisions (e.g. SubagentOutput JSON)",
		}
	}

	return mcp.ElicitationParams{
		Mode:    mcp.ElicitationModeForm,
		Message: msg,
		RequestedSchema: map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   required,
		},
	}
}

// tryElicitDecision attempts to elicit a decision from the client via the
// MCP elicitation protocol. If the client supports elicitation and the user
// accepts, the decision is auto-submitted via SubmitDecision. Returns true
// if the decision was answered via elicitation, false if elicitation is not
// supported or the user declined/cancelled.
func tryElicitDecision(ctx context.Context, s *server.MCPServer, app *App, taskID string, d *schemas.Decision) bool {
	if s == nil {
		return false
	}

	params := buildElicitationParams(d)
	result, err := s.RequestElicitation(ctx, mcp.ElicitationRequest{
		Params: params,
	})
	if err != nil {
		if err != server.ErrElicitationNotSupported && err != server.ErrNoActiveSession {
			log.Printf("[elicitation] task %s decision %s: %v", taskID, d.ID, err)
		}
		return false
	}

	switch result.Action {
	case mcp.ElicitationResponseActionAccept:
		choice, _ := result.Content.(map[string]any)["choice"].(string)
		if choice == "" {
			return false
		}
		output := ""
		if out, ok := result.Content.(map[string]any)["output"].(string); ok {
			output = out
		}
		if output != "" {
			if err := app.Scheduler.SubmitDecisionWithPayload(taskID, d.ID, choice, output); err != nil {
				log.Printf("[elicitation] submit decision %s: %v", d.ID, err)
				return false
			}
		} else {
			if err := app.Scheduler.SubmitDecision(taskID, d.ID, choice); err != nil {
				log.Printf("[elicitation] submit decision %s: %v", d.ID, err)
				return false
			}
		}
		return true
	default:
		return false
	}
}
