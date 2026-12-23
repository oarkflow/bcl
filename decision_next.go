package bcl

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sort"
	"strings"
	"sync"
)

// ErrDecisionBudgetExceeded is returned when an evaluation exceeds a caller
// supplied budget (DecisionEvaluateOptions.MaxRules / MaxCandidates, or a
// batch case limit).
var ErrDecisionBudgetExceeded = errors.New("decision evaluation budget exceeded")

// DecisionProgramHash returns the SHA-256 content hash of a program's
// decision-relevant content. Source spans, diagnostics and the normalized
// document are excluded, so the same decisions compiled from different paths
// hash identically. Map keys are marshaled in sorted order by encoding/json,
// and every slice here is built in a deterministic order.
func DecisionProgramHash(program *DecisionProgram) string {
	if program == nil {
		return ""
	}
	projection := map[string]any{
		"version":    program.Version,
		"modules":    program.Modules,
		"constants":  program.Constants,
		"schemas":    program.Schemas,
		"governance": program.Governance,
		"actions":    program.Actions,
		"templates":  program.RuleTemplates,
		"catalogs":   program.ReasonCodeCatalogs,
	}
	decisions := map[string]any{}
	for id, d := range program.Decisions {
		if d == nil {
			continue
		}
		rules := make([]any, 0, len(d.Rules))
		for _, rule := range d.Rules {
			rules = append(rules, map[string]any{
				"id": rule.ID, "effect": rule.Effect, "priority": rule.Priority,
				"phase": rule.Phase, "condition": rule.Condition, "then": rule.Then,
				"reason": rule.Reason, "reason_code": rule.ReasonCode,
				"tags": rule.Tags, "metadata": rule.Metadata,
				"source": rule.Source, "order": rule.Order,
			})
		}
		decisions[id] = map[string]any{
			"module": d.Module, "default": d.Default, "strategy": d.Strategy,
			"params": d.Params, "metadata": d.Metadata, "rules": rules,
		}
	}
	projection["decisions"] = decisions

	contracts := map[string]any{}
	for id, c := range program.Contracts {
		if c != nil {
			contracts[id] = map[string]any{"effects": c.Effects, "default": c.Default, "strategy": c.Strategy}
		}
	}
	projection["contracts"] = contracts

	rankings := map[string]any{}
	for id, r := range program.Rankings {
		if r == nil {
			continue
		}
		rankings[id] = map[string]any{
			"module": r.Module, "dataset": r.Dataset, "selection": r.Selection,
			"top_k": r.TopK, "tie_break": r.TieBreak,
			"priority_path": r.PriorityPath, "cost_path": r.CostPath,
			"rules": r.Rules, "scores": r.Scores,
		}
	}
	projection["rankings"] = rankings

	datasets := map[string]any{}
	for id, d := range program.Datasets {
		if d == nil {
			continue
		}
		datasets[id] = map[string]any{
			"module": d.Module, "adapter": d.Source.Adapter,
			"config": d.Source.Config, "records": d.Records,
		}
	}
	projection["datasets"] = datasets

	bundles := map[string]any{}
	for id, b := range program.Bundles {
		if b != nil {
			bundles[id] = map[string]any{"decisions": b.Decisions, "datasets": b.Datasets, "tests": b.Tests, "release": b.Release, "approval": b.Approval, "metadata": b.Metadata}
		}
	}
	projection["bundles"] = bundles

	releases := map[string]any{}
	for id, r := range program.Releases {
		if r != nil {
			releases[id] = map[string]any{"bundle": r.Bundle, "version": r.Version, "stage": r.Stage, "approval": r.Approval, "metadata": r.Metadata}
		}
	}
	projection["releases"] = releases

	gates := map[string]any{}
	for id, g := range program.Gates {
		if g != nil {
			gates[id] = map[string]any{
				"bundle": g.Bundle, "decision": g.Decision, "dataset": g.Dataset,
				"min_pass_rate": g.MinPassRate, "max_diagnostics": g.MaxDiagnostics,
				"no_default_only": g.NoDefaultOnly, "required_rules": g.RequiredRules,
				"forbid_transitions": g.ForbidTransitions, "metadata": g.Metadata,
			}
		}
	}
	projection["gates"] = gates

	payload, err := json.Marshal(projection)
	if err != nil {
		// Non-JSON values can only arrive via hand-built programs; fall back to
		// a Go-syntax rendering so a hash is still produced deterministically
		// for the common shapes.
		payload = []byte(fmt.Sprintf("%#v", projection))
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum[:])
}

