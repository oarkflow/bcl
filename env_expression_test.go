package bcl

import (
	"encoding/json"
	"strings"
	"testing"
)

// Regression: env("X", "default") + "/path" inside an expression used to
// fall through to the unknown-function $call marker, whose args slice
// aliased the VM operand stack. The VM overwrote that slot with the
// marker map itself, making it cyclic, and the "+" stringification then
// recursed in fmt until the goroutine stack overflowed (fatal, not a
// panic). Found by compiling Mancha's smsgateway example config against
// BCL v2.1.0.
func TestEnvCallInsideExpression(t *testing.T) {
	src := []byte("callback_url env(\"SMS_PUBLIC_URL\", \"http://127.0.0.1:8080\") + \"/v1/webhooks/dlr/{provider}\"\n")
	prog, err := CompileBytes(src, &Options{AllowEnv: true, Env: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if got := prog.Body["callback_url"]; got != "http://127.0.0.1:8080/v1/webhooks/dlr/{provider}" {
		t.Fatalf("callback_url = %#v", got)
	}

	prog, err = CompileBytes(src, &Options{AllowEnv: true, Env: func(string) (string, bool) { return "https://sms.example", true }})
	if err != nil {
		t.Fatalf("compile with env set: %v", err)
	}
	if got := prog.Body["callback_url"]; got != "https://sms.example/v1/webhooks/dlr/{provider}" {
		t.Fatalf("callback_url with env set = %#v", got)
	}
}

func TestEnvCallInsideExpressionRequiresCapability(t *testing.T) {
	_, err := CompileBytes([]byte("x env(\"A\", \"b\") + \"/c\"\n"), nil)
	if err == nil || !strings.Contains(err.Error(), "AllowEnv") {
		t.Fatalf("expected AllowEnv capability error, got %v", err)
	}
}

func TestContextCallInsideExpression(t *testing.T) {
	prog, err := CompileBytes([]byte("x context(\"tenant\", \"default\") + \"-suffix\"\n"), &Options{Context: map[string]any{"tenant": "acme"}})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if got := prog.Body["x"]; got != "acme-suffix" {
		t.Fatalf("x = %#v", got)
	}
}

// An unknown multi-argument function keeps its $call marker, but the
// marker must be acyclic and JSON-marshalable even after further VM
// operations reuse the operand stack.
func TestUnknownCallMarkerIsAcyclic(t *testing.T) {
	prog, err := CompileExpression(`unknownfn("a", "b")`)
	if err != nil {
		t.Fatalf("compile expression: %v", err)
	}
	v, err := prog.Eval(nil, nil)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marker not marshalable: %v", err)
	}
	if string(b) != `{"$call":"unknownfn","args":["a","b"]}` {
		t.Fatalf("marker = %s", b)
	}
}

// A host function retaining its args must not observe VM stack reuse.
func TestHostFunctionArgsAreNotStackAliased(t *testing.T) {
	var retained []any
	opts := &EvalOptions{Functions: map[string]EvalFunction{
		"keep": func(args []any, _ *EvalOptions) (any, error) {
			retained = args
			return "kept", nil
		},
	}}
	prog, err := CompileExpression(`keep("a", "b") + "-done"`)
	if err != nil {
		t.Fatalf("compile expression: %v", err)
	}
	v, err := prog.Eval(nil, opts)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if v != "kept-done" {
		t.Fatalf("v = %#v", v)
	}
	if len(retained) != 2 || retained[0] != "a" || retained[1] != "b" {
		t.Fatalf("retained args mutated by VM stack reuse: %#v", retained)
	}
}

// Composite + scalar is an error, never a fmt walk of a possibly cyclic
// value.
func TestPlusRejectsCompositeOperands(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	prog, err := CompileExpression(`x + "/c"`)
	if err != nil {
		t.Fatalf("compile expression: %v", err)
	}
	if _, err := prog.Eval(map[string]any{"x": cyclic}, nil); err == nil {
		t.Fatal("expected error for cyclic map + string")
	}
}
