package bcl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ExportOptions struct {
	Fields []string
	Redact []string
	Format string
}

func Export(n *Normalized, opts ExportOptions) ([]byte, error) {
	var v any = n
	if len(opts.Fields) > 0 {
		v = selectFields(normalizedMap(n), opts.Fields)
	}
	if len(opts.Redact) > 0 {
		v = redactPaths(v, opts.Redact)
	}
	switch opts.Format {
	case "yaml", "yml":
		return MarshalYAML(v), nil
	case "toml":
		m, ok := v.(map[string]any)
		if !ok {
			m = normalizedMap(n)
		}
		return MarshalTOML(m)
	default:
		return json.MarshalIndent(v, "", "  ")
	}
}

func ExportJSONSchema(normalized *Normalized, schemaName string) ([]byte, error) {
	if normalized == nil || normalized.Schemas == nil {
		return nil, fmt.Errorf("schema %q not found", schemaName)
	}
	raw := normalized.Schemas[schemaName]
	if raw == nil {
		return nil, fmt.Errorf("schema %q not found", schemaName)
	}
	out := bclSchemaToJSONSchema(schemaName, raw)
	return json.MarshalIndent(out, "", "  ")
}

func ExportOpenAPIComponents(normalized *Normalized) ([]byte, error) {
	if normalized == nil {
		return nil, fmt.Errorf("normalized document is nil")
	}
	schemas := map[string]any{}
	for _, name := range sortedSchemaNames(normalized.Schemas) {
		schemas[name] = bclSchemaToJSONSchema(name, normalized.Schemas[name])
	}
	return json.MarshalIndent(map[string]any{"components": map[string]any{"schemas": schemas}}, "", "  ")
}

func ImportJSONSchema(name string, data []byte) (*SchemaDecl, []Diagnostic) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, []Diagnostic{{Severity: "error", Message: err.Error()}}
	}
	if name == "" {
		name = strings.TrimPrefix(scalarString(raw["title"]), "#/")
	}
	if name == "" {
		name = "imported"
	}
	decl := &SchemaDecl{Name: name}
	for _, field := range jsonSchemaPropertiesToFields(raw) {
		decl.Fields = append(decl.Fields, field)
	}
	return decl, nil
}

func bclSchemaToJSONSchema(name string, raw any) map[string]any {
	out := map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "title": name, "type": "object"}
	m, _ := raw.(map[string]any)
	fields := schemaFieldsFromAny(m["fields"])
	props := map[string]any{}
	var required []string
	for _, field := range fields {
		fieldName := fieldName(field)
		if fieldName == "" {
			continue
		}
		props[fieldName] = bclFieldToJSONSchema(field)
		if req, _ := field["required"].(bool); req {
			required = append(required, fieldName)
		}
	}
	out["properties"] = props
	if len(required) > 0 {
		sort.Strings(required)
		out["required"] = required
	}
	return out
}

