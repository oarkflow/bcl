package bcl

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Decision analysis over declared input domains (roadmap §9.6).
//
// AnalyzeDecision brute-forces the Cartesian product of the supplied
// domains and reports, over exactly that domain:
//   - completeness: inputs that select no rule and fall through to the
//     default effect (DefaultOnly), with example inputs;
//   - conflicts: inputs violating a `unique` hit policy (>1 selectable
//     rule matched) or an `any` hit policy (matched rules disagree);
//   - coverage: per-rule matched/selected counts, rules that never match
//     (UnreachableRules) and rules that match but are never selected
//     (UnselectedRules).
//
// EquivalenceCheck answers "does the candidate allow anything the base
// did not (or vice versa)?" over the same domain product, returning the
// first counterexample input in deterministic order when effects differ.
//
// This is exhaustive over the declared domains, not a proof over all
// inputs: numeric domains must sample the thresholds that matter (use
// RangeDomain/IntRangeDomain around rule boundaries), and host functions
// are evaluated as-is. The combination cap keeps the check honest and
// bounded instead of silently sampling.

// DefaultMaxAnalysisCombinations caps AnalyzeDecision/EquivalenceCheck
// domain products unless overridden in DecisionAnalysisOptions.
const DefaultMaxAnalysisCombinations = 200_000

// DecisionAnalysisOptions controls AnalyzeDecision and EquivalenceCheck.
type DecisionAnalysisOptions struct {
	// MaxCombinations bounds the domain product. Zero uses
	// DefaultMaxAnalysisCombinations. Exceeding it is an error, returned
	// before any evaluation.
	MaxCombinations int
	// MaxExamples bounds example inputs retained per finding kind.
	// Zero means 10.
	MaxExamples int
	// BaseInput is merged under every generated input, for facts that are
	// fixed across the analysis. Domain paths overwrite it.
	BaseInput map[string]any
	// Options are the engine options (capabilities, clock, host
	// functions) used for every evaluation.
	Options *Options
}

// DecisionRuleCoverage is one rule's matched/selected counts over a domain.
type DecisionRuleCoverage struct {
	RuleID   string `json:"rule_id"`
	Effect   string `json:"effect,omitempty"`
	Matched  int    `json:"matched"`
	Selected int    `json:"selected"`
}

// DecisionConflict is one input violating a unique/any hit policy.
type DecisionConflict struct {
	Kind    string         `json:"kind"` // "unique" or "any"
	Input   map[string]any `json:"input"`
	RuleIDs []string       `json:"rule_ids"`
	Effects []string       `json:"effects"`
}

// DecisionAnalysisReport is the result of AnalyzeDecision.
type DecisionAnalysisReport struct {
	DecisionID         string `json:"decision_id"`
	HitPolicy          string `json:"hit_policy,omitempty"`
	Strategy           string `json:"strategy,omitempty"`
	TotalCombinations  int    `json:"total_combinations"`
	Evaluated          int    `json:"evaluated"`
	HasExplicitDefault bool   `json:"has_explicit_default"`
	DefaultEffect      string `json:"default_effect"`
	// Complete reports that every domain input selected at least one
	// rule. When false, DefaultOnlyCount inputs fell through to the
	// default; that is a gap unless the default is intentional, which is
	// why HasExplicitDefault is reported alongside.
	Complete            bool                   `json:"complete"`
	DefaultOnlyCount    int                    `json:"default_only_count"`
	DefaultOnlyExamples []map[string]any       `json:"default_only_examples,omitempty"`
	NoMatchCount        int                    `json:"no_match_count"`
	ConflictCount       int                    `json:"conflict_count"`
	Conflicts           []DecisionConflict     `json:"conflicts,omitempty"`
	EffectCounts        map[string]int         `json:"effect_counts"`
	Coverage            []DecisionRuleCoverage `json:"coverage"`
	UnreachableRules    []string               `json:"unreachable_rules,omitempty"` // never matched
	UnselectedRules     []string               `json:"unselected_rules,omitempty"`  // matched, never selected
	ErrorCount          int                    `json:"error_count,omitempty"`
	ErrorExamples       []string               `json:"error_examples,omitempty"`
}

// DecisionEquivalenceReport is the result of EquivalenceCheck.
type DecisionEquivalenceReport struct {
	DecisionID        string `json:"decision_id"`
	Equivalent        bool   `json:"equivalent"`
	Checked           int    `json:"checked"`
	TotalCombinations int    `json:"total_combinations"`
	// Counterexample is the first input (deterministic domain order)
	// whose effects differ; nil when Equivalent.
	Counterexample  map[string]any `json:"counterexample,omitempty"`
	BaseEffect      string         `json:"base_effect,omitempty"`
	CandidateEffect string         `json:"candidate_effect,omitempty"`
	BaseScore       float64        `json:"base_score,omitempty"`
	CandidateScore  float64        `json:"candidate_score,omitempty"`
}

