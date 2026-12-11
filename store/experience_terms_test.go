package store

import (
	"testing"
)

func TestSeedDomainTerms_Idempotent(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	es.SeedDomainTerms()

	expected := []string{"general", "coding", "research", "devops", "financial", "media"}
	for _, s := range expected {
		term, ok := es.GeneratedTerms[s]
		if !ok {
			t.Fatalf("seed term %q not found", s)
		}
		if !term.IsVerified {
			t.Fatalf("seed term %q should be verified", s)
		}
		if term.ParentID != "" {
			t.Fatalf("seed term %q should be root (empty ParentID)", s)
		}
	}

	// Second call should not duplicate or overwrite.
	es.SeedDomainTerms()
	if len(es.GeneratedTerms) != len(expected) {
		t.Fatalf("expected %d terms after double seed, got %d", len(expected), len(es.GeneratedTerms))
	}
}

func TestMintTerm_NormalizeInvalid(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	out := es.MintTerm("  FINANCE/A-SHARE  ")
	if out != "finance/a-share" {
		t.Fatalf("expected normalized 'finance/a-share', got %q", out)
	}
	out2 := es.MintTerm("!!!invalid!!!")
	if out2 != "" {
		t.Fatalf("expected empty for invalid input, got %q", out2)
	}
}

func TestMintTerm_ExactMatch(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	es.SeedDomainTerms()

	out1 := es.MintTerm("coding")
	if out1 != "coding" {
		t.Fatalf("expected 'coding', got %q", out1)
	}
	term := es.GeneratedTerms["coding"]
	if term.UsageCount != 1 {
		t.Fatalf("expected UsageCount=1 after first mint, got %d", term.UsageCount)
	}

	out2 := es.MintTerm("coding")
	if out2 != "coding" {
		t.Fatalf("expected 'coding' on second mint, got %q", out2)
	}
	if term.UsageCount != 2 {
		t.Fatalf("expected UsageCount=2 after second mint, got %d", term.UsageCount)
	}
}

func TestMintTerm_SegmentPrefixChild(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	es.SeedDomainTerms()

	// "finance" is not a seed (seeds use "financial"), so mint it as root first.
	es.MintTerm("finance")

	// Now "finance/a-share" should be created as a child of "finance".
	out := es.MintTerm("finance/a-share")
	if out != "finance/a-share" {
		t.Fatalf("expected 'finance/a-share', got %q", out)
	}
	term := es.GeneratedTerms["finance/a-share"]
	if term == nil {
		t.Fatal("expected 'finance/a-share' to exist")
	}
	if term.ParentID != "finance" {
		t.Fatalf("expected ParentID='finance', got %q", term.ParentID)
	}
}

func TestMintTerm_NewRoot(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	es.SeedDomainTerms()

	out := es.MintTerm("browser")
	if out != "browser" {
		t.Fatalf("expected 'browser', got %q", out)
	}
	term := es.GeneratedTerms["browser"]
	if term == nil {
		t.Fatal("expected 'browser' to exist")
	}
	if term.ParentID != "" {
		t.Fatalf("expected empty ParentID for root, got %q", term.ParentID)
	}
	if term.UsageCount != 1 {
		t.Fatalf("expected UsageCount=1, got %d", term.UsageCount)
	}
}

func TestMintTerm_AliasMatch(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	// Manually set up an alias: "financial" is an alias of "finance".
	es.GeneratedTerms["finance"] = &GeneratedTerm{ID: "finance", IsVerified: true}
	es.GeneratedTerms["financial"] = &GeneratedTerm{ID: "financial", AliasOf: "finance"}

	out := es.MintTerm("financial")
	if out != "finance" {
		t.Fatalf("expected alias resolution to 'finance', got %q", out)
	}
	// The canonical term's usage should increment.
	if es.GeneratedTerms["finance"].UsageCount != 1 {
		t.Fatalf("expected finance UsageCount=1, got %d", es.GeneratedTerms["finance"].UsageCount)
	}
}

func TestMintTerm_EmptyInput(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	out := es.MintTerm("")
	if out != "" {
		t.Fatalf("expected empty for empty input, got %q", out)
	}
	out = es.MintTerm("   ")
	if out != "" {
		t.Fatalf("expected empty for whitespace input, got %q", out)
	}
}