// ComputeHash recomputes and stores the program content hash. Call it after
// building or mutating a program by hand; compiled programs already carry it.
// It is not safe to call concurrently with evaluation.
func (p *DecisionProgram) ComputeHash() string {
	if p == nil {
		return ""
	}
	p.Hash = DecisionProgramHash(p)
	return p.Hash
}

func (p *DecisionProgram) hash() string {
	if p == nil {
		return ""
	}
	if p.Hash != "" {
		return p.Hash
	}
	return DecisionProgramHash(p)
}

// ReleaseDecisionResult returns a result obtained from evaluation to the
// internal pool. The result and everything it references must not be used
// afterwards. Releasing is optional; it only reduces allocation in hot loops.
func ReleaseDecisionResult(result *DecisionResult) {
	if result == nil {
		return
	}
	result.Reset()
	decisionResultPool.Put(result)
}

// ---------------------------------------------------------------------------
// Hit-policy selection
// ---------------------------------------------------------------------------

// declarationOrder returns rules sorted by declaration order. Rules built by
// hand with no Order keep their input order (stable sort).
func declarationOrder(rules []DecisionRule) []DecisionRule {
	out := append([]DecisionRule(nil), rules...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Order != 0 && out[j].Order != 0 {
			return out[i].Order < out[j].Order
		}
		return false
	})
	return out
}

func priorityOrder(rules []DecisionRule) []DecisionRule {
	out := declarationOrder(rules)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority > out[j].Priority
	})
	return out
}

func outputPriorityOf(def *DecisionDefinition) []string {
	if def == nil || def.Metadata == nil {
		return nil
	}
	for _, key := range []string{"output_priority", "output_order", "priority_order"} {
		if xs := stringList(def.Metadata[key]); len(xs) > 0 {
			return xs
		}
	}
	return nil
}

func ruleEffect(rule DecisionRule) string {
	if rule.Effect != "" {
		return rule.Effect
	}
	return decisionEffectFromThen(rule.Then)
}

