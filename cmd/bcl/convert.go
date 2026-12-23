package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/oarkflow/bcl"
)

// runConvert implements `bcl convert [-from fmt] [-to fmt] [-out path] <file|->`.
// Formats: bcl, json, yaml, toml (toml is output-only). Input format is
// inferred from the file extension when -from is omitted; stdin defaults to
// bcl. BCL input is compiled first, so expressions/profiles resolve; the
// converted value is the document body. JSON/YAML input becomes BCL through
// the library codec. The YAML reader is a deliberately small subset (maps,
// lists, scalars, flow lists) suitable for configuration data.
func runConvert(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("convert", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	from := fs.String("from", "", "input format: bcl, json, or yaml (default: from extension)")
	to := fs.String("to", "", "output format: bcl, json, yaml, or toml (required)")
	outPath := fs.String("out", "", "output path (default: stdout)")
	profile := fs.String("profile", "", "active profile when converting from BCL")
	caps := addCapabilityFlags(fs, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	caps.capture(fs)
	if fs.NArg() != 1 || *to == "" {
		return fmt.Errorf("usage: bcl convert -to <bcl|json|yaml|toml> [-from <bcl|json|yaml>] [-out path] <file|->")
	}
	file := fs.Arg(0)
	srcFormat := strings.ToLower(*from)
	if srcFormat == "" {
		srcFormat = formatFromExtension(file)
	}
	dstFormat := strings.ToLower(*to)
	if dstFormat == "yml" {
		dstFormat = "yaml"
	}
	if srcFormat == "yml" {
		srcFormat = "yaml"
	}

	data, name, err := readSource(file)
	if err != nil {
		return err
	}

	var value any
	switch srcFormat {
	case "bcl":
		doc, err := bcl.ParseFile(name, data)
		if err != nil {
			return err
		}
		opts := &bcl.Options{Profile: *profile, ResolveImports: true, ResolveModules: true, BaseDir: baseDirFor(file)}
		caps.apply(opts)
		normalized, err := bcl.Compile(doc, opts)
		if err != nil {
			return err
		}
		value = normalizedToValue(normalized)
	case "json":
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			return fmt.Errorf("convert: invalid JSON: %w", err)
		}
		value = normalizeJSONNumbers(value)
	case "yaml":
		value, err = parseSimpleYAML(data)
		if err != nil {
			return fmt.Errorf("convert: invalid YAML: %w", err)
		}
	default:
		return fmt.Errorf("convert: unsupported input format %q (want bcl, json, or yaml)", srcFormat)
	}

	var rendered []byte
	switch dstFormat {
	case "bcl":
		rendered, err = bcl.Marshal(value)
		if err != nil {
			return fmt.Errorf("convert: %w", err)
		}
	case "json":
		rendered, err = json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		rendered = append(rendered, '\n')
	case "yaml":
		rendered = bcl.MarshalYAML(value)
	case "toml":
		rendered, err = encodeTOML(value)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("convert: unsupported output format %q (want bcl, json, yaml, or toml)", dstFormat)
	}
	if *outPath != "" {
		return os.WriteFile(*outPath, rendered, 0644)
	}
	_, err = out.Write(rendered)
	return err
}

func formatFromExtension(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	default:
		return "bcl"
	}
}

func normalizeJSONNumbers(v any) any {
	switch node := v.(type) {
	case json.Number:
		if i, err := node.Int64(); err == nil {
			return i
		}
		if f, err := node.Float64(); err == nil {
			return f
		}
		return node.String()
	case map[string]any:
		for k, item := range node {
			node[k] = normalizeJSONNumbers(item)
		}
		return node
	case []any:
		for i, item := range node {
			node[i] = normalizeJSONNumbers(item)
		}
		return node
	default:
		return v
	}
}

// --- TOML encoding (output only) ---