func TestResolveTermAlias(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	es.GeneratedTerms["finance"] = &GeneratedTerm{ID: "finance"}
	es.GeneratedTerms["fin"] = &GeneratedTerm{ID: "fin", AliasOf: "finance"}

	if out := es.ResolveTermAlias("fin"); out != "finance" {
		t.Fatalf("expected 'finance', got %q", out)
	}
	if out := es.ResolveTermAlias("finance"); out != "finance" {
		t.Fatalf("expected 'finance', got %q", out)
	}
	if out := es.ResolveTermAlias("nonexistent"); out != "nonexistent" {
		t.Fatalf("expected 'nonexistent', got %q", out)
	}
}

func TestGetChildTerms(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}
	es.GeneratedTerms["finance"] = &GeneratedTerm{ID: "finance", UsageCount: 10}
	es.GeneratedTerms["finance/a-share"] = &GeneratedTerm{ID: "finance/a-share", ParentID: "finance", UsageCount: 5}
	es.GeneratedTerms["finance/futures"] = &GeneratedTerm{ID: "finance/futures", ParentID: "finance", UsageCount: 8}
	es.GeneratedTerms["coding"] = &GeneratedTerm{ID: "coding", UsageCount: 3}

	children := es.GetChildTerms("finance")
	if len(children) != 2 {
		t.Fatalf("expected 2 children, got %d", len(children))
	}
	// Sorted by UsageCount descending.
	if children[0].ID != "finance/futures" {
		t.Fatalf("expected 'finance/futures' first (UsageCount=8), got %q", children[0].ID)
	}
	if children[1].ID != "finance/a-share" {
		t.Fatalf("expected 'finance/a-share' second (UsageCount=5), got %q", children[1].ID)
	}
}

func TestIsSegmentPrefixOf(t *testing.T) {
	if !isSegmentPrefixOf("finance/a-share", "finance") {
		t.Fatal("expected 'finance/a-share' to be segment prefix of 'finance'")
	}
	if isSegmentPrefixOf("financeable", "finance") {
		t.Fatal("expected 'financeable' to NOT be segment prefix of 'finance'")
	}
	if isSegmentPrefixOf("finance", "finance") {
		t.Fatal("expected equal strings to NOT be segment prefix (child must be longer)")
	}
	if isSegmentPrefixOf("finance/a-share", "coding") {
		t.Fatal("expected no prefix match for unrelated domains")
	}
}

func TestGeneratedTerm_PersistenceRoundTrip(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
		ArchivedTerms:  make(map[string]*GeneratedTerm),
	}
	es.SeedDomainTerms()
	es.MintTerm("browser")
	es.MintTerm("finance")
	es.MintTerm("finance/a-share")

	expected := []string{"general", "coding", "research", "devops", "financial", "media", "browser", "finance", "finance/a-share"}
	for _, id := range expected {
		if _, ok := es.GeneratedTerms[id]; !ok {
			t.Fatalf("expected term %q to exist", id)
		}
	}

	child := es.GeneratedTerms["finance/a-share"]
	if child.ParentID != "finance" {
		t.Fatalf("expected ParentID='finance', got %q", child.ParentID)
	}
}

func TestMaybePromoteTerm(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}

	es.GeneratedTerms["alpha"] = &GeneratedTerm{ID: "alpha", UsageCount: 3}
	if es.MaybePromoteTerm("alpha") {
		t.Fatal("should not promote with UsageCount < 5")
	}
	if es.GeneratedTerms["alpha"].IsVerified {
		t.Fatal("alpha should remain unverified")
	}

	es.GeneratedTerms["alpha"].UsageCount = 5
	if !es.MaybePromoteTerm("alpha") {
		t.Fatal("should promote with UsageCount >= 5")
	}
	if !es.GeneratedTerms["alpha"].IsVerified {
		t.Fatal("alpha should be verified after promotion")
	}

	if es.MaybePromoteTerm("alpha") {
		t.Fatal("should not promote already-verified term")
	}
	if es.MaybePromoteTerm("nonexistent") {
		t.Fatal("should not promote nonexistent term")
	}

	es.GeneratedTerms["beta"] = &GeneratedTerm{ID: "beta", AliasOf: "alpha", UsageCount: 10}
	if es.MaybePromoteTerm("beta") {
		t.Fatal("should not promote alias term")
	}
}