func bclFieldToJSONSchema(field map[string]any) map[string]any {
	out := map[string]any{}
	applyJSONSchemaType(out, scalarString(field["type"]))
	if nullable, _ := field["nullable"].(bool); nullable {
		switch t := out["type"].(type) {
		case string:
			out["type"] = []string{t, "null"}
		case []string:
			out["type"] = append(t, "null")
		case nil:
			if ref, ok := out["$ref"]; ok {
				delete(out, "$ref")
				out["anyOf"] = []any{map[string]any{"$ref": ref}, map[string]any{"type": "null"}}
			}
		}
	}
	if dep, ok := field["dependent_required"]; ok {
		out["dependentRequired"] = dep
	}
	if pp, ok := field["pattern_properties"]; ok {
		out["patternProperties"] = pp
	}
	for _, comp := range []struct{ from, to string }{
		{"all_of", "allOf"}, {"any_of", "anyOf"}, {"one_of", "oneOf"},
	} {
		if names := stringList(field[comp.from]); len(names) > 0 {
			refs := make([]any, len(names))
			for i, name := range names {
				refs[i] = jsonSchemaRefOrType(name)
			}
			out[comp.to] = refs
		}
	}
	if name := scalarString(field["not"]); name != "" {
		out["not"] = jsonSchemaRefOrType(name)
	}
	if name := scalarString(field["if"]); name != "" {
		out["if"] = jsonSchemaRefOrType(name)
	}
	if name := scalarString(field["then"]); name != "" {
		out["then"] = jsonSchemaRefOrType(name)
	}
	if name := scalarString(field["else"]); name != "" {
		out["else"] = jsonSchemaRefOrType(name)
	}
	if deprecated := scalarString(field["deprecated"]); deprecated != "" {
		out["deprecated"] = true
		out["x-bcl-deprecated"] = deprecated
	}
	copySchemaKey(out, field, "title", "title")
	copySchemaKey(out, field, "description", "description")
	copySchemaKey(out, field, "const", "const")
	copySchemaKey(out, field, "enum", "enum")
	copySchemaKey(out, field, "default", "default")
	copySchemaKey(out, field, "examples", "examples")
	copySchemaKey(out, field, "format", "format")
	copySchemaKey(out, field, "pattern", "pattern")
	copySchemaKey(out, field, "min", "minimum")
	copySchemaKey(out, field, "max", "maximum")
	copySchemaKey(out, field, "exclusive_min", "exclusiveMinimum")
	copySchemaKey(out, field, "exclusive_max", "exclusiveMaximum")
	copySchemaKey(out, field, "multiple_of", "multipleOf")
	copySchemaKey(out, field, "min_len", "minLength")
	copySchemaKey(out, field, "max_len", "maxLength")
	copySchemaKey(out, field, "min_items", "minItems")
	copySchemaKey(out, field, "max_items", "maxItems")
	copySchemaKey(out, field, "unique_items", "uniqueItems")
	copySchemaKey(out, field, "min_props", "minProperties")
	copySchemaKey(out, field, "max_props", "maxProperties")
	copySchemaKey(out, field, "content_encoding", "contentEncoding")
	copySchemaKey(out, field, "content_media_type", "contentMediaType")
	copySchemaKey(out, field, "read_only", "readOnly")
	copySchemaKey(out, field, "write_only", "writeOnly")
	if ref := scalarString(field["ref"]); ref != "" {
		out["$ref"] = "#/components/schemas/" + ref
	}
	if itemType := scalarString(field["items"]); itemType != "" {
		itemSchema := map[string]any{}
		applyJSONSchemaType(itemSchema, itemType)
		out["items"] = itemSchema
	}
	if xs := stringList(field["prefix_items"]); len(xs) > 0 {
		items := make([]any, 0, len(xs))
		for _, itemType := range xs {
			itemSchema := map[string]any{}
			applyJSONSchemaType(itemSchema, itemType)
			items = append(items, itemSchema)
		}
		out["prefixItems"] = items
	}
	if contains := scalarString(field["contains"]); contains != "" {
		containsSchema := map[string]any{}
		applyJSONSchemaType(containsSchema, contains)
		out["contains"] = containsSchema
	}
	if children := schemaFieldsFromAny(field["fields"]); len(children) > 0 {
		props := map[string]any{}
		var required []string
		for _, child := range children {
			name := fieldName(child)
			props[name] = bclFieldToJSONSchema(child)
			if req, _ := child["required"].(bool); req {
				required = append(required, name)
			}
		}
		out["properties"] = props
		if len(required) > 0 {
			sort.Strings(required)
			out["required"] = required
		}
	}
	if closed, _ := field["closed"].(bool); closed {
		out["additionalProperties"] = false
	}
	if additional, ok := field["additional_properties"].(bool); ok {
		out["additionalProperties"] = additional
	}
	for _, key := range []string{"classification", "audit", "explain", "pii", "policy_tag", "owner", "severity", "derived", "generated", "sensitive"} {
		if value, ok := field[key]; ok {
			out["x-bcl-"+strings.ReplaceAll(key, "_", "-")] = value
		}
	}
	for key, value := range field {
		if strings.HasPrefix(key, "x_") {
			out["x-"+strings.TrimPrefix(key, "x_")] = value
		}
	}
	return out
}

