package bcl

// Context-aware, generic and capability-scoped API surface (roadmap §12).
//
// This file is additive: CompileBytes/Unmarshal and friends keep their
// existing behaviour. The new entry points are:
//
//   - CompileContext / CompileProgram: context checked before and after
//     compilation (compilation itself is CPU-bound and not preemptible, so a
//     cancellation that lands mid-compile is reported on return).
//   - CompileWith / CompileProgramWith: CompileOptions carrying an edition,
//     an overlay name and a Capabilities grant, translated onto Options.
//   - Program: an immutable-ish wrapper around *Normalized with a content
//     hash, edition, dotted-path lookup and overlay provenance.
//   - DecodeNormalized[T] / DecodeSource[T]: generic strict decode. The name
//     Decode is already taken by the io.Reader decoder in encoding.go and Go
//     has no overloading, hence DecodeNormalized (alias DecodeAs).

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
)

// Capabilities is a host grant intersected with the document's requests.
// The zero value means "no opinion": the underlying Options fields are left
// untouched. As soon as any field is set, the boolean grants become
// authoritative (deny-by-default): e.g. Capabilities{Env: true} grants env
// access and denies time/hash/encoding unless they are also set. Roots and
// host lists replace the corresponding Options lists when non-empty.
type Capabilities struct {
	Env          bool
	Time         bool
	Hash         bool
	Encoding     bool
	EnvAllowList []string // if set, only these env names are visible (implies Env)
	ImportRoots  []string // -> Options.AllowedImportRoots
	DatasetRoots []string // -> Options.AllowedDatasetRoots
	HTTPHosts    []string // -> Options.AllowedHTTPHosts
}

func (c Capabilities) isZero() bool {
	return !c.Env && !c.Time && !c.Hash && !c.Encoding &&
		len(c.EnvAllowList) == 0 && len(c.ImportRoots) == 0 &&
		len(c.DatasetRoots) == 0 && len(c.HTTPHosts) == 0
}

// CompileOptions bundles the legacy Options with edition, overlay and
// capability selection.
//
// Edition 0 means "document/default" (edition 1 semantics). Edition 2 forces
// Strict compilation: validation errors (including unknown schema types,
// unresolved references and duplicate declarations, which the validator
// already reports) fail the compile instead of being reported as
// diagnostics on a successful result. Other editions are an error.
//
// Overlay, when set, names an `overlay "name" { ... }` block in the source
// (see overlay_next.go for the syntax). The overlay and its extends chain
// are applied to the compiled body; use CompileProgramWith to also obtain
// the Provenance. Overlay is independent of Options.Profile.
type CompileOptions struct {
	Options      Options
	Edition      int
	Overlay      string
	Capabilities Capabilities
}

// options translates CompileOptions onto a fresh Options value. The
// receiver's Options is copied, never mutated.
func (co CompileOptions) options() (Options, error) {
	if co.Edition != 0 && co.Edition != 1 && co.Edition != 2 {
		return Options{}, fmt.Errorf("bcl: unsupported edition %d: supported editions are 1 and 2", co.Edition)
	}
	opts := co.Options
	if co.Edition >= 2 {
		opts.Strict = true
	}
	caps := co.Capabilities
	if !caps.isZero() {
		opts.AllowEnv = caps.Env || len(caps.EnvAllowList) > 0
		opts.AllowTime = caps.Time
		opts.AllowHash = caps.Hash
		opts.AllowEncoding = caps.Encoding
		if len(caps.ImportRoots) > 0 {
			opts.AllowedImportRoots = append([]string(nil), caps.ImportRoots...)
		}
		if len(caps.DatasetRoots) > 0 {
			opts.AllowedDatasetRoots = append([]string(nil), caps.DatasetRoots...)
		}
		if len(caps.HTTPHosts) > 0 {
			opts.AllowedHTTPHosts = append([]string(nil), caps.HTTPHosts...)
		}
		if len(caps.EnvAllowList) > 0 {
			allowed := make(map[string]bool, len(caps.EnvAllowList))
			for _, name := range caps.EnvAllowList {
				allowed[name] = true
			}
			lookup := opts.Env
			if lookup == nil {
				lookup = os.LookupEnv
			}
			opts.Env = func(name string) (string, bool) {
				if !allowed[name] {
					return "", false
				}
				return lookup(name)
			}
		}
	}
	return opts, nil
}

func ctxOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// CompileContext compiles src like CompileBytes, honouring ctx before and
// after compilation. A cancelled context yields ctx.Err() (wrapped so
// errors.Is works) and no result.
func CompileContext(ctx context.Context, src []byte, opts *Options) (*Normalized, error) {
	ctx = ctxOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("bcl: compile: %w", err)
	}
	n, err := CompileBytes(src, opts)
	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("bcl: compile: %w", cerr)
	}
	return n, err
}

// CompileWith compiles src under CompileOptions (edition, capabilities and
// optional overlay application to the resulting body).
func CompileWith(ctx context.Context, src []byte, co CompileOptions) (*Normalized, error) {
	prog, err := CompileProgramWith(ctx, src, co)
	if err != nil {
		return nil, err
	}
	return prog.Normalized(), nil
}

// Program wraps a compiled *Normalized with its edition, content hash and
// (when an overlay was applied) provenance. It is safe to read a Program
// concurrently; Body returns a deep copy so callers cannot mutate the
// program through it. Normalized returns the underlying value directly for
// interop with existing APIs — treat it as read-only.
type Program struct {
	normalized *Normalized
	edition    int
	overlay    string
	provenance *Provenance
	hash       string
}

// NewProgram wraps an already-compiled Normalized. Edition 0 is inferred
// from the document's bcl declaration when present, else 1.
func NewProgram(n *Normalized, edition int) *Program {
	if edition == 0 {
		edition = inferEdition(n)
	}
	return &Program{normalized: n, edition: edition}
}

// CompileProgram compiles src and returns it as a Program.
func CompileProgram(ctx context.Context, src []byte, opts *Options) (*Program, error) {
	n, err := CompileContext(ctx, src, opts)
	if err != nil {
		return nil, err
	}
	// The compiler consumes `bcl { edition N }` without storing it on
	// Normalized, so recover it from the source declaration.
	return NewProgram(n, detectEdition(src)), nil
}

// detectEdition reads `bcl { edition N }` / `bcl { version "N.0" }` from
// source, returning 0 when undeclared.
func detectEdition(src []byte) int {
	doc, err := Parse(src)
	if err != nil {
		return 0
	}
	for _, item := range doc.Items {
		block, ok := item.(*Block)
		if !ok || block.Type != "bcl" {
			continue
		}
		for _, node := range block.Body {
			assign, ok := node.(*Assignment)
			if !ok || (assign.Name != "edition" && assign.Name != "version") {
				continue
			}
			if lit, ok := assign.Value.(*Literal); ok {
				if e := editionValue(lit.Data); e != 0 {
					return e
				}
			}
		}
	}
	return 0
}

// CompileProgramWith compiles src under CompileOptions, applying the named
// overlay (and its extends chain) to the body when one is selected.
func CompileProgramWith(ctx context.Context, src []byte, co CompileOptions) (*Program, error) {
	ctx = ctxOrBackground(ctx)
	opts, err := co.options()
	if err != nil {
		return nil, err
	}
	n, err := CompileContext(ctx, src, &opts)
	if err != nil {
		return nil, err
	}
	edition := co.Edition
	if edition == 0 {
		edition = detectEdition(src)
	}
	prog := NewProgram(n, edition)
	if co.Overlay != "" {
		overlays, err := ParseOverlays(src)
		if err != nil {
			return nil, err
		}
		body, prov, err := ApplyOverlay(n.Body, co.Overlay, overlays...)
		if err != nil {
			return nil, err
		}
		n.Body = body
		prog.overlay = co.Overlay
		prog.provenance = prov
		prog.hash = "" // body changed; recompute lazily
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("bcl: compile: %w", err)
	}
	return prog, nil
}

