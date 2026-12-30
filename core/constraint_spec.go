package core

import (
	"regexp"
	"strings"
)

// ConstraintSpec is the annotated form of a behavioural instruction.
//
// The user's instructions are free-form prose — "这个仓库里别用 checkout"、"提交按功能逐个
// 提交"、"说'没有X'之前必须先 grep" — and prose cannot be evaluated at execution time
// without asking a model on every tool call. So the prose is annotated ONCE, at write
// time, into this structure: the agent supplies the interpretation, the execution path
// only matches.
//
// The shape was derived from real distilled memories (a HERMES USER.md, read for this
// work), and the first finding is that most of them are not about commands at all: they
// constrain the agent's PROCESS ("read the code before claiming", "one commit per
// feature"). A taxonomy that only had "deny command X" would have annotated those as
// garbage and enforced nothing.

// ConstraintKind says what the instruction constrains.
type ConstraintKind string

const (
	// ConstraintActionDeny forbids an action: "do not use git checkout here".
	// Enforceable by the guard chain, deterministically.
	ConstraintActionDeny ConstraintKind = "action_deny"
	// ConstraintActionRequire demands an action be present: "use the wrapper script".
	// Enforceable only insofar as a matching call can be recognised; treated as
	// advisory by the guard and rendered every turn.
	ConstraintActionRequire ConstraintKind = "action_require"
	// ConstraintProcess constrains how work is done, not what is called: "read the
	// code before claiming X is missing". Not enforceable per call; rendered every
	// turn, and it is the kind most real user instructions belong to.
	ConstraintProcess ConstraintKind = "process"
	// ConstraintStyle constrains output form: tone, structure, commit granularity.
	// Rendered only.
	ConstraintStyle ConstraintKind = "style"
)

// ConstraintScope says where the instruction holds.
//
// A closed set, and that is the point: the read side has to evaluate it against
// something concrete at action time. A free-form "scenario" would only be matchable by
// similarity, which is the recall path that fails exactly when the rule matters.
type ConstraintScope string

const (
	// ConstraintScopeSession applies to this conversation only (the default).
	ConstraintScopeSession ConstraintScope = "session"
	// ConstraintScopeWorkspace applies while working in one root ("this repo, not that
	// one"). Evaluated at action time against the current working root.
	ConstraintScopeWorkspace ConstraintScope = "workspace"
	// ConstraintScopeGlobal applies everywhere.
	ConstraintScopeGlobal ConstraintScope = "global"
)

// ConstraintSpec is the annotated instruction.
type ConstraintSpec struct {
	// Quote is the user's own words, unmodified. It is the audit anchor: when a call is
	// refused, the refusal shows it, so a misread is visible to the user instead of
	// silent.
	Quote string `json:"quote"`

	Kind ConstraintKind `json:"kind"`

	// Tool and Pattern describe the action for the enforceable kinds: a tool name and a
	// pattern matched against its arguments or script body. Empty for process/style.
	Tool    string `json:"tool,omitempty"`
	Pattern string `json:"pattern,omitempty"`

	// Exceptions are shapes that must still be allowed, because a bare prohibition is
	// usually too wide: "no git checkout" must not block `git checkout -b`.
	Exceptions []string `json:"exceptions,omitempty"`

	Scope         ConstraintScope `json:"scope,omitempty"`
	WorkspaceRoot string          `json:"workspace_root,omitempty"`

	// Confidence is the annotator's own certainty. Below ConstraintEnforceMinConfidence
	// the spec is rendered but never enforced: a wrong annotation must cost a noisy
	// line, not a blocked migration.
	Confidence float64 `json:"confidence,omitempty"`
}

// Enforceable reports whether the guard chain may act on this spec.
func (s ConstraintSpec) Enforceable() bool {
	if s.Kind != ConstraintActionDeny && s.Kind != ConstraintActionRequire {
		return false
	}
	return s.Pattern != "" && s.Confidence >= ConstraintEnforceMinConfidence
}

// ConstraintEnforceMinConfidence is the floor for enforcement.
//
// 0.8 rather than 0.5 on purpose: the annotator is a heuristic today and a model later,
// and both can be plausibly wrong. At 0.5 half the annotations would be actionable.
const ConstraintEnforceMinConfidence = 0.8