func jsonSchemaTypeName(typ string) string {
	switch resolveBuiltinAlias(typ) {
	case "int":
		return "integer"
	case "float", "number":
		return "number"
	case "bool":
		return "boolean"
	case "list", "array":
		return "array"
	case "map", "object", "block":
		return "object"
	case "any", "":
		return "any"
	default:
		return "string"
	}
}

// applyJSONSchemaType translates a BCL type expression (list<T>, map<K,V>,
// T?, A | B, enum[...], named schema) into JSON Schema keywords on out.
func applyJSONSchemaType(out map[string]any, typ string) {
	te := parseTypeExpr(typ)
	applyTypeExprJSONSchema(out, te)
}

func applyTypeExprJSONSchema(out map[string]any, te typeExpr) {
	if len(te.union) > 0 {
		parts := make([]any, len(te.union))
		for i, u := range te.union {
			part := map[string]any{}
			applyTypeExprJSONSchema(part, u)
			parts[i] = part
		}
		out["anyOf"] = parts
		return
	}
	switch te.base {
	case "list", "array", "set":
		out["type"] = "array"
		if te.base == "set" {
			out["uniqueItems"] = true
		}
		if len(te.args) > 0 {
			items := map[string]any{}
			applyTypeExprJSONSchema(items, te.args[0])
			out["items"] = items
		}
	case "map":
		out["type"] = "object"
		if len(te.args) > 1 {
			additional := map[string]any{}
			applyTypeExprJSONSchema(additional, te.args[1])
			out["additionalProperties"] = additional
		}
	case "tuple":
		out["type"] = "array"
		prefix := make([]any, len(te.args))
		for i, arg := range te.args {
			part := map[string]any{}
			applyTypeExprJSONSchema(part, arg)
			prefix[i] = part
		}
		out["prefixItems"] = prefix
		out["items"] = false
	case "enum":
		values := make([]any, len(te.args))
		for i, arg := range te.args {
			values[i] = arg.base
		}
		out["enum"] = values
	case "any", "":
		// No constraint.
	case "object", "block":
		out["type"] = "object"
	default:
		if isBuiltinSchemaType(te.base) {
			out["type"] = jsonSchemaTypeName(te.base)
			if format := jsonSchemaFormatFor(te.base); format != "" {
				if _, exists := out["format"]; !exists {
					out["format"] = format
				}
			}
		} else {
			out["$ref"] = "#/components/schemas/" + te.base
		}
	}
	if te.optional {
		switch t := out["type"].(type) {
		case string:
			out["type"] = []string{t, "null"}
		case nil:
			if ref, ok := out["$ref"]; ok {
				delete(out, "$ref")
				out["anyOf"] = []any{map[string]any{"$ref": ref}, map[string]any{"type": "null"}}
			}
		}
	}
}

func isBuiltinSchemaType(name string) bool {
	switch resolveBuiltinAlias(name) {
	case "string", "int", "float", "number", "bool", "list", "array", "map",
		"object", "block", "any", "date", "datetime", "time", "duration",
		"bytes", "uuid", "email", "url", "uri", "ip", "cidr", "decimal",
		"money", "slug":
		return true
	}
	return false
}

func jsonSchemaFormatFor(name string) string {
	switch resolveBuiltinAlias(name) {
	case "date":
		return "date"
	case "datetime":
		return "date-time"
	case "time":
		return "time"
	case "uuid":
		return "uuid"
	case "email":
		return "email"
	case "url", "uri":
		return "uri"
	case "ip":
		return "ipv4"
	case "duration":
		return "duration"
	}
	return ""
}

func jsonSchemaRefOrType(name string) map[string]any {
	out := map[string]any{}
	applyJSONSchemaType(out, name)
	if len(out) == 0 {
		out["$ref"] = "#/components/schemas/" + name
	}
	return out
}

func copySchemaKey(dst, src map[string]any, from, to string) {
	if value, ok := src[from]; ok {
		dst[to] = value
	}
}

