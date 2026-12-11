package store

import (
	"context"
	"sort"
)

// AddGeneratedTerm inserts or updates a GeneratedTerm in the store.
// Caller must NOT hold es.Mu.
func (es *ExperienceStore) AddGeneratedTerm(ctx context.Context, term *GeneratedTerm) error {
	es.Mu.Lock()
	defer es.Mu.Unlock()
	es.GeneratedTerms[term.ID] = term
	return nil
}

// GetGeneratedTerm returns the term and whether it exists.
// Caller must NOT hold es.Mu.
func (es *ExperienceStore) GetGeneratedTerm(id string) (*GeneratedTerm, bool) {
	es.Mu.RLock()
	defer es.Mu.RUnlock()
	term, ok := es.GeneratedTerms[id]
	return term, ok
}

// GetGeneratedTermsSnapshot returns a shallow copy of all terms.
// Caller must NOT hold es.Mu.
func (es *ExperienceStore) GetGeneratedTermsSnapshot() map[string]*GeneratedTerm {
	es.Mu.RLock()
	defer es.Mu.RUnlock()
	out := make(map[string]*GeneratedTerm, len(es.GeneratedTerms))
	for k, v := range es.GeneratedTerms {
		out[k] = v
	}
	return out
}

// MintTerm implements the 5-level mint gate for domain labels (design §9.2.1).
// The gate prevents terminology drift by checking, in order:
//  1. normalize — sanitize the raw label
//  2. exact match — already exists in the term tree
//  3. segment prefix — bidirectional prefix match (e.g. "finance" ↔ "finance/a-share")
//  4. alias match — the normalized label is an alias of an existing term
//  5. new root — no match found, create a new root term
//
// Returns the canonical term ID that the caller should use. For exact and
// alias matches, this is the existing term's ID (or its alias target).
// For prefix matches, a new child term is created under the matched parent.
// For new roots, the normalized label itself becomes the ID.
//
// Caller must NOT hold es.Mu.
func (es *ExperienceStore) MintTerm(raw string) string {
	normalized := SanitizeDomain(raw)
	if normalized == "" {
		return ""
	}

	es.Mu.Lock()
	defer es.Mu.Unlock()

	// 1. Exact match — if the normalized label exists, follow alias chain
	// and increment usage on the canonical term.
	if term, ok := es.GeneratedTerms[normalized]; ok {
		if term.AliasOf != "" {
			if target, ok := es.GeneratedTerms[term.AliasOf]; ok {
				target.UsageCount++
				return target.ID
			}
		}
		term.UsageCount++
		return term.ID
	}

	// 2. Segment prefix match — bidirectional (design §7.1).
	// If query "finance/a-share" matches existing "finance", create child.
	// If query "finance" matches existing "finance/a-share", create parent? No —
	// a coarser label arriving later should not become a parent of existing
	// fine-grained labels. Instead, create it as a sibling root; the merge
	// phase (Item 10) will later link them via alias if warranted.
	//
	// Only the "query is more specific than existing" direction creates a child:
	// existing "finance", query "finance/a-share" → create child with ParentID="finance".
	for _, term := range es.GeneratedTerms {
		if term.AliasOf != "" {
			continue
		}
		if isSegmentPrefixOf(normalized, term.ID) {
			// normalized is a child of term.ID (e.g. "finance/a-share" under "finance")
			es.GeneratedTerms[normalized] = &GeneratedTerm{
				ID:         normalized,
				ParentID:   term.ID,
				UsageCount: 1,
			}
			return normalized
		}
	}

	// 4. New root — no match found.
	es.GeneratedTerms[normalized] = &GeneratedTerm{
		ID:         normalized,
		UsageCount: 1,
	}
	return normalized
}

// isSegmentPrefixOf checks if child is a segment-level child of parent
// (e.g. "finance/a-share" is a child of "finance", but "financeable" is not).
func isSegmentPrefixOf(child, parent string) bool {
	if len(child) <= len(parent) {
		return false
	}
	return child[:len(parent)] == parent && child[len(parent)] == '/'
}

// SeedDomainTerms initializes the terminology tree with the 6 built-in domain
// constants as root terms (design §9.4). Idempotent: only seeds terms that
// don't already exist. Called once during ExperienceStore initialization.
func (es *ExperienceStore) SeedDomainTerms() {
	es.Mu.Lock()
	defer es.Mu.Unlock()

	seeds := []string{
		"general", "coding", "research", "devops", "financial", "media",
	}
	for _, s := range seeds {
		if _, ok := es.GeneratedTerms[s]; !ok {
			es.GeneratedTerms[s] = &GeneratedTerm{
				ID:         s,
				IsVerified: true,
			}
		}
	}
}