// Annotation triggers, grouped by the kind they suggest.
//
// These are the fallback annotator. A model annotator is the better tool for prose like
// the real memories quoted above, but the heuristic exists so the pipeline (annotate →
// pin → render → match) can be built and tested before a model call is added, and so
// the model can be compared against something rather than trusted outright.
var (
	// denyTriggers: "do not use / never / 禁止 / 别再". Both languages at equal strength:
	// a rule that only understood Chinese would silently annotate half the users'
	// instructions as ordinary turns.
	denyTriggers = regexp.MustCompile(`(?i)(?:以后不要|不要再|别再|不要(?:直接)?(?:去)?用|禁止|不许|不能(?:直接)?(?:去)?用|never\s+(?:use|run|do|touch)|do\s+not\s+(?:use|run|touch)|don'?t\s+(?:use|run|touch)|must\s+not|should\s+not\s+use|stop\s+(?:using|running|doing)|avoid\s+(?:using|running)|forbid(?:den)?|banned|prohibited|no\s+longer\s+use)`)

	// requireTriggers: "always / must use / 必须改用".
	requireTriggers = regexp.MustCompile(`(?i)(?:必须(?:全部)?(?:改)?用|一律用|总是用|always\s+(?:use|run)|must\s+(?:use|run)|make\s+sure\s+(?:to\s+)?use|you\s+must|use\s+\S+\s+instead\s+of|instead\s+of\s+(?:raw|manual))`)

	// processTriggers: how to work, not what to call.
	//
	// "之前必须" (not only "必须先") is included because that is how people phrase it:
	// "说没有X之前必须 grep 验证". The English half covers the same three ideas —
	// verify before asserting, read before concluding, do not guess.
	processTriggers = regexp.MustCompile(`(?i)(?:先读|先看|先查|必须先|之前(?:必须|要)|先.{0,6}再|不要假定|不得臆断|追根因|铁律|逐个提交|按功能.{0,4}提交|一次一个提交|read\s+(?:the\s+)?(?:code|source|repo)\s+(?:first|before)|before\s+(?:claiming|saying|concluding|asserting)|verify\s+(?:before|first|with)|check\s+(?:the\s+)?source|(?:do\s+not|don'?t)\s+(?:guess|assume)|root\s*cause\s+first|iron\s+law|grep\s+(?:before|first)|one\s+commit\s+per|commit\s+per\s+(?:feature|function))`)

	// styleTriggers: output form.
	styleTriggers = regexp.MustCompile(`(?i)(?:风格|语气|格式|排版|文章|措辞|tone|style|phrasing|wording|format(?:ting)?|voice|prose)`)

	// questionMarkers make a sentence a question, and a question is never an
	// instruction. Without this, "how do I avoid using git checkout?" reads as a
	// prohibition of git checkout, because "avoid using" is a deny trigger.
	questionSuffixes = []string{"?", "？"}

	// toolTokens is the closed action vocabulary an action constraint can name.
	//
	// "go" and "make" are deliberately absent even though they are real toolchains:
	// in English prose they are verbs, and "always go through the wrapper" would become
	// an enforceable constraint on a `go through` command. A missed `go build`
	// constraint costs one unenforced instruction; a bogus one blocks real work.
	toolTokens = []string{
		"git", "npm", "pnpm", "yarn", "pip", "curl", "wget", "docker", "kubectl",
		"rm", "mv", "cp", "sed", "awk", "bash", "powershell", "python", "node",
		"cargo", "execute_code",
	}

	// styleCues make a mention of a style word an instruction. Without them, "the style
	// is modern" would be pinned and rendered every turn as a standing rule.
	//
	// styleLabel is the other shape it takes: a heading, "文章风格：…" / "Tone: …", where
	// the colon itself is the instruction and no verb appears.
	styleCues  = regexp.MustCompile(`(?i)(?:keep|make|use|should|must|avoid|不要|保持|改成|用|避免)`)
	styleLabel = regexp.MustCompile(`(?i)(?:风格|语气|格式|排版|措辞|tone|style|wording|phrasing|format)\s*[:：]`)

	// toolThenSub matches a tool plus an optional subcommand, so "git checkout" keeps
	// its second word while "git, please" does not.
	toolThenSub = regexp.MustCompile(
		`(?i)\b(` + strings.Join(toolTokens, "|") + `)\b(?:\s+([a-z][a-z0-9-]{1,20}))?`)

	// exceptionMarkers introduce something that must stay allowed.
	exceptionMarkers = regexp.MustCompile(`(?i)(?:除了|except|other than|but\s+\S+\s+(?:is|are)\s+(?:fine|ok)|但[^，。;]{0,6}可以|除.{0,6}外)`)

	// wholeToolPhrases name the exec surface without naming a command: "不要用裸命令",
	// "stop using raw commands". The spec gets no pattern, so it renders every turn but
	// enforces nothing — a rule that cannot be matched must not be allowed to block.
	wholeToolPhrases = []string{"命令行", "裸命令", "裸写", "shell", "cli", "command line", "raw command", "raw shell"}

	// workspaceScopeCues: wording that pins an instruction to ONE working root
	// ("这个仓库里…", "in this repo…"). Deliberately narrow — an instruction without a
	// cue stays session-scoped like every other, because a workspace rule nobody stated
	// as one would silently stop applying the moment the user opens another folder.
	workspaceScopeCues = regexp.MustCompile(`(?i)(?:这个|该|本|此|当前)\s*(?:仓库|项目|工程|工作区|代码库|repo(?:sitory)?)|this\s+(?:repo|repository|project|workspace|codebase)|in\s+(?:this|the current)\s+(?:repo|repository|workspace)`)
)

