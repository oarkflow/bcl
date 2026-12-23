package bcl

import (
	"strings"
	"testing"
)

const loanScorecardSrc = `
scorecard "credit_score" {
  base 300
  clamp 300..850

  characteristic "payment_history" weight 0.35 {
    when customer.late_payments == 0 => +120
    when customer.late_payments <= 2 => +60
    when _ => -80 reason_code "LATE_PAYMENTS"
  }

  characteristic "utilization" weight 0.30 {
    when utilization < 0.30 => +90
    when utilization < 0.70 => +30
    when _ => -70 reason_code "HIGH_UTILIZATION"
  }

  characteristic "income" weight 0.35 {
    when customer.income >= 100000 => +200
    when customer.income >= 50000 => +100
    when _ => -50 reason_code "LOW_INCOME"
  }

  band {
    >= 750 => approve
    >= 650 => require_review
    _ => deny
  }
}
`

func TestScorecardLoanExample(t *testing.T) {
	card, err := ParseScorecard([]byte(loanScorecardSrc))
	if err != nil {
		t.Fatalf("ParseScorecard: %v", err)
	}
	if card.ID != "credit_score" || card.Base != 300 || !card.HasClamp || card.ClampMin != 300 || card.ClampMax != 850 {
		t.Fatalf("unexpected header: %+v", card)
	}
	if len(card.Characteristics) != 3 || len(card.Bands) != 3 {
		t.Fatalf("characteristics=%d bands=%d", len(card.Characteristics), len(card.Bands))
	}
	if !card.Characteristics[0].HasWeight || card.Characteristics[0].Weight != 0.35 {
		t.Fatalf("weight not parsed: %+v", card.Characteristics[0])
	}

	// Prime applicant: 300 + 120 + 90 + 200 = 710 -> require_review.
	// Points are already weighted; weight must not scale them.
	res, err := card.Evaluate(map[string]any{
		"customer":    map[string]any{"late_payments": int64(0), "income": int64(120000)},
		"utilization": 0.2,
	})
	if err != nil {
		t.Fatalf("Evaluate prime: %v", err)
	}
	if res.Score != 710 || res.RawScore != 710 || res.Effect != "require_review" || res.Band != "require_review" {
		t.Fatalf("prime result: %+v", res)
	}
	if len(res.ReasonCodes) != 0 {
		t.Fatalf("prime reason codes: %v", res.ReasonCodes)
	}
	for _, ch := range res.Characteristics {
		if !ch.Matched {
			t.Fatalf("characteristic %q unmatched", ch.Name)
		}
	}

	// Weak applicant: 300 - 80 - 70 - 50 = 100, clamped to 300 -> deny,
	// with adverse-action reason codes in characteristic order.
	res, err = card.Evaluate(map[string]any{
		"customer":    map[string]any{"late_payments": int64(9), "income": int64(10000)},
		"utilization": 0.95,
	})
	if err != nil {
		t.Fatalf("Evaluate weak: %v", err)
	}
	if res.RawScore != 100 || res.Score != 300 || !res.Clamped || res.Effect != "deny" {
		t.Fatalf("weak result: %+v", res)
	}
	wantCodes := []string{"LATE_PAYMENTS", "HIGH_UTILIZATION", "LOW_INCOME"}
	if strings.Join(res.ReasonCodes, ",") != strings.Join(wantCodes, ",") {
		t.Fatalf("reason codes %v, want %v", res.ReasonCodes, wantCodes)
	}
}

