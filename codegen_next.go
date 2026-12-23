package bcl

// Code generation from schema declarations: Go (nested structs, enums,
// optionals, defaults), TypeScript interfaces/unions and Python dataclasses.

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// parseTypeExpr splits a BCL type expression into a small tree for codegen
// and JSON Schema export: base name, generic arguments, optional/union.
type typeExpr struct {
	base     string
	args     []typeExpr
	optional bool
	union    []typeExpr
}

func parseTypeExpr(s string) typeExpr {
	s = strings.TrimSpace(s)
	if s == "" {
		return typeExpr{base: "any"}
	}
	// Union at top level.
	if parts := splitTopLevelType(s, '|'); len(parts) > 1 {
		out := typeExpr{base: "union"}
		for _, part := range parts {
			out.union = append(out.union, parseTypeExpr(part))
		}
		return out
	}
	if strings.HasSuffix(s, "?") {
		inner := parseTypeExpr(strings.TrimSpace(s[:len(s)-1]))
		inner.optional = true
		return inner
	}
	if i := strings.IndexByte(s, '<'); i > 0 && strings.HasSuffix(s, ">") {
		out := typeExpr{base: strings.TrimSpace(s[:i])}
		for _, arg := range splitTopLevelType(s[i+1:len(s)-1], ',') {
			out.args = append(out.args, parseTypeExpr(arg))
		}
		return out
	}
	if strings.HasPrefix(s, "enum[") && strings.HasSuffix(s, "]") {
		out := typeExpr{base: "enum"}
		for _, arg := range splitTopLevelType(s[len("enum["):len(s)-1], ',') {
			out.args = append(out.args, typeExpr{base: strings.Trim(strings.TrimSpace(arg), `"'`)})
		}
		return out
	}
	// Refinement: "int where ..." keeps the base type for codegen.
	if i := strings.Index(s, " where "); i > 0 {
		return parseTypeExpr(s[:i])
	}
	return typeExpr{base: s}
}

