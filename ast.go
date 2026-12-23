package bcl

import (
	"encoding/json"
	"sync"
)

type Position struct {
	Line   int `json:"line"`
	Column int `json:"column"`
	Offset int `json:"offset"`
}

type Span struct {
	File  string   `json:"file,omitempty"`
	Start Position `json:"start"`
	End   Position `json:"end"`
}

type Diagnostic struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Span     Span   `json:"span,omitempty"`
	// Code is a stable identifier for this class of problem, such as "BCL0100".
	// Message text may be reworded; a code keeps its meaning, so tooling can
	// suppress, explain, or offer a fix for it. See codes.go.
	Code string `json:"code,omitempty"`
}

type ErrorList []Diagnostic

func (e ErrorList) Error() string {
	if len(e) == 0 {
		return ""
	}
	return FormatDiagnostics(e)
}

type Node interface {
	node()
	GetSpan() Span
}

type Document struct {
	File  string `json:"file,omitempty"`
	Items []Node `json:"items"`
	Span  Span   `json:"span,omitempty"`
}

func (*Document) node()           {}
func (d *Document) GetSpan() Span { return d.Span }

type Assignment struct {
	Name        string   `json:"name"`
	Value       Value    `json:"value"`
	Sensitive   bool     `json:"sensitive,omitempty"`
	Annotations []string `json:"annotations,omitempty"`
	Span        Span     `json:"span,omitempty"`
}

func (*Assignment) node()           {}
func (a *Assignment) GetSpan() Span { return a.Span }

type Block struct {
	Type        string   `json:"type"`
	ID          string   `json:"id,omitempty"`
	Body        []Node   `json:"body"`
	Annotations []string `json:"annotations,omitempty"`
	Span        Span     `json:"span,omitempty"`
}

func (*Block) node()           {}
func (b *Block) GetSpan() Span { return b.Span }

type Spread struct {
	Target string `json:"target"`
	Body   []Node `json:"body,omitempty"`
	Span   Span   `json:"span,omitempty"`
}

func (*Spread) node()           {}
func (s *Spread) GetSpan() Span { return s.Span }

type ConstDecl struct {
	Name  string `json:"name"`
	Value Value  `json:"value"`
	Span  Span   `json:"span,omitempty"`
}

func (*ConstDecl) node()           {}
func (c *ConstDecl) GetSpan() Span { return c.Span }

// LetDecl is an immutable, sequentially-scoped local binding:
//
//	let workers = clamp(cpu * 2, 2, 64)
//	let { host, port } = server
//
// A let is visible to later declarations in the same block (and nested
// blocks) after its definition point, never before it, and cannot be
// redefined in the same scope. It is not emitted into the normalized
// document body; it exists only to compute other values.
type LetDecl struct {
	Names       []string `json:"names"`
	Destructure bool     `json:"destructure,omitempty"`
	Type        string   `json:"type,omitempty"`
	Value       Value    `json:"value"`
	Span        Span     `json:"span,omitempty"`
}

func (*LetDecl) node()           {}
func (l *LetDecl) GetSpan() Span { return l.Span }

// FnParam is one parameter of a FnDecl. Type may be empty (untyped).
type FnParam struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
	Span Span   `json:"span,omitempty"`
}

// FnDecl is a pure user function:
//
//	fn worker_count(cpu int, memory_gb float) int => clamp(cpu * 2, 2, 64)
//	fn double(n) { return n * 2 }
//
// Functions are hoisted within their containing scope (so recursion and
// mutual recursion work), are callable from assignments, expressions and
// conditions compiled in that scope, and evaluate their body with only
// their arguments, visible lets/constants, and capabilities the caller
// already granted. Recursion is depth-limited at call time.
type FnDecl struct {
	Name       string    `json:"name"`
	Params     []FnParam `json:"params,omitempty"`
	ReturnType string    `json:"return_type,omitempty"`
	Body       string    `json:"body"`
	Span       Span      `json:"span,omitempty"`
}