func jsonSchemaPropertiesToFields(raw map[string]any) []SchemaField {
	requiredSet := map[string]bool{}
	for _, name := range stringList(raw["required"]) {
		requiredSet[name] = true
	}
	props, _ := raw["properties"].(map[string]any)
	names := sortedSchemaNames(props)
	fields := make([]SchemaField, 0, len(names))
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		field := SchemaField{Name: name, Required: requiredSet[name], Type: bclTypeName(prop["type"])}
		field.Title = scalarString(prop["title"])
		field.Description = scalarString(prop["description"])
		field.Pattern = scalarString(prop["pattern"])
		field.Format = scalarString(prop["format"])
		field.ContentEncoding = scalarString(prop["contentEncoding"])
		field.ContentMediaType = scalarString(prop["contentMediaType"])
		if v, ok := prop["const"]; ok {
			field.Const = schemaLiteral(v)
		}
		if enum := asAnySlice(prop["enum"]); len(enum) > 0 {
			for _, item := range enum {
				field.Enum = append(field.Enum, schemaLiteral(item))
			}
		}
		for key, ptr := range map[string]*Value{
			"minimum": &field.Min, "maximum": &field.Max, "exclusiveMinimum": &field.ExclusiveMin,
			"exclusiveMaximum": &field.ExclusiveMax, "multipleOf": &field.MultipleOf,
			"minLength": &field.MinLen, "maxLength": &field.MaxLen, "minItems": &field.MinItems,
			"maxItems": &field.MaxItems, "minProperties": &field.MinProps, "maxProperties": &field.MaxProps,
		} {
			if value, ok := prop[key]; ok {
				*ptr = schemaLiteral(value)
			}
		}
		if unique, _ := prop["uniqueItems"].(bool); unique {
			field.UniqueItems = true
		}
		if additional, ok := prop["additionalProperties"].(bool); ok {
			field.AdditionalProperties = &additional
			field.ClosedSet = !additional
			field.Closed = !additional
		}
		field.Fields = jsonSchemaPropertiesToFields(prop)
		fields = append(fields, field)
	}
	return fields
}

func bclTypeName(raw any) string {
	if s, ok := raw.(string); ok {
		switch s {
		case "integer":
			return "int"
		case "number":
			return "number"
		case "boolean":
			return "bool"
		case "array":
			return "list"
		case "object":
			return "object"
		case "string":
			return "string"
		default:
			return "any"
		}
	}
	if xs, ok := raw.([]any); ok && len(xs) > 0 {
		for _, item := range xs {
			if scalarString(item) != "null" {
				return bclTypeName(item)
			}
		}
		return "any"
	}
	switch scalarString(raw) {
	case "integer":
		return "int"
	case "number":
		return "number"
	case "boolean":
		return "bool"
	case "array":
		return "list"
	case "object":
		return "object"
	case "string":
		return "string"
	default:
		return "any"
	}
}

func schemaLiteral(v any) Value {
	switch x := v.(type) {
	case nil:
		return &Literal{Type: "null", Data: nil}
	case bool:
		return &Literal{Type: "bool", Data: x}
	case string:
		return &Literal{Type: "string", Data: x}
	case float64:
		if math.Trunc(x) == x {
			return &Literal{Type: "int", Data: int64(x)}
		}
		return &Literal{Type: "float", Data: x}
	case int:
		return &Literal{Type: "int", Data: int64(x)}
	case int64:
		return &Literal{Type: "int", Data: x}
	default:
		return &Literal{Type: "string", Data: fmt.Sprint(v)}
	}
}

func MarshalYAML(v any) []byte {
	var b bytes.Buffer
	writeYAML(&b, v, 0)
	return b.Bytes()
}

// GenerateGoTypes renders schema declarations as Go structs with nested
// object types, enum types/constants, optional pointers and a defaults
// constructor per schema.
func GenerateGoTypes(doc *Document, packageName string) ([]byte, error) {
	return generateGoTypes(doc, packageName)
}

func GenerateDocs(doc *Document) []byte {
	var b bytes.Buffer
	b.WriteString("# BCL Reference\n\n")
	for _, n := range doc.Items {
		switch x := n.(type) {
		case *SchemaDecl:
			fmt.Fprintf(&b, "## Schema `%s`\n\n", x.Name)
			for _, f := range x.Fields {
				req := "optional"
				if f.Required {
					req = "required"
				}
				fmt.Fprintf(&b, "- `%s` `%s` %s\n", f.Name, f.Type, req)
			}
			b.WriteByte('\n')
		case *TypeDecl:
			fmt.Fprintf(&b, "- Type `%s = %s`\n", x.Name, x.Type)
		case *Block:
			fmt.Fprintf(&b, "## Block `%s", x.Type)
			if x.ID != "" {
				fmt.Fprintf(&b, " %s", x.ID)
			}
			b.WriteString("`\n\n")
		}
	}
	return b.Bytes()
}