// selectDecisionRules applies the decision's hit policy / strategy to the
// matched selectable rules. It returns the rules to apply, in application
// order, plus any diagnostics (unique/any overlap violations select nothing,
// so the decision default stands and the diagnostic explains why).
func selectDecisionRules(def *DecisionDefinition, matched []DecisionRule) ([]DecisionRule, []Diagnostic) {
	if len(matched) == 0 {
		return nil, nil
	}
	policy := ""
	if def != nil && def.Metadata != nil {
		policy = normalizeHitPolicy(scalarString(def.Metadata["hit_policy"]))
	}
	strategy := ""
	if def != nil {
		strategy = def.Strategy
	}
	if policy == "" {
		policy = normalizeHitPolicy(strategy)
	}

	switch policy {
	case "unique":
		if len(matched) > 1 {
			return nil, []Diagnostic{{
				Severity: "error",
				Message: fmt.Sprintf("decision %q unique hit policy matched multiple rules: %s",
					defID(def), strings.Join(ruleIDs(declarationOrder(matched)), ", ")),
			}}
		}
		return matched, nil
	case "any":
		effect := ruleEffect(matched[0])
		for _, rule := range matched[1:] {
			if ruleEffect(rule) != effect {
				return nil, []Diagnostic{{
					Severity: "error",
					Message: fmt.Sprintf("decision %q any hit policy matched rules with different outputs %q/%q: %s",
						defID(def), effect, ruleEffect(rule), strings.Join(ruleIDs(declarationOrder(matched)), ", ")),
				}}
			}
		}
		return declarationOrder(matched)[:1], nil
	case "first":
		return declarationOrder(matched)[:1], nil
	case "priority":
		if order := outputPriorityOf(def); len(order) > 0 {
			rank := make(map[string]int, len(order))
			for i, effect := range order {
				rank[effect] = i
			}
			sorted := priorityOrder(matched)
			sort.SliceStable(sorted, func(i, j int) bool {
				ri, iok := rank[ruleEffect(sorted[i])]
				rj, jok := rank[ruleEffect(sorted[j])]
				if iok && jok {
					return ri < rj
				}
				return iok && !jok
			})
			return sorted[:1], nil
		}
		return priorityOrder(matched)[:1], nil
	case "collect", "collect_sum", "collect_min", "collect_max", "collect_count", "rule_order":
		return declarationOrder(matched), nil
	case "output_order":
		order := outputPriorityOf(def)
		if len(order) == 0 {
			return declarationOrder(matched), nil
		}
		rank := make(map[string]int, len(order))
		for i, effect := range order {
			rank[effect] = i
		}
		sorted := declarationOrder(matched)
		sort.SliceStable(sorted, func(i, j int) bool {
			ri, iok := rank[ruleEffect(sorted[i])]
			rj, jok := rank[ruleEffect(sorted[j])]
			if iok && jok {
				return ri < rj
			}
			return iok && !jok
		})
		return sorted, nil
	}

	// Legacy strategies.
	switch strategy {
	case "first_match":
		return declarationOrder(matched)[:1], nil
	case "highest_priority":
		return priorityOrder(matched)[:1], nil
	case "collect_all":
		// Preserve the historical application order (stored rule order).
		return append([]DecisionRule(nil), matched...), nil
	case "allow_overrides":
		for _, rule := range priorityOrder(matched) {
			if ruleEffect(rule) == "allow" {
				return []DecisionRule{rule}, nil
			}
		}
		return priorityOrder(matched)[:1], nil
	case "all_must_pass":
		for _, rule := range priorityOrder(matched) {
			if ruleEffect(rule) == "deny" {
				return []DecisionRule{rule}, nil
			}
		}
		ordered := priorityOrder(matched)
		return ordered[len(ordered)-1:], nil
	case "deny_overrides", "":
		for _, rule := range priorityOrder(matched) {
			if ruleEffect(rule) == "deny" {
				return []DecisionRule{rule}, nil
			}
		}
		return priorityOrder(matched)[:1], nil
	default:
		return nil, []Diagnostic{{
			Severity: "error",
			Message:  fmt.Sprintf("decision %q uses invalid strategy %q", defID(def), strategy),
		}}
	}
}

func defID(def *DecisionDefinition) string {
	if def == nil {
		return ""
	}
	return def.ID
}

func ruleIDs(rules []DecisionRule) []string {
	ids := make([]string, 0, len(rules))
	for _, rule := range rules {
		ids = append(ids, rule.ID)
	}
	return ids
}

// aggregateCollectScore folds per-rule score deltas for collect_* hit
// policies. base is the score before the selected rules were applied.
func aggregateCollectScore(policy string, base float64, deltas []float64) float64 {
	switch policy {
	case "collect_count":
		return base + float64(len(deltas))
	case "collect_min":
		if len(deltas) == 0 {
			return base
		}
		m := deltas[0]
		for _, d := range deltas[1:] {
			if d < m {
				m = d
			}
		}
		return base + m
	case "collect_max":
		if len(deltas) == 0 {
			return base
		}
		m := deltas[0]
		for _, d := range deltas[1:] {
			if d > m {
				m = d
			}
		}
		return base + m
	case "collect_sum":
		sum := base
		for _, d := range deltas {
			sum += d
		}
		return sum
	default:
		return base
	}
}