// ResolveTermAlias follows the alias chain to find the canonical term ID.
// If the term has no alias, returns its own ID. If the alias target doesn't
// exist, returns the original ID (defensive — shouldn't happen if MintTerm
// is the only write path).
func (es *ExperienceStore) ResolveTermAlias(termID string) string {
	es.Mu.RLock()
	defer es.Mu.RUnlock()
	term, ok := es.GeneratedTerms[termID]
	if !ok || term.AliasOf == "" {
		return termID
	}
	if target, ok := es.GeneratedTerms[term.AliasOf]; ok {
		return target.ID
	}
	return termID
}

// GetChildTerms returns all terms whose ParentID matches the given rootID,
// sorted by UsageCount descending. Used by the merge phase (Item 10) to find
// sibling terms under the same root for separability comparison.
func (es *ExperienceStore) GetChildTerms(rootID string) []*GeneratedTerm {
	es.Mu.RLock()
	defer es.Mu.RUnlock()
	var children []*GeneratedTerm
	for _, term := range es.GeneratedTerms {
		if term.ParentID == rootID && term.AliasOf == "" {
			children = append(children, term)
		}
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].UsageCount > children[j].UsageCount
	})
	return children
}

// minTermSamplesToPromote is the UsageCount threshold for promoting a term
// from unverified to verified. Unlike skills (which use SuccessRate>0.8),
// terms have no result signal — usage volume is the only proxy for "this
// label is real, not a one-off typo". Design §9.2.2.
const minTermSamplesToPromote = 5

// mergeUsageRatio is the maximum ratio between sibling UsageCounts below
// which the smaller sibling is considered a false split (design §9.2.2:
// "separability"). If sibling A has 10 uses and B has 2, ratio = 2/10 =
// 0.2 < 0.33, so B is merged into A as an alias.
const mergeUsageRatio = 0.33

// MaybePromoteTerm promotes a term to verified if it has accumulated enough
// usage. This is the term-table counterpart of maybePromoteSkill, with the
// predicate swapped from result-fitness (UsageCount>=3 && SuccessRate>0.8)
// to usage-volume separability (UsageCount >= minTermSamplesToPromote).
// Design §9.2.2: "领域词没有结果信号...换成分离度".
//
// Returns true if the term was promoted. Caller must NOT hold es.Mu.
func (es *ExperienceStore) MaybePromoteTerm(termID string) bool {
	es.Mu.Lock()
	defer es.Mu.Unlock()

	term, ok := es.GeneratedTerms[termID]
	if !ok || term.IsVerified || term.AliasOf != "" {
		return false
	}
	if term.UsageCount >= minTermSamplesToPromote {
		term.IsVerified = true
		return true
	}
	return false
}

// ScanForTermMerge scans the term tree for false splits — verified siblings
// under the same root whose usage is disproportionately low compared to the
// dominant sibling. Such siblings are merged into the dominant one via alias
// (AliasOf pointer), without recalculating embeddings or calling an LLM.
//
// This is the term-table counterpart of ScanForHybridMerge, with two key
// differences per design §9.2.4:
//  1. Grouping key is ParentID (not Capability) — cross-capability synonyms
//     like "finance" vs "financial" under the same root can now merge.
//  2. Merge product is an alias pointer (not LLM-unified source code) —
//     terms have no source to unify, and read-time alias resolution is safe
//     for store-level entities (design §9.2.3).
//
// Root terms (ParentID == "") are never merged here — they are domain roots
// from different trees, and cross-root synonym detection requires embedding
// similarity, which is outside Item 10's scope.
//
// Returns the IDs of terms that were merged (set to alias). Caller must NOT
// hold es.Mu.
func (es *ExperienceStore) ScanForTermMerge() []string {
	es.Mu.Lock()
	defer es.Mu.Unlock()

	// Group verified, non-alias, non-root terms by ParentID (design §9.2.4).
	byParent := make(map[string][]*GeneratedTerm)
	for _, term := range es.GeneratedTerms {
		if !term.IsVerified || term.AliasOf != "" || term.ParentID == "" {
			continue
		}
		byParent[term.ParentID] = append(byParent[term.ParentID], term)
	}

	var merged []string
	for _, siblings := range byParent {
		if len(siblings) < 2 {
			continue
		}
		// Find the dominant sibling (highest UsageCount).
		dominant := siblings[0]
		for _, s := range siblings[1:] {
			if s.UsageCount > dominant.UsageCount {
				dominant = s
			}
		}
		if dominant.UsageCount == 0 {
			continue
		}
		// Merge siblings whose usage ratio is below mergeUsageRatio.
		for _, s := range siblings {
			if s.ID == dominant.ID {
				continue
			}
			ratio := float64(s.UsageCount) / float64(dominant.UsageCount)
			if ratio < mergeUsageRatio {
				s.AliasOf = dominant.ID
				merged = append(merged, s.ID)
			}
		}
	}
	return merged
}