// SupportedEditions lists BCL editions MigrateDocument can stamp.
var SupportedEditions = []int{1, 2}

// MigrateDocument stamps the bcl version/edition declaration for a target
// version ("1", "1.0", "2", "2.0" or "edition2"). Unsupported targets are
// reported as an error diagnostic and the document is left unchanged.
func MigrateDocument(doc *Document, targetVersion string) (*Document, []Diagnostic) {
	if targetVersion == "" {
		targetVersion = "1.0"
	}
	edition, version, ok := parseMigrationTarget(targetVersion)
	if !ok {
		return doc, []Diagnostic{{
			Severity: "error",
			Message:  fmt.Sprintf("unsupported BCL version %q: supported editions are 1 and 2", targetVersion),
			Span:     doc.Span,
		}}
	}
	return migrateDocumentEdition(doc, edition, version)
}

// MigrateDocumentToEdition stamps the given edition (1 or 2).
func MigrateDocumentToEdition(doc *Document, edition int) (*Document, []Diagnostic) {
	if edition != 1 && edition != 2 {
		return doc, []Diagnostic{{
			Severity: "error",
			Message:  fmt.Sprintf("unsupported BCL edition %d: supported editions are 1 and 2", edition),
			Span:     doc.Span,
		}}
	}
	return migrateDocumentEdition(doc, edition, fmt.Sprintf("%d.0", edition))
}

func parseMigrationTarget(target string) (edition int, version string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "1", "1.0", "edition1", "edition 1":
		return 1, "1.0", true
	case "2", "2.0", "edition2", "edition 2":
		return 2, "2.0", true
	}
	return 0, "", false
}

func migrateDocumentEdition(doc *Document, edition int, version string) (*Document, []Diagnostic) {
	var diags []Diagnostic
	var found bool
	for _, n := range doc.Items {
		if b, ok := n.(*Block); ok && b.Type == "bcl" {
			found = true
			if current := blockStringField(b, "edition"); current != "" {
				if n, err := strconv.Atoi(current); err == nil && n > edition {
					diags = append(diags, Diagnostic{
						Severity: "warning",
						Message:  fmt.Sprintf("document declares edition %d; migrating down to edition %d may change semantics", n, edition),
						Span:     b.Span,
					})
				}
			}
			setBlockField(b, "version", &Literal{Type: "string", Data: version, Span: b.Span})
			setBlockField(b, "edition", &Literal{Type: "int", Data: int64(edition), Span: b.Span})
			if edition >= 2 {
				setBlockField(b, "strict", &Literal{Type: "bool", Data: true, Span: b.Span})
			}
		}
	}
	if !found {
		doc.Items = append([]Node{&Block{Type: "bcl", Body: []Node{
			&Assignment{Name: "version", Value: &Literal{Type: "string", Data: version}},
			&Assignment{Name: "edition", Value: &Literal{Type: "int", Data: int64(edition)}},
			&Assignment{Name: "strict", Value: &Literal{Type: "bool", Data: true}},
		}, Span: doc.Span}}, doc.Items...)
		diags = append(diags, Diagnostic{Severity: "info", Message: fmt.Sprintf("added bcl version declaration (edition %d)", edition), Span: doc.Span})
	} else {
		diags = append(diags, Diagnostic{Severity: "info", Message: fmt.Sprintf("migrated bcl declaration to edition %d (version %s)", edition, version), Span: doc.Span})
	}
	return doc, diags
}

func blockStringField(b *Block, name string) string {
	for _, n := range b.Body {
		if a, ok := n.(*Assignment); ok && a.Name == name {
			if lit, ok := a.Value.(*Literal); ok {
				return fmt.Sprint(lit.Data)
			}
		}
	}
	return ""
}

