package bcl

import (
	"strings"
	"testing"
)

func compileLetFn(t *testing.T, src string, opts *Options) *Normalized {
	t.Helper()
	n, err := CompileBytes([]byte(src), opts)
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	return n
}

func wantNum(t *testing.T, got any, want float64) {
	t.Helper()
	switch v := got.(type) {
	case int:
		if float64(v) != want {
			t.Fatalf("got %d, want %v", v, want)
		}
	case int64:
		if float64(v) != want {
			t.Fatalf("got %d, want %v", v, want)
		}
	case float64:
		if v != want {
			t.Fatalf("got %v, want %v", v, want)
		}
	default:
		t.Fatalf("got %#v (%T), want number %v", got, got, want)
	}
}

func bodyPath(t *testing.T, n *Normalized, path string) any {
	t.Helper()
	v := lookupValuePath(n.Body, path)
	if v == nil {
		t.Fatalf("body path %q missing in %#v", path, n.Body)
	}
	return v
}

func TestLetFnTopLevelLet(t *testing.T) {
	n := compileLetFn(t, `
let base_port = 8000
let regions = ["kathmandu", "pokhara"]
server {
  port base_port + 80
  region_count len(regions)
  first_region first(regions)
}
`, nil)
	wantNum(t, bodyPath(t, n, "server.port"), 8080)
	if got := bodyPath(t, n, "server.first_region"); got != "kathmandu" {
		t.Fatalf("first_region = %#v", got)
	}
	if _, leaked := n.Body["base_port"]; leaked {
		t.Fatalf("let binding leaked into body: %#v", n.Body)
	}
}

func TestLetFnBlockScopeAndShadowing(t *testing.T) {
	n := compileLetFn(t, `
let workers = 2
server {
  let workers = 16
  workers workers
}
other {
  workers workers
}
`, nil)
	wantNum(t, bodyPath(t, n, "server.workers"), 16)
	wantNum(t, bodyPath(t, n, "other.workers"), 2)
}

func TestLetFnDestructuring(t *testing.T) {
	n := compileLetFn(t, `
let server = { host "example.com" port 8443 }
let { host, port } = server
endpoint {
  host host
  port port
}
`, nil)
	if got := bodyPath(t, n, "endpoint.host"); got != "example.com" {
		t.Fatalf("host = %#v", got)
	}
	wantNum(t, bodyPath(t, n, "endpoint.port"), 8443)
}

func TestLetFnDestructureBlock(t *testing.T) {
	n := compileLetFn(t, `
server {
  host "internal"
  port 9000
}
let { host, port } = server
copy {
  host host
  port port
}
`, nil)
	if got := bodyPath(t, n, "copy.host"); got != "internal" {
		t.Fatalf("host = %#v, body=%#v", got, n.Body)
	}
}

func TestLetFnTypedFunction(t *testing.T) {
	n := compileLetFn(t, `
bcl { edition 2 strict true }
fn worker_count(cpu int, memory_gb float) int =>
  clamp(cpu * 2, 2, 64)
server {
  workers worker_count(8, 16.0)
  small worker_count(1, 1.0)
}
`, nil)
	wantNum(t, bodyPath(t, n, "server.workers"), 16)
	wantNum(t, bodyPath(t, n, "server.small"), 2)
	if n.Functions["worker_count"] == nil {
		t.Fatalf("function metadata missing: %#v", n.Functions)
	}
}

func TestLetFnBlockFunctionAndRecursion(t *testing.T) {
	n := compileLetFn(t, `
fn fact(n int) int {
  return n <= 1 ? 1 : n * fact(n - 1)
}
fn double(n) { return n * 2 }
server {
  port double(21)
  fact5 fact(5)
  enabled double(2) > 3
}
`, nil)
	wantNum(t, bodyPath(t, n, "server.port"), 42)
	wantNum(t, bodyPath(t, n, "server.fact5"), 120)
	if got := bodyPath(t, n, "server.enabled"); got != true {
		t.Fatalf("enabled = %#v, want true", got)
	}
}

func TestLetFnFunctionSeesLetsAndConsts(t *testing.T) {
	n := compileLetFn(t, `
const BASE = 1000
let offset = 80
fn port_for(n int) int => BASE + offset + n
server { port port_for(8) }
`, nil)
	wantNum(t, bodyPath(t, n, "server.port"), 1088)
}

func TestLetFnArityAndTypeErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"fn double(n) => n * 2\nserver { port double(1, 2) }", "requires 1 arguments"},
		{"fn double(n int) int => n * 2\nserver { port double(\"x\") }", "must be int"},
		{"fn bad(n int) string => n * 2\nserver { port bad(2) }", "must return string"},
		{"fn f(n bogus_type) => n\nserver { port f(1) }", "unknown type"},
		{"let x = 1\nlet x = 2\nserver { port x }", "duplicate let binding"},
		{"fn f(n) => n\nfn f(n) => n\nserver { port f(1) }", "duplicate function"},
		{"server { port later }\nlet later = 5", "used before its definition"},
	} {
		_, err := CompileBytes([]byte(tc.src), nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("src %q: err = %v, want containing %q", tc.src, err, tc.want)
		}
	}
}

func TestLetFnRecursionLimit(t *testing.T) {
	_, err := CompileBytes([]byte("fn loop(n) => loop(n + 1)\nserver { port loop(0) }"), nil)
	if err == nil || !strings.Contains(err.Error(), "call depth") {
		t.Fatalf("err = %v, want call depth limit", err)
	}
}

func TestLetFnExpressionLet(t *testing.T) {
	for expr, want := range map[string]any{
		"let x = 5 in x * 2":                int64(10),
		"let x = 5, y = x + 1 in y * 2":     int64(12),
		"let { port } = server in port + 1": int64(81),
		"let x = 2 in let y = 3 in x * y":   int64(6),
	} {
		v, err := EvalExpr(expr, &EvalOptions{Variables: map[string]any{
			"server": map[string]any{"port": int64(80)},
		}})
		if err != nil {
			t.Fatalf("EvalExpr(%q): %v", expr, err)
		}
		if v != want && v != float64(want.(int64)) && v != int(want.(int64)) {
			t.Fatalf("EvalExpr(%q) = %#v, want %v", expr, v, want)
		}
	}
	if _, err := CompileExpression("let x = in x"); err == nil {
		t.Fatal("CompileExpression accepted malformed let")
	}
}

func TestLetFnEnvStringDefault(t *testing.T) {
	n := compileLetFn(t, `
let env_name = env.string("APP_ENV", default "dev")
app { environment env_name }
`, &Options{AllowEnv: true, Env: func(string) (string, bool) { return "", false }})
	if got := bodyPath(t, n, "app.environment"); got != "dev" {
		t.Fatalf("environment = %#v, want dev", got)
	}
	// Without the env capability the call is refused, fn/let or not.
	if _, err := CompileBytes([]byte("let e = env.string(\"X\", default \"dev\")\napp { environment e }"), nil); err == nil {
		t.Fatal("env.string without AllowEnv should fail")
	}
}

func TestLetFnUnknownFunctionStrictEdition2(t *testing.T) {
	src := "bcl { edition 2 strict true }\nserver { port nosuchfn(21) }"
	if _, err := CompileBytes([]byte(src), nil); err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Fatalf("edition2 unknown fn: err = %v", err)
	}
	src = "bcl { edition 2 }\nserver { enabled nosuchfn(1) > 0 }"
	if _, err := CompileBytes([]byte(src), nil); err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Fatalf("edition2 unknown fn in expression: err = %v", err)
	}
	// Edition 1 keeps the legacy $call marker for unknown calls.
	n := compileLetFn(t, "server { port nosuchfn(21) }", nil)
	if got := bodyPath(t, n, "server.port"); got == nil {
		t.Fatal("edition1 unknown call should keep marker")
	}
}

func TestLetFnFormatRoundTrip(t *testing.T) {
	src := []byte("fn double(n int) int =>\n  n * 2\n\nlet base = 40\nserver {\n  port double(base) + 2\n}\n")
	formatted, err := Format(src)
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	n := compileLetFn(t, string(formatted), nil)
	wantNum(t, bodyPath(t, n, "server.port"), 82)
}

func TestLetFnParseAST(t *testing.T) {
	doc, err := Parse([]byte("let x = 5\nfn f(a int) int => a + x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Items[0].(*LetDecl); !ok {
		t.Fatalf("item 0 = %T, want *LetDecl", doc.Items[0])
	}
	fn, ok := doc.Items[1].(*FnDecl)
	if !ok || fn.Name != "f" || fn.ReturnType != "int" || len(fn.Params) != 1 || fn.Params[0].Type != "int" {
		t.Fatalf("item 1 = %#v, want typed FnDecl", doc.Items[1])
	}
}