func hitPolicyOf(def *DecisionDefinition) string {
	if def == nil {
		return ""
	}
	if def.Metadata != nil {
		if policy := normalizeHitPolicy(scalarString(def.Metadata["hit_policy"])); policy != "" {
			return policy
		}
	}
	return normalizeHitPolicy(def.Strategy)
}

// ---------------------------------------------------------------------------
// Score expressions
// ---------------------------------------------------------------------------

// evalScoreExpression evaluates the right-hand side of a score assignment
// against the decision variables, with `score` bound to the current score so
// `score = score + bonus` works.
func evalScoreExpression(rhs string, vars map[string]any, current float64, opts *Options) (float64, error) {
	rhs = strings.TrimSpace(rhs)
	if rhs == "" {
		return 0, fmt.Errorf("score assignment requires an expression")
	}
	if n, ok := numericFloat(parseInlineNumber(rhs)); ok {
		return n, nil
	}
	evalVars := make(map[string]any, len(vars)+1)
	for k, v := range vars {
		evalVars[k] = v
	}
	evalVars["score"] = current
	value, err := EvalExpr(rhs, evalOptionsFrom(opts, evalVars))
	if err != nil {
		return 0, err
	}
	n, ok := numericFloat(value)
	if !ok {
		return 0, fmt.Errorf("score expression %q did not evaluate to a number (got %T)", rhs, value)
	}
	return n, nil
}

// applyScoreAssignment applies one `score += expr` / `-=` / `=` statement.
func applyScoreAssignment(result *DecisionResult, expr string, vars map[string]any, opts *Options) bool {
	expr = strings.TrimSpace(expr)
	if !strings.HasPrefix(expr, "score") {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(expr, "score"))
	var op, rhs string
	switch {
	case strings.HasPrefix(rest, "+="):
		op, rhs = "+=", rest[2:]
	case strings.HasPrefix(rest, "-="):
		op, rhs = "-=", rest[2:]
	case strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "=="):
		op, rhs = "=", rest[1:]
	default:
		return false
	}
	value, err := evalScoreExpression(rhs, vars, result.Score, opts)
	if err != nil {
		result.Diagnostics = append(result.Diagnostics, Diagnostic{
			Severity: "error",
			Message:  fmt.Sprintf("score assignment %q failed: %v", expr, err),
		})
		return true
	}
	switch op {
	case "+=":
		result.Score += value
	case "-=":
		result.Score -= value
	case "=":
		result.Score = value
	}
	return true
}

// ---------------------------------------------------------------------------
// Context, budget, parallel and streaming evaluation
// ---------------------------------------------------------------------------

// EvaluateDecisionContext evaluates one decision honoring ctx cancellation
// between rules and ranking candidates.
func EvaluateDecisionContext(ctx context.Context, program *DecisionProgram, decision string, input map[string]any, opts *Options) (*DecisionResult, error) {
	verbose := opts != nil && opts.Verbose
	return evaluateDecisionContextInternal(ctx, program, decision, input, opts,
		DecisionEvaluateOptions{Explain: true, ValidateInput: true, Verbose: verbose}, nil)
}

// EvaluateContext is EvaluateWithOptions with cancellation and budgets.
func (e *DecisionEngine) EvaluateContext(ctx context.Context, decisionID string, input map[string]any) (*DecisionResult, error) {
	if e == nil {
		return nil, fmt.Errorf("nil decision engine")
	}
	return e.EvaluateContextWithOptions(ctx, decisionID, input, e.EvaluateOptions)
}

func (e *DecisionEngine) EvaluateContextWithOptions(ctx context.Context, decisionID string, input map[string]any, evalOpts DecisionEvaluateOptions) (*DecisionResult, error) {
	if e == nil {
		return nil, fmt.Errorf("nil decision engine")
	}
	return evaluateDecisionContextInternal(ctx, e.Program, decisionID, input, e.Options, evalOpts, nil)
}