func splitTopLevelType(s string, sep byte) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<', '[', '(':
			depth++
		case '>', ']', ')':
			depth--
		default:
			if s[i] == sep && depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if len(parts) == 0 {
		return []string{s}
	}
	return append(parts, strings.TrimSpace(s[start:]))
}

func schemaDecls(doc *Document) []*SchemaDecl {
	var out []*SchemaDecl
	if doc == nil {
		return out
	}
	for _, n := range doc.Items {
		if s, ok := n.(*SchemaDecl); ok {
			out = append(out, s)
		}
	}
	return out
}

func enumValues(f SchemaField) []string {
	var out []string
	for _, v := range f.Enum {
		if lit, ok := v.(*Literal); ok {
			out = append(out, fmt.Sprint(lit.Data))
		}
	}
	if len(out) == 0 {
		te := parseTypeExpr(f.Type)
		if te.base == "enum" {
			for _, arg := range te.args {
				out = append(out, arg.base)
			}
		}
	}
	return out
}

func literalGoValue(v Value) (string, bool) {
	lit, ok := v.(*Literal)
	if !ok || lit == nil {
		return "", false
	}
	switch x := lit.Data.(type) {
	case string:
		return strconv.Quote(x), true
	case bool:
		return strconv.FormatBool(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case int:
		return strconv.Itoa(x), true
	case float64:
		return string(appendExactFloat(nil, x, 64)), true
	}
	return "", false
}

// generateGoTypes is the implementation behind GenerateGoTypes.
func generateGoTypes(doc *Document, packageName string) ([]byte, error) {
	if packageName == "" {
		packageName = "config"
	}
	schemas := schemaDecls(doc)
	needsTime := false
	var body bytes.Buffer
	seen := map[string]bool{}
	var emitSchema func(name string, fields []SchemaField)
	emitSchema = func(name string, fields []SchemaField) {
		typeName := exportName(name)
		if seen[typeName] {
			return
		}
		seen[typeName] = true
		// Nested object fields become their own named structs first.
		for _, f := range fields {
			if len(f.Fields) > 0 {
				emitSchema(name+"_"+f.Name, f.Fields)
			}
		}
		fmt.Fprintf(&body, "type %s struct {\n", typeName)
		for _, f := range fields {
			if f.Description != "" {
				fmt.Fprintf(&body, "\t// %s\n", strings.ReplaceAll(f.Description, "\n", " "))
			}
			if f.Deprecated != "" {
				fmt.Fprintf(&body, "\t// Deprecated: %s\n", f.Deprecated)
			}
			fieldType := goFieldType(f, name)
			if strings.Contains(fieldType, "time.") {
				needsTime = true
			}
			omit := ""
			if !f.Required {
				omit = ",omitempty"
			}
			fmt.Fprintf(&body, "\t%s %s `json:\"%s%s\" bcl:\"%s%s\"`\n",
				exportName(f.Name), fieldType, f.Name, omit, f.Name, omit)
		}
		body.WriteString("}\n\n")
		// Enum constants.
		for _, f := range fields {
			values := enumValues(f)
			if len(values) == 0 {
				continue
			}
			enumType := typeName + exportName(f.Name)
			fmt.Fprintf(&body, "type %s string\n\nconst (\n", enumType)
			for _, value := range values {
				fmt.Fprintf(&body, "\t%s%s %s = %q\n", enumType, exportName(value), enumType, value)
			}
			body.WriteString(")\n\n")
		}
		// Defaults constructor.
		var defaults []string
		for _, f := range fields {
			if f.Default == nil {
				continue
			}
			if lit, ok := literalGoValue(f.Default); ok {
				value := lit
				if len(enumValues(f)) > 0 {
					value = typeName + exportName(f.Name) + "(" + lit + ")"
				}
				defaults = append(defaults, fmt.Sprintf("\t\t%s: %s,", exportName(f.Name), value))
			}
		}
		if len(defaults) > 0 {
			fmt.Fprintf(&body, "// Default%s returns %s with schema defaults applied.\n", typeName, typeName)
			fmt.Fprintf(&body, "func Default%s() %s {\n\treturn %s{\n%s\n\t}\n}\n\n",
				typeName, typeName, typeName, strings.Join(defaults, "\n"))
		}
	}
	for _, s := range schemas {
		emitSchema(s.Name, s.Fields)
	}
	var out bytes.Buffer
	out.WriteString("// Code generated by bcl codegen. DO NOT EDIT.\n\n")
	fmt.Fprintf(&out, "package %s\n\n", packageName)
	if needsTime {
		out.WriteString("import \"time\"\n\n")
	}
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

func goFieldType(f SchemaField, parent string) string {
	if len(f.Fields) > 0 {
		t := exportName(parent + "_" + f.Name)
		if !f.Required {
			return "*" + t
		}
		return t
	}
	if len(enumValues(f)) > 0 {
		return exportName(parent) + exportName(f.Name)
	}
	if f.Ref != "" {
		t := exportName(f.Ref)
		if !f.Required || f.Nullable {
			return "*" + t
		}
		return t
	}
	t := goTypeExpr(parseTypeExpr(f.Type))
	if f.Items != "" && (f.Type == "list" || f.Type == "array") {
		t = "[]" + goTypeExpr(parseTypeExpr(f.Items))
	}
	if (!f.Required || f.Nullable) && isGoScalarType(t) {
		return "*" + t
	}
	return t
}

func isGoScalarType(t string) bool {
	switch t {
	case "string", "bool", "int64", "float64", "time.Time", "time.Duration":
		return true
	}
	return false
}

func goTypeExpr(te typeExpr) string {
	if len(te.union) > 0 {
		return "any"
	}
	var t string
	switch te.base {
	case "string", "uuid", "email", "url", "uri", "ip", "cidr", "slug", "decimal", "money", "bytes":
		t = "string"
	case "int", "integer", "int64":
		t = "int64"
	case "float", "number", "float64":
		t = "float64"
	case "bool", "boolean":
		t = "bool"
	case "date", "datetime", "timestamp":
		t = "time.Time"
	case "duration":
		t = "time.Duration"
	case "list", "array", "set":
		elem := "any"
		if len(te.args) > 0 {
			elem = goTypeExpr(te.args[0])
		}
		t = "[]" + elem
	case "map":
		key, val := "string", "any"
		if len(te.args) > 0 {
			key = goTypeExpr(te.args[0])
		}
		if len(te.args) > 1 {
			val = goTypeExpr(te.args[1])
		}
		t = "map[" + key + "]" + val
	case "tuple":
		t = "[]any"
	case "object", "block":
		t = "map[string]any"
	case "enum":
		t = "string"
	case "any", "":
		t = "any"
	default:
		// Named schema reference.
		t = exportName(te.base)
	}
	if te.optional && isGoScalarType(t) {
		return "*" + t
	}
	return t
}

// GenerateTypeScriptTypes renders schema declarations as TypeScript
// interfaces with string-union enums and optional fields.
func GenerateTypeScriptTypes(doc *Document) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by bcl codegen. DO NOT EDIT.\n\n")
	seen := map[string]bool{}
	var emit func(name string, fields []SchemaField)
	emit = func(name string, fields []SchemaField) {
		typeName := exportName(name)
		if seen[typeName] {
			return
		}
		seen[typeName] = true
		for _, f := range fields {
			if len(f.Fields) > 0 {
				emit(name+"_"+f.Name, f.Fields)
			}
		}
		fmt.Fprintf(&b, "export interface %s {\n", typeName)
		for _, f := range fields {
			if f.Description != "" {
				fmt.Fprintf(&b, "  /** %s */\n", strings.ReplaceAll(f.Description, "*/", "* /"))
			}
			optional := ""
			if !f.Required {
				optional = "?"
			}
			fmt.Fprintf(&b, "  %s%s: %s;\n", tsFieldName(f.Name), optional, tsFieldType(f, name))
		}
		b.WriteString("}\n\n")
	}
	for _, s := range schemaDecls(doc) {
		emit(s.Name, s.Fields)
	}
	return b.Bytes(), nil
}

func tsFieldName(name string) string {
	if isBCLIdent(name) && !strings.ContainsAny(name, "-/:*") {
		return name
	}
	return strconv.Quote(name)
}

func tsFieldType(f SchemaField, parent string) string {
	if len(f.Fields) > 0 {
		return exportName(parent + "_" + f.Name)
	}
	if values := enumValues(f); len(values) > 0 {
		quoted := make([]string, len(values))
		for i, v := range values {
			quoted[i] = strconv.Quote(v)
		}
		return strings.Join(quoted, " | ")
	}
	if f.Ref != "" {
		t := exportName(f.Ref)
		if f.Nullable {
			return t + " | null"
		}
		return t
	}
	t := tsTypeExpr(parseTypeExpr(f.Type))
	if f.Items != "" && (f.Type == "list" || f.Type == "array") {
		t = tsTypeExpr(parseTypeExpr(f.Items)) + "[]"
	}
	if f.Nullable && !strings.Contains(t, "null") {
		t += " | null"
	}
	return t
}

func tsTypeExpr(te typeExpr) string {
	if len(te.union) > 0 {
		parts := make([]string, len(te.union))
		for i, u := range te.union {
			parts[i] = tsTypeExpr(u)
		}
		return strings.Join(parts, " | ")
	}
	var t string
	switch te.base {
	case "string", "uuid", "email", "url", "uri", "ip", "cidr", "slug", "decimal", "money", "bytes", "date", "datetime", "timestamp", "duration":
		t = "string"
	case "int", "integer", "int64", "float", "number", "float64":
		t = "number"
	case "bool", "boolean":
		t = "boolean"
	case "list", "array", "set":
		elem := "unknown"
		if len(te.args) > 0 {
			elem = tsTypeExpr(te.args[0])
		}
		if strings.Contains(elem, " | ") {
			elem = "(" + elem + ")"
		}
		t = elem + "[]"
	case "map":
		val := "unknown"
		if len(te.args) > 1 {
			val = tsTypeExpr(te.args[1])
		}
		t = "Record<string, " + val + ">"
	case "tuple":
		parts := make([]string, len(te.args))
		for i, arg := range te.args {
			parts[i] = tsTypeExpr(arg)
		}
		t = "[" + strings.Join(parts, ", ") + "]"
	case "object", "block":
		t = "Record<string, unknown>"
	case "enum":
		quoted := make([]string, len(te.args))
		for i, arg := range te.args {
			quoted[i] = strconv.Quote(arg.base)
		}
		t = strings.Join(quoted, " | ")
	case "any", "":
		t = "unknown"
	default:
		t = exportName(te.base)
	}
	if te.optional {
		t += " | null"
	}
	return t
}

// GeneratePythonTypes renders schema declarations as Python dataclasses with
// Enum classes for enumerated fields and defaults where declared.
func GeneratePythonTypes(doc *Document) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("# Code generated by bcl codegen. DO NOT EDIT.\n")
	b.WriteString("from __future__ import annotations\n\n")
	b.WriteString("from dataclasses import dataclass, field\n")
	b.WriteString("from enum import Enum\n")
	b.WriteString("from typing import Any, Dict, List, Optional\n\n\n")
	seen := map[string]bool{}
	var emit func(name string, fields []SchemaField)
	emit = func(name string, fields []SchemaField) {
		typeName := exportName(name)
		if seen[typeName] {
			return
		}
		seen[typeName] = true
		for _, f := range fields {
			if len(f.Fields) > 0 {
				emit(name+"_"+f.Name, f.Fields)
			}
		}
		// Enum classes first.
		for _, f := range fields {
			values := enumValues(f)
			if len(values) == 0 {
				continue
			}
			enumName := typeName + exportName(f.Name)
			fmt.Fprintf(&b, "class %s(str, Enum):\n", enumName)
			for _, v := range values {
				fmt.Fprintf(&b, "    %s = %q\n", pythonEnumMember(v), v)
			}
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "@dataclass\nclass %s:\n", typeName)
		if len(fields) == 0 {
			b.WriteString("    pass\n\n\n")
			return
		}
		// Required fields (no default) must precede defaulted ones in a
		// dataclass; keep schema order within each group.
		ordered := append([]SchemaField{}, fields...)
		sort.SliceStable(ordered, func(i, j int) bool {
			return pythonHasDefault(ordered[i]) == false && pythonHasDefault(ordered[j]) == true
		})
		for _, f := range ordered {
			if f.Description != "" {
				fmt.Fprintf(&b, "    # %s\n", strings.ReplaceAll(f.Description, "\n", " "))
			}
			fmt.Fprintf(&b, "    %s: %s%s\n", pythonFieldName(f.Name), pythonFieldType(f, name), pythonDefault(f, name))
		}
		b.WriteString("\n\n")
	}
	for _, s := range schemaDecls(doc) {
		emit(s.Name, s.Fields)
	}
	return b.Bytes(), nil
}

func pythonHasDefault(f SchemaField) bool {
	return !f.Required || f.Default != nil
}

func pythonFieldName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || (out[0] >= '0' && out[0] <= '9') {
		out = "_" + out
	}
	return out
}

