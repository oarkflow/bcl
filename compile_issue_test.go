package bcl

import (
	"fmt"
	"strings"
	"testing"
)

// Regression tests for compiler defects found integrating Sutra:
// expression assignments silently truncating at `*`, $expr leakage into
// Normalized output under Strict, and unnamed/named block placement.

func compileStrict(t *testing.T, src string) (*Normalized, error) {
	t.Helper()
	return CompileBytes([]byte("bcl { edition 2 strict true }\n"+src), &Options{Strict: true})
}

func bodyMap(t *testing.T, n *Normalized, key string) map[string]any {
	t.Helper()
	m, ok := n.Body[key].(map[string]any)
	if !ok {
		t.Fatalf("Body[%q] = %v (%T), want map", key, n.Body[key], n.Body[key])
	}
	return m
}

func TestCompileOperatorContinuationAssignments(t *testing.T) {
	cases := []struct {
		src  string
		want any
	}{
		{"app { workers 4 * 2 }", int64(8)},
		{"app { x 2 * 3 * 4 }", int64(24)},
		{"app { x 4 ** 2 }", int64(16)},
		{"let y = 3\napp { x 4 * y }", int64(12)},
		{"const A = 4\napp { x A * 2 }", int64(8)},
		{"app { x clamp(10, 1, 5) * 2 }", int64(10)},
		{"app { x 4.5 * 2 }", float64(9)},
	}
	for _, tc := range cases {
		n, err := compileStrict(t, tc.src)
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		app := bodyMap(t, n, "app")
		if _, bogus := app["*"]; bogus {
			t.Fatalf("%s: bogus operator key in %v", tc.src, app)
		}
		if _, bogus := app["**"]; bogus {
			t.Fatalf("%s: bogus operator key in %v", tc.src, app)
		}
		var got any
		for _, v := range app {
			got = v
		}
		if got != tc.want {
			t.Fatalf("%s: got %v (%T), want %v (%T)", tc.src, got, got, tc.want, tc.want)
		}
	}

	// Named (labelled) blocks: option default expression.
	n, err := compileStrict(t, "protocol p { option t { default 30 * 2 } }")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Blocks) != 1 {
		t.Fatalf("blocks = %v", n.Blocks)
	}
	if got := fmt.Sprint(n.Blocks); !strings.Contains(got, "default:60") || strings.Contains(got, "*:") {
		t.Fatalf("blocks = %s, want default:60 and no operator key", got)
	}

	// Top level and dotted names.
	n, err = compileStrict(t, "workers 4 * 2")
	if err != nil {
		t.Fatal(err)
	}
	if n.Body["workers"] != int64(8) {
		t.Fatalf("workers = %v", n.Body["workers"])
	}
	n, err = compileStrict(t, "app { a.b 4 * 2 }")
	if err != nil {
		t.Fatal(err)
	}
	if got := bodyMap(t, n, "app")["a"].(map[string]any)["b"]; got != int64(8) {
		t.Fatalf("a.b = %v", got)
	}

	// Type errors and orphan operators are diagnostics, never bogus keys.
	if _, err := compileStrict(t, `app { x "a" * 2 }`); err == nil ||
		!strings.Contains(err.Error(), "requires numeric") {
		t.Fatalf("string * int err = %v", err)
	}
	if _, err := compileStrict(t, "app { * 2 }"); err == nil {
		t.Fatal("orphan operator accepted")
	}
}