func (*FnDecl) node()           {}
func (f *FnDecl) GetSpan() Span { return f.Span }

type ImportDecl struct {
	Path  string `json:"path"`
	Alias string `json:"alias,omitempty"`
	Span  Span   `json:"span,omitempty"`
}

func (*ImportDecl) node()           {}
func (i *ImportDecl) GetSpan() Span { return i.Span }

type ParamDecl struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required,omitempty"`
	Default     Value  `json:"default,omitempty"`
	Description string `json:"description,omitempty"`
	Span        Span   `json:"span,omitempty"`
}

func (*ParamDecl) node()           {}
func (p *ParamDecl) GetSpan() Span { return p.Span }

func (*TypeDecl) node()           {}
func (t *TypeDecl) GetSpan() Span { return t.Span }

type SchemaDecl struct {
	Name     string           `json:"name"`
	Options  map[string]Value `json:"options,omitempty"`
	Fields   []SchemaField    `json:"fields"`
	Sections map[string]Value `json:"sections,omitempty"`
	Span     Span             `json:"span,omitempty"`
}

func (*SchemaDecl) node()           {}
func (s *SchemaDecl) GetSpan() Span { return s.Span }

type SchemaField struct {
	Required             bool             `json:"required"`
	Name                 string           `json:"name"`
	Type                 string           `json:"type"`
	Ref                  string           `json:"ref,omitempty"`
	Const                Value            `json:"const,omitempty"`
	Default              Value            `json:"default,omitempty"`
	Enum                 []Value          `json:"enum,omitempty"`
	Fields               []SchemaField    `json:"fields,omitempty"`
	Items                string           `json:"items,omitempty"`
	PrefixItems          []string         `json:"prefix_items,omitempty"`
	Contains             string           `json:"contains,omitempty"`
	Description          string           `json:"description,omitempty"`
	Title                string           `json:"title,omitempty"`
	Deprecated           string           `json:"deprecated,omitempty"`
	Sensitive            bool             `json:"sensitive,omitempty"`
	Generated            bool             `json:"generated,omitempty"`
	Derived              bool             `json:"derived,omitempty"`
	ReadOnly             bool             `json:"read_only,omitempty"`
	WriteOnly            bool             `json:"write_only,omitempty"`
	Nullable             bool             `json:"nullable,omitempty"`
	UniqueItems          bool             `json:"unique_items,omitempty"`
	Closed               bool             `json:"closed,omitempty"`
	ClosedSet            bool             `json:"closed_set,omitempty"`
	AdditionalProperties *bool            `json:"additional_properties,omitempty"`
	Min                  Value            `json:"min,omitempty"`
	Max                  Value            `json:"max,omitempty"`
	ExclusiveMin         Value            `json:"exclusive_min,omitempty"`
	ExclusiveMax         Value            `json:"exclusive_max,omitempty"`
	MultipleOf           Value            `json:"multiple_of,omitempty"`
	MinLen               Value            `json:"min_len,omitempty"`
	MaxLen               Value            `json:"max_len,omitempty"`
	MinItems             Value            `json:"min_items,omitempty"`
	MaxItems             Value            `json:"max_items,omitempty"`
	MinProps             Value            `json:"min_props,omitempty"`
	MaxProps             Value            `json:"max_props,omitempty"`
	Pattern              string           `json:"pattern,omitempty"`
	Format               string           `json:"format,omitempty"`
	ContentEncoding      string           `json:"content_encoding,omitempty"`
	ContentMediaType     string           `json:"content_media_type,omitempty"`
	Examples             []Value          `json:"examples,omitempty"`
	PatternProperties    Value            `json:"pattern_properties,omitempty"`
	DependentRequired    Value            `json:"dependent_required,omitempty"`
	LTField              string           `json:"lt_field,omitempty"`
	LTEField             string           `json:"lte_field,omitempty"`
	GTField              string           `json:"gt_field,omitempty"`
	GTEField             string           `json:"gte_field,omitempty"`
	EqField              string           `json:"eq_field,omitempty"`
	AllOf                []string         `json:"all_of,omitempty"`
	AnyOf                []string         `json:"any_of,omitempty"`
	OneOf                []string         `json:"one_of,omitempty"`
	Not                  string           `json:"not,omitempty"`
	If                   string           `json:"if,omitempty"`
	Then                 string           `json:"then,omitempty"`
	Else                 string           `json:"else,omitempty"`
	Classification       string           `json:"classification,omitempty"`
	Audit                string           `json:"audit,omitempty"`
	Explain              string           `json:"explain,omitempty"`
	PII                  string           `json:"pii,omitempty"`
	PolicyTag            string           `json:"policy_tag,omitempty"`
	Owner                string           `json:"owner,omitempty"`
	Severity             string           `json:"severity,omitempty"`
	Extensions           map[string]Value `json:"extensions,omitempty"`
	Span                 Span             `json:"span,omitempty"`
}