func pythonEnumMember(v string) string {
	name := strings.ToUpper(pythonFieldName(v))
	if name == "" {
		return "VALUE"
	}
	return name
}

func pythonFieldType(f SchemaField, parent string) string {
	var t string
	switch {
	case len(f.Fields) > 0:
		t = exportName(parent + "_" + f.Name)
	case len(enumValues(f)) > 0:
		t = exportName(parent) + exportName(f.Name)
	case f.Ref != "":
		t = exportName(f.Ref)
	default:
		t = pythonTypeExpr(parseTypeExpr(f.Type))
		if f.Items != "" && (f.Type == "list" || f.Type == "array") {
			t = "List[" + pythonTypeExpr(parseTypeExpr(f.Items)) + "]"
		}
	}
	if !f.Required || f.Nullable {
		if !strings.HasPrefix(t, "Optional[") {
			t = "Optional[" + t + "]"
		}
	}
	return t
}

func pythonTypeExpr(te typeExpr) string {
	if len(te.union) > 0 {
		parts := make([]string, len(te.union))
		for i, u := range te.union {
			parts[i] = pythonTypeExpr(u)
		}
		return "Any  # union: " + strings.Join(parts, " | ")
	}
	var t string
	switch te.base {
	case "string", "uuid", "email", "url", "uri", "ip", "cidr", "slug", "decimal", "money", "date", "datetime", "timestamp", "duration":
		t = "str"
	case "bytes":
		t = "bytes"
	case "int", "integer", "int64":
		t = "int"
	case "float", "number", "float64":
		t = "float"
	case "bool", "boolean":
		t = "bool"
	case "list", "array", "set":
		elem := "Any"
		if len(te.args) > 0 {
			elem = pythonTypeExpr(te.args[0])
		}
		t = "List[" + elem + "]"
	case "map":
		val := "Any"
		if len(te.args) > 1 {
			val = pythonTypeExpr(te.args[1])
		}
		t = "Dict[str, " + val + "]"
	case "object", "block":
		t = "Dict[str, Any]"
	case "enum":
		t = "str"
	default:
		if te.base == "any" || te.base == "" {
			t = "Any"
		} else {
			t = exportName(te.base)
		}
	}
	if te.optional {
		t = "Optional[" + t + "]"
	}
	return t
}

func pythonDefault(f SchemaField, parent string) string {
	if f.Default != nil {
		if lit, ok := f.Default.(*Literal); ok {
			switch x := lit.Data.(type) {
			case string:
				if len(enumValues(f)) > 0 {
					return " = " + exportName(parent) + exportName(f.Name) + "(" + strconv.Quote(x) + ")"
				}
				return " = " + strconv.Quote(x)
			case bool:
				if x {
					return " = True"
				}
				return " = False"
			case int64:
				return " = " + strconv.FormatInt(x, 10)
			case int:
				return " = " + strconv.Itoa(x)
			case float64:
				return " = " + string(appendExactFloat(nil, x, 64))
			}
		}
	}
	if !f.Required {
		if strings.HasPrefix(pythonFieldType(f, parent), "Optional[List[") ||
			strings.HasPrefix(pythonFieldType(f, parent), "List[") {
			return " = field(default_factory=list)"
		}
		return " = None"
	}
	return ""
}