// AnnotateConstraint turns one instruction into a spec, or reports that the text is not
// one.
//
// Order matters: deny and require are checked before process and style, because "不要
// 用 X，必须先读代码" contains both and the enforceable half is the half worth acting on.
// A text that mentions several kinds yields one spec — the strongest — and the quote
// keeps the rest available to a reader.
func AnnotateConstraint(text string) (ConstraintSpec, bool) {
	quote := strings.TrimSpace(text)
	if quote == "" {
		return ConstraintSpec{}, false
	}
	// A question is never an instruction. Checked before the triggers so "how do I
	// avoid using git checkout?" cannot be read as a prohibition of git checkout —
	// "avoid using" is a deny trigger, and misreading a question pins it forever.
	for _, suffix := range questionSuffixes {
		if strings.HasSuffix(quote, suffix) {
			return ConstraintSpec{}, false
		}
	}
	lower := strings.ToLower(quote)

	// Action constraints need a concrete action word; without one there is nothing to
	// match and the instruction is really about process.
	if m := toolThenSub.FindStringSubmatch(quote); m != nil {
		predicate := strings.ToLower(m[1])
		if m[2] != "" {
			sub := strings.ToLower(m[2])
			switch sub { // prose, not subcommands
			case "command", "commands", "tool", "again", "here", "there", "when", "in", "on":
			default:
				predicate += " " + sub
			}
		}
		kind := ConstraintActionDeny
		confidence := 0.85
		if requireTriggers.MatchString(quote) && !denyTriggers.MatchString(quote) {
			kind = ConstraintActionRequire
			confidence = 0.8
		} else if !denyTriggers.MatchString(quote) {
			// A tool word with no instruction verb around it is just a sentence that
			// happens to mention git. Not a constraint.
			if !processTriggers.MatchString(quote) && !styleTriggers.MatchString(quote) {
				return ConstraintSpec{}, false
			}
		}
		spec := ConstraintSpec{
			Quote:      quote,
			Kind:       kind,
			Tool:       "execute_code",
			Pattern:    regexp.QuoteMeta(predicate),
			Scope:      ConstraintScopeSession,
			Confidence: confidence,
		}
		if exceptionMarkers.MatchString(quote) {
			// Annotating the exception precisely needs a model; recording that one
			// exists keeps the guard from pretending the rule is absolute.
			spec.Exceptions = []string{"(exception stated by user; see quote)"}
			spec.Confidence = 0.7
		}
		return spec, true
	}

	// A prohibition of the exec surface with no command named ("不要用裸命令",
	// "stop using raw commands"): worth rendering, impossible to match, so it carries
	// no pattern.
	for _, phrase := range wholeToolPhrases {
		if !strings.Contains(lower, phrase) {
			continue
		}
		if denyTriggers.MatchString(quote) {
			return ConstraintSpec{
				Quote: quote, Kind: ConstraintActionDeny, Tool: "execute_code",
				Scope: ConstraintScopeSession, Confidence: 0.7,
			}, true
		}
		if requireTriggers.MatchString(quote) {
			return ConstraintSpec{
				Quote: quote, Kind: ConstraintActionRequire, Tool: "execute_code",
				Scope: ConstraintScopeSession, Confidence: 0.7,
			}, true
		}
	}

	switch {
	case processTriggers.MatchString(quote):
		return ConstraintSpec{Quote: quote, Kind: ConstraintProcess, Scope: ConstraintScopeSession, Confidence: 0.75}, true
	case styleTriggers.MatchString(quote) && (styleCues.MatchString(quote) || styleLabel.MatchString(quote)):
		return ConstraintSpec{Quote: quote, Kind: ConstraintStyle, Scope: ConstraintScopeSession, Confidence: 0.7}, true
	case denyTriggers.MatchString(quote) || requireTriggers.MatchString(quote):
		// An instruction about behaviour with no recognisable action ("不要指望它自动
		// 生效"): process, not action.
		return ConstraintSpec{Quote: quote, Kind: ConstraintProcess, Scope: ConstraintScopeSession, Confidence: 0.6}, true
	}
	return ConstraintSpec{}, false
}

