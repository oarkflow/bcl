package bcl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func phase0Diags(t *testing.T, src string) []Diagnostic {
	t.Helper()
	doc, err := Parse([]byte(src))
	if err != nil {
		if list, ok := err.(ErrorList); ok {
			return list
		}
		t.Fatalf("parse: %v", err)
	}
	return Validate(doc, &Options{})
}

func phase0HasCode(diags []Diagnostic, code, substr string) bool {
	for _, d := range diags {
		if d.Code == code && strings.Contains(d.Message, substr) {
			return true
		}
	}
	return false
}

func TestPhase0UnknownSchemaTypeDiagnostic(t *testing.T) {
	diags := phase0Diags(t, "schema server {\n required port itn\n}\n")
	if !phase0HasCode(diags, CodeUnknownType, `unknown type "itn"`) {
		t.Fatalf("expected unknown type diagnostic, got %#v", diags)
	}
	found := false
	for _, d := range diags {
		if strings.Contains(d.Message, `did you mean "int"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected did-you-mean suggestion, got %#v", diags)
	}
}

func TestPhase0UnknownParamAndCompositionTypes(t *testing.T) {
	diags := phase0Diags(t, `
param tenant strng { required true }
schema thing {
  required owner string ref MissingSchema
  required payload object all_of [AlsoMissing]
}
`)
	if !phase0HasCode(diags, CodeUnknownType, `"strng"`) {
		t.Fatalf("param type not diagnosed: %#v", diags)
	}
	if !phase0HasCode(diags, CodeUnknownType, `"MissingSchema"`) {
		t.Fatalf("ref type not diagnosed: %#v", diags)
	}
	if !phase0HasCode(diags, CodeUnknownType, `"AlsoMissing"`) {
		t.Fatalf("composition type not diagnosed: %#v", diags)
	}
}

func TestPhase0NamedSchemaRefAndCompositionValidate(t *testing.T) {
	src := `
schema Address {
  required city string
  required zip string
}
schema person {
  required name string
  required address object ref Address
  required backup object any_of [Address, string]
  required primary object all_of [Address]
  optional nickname string not int
}
person "ada" {
  name "Ada"
  address { city "Kathmandu" }
  backup { city "Pokhara" zip "33700" }
  primary { zip "44600" }
}
`
	diags := phase0Diags(t, src)
	// address is missing zip (ref), primary is missing city (all_of).
	joined := FormatDiagnostics(diags)
	if !strings.Contains(joined, "zip") || !strings.Contains(joined, "city") {
		t.Fatalf("named schema ref/composition not enforced:\n%s", joined)
	}
}

func TestPhase0SchemaRuntimeRegistryComposition(t *testing.T) {
	schema := map[string]any{
		"fields": []map[string]any{
			{"name": "address", "type": "object", "required": true, "ref": "Address"},
			{"name": "contact", "type": "object", "required": true, "one_of": []string{"Address", "string"}},
			{"name": "mode", "type": "object", "required": true, "if": "Address", "then": "Address", "else": "string"},
		},
		"schemas": map[string]any{
			"Address": map[string]any{"fields": []map[string]any{
				{"name": "city", "type": "string", "required": true},
			}},
		},
	}
	diags := ValidateSchemaValue("Person", schema, map[string]any{
		"address": map[string]any{},
		"contact": map[string]any{"city": "KTM"},
		"mode":    map[string]any{},
	})
	if len(diags) == 0 {
		t.Fatal("expected composition/ref diagnostics")
	}
	for _, d := range diags {
		if d.Code == "" {
			t.Fatalf("diagnostic without code: %#v", d)
		}
	}
	// Recursive schema must terminate.
	recursive := map[string]any{
		"fields": []map[string]any{
			{"name": "child", "type": "Node", "required": false},
			{"name": "value", "type": "int", "required": true},
		},
		"schemas": map[string]any{},
	}
	recursive["schemas"].(map[string]any)["Node"] = recursive
	diags = ValidateSchemaValue("Node", recursive, map[string]any{
		"value": 1,
		"child": map[string]any{"value": "not-an-int"},
	})
	if len(diags) == 0 {
		t.Fatal("expected recursive schema diagnostic")
	}
}

func TestPhase0GenericAndUnionTypes(t *testing.T) {
	src := `
schema config {
  required ports list<int>
  required labels map<string, int>
  required pair tuple<string, int>
  required level string|int
}
config "main" {
  ports [80, "https"]
  labels { web "high" }
  pair ["web", "eighty"]
  level true
}
`
	diags := phase0Diags(t, src)
	for _, field := range []string{"ports", "labels", "pair", "level"} {
		if !phase0HasCode(diags, CodeTypeMismatch, `"`+field+`"`) {
			t.Fatalf("expected type mismatch for %s, got %#v", field, diags)
		}
	}
	good := `
schema config {
  required ports list<int>
  required labels map<string, int>
  required level string|int
}
config "main" {
  ports [80, 443]
  labels { web 3 }
  level "high"
}
`
	for _, d := range phase0Diags(t, good) {
		if d.Severity == "error" {
			t.Fatalf("valid generic/union document rejected: %#v", d)
		}
	}
}

func TestPhase0NumericLiterals(t *testing.T) {
	n, err := CompileBytes([]byte(`
a 1e10
b 1.5e-3
c 0xFF
d 0o755
e 0b1010
f 1_000_000
g 5s
h 1h30m
i 512MB
j 2026-01-02
`), &Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if n.Body["a"] != 1e10 {
		t.Fatalf("1e10 = %#v, want float 1e10", n.Body["a"])
	}
	if n.Body["c"] != int64(255) || n.Body["d"] != int64(493) || n.Body["e"] != int64(10) || n.Body["f"] != int64(1000000) {
		t.Fatalf("based/underscore ints wrong: %#v", n.Body)
	}
	for _, bad := range []string{"x 1.2.3\n", "x 99999999999999999999999\n", "x 2026-99-99\n", "x 5x\n", "x 0xZZ\n", "x 1__000\n"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("expected invalid literal error for %q", bad)
		} else if list, ok := err.(ErrorList); ok && !phase0HasCode(list, CodeInvalidLiteral, "invalid literal") {
			t.Fatalf("expected BCL0004 for %q, got %#v", bad, list)
		}
	}
}

func TestPhase0StringEscapesAndBOM(t *testing.T) {
	n, err := CompileBytes([]byte("\ufeffname \"a\\rb\\u0041\\x42\\t\"\n"), &Options{})
	if err != nil {
		t.Fatalf("compile BOM/escapes: %v", err)
	}
	if n.Body["name"] != "a\rbAB\t" {
		t.Fatalf("decoded string = %q", n.Body["name"])
	}
	if _, err := Parse([]byte(`name "bad\qescape"` + "\n")); err == nil {
		t.Fatal("expected invalid escape diagnostic")
	} else if list, ok := err.(ErrorList); ok && !phase0HasCode(list, CodeInvalidLiteral, "invalid escape") {
		t.Fatalf("expected BCL0004 invalid escape, got %#v", list)
	}
}

func TestPhase0ConstOrderAndCycle(t *testing.T) {
	n, err := CompileBytes([]byte(`
const A = B
const B = 42
value A
obj { nested B }
`), &Options{})
	if err != nil {
		t.Fatalf("forward const reference: %v", err)
	}
	if n.Body["value"] != int64(42) || n.Constants["A"] != int64(42) {
		t.Fatalf("const resolution wrong: body=%#v constants=%#v", n.Body, n.Constants)
	}
	_, err = CompileBytes([]byte("const A = B\nconst B = A\nvalue A\n"), &Options{})
	if err == nil || !strings.Contains(err.Error(), "cyclic constant") {
		t.Fatalf("expected const cycle diagnostic, got %v", err)
	}
}

func TestPhase0CompileSurfacesValidationStrictFails(t *testing.T) {
	src := []byte("schema server {\n required port itn\n}\nserver { port 8080 }\n")
	n, err := CompileBytes(src, &Options{})
	if err != nil {
		t.Fatalf("non-strict compile should surface, not fail: %v", err)
	}
	if !phase0HasCode(n.Diagnostics, CodeUnknownType, `"itn"`) {
		t.Fatalf("validation diagnostics not surfaced: %#v", n.Diagnostics)
	}
	if _, err := CompileBytes(src, &Options{Strict: true}); err == nil {
		t.Fatal("strict compile must fail on validation errors")
	}
}

func TestPhase0UnknownProfileAndOverrideTarget(t *testing.T) {
	if _, err := CompileBytes([]byte("profile \"dev\" { server { port 81 } }\nserver { port 80 }\n"), &Options{Profile: "nope"}); err == nil ||
		!strings.Contains(err.Error(), `unknown profile "nope"`) {
		t.Fatalf("expected unknown profile diagnostic, got %v", err)
	}
	if _, err := CompileBytes([]byte("override missing \"thing\" {\n port 81\n}\n"), &Options{}); err == nil ||
		!strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected override target diagnostic, got %v", err)
	}
	if _, err := CompileBytes([]byte("server \"web\" { port 80 }\noverride server \"web\" {\n port 81\n}\n"), &Options{}); err != nil {
		t.Fatalf("valid override rejected: %v", err)
	}
}

func TestPhase0EnvFileNotReadWithoutAllowEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET_FROM_ENV=leaked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := []byte("env_file \".env\"\nvalue env(\"SECRET_FROM_ENV\", \"fallback\")\n")
	n, err := CompileBytes(src, &Options{BaseDir: dir, Env: func(string) (string, bool) { return "", false }})
	if err == nil {
		t.Fatal("expected capability diagnostic")
	}
	if n != nil && n.Body["value"] == "leaked" {
		t.Fatal("env file was read without AllowEnv")
	}
	n, err = CompileBytes(src, &Options{BaseDir: dir, AllowEnv: true, Env: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatalf("AllowEnv compile: %v", err)
	}
	if n.Body["value"] != "leaked" {
		t.Fatalf("env file value not loaded with AllowEnv: %#v", n.Body)
	}
}

func TestPhase0ImportRootConfinement(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{allowed, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.bcl"), []byte("leaked true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allowed, "ok.bcl"), []byte("fine true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := &Options{BaseDir: allowed, ResolveImports: true, AllowedImportRoots: []string{allowed}}
	if _, err := CompileBytes([]byte("import \"../outside/secret.bcl\"\n"), opts); err == nil ||
		!strings.Contains(err.Error(), "outside the allowed import roots") {
		t.Fatalf("expected confinement diagnostic, got %v", err)
	}
	n, err := CompileBytes([]byte("import \"./ok.bcl\"\n"), opts)
	if err != nil || n.Body["fine"] != true {
		t.Fatalf("allowed import failed: n=%#v err=%v", n, err)
	}
}

func TestPhase0OptionsNotMutatedAndNamespaceInherits(t *testing.T) {
	opts := &Options{
		Profile: "dev",
		EvalFunctions: map[string]EvalFunction{
			"shout": func(args []any, opts *EvalOptions) (any, error) { return "SHOUTED", nil },
		},
	}
	src := []byte(`
bcl { version "1.0" strict true }
profile "dev" { debug true }
namespace inner {
  greeting "${shout()}"
}
active_profile "dev"
`)
	n, err := CompileBytes(src, opts)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	ns, _ := n.Namespaces["inner"].(map[string]any)
	body, _ := ns["body"].(map[string]any)
	if body["greeting"] != "SHOUTED" {
		t.Fatalf("namespace did not inherit host functions: %#v", n.Namespaces)
	}
	if opts.Profile != "dev" || opts.Strict || opts.BaseDir != "" || len(opts.EnvFiles) != 0 {
		t.Fatalf("caller Options mutated: %#v", opts)
	}
}

func TestPhase0Redaction(t *testing.T) {
	src := []byte(`
schema server {
  required host string
  required token string sensitive
}
server {
  host "example.com"
  token "super-secret-value"
}
`)
	n, err := CompileBytes(src, &Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	raw, err := n.JSON(true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "super-secret-value") {
		t.Fatalf("Normalized.JSON(true) leaked secret:\n%s", raw)
	}
	// Original must be untouched by redacted JSON.
	raw, err = n.JSON(false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "super-secret-value") {
		t.Fatal("redacted JSON mutated the original document")
	}
	n, err = CompileBytes(src, &Options{Redact: true})
	if err != nil {
		t.Fatalf("redact compile: %v", err)
	}
	raw, err = n.JSON(false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "super-secret-value") {
		t.Fatalf("Options.Redact leaked secret:\n%s", raw)
	}
}

func TestPhase0DeterministicSortedDiagnostics(t *testing.T) {
	src := `
schema zeta { required a itn }
schema alpha { required b strng }
`
	first := FormatDiagnostics(phase0Diags(t, src))
	for i := 0; i < 5; i++ {
		if got := FormatDiagnostics(phase0Diags(t, src)); got != first {
			t.Fatalf("diagnostics not deterministic:\n%s\n---\n%s", first, got)
		}
	}
	diags := phase0Diags(t, src)
	for i := 1; i < len(diags); i++ {
		if diags[i].Span.Start.Line < diags[i-1].Span.Start.Line {
			t.Fatalf("diagnostics not sorted by position: %#v", diags)
		}
	}
}

func TestPhase0GTEFieldClauseParses(t *testing.T) {
	doc, err := Parse([]byte(`
schema range {
  required low int
  required high int gte_field low
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, item := range doc.Items {
		if schema, ok := item.(*SchemaDecl); ok {
			for _, f := range schema.Fields {
				if f.Name == "high" {
					if f.Type != "int" || f.GTEField != "low" {
						t.Fatalf("gte_field mis-parsed: type=%q gte_field=%q", f.Type, f.GTEField)
					}
					return
				}
			}
		}
	}
	t.Fatal("schema not found")
}