func inferEdition(n *Normalized) int {
	if n == nil {
		return 1
	}
	if bclBlock, ok := n.Body["bcl"].(map[string]any); ok {
		if e := editionValue(bclBlock["edition"]); e != 0 {
			return e
		}
	}
	if e := editionValue(n.Version); e != 0 {
		return e
	}
	return 1
}

func editionValue(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return int(f)
		}
	}
	return 0
}

// Normalized returns the underlying compiled document (read-only).
func (p *Program) Normalized() *Normalized {
	if p == nil {
		return nil
	}
	return p.normalized
}

// Edition returns the edition the program was compiled under (1 or 2).
func (p *Program) Edition() int {
	if p == nil || p.edition == 0 {
		return 1
	}
	return p.edition
}

// Overlay returns the overlay applied at compile time, or "".
func (p *Program) Overlay() string {
	if p == nil {
		return ""
	}
	return p.overlay
}

// Provenance returns overlay provenance, or nil if no overlay was applied.
func (p *Program) Provenance() *Provenance {
	if p == nil {
		return nil
	}
	return p.provenance
}

// Diagnostics returns compile/validation diagnostics carried on the result.
func (p *Program) Diagnostics() []Diagnostic {
	if p == nil || p.normalized == nil {
		return nil
	}
	return p.normalized.Diagnostics
}

// Hash returns the SHA-256 content hash ("sha256:<hex>") of the normalized
// program, computed once and cached. It returns "" for a nil program.
func (p *Program) Hash() string {
	if p == nil || p.normalized == nil {
		return ""
	}
	if p.hash == "" {
		if h, err := NormalizedHash(p.normalized); err == nil {
			p.hash = h
		} else if h, err := ContentHash(p.normalized.Body); err == nil {
			p.hash = h
		}
	}
	return p.hash
}

// Body returns a deep copy of the compiled body map.
func (p *Program) Body() map[string]any {
	if p == nil || p.normalized == nil {
		return nil
	}
	return cloneOverlayMap(p.normalized.Body)
}

// Get looks up a dotted path ("server.workers") in the body. Numeric
// segments index into lists. The returned value is a deep copy.
func (p *Program) Get(path string) (any, bool) {
	if p == nil || p.normalized == nil {
		return nil, false
	}
	return lookupPath(p.normalized.Body, path)
}

func lookupPath(body map[string]any, path string) (any, bool) {
	if path == "" {
		return cloneOverlayMap(body), true
	}
	var cur any = body
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			cur = node[i]
		default:
			return nil, false
		}
	}
	return cloneValue(cur), true
}

// DecodeNormalized strict-decodes a compiled document into T: unknown
// fields, type mismatches and numeric overflow are errors (the same
// strictAssign machinery as UnmarshalStrict, without recompiling).
func DecodeNormalized[T any](n *Normalized) (T, error) {
	var out T
	if n == nil {
		return out, fmt.Errorf("bcl: DecodeNormalized: nil Normalized")
	}
	rv := reflect.ValueOf(&out).Elem()
	if err := strictAssign(rv, normalizedDecodeSource(n), ""); err != nil {
		return out, err
	}
	return out, nil
}

// DecodeAs is an alias for DecodeNormalized.
func DecodeAs[T any](n *Normalized) (T, error) { return DecodeNormalized[T](n) }

// DecodeProgram strict-decodes a Program into T.
func DecodeProgram[T any](p *Program) (T, error) {
	if p == nil {
		var out T
		return out, fmt.Errorf("bcl: DecodeProgram: nil Program")
	}
	return DecodeNormalized[T](p.normalized)
}

// DecodeSource compiles src (context-aware) and strict-decodes it into T.
func DecodeSource[T any](ctx context.Context, src []byte, opts *Options) (T, error) {
	var out T
	n, err := CompileContext(ctx, src, opts)
	if err != nil {
		return out, err
	}
	return DecodeNormalized[T](n)
}

// DecodeSourceWith is DecodeSource under CompileOptions (edition,
// capabilities, overlay).
func DecodeSourceWith[T any](ctx context.Context, src []byte, co CompileOptions) (T, error) {
	var out T
	prog, err := CompileProgramWith(ctx, src, co)
	if err != nil {
		return out, err
	}
	return DecodeProgram[T](prog)
}