type Value interface {
	value()
	Kind() string
	GetSpan() Span
	ToInterface(redact bool) any
}

type Literal struct {
	Type      string `json:"type"`
	Raw       string `json:"raw,omitempty"`
	Data      any    `json:"data"`
	Sensitive bool   `json:"sensitive,omitempty"`
	Span      Span   `json:"span,omitempty"`
}

func (*Literal) value()          {}
func (l *Literal) Kind() string  { return l.Type }
func (l *Literal) GetSpan() Span { return l.Span }
func (l *Literal) ToInterface(redact bool) any {
	if redact && l.Sensitive {
		return "****"
	}
	return l.Data
}

type List struct {
	Items []Value `json:"items"`
	Tuple bool    `json:"tuple,omitempty"`
	Span  Span    `json:"span,omitempty"`
}

func (*List) value()          {}
func (l *List) Kind() string  { return "list" }
func (l *List) GetSpan() Span { return l.Span }
func (l *List) ToInterface(redact bool) any {
	out := make([]any, len(l.Items))
	for i, v := range l.Items {
		out[i] = v.ToInterface(redact)
	}
	return out
}

type Object struct {
	Fields []Node `json:"fields"`
	Span   Span   `json:"span,omitempty"`
}

func (*Object) node()           {}
func (*Object) value()          {}
func (o *Object) Kind() string  { return "object" }
func (o *Object) GetSpan() Span { return o.Span }
func (o *Object) ToInterface(redact bool) any {
	m := make(map[string]any, len(o.Fields))
	for _, n := range o.Fields {
		switch x := n.(type) {
		case *Assignment:
			m[x.Name] = x.Value.ToInterface(redact || x.Sensitive)
		case *Block:
			m[x.Type] = appendBlock(m[x.Type], normalizeBlock(x, redact))
		case *Spread:
			// Spread resolution needs compiler context, so raw AST conversion keeps a marker.
			m["$spread"] = appendBlock(m["$spread"], map[string]any{"target": x.Target})
		}
	}
	return m
}

type Expr struct {
	Raw  string `json:"raw"`
	Span Span   `json:"span,omitempty"`
}

func (*Expr) value()          {}
func (e *Expr) Kind() string  { return "expression" }
func (e *Expr) GetSpan() Span { return e.Span }
func (e *Expr) ToInterface(bool) any {
	return map[string]any{"$expr": e.Raw}
}

type Condition struct {
	Op       string       `json:"op"`
	Expr     *Expr        `json:"expr,omitempty"`
	Children []*Condition `json:"children,omitempty"`
	Span     Span         `json:"span,omitempty"`
}

func (*Condition) value()          {}
func (c *Condition) Kind() string  { return "condition" }
func (c *Condition) GetSpan() Span { return c.Span }
func (c *Condition) ToInterface(bool) any {
	if c.Expr != nil {
		return map[string]any{"op": c.Op, "expr": c.Expr.Raw}
	}
	children := make([]any, len(c.Children))
	for i, child := range c.Children {
		children[i] = child.ToInterface(false)
	}
	return map[string]any{"op": c.Op, "children": children}
}

