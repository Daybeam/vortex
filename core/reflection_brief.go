package core

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// FormatOrchestrationBrief renders the "what has worked before" brief the
// planner sees: similar past patterns, per-role performance, skill
// recommendations by capability, and infrastructure alerts.
//
// Split out of reflection.go (file size ratchet). It is the only part of
// reflection that is pure formatting over the experience store's output — no
// mutation, no crystallization, no LLM calls — so it reads better on its own.
func (re *ReflectionEngine) FormatOrchestrationBrief(ctx context.Context, capabilities []string) string {
	brief := re.expStore.GetOrchestrationBrief(ctx, capabilities)

	var lines []string
	lines = append(lines, "## Orchestration Experience Brief\n")

	// 1. Similar Patterns
	patterns, ok := brief["similar_patterns"].([]map[string]any)
	if ok && len(patterns) > 0 {
		lines = append(lines, "### Similar Past Task Patterns")
		for _, p := range patterns {
			taskType, _ := p["task_type"].(string)
			avgConf, _ := p["avg_confidence"].(float64)
			sampleCount, _ := p["sample_count"].(int)
			matchScore, _ := p["match_score"].(float64)

			lines = append(lines, fmt.Sprintf("- **%s** — avg confidence %.0f%%, %d runs, match score %.0f%%",
				taskType, avgConf*100, sampleCount, matchScore*100))

			seq, _ := p["step_sequence"].([]map[string]any)
			lines = append(lines, "  Suggested step sequence:")
			for _, s := range seq {
				roleID, _ := s["role_id"].(string)
				cap, _ := s["capability"].(string)
				skills, _ := s["skills"].([]string)
				skillsStr := strings.Join(skills, ", ")
				if skillsStr == "" {
					skillsStr = "base only"
				}
				lines = append(lines, fmt.Sprintf("    → role `%s` [%s] — skills: %s", roleID, cap, skillsStr))
			}
		}
		lines = append(lines, "")
	}

	// 2. Role Advice
	roleAdvice, ok := brief["role_advice"].(map[string]any)
	if ok && len(roleAdvice) > 0 {
		lines = append(lines, "### Role Performance History")
		for roleID, adviceAny := range roleAdvice {
			advice, ok := adviceAny.(map[string]any)
			if !ok || advice["experience"] == "none" {
				lines = append(lines, fmt.Sprintf("- `%s`: no history yet", roleID))
				continue
			}

			runs, _ := advice["total_runs"].(int)
			rate, _ := advice["success_rate"].(float64)
			avgConf, _ := advice["avg_confidence"].(float64)

			lines = append(lines, fmt.Sprintf("- `%s`: %d runs, success rate %.0f%%, avg confidence %.0f%%",
				roleID, runs, rate*100, avgConf*100))

			combos, _ := advice["recommended_skill_combos"].([][]string)
			if len(combos) > 0 {
				var comboStrs []string
				for i := 0; i < len(combos) && i < 2; i++ {
					comboStrs = append(comboStrs, strings.Join(combos[i], " + "))
				}
				lines = append(lines, fmt.Sprintf("  ✓ Best skill combos: %s", strings.Join(comboStrs, ", ")))
			}

			missing, _ := advice["common_missing_context"].([]string)
			if len(missing) > 0 {
				var missingStr []string
				for i := 0; i < len(missing) && i < 3; i++ {
					missingStr = append(missingStr, missing[i])
				}
				lines = append(lines, fmt.Sprintf("  ⚠ Often missing: %s", strings.Join(missingStr, ", ")))
			}
		}
		lines = append(lines, "")
	}

	// 3. Skill Recommendations
	skillRecs, ok := brief["skill_recommendations_by_capability"].(map[string]any)
	if ok && len(skillRecs) > 0 {
		lines = append(lines, "### Skill Recommendations by Capability")
		for cap, recsAny := range skillRecs {
			recs, ok := recsAny.([]map[string]any)
			if !ok || len(recs) == 0 {
				continue
			}
			var recStrs []string
			for _, r := range recs {
				sid, _ := r["skill_id"].(string)
				delta, _ := r["avg_confidence_improvement"].(float64)
				recStrs = append(recStrs, fmt.Sprintf("`%s` (+%.0f%%)", sid, delta*100))
			}
			lines = append(lines, fmt.Sprintf("- **%s**: consider adding %s", cap, strings.Join(recStrs, ", ")))
		}
		lines = append(lines, "")
	}

	// 4. Infrastructure Alerts
	infraAlerts, ok := brief["infrastructure_alerts"].(map[string]any)
	if ok && len(infraAlerts) > 0 {
		lines = append(lines, "### ⚠️ Infrastructure & Environment Alerts")
		for cmd, alertAny := range infraAlerts {
			alert, ok := alertAny.(map[string]any)
			if !ok {
				continue
			}
			msg, _ := alert["message"].(string)
			count, _ := alert["count"].(int)
			last, _ := alert["last_seen"].(time.Time)

			lines = append(lines, fmt.Sprintf("- **Command `%s`** — failed %d times. Last seen: %s",
				cmd, count, last.Format("2006-01-02 15:04")))
			lines = append(lines, fmt.Sprintf("  Error: %s", msg))
		}
		lines = append(lines, "")
	}

	if len(lines) <= 1 {
		return "_No experience data yet. Brief will populate after first task._"
	}

	return strings.Join(lines, "\n")
}
