package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/oarkflow/bcl"
)

// runConvert implements `bcl convert [-from fmt] [-to fmt] [-out path] <file|->`.
// Formats: bcl, json, yaml, toml in both directions, using the library
// parsers (YAML anchors/merge keys/tags, TOML 1.0). Input format is inferred
// from the file extension when -from is omitted; stdin defaults to bcl. BCL
// input is compiled first, so expressions/profiles resolve; the converted
// value is the document body.
func runConvert(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("convert", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	from := fs.String("from", "", "input format: bcl, json, yaml, or toml (default: from extension)")
	to := fs.String("to", "", "output format: bcl, json, yaml, or toml (required)")
	outPath := fs.String("out", "", "output path (default: stdout)")
	profile := fs.String("profile", "", "active profile when converting from BCL")
	caps := addCapabilityFlags(fs, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	caps.capture(fs)
	if fs.NArg() != 1 || *to == "" {
		return fmt.Errorf("usage: bcl convert -to <bcl|json|yaml|toml> [-from <bcl|json|yaml|toml>] [-out path] <file|->")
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
		value, err = bcl.ParseYAML(data)
		if err != nil {
			return fmt.Errorf("convert: invalid YAML: %w", err)
		}
	case "toml":
		value, err = bcl.ParseTOML(data)
		if err != nil {
			return fmt.Errorf("convert: invalid TOML: %w", err)
		}
	default:
		return fmt.Errorf("convert: unsupported input format %q (want bcl, json, yaml, or toml)", srcFormat)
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
		rendered, err = bcl.MarshalTOML(value)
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
	case ".toml":
		return "toml"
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

// encodeTOML and parseSimpleYAML are kept as thin wrappers over the library
// implementations for existing callers/tests.
func encodeTOML(value any) ([]byte, error) { return bcl.MarshalTOML(value) }

func parseSimpleYAML(data []byte) (any, error) { return bcl.ParseYAML(data) }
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
