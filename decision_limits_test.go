package bcl

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

const fnLetDecisionSrc = `
fn double(n) { return n * 2 }
fn risk(score int) int => score >= 700 ? 0 : 100 - score / 10
let threshold = 1000
let bonus = double(25)

decision_table "loan" {
  default deny
  row "approve" {
    when { double(applicant.score) + bonus > threshold }
    then { decision allow }
  }
  row "review" {
    when { risk(applicant.score) > 40 }
    then { decision require_review }
  }
}
`

func TestDecisionLimitsFnLetInConditions(t *testing.T) {
	prog, err := CompileDecisionSource([]byte(fnLetDecisionSrc), nil)
	if err != nil {
		t.Fatalf("compile: %v (%v)", err, prog.Diagnostics)
	}
	// double(500)+50 = 1050 > 1000.
	res, err := EvaluateDecision(prog, "loan", map[string]any{"applicant": map[string]any{"score": 500}}, nil)
	if err != nil || res.Effect != "allow" {
		t.Fatalf("fn+let condition: effect=%v err=%v diags=%v", res.Effect, err, res.Diagnostics)
	}
	// double(100)+50 = 250, risk(100)=90 > 40.
	res, err = EvaluateDecision(prog, "loan", map[string]any{"applicant": map[string]any{"score": 100}}, nil)
	if err != nil || res.Effect != "require_review" {
		t.Fatalf("typed fn condition: effect=%v err=%v diags=%v", res.Effect, err, res.Diagnostics)
	}
	// Input fact wins over the let default: threshold 2000 blocks approve.
	res, err = EvaluateDecision(prog, "loan", map[string]any{
		"applicant": map[string]any{"score": 500}, "threshold": 2000,
	}, nil)
	if err != nil || res.Effect == "allow" {
		t.Fatalf("input should override let: effect=%v err=%v", res.Effect, err)
	}
}

