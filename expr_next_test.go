package bcl

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

var exprNextVars = map[string]any{
	"a": 10,
	"b": 3,
	"c": 2,
	"subject": map[string]any{
		"roles":  []any{"member", "admin"},
		"status": "active",
		"age":    34,
	},
	"request": map[string]any{"path": "/admin/settings", "amount": 60000},
	"items": []any{
		map[string]any{"name": "first", "qty": 2},
		map[string]any{"name": "second", "qty": 5},
	},
	"xs":   []any{1, 2, 3, 4},
	"user": map[string]any{"profile": map[string]any{"email": "a@example.com"}},
	"name": "gateway",
}

// The VM must actually compile the common subset, and its results must match
// the tree-walking interpreter exactly (differential test).
func TestExpressionVMCompilesAndMatchesInterpreter(t *testing.T) {
	exprs := []string{
		`a + b * c`,
		`(a + b) * c - 1`,
		`a / b`,
		`a % b`,
		`-a + b`,
		`a > b && b > c`,
		`a < b || b > c`,
		`subject.status == "active"`,
		`subject.status != "blocked"`,
		`subject.age >= 18 && subject.status == "active"`,
		`subject.roles has_any ["admin", "superadmin"]`,
		`subject.roles has_all ["member"]`,
		`request.amount between 1000 and 100000`,
		`request.amount not between 1 and 10`,
		`subject.status in ("active", "pending")`,
		`subject.status not in ["blocked", "suspended"]`,
		`name like "gate%"`,
		`name starts_with "gate"`,
		`request.path matches "^/admin/.*"`,
		`subject.roles exists`,
		`subject.missing empty`,
		`subject.missing is null`,
		`subject.status is not null`,
		`items[0].name`,
		`items[1].qty + items[0].qty`,
		`len(xs) + len(subject.roles)`,
		`upper(name)`,
		`a > b ? "big" : "small"`,
		`subject.missing ?? "fallback"`,
		`user?.profile?.email`,
		`missing?.profile?.email ?? "none"`,
		`1..4`,
		`0..<3`,
		`name |> upper()`,
		`xs |> len()`,
		`coalesce(subject.missing, "second", "third")`,
		`not (a < b)`,
		`!(a == b)`,
		`"total: " + a`,
		`true && false || true`,
		`b in 1..5`,
		`b not in 5..9`,
		`a == 10 && b == 3 || c == 99`,
	}
	for _, expr := range exprs {
		t.Run(expr, func(t *testing.T) {
			prog, err := CompileExpression(expr)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			if !prog.UsesVM() || prog.InstructionCount() == 0 {
				t.Fatalf("expected VM bytecode, got fallback %q", prog.fallback)
			}
			gotVM, errVM := prog.Eval(exprNextVars, nil)
			gotInterp, errInterp := evalProgramRaw(expr, exprNextVars, nil)
			if (errVM == nil) != (errInterp == nil) {
				t.Fatalf("error mismatch: vm=%v interp=%v", errVM, errInterp)
			}
			if errVM == nil && !reflect.DeepEqual(gotVM, gotInterp) {
				t.Fatalf("vm=%#v interp=%#v", gotVM, gotInterp)
			}
		})
	}
}

func TestExpressionVMFallbackConstructsStillEvaluate(t *testing.T) {
	tests := []struct {
		expr string
		want any
	}{
		{`filter(xs, x => x > 2)`, []any{3, 4}},
		{`[for x in xs if x > 1 => x * 10]`, []any{float64(20), float64(30), float64(40)}},
		{`match(subject.status, case("active", "on"), "off")`, "on"},
	}
	for _, tt := range tests {
		prog, err := CompileExpression(tt.expr)
		if err != nil {
			t.Fatalf("%s compile: %v", tt.expr, err)
		}
		if prog.UsesVM() {
			t.Fatalf("%s: expected interpreter fallback, got %d instructions", tt.expr, prog.InstructionCount())
		}
		got, err := prog.Eval(exprNextVars, nil)
		if err != nil {
			t.Fatalf("%s eval: %v", tt.expr, err)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("%s: got %#v want %#v", tt.expr, got, tt.want)
		}
	}
}

