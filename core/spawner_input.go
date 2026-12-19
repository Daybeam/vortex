package core

import (
	"context"
	"fmt"

	"github.com/daybeam/vortex/core/confirmation"
)

// callWithMCPInput executes one MCP tool call and implements MRTR: when the
// server returns input_required, the host blocks for an answer, then retries
// the SAME call with inputResponses/requestState. The original JSON-RPC id is
// not reused because client.SendRequest allocates a fresh id per call.
func (s *Spawner) callWithMCPInput(
	ctx context.Context,
	taskID, stepID, toolName, mcpID string,
	doCall func(extra map[string]any) (any, error),
) (any, error) {
	finalRes, err := doCall(nil)
	if err != nil {
		return nil, err
	}
	for round := 0; round < 3; round++ {
		env, ok := confirmation.ParseMCPInputRequired(finalRes)
		if !ok {
			return finalRes, nil
		}
		if env.Unsupported != "" {
			return nil, fmt.Errorf("tool %s returned unsupported MRTR request: %s", toolName, env.Unsupported)
		}
		if s.InputHandler == nil {
			return nil, fmt.Errorf("tool %s requested interactive input, but no host InputHandler is wired", toolName)
		}
		choice, payload, err := s.InputHandler(ctx, taskID, stepID, toolName, mcpID, env)
		if err != nil {
			return nil, err
		}
		responses, err := env.BuildResponses(choice, payload)
		if err != nil {
			return nil, err
		}
		extra := map[string]any{"inputResponses": responses}
		if env.RequestState != "" {
			extra["requestState"] = env.RequestState
		}
		finalRes, err = doCall(extra)
		if err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("tool %s exceeded the maximum of 3 input_required rounds", toolName)
}