type Call struct {
	Name string  `json:"name"`
	Args []Value `json:"args,omitempty"`
	Span Span    `json:"span,omitempty"`
}

func (*Call) value()          {}
func (c *Call) Kind() string  { return "call" }
func (c *Call) GetSpan() Span { return c.Span }
func (c *Call) ToInterface(redact bool) any {
	args := make([]any, len(c.Args))
	for i, a := range c.Args {
		args[i] = a.ToInterface(redact)
	}
	return map[string]any{"$call": c.Name, "args": args}
}

type Reference struct {
	Path string `json:"path"`
	Span Span   `json:"span,omitempty"`
}

func (*Reference) value()          {}
func (r *Reference) Kind() string  { return "reference" }
func (r *Reference) GetSpan() Span { return r.Span }
func (r *Reference) ToInterface(bool) any {
	return map[string]any{"$ref": r.Path}
}

type Normalized struct {
	Version     string              `json:"version,omitempty"`
	Body        map[string]any      `json:"body,omitempty"`
	Blocks      []map[string]any    `json:"blocks,omitempty"`
	Constants   map[string]any      `json:"constants,omitempty"`
	Functions   map[string]any      `json:"functions,omitempty"`
	Params      map[string]any      `json:"params,omitempty"`
	Predicates  map[string]any      `json:"predicates,omitempty"`
	Tests       []map[string]any    `json:"tests,omitempty"`
	Sets        map[string][]any    `json:"sets,omitempty"`
	Types       map[string]string   `json:"types,omitempty"`
	Imports     []map[string]string `json:"imports,omitempty"`
	Modules     []map[string]any    `json:"modules,omitempty"`
	Namespaces  map[string]any      `json:"namespaces,omitempty"`
	Schemas     map[string]any      `json:"schemas,omitempty"`
	Diagnostics []Diagnostic        `json:"diagnostics,omitempty"`
}

type CompileResult struct {
	Normalized    *Normalized      `json:"normalized"`
	Diagnostics   []Diagnostic     `json:"diagnostics,omitempty"`
	Sensitive     []string         `json:"sensitive,omitempty"`
	Dependencies  []Dependency     `json:"dependencies,omitempty"`
	SourceSpans   map[string]Span  `json:"source_spans,omitempty"`
	Lockfile      *Lockfile        `json:"lockfile,omitempty"`
	Explain       []ExplainStep    `json:"explain,omitempty"`
	Capabilities  map[string]any   `json:"capabilities,omitempty"`
	Params        map[string]any   `json:"params,omitempty"`
	Predicates    map[string]any   `json:"predicates,omitempty"`
	Tests         []map[string]any `json:"tests,omitempty"`
	Strict        bool             `json:"strict"`
	ActiveProfile string           `json:"active_profile,omitempty"`
}

type Dependency struct {
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	Resolved string `json:"resolved,omitempty"`
	Checksum string `json:"checksum,omitempty"`
}

type ExplainStep struct {
	Phase   string `json:"phase"`
	Message string `json:"message"`
	Span    Span   `json:"span,omitempty"`
	Details any    `json:"details,omitempty"`
}

type TypeDecl struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Span Span   `json:"span,omitempty"`
}

// sensitiveFieldNames collects schema field names marked sensitive, keyed by
// schema name, plus the union across schemas for body-level redaction.
func (n *Normalized) sensitiveFieldNames() (bySchema map[string]map[string]bool, all map[string]bool) {
	bySchema = map[string]map[string]bool{}
	all = map[string]bool{}
	for schemaName, raw := range n.Schemas {
		schema, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fields := schemaFieldsFromAny(schema["fields"])
		var collect func([]map[string]any)
		collect = func(fields []map[string]any) {
			for _, f := range fields {
				if sensitive, _ := f["sensitive"].(bool); sensitive {
					name := fieldName(f)
					if bySchema[schemaName] == nil {
						bySchema[schemaName] = map[string]bool{}
					}
					bySchema[schemaName][name] = true
					all[name] = true
				}
				collect(schemaFieldsFromAny(f["fields"]))
			}
		}
		collect(fields)
	}
	return bySchema, all
}

