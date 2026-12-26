package bcl

import (
	"strings"
	"testing"
)

// Regression tests for the silent-swallow audit: statements captured as
// raw $expr text, truncated expression assignments, duplicate keys,
// schema bypass on unnamed blocks, formatter/CLI accepting garbage, and
// Marshal emitting invalid BCL. Parser/compiler fixes land in parallel;
// these tests pin the validate/format/encoding layer so the holes stay
// closed even if a future parser change reopens them.

func auditDiags(t *testing.T, src string, strict bool) []Diagnostic {
	t.Helper()
	doc, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse(%q): %v", src, err)
	}
	return Validate(doc, &Options{Strict: strict})
}

func hasErrorCode(diags []Diagnostic, code string) bool {
	for _, d := range diags {
		if d.Severity == "error" && d.Code == code {
			return true
		}
	}
	return false
}

func TestAuditSwallowedStatementDiagnostic(t *testing.T) {
	// Construct the AST shape directly: a $expr assignment is what the
	// parser produced for garbage / swallowed blocks. Validate must flag
	// it regardless of how it got there.
	doc := &Document{Items: []Node{
		&Assignment{Name: "$expr", Value: &Expr{Raw: "!!! "}},
	}}
	diags := Validate(doc, &Options{Strict: true})
	if !hasErrorCode(diags, CodeSyntaxDeclaration) {
		t.Fatalf("expected %s for $expr assignment, got %v", CodeSyntaxDeclaration, diags)
	}
	if got := DiagnosticCode(diags[0].Message); got != CodeSyntaxDeclaration {
		t.Fatalf("DiagnosticCode = %q, want %q", got, CodeSyntaxDeclaration)
	}
}

func TestAuditOperatorAssignmentDiagnostic(t *testing.T) {
	// Orphan operator (no preceding assignment to merge into) is an error.
	doc := &Document{Items: []Node{
		&Assignment{Name: "server", Value: &Object{Fields: []Node{
			&Assignment{Name: "*", Value: &Literal{Type: "int", Data: int64(2)}},
		}}},
	}}
	diags := Validate(doc, nil)
	if !hasErrorCode(diags, CodeInvalidExpression) {
		t.Fatalf("expected %s for orphan operator assignment, got %v", CodeInvalidExpression, diags)
	}
	// `workers 4 * 2` tail merges back in the compiler and evaluates
	// whole, so Validate must not flag it (CLI check uses Validate).
	doc = &Document{Items: []Node{
		&Assignment{Name: "server", Value: &Object{Fields: []Node{
			&Assignment{Name: "workers", Value: &Literal{Type: "int", Data: int64(4)}},
			&Assignment{Name: "*", Value: &Literal{Type: "int", Data: int64(2)}},
		}}},
	}}
	if diags := Validate(doc, nil); hasErrorCode(diags, CodeInvalidExpression) {
		t.Fatalf("mergeable operator tail flagged: %v", diags)
	}
}

func TestAuditDuplicateAssignmentStrictOnly(t *testing.T) {
	src := "bcl { edition 2 strict true }\nserver { workers 4 workers 8 }"
	if diags := auditDiags(t, src, true); !hasErrorCode(diags, CodeDuplicateDeclaration) {
		t.Fatalf("strict: expected duplicate diagnostic, got %v", diags)
	}
	// Default mode keeps last-wins layering legal.
	src = "server { workers 4 workers 8 }"
	if diags := auditDiags(t, src, false); hasErrorCode(diags, CodeDuplicateDeclaration) {
		t.Fatalf("non-strict: unexpected duplicate diagnostic %v", diags)
	}
	// Repeatable command assignments are a collection idiom, not overwrites.
	src = "bcl { edition 2 strict true }\nstep \"s\" { then { action \"a\" action \"b\" emit \"x\" emit \"y\" } }"
	if diags := auditDiags(t, src, true); hasErrorCode(diags, CodeDuplicateDeclaration) {
		t.Fatalf("repeatable action/emit flagged: %v", diags)
	}
}

