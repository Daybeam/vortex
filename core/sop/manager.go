package sop

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

type SOPManager struct {
	registry *config.Registry
	mu       sync.RWMutex
	sopsDir  string
}

func NewSOPManager(reg *config.Registry, sopsDir string) *SOPManager {
	return &SOPManager{
		registry: reg,
		sopsDir:  sopsDir,
	}
}

type SOPOverview struct {
	ID             string `json:"id"`
	Version        string `json:"version"`
	Author         string `json:"author"`
	MutableByAgent bool   `json:"mutable_by_agent"`
	Description    string `json:"description"`
	StepCount      int    `json:"step_count"`
}

func (m *SOPManager) ListSOPs() []SOPOverview {
	m.registry.Mu.RLock()
	defer m.registry.Mu.RUnlock()

	var list []SOPOverview
	for id, sop := range m.registry.SOPs {
		list = append(list, SOPOverview{
			ID:             id,
			Version:        sop.Version,
			Author:         sop.Author,
			MutableByAgent: sop.MutableByAgent,
			Description:    sop.Description,
			StepCount:      len(sop.Steps),
		})
	}

	sort.Slice(list, func(i, j int) bool {
		return list[i].ID < list[j].ID
	})

	return list
}

func (m *SOPManager) GetSOP(id string) (*schemas.SOP, error) {
	m.registry.Mu.RLock()
	defer m.registry.Mu.RUnlock()

	sop, ok := m.registry.SOPs[id]
	if !ok {
		return nil, fmt.Errorf("sop %q not found", id)
	}
	return sop, nil
}

func (m *SOPManager) SaveSOP(ctx context.Context, sop schemas.SOP, isAgent, override bool, actor, taskID string) error {
	if sop.ID == "" {
		return fmt.Errorf("sop ID is required")
	}

	m.registry.Mu.RLock()
	existing, exists := m.registry.SOPs[sop.ID]
	m.registry.Mu.RUnlock()

	if exists {
		if isAgent && !existing.MutableByAgent && existing.Author == "human_expert" && !override {
			return fmt.Errorf("SOP %q is immutable and human-authored; agents cannot overwrite it. Please submit a proposal instead", sop.ID)
		}
	}

	if len(sop.Steps) == 0 {
		return fmt.Errorf("SOP must have at least one step")
	}
	if err := validateSOPDAG(sop.Steps); err != nil {
		return fmt.Errorf("SOP validation failed: %w", err)
	}

	if actor == "" {
		actor = "system"
	}
	if err := m.registry.CommitWorkspaceAsset("sops", sop.ID, sop, m.sopsDir, actor, taskID); err != nil {
		return fmt.Errorf("failed to persist SOP: %w", err)
	}

	return m.registry.Load()
}

func (m *SOPManager) ProposeSOPPatch(ctx context.Context, sopID string, patch string, traceID string, author string) (string, error) {
	m.registry.Mu.RLock()
	_, exists := m.registry.SOPs[sopID]
	m.registry.Mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("cannot propose patch for non-existent SOP %q", sopID)
	}

	proposalID := fmt.Sprintf("prop_%s_%s", sopID, strings.ReplaceAll(traceID, "-", "")[:8])
	if traceID == "" {
		proposalID = fmt.Sprintf("prop_%s_%d", sopID, os.Getpid())
	}

	proposal := map[string]any{
		"sop_id":         sopID,
		"proposal_id":    proposalID,
		"patch":          patch,
		"evidence_trace": traceID,
		"proposed_by":    author,
		"status":         "pending_review",
		"created_at":     time.Now().Format(time.RFC3339),
	}

	data, err := json.MarshalIndent(proposal, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal proposal: %w", err)
	}

	propPath := filepath.Join(m.sopsDir, "proposals", proposalID+".json")
	if err := os.MkdirAll(filepath.Dir(propPath), 0755); err != nil {
		return "", fmt.Errorf("failed to create proposals directory: %w", err)
	}

	if err := os.WriteFile(propPath, data, 0644); err != nil {
		return "", fmt.Errorf("failed to write proposal file: %w", err)
	}

	return proposalID, nil
}

func validateSOPDAG(steps map[string]schemas.SOPStep) error {
	for id, step := range steps {
		for _, dep := range step.DependsOn {
			if _, ok := steps[dep]; !ok {
				return fmt.Errorf("step %q depends on unknown step %q", id, dep)
			}
		}
	}

	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int, len(steps))

	var dfs func(id string) error
	dfs = func(id string) error {
		if color[id] == gray {
			return fmt.Errorf("cycle detected involving step %q", id)
		}
		if color[id] == black {
			return nil
		}
		color[id] = gray
		for _, dep := range steps[id].DependsOn {
			if err := dfs(dep); err != nil {
				return err
			}
		}
		color[id] = black
		return nil
	}

	for id := range steps {
		if color[id] == white {
			if err := dfs(id); err != nil {
				return err
			}
		}
	}
	return nil
}