// RangeDomain returns numeric candidate values from min to max inclusive,
// stepping by step. Use it to sample around rule thresholds; include the
// threshold values themselves so boundary behaviour is checked.
func RangeDomain(min, max, step float64) ([]any, error) {
	if step <= 0 || math.IsNaN(step) || math.IsInf(step, 0) {
		return nil, fmt.Errorf("range domain step must be positive and finite")
	}
	if max < min {
		return nil, fmt.Errorf("range domain max %v is below min %v", max, min)
	}
	count := int(math.Floor((max-min)/step+1e-9)) + 1
	if count > DefaultMaxAnalysisCombinations {
		return nil, fmt.Errorf("range domain would produce %d values, over the %d cap", count, DefaultMaxAnalysisCombinations)
	}
	out := make([]any, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, min+float64(i)*step)
	}
	return out, nil
}

// IntRangeDomain returns int64 candidate values from min to max inclusive.
func IntRangeDomain(min, max, step int64) ([]any, error) {
	if step <= 0 {
		return nil, fmt.Errorf("int range domain step must be positive")
	}
	if max < min {
		return nil, fmt.Errorf("int range domain max %d is below min %d", max, min)
	}
	count := (max-min)/step + 1
	if count > DefaultMaxAnalysisCombinations {
		return nil, fmt.Errorf("int range domain would produce %d values, over the %d cap", count, DefaultMaxAnalysisCombinations)
	}
	out := make([]any, 0, count)
	for v := min; ; v += step {
		out = append(out, v)
		if v > max-step {
			break
		}
	}
	return out, nil
}

// AnalyzeDecision exhaustively evaluates one decision over the Cartesian
// product of domains (path -> candidate values; paths may be dotted).
// Domain paths are visited in sorted order and values in declared order,
// so reports and examples are deterministic.
func AnalyzeDecision(program *DecisionProgram, decisionID string, domains map[string][]any) (*DecisionAnalysisReport, error) {
	return AnalyzeDecisionContext(context.Background(), program, decisionID, domains, nil)
}

// AnalyzeDecisionWithOptions is AnalyzeDecision with explicit options.
func AnalyzeDecisionWithOptions(program *DecisionProgram, decisionID string, domains map[string][]any, opts *DecisionAnalysisOptions) (*DecisionAnalysisReport, error) {
	return AnalyzeDecisionContext(context.Background(), program, decisionID, domains, opts)
}