func encodeTOML(value any) ([]byte, error) {
	root, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("convert: TOML output requires a top-level object, got %T", value)
	}
	var b strings.Builder
	if err := writeTOMLTable(&b, nil, root); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func writeTOMLTable(b *strings.Builder, path []string, table map[string]any) error {
	keys := sortedKeys(table)
	// Scalars and scalar arrays first, then sub-tables (TOML requires this).
	for _, k := range keys {
		v := table[k]
		if isTOMLTable(v) || isTOMLTableArray(v) {
			continue
		}
		rendered, err := tomlValue(v)
		if err != nil {
			return fmt.Errorf("convert: key %q: %w", k, err)
		}
		fmt.Fprintf(b, "%s = %s\n", tomlKey(k), rendered)
	}
	for _, k := range keys {
		v := table[k]
		switch {
		case isTOMLTable(v):
			child := append(append([]string{}, path...), k)
			fmt.Fprintf(b, "\n[%s]\n", tomlPath(child))
			if err := writeTOMLTable(b, child, v.(map[string]any)); err != nil {
				return err
			}
		case isTOMLTableArray(v):
			child := append(append([]string{}, path...), k)
			for _, item := range v.([]any) {
				fmt.Fprintf(b, "\n[[%s]]\n", tomlPath(child))
				if err := writeTOMLTable(b, child, item.(map[string]any)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func isTOMLTable(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}

func isTOMLTableArray(v any) bool {
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	for _, item := range items {
		if _, ok := item.(map[string]any); !ok {
			return false
		}
	}
	return true
}

func tomlKey(k string) string {
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return strconv.Quote(k)
		}
	}
	if k == "" {
		return strconv.Quote(k)
	}
	return k
}

func tomlPath(path []string) string {
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = tomlKey(p)
	}
	return strings.Join(parts, ".")
}

func tomlValue(v any) (string, error) {
	switch node := v.(type) {
	case nil:
		return "", fmt.Errorf("TOML has no null value")
	case string:
		return strconv.Quote(node), nil
	case bool:
		return strconv.FormatBool(node), nil
	case int:
		return strconv.FormatInt(int64(node), 10), nil
	case int64:
		return strconv.FormatInt(node, 10), nil
	case float64:
		return strconv.FormatFloat(node, 'g', -1, 64), nil
	case json.Number:
		return node.String(), nil
	case []any:
		parts := make([]string, len(node))
		for i, item := range node {
			rendered, err := tomlValue(item)
			if err != nil {
				return "", err
			}
			parts[i] = rendered
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case map[string]any:
		parts := []string{}
		for _, k := range sortedKeys(node) {
			rendered, err := tomlValue(node[k])
			if err != nil {
				return "", err
			}
			parts = append(parts, tomlKey(k)+" = "+rendered)
		}
		return "{ " + strings.Join(parts, ", ") + " }", nil
	default:
		return strconv.Quote(fmt.Sprint(node)), nil
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --- small YAML subset reader (maps, lists, scalars) ---

type yamlLine struct {
	indent int
	text   string
}

func parseSimpleYAML(data []byte) (any, error) {
	var lines []yamlLine
	for _, raw := range strings.Split(string(data), "\n") {
		raw = strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		if strings.ContainsRune(raw[:indent], '\t') {
			return nil, fmt.Errorf("tabs are not supported for YAML indentation")
		}
		lines = append(lines, yamlLine{indent: indent, text: trimmed})
	}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	value, next, err := parseYAMLBlock(lines, 0, lines[0].indent)
	if err != nil {
		return nil, err
	}
	if next != len(lines) {
		return nil, fmt.Errorf("unexpected content %q", lines[next].text)
	}
	return value, nil
}

func parseYAMLBlock(lines []yamlLine, i, indent int) (any, int, error) {
	if i >= len(lines) {
		return nil, i, nil
	}
	if strings.HasPrefix(lines[i].text, "- ") || lines[i].text == "-" {
		var out []any
		for i < len(lines) && lines[i].indent == indent &&
			(strings.HasPrefix(lines[i].text, "- ") || lines[i].text == "-") {
			rest := strings.TrimSpace(strings.TrimPrefix(lines[i].text, "-"))
			if rest == "" {
				value, next, err := parseYAMLBlock(lines, i+1, nextIndent(lines, i+1, indent))
				if err != nil {
					return nil, next, err
				}
				out = append(out, value)
				i = next
				continue
			}
			if key, val, ok := splitYAMLKey(rest); ok {
				// Inline first key of a mapping item; following deeper-indented
				// lines belong to the same item.
				item := map[string]any{}
				if val == "" {
					value, next, err := parseYAMLBlock(lines, i+1, nextIndent(lines, i+1, indent))
					if err != nil {
						return nil, next, err
					}
					item[key] = value
					i = next
				} else {
					item[key] = parseYAMLScalar(val)
					i++
				}
				for i < len(lines) && lines[i].indent > indent {
					more, next, err := parseYAMLBlock(lines, i, lines[i].indent)
					if err != nil {
						return nil, next, err
					}
					if m, ok := more.(map[string]any); ok {
						for k, v := range m {
							item[k] = v
						}
					}
					i = next
				}
				out = append(out, item)
				continue
			}
			out = append(out, parseYAMLScalar(rest))
			i++
		}
		return out, i, nil
	}
	if _, _, ok := splitYAMLKey(lines[i].text); ok {
		out := map[string]any{}
		for i < len(lines) && lines[i].indent == indent {
			key, val, ok := splitYAMLKey(lines[i].text)
			if !ok {
				return nil, i, fmt.Errorf("expected key: value, got %q", lines[i].text)
			}
			if val == "" {
				if i+1 < len(lines) && lines[i+1].indent > indent {
					value, next, err := parseYAMLBlock(lines, i+1, lines[i+1].indent)
					if err != nil {
						return nil, next, err
					}
					out[key] = value
					i = next
				} else if i+1 < len(lines) && lines[i+1].indent == indent &&
					strings.HasPrefix(lines[i+1].text, "- ") {
					value, next, err := parseYAMLBlock(lines, i+1, indent)
					if err != nil {
						return nil, next, err
					}
					out[key] = value
					i = next
				} else {
					out[key] = nil
					i++
				}
			} else {
				out[key] = parseYAMLScalar(val)
				i++
			}
		}
		return out, i, nil
	}
	return parseYAMLScalar(lines[i].text), i + 1, nil
}

func nextIndent(lines []yamlLine, i, parent int) int {
	if i < len(lines) && lines[i].indent > parent {
		return lines[i].indent
	}
	return parent + 2
}

func splitYAMLKey(text string) (string, string, bool) {
	// Find ": " or trailing ":" outside quotes/flow collections.
	depth := 0
	inSingle, inDouble := false, false
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '[', '{':
			if !inSingle && !inDouble {
				depth++
			}
		case ']', '}':
			if !inSingle && !inDouble {
				depth--
			}
		case ':':
			if depth == 0 && !inSingle && !inDouble {
				if i == len(text)-1 {
					return yamlKey(text[:i]), "", true
				}
				if text[i+1] == ' ' {
					return yamlKey(text[:i]), strings.TrimSpace(text[i+2:]), true
				}
			}
		}
	}
	return "", "", false
}

func yamlKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if unquoted, err := strconv.Unquote(raw); err == nil {
		return unquoted
	}
	return strings.Trim(raw, `'"`)
}

func parseYAMLScalar(raw string) any {
	raw = strings.TrimSpace(raw)
	// Strip a trailing comment outside quotes.
	if idx := strings.Index(raw, " #"); idx >= 0 && !strings.HasPrefix(raw, "\"") && !strings.HasPrefix(raw, "'") {
		raw = strings.TrimSpace(raw[:idx])
	}
	switch raw {
	case "null", "~", "Null", "NULL":
		return nil
	case "true", "True", "TRUE":
		return true
	case "false", "False", "FALSE":
		return false
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := strings.TrimSpace(raw[1 : len(raw)-1])
		if inner == "" {
			return []any{}
		}
		var out []any
		for _, part := range splitFlow(inner) {
			out = append(out, parseYAMLScalar(part))
		}
		return out
	}
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		inner := strings.TrimSpace(raw[1 : len(raw)-1])
		out := map[string]any{}
		if inner == "" {
			return out
		}
		for _, part := range splitFlow(inner) {
			if key, val, ok := splitYAMLKey(part); ok {
				out[key] = parseYAMLScalar(val)
			}
		}
		return out
	}
	if unquoted, err := strconv.Unquote(raw); err == nil {
		return unquoted
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
	}
	if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && strings.ContainsAny(raw, ".eE") {
		return f
	}
	return raw
}

func splitFlow(inner string) []string {
	var parts []string
	depth := 0
	inSingle, inDouble := false, false
	start := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if depth == 0 && !inSingle && !inDouble {
				parts = append(parts, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(inner[start:]))
	return parts
}

// normalizedToValue flattens a compiled document into plain data: the body
// plus labelled blocks as type -> id -> body (test blocks excluded).
func normalizedToValue(n *bcl.Normalized) map[string]any {
	out := map[string]any{}
	for k, v := range n.Body {
		out[k] = v
	}
	for _, block := range n.Blocks {
		typ, _ := block["type"].(string)
		id, _ := block["id"].(string)
		if typ == "" || typ == "test" || typ == "test_matrix" {
			continue
		}
		body, _ := block["body"].(map[string]any)
		if body == nil {
			continue
		}
		if id == "" {
			if existing, ok := out[typ].(map[string]any); ok {
				for k, v := range body {
					existing[k] = v
				}
			} else if _, taken := out[typ]; !taken {
				out[typ] = body
			}
			continue
		}
		byID, _ := out[typ].(map[string]any)
		if byID == nil {
			byID = map[string]any{}
			out[typ] = byID
		}
		byID[id] = body
	}
	return out
}
