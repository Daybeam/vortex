package providers

import (
	"context"
	"fmt"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/gateway"
)

// System One as the PII judge's classifier.
//
// Layering: pkg/gateway owns WHAT to ask (candidate units, offsets, caching,
// degradation); this file owns HOW to ask one System One batch. The gateway
// never sees a wire format, and this adapter never sees a byte offset.
//
// Shape of the call: one POST with one question per distinct candidate, all of
// type "choice" with the options sensitive / not_sensitive. That is exactly what
// a non-autoregressive scorer is good at — many independent binary decisions in
// one forward pass — and it keeps the whole judgment inside one request, which is
// what the outbound path's millisecond budget requires.
//
// Failure policy (decided 2026-12-23, user): the judge is an ADDITIVE capability.
// It is off by default, and when it is unavailable the masked regex result stands.
// Nothing about a task's success may depend on the judge answering.

// The categories the judge chooses among, and the one that means "send it".
//
// Why categories and not sensitive/not_sensitive (measured 2026-12-23): the
// binary question produced no separation at all — positive p(sensitive) spanned
// 0.099–0.604 and negative spanned 0.233–0.680, so every threshold that kept any
// recall also kept the false positives ("not" scored the highest of the whole
// corpus at 0.68). A four-way question over categories gave the scorer somewhere
// to land: all eleven benign candidates came back not_personal, and the false
// positives disappeared. Same model, same call count; only the question changed.
const (
	choicePersonName = "person_name"
	choiceAddress    = "home_address"
	choiceIDNumber   = "id_or_account_number"
	choiceInternal   = "internal_code"
	choiceNotPersonal = "not_personal"
)

// judgeCategories is the option set, in the order shown to the model.
var judgeCategories = []string{
	choicePersonName, choiceAddress, choiceIDNumber, choiceInternal, choiceNotPersonal,
}

// defaultPIISensitivity is the instruction every question carries.
//
// SHORT, and that is a measured choice, not laziness: the same 21 labelled
// candidates scored recall 0.33 / precision 1.00 with this line and recall 0.22 /
// precision 0.33 with a long definitional paragraph that spelled out what each
// category means. The option names already carry the definition; the paragraph
// only diluted them. (2026-12-23, live laya-multilingual.)
const defaultPIISensitivity = "Which category does this text belong to?"

// SystemOneJudgeAdapter implements gateway.BatchJudge over a SystemOneProvider.
type SystemOneJudgeAdapter struct {
	provider *SystemOneProvider
	// Sensitivity is the instruction shown to the model for every item. Kept
	// short and imperative: it is prepended to each question's criteria.
	Sensitivity string
}

// NewSystemOneJudgeAdapterFromProvider wraps an already-constructed provider.
//
// The engine builds one System One provider and shares it across every
// integration point (decision gate, tool router, failure classify, sieve), so the
// judge must not create a second one: a second client would double the connection
// pool and bypass the operator's timeout.
func NewSystemOneJudgeAdapterFromProvider(p *SystemOneProvider) *SystemOneJudgeAdapter {
	if p == nil {
		return nil
	}
	return &SystemOneJudgeAdapter{
		provider:    p,
		Sensitivity: defaultPIISensitivity,
	}
}

// NewSystemOneJudgeAdapter builds the adapter from a config.
func NewSystemOneJudgeAdapter(cfg *config.ProviderConfig) *SystemOneJudgeAdapter {
	if cfg == nil || cfg.BaseURL == "" {
		return nil
	}
	return &SystemOneJudgeAdapter{
		provider:    NewSystemOneProvider(cfg),
		Sensitivity: defaultPIISensitivity,
	}
}

// Verdicts asks one batch, one item per candidate.
//
// Corrected 2026-12-23 after running it against a live laya-multilingual: a
// System One model scores a STATE, so putting every candidate into a separate
// question over one shared state asks the model to average its judgement across
// everything at once. "Ana Duarte" alone scores 0.88 not_sensitive; the same
// model given the whole sentence has to weigh the address against the rest. One
// state per candidate is both the honest question and the cheaper one (one
// forward pass, shared schema).
func (a *SystemOneJudgeAdapter) Verdicts(ctx context.Context, items []gateway.JudgeItem) (map[string]bool, error) {
	if a == nil || a.provider == nil {
		return nil, fmt.Errorf("systemone judge: no provider configured")
	}
	if len(items) == 0 {
		return map[string]bool{}, nil
	}
	batch := make([]SystemOneBatchItem, 0, len(items))
	for _, item := range items {
		batch = append(batch, SystemOneBatchItem{
			State: item.Text,
			// Legacy question shape ("question" + "options"); the provider
			// normalizes it to instructions/criteria for laya-serve ≥0.3.
			Questions: map[string]any{
				judgeQuestionID: map[string]any{
					"type":     "choice",
					"question": a.Sensitivity,
					"options":  judgeCategories,
				},
			},
		})
	}

	results, err := a.provider.Batch(ctx, batch)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(items))
	for i, res := range results {
		if i >= len(items) {
			break
		}
		out[items[i].Key] = isSensitiveCategory(ChoiceOf(res, judgeQuestionID))
	}
	return out, nil
}

// isSensitiveCategory maps the chosen category to "must be masked".
//
// Whitelist, not "anything but not_personal": an abstention ("not_answered"), a
// malformed answer, or a category a future option set introduces must all read as
// NOT sensitive, because the contract everywhere else in this feature is that
// absence means no opinion. Masking on an unrecognized string would destroy a task
// while protecting nothing the regex had not already caught.
func isSensitiveCategory(choice string) bool {
	switch choice {
	case choicePersonName, choiceAddress, choiceIDNumber, choiceInternal:
		return true
	default:
		return false
	}
}

// judgeQuestionID is the single question each item asks.
const judgeQuestionID = "sensitive"