func TestExpressionShortCircuit(t *testing.T) {
	calls := 0
	opts := &EvalOptions{
		Variables: exprNextVars,
		Functions: map[string]EvalFunction{
			"boom": func(args []any, _ *EvalOptions) (any, error) {
				calls++
				return nil, fmt.Errorf("boom evaluated")
			},
		},
	}
	untaken := []struct {
		expr string
		want any
	}{
		{`false && (1 / 0 > 0)`, false},
		{`true || (1 / 0 > 0)`, true},
		{`false and boom()`, false},
		{`true or boom()`, true},
		{`true ? "yes" : boom()`, "yes"},
		{`false ? boom() : "no"`, "no"},
		{`coalesce("first", boom())`, "first"},
		{`"value" ?? boom()`, "value"},
		{`a ?? boom()`, 10},
	}
	for _, tt := range untaken {
		got, err := EvalExpr(tt.expr, opts)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", tt.expr, err)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("%s: got %#v want %#v", tt.expr, got, tt.want)
		}
		// Interpreter path must short-circuit identically.
		got, err = evalProgramRaw(tt.expr, exprNextVars, opts)
		if err != nil {
			t.Fatalf("interp %s: unexpected error %v", tt.expr, err)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("interp %s: got %#v want %#v", tt.expr, got, tt.want)
		}
	}
	if calls != 0 {
		t.Fatalf("untaken branches evaluated boom() %d times", calls)
	}
	// Taken branches still evaluate (and error).
	for _, expr := range []string{`true && boom()`, `false || boom()`, `coalesce(null, boom())`, `null ?? boom()`} {
		if _, err := EvalExpr(expr, opts); err == nil {
			t.Fatalf("%s: expected boom error", expr)
		}
	}
	if calls == 0 {
		t.Fatal("taken branches never evaluated boom()")
	}
}

