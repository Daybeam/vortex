package tools

import (
	"context"
	"encoding/json"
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
	if kind, ok := m["kind"].(string); ok {
		d.Kind = schemas.DecisionKind(kind)
	}
	if rs, ok := m["response_schema"].(map[string]any); ok {
		d.ResponseSchema = rs
	}
	if created, ok := m["created"].(string); ok {
		if t, err := time.Parse(time.RFC3339, created); err == nil {
			d.Created = t
		}
	}
	return d
}

// buildElicitationParams derives an ElicitationParams form schema from a
// Decision. For choice kind, the schema presents options as an enum with an
// optional output field. For non-choice kinds (form/free_text/edit), a
// "response" field is added carrying the ResponseSchema or a free-text string.
// See docs/plan/mcp-interaction-boundary-revision.md §6 v1.3.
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

	// Choice kind (default, backward-compatible): optional output field for
	// delegation/step_failed decisions.
	if d.Kind == "" || d.Kind == schemas.DecisionKindChoice {
		if d.Type == schemas.DecisionDelegationRequired || d.Type == schemas.DecisionStepFailed {
			properties["output"] = map[string]any{
				"type":        "string",
				"description": "Payload for fulfill decisions (e.g. SubagentOutput JSON)",
			}
		}
	} else {
		// Non-choice kinds: add a "response" field for structured input.
		switch d.Kind {
		case schemas.DecisionKindFreeText:
			properties["response"] = map[string]any{
				"type":        "string",
				"description": "Free text response",
			}
		case schemas.DecisionKindForm, schemas.DecisionKindEdit:
			if d.ResponseSchema != nil {
				properties["response"] = d.ResponseSchema
			} else {
				// No schema defined — accept arbitrary structured input.
				properties["response"] = map[string]any{
					"type":        "object",
					"description": "Structured response",
				}
			}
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
		content, _ := result.Content.(map[string]any)
		choice, _ := content["choice"].(string)
		if choice == "" {
			return false
		}
		// For non-choice kinds, extract the "response" field as JSON payload.
		// For choice kind, fall back to the legacy "output" string field.
		payload := ""
		if d.Kind != "" && d.Kind != schemas.DecisionKindChoice {
			if response, ok := content["response"]; ok {
				if b, err := json.Marshal(response); err == nil {
					payload = string(b)
				}
			}
		} else if out, ok := content["output"].(string); ok {
			payload = out
		}
		if payload != "" {
			if err := app.Scheduler.SubmitDecisionWithPayload(taskID, d.ID, choice, payload); err != nil {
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