// redactNormalized replaces sensitive schema field values with "****" in
// place. Blocks are redacted by their schema; body maps by field name.
func redactNormalized(n *Normalized) {
	if n == nil {
		return
	}
	bySchema, all := n.sensitiveFieldNames()
	if len(all) == 0 {
		return
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			// A compiled block: redact its body's sensitive fields by schema.
			if typ, ok := x["type"].(string); ok {
				if body, ok := x["body"].(map[string]any); ok {
					for name := range bySchema[typ] {
						if _, present := body[name]; present {
							body[name] = "****"
						}
					}
				}
			}
			for k, val := range x {
				if all[k] && k != "type" && k != "id" {
					// Only redact leaf values by name; a same-named section
					// map is walked so its own sensitive leaves are caught.
					if _, isMap := val.(map[string]any); !isMap {
						if _, isList := val.([]any); !isList {
							x[k] = "****"
							continue
						}
					}
				}
				x[k] = walk(val)
			}
			return x
		case []any:
			for i, item := range x {
				x[i] = walk(item)
			}
			return x
		default:
			return v
		}
	}
	if n.Body != nil {
		walk(n.Body)
	}
	for _, b := range n.Blocks {
		walk(b)
	}
	for _, ns := range n.Namespaces {
		walk(ns)
	}
}

func (n *Normalized) JSON(redact bool) ([]byte, error) {
	if redact {
		// Deep-copy through JSON so redaction never mutates the caller's
		// normalized document, then redact sensitive schema fields.
		raw, err := json.Marshal(n)
		if err != nil {
			return nil, err
		}
		var cp Normalized
		if err := json.Unmarshal(raw, &cp); err != nil {
			return nil, err
		}
		redactNormalized(&cp)
		return json.MarshalIndent(&cp, "", "  ")
	}
	return json.MarshalIndent(n, "", "  ")
}

func appendBlock(existing any, block any) any {
	if existing == nil {
		return []any{block}
	}
	if s, ok := existing.([]any); ok {
		return append(s, block)
	}
	return []any{existing, block}
}

func normalizeBlock(b *Block, redact bool) map[string]any {
	out := make(map[string]any, 3)
	out["type"] = b.Type
	if b.ID != "" {
		out["id"] = b.ID
	}
	body := (&Object{Fields: b.Body}).ToInterface(redact)
	if m, ok := body.(map[string]any); ok {
		out["body"] = m
	}
	return out
}

// Boxed-string interning: converting a string to any allocates a copy of the
// string header on the heap. Normalized output and literal data box the same
// short strings (field names, type names, ops, identifiers) over and over, so
// they are interned in a bounded process-wide cache. Strings are immutable,
// so sharing the boxed value is safe. The cache is capped; once full, new
// strings box normally. This only helps repeated compiles of similar
// documents; a first compile of a unique document boxes as before.
var (
	boxedStringMu    sync.RWMutex
	boxedStringCache     = map[string]any{}
	boxedTrue        any = true
	boxedFalse       any = false
)

const (
	boxedStringMaxLen   = 128
	boxedStringCacheCap = 16384
)

func boxedString(s string) any {
	if len(s) > boxedStringMaxLen {
		return s
	}
	boxedStringMu.RLock()
	v, ok := boxedStringCache[s]
	boxedStringMu.RUnlock()
	if ok {
		return v
	}
	boxedStringMu.Lock()
	if v, ok := boxedStringCache[s]; ok {
		boxedStringMu.Unlock()
		return v
	}
	v = s
	if len(boxedStringCache) < boxedStringCacheCap {
		boxedStringCache[s] = v
	}
	boxedStringMu.Unlock()
	return v
}

func boxedBool(b bool) any {
	if b {
		return boxedTrue
	}
	return boxedFalse
}