type FetchOptions struct {
	CacheDir string
	Offline  bool
	// Timeout bounds each individual fetch. Zero uses DefaultFetchTimeout: git and
	// http both wait forever by default, and a module fetch that never returns
	// hangs whatever is driving it.
	Timeout time.Duration
	// AllowedHosts optionally restricts which hosts modules may be fetched from.
	// Empty allows any host, because fetching is something an operator runs
	// deliberately against a lockfile they control.
	AllowedHosts []string
}

// DefaultFetchTimeout bounds a single module fetch.
const DefaultFetchTimeout = 2 * time.Minute

// maxRegistryResponse caps what a registry may return, so an endless or hostile
// response cannot exhaust memory.
const maxRegistryResponse = 64 << 20

func FetchRemoteModules(lock *Lockfile, opts FetchOptions) error {
	return FetchRemoteModulesContext(context.Background(), lock, opts)
}

// FetchRemoteModulesContext fetches every remote module named by the lockfile
// through the same code path as FetchModules (pinned git checkouts and
// registry archive installation into the cache), updating lock entries with
// the fetched commit/checksum/extracted path. It can be cancelled.
func FetchRemoteModulesContext(ctx context.Context, lock *Lockfile, opts FetchOptions) error {
	if lock == nil {
		return nil
	}
	cacheDir := opts.CacheDir
	if cacheDir == "" {
		cacheDir = moduleCacheDir("")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultFetchTimeout
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return err
	}
	client := &http.Client{Timeout: timeout}
	for i := range lock.Modules {
		entry := &lock.Modules[i]
		switch entry.Kind {
		case "git":
			if err := fetchGitModuleContext(ctx, entry, cacheDir, timeout, opts.AllowedHosts, opts.Offline); err != nil {
				return err
			}
		case "registry":
			if opts.Offline {
				return fmt.Errorf("offline mode: cannot fetch registry module %s", entry.Source)
			}
			if err := checkFetchHost(firstNonEmpty(entry.ArchiveURL, entry.Resolved), opts.AllowedHosts); err != nil {
				return err
			}
			if err := fetchRegistryArchiveContext(ctx, entry, cacheDir, client); err != nil {
				return err
			}
		}
	}
	return nil
}

// runGit runs one git command with a deadline and with prompting disabled, so a
// repository that asks for credentials fails instead of blocking forever.
func runGit(ctx context.Context, timeout time.Duration, dir string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GCM_INTERACTIVE=never")
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("git %s timed out after %s", args[0], timeout)
		}
		return err
	}
	return nil
}

func runGitOutput(ctx context.Context, timeout time.Duration, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GCM_INTERACTIVE=never")
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git %s timed out after %s", args[0], timeout)
		}
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

// validateGitSource rejects a source git would read as something other than a
// repository. A leading "-" becomes a flag - "--upload-pack=<cmd>" runs <cmd> -
// and the ext:: and fd:: transports execute a command by design.
func validateGitSource(source string, allowedHosts []string) error {
	source = strings.TrimSpace(source)
	if source == "" {
		return fmt.Errorf("git module source is empty")
	}
	if strings.HasPrefix(source, "-") {
		return fmt.Errorf("git module source %q may not start with %q: git would read it as an option", source, "-")
	}
	lower := strings.ToLower(source)
	for _, transport := range []string{"ext::", "fd::"} {
		if strings.HasPrefix(lower, transport) {
			return fmt.Errorf("git transport %q executes a command and is not allowed (module %q)", transport, source)
		}
	}
	return checkFetchHost(source, allowedHosts)
}

// validGitRevision keeps a revision to the characters a ref or object id can
// contain, so it can never be read as an option or a path.
func validGitRevision(rev string) bool {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return false
	}
	for _, r := range rev {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-' || r == '/' || r == '+':
		default:
			return false
		}
	}
	return true
}

func checkFetchHost(source string, allowedHosts []string) error {
	if len(allowedHosts) == 0 {
		return nil
	}
	host := fetchSourceHost(source)
	for _, allowed := range allowedHosts {
		allowed = strings.TrimSpace(allowed)
		if allowed == "*" || strings.EqualFold(allowed, host) {
			return nil
		}
	}
	return fmt.Errorf("module host %q is not in FetchOptions.AllowedHosts", host)
}