func TestCompileExprStatementDiagnostics(t *testing.T) {
	// Garbage statements error under Strict with code and position.
	for _, src := range []string{
		"!!! ###",
		"app { x - 5 }",
	} {
		_, err := compileStrict(t, src)
		if err == nil {
			t.Fatalf("%s: accepted under Strict", src)
		}
		if !strings.Contains(err.Error(), CodeInvalidExpression) {
			t.Fatalf("%s: err %v lacks %s", src, err, CodeInvalidExpression)
		}
	}

	// Non-strict: warning diagnostic, marker retained, no error.
	n, err := CompileBytes([]byte("app { x - 5 }"), &Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range n.Diagnostics {
		if d.Severity == "warning" && d.Code == CodeInvalidExpression {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics = %v, want BCL0300 warning", n.Diagnostics)
	}

	// Nested named blocks parse as blocks (parser fix) and compile clean.
	n, err = compileStrict(t, "protocol amqp { message frame { field type { wire \"u8\" } } }")
	if err != nil {
		t.Fatalf("nested named block: %v", err)
	}
	if len(n.Blocks) != 1 {
		t.Fatalf("nested named block blocks = %v", n.Blocks)
	}

	// Command statements are a host-phase feature and keep their marker.
	n, err = compileStrict(t, "app { include findings }")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bodyMap(t, n, "app")["$expr"]; !ok {
		t.Fatalf("include command lost: %v", n.Body)
	}

	// A legitimate bare expression is evaluated, not leaked as $expr text.
	n, err = compileStrict(t, "clamp(10, 1, 5)")
	if err != nil {
		t.Fatal(err)
	}
	if n.Body["$expr"] != float64(5) {
		t.Fatalf("$expr = %v (%T), want evaluated 5", n.Body["$expr"], n.Body["$expr"])
	}

	// Unknown variables in assignment expressions error in edition 2
	// instead of evaluating to nil and string-concatenating.
	if _, err := compileStrict(t, "app { x nosuchvar + 1 }"); err == nil ||
		!strings.Contains(err.Error(), "unknown variable") {
		t.Fatalf("unknown variable err = %v", err)
	}
	n, err = compileStrict(t, "let base = 4\napp { x base + 1 }")
	if err != nil {
		t.Fatal(err)
	}
	if got := bodyMap(t, n, "app")["x"]; got != float64(5) {
		t.Fatalf("x = %v", got)
	}
}

func TestEvalStrictVariables(t *testing.T) {
	if _, err := EvalExpr("nosuchvar + 1", &EvalOptions{StrictVariables: true}); err == nil {
		t.Fatal("unknown variable accepted under StrictVariables")
	}
	// Missing dotted fields still yield nil (optional-field access).
	v, err := EvalExpr("cfg.missing ?? 7", &EvalOptions{
		StrictVariables: true,
		Variables:       map[string]any{"cfg": map[string]any{}},
	})
	if err != nil || (v != float64(7) && v != int64(7) && v != 7) {
		t.Fatalf("cfg.missing ?? 7 = %v (%T), %v", v, v, err)
	}
	// Legacy behavior unchanged without the option.
	v, err = EvalExpr("nosuchvar", &EvalOptions{})
	if err != nil || v != nil {
		t.Fatalf("legacy unknown var = %v, %v", v, err)
	}
}

// Block placement semantics: unnamed singleton config objects land in
// Body; named/labelled blocks and block-shaped unnamed constructs
// (errors/session) are collection entries in Blocks.
func TestCompileBlockPlacementSemantics(t *testing.T) {
	n, err := compileStrict(t, "errors { entries [{ name \"a\" wire \"404\" }] }")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Blocks) != 1 || n.Blocks[0]["type"] != "errors" {
		t.Fatalf("unnamed errors: body=%v blocks=%v", n.Body, n.Blocks)
	}
	// Unnamed singleton config object stays in Body.
	n, err = compileStrict(t, "app { workers 4 }")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := n.Body["app"]; !ok || len(n.Blocks) != 0 {
		t.Fatalf("unnamed app: body=%v blocks=%v", n.Body, n.Blocks)
	}

	n, err = compileStrict(t, "errors main { entries [{ name \"a\" wire \"404\" }] }")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Blocks) != 1 || n.Blocks[0]["type"] != "errors" || n.Blocks[0]["id"] != "main" {
		t.Fatalf("named errors: blocks=%v", n.Blocks)
	}

	n, err = compileStrict(t, "session { states [\"a\"] }")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Blocks) != 1 || n.Blocks[0]["type"] != "session" {
		t.Fatalf("unnamed session: body=%v blocks=%v", n.Body, n.Blocks)
	}
}