// DecisionBatchOptions controls batch evaluation.
type DecisionBatchOptions struct {
	// Workers bounds parallel case evaluation. Values <= 1 evaluate
	// sequentially. Results are always aggregated in case order, so reports
	// are deterministic regardless of worker count. Action handlers and host
	// functions must be safe for concurrent use when Workers > 1.
	Workers int
	// MaxCases bounds the batch size. Zero means no bound.
	MaxCases      int
	Explain       bool
	ValidateInput bool
}

// EvaluateDecisionBatchContext evaluates cases sequentially with cancellation
// between cases.
func EvaluateDecisionBatchContext(ctx context.Context, program *DecisionProgram, decisionID string, cases []DecisionBatchCase, opts *Options) (*DecisionBatchReport, error) {
	return evaluateDecisionBatchWithOptions(ctx, program, decisionID, cases, opts,
		DecisionBatchOptions{Explain: true, ValidateInput: true})
}

// EvaluateDecisionBatchParallel evaluates cases with a bounded worker pool and
// returns a report identical in shape and ordering to the sequential batch.
func EvaluateDecisionBatchParallel(ctx context.Context, program *DecisionProgram, decisionID string, cases []DecisionBatchCase, opts *Options, workers int) (*DecisionBatchReport, error) {
	return evaluateDecisionBatchWithOptions(ctx, program, decisionID, cases, opts,
		DecisionBatchOptions{Workers: workers, Explain: true, ValidateInput: true})
}

// EvaluateDecisionBatchWithOptions evaluates a batch with explicit worker and
// case-budget controls. Results are ordered by case regardless of workers.
func EvaluateDecisionBatchWithOptions(ctx context.Context, program *DecisionProgram, decisionID string, cases []DecisionBatchCase, opts *Options, batchOpts DecisionBatchOptions) (*DecisionBatchReport, error) {
	return evaluateDecisionBatchWithOptions(ctx, program, decisionID, cases, opts, batchOpts)
}

func evaluateDecisionBatchWithOptions(ctx context.Context, program *DecisionProgram, decisionID string, cases []DecisionBatchCase, opts *Options, batchOpts DecisionBatchOptions) (*DecisionBatchReport, error) {
	if program == nil {
		return nil, fmt.Errorf("nil decision program")
	}
	if decisionID == "" {
		return nil, fmt.Errorf("missing decision id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if batchOpts.MaxCases > 0 && len(cases) > batchOpts.MaxCases {
		return nil, fmt.Errorf("%w: batch has %d cases, limit is %d", ErrDecisionBudgetExceeded, len(cases), batchOpts.MaxCases)
	}
	verbose := opts != nil && opts.Verbose
	evalOpts := DecisionEvaluateOptions{
		Explain:       batchOpts.Explain,
		ValidateInput: batchOpts.ValidateInput,
		Verbose:       verbose,
	}
	// Batch aggregation needs the explain trace for rule hit counts even when
	// the caller does not want it retained; it is stripped after aggregation
	// unless verbose, matching the historical batch behaviour.
	evalOpts.Explain = true

	results := make([]DecisionBatchCaseResult, len(cases))
	workers := batchOpts.Workers
	if workers <= 1 || len(cases) <= 1 {
		for i, c := range cases {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("decision batch cancelled: %w", err)
			}
			results[i] = evaluateDecisionBatchCase(ctx, program, decisionID, batchCaseID(c, i), c, opts, evalOpts)
		}
	} else {
		if workers > len(cases) {
			workers = len(cases)
		}
		jobs := make(chan int)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					results[i] = evaluateDecisionBatchCase(ctx, program, decisionID, batchCaseID(cases[i], i), cases[i], opts, evalOpts)
				}
			}()
		}
	feed:
		for i := range cases {
			select {
			case <-ctx.Done():
				break feed
			case jobs <- i:
			}
		}
		close(jobs)
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("decision batch cancelled: %w", err)
		}
	}

	report := &DecisionBatchReport{
		DecisionID:         decisionID,
		EffectCounts:       map[string]int{},
		RuleHitCounts:      map[string]int{},
		MatchedRuleCounts:  map[string]int{},
		SelectedRuleCounts: map[string]int{},
	}
	for _, cr := range results {
		aggregateDecisionBatchCase(report, cr, verbose)
	}
	report.HitRules = sortedMapKeys(report.RuleHitCounts)
	report.UnhitRules = decisionUnhitRules(program, decisionID, report.RuleHitCounts)
	return report, nil
}