// fetchSourceHost pulls the host out of either a URL or an scp-style git address
// such as git@github.com:owner/repo.git.
func fetchSourceHost(source string) string {
	if parsed, err := url.Parse(source); err == nil && parsed.Host != "" {
		return strings.ToLower(parsed.Hostname())
	}
	if at := strings.Index(source, "@"); at >= 0 {
		rest := source[at+1:]
		if colon := strings.IndexAny(rest, ":/"); colon > 0 {
			return strings.ToLower(rest[:colon])
		}
		return strings.ToLower(rest)
	}
	return ""
}

func normalizedMap(n *Normalized) map[string]any {
	m := make(map[string]any, 11)
	if n == nil {
		return m
	}
	if n.Version != "" {
		m["version"] = n.Version
	}
	if len(n.Body) > 0 {
		m["body"] = n.Body
	}
	if len(n.Blocks) > 0 {
		m["blocks"] = n.Blocks
	}
	if len(n.Constants) > 0 {
		m["constants"] = n.Constants
	}
	if len(n.Sets) > 0 {
		m["sets"] = n.Sets
	}
	if len(n.Types) > 0 {
		m["types"] = n.Types
	}
	if len(n.Imports) > 0 {
		m["imports"] = n.Imports
	}
	if len(n.Modules) > 0 {
		m["modules"] = n.Modules
	}
	if len(n.Namespaces) > 0 {
		m["namespaces"] = n.Namespaces
	}
	if len(n.Schemas) > 0 {
		m["schemas"] = n.Schemas
	}
	if len(n.Diagnostics) > 0 {
		m["diagnostics"] = n.Diagnostics
	}
	return m
}

func selectFields(m map[string]any, fields []string) map[string]any {
	out := make(map[string]any, len(fields))
	for _, path := range fields {
		if v, ok := getPath(m, path); ok {
			setPath(out, path, v)
		}
	}
	return out
}

func redactPaths(v any, paths []string) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	cp := cloneMap(m)
	for _, path := range paths {
		setPath(cp, path, "****")
	}
	return cp
}

func writeYAML(b *bytes.Buffer, v any, indent int) {
	pad := strings.Repeat("  ", indent)
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			b.WriteString(pad + "{}\n")
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(b, "%s%s:", pad, yamlMarshalKey(k))
			if isScalarYAML(x[k]) || isEmptyYAMLCollection(x[k]) {
				b.WriteByte(' ')
				writeYAMLScalar(b, x[k])
				b.WriteByte('\n')
			} else {
				b.WriteByte('\n')
				writeYAML(b, x[k], indent+1)
			}
		}
	case []any:
		if len(x) == 0 {
			b.WriteString(pad + "[]\n")
			return
		}
		for _, item := range x {
			fmt.Fprintf(b, "%s-", pad)
			if isScalarYAML(item) || isEmptyYAMLCollection(item) {
				b.WriteByte(' ')
				writeYAMLScalar(b, item)
				b.WriteByte('\n')
			} else {
				b.WriteByte('\n')
				writeYAML(b, item, indent+1)
			}
		}
	default:
		b.WriteString(pad)
		writeYAMLScalar(b, x)
		b.WriteByte('\n')
	}
}

func isEmptyYAMLCollection(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

func yamlMarshalKey(k string) string {
	var b bytes.Buffer
	writeYAMLString(&b, k)
	return b.String()
}

func writeYAMLScalar(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case string:
		writeYAMLString(b, x)
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		writeYAMLFloat(b, x, 64)
	case float32:
		writeYAMLFloat(b, float64(x), 32)
	case int:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int8:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int16:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int32:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case uint:
		b.WriteString(strconv.FormatUint(uint64(x), 10))
	case uint8:
		b.WriteString(strconv.FormatUint(uint64(x), 10))
	case uint16:
		b.WriteString(strconv.FormatUint(uint64(x), 10))
	case uint32:
		b.WriteString(strconv.FormatUint(uint64(x), 10))
	case uint64:
		b.WriteString(strconv.FormatUint(x, 10))
	case time.Time:
		b.WriteString(x.Format(time.RFC3339Nano))
	case LocalDate:
		b.WriteString(string(x))
	case LocalTime:
		// YAML has no local-time type; quote it so it stays a string
		// rather than resolving as sexagesimal.
		writeYAMLString(b, string(x))
	case LocalDateTime:
		b.WriteString(strings.Replace(string(x), "T", " ", 1))
	case time.Duration:
		writeYAMLString(b, x.String())
	case []byte:
		b.WriteString("!!binary ")
		b.WriteString(base64.StdEncoding.EncodeToString(x))
	case map[string]any:
		if len(x) == 0 {
			b.WriteString("{}")
		} else {
			encoded, _ := json.Marshal(x)
			b.Write(encoded)
		}
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
		} else {
			encoded, _ := json.Marshal(x)
			b.Write(encoded)
		}
	default:
		fmt.Fprintf(b, "%v", x)
	}
}