func TestExpressionNewOperators(t *testing.T) {
	tests := []struct {
		expr string
		want any
	}{
		{`user?.profile?.email`, "a@example.com"},
		{`missing?.profile?.email`, nil},
		{`missing?.profile?.email ?? "none"`, "none"},
		{`"" ?? "kept"`, ""}, // ?? only coalesces nil, unlike coalesce()
		{`coalesce("", "fallback")`, "fallback"},
		{`1..5`, []any{1, 2, 3, 4, 5}},
		{`1..<5`, []any{1, 2, 3, 4}},
		{`3..1`, []any{3, 2, 1}},
		{`a .. a + 2`, []any{10, 11, 12}},
		{`xs |> filter(x => x % 2 == 0)`, []any{2, 4}},
		{`xs |> filter(x => x > 1) |> map(x => x * 2)`, []any{float64(4), float64(6), float64(8)}},
		{`map(xs, x => x + 100)`, []any{float64(101), float64(102), float64(103), float64(104)}},
		{`find(xs, x => x > 2)`, 3},
		{`any(xs, x => x == 4)`, true},
		{`all(xs, x => x > 0)`, true},
		{`count(xs, x => x % 2 == 1)`, 2},
		{`sort_by(items, item => item.qty, true)[0].name`, "second"},
		{`reduce(xs, (acc, x) => acc + x, 0)`, float64(10)},
		{`[for x in xs => x * x]`, []any{float64(1), float64(4), float64(9), float64(16)}},
		{`[for i in 1..3 => i * 2]`, []any{float64(2), float64(4), float64(6)}},
	}
	for _, tt := range tests {
		got, err := EvalExpr(tt.expr, &EvalOptions{Variables: exprNextVars})
		if err != nil {
			t.Fatalf("%s: %v", tt.expr, err)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("%s: got %#v want %#v", tt.expr, got, tt.want)
		}
	}
	// Two-variable map comprehension iterates in sorted key order.
	got, err := EvalExpr(`[for k, v in m => k]`, &EvalOptions{Variables: map[string]any{
		"m": map[string]any{"b": 2, "a": 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []any{"a", "b"}) {
		t.Fatalf("map comprehension: got %#v", got)
	}
}

func TestExpressionDepthAndCaps(t *testing.T) {
	deep := strings.Repeat("(", 10000) + "1" + strings.Repeat(")", 10000)
	if _, err := CompileExpression(deep); err == nil {
		t.Fatal("expected depth error for deeply nested expression")
	}
	deepUnary := strings.Repeat("!", 5000) + "true"
	if _, err := EvalExpr(deepUnary, nil); err == nil {
		t.Fatal("expected depth error for unary chain")
	}
	// Deeply nested pattern must not crash; it compiles to an invalid node.
	pattern := strings.Repeat("SOME(", 500) + "_" + strings.Repeat(")", 500)
	node := compilePatternNode(pattern)
	if node == nil {
		t.Fatal("expected pattern node")
	}
	_ = matchPatternCompiled(nil, node, map[string]any{})
	_ = matchPatternRaw(nil, pattern, map[string]any{})

	for _, expr := range []string{
		`repeat("x", 2000000)`,
		`pad_left("x", 2000000)`,
		`pad_right("x", 2000000, "ab")`,
		`range(0, 10000000)`,
		`0..10000000`,
	} {
		if _, err := EvalExpr(expr, nil); err == nil {
			t.Fatalf("%s: expected output cap error", expr)
		}
	}
	// Sane sizes still work.
	if v, err := EvalExpr(`len(range(0, 1000))`, nil); err != nil || v != 1000 {
		t.Fatalf("range sane: v=%v err=%v", v, err)
	}
}

func TestExpressionStrictAndRandomCapability(t *testing.T) {
	if _, err := EvalExpr(`uuid()`, &EvalOptions{StrictFunctions: true}); err == nil {
		t.Fatal("expected uuid denied under StrictFunctions")
	}
	allow := true
	v, err := EvalExpr(`uuid()`, &EvalOptions{StrictFunctions: true, AllowRandom: &allow})
	if err != nil || v == "" {
		t.Fatalf("uuid with AllowRandom: v=%v err=%v", v, err)
	}
	deny := false
	if _, err := EvalExpr(`unique_id()`, &EvalOptions{AllowRandom: &deny}); err == nil {
		t.Fatal("expected unique_id denied with AllowRandom=false")
	}
	// Legacy default preserved: no strict mode, no explicit flag.
	if v, err := EvalExpr(`uuid()`, nil); err != nil || v == "" {
		t.Fatalf("uuid default: v=%v err=%v", v, err)
	}
	if _, err := EvalExpr(`nope_fn(1)`, &EvalOptions{StrictFunctions: true}); err == nil {
		t.Fatal("expected unknown function error under StrictFunctions (VM path)")
	}
}

func TestExpressionLimitsOptions(t *testing.T) {
	prog, err := CompileExpression(`a + b + c + a + b + c`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prog.Eval(exprNextVars, &EvalOptions{MaxSteps: 2}); err == nil {
		t.Fatal("expected VM step limit error")
	}
	deep, err := CompileExpression(`((((a + b))))`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deep.Eval(exprNextVars, &EvalOptions{MaxDepth: 1}); err == nil {
		t.Fatal("expected VM depth limit error")
	}
}

func TestBoundedCacheEviction(t *testing.T) {
	c := newBoundedCache[int](8)
	for i := 0; i < 100; i++ {
		c.put(fmt.Sprint(i), i)
		if c.len() > 8 {
			t.Fatalf("cache grew past cap: %d", c.len())
		}
	}
	if exprProgramCache.cap != exprProgramCacheCap || exprTokenCache.cap != exprTokenCacheCap ||
		regexCache.cap != regexCacheCap || matchProgramCache.cap != matchProgramCacheCap {
		t.Fatal("expression caches must be bounded")
	}
}

func BenchmarkEvalExpressionVMNext(b *testing.B) {
	prog, err := CompileExpression(`a + b * 2 - c`)
	if err != nil {
		b.Fatal(err)
	}
	if !prog.UsesVM() {
		b.Fatal("expected VM program")
	}
	b.ReportAllocs()
	for b.Loop() {
		v, err := prog.Eval(exprNextVars, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = v
	}
}

func BenchmarkEvalExpressionInterpreterNext(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		v, err := evalProgramRaw(`a + b * 2 - c`, exprNextVars, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = v
	}
}

func BenchmarkEvalConditionVMNext(b *testing.B) {
	prog, err := CompileExpression(`subject.roles has_any ["admin", "superadmin"]`)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		v, err := prog.Eval(exprNextVars, nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = v
	}
}