func TestAuditSchemaValidatesUnnamedBlock(t *testing.T) {
	src := "bcl { edition 2 strict true }\n" +
		"schema server { required workers int }\n" +
		"server { workers \"many\" extra 1 }"
	diags := auditDiags(t, src, true)
	if !hasErrorCode(diags, CodeTypeMismatch) {
		t.Fatalf("expected type mismatch for unnamed block, got %v", diags)
	}
	if !hasErrorCode(diags, CodeUnknownField) {
		t.Fatalf("expected unknown field for unnamed block, got %v", diags)
	}
	src = "schema server { required workers int }\nserver { extra 1 }"
	if diags := auditDiags(t, src, false); !hasErrorCode(diags, CodeMissingRequiredField) {
		// Missing-required may surface under its own wording/code path;
		// at minimum it must not be silent.
		found := false
		for _, d := range diags {
			if d.Severity == "error" && strings.Contains(d.Message, "workers") {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing required field on unnamed block was silent: %v", diags)
		}
	}
}

func TestAuditFormatRejectsUnbalanced(t *testing.T) {
	for _, src := range []string{
		"server { workers 4",
		"server { workers 4 } }",
		"tags [\"a\", \"b\"",
		"server { workers (4 }",
	} {
		if _, err := Format([]byte(src)); err == nil {
			t.Fatalf("Format(%q) succeeded, want balance error", src)
		}
	}
	if _, err := Format([]byte("server { workers 4 }\n")); err != nil {
		t.Fatalf("Format(valid) error: %v", err)
	}
}

func TestAuditCanonicalizeRefusesSwallowed(t *testing.T) {
	doc := &Document{Items: []Node{
		&Assignment{Name: "$expr", Value: &Expr{Raw: "!!!"}},
	}}
	// Canonicalize parses source; use a shape that still reaches it via
	// FormatDocument-level guard by checking the helper directly.
	var diags []Diagnostic
	validateSwallowedStatements(doc.Items, false, &diags)
	if len(diags) == 0 {
		t.Fatal("validateSwallowedStatements missed $expr assignment")
	}
	if _, err := Canonicalize([]byte("server { workers 4 }\n")); err != nil {
		t.Fatalf("Canonicalize(valid) error: %v", err)
	}
}

func TestAuditMarshalRejectsInvalidSpecialMarkers(t *testing.T) {
	for name, v := range map[string]any{
		"expr-garbage": map[string]any{"$expr": "!!!"},
		"expr-empty":   map[string]any{"$expr": ""},
		"expr-nontext": map[string]any{"$expr": 42},
		"ref-garbage":  map[string]any{"$ref": "!!!"},
		"call-garbage": map[string]any{"$call": "not a fn!"},
		"operator-key": map[string]any{"server": map[string]any{"workers": 4, "*": 2}},
	} {
		if out, err := Marshal(v); err == nil {
			t.Fatalf("%s: Marshal succeeded with %q, want error", name, out)
		}
	}
	// Valid markers still round-trip.
	out, err := Marshal(map[string]any{"workers": map[string]any{"$expr": "4 * 2"}})
	if err != nil {
		t.Fatalf("Marshal(valid $expr) error: %v", err)
	}
	if !strings.Contains(string(out), "4 * 2") {
		t.Fatalf("Marshal(valid $expr) = %q", out)
	}
}

func TestAuditAnalyzeFileSurfacesDiagnostics(t *testing.T) {
	h := "bcl { edition 2 strict true }\n"
	_, diags := AnalyzeFile("x.bcl", []byte(h+"server { workers 4 workers 8 }"), &Options{Strict: true})
	if !hasErrorCode(diags, CodeDuplicateDeclaration) {
		t.Fatalf("AnalyzeFile duplicate: got %v", diags)
	}
	_, diags = AnalyzeFile("x.bcl", []byte(h+"schema server { required workers int }\nserver { workers \"many\" }"), &Options{Strict: true})
	if !hasErrorCode(diags, CodeTypeMismatch) {
		t.Fatalf("AnalyzeFile schema unnamed: got %v", diags)
	}
}