// AnnotateConstraintInWorkspace is AnnotateConstraint plus the answer to "where does
// this hold?" (§P4c): when the instruction itself names a working root ("这个仓库里…",
// "in this repo…") AND the caller knows which directory the user is in, the spec is
// stamped workspace-scoped with that root (canonicalised), so it stops applying in
// another repository instead of following the conversation everywhere.
//
// Two fallbacks, both deliberate:
//   - no workspace cue → session scope, exactly as before;
//   - cue but no usable root (unknown, relative, missing) → session scope as well. A
//     workspace spec with an empty root is treated as session-wide by the guard, so
//     stamping it would be a lie in the data for no behavioural gain.
func AnnotateConstraintInWorkspace(text, workspaceRoot string) (ConstraintSpec, bool) {
	spec, ok := AnnotateConstraint(text)
	if !ok {
		return ConstraintSpec{}, false
	}
	if !workspaceScopeCues.MatchString(strings.TrimSpace(text)) {
		return spec, true
	}
	root, ok := CanonicalWorkspaceRoot(workspaceRoot)
	if !ok {
		return spec, true
	}
	spec.Scope = ConstraintScopeWorkspace
	spec.WorkspaceRoot = root
	return spec, true
}

// MatchText reports whether text satisfies the spec's pattern, honouring its exceptions.
//
// Matching is a substring test on the quotation-escaped predicate rather than a regex
// the annotator composes: an annotator that emits regexes can emit a catastrophic one,
// and the pattern is a command shape, not a language.
func (s ConstraintSpec) MatchText(text string) bool {
	if s.Pattern == "" {
		return false
	}
	lower := strings.ToLower(text)
	if !strings.Contains(lower, unquotePattern(s.Pattern)) {
		return false
	}
	for _, ex := range s.Exceptions {
		if ex == "" || strings.HasPrefix(ex, "(") {
			continue
		}
		if strings.Contains(lower, strings.ToLower(ex)) {
			return false
		}
	}
	return true
}

// unquotePattern undoes regexp.QuoteMeta for the plain-substring test.
func unquotePattern(p string) string {
	r := strings.NewReplacer(`\-`, `-`, `\ `, ` `, `\.`, `.`, `\+`, `+`, `\*`, `*`,
		`\(`, `(`, `\)`, `)`, `\[`, `[`, `\]`, `]`, `\{`, `{`, `\}`, `}`, `\^`, `^`,
		`\$`, `$`, `\|`, `|`, `\\`, `\`)
	return r.Replace(p)
}