func batchCaseID(c DecisionBatchCase, i int) string {
	if c.ID != "" {
		return c.ID
	}
	return fmt.Sprintf("case-%d", i+1)
}

func evaluateDecisionBatchCase(ctx context.Context, program *DecisionProgram, decisionID, id string, c DecisionBatchCase, opts *Options, evalOpts DecisionEvaluateOptions) DecisionBatchCaseResult {
	result, err := evaluateDecisionContextInternal(ctx, program, decisionID, c.Input, opts, evalOpts, nil)
	cr := DecisionBatchCaseResult{ID: id, Result: result, Passed: true}
	if err != nil {
		cr.Passed = false
		cr.Diagnostics = append(cr.Diagnostics, Diagnostic{Severity: "error", Message: err.Error()})
		return cr
	}
	cr.DefaultOnly = result.PolicyID == ""
	cr.Diagnostics = append(cr.Diagnostics, result.Diagnostics...)
	if !decisionBatchExpectationPassed(result, c.Expect, &cr.Diagnostics) || len(result.Diagnostics) > 0 {
		cr.Passed = false
	}
	return cr
}

func aggregateDecisionBatchCase(report *DecisionBatchReport, cr DecisionBatchCaseResult, verbose bool) {
	if cr.Result == nil {
		report.FailedCount++
		report.Diagnostics = append(report.Diagnostics, cr.Diagnostics...)
		report.Cases = append(report.Cases, cr)
		return
	}
	result := cr.Result
	report.EffectCounts[result.Effect]++
	for _, step := range result.Explain {
		if step.RuleID == "" {
			continue
		}
		switch step.Status {
		case "matched":
			report.MatchedRuleCounts[step.RuleID]++
			report.RuleHitCounts[step.RuleID]++
		case "selected":
			report.SelectedRuleCounts[step.RuleID]++
			report.RuleHitCounts[step.RuleID]++
		}
	}
	if cr.DefaultOnly {
		report.DefaultOnlyCount++
		report.DefaultOnlyCases = append(report.DefaultOnlyCases, cr.ID)
	}
	if !cr.Passed {
		report.FailedCount++
	}
	if !verbose {
		result.Trace = nil
		result.Explain = nil
		result.ExplainGraph = nil
	}
	report.Diagnostics = append(report.Diagnostics, cr.Diagnostics...)
	report.Cases = append(report.Cases, cr)
}