// AnalyzeDecisionContext is AnalyzeDecision with cancellation.
func AnalyzeDecisionContext(ctx context.Context, program *DecisionProgram, decisionID string, domains map[string][]any, opts *DecisionAnalysisOptions) (*DecisionAnalysisReport, error) {
	def, paths, total, err := prepareAnalysis(program, decisionID, domains, opts)
	if err != nil {
		return nil, err
	}
	maxExamples := analysisMaxExamples(opts)
	report := &DecisionAnalysisReport{
		DecisionID:         decisionID,
		HitPolicy:          hitPolicyOf(def),
		Strategy:           def.Strategy,
		TotalCombinations:  total,
		DefaultEffect:      firstNonEmpty(def.Default, "deny"),
		HasExplicitDefault: def.Default != "" || metadataBool(def.Metadata, "explicit_default"),
		EffectCounts:       map[string]int{},
	}
	// Coverage in definition order, aggregated by rule ID.
	coverageIndex := map[string]int{}
	ruleByID := map[string]DecisionRule{}
	for _, rule := range def.Rules {
		if _, ok := coverageIndex[rule.ID]; !ok {
			coverageIndex[rule.ID] = len(report.Coverage)
			report.Coverage = append(report.Coverage, DecisionRuleCoverage{RuleID: rule.ID, Effect: rule.Effect})
			ruleByID[rule.ID] = rule
		}
	}
	engine := NewDecisionEngine(program, analysisEngineOptions(opts))
	err = forEachDomainInput(ctx, paths, domains, opts, func(input map[string]any) error {
		result, err := engine.EvaluateWithOptions(decisionID, input, DecisionEvaluateOptions{Explain: true})
		report.Evaluated++
		if err != nil {
			report.ErrorCount++
			if len(report.ErrorExamples) < maxExamples {
				report.ErrorExamples = append(report.ErrorExamples, err.Error())
			}
			return nil
		}
		report.EffectCounts[result.Effect]++
		matched, selected := traceRuleStatuses(result)
		for id := range matched {
			if i, ok := coverageIndex[id]; ok {
				report.Coverage[i].Matched++
			}
		}
		// Rule-set / effect-less rules apply immediately when matched;
		// the trace has no "selected" entry for them, so count a match
		// as applied for coverage purposes.
		applied := map[string]bool{}
		for id := range selected {
			applied[id] = true
		}
		for id := range matched {
			if rule, ok := ruleByID[id]; ok && (rule.Source == "rule_set" || rule.Effect == "") {
				applied[id] = true
			}
		}
		for id := range applied {
			if i, ok := coverageIndex[id]; ok {
				report.Coverage[i].Selected++
			}
		}
		if len(matched) == 0 {
			report.NoMatchCount++
		}
		if len(selected) == 0 {
			report.DefaultOnlyCount++
			if len(report.DefaultOnlyExamples) < maxExamples {
				report.DefaultOnlyExamples = append(report.DefaultOnlyExamples, cloneAnalysisInput(input))
			}
		}
		if conflict, ok := detectHitPolicyConflict(report.HitPolicy, matched, ruleByID); ok {
			report.ConflictCount++
			if len(report.Conflicts) < maxExamples {
				conflict.Input = cloneAnalysisInput(input)
				report.Conflicts = append(report.Conflicts, conflict)
			}
		}
		for _, d := range result.Diagnostics {
			if d.Severity == "error" {
				report.ErrorCount++
				if len(report.ErrorExamples) < maxExamples {
					report.ErrorExamples = append(report.ErrorExamples, d.Message)
				}
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	report.Complete = report.DefaultOnlyCount == 0
	for _, cov := range report.Coverage {
		if cov.Matched == 0 {
			report.UnreachableRules = append(report.UnreachableRules, cov.RuleID)
		} else if cov.Selected == 0 {
			report.UnselectedRules = append(report.UnselectedRules, cov.RuleID)
		}
	}
	return report, nil
}

// EquivalenceCheck evaluates base and candidate over the domain product
// and reports whether their effects agree on every input. The first
// disagreeing input (deterministic order) is returned as a counterexample
// that can be pasted into a regression test.
func EquivalenceCheck(base, candidate *DecisionProgram, decisionID string, domains map[string][]any) (*DecisionEquivalenceReport, error) {
	return EquivalenceCheckContext(context.Background(), base, candidate, decisionID, domains, nil)
}

// EquivalenceCheckWithOptions is EquivalenceCheck with explicit options.
func EquivalenceCheckWithOptions(base, candidate *DecisionProgram, decisionID string, domains map[string][]any, opts *DecisionAnalysisOptions) (*DecisionEquivalenceReport, error) {
	return EquivalenceCheckContext(context.Background(), base, candidate, decisionID, domains, opts)
}

// EquivalenceCheckContext is EquivalenceCheck with cancellation.
func EquivalenceCheckContext(ctx context.Context, base, candidate *DecisionProgram, decisionID string, domains map[string][]any, opts *DecisionAnalysisOptions) (*DecisionEquivalenceReport, error) {
	_, paths, total, err := prepareAnalysis(base, decisionID, domains, opts)
	if err != nil {
		return nil, err
	}
	if candidate == nil || candidate.Decisions[decisionID] == nil {
		return nil, fmt.Errorf("candidate program has no decision %q", decisionID)
	}
	report := &DecisionEquivalenceReport{DecisionID: decisionID, Equivalent: true, TotalCombinations: total}
	baseEngine := NewDecisionEngine(base, analysisEngineOptions(opts))
	candidateEngine := NewDecisionEngine(candidate, analysisEngineOptions(opts))
	evalOpts := DecisionEvaluateOptions{Explain: false}
	err = forEachDomainInput(ctx, paths, domains, opts, func(input map[string]any) error {
		baseResult, err := baseEngine.EvaluateWithOptions(decisionID, cloneAnalysisInput(input), evalOpts)
		if err != nil {
			return fmt.Errorf("base evaluation: %w", err)
		}
		candidateResult, err := candidateEngine.EvaluateWithOptions(decisionID, cloneAnalysisInput(input), evalOpts)
		if err != nil {
			return fmt.Errorf("candidate evaluation: %w", err)
		}
		report.Checked++
		if baseResult.Effect != candidateResult.Effect {
			report.Equivalent = false
			report.Counterexample = cloneAnalysisInput(input)
			report.BaseEffect = baseResult.Effect
			report.CandidateEffect = candidateResult.Effect
			report.BaseScore = baseResult.Score
			report.CandidateScore = candidateResult.Score
			return errStopAnalysis
		}
		return nil
	})
	if err != nil && err != errStopAnalysis {
		return nil, err
	}
	return report, nil
}

var errStopAnalysis = fmt.Errorf("analysis stopped early")

func prepareAnalysis(program *DecisionProgram, decisionID string, domains map[string][]any, opts *DecisionAnalysisOptions) (*DecisionDefinition, []string, int, error) {
	if program == nil {
		return nil, nil, 0, fmt.Errorf("nil decision program")
	}
	def := program.Decisions[decisionID]
	if def == nil {
		return nil, nil, 0, fmt.Errorf("unknown decision %q", decisionID)
	}
	paths := make([]string, 0, len(domains))
	for path := range domains {
		if strings.TrimSpace(path) == "" {
			return nil, nil, 0, fmt.Errorf("domain path must not be empty")
		}
		if len(domains[path]) == 0 {
			return nil, nil, 0, fmt.Errorf("domain %q has no candidate values", path)
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	max := DefaultMaxAnalysisCombinations
	if opts != nil && opts.MaxCombinations > 0 {
		max = opts.MaxCombinations
	}
	total := 1
	for _, path := range paths {
		n := len(domains[path])
		if total > max/n {
			return nil, nil, 0, fmt.Errorf("domain product exceeds the %d combination cap (path %q alone multiplies by %d); narrow the domains or raise MaxCombinations", max, path, n)
		}
		total *= n
	}
	return def, paths, total, nil
}

func analysisMaxExamples(opts *DecisionAnalysisOptions) int {
	if opts != nil && opts.MaxExamples > 0 {
		return opts.MaxExamples
	}
	return 10
}

func analysisEngineOptions(opts *DecisionAnalysisOptions) *Options {
	if opts != nil {
		return opts.Options
	}
	return nil
}

// forEachDomainInput visits the Cartesian product in deterministic order:
// paths sorted, values in declared order, last path varying fastest.
func forEachDomainInput(ctx context.Context, paths []string, domains map[string][]any, opts *DecisionAnalysisOptions, visit func(map[string]any) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	indexes := make([]int, len(paths))
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("decision analysis cancelled: %w", err)
		}
		input := map[string]any{}
		if opts != nil && opts.BaseInput != nil {
			input = cloneAnalysisInput(opts.BaseInput)
		}
		for i, path := range paths {
			setMapPath(input, path, deepCloneAny(domains[path][indexes[i]]))
		}
		if err := visit(input); err != nil {
			return err
		}
		// Advance the odometer.
		pos := len(paths) - 1
		for pos >= 0 {
			indexes[pos]++
			if indexes[pos] < len(domains[paths[pos]]) {
				break
			}
			indexes[pos] = 0
			pos--
		}
		if pos < 0 {
			return nil
		}
	}
}

func traceRuleStatuses(result *DecisionResult) (matched, selected map[string]bool) {
	matched = map[string]bool{}
	selected = map[string]bool{}
	for _, trace := range result.Explain {
		if trace.RuleID == "" {
			continue
		}
		switch trace.Status {
		case "matched":
			matched[trace.RuleID] = true
		case "selected":
			matched[trace.RuleID] = true
			selected[trace.RuleID] = true
		}
	}
	return matched, selected
}

func detectHitPolicyConflict(policy string, matched map[string]bool, ruleByID map[string]DecisionRule) (DecisionConflict, bool) {
	if policy != "unique" && policy != "any" {
		return DecisionConflict{}, false
	}
	// Only selectable rules (with an effect, not immediate rule-set
	// rules) participate in hit-policy conflicts.
	var ids []string
	effectsSeen := map[string]bool{}
	var effects []string
	for id := range matched {
		rule, ok := ruleByID[id]
		if !ok || rule.Effect == "" || rule.Source == "rule_set" {
			continue
		}
		ids = append(ids, id)
		if !effectsSeen[rule.Effect] {
			effectsSeen[rule.Effect] = true
			effects = append(effects, rule.Effect)
		}
	}
	sort.Strings(ids)
	sort.Strings(effects)
	switch policy {
	case "unique":
		if len(ids) > 1 {
			return DecisionConflict{Kind: "unique", RuleIDs: ids, Effects: effects}, true
		}
	case "any":
		if len(ids) > 1 && len(effects) > 1 {
			return DecisionConflict{Kind: "any", RuleIDs: ids, Effects: effects}, true
		}
	}
	return DecisionConflict{}, false
}

func metadataBool(metadata map[string]any, key string) bool {
	if metadata == nil {
		return false
	}
	b, _ := metadata[key].(bool)
	return b
}

func cloneAnalysisInput(input map[string]any) map[string]any {
	if input == nil {
		return map[string]any{}
	}
	cloned, _ := deepCloneAny(input).(map[string]any)
	if cloned == nil {
		return map[string]any{}
	}
	return cloned
}