func TestScorecardClampHighAndBandOrder(t *testing.T) {
	card, err := ParseScorecard([]byte(`
scorecard "s" {
  base 800
  clamp 300..850
  characteristic "bonus" {
    when vip == true => +200
    when _ => +0
  }
  band {
    >= 750 => approve
    _ => deny
  }
}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := card.Evaluate(map[string]any{"vip": true})
	if err != nil {
		t.Fatal(err)
	}
	if res.RawScore != 1000 || res.Score != 850 || res.Effect != "approve" {
		t.Fatalf("result: %+v", res)
	}
}

func TestScorecardValidationErrors(t *testing.T) {
	cases := map[string]string{
		"no characteristics": `scorecard "s" { base 1 }`,
		"bad clamp":          `scorecard "s" { clamp 900..100 characteristic "c" { when _ => +1 } }`,
		"catch-all not last": `scorecard "s" { characteristic "c" { when _ => +1 when x == 1 => +2 } }`,
		"bad condition":      `scorecard "s" { characteristic "c" { when x == => +1 } }`,
		"unknown statement":  `scorecard "s" { frobnicate 1 characteristic "c" { when _ => +1 } }`,
		"duplicate characteristic": `scorecard "s" {
			characteristic "c" { when _ => +1 }
			characteristic "c" { when _ => +2 }
		}`,
	}
	for name, src := range cases {
		if _, err := ParseScorecard([]byte(src)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := ParseScorecard([]byte(`server { port 8080 }`)); err == nil {
		t.Error("missing scorecard: expected error")
	}
}

func TestScorecardUnmatchedCharacteristicWarns(t *testing.T) {
	card, err := ParseScorecard([]byte(`
scorecard "s" {
  base 100
  characteristic "c" {
    when x == 1 => +10
  }
  band { _ => deny }
}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := card.Evaluate(map[string]any{"x": int64(2)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Score != 100 || len(res.Warnings) != 1 || res.Characteristics[0].Matched {
		t.Fatalf("result: %+v", res)
	}
}

func compileAnalysisProgram(t *testing.T, src string) *DecisionProgram {
	t.Helper()
	doc, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	prog, err := CompileDecisionDocument(doc, nil)
	if err != nil {
		t.Fatalf("CompileDecisionDocument: %v", err)
	}
	return prog
}

const analysisDecisionSrc = `
decision_table "loan" {
  default require_review
  hit_policy unique
  row "approve-prime" {
    when { customer.verified == true && request.amount <= 50000 }
    then { decision allow }
  }
  row "approve-large" {
    when { request.amount > 10000 }
    then { decision allow }
  }
  row "deny-blacklisted" {
    when { customer.blacklisted == true }
    then { decision deny }
  }
  row "never" {
    when { request.amount == 999999 }
    then { decision allow }
  }
}
`

func TestAnalysisNextCompletenessConflictsCoverage(t *testing.T) {
	prog := compileAnalysisProgram(t, analysisDecisionSrc)
	amounts, err := IntRangeDomain(0, 60000, 20000) // 0, 20000, 40000, 60000
	if err != nil {
		t.Fatal(err)
	}
	report, err := AnalyzeDecision(prog, "loan", map[string][]any{
		"customer.verified":    {true, false},
		"customer.blacklisted": {false, true},
		"request.amount":       amounts,
	})
	if err != nil {
		t.Fatalf("AnalyzeDecision: %v", err)
	}
	if report.TotalCombinations != 16 || report.Evaluated != 16 {
		t.Fatalf("combinations=%d evaluated=%d", report.TotalCombinations, report.Evaluated)
	}
	if report.HitPolicy != "unique" || !report.HasExplicitDefault || report.DefaultEffect != "require_review" {
		t.Fatalf("header: %+v", report)
	}
	// Conflicts: verified && amount in {20000,40000} matches both approve
	// rows (blacklisted either way adds a third match when true), and
	// blacklisted && amount>10000 matches approve-large + deny. Counted
	// over the product this must be > 0, with examples retained.
	if report.ConflictCount == 0 || len(report.Conflicts) == 0 {
		t.Fatalf("expected unique conflicts: %+v", report)
	}
	for _, c := range report.Conflicts {
		if c.Kind != "unique" || len(c.RuleIDs) < 2 || c.Input == nil {
			t.Fatalf("bad conflict: %+v", c)
		}
	}
	// Default-only: unverified, not blacklisted, amount 0 selects nothing.
	if report.Complete || report.DefaultOnlyCount == 0 || len(report.DefaultOnlyExamples) == 0 {
		t.Fatalf("expected default-only inputs: %+v", report)
	}
	found := false
	for _, ex := range report.DefaultOnlyExamples {
		customer, _ := ex["customer"].(map[string]any)
		request, _ := ex["request"].(map[string]any)
		if customer["verified"] == false && customer["blacklisted"] == false && request["amount"] == int64(0) {
			found = true
		}
	}
	if !found {
		t.Fatalf("default-only examples missing the known gap: %v", report.DefaultOnlyExamples)
	}
	// Coverage: "never" is unreachable; every other rule matches somewhere.
	if len(report.UnreachableRules) != 1 || report.UnreachableRules[0] != "never" {
		t.Fatalf("unreachable: %v", report.UnreachableRules)
	}
	if len(report.Coverage) != 4 {
		t.Fatalf("coverage rows: %+v", report.Coverage)
	}
	for _, cov := range report.Coverage {
		if cov.RuleID != "never" && cov.Matched == 0 {
			t.Fatalf("rule %q should match somewhere: %+v", cov.RuleID, cov)
		}
	}
	totalEffects := 0
	for _, n := range report.EffectCounts {
		totalEffects += n
	}
	if totalEffects != 16 {
		t.Fatalf("effect counts sum %d", totalEffects)
	}
}

func TestAnalysisNextCompleteAndDeterministic(t *testing.T) {
	prog := compileAnalysisProgram(t, `
decision_table "d" {
  default deny
  hit_policy first
  row "yes" { when { x == true } then { decision allow } }
  row "no" { when { x == false } then { decision deny } }
}`)
	domains := map[string][]any{"x": {true, false}}
	first, err := AnalyzeDecision(prog, "d", domains)
	if err != nil {
		t.Fatal(err)
	}
	second, err := AnalyzeDecision(prog, "d", domains)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Complete || first.DefaultOnlyCount != 0 || first.ConflictCount != 0 {
		t.Fatalf("expected complete, conflict-free: %+v", first)
	}
	if len(first.UnreachableRules) != 0 || len(first.UnselectedRules) != 0 {
		t.Fatalf("unreachable=%v unselected=%v", first.UnreachableRules, first.UnselectedRules)
	}
	if first.EffectCounts["allow"] != 1 || first.EffectCounts["deny"] != 1 {
		t.Fatalf("effects: %v", first.EffectCounts)
	}
	if first.Coverage[0].RuleID != second.Coverage[0].RuleID || first.Evaluated != second.Evaluated {
		t.Fatal("analysis not deterministic")
	}
}

func TestAnalysisNextDomainCapAndValidation(t *testing.T) {
	prog := compileAnalysisProgram(t, analysisDecisionSrc)
	big := make([]any, 1000)
	for i := range big {
		big[i] = int64(i)
	}
	_, err := AnalyzeDecision(prog, "loan", map[string][]any{
		"a": big, "b": big, // 1,000,000 > 200,000 cap
	})
	if err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("expected cap error, got %v", err)
	}
	if _, err := AnalyzeDecision(prog, "loan", map[string][]any{"a": {}}); err == nil {
		t.Fatal("empty domain: expected error")
	}
	if _, err := AnalyzeDecision(prog, "nope", nil); err == nil {
		t.Fatal("unknown decision: expected error")
	}
	if _, err := RangeDomain(0, 10, 0); err == nil {
		t.Fatal("zero step: expected error")
	}
	vals, err := RangeDomain(0, 1, 0.5)
	if err != nil || len(vals) != 3 {
		t.Fatalf("RangeDomain: %v %v", vals, err)
	}
}

func TestAnalysisNextEquivalenceCounterexample(t *testing.T) {
	base := compileAnalysisProgram(t, `
decision_table "d" {
  default deny
  hit_policy first
  row "adult" { when { age >= 18 } then { decision allow } }
}`)
	candidate := compileAnalysisProgram(t, `
decision_table "d" {
  default deny
  hit_policy first
  row "adult" { when { age >= 21 } then { decision allow } }
}`)
	ages, err := IntRangeDomain(16, 25, 1)
	if err != nil {
		t.Fatal(err)
	}
	report, err := EquivalenceCheck(base, candidate, "d", map[string][]any{"age": ages})
	if err != nil {
		t.Fatalf("EquivalenceCheck: %v", err)
	}
	if report.Equivalent {
		t.Fatalf("expected non-equivalent: %+v", report)
	}
	// First differing input in domain order is age 18: allow vs deny.
	if report.Counterexample["age"] != int64(18) || report.BaseEffect != "allow" || report.CandidateEffect != "deny" {
		t.Fatalf("counterexample: %+v", report)
	}
	// The counterexample must actually reproduce the difference.
	baseRes, err := EvaluateDecision(base, "d", report.Counterexample, nil)
	if err != nil {
		t.Fatal(err)
	}
	candRes, err := EvaluateDecision(candidate, "d", report.Counterexample, nil)
	if err != nil {
		t.Fatal(err)
	}
	if baseRes.Effect == candRes.Effect {
		t.Fatal("counterexample does not reproduce")
	}

	same, err := EquivalenceCheck(base, base, "d", map[string][]any{"age": ages})
	if err != nil {
		t.Fatal(err)
	}
	if !same.Equivalent || same.Checked != 10 || same.Counterexample != nil {
		t.Fatalf("self-equivalence: %+v", same)
	}
}