func TestScanForTermMerge_NoMerge(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}

	es.GeneratedTerms["finance"] = &GeneratedTerm{ID: "finance", IsVerified: true, UsageCount: 10}
	es.GeneratedTerms["finance/a-share"] = &GeneratedTerm{ID: "finance/a-share", ParentID: "finance", IsVerified: true, UsageCount: 8}

	merged := es.ScanForTermMerge()
	if len(merged) != 0 {
		t.Fatalf("expected no merges (ratio 0.8 >= 0.33), got %d", len(merged))
	}
	if es.GeneratedTerms["finance/a-share"].AliasOf != "" {
		t.Fatal("finance/a-share should not be aliased")
	}
}

func TestScanForTermMerge_FalseSplit(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}

	es.GeneratedTerms["finance"] = &GeneratedTerm{ID: "finance", IsVerified: true, UsageCount: 10}
	es.GeneratedTerms["finance/a-share"] = &GeneratedTerm{ID: "finance/a-share", ParentID: "finance", IsVerified: true, UsageCount: 8}
	es.GeneratedTerms["finance/futures"] = &GeneratedTerm{ID: "finance/futures", ParentID: "finance", IsVerified: true, UsageCount: 2}

	merged := es.ScanForTermMerge()
	if len(merged) != 1 {
		t.Fatalf("expected 1 merge (futures ratio 0.25 < 0.33), got %d", len(merged))
	}
	if merged[0] != "finance/futures" {
		t.Fatalf("expected 'finance/futures' to be merged, got %q", merged[0])
	}
	if es.GeneratedTerms["finance/futures"].AliasOf != "finance/a-share" {
		t.Fatal("finance/futures should be alias of finance/a-share (dominant sibling)")
	}
}

func TestScanForTermMerge_GroupByParentID(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}

	es.GeneratedTerms["coding"] = &GeneratedTerm{ID: "coding", IsVerified: true, UsageCount: 20}
	es.GeneratedTerms["coding/python"] = &GeneratedTerm{ID: "coding/python", ParentID: "coding", IsVerified: true, UsageCount: 3}
	es.GeneratedTerms["coding/rust"] = &GeneratedTerm{ID: "coding/rust", ParentID: "coding", IsVerified: true, UsageCount: 18}

	merged := es.ScanForTermMerge()
	if len(merged) != 1 {
		t.Fatalf("expected 1 merge (python ratio 0.15 < 0.33), got %d", len(merged))
	}
	if merged[0] != "coding/python" {
		t.Fatalf("expected 'coding/python' to be merged, got %q", merged[0])
	}
	if es.GeneratedTerms["coding/python"].AliasOf != "coding/rust" {
		t.Fatalf("expected alias target 'coding/rust' (dominant sibling), got %q", es.GeneratedTerms["coding/python"].AliasOf)
	}
	if es.GeneratedTerms["coding/rust"].AliasOf != "" {
		t.Fatal("coding/rust should not be aliased (it's the dominant sibling)")
	}
}

func TestScanForTermMerge_SkipUnverifiedAndAlias(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}

	es.GeneratedTerms["root"] = &GeneratedTerm{ID: "root", IsVerified: true, UsageCount: 10}
	es.GeneratedTerms["root/unverified"] = &GeneratedTerm{ID: "root/unverified", ParentID: "root", IsVerified: false, UsageCount: 1}
	es.GeneratedTerms["root/aliased"] = &GeneratedTerm{ID: "root/aliased", ParentID: "root", AliasOf: "root", IsVerified: true, UsageCount: 1}

	merged := es.ScanForTermMerge()
	if len(merged) != 0 {
		t.Fatalf("expected 0 merges (unverified and alias skipped), got %d", len(merged))
	}
}

func TestScanForTermMerge_RootTermsNotMerged(t *testing.T) {
	es := &ExperienceStore{
		GeneratedTerms: make(map[string]*GeneratedTerm),
	}

	es.GeneratedTerms["finance"] = &GeneratedTerm{ID: "finance", IsVerified: true, UsageCount: 10}
	es.GeneratedTerms["financial"] = &GeneratedTerm{ID: "financial", IsVerified: true, UsageCount: 2}

	merged := es.ScanForTermMerge()
	if len(merged) != 0 {
		t.Fatalf("expected 0 merges (root terms not merged — cross-root synonym detection is out of scope), got %d", len(merged))
	}
}
