package sop

import (
	"fmt"
	"sort"
	"strings"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

const EventSOPCandidatesOffered obs.EventType = "sop_candidates_offered"

type SOPCandidate struct {
	SOP  *schemas.SOP
	Hits int
}

func MatchSOPCandidates(reg *config.Registry, taskText string, maxResults int) []SOPCandidate {
	if reg == nil || taskText == "" || maxResults <= 0 {
		return nil
	}

	taskLower := strings.ToLower(taskText)
	taskWords := make(map[string]bool)
	for _, word := range strings.FieldsFunc(taskLower, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) {
		taskWords[word] = true
	}

	reg.Mu.RLock()
	defer reg.Mu.RUnlock()

	var scored []SOPCandidate
	for _, sop := range reg.SOPs {
		if sop == nil {
			continue
		}
		hits := 0
		for _, trigger := range sop.Triggers {
			for _, kw := range trigger.Keywords {
				kw = strings.TrimSpace(kw)
				if kw == "" {
					continue
				}
				kwLower := strings.ToLower(kw)

				isSingleWord := true
				for _, r := range kwLower {
					if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
						isSingleWord = false
						break
					}
				}

				if isSingleWord {
					if taskWords[kwLower] {
						hits++
					}
				} else {
					if containsWholeWord(taskLower, kwLower) {
						hits++
					}
				}
			}
		}
		if hits > 0 {
			scored = append(scored, SOPCandidate{SOP: sop, Hits: hits})
		}
	}

	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].Hits > scored[j].Hits
	})

	if len(scored) > maxResults {
		scored = scored[:maxResults]
	}
	return scored
}

func FormatSOPHints(candidates []SOPCandidate) string {
	if len(candidates) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n\n[Reference: the following previously-documented procedures may be relevant to this task. ")
	b.WriteString("They are suggestions, not requirements -- use your own judgment about whether any of them ")
	b.WriteString("actually fits what you've been asked to do, and ignore any that don't.]\n")

	for _, c := range candidates {
		b.WriteString(fmt.Sprintf("- SOP %q (v%s): %s\n", c.SOP.ID, c.SOP.Version, c.SOP.Description))
	}

	return b.String()
}

func containsWholeWord(s, word string) bool {
	for start := 0; start <= len(s)-len(word); {
		idx := strings.Index(s[start:], word)
		if idx < 0 {
			break
		}
		abs := start + idx
		before := abs == 0 || !isAlphaNum(s[abs-1])
		after := abs+len(word) == len(s) || !isAlphaNum(s[abs+len(word)])
		if before && after {
			return true
		}
		start = abs + 1
	}
	return false
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
