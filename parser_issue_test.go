package bcl

import (
	"strings"
	"testing"
)

// Regression tests for parser defects found integrating Sutra definitions:
// keyword/builtin names swallowed as $expr instead of blocks, nested named
// blocks collapsing, and top-level garbage parsing silently.

func parseOneBlock(t *testing.T, src string) *Block {
	t.Helper()
	doc, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse(%q) error: %v", src, err)
	}
	if len(doc.Items) != 1 {
		t.Fatalf("Parse(%q) items = %d, want 1: %#v", src, len(doc.Items), doc.Items)
	}
	blk, ok := doc.Items[0].(*Block)
	if !ok {
		t.Fatalf("Parse(%q) item = %T (%#v), want *Block", src, doc.Items[0], doc.Items[0])
	}
	return blk
}

func TestKeywordNamesAsNamedBlockTypes(t *testing.T) {
	for _, typ := range []string{
		"map", "field", "include", // command-statement keywords
		"errors", "session", "filter", "reduce", // builtin/keyword names
		"not", "import", "type", "let", "fn",
	} {
		blk := parseOneBlock(t, typ+` basic { wire "a" target "b" }`)
		if blk.Type != typ || blk.ID != "basic" {
			t.Errorf("%s block = type %q id %q, want %q/basic", typ, blk.Type, blk.ID, typ)
		}
		if len(blk.Body) != 2 {
			t.Errorf("%s block body = %d nodes, want 2 assignments", typ, len(blk.Body))
		}
	}
	// String and number IDs work for keyword block types too.
	if blk := parseOneBlock(t, `map "basic" { wire "a" }`); blk.Type != "map" || blk.ID != "basic" {
		t.Errorf("string-id map block = %q/%q", blk.Type, blk.ID)
	}
	if blk := parseOneBlock(t, `field 3 { wire "a" }`); blk.Type != "field" || blk.ID != "3" {
		t.Errorf("number-id field block = %q/%q", blk.Type, blk.ID)
	}
}

func TestKeywordNamesAsUnnamedBlocks(t *testing.T) {
	for _, typ := range []string{"map", "field", "include", "errors", "session"} {
		blk := parseOneBlock(t, typ+` { entries [{ name "x" wire "404" }] }`)
		if blk.Type != typ || blk.ID != "" {
			t.Errorf("unnamed %s block = type %q id %q", typ, blk.Type, blk.ID)
		}
	}
}

func TestCommandStatementsStillParse(t *testing.T) {
	// Non-block command forms stay raw $expr command statements.
	for _, src := range []string{
		`transform { map "department" to user.department }`,
		`form { field user_uid }`,
		`include "./rules/*.bcl"`,
		`deduplication { field user_uid }`,
	} {
		doc, err := Parse([]byte(src))
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", src, err)
		}
		found := false
		var walk func(nodes []Node)
		walk = func(nodes []Node) {
			for _, n := range nodes {
				switch x := n.(type) {
				case *Assignment:
					if x.Name == "$expr" {
						found = true
					}
					if obj, ok := x.Value.(*Object); ok {
						walk(obj.Fields)
					}
				case *Block:
					walk(x.Body)
				}
			}
		}
		walk(doc.Items)
		if !found {
			t.Errorf("Parse(%q): no $expr command statement preserved in %#v", src, doc.Items)
		}
	}
	// Declaration forms of the same keywords are untouched.
	for _, src := range []string{
		"import \"./other.bcl\"",
		"type alias = string",
		"let workers = 4",
		"fn double(n) { return n * 2 }",
		"const limit = 10",
		"param region string { required true }",
		"schema server { required address string }",
	} {
		if _, err := Parse([]byte(src)); err != nil {
			t.Errorf("Parse(%q) error: %v", src, err)
		}
	}
}