// EvaluateDecisionBatchStream yields case results one at a time without
// retaining the whole batch. Stopping iteration stops evaluation.
func EvaluateDecisionBatchStream(ctx context.Context, program *DecisionProgram, decisionID string, cases []DecisionBatchCase, opts *Options) iter.Seq2[DecisionBatchCaseResult, error] {
	return func(yield func(DecisionBatchCaseResult, error) bool) {
		if program == nil {
			yield(DecisionBatchCaseResult{}, fmt.Errorf("nil decision program"))
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		verbose := opts != nil && opts.Verbose
		evalOpts := DecisionEvaluateOptions{Explain: true, ValidateInput: true, Verbose: verbose}
		for i, c := range cases {
			if err := ctx.Err(); err != nil {
				yield(DecisionBatchCaseResult{}, fmt.Errorf("decision batch cancelled: %w", err))
				return
			}
			cr := evaluateDecisionBatchCase(ctx, program, decisionID, batchCaseID(c, i), c, opts, evalOpts)
			if !yield(cr, nil) {
				return
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Gates with a base program (forbid_transitions)
// ---------------------------------------------------------------------------

// EvaluateDecisionGatesContext is EvaluateDecisionGates with cancellation.
func EvaluateDecisionGatesContext(ctx context.Context, program *DecisionProgram, bundleID string, opts *Options) (*DecisionGateReport, error) {
	return evaluateDecisionGatesInternal(ctx, nil, program, bundleID, opts)
}

// EvaluateDecisionGatesWithBase evaluates the candidate program's gates and
// enforces forbid_transitions against the base program evaluated on the same
// dataset cases. A gate that declares forbid_transitions but is evaluated
// without a base fails, rather than silently skipping the check.
func EvaluateDecisionGatesWithBase(ctx context.Context, base, candidate *DecisionProgram, bundleID string, opts *Options) (*DecisionGateReport, error) {
	if candidate == nil {
		return nil, fmt.Errorf("nil candidate decision program")
	}
	return evaluateDecisionGatesInternal(ctx, base, candidate, bundleID, opts)
}

// CheckForbiddenTransitions reports diagnostics for every compare case whose
// effect transition is forbidden. Transitions are written "allow->deny"
// (spaces optional).
func CheckForbiddenTransitions(report *DecisionCompareReport, transitions []string) []Diagnostic {
	if report == nil || len(transitions) == 0 {
		return nil
	}
	forbidden := map[string]bool{}
	for _, t := range transitions {
		if norm := normalizeTransition(t); norm != "" {
			forbidden[norm] = true
		}
	}
	var diags []Diagnostic
	for _, c := range report.Cases {
		if c.EffectTransition == "" {
			continue
		}
		if forbidden[normalizeTransition(c.EffectTransition)] {
			diags = append(diags, Diagnostic{
				Severity: "error",
				Message:  fmt.Sprintf("case %q has forbidden transition %s", c.ID, c.EffectTransition),
			})
		}
	}
	return diags
}

func normalizeTransition(t string) string {
	t = strings.TrimSpace(t)
	t = strings.ReplaceAll(t, " ", "")
	t = strings.ReplaceAll(t, ":", "->")
	return t
}

// CompareDecisionBatchContext is CompareDecisionBatch with cancellation.
func CompareDecisionBatchContext(ctx context.Context, base, candidate *DecisionProgram, decisionID string, cases []DecisionBatchCase, opts *Options) (*DecisionCompareReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	compareCases := make([]DecisionBatchCase, 0, len(cases))
	for _, c := range cases {
		compareCases = append(compareCases, DecisionBatchCase{ID: c.ID, Input: c.Input})
	}
	baseReport, err := EvaluateDecisionBatchContext(ctx, base, decisionID, compareCases, opts)
	if err != nil {
		return nil, err
	}
	candidateReport, err := EvaluateDecisionBatchContext(ctx, candidate, decisionID, compareCases, opts)
	if err != nil {
		return nil, err
	}
	return compareBatchReports(decisionID, baseReport, candidateReport), nil
}

func compareBatchReports(decisionID string, baseReport, candidateReport *DecisionBatchReport) *DecisionCompareReport {
	report := &DecisionCompareReport{
		DecisionID:        decisionID,
		EffectTransitions: map[string]int{},
		BaseReport:        baseReport,
		CandidateReport:   candidateReport,
	}
	max := len(baseReport.Cases)
	if len(candidateReport.Cases) > max {
		max = len(candidateReport.Cases)
	}
	for i := 0; i < max; i++ {
		var baseCase, candCase DecisionBatchCaseResult
		if i < len(baseReport.Cases) {
			baseCase = baseReport.Cases[i]
		}
		if i < len(candidateReport.Cases) {
			candCase = candidateReport.Cases[i]
		}
		id := firstNonEmpty(baseCase.ID, candCase.ID, fmt.Sprintf("case-%d", i+1))
		cc := DecisionCompareCase{ID: id, Base: baseCase.Result, Candidate: candCase.Result}
		if baseCase.Result != nil && candCase.Result != nil {
			cc.EffectTransition = baseCase.Result.Effect + "->" + candCase.Result.Effect
			cc.PolicyChanged = baseCase.Result.PolicyID != candCase.Result.PolicyID
			cc.DiagnosticsDelta = len(candCase.Result.Diagnostics) - len(baseCase.Result.Diagnostics)
			cc.Changed = baseCase.Result.Effect != candCase.Result.Effect || cc.PolicyChanged || cc.DiagnosticsDelta != 0
			if cc.Changed {
				report.ChangedCases = append(report.ChangedCases, id)
				report.EffectTransitions[cc.EffectTransition]++
			}
			if cc.PolicyChanged {
				report.PolicyChanges++
			}
		} else {
			cc.Changed = true
			report.ChangedCases = append(report.ChangedCases, id)
		}
		cc.Diagnostics = append(cc.Diagnostics, baseCase.Diagnostics...)
		cc.Diagnostics = append(cc.Diagnostics, candCase.Diagnostics...)
		report.Diagnostics = append(report.Diagnostics, cc.Diagnostics...)
		report.Cases = append(report.Cases, cc)
	}
	return report
}

// ---------------------------------------------------------------------------
// Counterfactual verification helpers
// ---------------------------------------------------------------------------

// immutableDecisionFields collects field paths that counterfactuals must not
// suggest changing: decision metadata, input declarations, and schema fields
// marked immutable/read_only.
func immutableDecisionFields(program *DecisionProgram, decisionID string, input map[string]any) map[string]bool {
	out := map[string]bool{}
	add := func(v any) {
		for _, path := range stringList(v) {
			out[strings.TrimSpace(path)] = true
		}
	}
	if input != nil {
		add(input["immutable_fields"])
		add(input["_immutable"])
		add(input["immutable"])
	}
	if program == nil {
		return out
	}
	if def := program.Decisions[decisionID]; def != nil && def.Metadata != nil {
		add(def.Metadata["immutable_fields"])
		add(def.Metadata["immutable"])
	}
	for path, field := range flattenSchemaFields(program.Schemas[decisionID]) {
		if boolValue(field["immutable"]) || boolValue(field["read_only"]) || boolValue(field["readonly"]) {
			out[path] = true
		}
	}
	return out
}

func isImmutablePath(path string, immutable map[string]bool) bool {
	for prefix := range immutable {
		if path == prefix || strings.HasPrefix(path, prefix+".") {
			return true
		}
	}
	return false
}

func deepCloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = deepCloneAny(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCloneAny(item)
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCloneAny(item)
		}
		return out
	default:
		return v
	}
}

func setMapPath(m map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	cur := m
	for i, part := range parts {
		if i == len(parts)-1 {
			cur[part] = value
			return
		}
		next, ok := cur[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[part] = next
		}
		cur = next
	}
}

// verifyCounterfactual re-evaluates the decision with the suggested change
// applied to a deep copy of the input and reports whether the effect flips.
func verifyCounterfactual(ctx context.Context, program *DecisionProgram, decisionID string, input map[string]any, suggestion DecisionCounterfactual, originalEffect string, opts *Options) bool {
	cloned, _ := deepCloneAny(input).(map[string]any)
	if cloned == nil {
		cloned = map[string]any{}
	}
	setMapPath(cloned, suggestion.Path, suggestion.Target)
	result, err := evaluateDecisionContextInternal(ctx, program, decisionID, cloned, opts,
		DecisionEvaluateOptions{Explain: false, ValidateInput: false}, nil)
	if err != nil || result == nil {
		return false
	}
	return result.Effect != originalEffect
}
