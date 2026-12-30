package sop

import (
	"fmt"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

func newSOPTestRegistry(sops ...*schemas.SOP) *config.Registry {
	reg := &config.Registry{}
	reg.SOPs = make(map[string]*schemas.SOP)
	for _, s := range sops {
		reg.SOPs[s.ID] = s
	}
	return reg
}

func sopWithKeywords(id, description string, keywords ...string) *schemas.SOP {
	return &schemas.SOP{
		ID:          id,
		Description: description,
		Triggers:    []schemas.SOPTrigger{{Keywords: keywords}},
	}
}

func TestMatchSOPCandidates_SingleWordKeyword_FastPathMatches(t *testing.T) {
	reg := newSOPTestRegistry(sopWithKeywords("screenshot_sop", "screenshot diagnostic", "screenshot"))
	got := MatchSOPCandidates(reg, "please take a screenshot of the page", 5)
	if len(got) != 1 || got[0].SOP.ID != "screenshot_sop" {
		t.Fatalf("expected screenshot_sop to match, got %+v", got)
	}
}

func TestMatchSOPCandidates_SingleWordKeyword_NoSubstringFalsePositive(t *testing.T) {
	reg := newSOPTestRegistry(sopWithKeywords("git_sop", "git operations", "git"))
	got := MatchSOPCandidates(reg, "please use gitnexus to search the codebase", 5)
	if len(got) != 0 {
		t.Fatalf("expected no match (gitnexus should not trigger 'git' keyword), got %+v", got)
	}
}

func TestMatchSOPCandidates_MultiWordKeyword_SlowPathStillWorks(t *testing.T) {
	reg := newSOPTestRegistry(sopWithKeywords("market_sop", "daily market report", "daily market report"))
	got := MatchSOPCandidates(reg, "generate the daily market report for today", 5)
	if len(got) != 1 || got[0].SOP.ID != "market_sop" {
		t.Fatalf("expected market_sop multi-word match, got %+v", got)
	}
}

func TestMatchSOPCandidates_MultiWordKeyword_NoPartialMatch(t *testing.T) {
	reg := newSOPTestRegistry(sopWithKeywords("market_sop", "daily market report", "daily market report"))
	got := MatchSOPCandidates(reg, "give me a daily summary, not a market report today", 5)
	if len(got) != 0 {
		t.Fatalf("expected no match (phrase not contiguous), got %+v", got)
	}
}

func TestMatchSOPCandidates_CaseInsensitive_BothPaths(t *testing.T) {
	reg := newSOPTestRegistry(sopWithKeywords("screenshot_sop", "screenshot", "Screenshot", "Daily Market Report"))
	got := MatchSOPCandidates(reg, "SCREENSHOT the DAILY MARKET REPORT page", 5)
	if len(got) != 1 || got[0].Hits != 2 {
		t.Fatalf("expected 1 candidate with 2 hits (case-insensitive, both fast+slow path), got %+v", got)
	}
}

// BenchmarkMatchSOPCandidates_ShippedScale pins the cost of the linear keyword
// scan at the scale the product actually ships (8 SOPs, ~103 keywords, 4-word
// triggers), so a code review claiming "O(words x SOPs) gets slow" can be
// answered with a number instead of a restructure.
//
// If registration ever grows to hundreds of SOPs the 100x case is the number
// that matters; it is here so the growth curve is measured, not guessed.
func BenchmarkMatchSOPCandidates_ShippedScale(b *testing.B) {
	var sops []*schemas.SOP
	for i := 0; i < 8; i++ {
		kws := []string{
			"daily market report", "evaluation cycle", "code governance",
			"feature validation", "deliverable verification", "security",
			"data agent", "aso optimization", "meta optimization",
			"clarification grilling", "regression", "benchmark",
			"deployment", "rollback", "canary",
		}
		sops = append(sops, sopWithKeywords(
			fmt.Sprintf("sop_%d", i), fmt.Sprintf("sop %d", i), kws...))
	}
	reg := newSOPTestRegistry(sops...)
	task := strings.Repeat(
		"please run the daily market report then the feature validation cycle and the "+
			"security evaluation before deployment with a canary rollback plan. ", 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := MatchSOPCandidates(reg, task, 5); len(got) == 0 {
			b.Fatal("expected matches")
		}
	}
}

// BenchmarkMatchSOPCandidates_HundredFold is the headroom probe: 800 SOPs and
// ~12k keywords against the same task text.
func BenchmarkMatchSOPCandidates_HundredFold(b *testing.B) {
	var sops []*schemas.SOP
	for i := 0; i < 800; i++ {
		kws := make([]string, 0, 15)
		for j := 0; j < 15; j++ {
			kws = append(kws, fmt.Sprintf("filler phrase %d %d", i, j))
		}
		kws[0] = "daily market report"
		sops = append(sops, sopWithKeywords(fmt.Sprintf("sop_%d", i), "x", kws...))
	}
	reg := newSOPTestRegistry(sops...)
	task := strings.Repeat("please run the daily market report then stop. ", 40)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchSOPCandidates(reg, task, 5)
	}
}
