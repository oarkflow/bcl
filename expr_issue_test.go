package bcl

import "testing"

// Regression tests for the remaining expression issues: arithmetic in
// let/const bindings (`*` lexes as an identifier, so the value was split
// into a literal plus a stray operator assignment), parenthesized and
// unary assignment values, and one-line schemas dropping fields.

func compileStrictExpr(t *testing.T, src string) *Normalized {
	t.Helper()
	n, err := CompileBytes([]byte("bcl { edition 2 strict true }\n"+src), &Options{Strict: true})
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	return n
}

func bodyFieldExpr(t *testing.T, n *Normalized, block, field string) any {
	t.Helper()
	b, ok := n.Body[block].(map[string]any)
	if !ok {
		t.Fatalf("body[%q] = %T %v, want map", block, n.Body[block], n.Body[block])
	}
	return b[field]
}

func TestLetConstArithmeticBindings(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want any
	}{
		{"let t = 30 * 2\napp { timeout t }", float64(60)},
		{"let t = 2 ** 3\napp { x t }", float64(8)},
		{"let t = (30 * 2)\napp { x t }", float64(60)},
		{"let t = (4 + 2) * 3\napp { x t }", float64(18)},
		{"let t = +5\napp { x t }", int64(5)},
		{"const TIMEOUT = 30 * 2\napp { x TIMEOUT }", float64(60)},
		{"param retries int { default 2 * 3 }\napp { x 1 }", nil},
	} {
		n := compileStrictExpr(t, tc.src)
		if tc.want == nil {
			p, ok := n.Params["retries"].(map[string]any)
			if !ok || p["default"] != float64(6) {
				t.Fatalf("%q: params = %v, want retries.default=6", tc.src, n.Params)
			}
			continue
		}
		field := "x"
		if _, ok := n.Body["app"].(map[string]any)["timeout"]; ok {
			field = "timeout"
		}
		if got := bodyFieldExpr(t, n, "app", field); got != tc.want {
			t.Fatalf("%q: app.%s = %v (%T), want %v", tc.src, field, got, got, tc.want)
		}
	}
}

func TestParenthesizedAndUnaryAssignments(t *testing.T) {
	for _, tc := range []struct {
		src   string
		field string
		want  any
	}{
		{"app { x (4 + 2) }", "x", float64(6)},
		{"app { x (4 + 2) * 3 }", "x", float64(18)},
		{"app { x !true }", "x", false},
		{"app { x +5 }", "x", int64(5)},
		{"app { x -5 }", "x", int64(-5)},
		{"let f = true\napp { x !f }", "x", false},
		{"app { x !(1 > 2) }", "x", true},
	} {
		n := compileStrictExpr(t, tc.src)
		if got := bodyFieldExpr(t, n, "app", tc.field); got != tc.want {
			t.Fatalf("%q: app.%s = %v (%T), want %v", tc.src, tc.field, got, got, tc.want)
		}
	}
	// Following field on the same line is not swallowed.
	n := compileStrictExpr(t, "app { x (4 + 2) y 3 }")
	if got := bodyFieldExpr(t, n, "app", "y"); got != int64(3) {
		t.Fatalf("paren one-line: app.y = %v, want 3", got)
	}
	n = compileStrictExpr(t, "app { x !true y 3 }")
	if got := bodyFieldExpr(t, n, "app", "y"); got != int64(3) {
		t.Fatalf("unary one-line: app.y = %v, want 3", got)
	}
	// Wildcard/glob values still work (leading * is not multiplication).
	n = compileStrictExpr(t, "app { host * }")
	if got := bodyFieldExpr(t, n, "app", "host"); got != "*" {
		t.Fatalf("wildcard: app.host = %v, want *", got)
	}
}

func TestSchemaOneLineFields(t *testing.T) {
	n := compileStrictExpr(t, "schema server { required address string optional workers int }\nserver { address \":80\" workers 4 }")
	if got := bodyFieldExpr(t, n, "server", "workers"); got != int64(4) {
		t.Fatalf("one-line schema: server.workers = %v, want 4", got)
	}
	compileStrictExpr(t, "schema s { required a string optional b int optional c bool }\ns { a \"x\" b 1 c true }")
	// Type mismatch still errors, one-line and multiline alike.
	for _, src := range []string{
		"schema server { required address string optional workers int }\nserver { address 80 workers 4 }",
		"schema server {\n required address string\n optional workers int\n}\nserver { address 80 workers 4 }",
		"schema server { required address string optional workers int }\nserver { address \":80\" workers \"four\" }",
	} {
		if _, err := CompileBytes([]byte("bcl { edition 2 strict true }\n"+src), &Options{Strict: true}); err == nil {
			t.Fatalf("compile %q: want type error, got nil", src)
		}
	}
}