func TestDecisionLimitsFnInScoreRankingAndGate(t *testing.T) {
	prog, err := CompileDecisionSource([]byte(`
fn double(n) { return n * 2 }
let min_quality = 15
decision_table "route" {
  default deny
  row "ok" { when { true } then { decision allow } }
}
rule_set "route" {
  rule "boost" { when { x > 0 } then { score += double(x) } }
}
ranking "route" {
  selection top_2
  rule "quality" { when { double(provider.quality) >= min_quality } }
  score "quality" { metric "provider.quality" weight 1 }
}
dataset "cases" {
  record "1" { x 3 expect allow }
}
gate "smoke" { decision "route" dataset "cases" min_pass_rate 1.0 }
`), nil)
	if err != nil {
		t.Fatalf("compile: %v (%v)", err, prog.Diagnostics)
	}
	res, err := EvaluateDecision(prog, "route", map[string]any{
		"x": 3,
		"candidates": []any{
			map[string]any{"id": "a", "quality": 5},
			map[string]any{"id": "b", "quality": 20},
			map[string]any{"id": "c", "quality": 8},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Score != 6 {
		t.Fatalf("score expression fn: score=%v want 6", res.Score)
	}
	// double(5)=10 < 15 excluded; b and c ranked.
	if len(res.Ranks) != 2 || res.Ranks[0].ID != "b" || res.Ranks[1].ID != "c" {
		t.Fatalf("ranking fn condition: %+v", res.Ranks)
	}
	report, err := EvaluateDecisionGatesContext(context.Background(), prog, "", nil)
	if err != nil || !report.Passed {
		t.Fatalf("gate: passed=%v err=%v report=%+v", report.Passed, err, report)
	}
}

func TestDecisionLimitsFnRecursionAndTypes(t *testing.T) {
	prog, err := CompileDecisionSource([]byte(`
fn fact(n int) int { return n <= 1 ? 1 : n * fact(n - 1) }
fn loop(n) { return loop(n + 1) }
decision_table "d" {
  default deny
  row "fact" { when { fact(x) == 120 } then { decision allow } }
  row "loop" { when { loop(x) > 0 } then { decision allow } }
}
`), nil)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	res, _ := EvaluateDecision(prog, "d", map[string]any{"x": 5}, nil)
	if res.Effect != "allow" {
		t.Fatalf("recursion: %v %v", res.Effect, res.Diagnostics)
	}
	res, _ = EvaluateDecision(prog, "d", map[string]any{"x": 3}, nil)
	found := false
	for _, d := range res.Diagnostics {
		if strings.Contains(d.Message, "depth exceeds limit") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected recursion limit diagnostic, got %v", res.Diagnostics)
	}
	// Typed parameter mismatch is a diagnostic, not a silent pass.
	res, _ = EvaluateDecision(prog, "d", map[string]any{"x": "five"}, nil)
	found = false
	for _, d := range res.Diagnostics {
		if strings.Contains(d.Message, "must be int") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected typed fn diagnostic, got %v", res.Diagnostics)
	}
}

func TestDecisionLimitsMixedScorecardDocument(t *testing.T) {
	src := `
fn double(n) { return n * 2 }
let threshold = 1000
decision_table "loan" {
  default deny
  row "approve" {
    when { double(applicant.score) > threshold }
    then { decision allow }
  }
}
scorecard "credit" {
  base 300
  clamp 300..850
  characteristic "pay" weight 0.35 {
    when applicant.late == 0 => +180
    when double(applicant.late) <= 2 => +60 reason_code "LATE"
    when _ => -80 reason_code "LATE"
  }
  band {
    >= 400 => approve
    _ => deny
  }
}
`
	prog, err := CompileDecisionSource([]byte(src), nil)
	if err != nil {
		t.Fatalf("mixed compile: %v (%v)", err, prog.Diagnostics)
	}
	if len(prog.Scorecards) != 1 || prog.Scorecards["credit"] == nil {
		t.Fatalf("scorecards not attached: %v", prog.Scorecards)
	}
	res, err := EvaluateDecision(prog, "loan", map[string]any{"applicant": map[string]any{"score": 600}}, nil)
	if err != nil || res.Effect != "allow" {
		t.Fatalf("decision in mixed doc: %v %v", res.Effect, err)
	}
	// Scorecard through the decision API, fn in characteristic condition.
	res, err = EvaluateDecision(prog, "credit", map[string]any{"applicant": map[string]any{"late": 1}}, nil)
	if err != nil || res.Effect != "deny" || res.Score != 360 || res.ReasonCode != "LATE" {
		t.Fatalf("scorecard via EvaluateDecision: %+v err=%v", res, err)
	}
	sc, err := EvaluateScorecard(prog, "credit", map[string]any{"applicant": map[string]any{"late": 0}}, nil)
	if err != nil || sc.Score != 480 || sc.Effect != "approve" {
		t.Fatalf("EvaluateScorecard: %+v err=%v", sc, err)
	}
	if _, err := EvaluateScorecard(prog, "nope", nil, nil); err == nil {
		t.Fatal("unknown scorecard must error")
	}
	// Engine surface.
	engine := NewDecisionEngine(prog, nil)
	if sc, err := engine.EvaluateScorecard("credit", map[string]any{"applicant": map[string]any{"late": 0}}); err != nil || sc.Score != 480 {
		t.Fatalf("engine scorecard: %+v err=%v", sc, err)
	}
}

func TestDecisionLimitsScorecardExtractionPreservesLines(t *testing.T) {
	src := "scorecard \"c\" {\n  base 1\n  characteristic \"a\" {\n    when x > 0 => +1\n    when _ => 0\n  }\n  band { _ => deny }\n}\ndecision_table \"d\" {\n  default deny\n  row \"r\" { when { unknown_fn(x) } then { decision allow } }\n}\n"
	_, blanked, err := extractScorecards([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(blanked), "\n") != strings.Count(src, "\n") {
		t.Fatal("blanking changed line count")
	}
	if !strings.Contains(string(blanked), "decision_table") || strings.Contains(string(blanked), "characteristic") {
		t.Fatalf("blanked source wrong:\n%s", blanked)
	}
	// Scorecard-shaped text in a string is not extracted.
	cards, _, err := extractScorecards([]byte("note \"scorecard \\\"x\\\" { }\"\n"))
	if err != nil || len(cards) != 0 {
		t.Fatalf("string extraction: cards=%v err=%v", cards, err)
	}
}

func TestDecisionLimitsASTScorecardInDocument(t *testing.T) {
	doc, err := Parse([]byte(`
decision_table "d" {
  default deny
  row "r" { when { true } then { decision allow } }
}
scorecard "ast_card" {
  base 100
  clamp_min 0
  clamp_max 200
  default deny
  characteristic "a" {
    weight 1
    when "x > 0 => +50"
    else "_ => -10"
  }
  band {
    approve 120
  }
}
`))
	if err != nil {
		t.Fatal(err)
	}
	prog, err := CompileDecisionDocument(doc, nil)
	if err != nil {
		t.Fatalf("compile: %v (%v)", err, prog.Diagnostics)
	}
	if prog.Scorecards["ast_card"] == nil {
		t.Fatalf("AST scorecard not attached: %v", prog.Scorecards)
	}
	sc, err := EvaluateScorecard(prog, "ast_card", map[string]any{"x": 1}, nil)
	if err != nil || sc.Score != 150 {
		t.Fatalf("AST scorecard eval: %+v err=%v", sc, err)
	}
}

func TestDecisionLimitsConditionCacheAndParallelFn(t *testing.T) {
	prog, err := CompileDecisionSource([]byte(fnLetDecisionSrc), nil)
	if err != nil {
		t.Fatal(err)
	}
	state := prog.ensureState()
	cached := 0
	state.condCache.Range(func(_, _ any) bool { cached++; return true })
	if cached == 0 {
		t.Fatal("conditions were not precompiled into the program cache")
	}
	// Parallel evaluation with document functions: depth is per call chain.
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := EvaluateDecision(prog, "loan", map[string]any{"applicant": map[string]any{"score": 500 + i}}, nil)
			if err != nil {
				errs <- err
				return
			}
			if res.Effect != "allow" {
				errs <- fmt.Errorf("effect %q diags %v", res.Effect, res.Diagnostics)
			}
			ReleaseDecisionResult(res)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func BenchmarkDecisionLimitsLargeRuleSetExplainOff(b *testing.B) {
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
		res, err := engine.EvaluateContextWithOptions(context.Background(), "d", input, DecisionEvaluateOptions{Explain: false})
		if err != nil {
			b.Fatal(err)
		}
		ReleaseDecisionResult(res)
	}
}
