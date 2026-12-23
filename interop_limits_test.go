package bcl

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestInteropTOMLSpec(t *testing.T) {
	src := `
title = "TOML Example"
literal = 'C:\Users\nodejs\templates'
multiline = """
Roses are red
Violets are blue"""
trimmed = """
  The first newline is
  trimmed in raw strings.
     All other whitespace
     is preserved.
  """
line_ending = """\
  The quick brown \
  fox jumps over \
  the lazy dog."""
ml_literal = '''
The first newline is
trimmed in raw strings.
   All other whitespace
   is preserved.
'''
quotes = """Here are fifteen quotation marks: ""\"""\"""\"""\"""\"."""
apos = ''''That,' she said, 'is still pointless.''''
hex = 0xDEADBEEF
oct = 0o755
bin = 0b11010110
underscored = 1_000_000
float_underscored = 224_617.445_991_228
exp = 1e6
neg_exp = -2E-2
both = 6.626e-34
pos_inf = inf
neg_inf = -inf
not_a_number = nan
neg_nan = -nan
mixed = [1, "two", 3.0, true, [4, 5], { x = 6 }]
nested_arrays = [[1, 2], ["a", "b"]]
offset_dt = 1979-05-27T07:32:00Z
offset_dt2 = 1979-05-27 00:32:00.999999-07:00
local_dt = 1979-05-27T07:32:00
local_date = 1979-05-27
local_time = 07:32:00.5
"quoted key" = 1
'bare key' = 2
"" = "empty key"
dotted.one = 1
dotted.two = 2
point = { x = 1, y = 2 }
nested_inline = { a = { b = { c = 3 } }, d.e = 4 }

[server]
host = "localhost"

[server.tls]
enabled = true

[[products]]
name = "Hammer"
sku = 738594937

[[products]]
name = "Nail"
sku = 284758393
color = "gray"

[[fruits]]
name = "apple"

[fruits.physical]
color = "red"
shape = "round"

[[fruits.varieties]]
name = "red delicious"

[[fruits.varieties]]
name = "granny smith"

[[fruits]]
name = "banana"

[[fruits.varieties]]
name = "plantain"
`
	m, err := ParseTOML([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if m["literal"] != `C:\Users\nodejs\templates` {
		t.Fatalf("literal = %q", m["literal"])
	}
	if m["multiline"] != "Roses are red\nViolets are blue" {
		t.Fatalf("multiline = %q", m["multiline"])
	}
	if !strings.HasPrefix(m["trimmed"].(string), "  The first newline is\n") {
		t.Fatalf("trimmed = %q", m["trimmed"])
	}
	if m["line_ending"] != "The quick brown fox jumps over the lazy dog." {
		t.Fatalf("line_ending = %q", m["line_ending"])
	}
	if !strings.HasPrefix(m["ml_literal"].(string), "The first newline is\n") {
		t.Fatalf("ml_literal = %q", m["ml_literal"])
	}
	if m["apos"] != `'That,' she said, 'is still pointless.'` {
		t.Fatalf("apos = %q", m["apos"])
	}
	if m["hex"] != int64(0xDEADBEEF) || m["oct"] != int64(0o755) || m["bin"] != int64(0b11010110) {
		t.Fatalf("ints = %v %v %v", m["hex"], m["oct"], m["bin"])
	}
	if m["underscored"] != int64(1000000) || m["float_underscored"] != 224617.445991228 {
		t.Fatalf("underscored = %v %v", m["underscored"], m["float_underscored"])
	}
	if !math.IsInf(m["pos_inf"].(float64), 1) || !math.IsInf(m["neg_inf"].(float64), -1) {
		t.Fatal("inf not preserved")
	}
	if !math.IsNaN(m["not_a_number"].(float64)) || math.Signbit(m["not_a_number"].(float64)) {
		t.Fatal("nan not preserved")
	}
	if !math.IsNaN(m["neg_nan"].(float64)) || !math.Signbit(m["neg_nan"].(float64)) {
		t.Fatal("-nan sign not preserved")
	}
	if _, ok := m["offset_dt"].(time.Time); !ok {
		t.Fatalf("offset_dt type %T", m["offset_dt"])
	}
	if m["local_dt"] != LocalDateTime("1979-05-27T07:32:00") {
		t.Fatalf("local_dt = %#v", m["local_dt"])
	}
	if m["local_date"] != LocalDate("1979-05-27") || m["local_time"] != LocalTime("07:32:00.5") {
		t.Fatalf("local date/time = %#v %#v", m["local_date"], m["local_time"])
	}
	if m[""] != "empty key" || m["quoted key"] != int64(1) {
		t.Fatalf("quoted keys = %#v", m)
	}
	fruits := m["fruits"].([]any)
	if len(fruits) != 2 {
		t.Fatalf("fruits = %#v", fruits)
	}
	apple := fruits[0].(map[string]any)
	if apple["physical"].(map[string]any)["color"] != "red" {
		t.Fatalf("apple physical = %#v", apple)
	}
	if len(apple["varieties"].([]any)) != 2 || len(fruits[1].(map[string]any)["varieties"].([]any)) != 1 {
		t.Fatalf("varieties = %#v", fruits)
	}
	// Round trip: value -> TOML -> value (NaN compared specially).
	encoded, err := MarshalTOML(m)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseTOML(encoded)
	if err != nil {
		t.Fatalf("reparse %s: %v", encoded, err)
	}
	if !tomlValuesEqual(m, again) {
		t.Fatalf("TOML round trip mismatch:\n%s\nfirst %#v\nagain %#v", encoded, m, again)
	}
}

func tomlValuesEqual(a, b any) bool {
	if af, ok := a.(float64); ok {
		bf, ok := b.(float64)
		return ok && (af == bf || math.IsNaN(af) && math.IsNaN(bf) && math.Signbit(af) == math.Signbit(bf))
	}
	if at, ok := a.(time.Time); ok {
		bt, ok := b.(time.Time)
		return ok && at.Equal(bt)
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if !tomlValuesEqual(v, y[k]) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !tomlValuesEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func TestInteropTOMLErrors(t *testing.T) {
	for label, src := range map[string]string{
		"duplicate key":        "a = 1\na = 2\n",
		"redefine table":       "[a]\nx = 1\n[a]\ny = 2\n",
		"dotted then table":    "a.b = 1\n[a]\nc = 2\n",
		"table then dotted":    "[a.b]\nx = 1\n[a]\nb.c = 2\n",
		"inline extend":        "a = {b = 1}\na.c = 2\n",
		"static array append":  "a = [{x = 1}]\n[[a]]\ny = 2\n",
		"value then table":     "a = 1\n[a]\nx = 2\n",
		"leading zero":         "a = 01\n",
		"bad underscore":       "a = 1__2\n",
		"trailing underscore":  "a = 1_\n",
		"signed hex":           "a = +0x1\n",
		"float no frac digits": "a = 1.\n",
		"float leading zero":   "a = 01.5\n",
		"bad date":             "a = 2023-02-30\n",
		"bad time":             "a = 24:00:00\n",
		"bad offset":           "a = 1979-05-27T07:32:00+25:00\n",
		"bad escape":           `a = "\q"`,
		"unterminated string":  `a = "x`,
		"trailing comma inl":   "a = {b = 1,}\n",
		"inline dup":           "a = {b = 1, b = 2}\n",
		"inline dotted dup":    "a = {b.c = 1, b = 2}\n",
		"bare word":            "a = hello\n",
		"missing value":        "a =\n",
		"array missing comma":  "a = [1 2]\n",
	} {
		if _, err := ParseTOML([]byte(src)); err == nil {
			t.Fatalf("%s: expected error for %q", label, src)
		}
	}
	// Out-of-order table definition is legal.
	m, err := ParseTOML([]byte("[x.y.z]\na = 1\n[x]\nb = 2\n"))
	if err != nil {
		t.Fatalf("out-of-order tables: %v", err)
	}
	if m["x"].(map[string]any)["b"] != int64(2) {
		t.Fatalf("x = %#v", m["x"])
	}
}

func TestInteropYAMLAnchorsMergeTags(t *testing.T) {
	src := `
defaults: &defaults
  adapter: postgresql
  host: localhost
  retries: 3
development:
  <<: *defaults
  database: dev_db
production:
  <<: *defaults
  host: db.example.com
  database: prod_db
list_merge:
  <<: [{a: 1, b: 1}, {b: 2, c: 2}]
  b: 99
anchored_scalar: &answer 42
alias_scalar: *answer
anchored_list: &items
  - one
  - two
alias_list: *items
str_tag: !!str 123
int_tag: !!int "0x10"
float_tag: !!float "1.5"
bool_tag: !!bool yes
null_tag: !!null ""
binary_tag: !!binary "SGVsbG8="
timestamp_tag: !!timestamp "2001-12-15T02:59:43.1Z"
custom_tag: !mytag hello
verbatim_tag: !<tag:example.com,2024:thing> world
set_example: !!set
  ? item1
  ? item2
omap_example: !!omap
  - first: 1
  - second: 2
pairs_example: !!pairs
  - a: 1
  - a: 2
flow_anchor: {x: &fx 5, y: *fx}
`
	v, err := ParseYAML([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	dev := m["development"].(map[string]any)
	if dev["adapter"] != "postgresql" || dev["database"] != "dev_db" || dev["retries"] != int64(3) {
		t.Fatalf("development = %#v", dev)
	}
	prod := m["production"].(map[string]any)
	if prod["host"] != "db.example.com" {
		t.Fatalf("production host override = %#v", prod)
	}
	lm := m["list_merge"].(map[string]any)
	if lm["a"] != int64(1) || lm["b"] != int64(99) || lm["c"] != int64(2) {
		t.Fatalf("list_merge = %#v", lm)
	}
	if m["alias_scalar"] != int64(42) {
		t.Fatalf("alias_scalar = %#v", m["alias_scalar"])
	}
	if !reflect.DeepEqual(m["alias_list"], []any{"one", "two"}) {
		t.Fatalf("alias_list = %#v", m["alias_list"])
	}
	if m["str_tag"] != "123" || m["int_tag"] != int64(16) || m["float_tag"] != 1.5 || m["bool_tag"] != true || m["null_tag"] != nil {
		t.Fatalf("tags = %#v %#v %#v %#v %#v", m["str_tag"], m["int_tag"], m["float_tag"], m["bool_tag"], m["null_tag"])
	}
	if string(m["binary_tag"].([]byte)) != "Hello" {
		t.Fatalf("binary = %q", m["binary_tag"])
	}
	if _, ok := m["timestamp_tag"].(time.Time); !ok {
		t.Fatalf("timestamp_tag type %T", m["timestamp_tag"])
	}
	if m["custom_tag"] != "hello" || m["verbatim_tag"] != "world" {
		t.Fatalf("custom tags = %#v %#v", m["custom_tag"], m["verbatim_tag"])
	}
	set := m["set_example"].(map[string]any)
	if len(set) != 2 || set["item1"] != nil {
		t.Fatalf("set = %#v", set)
	}
	if len(m["omap_example"].([]any)) != 2 || len(m["pairs_example"].([]any)) != 2 {
		t.Fatalf("omap/pairs = %#v %#v", m["omap_example"], m["pairs_example"])
	}
	if m["flow_anchor"].(map[string]any)["y"] != int64(5) {
		t.Fatalf("flow_anchor = %#v", m["flow_anchor"])
	}
}

func TestInteropYAMLBlockScalarsAndDocuments(t *testing.T) {
	src := "literal: |\n  line1\n  line2\n" +
		"strip: |-\n  line1\n  line2\n" +
		"keep: |+\n  line1\n\n\n" +
		"folded: >\n  folded\n  text\n\n  next para\n" +
		"folded_strip: >-\n  folded\n  text\n" +
		"indent_indicator: |2\n   indented\n    more\n" +
		"more_indented: >\n  normal\n    code line\n  normal again\n" +
		"empty_literal: |\nnext: 1\n"
	v, err := ParseYAML([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["literal"] != "line1\nline2\n" {
		t.Fatalf("literal = %q", m["literal"])
	}
	if m["strip"] != "line1\nline2" {
		t.Fatalf("strip = %q", m["strip"])
	}
	if m["keep"] != "line1\n\n\n" {
		t.Fatalf("keep = %q", m["keep"])
	}
	if m["folded"] != "folded text\nnext para\n" {
		t.Fatalf("folded = %q", m["folded"])
	}
	if m["folded_strip"] != "folded text" {
		t.Fatalf("folded_strip = %q", m["folded_strip"])
	}
	if m["indent_indicator"] != " indented\n  more\n" {
		t.Fatalf("indent_indicator = %q", m["indent_indicator"])
	}
	if m["more_indented"] != "normal\n  code line\nnormal again\n" {
		t.Fatalf("more_indented = %q", m["more_indented"])
	}
	if m["empty_literal"] != "" || m["next"] != int64(1) {
		t.Fatalf("empty_literal/next = %q %#v", m["empty_literal"], m["next"])
	}

	docs, err := ParseYAMLDocuments([]byte("%YAML 1.2\n---\na: 1\n...\n---\nb: 2\n---\n- x\n- y\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 3 || docs[0].(map[string]any)["a"] != int64(1) || docs[1].(map[string]any)["b"] != int64(2) {
		t.Fatalf("docs = %#v", docs)
	}
	if _, err := ParseYAML([]byte("---\na: 1\n---\nb: 2\n")); err == nil {
		t.Fatal("ParseYAML multi-doc should error")
	}
	// %TAG directive.
	v, err = ParseYAML([]byte("%TAG !e! tag:example.com,2000:app/\n---\nvalue: !e!foo bar\n"))
	if err != nil {
		t.Fatal(err)
	}
	if v.(map[string]any)["value"] != "bar" {
		t.Fatalf("tag directive = %#v", v)
	}
}

func TestInteropYAMLScalarsAndKeys(t *testing.T) {
	src := `
hex: 0xFF
octal: 0o17
legacy_octal: 017
binary: 0b1010
sexagesimal: 1:30
sexagesimal_float: 1:30.5
underscore_int: 1_000
float_dot: .5
float_trailing: 5.
exp_float: 1.2e3
inf_value: .inf
neg_inf: -.inf
nan_value: .nan
yes_string: yes
on_string: on
date_value: 2001-12-15
datetime_value: 2001-12-15T02:59:43.1Z
local_datetime: 2001-12-14 21:59:43.10
plain_multiline: a long
  plain scalar
quoted_multiline: "a long
  quoted scalar"
single_multiline: 'a long
  single scalar'
? explicit
: value1
? [complex, key]
: value2
`
	// Complex keys are unsupported; remove that entry for the main parse.
	main := strings.Replace(src, "? [complex, key]\n: value2\n", "", 1)
	v, err := ParseYAML([]byte(main))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["hex"] != int64(255) || m["octal"] != int64(15) || m["legacy_octal"] != int64(15) || m["binary"] != int64(10) {
		t.Fatalf("ints = %#v", m)
	}
	if m["sexagesimal"] != int64(90) || m["sexagesimal_float"] != 90.5 {
		t.Fatalf("sexagesimal = %#v %#v", m["sexagesimal"], m["sexagesimal_float"])
	}
	if m["float_dot"] != 0.5 || m["float_trailing"] != 5.0 || m["exp_float"] != 1200.0 {
		t.Fatalf("floats = %#v", m)
	}
	if !math.IsInf(m["inf_value"].(float64), 1) || !math.IsNaN(m["nan_value"].(float64)) {
		t.Fatal("inf/nan")
	}
	if m["yes_string"] != "yes" || m["on_string"] != "on" {
		t.Fatalf("yaml1.2 bools = %#v %#v", m["yes_string"], m["on_string"])
	}
	if m["date_value"] != LocalDate("2001-12-15") {
		t.Fatalf("date = %#v", m["date_value"])
	}
	if _, ok := m["datetime_value"].(time.Time); !ok {
		t.Fatalf("datetime type %T", m["datetime_value"])
	}
	if m["local_datetime"] != LocalDateTime("2001-12-14T21:59:43.10") {
		t.Fatalf("local_datetime = %#v", m["local_datetime"])
	}
	if m["plain_multiline"] != "a long plain scalar" {
		t.Fatalf("plain_multiline = %q", m["plain_multiline"])
	}
	if m["quoted_multiline"] != "a long quoted scalar" || m["single_multiline"] != "a long single scalar" {
		t.Fatalf("quoted multiline = %q %q", m["quoted_multiline"], m["single_multiline"])
	}
	if m["explicit"] != "value1" {
		t.Fatalf("explicit = %#v", m)
	}
	if _, err := ParseYAML([]byte(src)); err == nil {
		t.Fatal("complex key should error")
	}
}

func TestInteropYAMLErrors(t *testing.T) {
	for label, src := range map[string]string{
		"duplicate key":      "a: 1\na: 2\n",
		"flow duplicate":     "a: {x: 1, x: 2}\n",
		"unknown alias":      "a: *missing\n",
		"tab indent":         "a:\n\tb: 1\n",
		"bad tag int":        "a: !!int notanint\n",
		"unknown core tag":   "a: !!frobnicate 1\n",
		"merge non-map":      "a:\n  <<: 5\n",
		"unterminated flow":  "a: [1, 2\n",
		"unterminated quote": "a: \"unterminated\n",
		"bad yaml version":   "%YAML 2.0\n---\na: 1\n",
	} {
		if _, err := ParseYAML([]byte(src)); err == nil {
			t.Fatalf("%s: expected error for %q", label, src)
		}
	}
}

func TestInteropYAMLRoundTrip(t *testing.T) {
	value := map[string]any{
		"name":       "billing",
		"yes_str":    "yes",
		"num_str":    "123",
		"empty":      "",
		"colon":      "a: b",
		"workers":    int64(4),
		"ratio":      1.5,
		"enabled":    true,
		"nothing":    nil,
		"tags":       []any{"a", "b"},
		"empty_map":  map[string]any{},
		"empty_list": []any{},
		"server":     map[string]any{"host": "localhost", "port": int64(8080)},
		"when":       LocalDate("2024-01-15"),
		"stamp":      LocalDateTime("2024-01-15T10:30:00"),
		"data":       []byte("hello"),
		"inf":        math.Inf(1),
	}
	encoded := MarshalYAML(value)
	parsed, err := ParseYAML(encoded)
	if err != nil {
		t.Fatalf("reparse YAML:\n%s\n%v", encoded, err)
	}
	m := parsed.(map[string]any)
	if m["yes_str"] != "yes" || m["num_str"] != "123" || m["colon"] != "a: b" || m["empty"] != "" {
		t.Fatalf("string round trip:\n%s\n%#v", encoded, m)
	}
	if _, ok := m["empty_map"].(map[string]any); !ok {
		t.Fatalf("empty_map = %#v", m["empty_map"])
	}
	if _, ok := m["empty_list"].([]any); !ok {
		t.Fatalf("empty_list = %#v", m["empty_list"])
	}
	if m["when"] != LocalDate("2024-01-15") {
		t.Fatalf("when = %#v", m["when"])
	}
	if m["stamp"] != LocalDateTime("2024-01-15T10:30:00") {
		t.Fatalf("stamp = %#v", m["stamp"])
	}
	if string(m["data"].([]byte)) != "hello" {
		t.Fatalf("data = %#v", m["data"])
	}
	if !math.IsInf(m["inf"].(float64), 1) {
		t.Fatalf("inf = %#v", m["inf"])
	}
}

func TestInteropConvertAnchorsAndDatetime(t *testing.T) {
	yamlSrc := "defaults: &d\n  host: localhost\n  port: 8080\nserver:\n  <<: *d\n  port: 9090\nwhen: 2024-01-15\n"
	bclSrc, err := ConvertToBCL([]byte(yamlSrc), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CompileBytes(bclSrc, nil); err != nil {
		t.Fatalf("converted YAML does not compile:\n%s\n%v", bclSrc, err)
	}
	if !strings.Contains(string(bclSrc), "9090") {
		t.Fatalf("merge override lost:\n%s", bclSrc)
	}
	tomlSrc := "when = 2024-01-15\nat = 10:30:00\nstamp = 2024-01-15T10:30:00Z\n"
	bclSrc, err = ConvertToBCL([]byte(tomlSrc), "toml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CompileBytes(bclSrc, nil); err != nil {
		t.Fatalf("converted TOML does not compile:\n%s\n%v", bclSrc, err)
	}
	if _, err := ConvertToBCL([]byte("a = inf\n"), "toml"); err == nil {
		t.Fatal("inf conversion to BCL should error, not emit null")
	}
}

func TestInteropMoreEdges(t *testing.T) {
	// TOML: multiline arrays with comments and trailing comma, escaped keys.
	m, err := ParseTOML([]byte("arr = [\n  1, # one\n  2,\n]\n\"a\\\"b\" = 3\n[t.\"x.y\"]\nv = 4\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(m["arr"].([]any)) != 2 || m[`a"b`] != int64(3) {
		t.Fatalf("toml edges = %#v", m)
	}
	if m["t"].(map[string]any)["x.y"].(map[string]any)["v"] != int64(4) {
		t.Fatalf("quoted header = %#v", m["t"])
	}
	// YAML: nested sequences, anchor on sequence-item map, flow merge,
	// URL plain scalar, document scalar.
	v, err := ParseYAML([]byte("matrix:\n  - - 1\n    - 2\n  - - 3\nurl: http://example.com:8080/path\nitems:\n  - &first\n    name: a\n  - <<: *first\n    name: b\nflow_merge: {<<: {x: 1}, y: 2}\n"))
	if err != nil {
		t.Fatal(err)
	}
	ym := v.(map[string]any)
	matrix := ym["matrix"].([]any)
	if matrix[0].([]any)[1] != int64(2) {
		t.Fatalf("matrix = %#v", matrix)
	}
	if ym["url"] != "http://example.com:8080/path" {
		t.Fatalf("url = %#v", ym["url"])
	}
	items := ym["items"].([]any)
	if items[1].(map[string]any)["name"] != "b" {
		t.Fatalf("items merge = %#v", items)
	}
	if ym["flow_merge"].(map[string]any)["x"] != int64(1) {
		t.Fatalf("flow_merge = %#v", ym["flow_merge"])
	}
	doc, err := ParseYAML([]byte("just a scalar\n"))
	if err != nil || doc != "just a scalar" {
		t.Fatalf("doc scalar = %#v %v", doc, err)
	}
	empty, err := ParseYAML([]byte("# only a comment\n"))
	if err != nil || empty != nil {
		t.Fatalf("empty doc = %#v %v", empty, err)
	}
	// Alias isolation: mutating an alias copy must not affect the anchor.
	v, err = ParseYAML([]byte("base: &b\n  x: 1\ncopy: *b\n"))
	if err != nil {
		t.Fatal(err)
	}
	ym = v.(map[string]any)
	ym["copy"].(map[string]any)["x"] = int64(99)
	if ym["base"].(map[string]any)["x"] != int64(1) {
		t.Fatal("alias shares storage with anchor")
	}
}