func TestNestedNamedBlocks(t *testing.T) {
	blk := parseOneBlock(t, `message frame { field type { wire "u8" } field payload { wire "bytes" } }`)
	if blk.Type != "message" || blk.ID != "frame" || len(blk.Body) != 2 {
		t.Fatalf("outer block = %q/%q body %d", blk.Type, blk.ID, len(blk.Body))
	}
	for i, wantID := range []string{"type", "payload"} {
		inner, ok := blk.Body[i].(*Block)
		if !ok {
			t.Fatalf("body[%d] = %T, want nested *Block", i, blk.Body[i])
		}
		if inner.Type != "field" || inner.ID != wantID {
			t.Errorf("inner[%d] = %q/%q, want field/%s", i, inner.Type, inner.ID, wantID)
		}
	}
	// Arbitrary depth, mixed named/unnamed/keyword.
	deep := parseOneBlock(t, `protocol amqp { message frame { field type { meta { wire "u8" } } } errors { entries [{ name "x" wire "404" }] } }`)
	msg, ok := deep.Body[0].(*Block)
	if !ok || msg.Type != "message" {
		t.Fatalf("deep body[0] = %T, want message block", deep.Body[0])
	}
	fld, ok := msg.Body[0].(*Block)
	if !ok || fld.Type != "field" || fld.ID != "type" {
		t.Fatalf("deep field = %T, want field/type block", msg.Body[0])
	}
	if _, ok := fld.Body[0].(*Assignment); !ok {
		t.Errorf("deep meta = %T, want assignment object (unnamed lowercase)", fld.Body[0])
	}
	errs, ok := deep.Body[1].(*Block)
	if !ok || errs.Type != "errors" {
		t.Errorf("deep body[1] = %T, want errors block", deep.Body[1])
	}
	// Normalized output carries the nested blocks, no $expr collapse.
	n, err := CompileBytes([]byte("bcl { edition 2 strict true }\n"+`map basic { wire "a" } message frame { field type { wire "u8" } } errors { entries [{ name "x" wire "404" }] }`), &Options{Strict: true})
	if err != nil {
		t.Fatalf("CompileBytes error: %v", err)
	}
	if len(n.Diagnostics) != 0 {
		t.Fatalf("diagnostics = %v", n.Diagnostics)
	}
	types := map[string]bool{}
	for _, b := range n.Blocks {
		if typ, _ := b["type"].(string); typ != "" {
			types[typ] = true
		}
	}
	for _, want := range []string{"map", "message", "errors"} {
		if !types[want] {
			t.Errorf("normalized blocks missing type %q: %v", want, n.Blocks)
		}
	}
	if _, bad := n.Body["$expr"]; bad {
		t.Errorf("normalized body still has $expr collapse: %v", n.Body)
	}
}

func TestGarbageExpressionStatementsError(t *testing.T) {
	for _, src := range []string{
		"!!! ###",
		"!!!",
		"---",
		"(((",
		"!",
		"-",
		"protocol x { !!! }",
		"bcl { edition 2 strict true }\n!!! ###",
	} {
		_, err := Parse([]byte(src))
		if err == nil {
			t.Errorf("Parse(%q) succeeded, want error", src)
			continue
		}
		if !strings.Contains(err.Error(), CodeInvalidExpression) {
			t.Errorf("Parse(%q) error = %v, want code %s", src, err, CodeInvalidExpression)
		}
		if !strings.Contains(err.Error(), ":1:") && !strings.Contains(err.Error(), ":2:") {
			t.Errorf("Parse(%q) error lacks position: %v", src, err)
		}
		if _, err := CompileBytes([]byte(src), &Options{Strict: true}); err == nil {
			t.Errorf("CompileBytes(%q) succeeded, want error", src)
		}
	}
}

func TestValidExpressionStatementsStillParse(t *testing.T) {
	for _, src := range []string{
		"!true",
		"-5",
		"(1 + 2)",
		"not true",
		"let xs = [1, 2]\napp { doubled map(xs, x => x * 2) }",
		"when { a >= 70 b < 0.9 }",
		"q { include { roles groups attrs } }",
		`server { address ":8080" workers 4 }`,
	} {
		if _, err := Parse([]byte(src)); err != nil {
			t.Errorf("Parse(%q) error: %v", src, err)
		}
	}
}
