package bcl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func compileNext(t *testing.T, src string) *DecisionProgram {
	t.Helper()
	doc, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, src)
	}
	prog, err := CompileDecisionDocument(doc, nil)
	if err != nil {
		t.Fatalf("compile: %v\n%s", err, src)
	}
	return prog
}

func evalNext(t *testing.T, prog *DecisionProgram, id string, input map[string]any) *DecisionResult {
	t.Helper()
	res, err := EvaluateDecision(prog, id, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func diagContains(res *DecisionResult, sub string) bool {
	for _, d := range res.Diagnostics {
		if strings.Contains(d.Message, sub) {
			return true
		}
	}
	return false
}

const hitTable = `
decision_table "d" {
  hit_policy %s
  %s
  default deny
  row "r1" { when { x > 0 } then {
    decision "%s"
    score += %s
  } }
  row "r2" { when { x > 0 } then {
    decision "%s"
    score += %s
  } }
}
`

func TestDecisionNextHitPolicies(t *testing.T) {
	// first = declaration order even when the later rule has higher priority.
	prog := compileNext(t, `
decision_table "d" {
  hit_policy first
  default deny
  row "declared-first" { priority 1 when { x > 0 } then { decision "allow" } }
  row "higher-priority" { priority 99 when { x > 0 } then { decision "review" } }
}`)
	if res := evalNext(t, prog, "d", map[string]any{"x": 1}); res.Effect != "allow" {
		t.Fatalf("first: got %q want allow", res.Effect)
	}
	// priority without output priority = highest rule priority.
	prog = compileNext(t, strings.Replace(`
decision_table "d" {
  hit_policy first
  default deny
  row "declared-first" { priority 1 when { x > 0 } then { decision "allow" } }
  row "higher-priority" { priority 99 when { x > 0 } then { decision "review" } }
}`, "hit_policy first", "hit_policy priority", 1))
	if res := evalNext(t, prog, "d", map[string]any{"x": 1}); res.Effect != "review" {
		t.Fatalf("priority: got %q want review", res.Effect)
	}
	// priority with declared output priority wins over rule priority.
	prog = compileNext(t, `
decision_table "d" {
  hit_policy priority
  output_priority [deny, allow]
  default review
  row "allow-row" { priority 99 when { x > 0 } then { decision "allow" } }
  row "deny-row" { priority 1 when { x > 0 } then { decision "deny" } }
}`)
	if res := evalNext(t, prog, "d", map[string]any{"x": 1}); res.Effect != "deny" {
		t.Fatalf("priority+output_priority: got %q want deny", res.Effect)
	}
	// unique overlap = error diagnostic, default stands.
	prog = compileNext(t, fmt.Sprintf(hitTable, "unique", "", "allow", "1", "deny", "2"))
	res := evalNext(t, prog, "d", map[string]any{"x": 1})
	if res.Effect != "deny" || !diagContains(res, "unique hit policy") {
		t.Fatalf("unique overlap: effect=%q diags=%v", res.Effect, res.Diagnostics)
	}
	// any: agreement selects, disagreement errors.
	prog = compileNext(t, fmt.Sprintf(hitTable, "any", "", "allow", "1", "allow", "2"))
	if res := evalNext(t, prog, "d", map[string]any{"x": 1}); res.Effect != "allow" || len(res.Diagnostics) != 0 {
		t.Fatalf("any agree: effect=%q diags=%v", res.Effect, res.Diagnostics)
	}
	prog = compileNext(t, fmt.Sprintf(hitTable, "any", "", "allow", "1", "deny", "2"))
	res = evalNext(t, prog, "d", map[string]any{"x": 1})
	if res.Effect != "deny" || !diagContains(res, "any hit policy") {
		t.Fatalf("any disagree: effect=%q diags=%v", res.Effect, res.Diagnostics)
	}
	// collect family aggregates score deltas; last applied effect stands.
	for policy, want := range map[string]float64{
		"collect": 12, "collect_sum": 12, "collect_min": 5, "collect_max": 7, "collect_count": 2, "rule_order": 12,
	} {
		prog = compileNext(t, fmt.Sprintf(hitTable, policy, "", "allow", "5", "review", "7"))
		res = evalNext(t, prog, "d", map[string]any{"x": 1})
		if res.Score != want {
			t.Fatalf("%s: score=%v want %v", policy, res.Score, want)
		}
		if res.Effect != "review" {
			t.Fatalf("%s: effect=%q want review (declaration order)", policy, res.Effect)
		}
	}
	// output_order applies in declared output order: deny first, allow last.
	prog = compileNext(t, fmt.Sprintf(hitTable, "output_order", "output_priority [deny, allow]", "allow", "5", "deny", "7"))
	res = evalNext(t, prog, "d", map[string]any{"x": 1})
	if res.Effect != "allow" || res.Score != 12 {
		t.Fatalf("output_order: effect=%q score=%v want allow/12", res.Effect, res.Score)
	}
	// Aliases still work.
	prog = compileNext(t, fmt.Sprintf(hitTable, "c_sum", "", "allow", "5", "review", "7"))
	if res := evalNext(t, prog, "d", map[string]any{"x": 1}); res.Score != 12 {
		t.Fatalf("c_sum alias: score=%v want 12", res.Score)
	}
}

func TestDecisionNextScoreExpressions(t *testing.T) {
	prog := compileNext(t, `
rule_set "d" {
  default deny
  rule "a" { when { x > 0 } then { score += x * 2 + 1 } }
  rule "b" { when { x > 0 } then { score -= x } }
  rule "c" { when { bonus > 0 } then { score = score + bonus } }
}`)
	res := evalNext(t, prog, "d", map[string]any{"x": 10, "bonus": 5})
	if res.Score != 16 { // (10*2+1) - 10 + 5
		t.Fatalf("score=%v want 16 diags=%v", res.Score, res.Diagnostics)
	}
	prog = compileNext(t, `
rule_set "d" {
  default deny
  rule "a" { when { x > 0 } then { score = x + 100 } }
}`)
	if res := evalNext(t, prog, "d", map[string]any{"x": 3}); res.Score != 103 {
		t.Fatalf("score assign: %v want 103", res.Score)
	}
	// Non-numeric score expression is a diagnostic, not a silent zero.
	prog = compileNext(t, `
rule_set "d" {
  default deny
  rule "a" { when { x > 0 } then { score += name } }
}`)
	res = evalNext(t, prog, "d", map[string]any{"x": 1, "name": "abc"})
	if !diagContains(res, "score") {
		t.Fatalf("expected score diagnostic, got %v", res.Diagnostics)
	}
}

const rankingSrc = `
decision_table "route" {
  default allow
  row "ok" { when { true } then { decision "allow" } }
}
ranking "route" {
  selection %s
  %s
  score "quality" { metric "provider.quality" weight 1 %s }
}
`

func rankingInput() map[string]any {
	return map[string]any{"candidates": []any{
		map[string]any{"id": "a", "quality": 10, "cost": 5},
		map[string]any{"id": "b", "quality": 20, "cost": 9},
		map[string]any{"id": "c", "quality": 20, "cost": 3},
	}}
}

func TestDecisionNextRankingTopKAndTieBreak(t *testing.T) {
	prog := compileNext(t, fmt.Sprintf(rankingSrc, "top_2", `tie_break ["cost asc", "id asc"]`, ""))
	res := evalNext(t, prog, "route", rankingInput())
	if len(res.Ranks) != 2 {
		t.Fatalf("top_2 ranks=%d want 2 (%+v)", len(res.Ranks), res.Ranks)
	}
	// b and c tie on quality; cheaper c wins the tie-break.
	if res.Ranks[0].ID != "c" || res.Ranks[1].ID != "b" || res.Rank.ID != "c" {
		t.Fatalf("tie-break order: %+v", res.Ranks)
	}
	// Deterministic across runs.
	for i := 0; i < 5; i++ {
		again := evalNext(t, prog, "route", rankingInput())
		if again.Ranks[0].ID != "c" || again.Ranks[1].ID != "b" {
			t.Fatalf("nondeterministic ranking: %+v", again.Ranks)
		}
	}
	// Default selection stays best-only.
	prog = compileNext(t, fmt.Sprintf(rankingSrc, "best", "", ""))
	res = evalNext(t, prog, "route", rankingInput())
	if len(res.Ranks) != 1 || res.Rank == nil {
		t.Fatalf("best: ranks=%+v", res.Ranks)
	}
}

func TestDecisionNextRankingNormalize(t *testing.T) {
	// Declared-range min_max clamps: quality 10/20/20 over [0,10] -> 1,1,1.
	prog := compileNext(t, fmt.Sprintf(rankingSrc, "top_3", `tie_break ["cost asc"] explain_per_metric true`, "normalize 0 10"))
	res := evalNext(t, prog, "route", rankingInput())
	for _, rank := range res.Ranks {
		if rank.Score != 1 {
			t.Fatalf("declared min_max score=%v want 1 (%+v)", rank.Score, rank)
		}
		if len(rank.Explanation) != 1 || rank.Explanation[0].Mode != "min_max" || rank.Explanation[0].Normalized != 1 {
			t.Fatalf("per-metric explanation missing/wrong: %+v", rank.Explanation)
		}
	}
	// Candidate-relative min_max: 10->0, 20->1.
	prog = compileNext(t, fmt.Sprintf(rankingSrc, "top_3", "", "normalize min_max"))
	res = evalNext(t, prog, "route", rankingInput())
	if res.Ranks[2].ID != "a" || res.Ranks[2].Score != 0 || res.Ranks[0].Score != 1 {
		t.Fatalf("relative min_max: %+v", res.Ranks)
	}
	// z_score: mean 16.67, std 4.71 -> a=-1.414, b/c=0.707.
	prog = compileNext(t, fmt.Sprintf(rankingSrc, "top_3", "", "normalize z_score"))
	res = evalNext(t, prog, "route", rankingInput())
	if res.Ranks[2].ID != "a" || res.Ranks[2].Score > -1.4 || res.Ranks[2].Score < -1.43 {
		t.Fatalf("z_score: %+v", res.Ranks)
	}
}

func TestDecisionNextDuplicateIDs(t *testing.T) {
	cases := map[string]string{
		"decision_table": `
decision_table "d" { default deny row "a" { when { true } then { decision "allow" } } }
decision_table "d" { default allow row "b" { when { true } then { decision "deny" } } }`,
		"ranking": `
decision_table "d" { default deny row "a" { when { true } then { decision "allow" } } }
ranking "d" { selection best }
ranking "d" { selection top_2 }`,
		"dataset": `
dataset "data" { record "1" { x 1 } }
dataset "data" { record "2" { x 2 } }
decision_table "d" { default deny row "a" { when { true } then { decision "allow" } } }`,
		"decision_bundle": `
decision_table "d" { default deny row "a" { when { true } then { decision "allow" } } }
decision_bundle "b" { decisions ["d"] }
decision_bundle "b" { decisions ["d"] }`,
	}
	for kind, src := range cases {
		doc, err := Parse([]byte(src))
		if err != nil {
			t.Fatalf("%s parse: %v", kind, err)
		}
		prog, err := CompileDecisionDocument(doc, nil)
		found := err != nil && strings.Contains(err.Error(), "duplicate")
		if prog != nil {
			for _, d := range prog.Diagnostics {
				if strings.Contains(d.Message, "duplicate "+kind) {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("%s: duplicate id not diagnosed (err=%v prog=%+v)", kind, err, prog)
		}
	}
	// Complementary blocks sharing a decision id still merge.
	prog := compileNext(t, `
decision_table "d" { default deny row "a" { when { x > 0 } then { decision "allow" } } }
rule_set "d" { rule "s" { when { x > 0 } then { score += 3 } } }`)
	res := evalNext(t, prog, "d", map[string]any{"x": 1})
	if res.Effect != "allow" || res.Score != 3 {
		t.Fatalf("complementary merge: %+v", res)
	}
}

func TestDecisionNextGateForbidTransitions(t *testing.T) {
	base := compileNext(t, `
dataset "cases" { record "c1" { x 1 } record "c2" { x 0 } }
decision_table "d" { default deny row "a" { when { x > 0 } then { decision "allow" } } }`)
	candidate := compileNext(t, `
dataset "cases" { record "c1" { x 1 } record "c2" { x 0 } }
decision_table "d" { default deny row "a" { when { x > 100 } then { decision "allow" } } }
gate "no-regression" { decision "d" dataset "cases" forbid_transitions ["allow->deny"] }`)
	report, err := EvaluateDecisionGatesWithBase(context.Background(), base, candidate, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed {
		t.Fatalf("forbidden allow->deny transition passed: %+v", report)
	}
	found := false
	for _, d := range report.Diagnostics {
		if strings.Contains(d.Message, "forbidden transition allow->deny") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing forbidden transition diagnostic: %v", report.Diagnostics)
	}
	// Without a base the gate must fail loudly, not silently skip.
	report, err = EvaluateDecisionGates(candidate, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed {
		t.Fatalf("forbid_transitions without base passed silently")
	}
	// Same program as base: no transition, gate passes.
	report, err = EvaluateDecisionGatesWithBase(context.Background(), candidate, candidate, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Passed {
		t.Fatalf("identical base/candidate gate failed: %+v", report.Diagnostics)
	}
}

func TestDecisionNextContextBudgetParallelStream(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("decision_table \"d\" {\n default deny\n")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, " row \"r%d\" { when { x > %d } then { decision \"allow\" } }\n", i, i)
	}
	sb.WriteString("}")
	prog := compileNext(t, sb.String())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := EvaluateDecisionContext(ctx, prog, "d", map[string]any{"x": 1}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: err=%v", err)
	}
	engine := NewDecisionEngine(prog, nil)
	if _, err := engine.EvaluateContextWithOptions(context.Background(), "d", map[string]any{"x": 1}, DecisionEvaluateOptions{MaxRules: 5}); !errors.Is(err, ErrDecisionBudgetExceeded) {
		t.Fatalf("max rules budget: err=%v", err)
	}

	cases := make([]DecisionBatchCase, 40)
	for i := range cases {
		cases[i] = DecisionBatchCase{ID: fmt.Sprintf("case-%d", i), Input: map[string]any{"x": i}}
	}
	seq, err := EvaluateDecisionBatchContext(context.Background(), prog, "d", cases, nil)
	if err != nil {
		t.Fatal(err)
	}
	par, err := EvaluateDecisionBatchParallel(context.Background(), prog, "d", cases, nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(seq.Cases) != len(par.Cases) || seq.EffectCounts["allow"] != par.EffectCounts["allow"] || seq.EffectCounts["deny"] != par.EffectCounts["deny"] {
		t.Fatalf("parallel mismatch: seq=%+v par=%+v", seq, par)
	}
	for i := range seq.Cases {
		if seq.Cases[i].ID != par.Cases[i].ID || seq.Cases[i].Result.Effect != par.Cases[i].Result.Effect {
			t.Fatalf("parallel order mismatch at %d: %s vs %s", i, seq.Cases[i].ID, par.Cases[i].ID)
		}
	}
	if _, err := EvaluateDecisionBatchWithOptions(context.Background(), prog, "d", cases, nil, DecisionBatchOptions{MaxCases: 3}); !errors.Is(err, ErrDecisionBudgetExceeded) {
		t.Fatalf("max cases budget: err=%v", err)
	}
	count := 0
	for caseResult, err := range EvaluateDecisionBatchStream(context.Background(), prog, "d", cases, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if caseResult.ID != cases[count].ID {
			t.Fatalf("stream order: %s want %s", caseResult.ID, cases[count].ID)
		}
		count++
		if count == 3 {
			break
		}
	}
	if count != 3 {
		t.Fatalf("stream yielded %d", count)
	}
}

func TestDecisionNextCounterfactualVerified(t *testing.T) {
	prog := compileNext(t, `
decision_table "d" {
  hit_policy first
  default deny
  row "needs-both" { when { x > 10 && y > 10 } then { decision "allow" } }
  row "needs-x" { when { x > 5 } then { decision "review" } }
}`)
	input := map[string]any{"x": 0, "y": 0}
	res, err := CounterfactualDecision(prog, "d", input, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Counterfactuals) == 0 {
		t.Fatalf("expected a verified counterfactual")
	}
	for _, cf := range res.Counterfactuals {
		changed := map[string]any{"x": input["x"], "y": input["y"]}
		changed[cf.Path] = cf.Target
		after := evalNext(t, prog, "d", changed)
		if after.Effect == res.Effect {
			t.Fatalf("unverified counterfactual returned: %+v", cf)
		}
	}
	if input["x"] != 0 || input["y"] != 0 {
		t.Fatalf("input mutated: %v", input)
	}
	// Immutable fields are never suggested.
	res, err = CounterfactualDecision(prog, "d", map[string]any{"x": 0, "y": 0, "immutable_fields": []any{"x", "y"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Counterfactuals) != 0 {
		t.Fatalf("immutable fields suggested: %+v", res.Counterfactuals)
	}
}

func TestDecisionNextHTTPDatasetHardening(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"1","x":1},{"id":"2","x":2}]`))
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"1","x":"` + strings.Repeat("a", 4096) + `"}]`))
	})
	mux.HandleFunc("/redirect-private", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	hostname := strings.Split(host, ":")[0]

	mkProg := func(path, extra string) *DecisionProgram {
		return compileNext(t, fmt.Sprintf(`
dataset "data" { source { adapter http url %q %s } }
decision_table "d" { default deny row "a" { when { x > 0 } then { decision "allow" } } }`, server.URL+path, extra))
	}
	// Explicitly named loopback host is trusted.
	prog := mkProg("/ok", "")
	report, err := EvaluateDecisionDataset(prog, "d", "data", &Options{AllowedHTTPHosts: []string{hostname}})
	if err != nil || len(report.Cases) != 2 {
		t.Fatalf("explicit loopback: report=%+v err=%v", report, err)
	}
	// Wildcard must not reach loopback.
	if _, err := EvaluateDecisionDataset(prog, "d", "data", &Options{AllowedHTTPHosts: []string{"*"}}); err == nil {
		t.Fatalf("wildcard allowed loopback dataset")
	}
	// Response-size cap (document may lower it).
	prog = mkProg("/big", "max_bytes 512")
	if _, err := EvaluateDecisionDataset(prog, "d", "data", &Options{AllowedHTTPHosts: []string{hostname}}); err == nil || !strings.Contains(err.Error(), "byte cap") {
		t.Fatalf("byte cap: err=%v", err)
	}
	// Record cap.
	prog = mkProg("/ok", "max_records 1")
	if _, err := EvaluateDecisionDataset(prog, "d", "data", &Options{AllowedHTTPHosts: []string{hostname}}); err == nil || !strings.Contains(err.Error(), "record cap") {
		t.Fatalf("record cap: err=%v", err)
	}
	// Redirect to a private address is revalidated and denied even though
	// the first hop was explicitly allowed.
	prog = mkProg("/redirect-private", "")
	if _, err := EvaluateDecisionDataset(prog, "d", "data", &Options{AllowedHTTPHosts: []string{hostname}}); err == nil {
		t.Fatalf("redirect to private address allowed")
	}
}

func TestDecisionNextProgramHashVersion(t *testing.T) {
	src := `
module "m" { version "1.2.3" }
decision_table "d" { default deny row "a" { when { x > 0 } then { decision "allow" } } }`
	prog := compileNext(t, src)
	if prog.Hash == "" || prog.Version != "1.2.3" {
		t.Fatalf("program hash/version: %q %q", prog.Hash, prog.Version)
	}
	res := evalNext(t, prog, "d", map[string]any{"x": 1})
	if res.ProgramHash != prog.Hash || res.ProgramVersion != "1.2.3" {
		t.Fatalf("result hash/version: %q %q", res.ProgramHash, res.ProgramVersion)
	}
	if answer := res.Answer(); answer.ProgramHash != prog.Hash {
		t.Fatalf("answer hash: %q", answer.ProgramHash)
	}
	changed := compileNext(t, strings.Replace(src, "x > 0", "x > 5", 1))
	if changed.Hash == prog.Hash {
		t.Fatalf("hash did not change with rule change")
	}
	// Pool release then re-evaluate still works.
	ReleaseDecisionResult(res)
	if again := evalNext(t, prog, "d", map[string]any{"x": 1}); again.Effect != "allow" {
		t.Fatalf("after release: %q", again.Effect)
	}
}

func BenchmarkDecisionNextLargeRuleSet(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("decision_table \"d\" {\n hit_policy first\n default deny\n")
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&sb, " row \"r%d\" { when { x > %d && y < %d } then { decision \"allow\" } }\n", i, i, i)
	}
	sb.WriteString("}")
	doc, err := Parse([]byte(sb.String()))
	if err != nil {
		b.Fatal(err)
	}
	prog, err := CompileDecisionDocument(doc, nil)
	if err != nil {
		b.Fatal(err)
	}
	engine := NewDecisionEngine(prog, nil)
	input := map[string]any{"x": 500, "y": 600}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := engine.EvaluateContext(context.Background(), "d", input)
		if err != nil {
			b.Fatal(err)
		}
		ReleaseDecisionResult(res)
	}
}

func BenchmarkDecisionNextParallelBatch(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("decision_table \"d\" {\n hit_policy first\n default deny\n")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&sb, " row \"r%d\" { when { x > %d } then { decision \"allow\" } }\n", i, i)
	}
	sb.WriteString("}")
	doc, err := Parse([]byte(sb.String()))
	if err != nil {
		b.Fatal(err)
	}
	prog, err := CompileDecisionDocument(doc, nil)
	if err != nil {
		b.Fatal(err)
	}
	cases := make([]DecisionBatchCase, 128)
	for i := range cases {
		cases[i] = DecisionBatchCase{ID: fmt.Sprintf("case-%d", i), Input: map[string]any{"x": i}}
	}
	for _, workers := range []int{1, 8} {
		b.Run(fmt.Sprintf("workers-%d", workers), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := EvaluateDecisionBatchParallel(context.Background(), prog, "d", cases, nil, workers); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