func writeYAMLFloat(b *bytes.Buffer, f float64, bits int) {
	switch {
	case math.IsNaN(f):
		b.WriteString(".nan")
	case math.IsInf(f, 1):
		b.WriteString(".inf")
	case math.IsInf(f, -1):
		b.WriteString("-.inf")
	default:
		b.Write(appendExactFloat(nil, f, bits))
	}
}

func writeYAMLString(b *bytes.Buffer, s string) {
	if s == "" || needsYAMLQuote(s) {
		encoded, _ := json.Marshal(s)
		b.Write(encoded)
		return
	}
	b.WriteString(s)
}

// needsYAMLQuote reports whether s would not round-trip as a plain scalar:
// it resolves as another type, contains indicators, or has leading/trailing
// space or line breaks.
func needsYAMLQuote(s string) bool {
	if s != strings.TrimSpace(s) {
		return true
	}
	// Would resolve as a non-string plain scalar?
	if _, isString := resolveYAMLPlainScalar(s).(string); !isString {
		return true
	}
	switch strings.ToLower(s) {
	case "yes", "no", "on", "off", "y", "n":
		return true // YAML 1.1 booleans in other parsers
	}
	for i, r := range s {
		switch r {
		case ':', '#', '\n', '\r', '\t', '"', '\'', '[', ']', '{', '}', ',', '&', '*', '!', '|', '>', '@', '`', '%':
			// ':' and '#' only matter in some positions, but quoting is
			// always safe.
			_ = i
			return true
		}
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	if s != "" {
		switch s[0] {
		case '-', '?', ':', ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`':
			return true
		}
		if strings.HasSuffix(s, ":") {
			return true
		}
	}
	return false
}

func isScalarYAML(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	default:
		return true
	}
}

func getPath(m map[string]any, path string) (any, bool) {
	var cur any = m
	for _, part := range strings.Split(path, ".") {
		next, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = next[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func setPath(m map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	cur := m
	for _, part := range parts[:len(parts)-1] {
		next, ok := cur[part].(map[string]any)
		if !ok {
			next = make(map[string]any, 1)
			cur[part] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = value
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if child, ok := v.(map[string]any); ok {
			out[k] = cloneMap(child)
		} else {
			out[k] = v
		}
	}
	return out
}

func exportName(s string) string {
	var b strings.Builder
	upperNext := true
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' {
			upperNext = true
			continue
		}
		if upperNext && r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		b.WriteRune(r)
		upperNext = false
	}
	return b.String()
}

func goType(t string) string {
	switch {
	case strings.HasPrefix(t, "list"):
		return "[]any"
	case strings.HasPrefix(t, "map"), t == "object":
		return "map[string]any"
	case t == "int":
		return "int64"
	case t == "float":
		return "float64"
	case t == "bool":
		return "bool"
	default:
		return "string"
	}
}

func setBlockField(b *Block, name string, value Value) {
	for _, n := range b.Body {
		if a, ok := n.(*Assignment); ok && a.Name == name {
			a.Value = value
			return
		}
	}
	b.Body = append(b.Body, &Assignment{Name: name, Value: value})
}

func safePath(s string) string {
	s = strings.NewReplacer("/", "_", ":", "_", "\\", "_").Replace(s)
	return strings.Trim(s, "_")
}
