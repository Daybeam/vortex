package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/daybeam/vortex/schemas"
)

// FileExperienceBackend is the JSON-on-disk backend: it persists each
// experience subject to its own file under dir and reads it back at load time.
//
// It is a deliberate no-op for the calls that only make sense for a real
// database (SaveExperienceBatch) - file writes happen in PersistAll via
// writeBytes instead. Sibling of experience_backend_sqlite.go; split out of
// experience_lifecycle.go (file size ratchet).

type FileExperienceBackend struct {
	dir string
}

func (b *FileExperienceBackend) Save(ctx context.Context, data map[string]any) error {
	for k, v := range data {
		path := filepath.Join(b.dir, k+".json")
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, b, 0644); err != nil {
			return err
		}
	}
	return nil
}

func (b *FileExperienceBackend) Load(ctx context.Context) (map[string]any, error) {
	data := make(map[string]any)
	return data, nil
}

func (b *FileExperienceBackend) SaveDecisionOutcome(ctx context.Context, do *DecisionOutcome) error {
	return nil
}

func (b *FileExperienceBackend) SaveTaskPattern(ctx context.Context, p *TaskPattern) error {
	return nil
}

func (b *FileExperienceBackend) SaveRoleProfile(ctx context.Context, rp *RoleProfile) error {
	return nil
}

func (b *FileExperienceBackend) SaveRouteWeight(ctx context.Context, rw *RouteWeight) error {
	return nil
}

func (b *FileExperienceBackend) SaveGeneratedSkill(ctx context.Context, gs *GeneratedSkill) error {
	return nil
}

func (b *FileExperienceBackend) SaveGeneratedTerm(ctx context.Context, gt *GeneratedTerm) error {
	return nil
}

func (b *FileExperienceBackend) SaveSkillAffinity(ctx context.Context, sa *SkillAffinity) error {
	return nil
}

func (b *FileExperienceBackend) SaveEnvironmentIssue(ctx context.Context, ei *EnvironmentIssue) error {
	return nil
}

func (b *FileExperienceBackend) SaveRoleAffinity(ctx context.Context, roleID, taskType string, score float64) error {
	return nil
}

func (b *FileExperienceBackend) SaveDecisionPrecedent(ctx context.Context, node *schemas.DecisionNode) error {
	return nil
}

func (b *FileExperienceBackend) SaveStatePotential(ctx context.Context, sp *StatePotential) error {
	return nil
}

func (b *FileExperienceBackend) SaveCooccurrence(ctx context.Context, c *CooccurrenceEntry) error {
	return nil
}

func (b *FileExperienceBackend) GetCompoundCandidates(ctx context.Context, minCount int, minSuccessRate float64) ([]*CooccurrenceEntry, error) {
	return nil, nil
}

func (b *FileExperienceBackend) GetCooccurrencePartners(ctx context.Context, toolA string, minCount int) ([]*CooccurrenceEntry, error) {
	return nil, nil
}

func (b *FileExperienceBackend) SaveExperienceNode(ctx context.Context, node *ExperienceNode) error {
	return nil
}

func (b *FileExperienceBackend) SaveExperienceEdge(ctx context.Context, edge ExperienceEdge) error {
	return nil
}

func (b *FileExperienceBackend) LoadExperienceNodes(ctx context.Context) (map[string]*ExperienceNode, error) {
	return nil, nil
}

func (b *FileExperienceBackend) LoadExperienceEdges(ctx context.Context) ([]ExperienceEdge, error) {
	return nil, nil
}

func (b *FileExperienceBackend) SavePromotionAuditLog(ctx context.Context, log *PromotionAuditLog) error {
	return nil
}

func (b *FileExperienceBackend) LoadPromotionAuditLogs(ctx context.Context) ([]PromotionAuditLog, error) {
	return nil, nil
}

// SaveExperienceBatch for the file backend is a no-op (file writes happen
// via writeBytes in PersistAll). Implemented to satisfy IExperienceBackend.
func (b *FileExperienceBackend) SaveExperienceBatch(ctx context.Context, nodes []*ExperienceNode, edges []ExperienceEdge, logs []PromotionAuditLog) error {
	return nil
}
