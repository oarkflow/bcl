package bcl

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/oarkflow/convert"
)

type Options struct {
	Profile              string
	Env                  func(string) (string, bool)
	EnvFiles             []string
	Context              map[string]any
	Session              map[string]any
	AllowEnv             bool
	AllowTime            bool
	AllowHash            bool
	AllowEncoding        bool
	ResolveImports       bool
	ResolveModules       bool
	Interpolate          bool
	DisableInterpolation bool
	Partial              bool
	Strict               bool
	// SkipCompletions leaves Analysis.Completions empty. AnalyzeFile builds the
	// completion list eagerly by default; editors that only need it when the user
	// asks can skip it and call AnalysisCompletions on demand.
	SkipCompletions bool
	// SkipValidation skips the validation pass Compile otherwise runs and
	// surfaces on Normalized.Diagnostics. Use on hot paths where the same
	// document was already validated; strict mode then only enforces
	// compile-time errors.
	SkipValidation          bool
	Verbose                 bool
	LockfilePath            string
	BaseDir                 string
	Redact                  bool
	EvalFunctions           map[string]EvalFunction
	DecisionActions         map[string]DecisionActionHandler
	DecisionRankers         map[string]DecisionRankingScorer
	DecisionDatasetAdapters map[string]DecisionDatasetAdapter
	HTTPClient              *http.Client
	DecisionInputValidator  DecisionInputValidator
	Now                     func() time.Time
	// AllowedDatasetAdapters restricts which dataset adapters a document may use.
	// Empty allows any registered adapter; "inline" never needs permission.
	AllowedDatasetAdapters []string
	// AllowedHTTPHosts lists the hosts an http/https dataset may reach. A document
	// can name any URL it likes, so this list is required for network access:
	// with no entry, an http dataset is refused. Use "*" to allow any host.
	AllowedHTTPHosts []string
	// AllowedHTTPMethods restricts the methods an http dataset may use. Empty
	// allows any method.
	AllowedHTTPMethods []string
	// AllowedDatasetRoots lists directories a file dataset may read from. Empty
	// confines it to the directory of the document that declared it, so a document
	// cannot read arbitrary files through an absolute or "../" path. Use "*" to
	// allow any path.
	AllowedDatasetRoots []string
	// AllowedImportRoots lists directories import, module and env-file
	// paths may read from. Empty leaves resolution relative to BaseDir as
	// before; when set, every resolved source path must be inside one of
	// the roots (relative roots are resolved against BaseDir). Use "*" to
	// allow any path explicitly.
	AllowedImportRoots []string
	// ExternalTimeout bounds an outbound dataset request. Zero uses
	// DefaultExternalTimeout rather than waiting forever.
	ExternalTimeout time.Duration
}

func Compile(doc *Document, opts *Options) (*Normalized, error) {
	// Work on a copy: Compile must never mutate the caller's Options, so one
	// Options value can be shared by concurrent compilations. The copy lives
	// inside the compiler struct to avoid a separate allocation.
	c := &compiler{}
	if opts != nil {
		c.optsValue = *opts
		c.optsValue.EnvFiles = append([]string(nil), opts.EnvFiles...)
	}
	opts = &c.optsValue
	c.opts = opts
	if opts.Env == nil {
		opts.Env = os.LookupEnv
	}
	opts.Interpolate = !opts.DisableInterpolation
	if opts.BaseDir == "" && doc.File != "" && doc.File != "<input>" {
		opts.BaseDir = filepath.Dir(doc.File)
	}
	// A .env file is only discovered/read when env access is granted.
	if opts.AllowEnv && len(opts.EnvFiles) == 0 {
		candidate := ".env"
		if opts.BaseDir != "" {
			// Absolute so loadEnvFiles does not join BaseDir a second time.
			candidate = filepath.Join(opts.BaseDir, ".env")
			if abs, err := filepath.Abs(candidate); err == nil {
				candidate = abs
			}
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			opts.EnvFiles = append(opts.EnvFiles, candidate)
		}
	}
	topCap := len(doc.Items)
	c.callerStrict = opts.Strict
	c.outValue.Body = make(map[string]any, topCap)
	c.outValue.Blocks = make([]map[string]any, 0, topCap)
	c.out = &c.outValue
	c.evalOpts = EvalOptions{AllowEncoding: opts.AllowEncoding, AllowHash: opts.AllowHash, AllowTime: opts.AllowTime, Functions: opts.EvalFunctions, Now: opts.Now}
	c.scopes = c.scopeBuf[:0]
	c.litArena = c.litBuf[:0]
	c.constList = c.constBuf[:0]
	c.setList = c.setBuf[:0]
	c.typeList = c.typeBuf[:0]
	c.schemaList = c.schemaBuf[:0]
	c.edition = documentEdition(doc)
	if c.edition >= 2 {
		c.evalOpts.StrictFunctions = true
		c.evalOpts.StrictVariables = true
	}
	if opts.Strict {
		c.evalOpts.StrictVariables = true
	}
	c.loadEnvFiles(doc.Span, nil)
	items := doc.Items
	if opts.LockfilePath != "" {
		if lock, err := ReadLockfile(opts.LockfilePath); err == nil {
			c.lock = lock
		} else if opts.Strict {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: doc.Span})
		}
	}
	if opts.ResolveImports {
		items = c.resolveImports(items, opts.BaseDir, map[string]bool{})
	}
	if opts.ResolveModules {
		items = c.resolveModules(items, opts.BaseDir, map[string]bool{})
	}
	c.indexBlocksScoped(items)
	c.loadEnvFiles(doc.Span, envFileDecls(items))
	// Base scope carries top-level fn declarations through collect/emit so
	// constants and collect-phase blocks can call them; emit pushes its own
	// scope for sequential top-level lets.
	c.pushScope(items)
	defer c.popScope()
	c.collect(items)
	c.evaluateConstants()
	c.emit(items, c.out.Body)
	if opts.Profile == "" {
		if p, ok := c.out.Body["active_profile"].(string); ok {
			opts.Profile = p
		}
	}
	c.applyProfile()
	c.applyOverrides()
	if opts.Redact {
		redactNormalized(c.out)
	}
	// Surface validation diagnostics from Compile. In strict mode (option or
	// document `bcl { strict true }`) error-severity diagnostics fail the
	// compilation; otherwise they are reported on the result.
	validationDoc := doc
	if opts.ResolveImports || opts.ResolveModules {
		validationDoc = &Document{File: doc.File, Items: items, Span: doc.Span}
	}
	var validationDiags []Diagnostic
	if !opts.SkipValidation {
		validationDiags = Validate(validationDoc, opts)
		validationDiags = c.dropResolvedDiagnostics(validationDiags)
	}
	var compilerDiags ErrorList
	if len(c.errs) > 0 {
		compilerDiags = append(ErrorList(nil), c.errs...)
	}
	if len(c.errs) > 0 || len(validationDiags) > 0 {
		c.errs = ErrorList(dedupeDiagnostics(append(c.errs, validationDiags...)))
	}
	if len(c.errs) > 0 {
		c.errs = ErrorList(applyDiagnosticCodes(c.errs))
		c.out.Diagnostics = append(c.out.Diagnostics, c.errs...)
		if opts.Strict {
			for _, d := range c.errs {
				if d.Severity == "error" {
					return c.out, c.errs
				}
			}
		}
		// Compile-time errors (capability, import, literal, cycle, profile,
		// duplicate let/fn, unknown function in edition 2) fail even when
		// not strict; pure validation findings do not. Origin is tracked
		// explicitly because the validator may report the same problem.
		for _, d := range compilerDiags {
			// Duplicate labelled blocks remain a validation finding in
			// non-strict mode (decision builders report their own
			// duplicate-rule diagnostic); other compiler errors fail.
			if d.Severity == "error" && !strings.HasPrefix(d.Message, "duplicate block ") {
				return c.out, c.errs
			}
		}
	}
	return c.out, nil
}

func dedupeDiagnostics(diags []Diagnostic) []Diagnostic {
	seen := map[string]bool{}
	out := diags[:0]
	for _, d := range diags {
		key := d.Severity + "\x00" + d.Code + "\x00" + d.Message + "\x00" + d.Span.File +
			"\x00" + strconv.Itoa(d.Span.Start.Line) + ":" + strconv.Itoa(d.Span.Start.Column)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, d)
	}
	return out
}

// dropResolvedDiagnostics removes validator findings the compiler already
// resolved or reported itself: operator continuations that merged into
// the preceding assignment, and duplicate same-span expression errors
// where the compiler's diagnostic (code + position) already covers it.
func (c *compiler) dropResolvedDiagnostics(diags []Diagnostic) []Diagnostic {
	if len(diags) == 0 {
		return diags
	}
	out := diags[:0]
	for _, d := range diags {
		// Command statements (include/map/field) are intentionally
		// preserved as $expr markers for the host phase; the validator's
		// generic dropped-statement finding does not apply to them.
		if strings.Contains(d.Message, "would be silently dropped") {
			if i := strings.Index(d.Message, "\""); i >= 0 {
				raw := strings.TrimSuffix(d.Message[i+1:], "\"")
				if isCommandStatement(leadingIdentifier(raw)) && !commandBlockMisparse(raw) {
					continue
				}
				if isCompoundAssignStmt(raw) {
					continue
				}
			}
			for _, sp := range c.hostStmtSpans {
				if sp.Start == d.Span.Start {
					goto nextDiag
				}
			}
			covered := false
			for _, sp := range c.evaluatedExprSpans {
				if sp.Start == d.Span.Start {
					covered = true
					break
				}
			}
			// The compiler already reported this span with code+position.
			for _, cd := range c.errs {
				if cd.Span.Start == d.Span.Start && cd.Severity == "error" {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
		}
		if strings.Contains(d.Message, "where a field name was expected") {
			resolved := false
			for _, sp := range c.mergedOperatorSpans {
				if sp.Start == d.Span.Start {
					resolved = true
					break
				}
			}
			if resolved {
				continue
			}
		}
		out = append(out, d)
	nextDiag:
	}
	return out
}

func isValidationDiagnostic(d Diagnostic, validationDiags []Diagnostic) bool {
	for _, v := range validationDiags {
		if v.Message == d.Message && v.Span == d.Span {
			return true
		}
	}
	return false
}

type compiler struct {
	opts         *Options
	optsValue    Options
	callerStrict bool
	out          *Normalized
	outValue     Normalized
	// Legacy declaration maps, populated by decision/test builders that
	// construct a compiler directly. Compile itself stores declarations in
	// the slice lists below (embedded buffers, no map allocation for the
	// common few-declaration document); accessors consult both.
	consts       map[string]Value
	sets         map[string][]Value
	types        map[string]string
	schemaDecls  map[string]*SchemaDecl
	blockIndex   map[string]*Block
	constList    []constEntry
	setList      []setEntry
	typeList     []typeEntry
	schemaList   []schemaEntry
	constBuf     [4]constEntry
	setBuf       [2]setEntry
	typeBuf      [4]typeEntry
	schemaBuf    [2]schemaEntry
	blocksByKey  map[blockKey]*Block
	constOneName string
	constOne     constResolution
	constOneUsed bool
	spreadStack  map[string]bool
	lock         *Lockfile
	result       *CompileResult
	errs         ErrorList
	evalOpts     EvalOptions
	configWrap   map[string]any
	vars         map[string]any
	// Constant resolution is order-independent and cycle-safe.
	constState map[string]constResolution
	litArena   []Literal
	litBuf     [4]Literal
	scopeBuf   [8]compileScope
	// scopes is the let/fn scope stack, innermost last. Lets bind
	// sequentially within a scope; fns are hoisted within theirs.
	scopes  []compileScope
	fnDepth int
	edition int
	// mergedOperatorSpans records operator-continuation assignments the
	// compiler successfully merged into the preceding assignment, so the
	// AST-level validator's truncated-expression diagnostic for the same
	// span can be dropped: it was resolved, not truncated.
	mergedOperatorSpans []Span
	// evaluatedExprSpans records bare expression statements the compiler
	// evaluated into Normalized output, so the validator's dropped-
	// statement finding for the same span can be dropped.
	evaluatedExprSpans []Span
	// hostStmtDepth > 0 inside when/then blocks, where bare condition and
	// compound-assignment statements are host-phase $expr by design.
	hostStmtDepth int
	hostStmtSpans []Span
}

type constEntry struct {
	name string
	val  Value
}

type setEntry struct {
	name string
	vals []Value
}

type typeEntry struct {
	name string
	typ  string
}

type schemaEntry struct {
	name string
	decl *SchemaDecl
}

type blockKey struct{ typ, id string }

func (c *compiler) lookupConst(name string) (Value, bool) {
	for _, e := range c.constList {
		if e.name == name {
			return e.val, true
		}
	}
	v, ok := c.consts[name]
	return v, ok
}

func (c *compiler) lookupSet(name string) []Value {
	for _, e := range c.setList {
		if e.name == name {
			return e.vals
		}
	}
	return c.sets[name]
}

func (c *compiler) lookupSchema(name string) *SchemaDecl {
	for _, e := range c.schemaList {
		if e.name == name {
			return e.decl
		}
	}
	return c.schemaDecls[name]
}

func (c *compiler) lookupType(name string) (string, bool) {
	for _, e := range c.typeList {
		if e.name == name {
			return e.typ, true
		}
	}
	v, ok := c.types[name]
	return v, ok
}

// declMaps materializes schema/alias maps for type checking; only used on
// fn-declaration paths, never on the plain compile hot path.
func (c *compiler) declMaps() (map[string]*SchemaDecl, map[string]string) {
	if len(c.schemaList) == 0 && len(c.typeList) == 0 {
		return c.schemaDecls, c.types
	}
	schemas := make(map[string]*SchemaDecl, len(c.schemaList)+len(c.schemaDecls))
	for name, decl := range c.schemaDecls {
		schemas[name] = decl
	}
	for _, e := range c.schemaList {
		schemas[e.name] = e.decl
	}
	types := make(map[string]string, len(c.typeList)+len(c.types))
	for name, typ := range c.types {
		types[name] = typ
	}
	for _, e := range c.typeList {
		types[e.name] = e.typ
	}
	return schemas, types
}

func (c *compiler) lookupBlock(target string) *Block {
	if b := c.blockIndex[target]; b != nil {
		return b
	}
	if typ, id, ok := strings.Cut(target, "."); ok {
		if b := c.blocksByKey[blockKey{typ, id}]; b != nil {
			return b
		}
	}
	for key, b := range c.blocksByKey {
		if key.typ+"."+key.id == target {
			return b
		}
	}
	return nil
}

func (c *compiler) typeKnown(typ string) bool {
	schemas, types := c.declMaps()
	return typeExprKnown(typ, schemas, types)
}

func (c *compiler) resolveAliasType(s string) string {
	var seen map[string]bool
	for !seen[s] {
		v, ok := c.lookupType(s)
		if !ok {
			return s
		}
		if seen == nil {
			seen = map[string]bool{}
		}
		seen[s] = true
		s = v
	}
	return s
}

type constResolution struct {
	value    any
	visiting bool
	cycleHit bool
	done     bool
}

type compileScope struct {
	lets       map[string]any
	futureLets map[string]bool
	fns        map[string]*FnDecl
}

// maxFnCallDepth bounds user-function recursion (direct or mutual).
const maxFnCallDepth = 64

// indexBlocksScoped indexes labelled blocks for spread lookup and reports
// duplicates only within the same parent scope: action "notify" defined
// under two different decisions is two scoped declarations, not a duplicate.
func (c *compiler) indexBlocksScoped(nodes []Node) {
	// Duplicate detection within one node list; small lists use a stack
	// array, larger ones spill to a map.
	type seenEntry struct {
		key  blockKey
		span Span
	}
	var seenBuf [8]seenEntry
	seenList := seenBuf[:0]
	var seenMap map[blockKey]Span
	for _, n := range nodes {
		switch x := n.(type) {
		case *Block:
			if x.ID != "" {
				key := blockKey{x.Type, x.ID}
				if c.blocksByKey[key] == nil && c.blockIndex[x.Type+"."+x.ID] == nil {
					if c.blocksByKey == nil {
						c.blocksByKey = map[blockKey]*Block{}
					}
					c.blocksByKey[key] = x
				}
				var prev Span
				dup := false
				if seenMap != nil {
					prev, dup = seenMap[key]
				} else {
					for _, e := range seenList {
						if e.key == key {
							prev, dup = e.span, true
						}
					}
				}
				if dup && shouldCheckBlockDuplicate(x.Type) && !sameDeclarationSpan(prev, x.Span) {
					c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate block %s.%s", x.Type, x.ID), Span: x.Span})
				}
				if seenMap != nil {
					seenMap[key] = x.Span
				} else if len(seenList) < len(seenBuf) {
					replaced := false
					for i := range seenList {
						if seenList[i].key == key {
							seenList[i].span = x.Span
							replaced = true
						}
					}
					if !replaced {
						seenList = append(seenList, seenEntry{key, x.Span})
					}
				} else {
					seenMap = make(map[blockKey]Span, len(seenList)+1)
					for _, e := range seenList {
						seenMap[e.key] = e.span
					}
					seenMap[key] = x.Span
				}
			}
			c.indexBlocksScoped(x.Body)
		case *Assignment:
			if o, ok := x.Value.(*Object); ok {
				c.indexBlocksScoped(o.Fields)
			}
		case *Spread:
			c.indexBlocksScoped(x.Body)
		}
	}
}

// sameDeclarationSpan reports whether two blocks are the same declaration
// reached through multiple import paths.
func sameDeclarationSpan(a, b Span) bool {
	return a.File == b.File && a.Start.Line == b.Start.Line && a.Start.Column == b.Start.Column
}

func (c *compiler) loadEnvFiles(sp Span, declared []string) {
	if !c.opts.AllowEnv {
		// Never read .env/env_file without the env capability. A document
		// that declares env_file is told why it was ignored.
		if len(declared) > 0 {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCapabilityRequired, Message: "env_file requires AllowEnv capability", Span: sp})
		}
		return
	}
	files := append([]string(nil), c.opts.EnvFiles...)
	files = append(files, declared...)
	if len(files) == 0 {
		return
	}
	paths := make([]string, 0, len(files))
	for _, path := range files {
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) && c.opts.BaseDir != "" {
			path = filepath.Join(c.opts.BaseDir, path)
		}
		if diag := c.checkSourcePath(path, sp, "env file"); diag != nil {
			c.errs = append(c.errs, *diag)
			continue
		}
		paths = append(paths, path)
	}
	values, err := LoadEnvFiles(paths...)
	if err != nil {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: sp})
		return
	}
	parent := c.opts.Env
	c.opts.Env = func(key string) (string, bool) {
		if v, ok := parent(key); ok {
			return v, true
		}
		v, ok := values[key]
		return v, ok
	}
}

func envFileDecls(nodes []Node) []string {
	var files []string
	envFileDeclsInto(nodes, &files)
	return files
}

func envFileDeclsInto(nodes []Node, files *[]string) {
	for _, n := range nodes {
		switch x := n.(type) {
		case *Assignment:
			switch x.Name {
			case "env_file":
				if s, ok := literalEnvPath(x.Value); ok {
					*files = append(*files, s)
				}
			case "env_files":
				if list, ok := x.Value.(*List); ok {
					for _, item := range list.Items {
						if s, ok := literalEnvPath(item); ok {
							*files = append(*files, s)
						}
					}
				}
			}
			if o, ok := x.Value.(*Object); ok {
				envFileDeclsInto(o.Fields, files)
			}
		case *Block:
			envFileDeclsInto(x.Body, files)
		}
	}
}

func literalEnvPath(v Value) (string, bool) {
	if lit, ok := v.(*Literal); ok {
		if s, ok := lit.Data.(string); ok {
			return s, true
		}
	}
	return "", false
}

// checkSourcePath enforces AllowedImportRoots when the caller set it.
func (c *compiler) checkSourcePath(path string, sp Span, what string) *Diagnostic {
	roots := c.opts.AllowedImportRoots
	if len(roots) == 0 {
		return nil
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}
	for _, root := range roots {
		if root == "*" {
			return nil
		}
		if !filepath.IsAbs(root) && c.opts.BaseDir != "" {
			root = filepath.Join(c.opts.BaseDir, root)
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
			absRoot = resolved
		}
		if absPath == absRoot || strings.HasPrefix(absPath, absRoot+string(filepath.Separator)) {
			return nil
		}
	}
	return &Diagnostic{Severity: "error", Code: CodePolicyRefused, Message: fmt.Sprintf("%s %q is outside the allowed import roots", what, path), Span: sp}
}

func (c *compiler) resolveImports(nodes []Node, baseDir string, seen map[string]bool) []Node {
	var out []Node
	for _, n := range nodes {
		imp, ok := n.(*ImportDecl)
		if !ok {
			out = append(out, n)
			continue
		}
		c.out.Imports = append(c.out.Imports, map[string]string{"path": imp.Path, "alias": imp.Alias})
		if err := c.checkLock(imp.Path, baseDir, imp.Span); err != nil {
			c.errs = append(c.errs, *err)
			if c.opts.Strict {
				continue
			}
		}
		matches, err := resolveSourceFiles(imp.Path, baseDir)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: imp.Span})
			continue
		}
		var imported []Node
		for _, path := range matches {
			if diag := c.checkSourcePath(path, imp.Span, "import"); diag != nil {
				c.errs = append(c.errs, *diag)
				continue
			}
			if seen[path] {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCyclicReference, Message: fmt.Sprintf("cyclic import %q", path), Span: imp.Span})
				continue
			}
			seen[path] = true
			doc, err := ParsePath(path)
			if err != nil {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: imp.Span})
				continue
			}
			imported = append(imported, c.resolveImports(doc.Items, filepath.Dir(path), seen)...)
			delete(seen, path)
		}
		if imp.Alias != "" {
			out = append(out, &Block{Type: "namespace", ID: imp.Alias, Body: imported, Span: imp.Span})
		} else {
			out = append(out, imported...)
		}
	}
	return out
}

func (c *compiler) resolveModules(nodes []Node, baseDir string, seen map[string]bool) []Node {
	var out []Node
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok || b.Type != "module" {
			out = append(out, n)
			continue
		}
		src := blockString(b, "source")
		inputs := blockObject(b, "inputs", c)
		mod := map[string]any{"id": b.ID, "source": src, "inputs": inputs}
		c.out.Modules = append(c.out.Modules, mod)
		if err := c.checkLock(src, baseDir, b.Span); err != nil {
			c.errs = append(c.errs, *err)
			if c.opts.Strict {
				out = append(out, n)
				continue
			}
		}
		if src == "" || isRemoteSource(src) {
			out = append(out, n)
			continue
		}
		matches, err := resolveModuleFiles(src, baseDir)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: b.Span})
			continue
		}
		var imported []Node
		var moduleParams []*ParamDecl
		for _, path := range matches {
			if diag := c.checkSourcePath(path, b.Span, "module"); diag != nil {
				c.errs = append(c.errs, *diag)
				continue
			}
			if seen[path] {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCyclicReference, Message: fmt.Sprintf("cyclic module %q", path), Span: b.Span})
				continue
			}
			seen[path] = true
			doc, err := ParsePath(path)
			if err != nil {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: b.Span})
				continue
			}
			moduleParams = append(moduleParams, collectParamDecls(doc.Items)...)
			imported = append(imported, c.resolveImports(doc.Items, filepath.Dir(path), seen)...)
			delete(seen, path)
		}
		c.validateModuleInputs(b, moduleParams, inputs)
		out = append(out, &Block{Type: "namespace", ID: b.ID, Body: imported, Span: b.Span})
	}
	return out
}

func collectParamDecls(nodes []Node) []*ParamDecl {
	var out []*ParamDecl
	for _, n := range nodes {
		if p, ok := n.(*ParamDecl); ok {
			out = append(out, p)
		}
	}
	return out
}

func (c *compiler) validateModuleInputs(module *Block, params []*ParamDecl, inputs map[string]any) {
	if len(params) == 0 {
		return
	}
	known := map[string]*ParamDecl{}
	for _, p := range params {
		known[p.Name] = p
		if !typeExprKnown(p.Type, nil, nil) {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownType, Message: fmt.Sprintf("unknown type %q in parameter %q", typeBaseName(p.Type), p.Name), Span: p.Span})
		}
		if p.Required {
			if inputs == nil {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("module %q missing required input %q", module.ID, p.Name), Span: module.Span})
				continue
			}
			if _, ok := inputs[p.Name]; !ok {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("module %q missing required input %q", module.ID, p.Name), Span: module.Span})
			}
		}
	}
	for name, value := range inputs {
		p := known[name]
		if p == nil {
			c.errs = append(c.errs, Diagnostic{Severity: "warning", Message: fmt.Sprintf("module %q input %q is not declared by module params", module.ID, name), Span: module.Span})
			continue
		}
		if !valueMatchesParamType(value, p.Type) {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("module %q input %q must be %s", module.ID, name, p.Type), Span: module.Span})
		}
	}
}

func valueMatchesParamType(v any, typ string) bool {
	if typ == "" || typ == "any" {
		return true
	}
	ctx := &schemaValidationContext{schemas: map[string]any{}}
	return ctx.typeRefMatches(typ, v)
}

func (c *compiler) checkLock(source, baseDir string, sp Span) *Diagnostic {
	if source == "" || c.lock == nil {
		if isRemoteSource(source) || c.opts.Strict && c.opts.LockfilePath != "" {
			return &Diagnostic{Severity: "error", Message: fmt.Sprintf("missing lock entry for %q", source), Span: sp}
		}
		return nil
	}
	for _, entry := range lockEntriesForSource(source, baseDir) {
		locked := c.lock.Find(entry.Source)
		if locked == nil {
			locked = c.lock.Find(entry.Resolved)
		}
		if locked == nil {
			return &Diagnostic{Severity: "error", Message: fmt.Sprintf("missing lock entry for %q", entry.Source), Span: sp}
		}
		lockedCopy := *locked
		if lockedCopy.Kind == "local" && lockedCopy.Resolved != "" && !filepath.IsAbs(lockedCopy.Resolved) {
			lockedCopy.Resolved = filepath.Join(baseDir, lockedCopy.Resolved)
		}
		if err := VerifyLockEntry(lockedCopy); err != nil {
			return &Diagnostic{Severity: "error", Message: err.Error(), Span: sp}
		}
	}
	return nil
}

func (c *compiler) collect(nodes []Node) {
	for _, n := range nodes {
		switch x := n.(type) {
		case *ConstDecl:
			if _, exists := c.lookupConst(x.Name); !exists {
				c.constList = append(c.constList, constEntry{x.Name, x.Value})
			}
		case *ImportDecl:
			if !c.opts.ResolveImports {
				c.out.Imports = append(c.out.Imports, map[string]string{"path": x.Path, "alias": x.Alias})
			}
		case *ParamDecl:
			if c.out.Params == nil {
				c.out.Params = map[string]any{}
			}
			c.out.Params[x.Name] = paramToMap(x, c)
		case *SchemaDecl:
			replaced := false
			for i := range c.schemaList {
				if c.schemaList[i].name == x.Name {
					c.schemaList[i].decl = x
					replaced = true
				}
			}
			if !replaced {
				c.schemaList = append(c.schemaList, schemaEntry{x.Name, x})
			}
			if c.out.Schemas == nil {
				c.out.Schemas = map[string]any{}
			}
			c.out.Schemas[x.Name] = schemaToMap(x, c)
		case *TypeDecl:
			replaced := false
			for i := range c.typeList {
				if c.typeList[i].name == x.Name {
					c.typeList[i].typ = x.Type
					replaced = true
				}
			}
			if !replaced {
				c.typeList = append(c.typeList, typeEntry{x.Name, x.Type})
			}
			if c.out.Types == nil {
				c.out.Types = map[string]string{}
			}
			c.out.Types[x.Name] = x.Type
		case *FnDecl:
			if c.out.Functions == nil {
				c.out.Functions = map[string]any{}
			}
			params := make([]any, 0, len(x.Params))
			for _, param := range x.Params {
				entry := map[string]any{"name": param.Name}
				if param.Type != "" {
					entry["type"] = param.Type
				}
				params = append(params, entry)
			}
			meta := map[string]any{"params": params, "body": x.Body}
			if x.ReturnType != "" {
				meta["return_type"] = x.ReturnType
			}
			c.out.Functions[x.Name] = meta
		case *LetDecl:
			if o, ok := x.Value.(*Object); ok {
				c.collect(o.Fields)
			}
		case *Block:
			if x.Type == "namespace" && x.ID != "" {
				ns := &compiler{opts: c.opts, out: &Normalized{Body: map[string]any{}}, consts: c.consts, sets: c.sets, types: c.types, schemaDecls: c.schemaDecls, blockIndex: c.blockIndex, blocksByKey: c.blocksByKey, constList: c.constList, setList: c.setList, typeList: c.typeList, schemaList: c.schemaList, lock: c.lock, evalOpts: c.evalOpts, constState: c.constState, constOneName: c.constOneName, constOne: c.constOne, constOneUsed: c.constOneUsed, scopes: append([]compileScope(nil), c.scopes...), edition: c.edition}
				ns.collect(x.Body)
				// Declarations collected inside a namespace were visible to
				// the parent through the shared maps; preserve that.
				c.constList, c.setList, c.typeList, c.schemaList = ns.constList, ns.setList, ns.typeList, ns.schemaList
				ns.evaluateConstants()
				c.constState, c.constOneName, c.constOne, c.constOneUsed = ns.constState, ns.constOneName, ns.constOne, ns.constOneUsed
				nsBody := map[string]any{}
				ns.emit(x.Body, nsBody)
				c.errs = append(c.errs, ns.errs...)
				if c.out.Namespaces == nil {
					c.out.Namespaces = map[string]any{}
				}
				c.out.Namespaces[x.ID] = map[string]any{"body": nsBody, "blocks": ns.out.Blocks, "constants": ns.out.Constants, "params": ns.out.Params, "predicates": ns.out.Predicates, "sets": ns.out.Sets, "types": ns.out.Types, "schemas": ns.out.Schemas}
				continue
			}
			if x.Type == "predicate" && x.ID != "" {
				if c.out.Predicates == nil {
					c.out.Predicates = map[string]any{}
				}
				if cond, ok := buildCondition("all", x.Body, x.Span).(*Condition); ok {
					c.out.Predicates[x.ID] = c.conditionToInterface(cond)
				} else {
					c.out.Predicates[x.ID] = c.block(x)["body"]
				}
			}
			if x.Type == "test" && x.ID != "" {
				c.out.Tests = append(c.out.Tests, c.block(x))
			}
			if x.Type == "set" && x.ID != "" {
				vals := make([]Value, 0, len(x.Body))
				for _, item := range x.Body {
					if a, ok := item.(*Assignment); ok && a.Value != nil {
						if ref, ok := a.Value.(*Reference); ok && ref.Path == "" {
							c.litArena = append(c.litArena, Literal{Type: "identifier", Data: boxedString(a.Name), Span: a.Span})
							vals = append(vals, &c.litArena[len(c.litArena)-1])
						} else {
							vals = append(vals, a.Value)
						}
					}
				}
				replaced := false
				for i := range c.setList {
					if c.setList[i].name == x.ID {
						c.setList[i].vals = vals
						replaced = true
					}
				}
				if !replaced {
					c.setList = append(c.setList, setEntry{x.ID, vals})
				}
				if c.out.Sets == nil {
					c.out.Sets = map[string][]any{}
				}
				out := make([]any, len(vals))
				for i, v := range vals {
					out[i] = c.value(v)
				}
				c.out.Sets[x.ID] = out
			}
			if x.Type == "bcl" {
				for _, item := range x.Body {
					if a, ok := item.(*Assignment); ok {
						if a.Name == "version" {
							if s, ok := c.value(a.Value).(string); ok {
								c.out.Version = s
							}
						}
						if a.Name == "strict" {
							if strict, ok := c.value(a.Value).(bool); ok && strict {
								c.opts.Strict = true
							}
						}
					}
				}
			}
			c.collect(x.Body)
		case *Assignment:
			if o, ok := x.Value.(*Object); ok {
				c.collect(o.Fields)
			}
		}
	}
}

// emit writes top-level nodes into the normalized document. Block
// placement semantics (docs/language.md: a block is `type { ... }` or
// `type "id" { ... }`): an unnamed singleton config object lands in Body
// under its type name (`server { ... }` -> Body["server"]); named/
// labelled blocks (`errors main { ... }`) and block-shaped unnamed
// constructs the parser produces as Block nodes (errors, session,
// context, all/any/not/none, ...) are collection entries in Blocks with
// type (+ id when labelled). The parser decides Block vs assignment-
// object; the compiler preserves that distinction exactly.
func (c *compiler) emit(nodes []Node, body map[string]any) {
	c.pushScope(nodes)
	defer c.popScope()
	var prev prevAssign
	for _, n := range nodes {
		switch x := n.(type) {
		case *LetDecl:
			c.bindLet(x)
			prev.ok = false
		case *FnDecl:
			// Hoisted by pushScope; not emitted into the body.
		case *Assignment:
			if x.Name == "env_file" || x.Name == "env_files" {
				continue
			}
			c.applyAssignment(body, x, &prev)
		case *Block:
			prev.ok = false
			switch x.Type {
			case "set", "bcl", "schema", "predicate", "test":
				continue
			case "namespace":
				continue
			default:
				c.out.Blocks = append(c.out.Blocks, c.block(x))
			}
		case *Spread:
			prev.ok = false
			if merged := c.spreadBody("", x); merged != nil {
				mergeMap(body, merged)
			}
		}
	}
}

func paramToMap(p *ParamDecl, c *compiler) map[string]any {
	out := map[string]any{"type": p.Type}
	if p.Required {
		out["required"] = true
	}
	if p.Default != nil {
		out["default"] = c.value(p.Default)
	}
	if p.Description != "" {
		out["description"] = p.Description
	}
	return out
}

// applyMergeAnnotations turns @merge(strategy) on a field into the overlay
// merge map entry the overlay engine already understands.
func applyMergeAnnotations(body map[string]any, name string, annotations []string) {
	for _, ann := range annotations {
		if strings.HasPrefix(ann, "merge(") && strings.HasSuffix(ann, ")") {
			strategy := strings.TrimSpace(ann[len("merge(") : len(ann)-1])
			merge, _ := body["_merge"].(map[string]any)
			if merge == nil {
				merge = map[string]any{}
				body["_merge"] = merge
			}
			merge[name] = strategy
		}
	}
}

func (c *compiler) block(b *Block) map[string]any {
	out := make(map[string]any, 3)
	out["type"] = boxedString(b.Type)
	if b.ID != "" {
		out["id"] = boxedString(b.ID)
	}
	body := make(map[string]any, len(b.Body))
	c.pushScope(b.Body)
	defer c.popScope()
	if b.Type == "when" || b.Type == "then" {
		c.hostStmtDepth++
		defer func() { c.hostStmtDepth-- }()
	}
	var prev prevAssign
	for _, n := range b.Body {
		switch x := n.(type) {
		case *LetDecl:
			c.bindLet(x)
			prev.ok = false
		case *FnDecl:
		case *Assignment:
			c.applyAssignment(body, x, &prev)
			applyMergeAnnotations(body, x.Name, x.Annotations)
		case *Block:
			prev.ok = false
			key := c.blockCollectionKey(b.Type, x.Type)
			applyMergeAnnotations(body, x.Type, x.Annotations)
			body[key] = appendBlock(body[key], c.block(x))
		case *Spread:
			if merged := c.spreadBody(b.Type, x); merged != nil {
				mergeMap(body, merged)
			}
		}
	}
	out["body"] = body
	c.applySchemaDefaults(b.Type, body)
	return out
}

func (c *compiler) blockCollectionKey(parentType, childType string) string {
	if parentType == "" || childType == "" {
		return childType
	}
	s := c.lookupSchema(parentType)
	if s == nil {
		return childType
	}
	for _, f := range s.Fields {
		ft := resolveBuiltinAlias(c.resolveAliasType(f.Type))
		if !strings.HasPrefix(ft, "list") && !strings.HasPrefix(ft, "array") {
			continue
		}
		if sameCollectionName(f.Name, childType) {
			return f.Name
		}
	}
	return childType
}

func (c *compiler) applySchemaDefaults(blockType string, body map[string]any) {
	s := c.lookupSchema(blockType)
	if s == nil {
		return
	}
	for _, f := range s.Fields {
		if _, ok := body[f.Name]; !ok && f.Default != nil {
			body[f.Name] = c.value(f.Default)
		}
	}
}

func (c *compiler) spreadBody(currentType string, s *Spread) map[string]any {
	target := s.Target
	if target == "" {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Message: "missing spread target", Span: s.Span})
		return nil
	}
	if !strings.Contains(target, ".") && currentType != "" {
		target = currentType + "." + target
	}
	if c.spreadStack[target] {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCyclicReference, Message: fmt.Sprintf("cyclic spread %q", target), Span: s.Span})
		return nil
	}
	base := c.lookupBlock(target)
	if base == nil {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("unknown spread target %q", s.Target), Span: s.Span})
		return nil
	}
	if c.spreadStack == nil {
		c.spreadStack = map[string]bool{}
	}
	c.spreadStack[target] = true
	compiled := c.block(base)
	delete(c.spreadStack, target)
	body, _ := compiled["body"].(map[string]any)
	merged, _ := cloneAny(body).(map[string]any)
	if merged == nil {
		merged = map[string]any{}
	}
	if len(s.Body) > 0 {
		overrides := c.nodesToBody(s.Body, currentType)
		mergeMap(merged, overrides)
	}
	return merged
}

func (c *compiler) nodesToBody(nodes []Node, currentType string) map[string]any {
	body := make(map[string]any, len(nodes))
	c.pushScope(nodes)
	defer c.popScope()
	var prev prevAssign
	for _, n := range nodes {
		switch x := n.(type) {
		case *LetDecl:
			c.bindLet(x)
			prev.ok = false
		case *FnDecl:
		case *Assignment:
			c.applyAssignment(body, x, &prev)
		case *Block:
			prev.ok = false
			key := c.blockCollectionKey(currentType, x.Type)
			body[key] = appendBlock(body[key], c.block(x))
		case *Spread:
			if merged := c.spreadBody(currentType, x); merged != nil {
				mergeMap(body, merged)
			}
		}
	}
	return body
}

// evaluateConstants resolves every declared constant once, in sorted order,
// after all declarations are collected — so forward references work and the
// result does not depend on declaration order.
func (c *compiler) evaluateConstants() {
	total := len(c.constList) + len(c.consts)
	if total == 0 {
		return
	}
	if c.out.Constants == nil {
		c.out.Constants = make(map[string]any, total)
	}
	if total == 1 {
		for _, e := range c.constList {
			c.out.Constants[e.name] = c.resolveConst(e.name, valueSpan(e.val))
		}
		for name, decl := range c.consts {
			c.out.Constants[name] = c.resolveConst(name, valueSpan(decl))
		}
		return
	}
	names := make([]string, 0, total)
	for _, e := range c.constList {
		names = append(names, e.name)
	}
	for name := range c.consts {
		if _, dup := c.lookupConstList(name); !dup {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		decl, _ := c.lookupConst(name)
		c.out.Constants[name] = c.resolveConst(name, valueSpan(decl))
	}
}

func (c *compiler) lookupConstList(name string) (Value, bool) {
	for _, e := range c.constList {
		if e.name == name {
			return e.val, true
		}
	}
	return nil, false
}

func valueSpan(v Value) Span {
	if v == nil {
		return Span{}
	}
	return v.GetSpan()
}

// resolveConst evaluates a constant with memoization and cycle detection.
// A cycle is a diagnostic, never unbounded recursion.
func (c *compiler) resolveConst(name string, span Span) any {
	// The first constant resolved lives in embedded fields; further
	// constants spill to the map.
	useOne := !c.constOneUsed || c.constOneName == name
	var st constResolution
	if useOne {
		if c.constOneUsed && c.constOne.done {
			return c.constOne.value
		}
		st = c.constOne
	} else {
		st = c.constState[name]
		if st.done {
			return st.value
		}
	}
	decl, ok := c.lookupConst(name)
	if !ok {
		return map[string]any{"$ref": boxedString(name)}
	}
	store := func(st constResolution) {
		if useOne {
			c.constOneUsed = true
			c.constOneName = name
			c.constOne = st
		} else {
			if c.constState == nil {
				c.constState = map[string]constResolution{}
			}
			c.constState[name] = st
		}
	}
	if st.visiting {
		if !st.cycleHit {
			st.cycleHit = true
			store(st)
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCyclicReference, Message: fmt.Sprintf("cyclic constant reference involving %q", name), Span: span})
		}
		return nil
	}
	st.visiting = true
	store(st)
	v := c.value(decl)
	if useOne {
		st = c.constOne
	} else {
		st = c.constState[name]
	}
	st.visiting = false
	st.value = v
	st.done = true
	store(st)
	return v
}

func (c *compiler) value(v Value) any {
	return c.valueWithRedact(v, false)
}

func (c *compiler) assignmentValue(a *Assignment) any {
	if a.Name == "$expr" {
		if expr, ok := a.Value.(*Expr); ok {
			return c.exprStatementValue(expr)
		}
	}
	return c.valueWithRedact(a.Value, a.Sensitive)
}

// exprStatementValue handles a bare statement the parser captured as an
// $expr assignment. Command statements (include/map/field) are a host-phase
// feature and keep their marker. Anything else must be a legitimate
// expression: it is evaluated and replaced by its result. An expression
// that does not evaluate (garbage, unknown variable/function, a nested
// block mis-captured as text) is an error in strict mode and a warning
// otherwise — never a silent $expr leak into Normalized output.
func (c *compiler) exprStatementValue(expr *Expr) any {
	raw := strings.TrimSpace(expr.Raw)
	if isCommandStatement(leadingIdentifier(raw)) && !commandBlockMisparse(raw) {
		return map[string]any{"$expr": boxedString(expr.Raw)}
	}
	if c.hostStmtDepth > 0 || isCompoundAssignStmt(raw) {
		c.hostStmtSpans = append(c.hostStmtSpans, expr.Span)
		return map[string]any{"$expr": boxedString(expr.Raw)}
	}
	c.evalOpts.Variables = c.evalVars()
	c.evalOpts.Functions = c.mergedFunctions()
	v, err := EvalExpr(raw, &c.evalOpts)
	if err == nil {
		c.evaluatedExprSpans = append(c.evaluatedExprSpans, expr.Span)
		return v
	}
	severity := "warning"
	if c.opts.Strict || c.edition >= 2 {
		severity = "error"
	}
	c.errs = append(c.errs, Diagnostic{
		Severity: severity,
		Code:     CodeInvalidExpression,
		Message:  fmt.Sprintf("invalid expression statement %q: %v", raw, err),
		Span:     expr.Span,
	})
	return map[string]any{"$expr": boxedString(expr.Raw)}
}

// isCompoundAssignStmt reports whether raw is a compound assignment
// statement (`score += x * 2`), a host-phase decision effect.
func isCompoundAssignStmt(raw string) bool {
	i := 0
	for i < len(raw) && (raw[i] == '_' || raw[i] == '.' ||
		raw[i] >= 'a' && raw[i] <= 'z' || raw[i] >= 'A' && raw[i] <= 'Z' ||
		raw[i] >= '0' && raw[i] <= '9') {
		i++
	}
	if i == 0 {
		return false
	}
	rest := strings.TrimSpace(raw[i:])
	for _, op := range []string{"+=", "-=", "*=", "/=", "%="} {
		if strings.HasPrefix(rest, op) && strings.TrimSpace(rest[len(op):]) != "" {
			return true
		}
	}
	return false
}

// commandBlockMisparse reports whether a command statement carries a brace
// block that is really a nested block the parser could not place (e.g.
// `field type { wire "u8" }` inside a named block). `include { ... }` is a
// documented nested-include form and stays a command.
func commandBlockMisparse(raw string) bool {
	if leadingIdentifier(raw) == "include" {
		return false
	}
	return strings.Contains(raw, "{")
}

// prevAssign tracks the previous assignment in a body so an operator
// continuation the parser split off (`workers 4 * 2` parses as workers=4
// plus an assignment named "*") can be merged back into the expression it
// belongs to instead of inventing an operator key in the output.
type prevAssign struct {
	name  string
	value any
	ok    bool
}

func isOperatorAssign(name string) bool {
	switch name {
	case "*", "**", "+", "-", "/", "%", "==", "!=", "<", ">", "<=", ">=", "&&", "||":
		return true
	}
	return false
}

// applyAssignment emits one assignment into body, merging operator
// continuations into the previous assignment's value.
func (c *compiler) applyAssignment(body map[string]any, a *Assignment, prev *prevAssign) {
	if isOperatorAssign(a.Name) {
		if prev == nil || !prev.ok {
			c.errs = append(c.errs, Diagnostic{
				Severity: "error",
				Code:     CodeInvalidExpression,
				Message:  fmt.Sprintf("operator %q has no left operand", a.Name),
				Span:     a.Span,
			})
			return
		}
		rhs := c.assignmentValue(a)
		merged, err := mergeBinary(a.Name, prev.value, rhs)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{
				Severity: "error",
				Code:     CodeInvalidExpression,
				Message:  err.Error(),
				Span:     a.Span,
			})
			return
		}
		setNormalizedOverwrite(body, prev.name, merged)
		prev.value = merged
		c.mergedOperatorSpans = append(c.mergedOperatorSpans, a.Span)
		return
	}
	v := c.assignmentValue(a)
	setNormalized(body, a.Name, v)
	if prev != nil {
		if a.Name == "$expr" {
			prev.ok = false
		} else {
			*prev = prevAssign{name: a.Name, value: v, ok: true}
		}
	}
}

// mergeBinary applies a binary operator to two evaluated values, with the
// same numeric semantics as expression evaluation. Integral arithmetic
// stays integral so `workers 4 * 2` yields 8, not 8.0.
func mergeBinary(op string, a, b any) (any, error) {
	switch op {
	case "&&":
		return truthy(a) && truthy(b), nil
	case "||":
		return truthy(a) || truthy(b), nil
	case "==":
		return equalLoose(a, b), nil
	case "!=":
		return !equalLoose(a, b), nil
	case "<", ">", "<=", ">=":
		cmp, ok := compare(a, b)
		if !ok {
			return nil, fmt.Errorf("operator %s requires comparable values, got %T and %T", op, a, b)
		}
		switch op {
		case "<":
			return cmp < 0, nil
		case ">":
			return cmp > 0, nil
		case "<=":
			return cmp <= 0, nil
		default:
			return cmp >= 0, nil
		}
	}
	af, aok := num(a)
	bf, bok := num(b)
	if !aok || !bok {
		return nil, fmt.Errorf("operator %s requires numeric values, got %T and %T", op, a, b)
	}
	ai, aInt := asInt64(a)
	bi, bInt := asInt64(b)
	if aInt && bInt {
		switch op {
		case "+":
			return ai + bi, nil
		case "-":
			return ai - bi, nil
		case "*":
			return ai * bi, nil
		case "%":
			if bi == 0 {
				return nil, fmt.Errorf("modulo by zero")
			}
			return ai % bi, nil
		case "**":
			if bi >= 0 {
				r := int64(1)
				for i := int64(0); i < bi; i++ {
					r *= ai
				}
				return r, nil
			}
		}
	}
	switch op {
	case "+":
		return af + bf, nil
	case "-":
		return af - bf, nil
	case "*":
		return af * bf, nil
	case "/":
		if bf == 0 {
			return nil, fmt.Errorf("division by zero")
		}
		return af / bf, nil
	case "%":
		if bf == 0 {
			return nil, fmt.Errorf("modulo by zero")
		}
		return math.Mod(af, bf), nil
	case "**":
		return math.Pow(af, bf), nil
	}
	return nil, fmt.Errorf("unsupported operator %q", op)
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) {
			return int64(x), true
		}
	}
	return 0, false
}

func (c *compiler) valueWithRedact(v Value, sensitive bool) any {
	switch x := v.(type) {
	case *Literal:
		if x.Type == "identifier" {
			if name, ok := x.Data.(string); ok {
				if val, found := c.lookupLet(name); found {
					return cloneAny(val)
				}
				if c.isFutureLet(name) {
					c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("let binding %q used before its definition", name), Span: x.Span})
					return nil
				}
			}
		}
		if sensitive || x.Sensitive {
			return "****"
		}
		if x.Type == "string" {
			if s, ok := x.Data.(string); ok && c.opts.Interpolate {
				return c.interpolate(s)
			}
		}
		switch x.Type {
		case "duration", "bytes", "date", "datetime":
			return map[string]any{"$" + x.Type: x.Data}
		}
		return x.Data
	case *Reference:
		if x.Path == "" {
			return nil
		}
		switch x.Path {
		case "CURRENT_TIMESTAMP":
			if !c.opts.AllowTime {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCapabilityRequired, Message: "CURRENT_TIMESTAMP requires time capability", Span: x.Span})
				return nil
			}
			return optionsNow(c.opts).Format(time.RFC3339)
		case "CURRENT_DATE":
			if !c.opts.AllowTime {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCapabilityRequired, Message: "CURRENT_DATE requires time capability", Span: x.Span})
				return nil
			}
			return optionsNow(c.opts).Format("2006-01-02")
		}
		if _, ok := c.lookupConst(x.Path); ok {
			return c.resolveConst(x.Path, x.Span)
		}
		if head, rest, _ := strings.Cut(x.Path, "."); rest != "" {
			if val, found := c.lookupLet(head); found {
				if resolved := lookupValuePath(val, rest); resolved != nil {
					return cloneAny(resolved)
				}
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("let binding %q has no field %q", head, rest), Span: x.Span})
				return nil
			}
		}
		return map[string]any{"$ref": boxedString(x.Path)}
	case *List:
		out := make([]any, len(x.Items))
		for i, item := range x.Items {
			out[i] = c.value(item)
		}
		return out
	case *Object:
		m := make(map[string]any, len(x.Fields))
		c.pushScope(x.Fields)
		defer c.popScope()
		var prev prevAssign
		var lastAssign *Assignment
		for _, n := range x.Fields {
			// Finalize the previous assignment for operator-continuation
			// merging; the fast paths below `continue` past any inline
			// tracker update, so read the emitted value back here.
			if lastAssign != nil {
				if v := lookupParts(m, strings.Split(lastAssign.Name, ".")); v != nil {
					prev = prevAssign{name: lastAssign.Name, value: v, ok: true}
				} else {
					prev.ok = false
				}
				lastAssign = nil
			}
			switch y := n.(type) {
			case *LetDecl:
				c.bindLet(y)
				prev.ok = false
			case *FnDecl:
			case *Assignment:
				if isOperatorAssign(y.Name) || y.Name == "$expr" {
					c.applyAssignment(m, y, &prev)
					continue
				}
				lastAssign = y
				// Fast-path common literal/reference assignments inline to avoid
				// the extra function call and reduce allocations.
				if strings.IndexByte(y.Name, '.') < 0 {
					switch v := y.Value.(type) {
					case *Literal:
						if v.Type == "identifier" {
							if name, ok := v.Data.(string); ok {
								if val, found := c.lookupLet(name); found {
									m[y.Name] = cloneAny(val)
									continue
								}
								if c.isFutureLet(name) {
									c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("let binding %q used before its definition", name), Span: v.Span})
									m[y.Name] = nil
									continue
								}
							}
						}
						if y.Sensitive || v.Sensitive {
							m[y.Name] = "****"
							continue
						}
						if v.Type == "string" {
							if s, ok := v.Data.(string); ok && c.opts.Interpolate {
								m[y.Name] = c.interpolate(s)
								continue
							}
						}
						switch v.Type {
						case "duration", "bytes", "date", "datetime":
							m[y.Name] = map[string]any{"$" + v.Type: v.Data}
							continue
						}
						m[y.Name] = v.Data
						continue
					case *Reference:
						if v.Path == "" {
							m[y.Name] = nil
							continue
						}
						switch v.Path {
						case "CURRENT_TIMESTAMP":
							if !c.opts.AllowTime {
								c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCapabilityRequired, Message: "CURRENT_TIMESTAMP requires time capability", Span: v.Span})
								m[y.Name] = nil
								continue
							}
							m[y.Name] = optionsNow(c.opts).Format(time.RFC3339)
							continue
						case "CURRENT_DATE":
							if !c.opts.AllowTime {
								c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCapabilityRequired, Message: "CURRENT_DATE requires time capability", Span: v.Span})
								m[y.Name] = nil
								continue
							}
							m[y.Name] = optionsNow(c.opts).Format("2006-01-02")
							continue
						}
						if _, ok := c.lookupConst(v.Path); ok {
							m[y.Name] = c.resolveConst(v.Path, v.Span)
							continue
						}
						m[y.Name] = map[string]any{"$ref": boxedString(v.Path)}
						continue
					}
					// fallback to general path for complex values
					m[y.Name] = c.assignmentValue(y)
				} else {
					setNormalized(m, y.Name, c.assignmentValue(y))
				}
			case *Block:
				prev.ok = false
				m[y.Type] = appendBlock(m[y.Type], c.block(y))
			case *Spread:
				prev.ok = false
				if merged := c.spreadBody("", y); merged != nil {
					mergeMap(m, merged)
				}
			}
		}
		return m
	case *Expr:
		c.evalOpts.Variables = c.evalVars()
		c.evalOpts.Functions = c.mergedFunctions()
		v, err := EvalExpr(x.Raw, &c.evalOpts)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeInvalidExpression, Message: err.Error(), Span: x.Span})
			return map[string]any{"$expr": x.Raw}
		}
		return v
	case *Call:
		return c.call(x)
	case *Condition:
		return c.conditionToInterface(x)
	default:
		return nil
	}
}

func (c *compiler) conditionToInterface(cond *Condition) any {
	if cond.Expr != nil {
		if name, ok := predicateRefName(cond.Expr.Raw); ok {
			if pred, ok := c.out.Predicates[name]; ok {
				return pred
			}
		}
		return map[string]any{"op": boxedString(cond.Op), "expr": boxedString(cond.Expr.Raw)}
	}
	children := make([]any, len(cond.Children))
	for i, child := range cond.Children {
		children[i] = c.conditionToInterface(child)
	}
	return map[string]any{"op": boxedString(cond.Op), "children": children}
}

func predicateRefName(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "predicate.") {
		return "", false
	}
	name := strings.TrimPrefix(raw, "predicate.")
	if name == "" || strings.ContainsAny(name, " \t\n\r()[]{}") {
		return "", false
	}
	return name, true
}

func (c *compiler) call(x *Call) any {
	switch x.Name {
	case "env", "env.string", "env.required", "env.int", "env.bool", "env.float", "env.duration", "env.bytes", "env.list":
		if !c.opts.AllowEnv {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeCapabilityRequired, Message: "env function requires AllowEnv capability", Span: x.Span})
			return nil
		}
		return c.envCall(x)
	case "context", "context.string", "context.required", "context.int", "context.bool", "context.float", "context.duration", "context.bytes", "context.list":
		return c.scopeCall("context", c.opts.Context, x)
	case "session", "session.string", "session.required", "session.int", "session.bool", "session.float", "session.duration", "session.bytes", "session.list":
		return c.scopeCall("session", c.opts.Session, x)
	case "set":
		if len(x.Args) == 1 {
			if name, ok := c.value(x.Args[0]).(string); ok {
				vals := c.lookupSet(name)
				out := make([]any, len(vals))
				for i, v := range vals {
					out[i] = c.value(v)
				}
				return out
			}
		}
	case "sensitive":
		if len(x.Args) == 1 {
			return "****"
		}
	case "regex", "cidr", "duration", "ip", "url", "email", "bytes":
		if len(x.Args) == 1 {
			return map[string]any{"$" + x.Name: c.value(x.Args[0])}
		}
	case "json":
		if len(x.Args) == 1 {
			return map[string]any{"$json": c.value(x.Args[0])}
		}
	case "now", "current_timestamp", "current_date", "current_time", "unix_timestamp", "unix_millis", "today", "uuid", "uuid_v4", "random_uuid", "uid", "unique_id", "date", "time", "datetime", "timestamp":
		v, err := c.generatedCall(x)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: x.Span})
			return nil
		}
		return v
	case "concat", "lower", "upper", "trim", "coalesce":
		args := make([]any, 0, len(x.Args))
		for _, a := range x.Args {
			args = append(args, c.value(a))
		}
		c.evalOpts.Variables = c.evalVars()
		v, err := EvalExpr(callToExpr(x.Name, args), &c.evalOpts)
		if err == nil {
			return v
		}
	}
	args := make([]any, 0, len(x.Args))
	for _, a := range x.Args {
		args = append(args, c.value(a))
	}
	if decl := c.lookupFn(x.Name); decl != nil {
		v, err := c.invokeFn(decl, args, x.Span)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: x.Span})
			return nil
		}
		return v
	}
	if fn := c.opts.EvalFunctions[x.Name]; fn != nil {
		opts := c.evalOpts
		opts.Variables = c.evalVars()
		opts.Functions = c.mergedFunctions()
		v, err := fn(args, &opts)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: x.Span})
			return nil
		}
		return v
	}
	// Pure builtins evaluate in assignments (workers clamp(cpu*2, 2, 64));
	// unresolved arguments keep the $call marker for later phases.
	if builtinCallNames[x.Name] && !containsUnresolvedMarker(args) {
		opts := c.evalOpts
		opts.Variables = c.evalVars()
		opts.Functions = c.mergedFunctions()
		v, err := evalCall(x.Name, args, &opts)
		if err != nil {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: err.Error(), Span: x.Span})
			return nil
		}
		return v
	}
	if c.edition >= 2 || c.opts.Strict {
		if !isKnownDocumentCall(x.Name) {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("unknown function %q", x.Name), Span: x.Span})
			return nil
		}
	}
	return map[string]any{"$call": boxedString(x.Name), "args": args}
}

func containsUnresolvedMarker(args []any) bool {
	for _, a := range args {
		switch v := a.(type) {
		case map[string]any:
			for _, key := range []string{"$ref", "$call", "$expr"} {
				if _, ok := v[key]; ok {
					return true
				}
			}
			if containsUnresolvedMarker(markerMapValues(v)) {
				return true
			}
		case []any:
			if containsUnresolvedMarker(v) {
				return true
			}
		}
	}
	return false
}

func markerMapValues(m map[string]any) []any {
	out := make([]any, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// isKnownDocumentCall names calls that are document constructs rather than
// expression functions: wrappers, references and host-phase markers that
// legitimately remain as $call in normalized output.
func isKnownDocumentCall(name string) bool {
	if builtinCallNames[name] {
		return true
	}
	switch name {
	case "set", "ref", "sensitive", "secret", "default", "decision", "env", "context", "session",
		"regex", "cidr", "duration", "ip", "url", "email", "bytes", "json",
		"case", "match", "http", "file", "enum", "list", "map", "object":
		return true
	}
	for _, prefix := range []string{"env.", "context.", "session."} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	// Namespaced calls (import alias or host object) resolve elsewhere.
	return strings.Contains(name, ".")
}

func (c *compiler) generatedCall(x *Call) (any, error) {
	switch x.Name {
	case "now", "current_timestamp":
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("%s requires 0 arguments", x.Name)
		}
		if !c.opts.AllowTime {
			return nil, fmt.Errorf("%s requires time capability", x.Name)
		}
		return optionsNow(c.opts).Format(time.RFC3339), nil
	case "today", "current_date":
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("%s requires 0 arguments", x.Name)
		}
		if !c.opts.AllowTime {
			return nil, fmt.Errorf("%s requires time capability", x.Name)
		}
		return optionsNow(c.opts).Format("2006-01-02"), nil
	case "current_time":
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("current_time requires 0 arguments")
		}
		if !c.opts.AllowTime {
			return nil, fmt.Errorf("current_time requires time capability")
		}
		return optionsNow(c.opts).Format("15:04:05"), nil
	case "unix_timestamp":
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("unix_timestamp requires 0 arguments")
		}
		if !c.opts.AllowTime {
			return nil, fmt.Errorf("unix_timestamp requires time capability")
		}
		return optionsNow(c.opts).Unix(), nil
	case "unix_millis":
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("unix_millis requires 0 arguments")
		}
		if !c.opts.AllowTime {
			return nil, fmt.Errorf("unix_millis requires time capability")
		}
		return optionsNow(c.opts).UnixMilli(), nil
	case "date":
		if len(x.Args) == 0 {
			if !c.opts.AllowTime {
				return nil, fmt.Errorf("date requires time capability")
			}
			return map[string]any{"$date": optionsNow(c.opts).Format("2006-01-02")}, nil
		}
		if len(x.Args) == 1 {
			return map[string]any{"$date": c.value(x.Args[0])}, nil
		}
		return nil, fmt.Errorf("date requires 0 or 1 arguments")
	case "time":
		if len(x.Args) == 0 {
			if !c.opts.AllowTime {
				return nil, fmt.Errorf("time requires time capability")
			}
			return map[string]any{"$time": optionsNow(c.opts).Format("15:04:05")}, nil
		}
		if len(x.Args) == 1 {
			return map[string]any{"$time": c.value(x.Args[0])}, nil
		}
		return nil, fmt.Errorf("time requires 0 or 1 arguments")
	case "datetime", "timestamp":
		name := x.Name
		if name == "timestamp" {
			name = "datetime"
		}
		if len(x.Args) == 0 {
			if !c.opts.AllowTime {
				return nil, fmt.Errorf("%s requires time capability", x.Name)
			}
			return map[string]any{"$" + name: optionsNow(c.opts).Format(time.RFC3339)}, nil
		}
		if len(x.Args) == 1 {
			return map[string]any{"$" + name: c.value(x.Args[0])}, nil
		}
		return nil, fmt.Errorf("%s requires 0 or 1 arguments", x.Name)
	case "uuid", "uuid_v4", "random_uuid":
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("%s requires 0 arguments", x.Name)
		}
		return randomUUID()
	case "unique_id", "uid":
		prefix := "id"
		if len(x.Args) > 0 {
			if s := stringValue(c.value(x.Args[0])); s != "" {
				prefix = s
			}
		}
		id, err := randomHex(12)
		if err != nil {
			return nil, err
		}
		return prefix + "_" + id, nil
	default:
		return nil, fmt.Errorf("unsupported generated function %q", x.Name)
	}
}

func randomUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:]), nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

var interpolationPattern = regexp.MustCompile(`\$\{([^}]+)\}`)

func (c *compiler) interpolate(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	eopts := &c.evalOpts
	return interpolationPattern.ReplaceAllStringFunc(s, func(match string) string {
		expr := strings.TrimSuffix(strings.TrimPrefix(match, "${"), "}")
		eopts.Variables = c.evalVars()
		eopts.Functions = c.mergedFunctions()
		v, err := EvalExpr(expr, eopts)
		if err != nil || v == nil {
			return match
		}
		return sprintValue(v)
	})
}

func sprintValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int:
		return intToStr(x)
	case int64:
		return intToStr(int(x))
	case float64:
		return floatToStr(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(v)
	}
}

// pushScope opens a let/fn scope for a node list: fn declarations are
// hoisted (visible before their definition point, enabling recursion),
// let names are recorded as future bindings for use-before-def diagnostics
// and bound sequentially by bindLet as emission reaches them.
func (c *compiler) pushScope(nodes []Node) {
	// Most node lists declare no let/fn; allocate scope maps only on demand.
	var scope compileScope
	for _, n := range nodes {
		switch x := n.(type) {
		case *FnDecl:
			if scope.fns == nil {
				scope.fns = map[string]*FnDecl{}
			}
			if prev, dup := scope.fns[x.Name]; dup && !sameDeclarationSpan(prev.Span, x.Span) {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate function %q", x.Name), Span: x.Span})
			} else {
				scope.fns[x.Name] = x
			}
			var seenParams map[string]bool
			if len(x.Params) > 1 {
				seenParams = make(map[string]bool, len(x.Params))
			}
			for _, param := range x.Params {
				if seenParams[param.Name] {
					c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate parameter %q in function %q", param.Name, x.Name), Span: param.Span})
				}
				if seenParams != nil {
					seenParams[param.Name] = true
				}
				if param.Type != "" && !c.typeKnown(param.Type) {
					c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownType, Message: fmt.Sprintf("unknown type %q in parameter %q of function %q", typeBaseName(param.Type), param.Name, x.Name), Span: param.Span})
				}
			}
			if x.ReturnType != "" && !c.typeKnown(x.ReturnType) {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownType, Message: fmt.Sprintf("unknown type %q in return type of function %q", typeBaseName(x.ReturnType), x.Name), Span: x.Span})
			}
			if _, err := CompileExpression(x.Body); err != nil {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("invalid expression in function %q: %s", x.Name, err), Span: x.Span})
			}
		case *LetDecl:
			if scope.futureLets == nil {
				scope.futureLets = map[string]bool{}
			}
			for _, name := range x.Names {
				scope.futureLets[name] = true
			}
		}
	}
	c.scopes = append(c.scopes, scope)
}

func (c *compiler) popScope() {
	c.scopes = c.scopes[:len(c.scopes)-1]
}

func (c *compiler) lookupLet(name string) (any, bool) {
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if v, ok := c.scopes[i].lets[name]; ok {
			return v, true
		}
	}
	return nil, false
}

func (c *compiler) isFutureLet(name string) bool {
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if _, bound := c.scopes[i].lets[name]; bound {
			return false
		}
		if c.scopes[i].futureLets[name] {
			return true
		}
	}
	return false
}

func (c *compiler) lookupFn(name string) *FnDecl {
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if decl, ok := c.scopes[i].fns[name]; ok {
			return decl
		}
	}
	return nil
}

// bindLet evaluates a let initializer in the current scope and binds its
// name(s) immutably: redefinition in the same scope is a diagnostic.
func (c *compiler) bindLet(decl *LetDecl) {
	if len(c.scopes) == 0 {
		c.scopes = append(c.scopes, compileScope{lets: map[string]any{}, futureLets: map[string]bool{}, fns: map[string]*FnDecl{}})
	}
	scope := &c.scopes[len(c.scopes)-1]
	value := c.letValue(decl)
	if decl.Type != "" && !decl.Destructure && !valueMatchesParamType(value, decl.Type) {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeTypeMismatch, Message: fmt.Sprintf("let binding %q must be %s", decl.Names[0], decl.Type), Span: decl.Span})
	}
	if decl.Destructure {
		obj, ok := value.(map[string]any)
		if !ok {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("let destructuring requires an object value, got %T", value), Span: decl.Span})
			return
		}
		for _, name := range decl.Names {
			field, ok := obj[name]
			if !ok {
				// A compiled block carries its fields under "body".
				if body, isBody := obj["body"].(map[string]any); isBody {
					field, ok = body[name]
				}
			}
			if !ok {
				c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("let destructuring: object has no field %q", name), Span: decl.Span})
				continue
			}
			c.bindLetName(scope, name, field, decl.Span)
		}
		return
	}
	for _, name := range decl.Names {
		c.bindLetName(scope, name, value, decl.Span)
	}
}

func (c *compiler) bindLetName(scope *compileScope, name string, value any, span Span) {
	if scope.lets == nil {
		scope.lets = map[string]any{}
	}
	if _, dup := scope.lets[name]; dup {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate let binding %q", name), Span: span})
		return
	}
	scope.lets[name] = value
}

// letValue evaluates a let initializer, resolving a bare name against
// earlier lets, constants, top-level body values and compiled blocks so
// `let { host, port } = server` can destructure a preceding block.
func (c *compiler) letValue(decl *LetDecl) any {
	if lit, ok := decl.Value.(*Literal); ok && lit.Type == "identifier" {
		if name, ok := lit.Data.(string); ok {
			if val, found := c.lookupLet(name); found {
				return cloneAny(val)
			}
			if _, isConst := c.lookupConst(name); isConst {
				return c.resolveConst(name, lit.Span)
			}
			if val, ok := c.out.Body[name]; ok {
				return cloneAny(val)
			}
			for _, block := range c.out.Blocks {
				if block["type"] == name || block["id"] == name {
					if body, ok := block["body"].(map[string]any); ok {
						return cloneAny(body)
					}
					return cloneAny(block)
				}
			}
		}
	}
	return c.value(decl.Value)
}

func lookupValuePath(v any, path string) any {
	current := v
	for _, part := range strings.Split(path, ".") {
		obj, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current, ok = obj[part]
		if !ok {
			return nil
		}
	}
	return current
}

// mergedFunctions exposes user fns (innermost scope wins) plus host
// EvalFunctions to the expression evaluator.
func (c *compiler) mergedFunctions() map[string]EvalFunction {
	hasFns := false
	for _, scope := range c.scopes {
		if len(scope.fns) > 0 {
			hasFns = true
			break
		}
	}
	if !hasFns {
		return c.opts.EvalFunctions
	}
	out := make(map[string]EvalFunction, len(c.opts.EvalFunctions)+4)
	for name, fn := range c.opts.EvalFunctions {
		out[name] = fn
	}
	for _, scope := range c.scopes {
		for name, decl := range scope.fns {
			decl := decl
			out[name] = func(args []any, opts *EvalOptions) (any, error) {
				return c.invokeFn(decl, args, decl.Span)
			}
		}
	}
	return out
}

// invokeFn calls a user function: arity and declared types are checked,
// the body evaluates with arguments, visible lets/constants and the
// capabilities already granted to this compilation, and recursion is
// depth-limited. Functions are pure beyond those granted capabilities.
func (c *compiler) invokeFn(decl *FnDecl, args []any, span Span) (any, error) {
	if len(args) != len(decl.Params) {
		return nil, fmt.Errorf("function %q requires %d arguments, got %d", decl.Name, len(decl.Params), len(args))
	}
	for i, param := range decl.Params {
		if param.Type != "" && !valueMatchesParamType(args[i], param.Type) {
			return nil, fmt.Errorf("function %q argument %q must be %s, got %T", decl.Name, param.Name, param.Type, args[i])
		}
	}
	if c.fnDepth >= maxFnCallDepth {
		return nil, fmt.Errorf("function call depth exceeds limit %d (recursive function %q?)", maxFnCallDepth, decl.Name)
	}
	c.fnDepth++
	defer func() { c.fnDepth-- }()
	vars := c.evalVars()
	for i, param := range decl.Params {
		vars[param.Name] = args[i]
	}
	opts := c.evalOpts
	opts.Variables = vars
	opts.Functions = c.mergedFunctions()
	v, err := EvalExpr(decl.Body, &opts)
	if err != nil {
		return nil, fmt.Errorf("in function %q: %w", decl.Name, err)
	}
	if decl.ReturnType != "" && !valueMatchesParamType(v, decl.ReturnType) {
		return nil, fmt.Errorf("function %q must return %s, got %T", decl.Name, decl.ReturnType, v)
	}
	return v, nil
}

func (c *compiler) evalVars() map[string]any {
	vars := c.varsMap()
	for _, scope := range c.scopes {
		for name, val := range scope.lets {
			vars[name] = val
		}
	}
	vars["config"] = c.configWrapper()
	vars["app"] = c.out.Body
	vars["const"] = c.out.Constants
	vars["sets"] = c.out.Sets
	vars["context"] = c.opts.Context
	vars["session"] = c.opts.Session
	vars["env"] = c.opts.Env
	return vars
}

// varsMap returns the reusable expression scope, repopulated from the document's
// own top-level values and constants so a bare sibling reference ("port + 1000")
// resolves the same way the qualified form ("app.port + 1000") does.
func (c *compiler) varsMap() map[string]any {
	capacity := len(c.out.Body) + len(c.out.Constants) + 8
	if c.vars == nil {
		c.vars = make(map[string]any, capacity)
	} else {
		clear(c.vars)
	}
	maps.Copy(c.vars, c.out.Body)
	maps.Copy(c.vars, c.out.Constants)
	return c.vars
}

func (c *compiler) configWrapper() map[string]any {
	if c.configWrap != nil {
		return c.configWrap
	}
	c.configWrap = map[string]any{"app": c.out.Body}
	return c.configWrap
}

func callToExpr(name string, args []any) string {
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('(')
	for i, a := range args {
		if i > 0 {
			b.WriteString(", ")
		}
		if s, ok := a.(string); ok {
			b.WriteString(strconv.Quote(s))
		} else {
			b.WriteString(sprintValue(a))
		}
	}
	b.WriteByte(')')
	return b.String()
}

func strconvQuote(s string) string {
	return strconv.Quote(s)
}

func (c *compiler) envCall(x *Call) any {
	if len(x.Args) == 0 {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Message: "env call requires a key", Span: x.Span})
		return nil
	}
	key, _ := c.value(x.Args[0]).(string)
	val, ok := c.opts.Env(key)
	if !ok {
		if x.Name == "env.required" {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeMissingEnv, Message: fmt.Sprintf("required env %q is not set", key), Span: x.Span})
			return nil
		}
		if len(x.Args) > 1 {
			return c.value(x.Args[1])
		}
		return ""
	}
	switch x.Name {
	case "env.int":
		if i, err := convert.ToInt64(val); err == nil {
			return i
		}
		return int64(0)
	case "env.bool":
		if b, err := convert.ToBool(val); err == nil {
			return b
		}
		return false
	case "env.float":
		if f, err := convert.ToFloat64(val); err == nil {
			return f
		}
		return float64(0)
	case "env.list":
		sep := ","
		if len(x.Args) > 1 {
			if s, ok := c.value(x.Args[1]).(string); ok {
				sep = s
			}
		}
		return strings.Split(val, sep)
	case "env.duration":
		return map[string]any{"$duration": val}
	case "env.bytes":
		return map[string]any{"$bytes": val}
	default:
		return val
	}
}

func (c *compiler) scopeCall(scopeName string, scope map[string]any, x *Call) any {
	if len(x.Args) == 0 {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("%s call requires a key", scopeName), Span: x.Span})
		return nil
	}
	key, _ := c.value(x.Args[0]).(string)
	val := lookup(scope, key)
	if val == nil {
		if x.Name == scopeName+".required" {
			c.errs = append(c.errs, Diagnostic{Severity: "error", Message: fmt.Sprintf("required %s %q is not set", scopeName, key), Span: x.Span})
			return nil
		}
		if len(x.Args) > 1 {
			return c.value(x.Args[1])
		}
		return nil
	}
	switch x.Name {
	case scopeName + ".int":
		if i, ok := numericInt(val); ok {
			return i
		}
		return int64(0)
	case scopeName + ".bool":
		if b, ok := val.(bool); ok {
			return b
		}
		s := strings.ToLower(sprintValue(val))
		return s == "true" || s == "1" || s == "yes"
	case scopeName + ".float":
		if f, ok := numericFloat(val); ok {
			return f
		}
		return float64(0)
	case scopeName + ".list":
		switch xs := val.(type) {
		case []any:
			return xs
		case []string:
			out := make([]any, 0, len(xs))
			for _, item := range xs {
				out = append(out, item)
			}
			return out
		}
		sep := ","
		if len(x.Args) > 1 {
			if s, ok := c.value(x.Args[1]).(string); ok {
				sep = s
			}
		}
		return strings.Split(sprintValue(val), sep)
	case scopeName + ".duration":
		return map[string]any{"$duration": sprintValue(val)}
	case scopeName + ".bytes":
		return map[string]any{"$bytes": sprintValue(val)}
	default:
		return val
	}
}

func (c *compiler) applyProfile() {
	if c.opts.Profile == "" {
		return
	}
	found := false
	for _, b := range c.out.Blocks {
		if b["type"] == "profile" && b["id"] == c.opts.Profile {
			found = true
			if body, ok := b["body"].(map[string]any); ok {
				for k, v := range body {
					if k == "override" {
						continue
					}
					c.out.Body[k] = v
				}
			}
		}
	}
	if !found {
		// Deployment-wide profile selection is tolerant of documents that
		// define no profiles at all; a document that defines profiles but
		// not the requested one is almost certainly a typo.
		definesProfiles := false
		for _, b := range c.out.Blocks {
			if b["type"] == "profile" {
				definesProfiles = true
				break
			}
		}
		severity := "warning"
		if definesProfiles {
			severity = "error"
		}
		c.errs = append(c.errs, Diagnostic{Severity: severity, Code: CodeUnknownReference, Message: fmt.Sprintf("unknown profile %q", c.opts.Profile)})
	}
}

func (c *compiler) applyOverrides() {
	hasOverride := false
	for _, block := range c.out.Blocks {
		if block["type"] == "override" {
			hasOverride = true
			break
		}
	}
	if !hasOverride && c.opts.Profile == "" {
		return
	}
	for _, block := range c.out.Blocks {
		if block["type"] == "override" {
			if body, ok := block["body"].(map[string]any); ok {
				if id, ok := block["id"].(string); ok {
					c.applyBlockOverride(id, body)
				} else {
					mergeMap(c.out.Body, body)
				}
			}
		}
	}
	if c.opts.Profile != "" {
		for _, block := range c.out.Blocks {
			if block["type"] == "profile" && block["id"] == c.opts.Profile {
				if body, ok := block["body"].(map[string]any); ok {
					if overrides, ok := body["override"].([]any); ok {
						for _, raw := range overrides {
							if ov, ok := raw.(map[string]any); ok {
								id, _ := ov["id"].(string)
								b, _ := ov["body"].(map[string]any)
								c.applyBlockOverride(id, b)
							}
						}
					}
				}
			}
		}
	}
	if !hasOverride {
		return
	}
	filtered := make([]map[string]any, 0, len(c.out.Blocks))
	for _, block := range c.out.Blocks {
		if block["type"] != "override" {
			filtered = append(filtered, block)
		}
	}
	c.out.Blocks = filtered
}

func (c *compiler) applyBlockOverride(target string, body map[string]any) {
	parts := strings.SplitN(target, ".", 2)
	if len(parts) != 2 {
		if existing, ok := c.out.Body[target].(map[string]any); ok {
			mergeMap(existing, body)
			return
		}
		for _, block := range c.out.Blocks {
			if block["type"] == target && block["type"] != "override" {
				c.out.Body[target] = body
				return
			}
		}
		if _, ok := c.out.Body[target]; ok {
			c.out.Body[target] = body
			return
		}
		c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("override target %q does not exist", target)})
		return
	}
	matched := false
	for _, block := range c.out.Blocks {
		if block["type"] == parts[0] && block["id"] == parts[1] {
			matched = true
			if dst, ok := block["body"].(map[string]any); ok {
				mergeMap(dst, body)
			}
		}
	}
	if !matched {
		c.errs = append(c.errs, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("override target %q does not exist", target)})
	}
}

func schemaToMap(s *SchemaDecl, c *compiler) any {
	count := 1
	if len(s.Options) > 0 {
		count++
	}
	if len(s.Sections) > 0 {
		count++
	}
	m := make(map[string]any, count)
	m["fields"] = schemaFieldsToMaps(s.Fields, c)
	if len(s.Options) > 0 {
		options := make(map[string]any, len(s.Options))
		for _, key := range sortedValueKeys(s.Options) {
			options[key] = c.value(s.Options[key])
		}
		m["options"] = options
	}
	if len(s.Sections) > 0 {
		sections := make(map[string]any, len(s.Sections))
		for _, key := range sortedValueKeys(s.Sections) {
			sections[key] = c.value(s.Sections[key])
		}
		m["sections"] = sections
	}
	return m
}

func schemaFieldsToMaps(schemaFields []SchemaField, c *compiler) []map[string]any {
	fields := make([]map[string]any, len(schemaFields))
	for i, f := range schemaFields {
		fields[i] = schemaFieldToMap(f, c)
	}
	return fields
}

func schemaFieldToMap(f SchemaField, c *compiler) map[string]any {
	count := 3
	if f.Ref != "" {
		count++
	}
	if f.Const != nil {
		count++
	}
	if f.Default != nil {
		count++
	}
	if len(f.Enum) > 0 {
		count++
	}
	if len(f.Fields) > 0 {
		count++
	}
	if f.Items != "" {
		count++
	}
	if f.Contains != "" {
		count++
	}
	if f.Description != "" {
		count++
	}
	if f.Title != "" {
		count++
	}
	if f.Deprecated != "" {
		count++
	}
	if f.Sensitive {
		count++
	}
	if f.Generated {
		count++
	}
	if f.Derived {
		count++
	}
	if f.ReadOnly {
		count++
	}
	if f.WriteOnly {
		count++
	}
	if f.Nullable {
		count++
	}
	if f.UniqueItems {
		count++
	}
	if f.ClosedSet {
		count++
	}
	if f.AdditionalProperties != nil {
		count++
	}
	if f.Min != nil {
		count++
	}
	if f.Max != nil {
		count++
	}
	if f.ExclusiveMin != nil {
		count++
	}
	if f.ExclusiveMax != nil {
		count++
	}
	if f.MultipleOf != nil {
		count++
	}
	if f.MinLen != nil {
		count++
	}
	if f.MaxLen != nil {
		count++
	}
	if f.MinItems != nil {
		count++
	}
	if f.MaxItems != nil {
		count++
	}
	if f.MinProps != nil {
		count++
	}
	if f.MaxProps != nil {
		count++
	}
	if f.Pattern != "" {
		count++
	}
	if f.Format != "" {
		count++
	}
	if f.ContentEncoding != "" {
		count++
	}
	if f.ContentMediaType != "" {
		count++
	}
	if f.PatternProperties != nil {
		count++
	}
	if f.DependentRequired != nil {
		count++
	}
	if f.LTField != "" {
		count++
	}
	if f.LTEField != "" {
		count++
	}
	if f.GTField != "" {
		count++
	}
	if f.GTEField != "" {
		count++
	}
	if f.EqField != "" {
		count++
	}
	if len(f.AllOf) > 0 {
		count++
	}
	if len(f.AnyOf) > 0 {
		count++
	}
	if len(f.OneOf) > 0 {
		count++
	}
	if f.Not != "" {
		count++
	}
	if f.If != "" {
		count++
	}
	if f.Then != "" {
		count++
	}
	if f.Else != "" {
		count++
	}
	if f.Classification != "" {
		count++
	}
	if f.Audit != "" {
		count++
	}
	if f.Explain != "" {
		count++
	}
	if f.PII != "" {
		count++
	}
	if f.PolicyTag != "" {
		count++
	}
	if f.Owner != "" {
		count++
	}
	if f.Severity != "" {
		count++
	}
	if len(f.Extensions) > 0 {
		count += len(f.Extensions)
	}
	m := make(map[string]any, count)
	m["name"] = boxedString(f.Name)
	m["type"] = boxedString(f.Type)
	m["required"] = boxedBool(f.Required)
	if f.Ref != "" {
		m["ref"] = boxedString(f.Ref)
	}
	if f.Const != nil {
		m["const"] = c.value(f.Const)
	}
	if f.Default != nil {
		m["default"] = c.value(f.Default)
	}
	if len(f.Enum) > 0 {
		vals := make([]any, len(f.Enum))
		for i, v := range f.Enum {
			vals[i] = c.value(v)
		}
		m["enum"] = vals
	}
	if len(f.Fields) > 0 {
		m["fields"] = schemaFieldsToMaps(f.Fields, c)
	}
	if f.Items != "" {
		m["items"] = boxedString(f.Items)
	}
	if len(f.PrefixItems) > 0 {
		out := make([]string, len(f.PrefixItems))
		copy(out, f.PrefixItems)
		m["prefix_items"] = out
	}
	if f.Contains != "" {
		m["contains"] = boxedString(f.Contains)
	}
	if f.Description != "" {
		m["description"] = boxedString(f.Description)
	}
	if f.Title != "" {
		m["title"] = boxedString(f.Title)
	}
	if f.Deprecated != "" {
		m["deprecated"] = boxedString(f.Deprecated)
	}
	if f.Sensitive {
		m["sensitive"] = true
	}
	if f.Generated {
		m["generated"] = true
	}
	if f.Derived {
		m["derived"] = true
	}
	if f.ReadOnly {
		m["read_only"] = true
	}
	if f.WriteOnly {
		m["write_only"] = true
	}
	if f.Nullable {
		m["nullable"] = true
	}
	if f.UniqueItems {
		m["unique_items"] = true
	}
	if f.ClosedSet {
		m["closed"] = boxedBool(f.Closed)
	}
	if f.AdditionalProperties != nil {
		m["additional_properties"] = *f.AdditionalProperties
	}
	if f.Min != nil {
		m["min"] = c.value(f.Min)
	}
	if f.Max != nil {
		m["max"] = c.value(f.Max)
	}
	if f.ExclusiveMin != nil {
		m["exclusive_min"] = c.value(f.ExclusiveMin)
	}
	if f.ExclusiveMax != nil {
		m["exclusive_max"] = c.value(f.ExclusiveMax)
	}
	if f.MultipleOf != nil {
		m["multiple_of"] = c.value(f.MultipleOf)
	}
	if f.MinLen != nil {
		m["min_len"] = c.value(f.MinLen)
	}
	if f.MaxLen != nil {
		m["max_len"] = c.value(f.MaxLen)
	}
	if f.MinItems != nil {
		m["min_items"] = c.value(f.MinItems)
	}
	if f.MaxItems != nil {
		m["max_items"] = c.value(f.MaxItems)
	}
	if f.MinProps != nil {
		m["min_props"] = c.value(f.MinProps)
	}
	if f.MaxProps != nil {
		m["max_props"] = c.value(f.MaxProps)
	}
	if f.Pattern != "" {
		m["pattern"] = boxedString(f.Pattern)
	}
	if f.Format != "" {
		m["format"] = boxedString(f.Format)
	}
	if f.ContentEncoding != "" {
		m["content_encoding"] = boxedString(f.ContentEncoding)
	}
	if f.ContentMediaType != "" {
		m["content_media_type"] = f.ContentMediaType
	}
	if len(f.Examples) > 0 {
		vals := make([]any, len(f.Examples))
		for i, v := range f.Examples {
			vals[i] = c.value(v)
		}
		m["examples"] = vals
	}
	if f.PatternProperties != nil {
		m["pattern_properties"] = c.value(f.PatternProperties)
	}
	if f.DependentRequired != nil {
		m["dependent_required"] = c.value(f.DependentRequired)
	}
	if f.LTField != "" {
		m["lt_field"] = boxedString(f.LTField)
	}
	if f.LTEField != "" {
		m["lte_field"] = boxedString(f.LTEField)
	}
	if f.GTField != "" {
		m["gt_field"] = boxedString(f.GTField)
	}
	if f.GTEField != "" {
		m["gte_field"] = boxedString(f.GTEField)
	}
	if f.EqField != "" {
		m["eq_field"] = boxedString(f.EqField)
	}
	if len(f.AllOf) > 0 {
		m["all_of"] = append([]string(nil), f.AllOf...)
	}
	if len(f.AnyOf) > 0 {
		m["any_of"] = append([]string(nil), f.AnyOf...)
	}
	if len(f.OneOf) > 0 {
		m["one_of"] = append([]string(nil), f.OneOf...)
	}
	if f.Not != "" {
		m["not"] = boxedString(f.Not)
	}
	if f.If != "" {
		m["if"] = boxedString(f.If)
	}
	if f.Then != "" {
		m["then"] = boxedString(f.Then)
	}
	if f.Else != "" {
		m["else"] = boxedString(f.Else)
	}
	if f.Classification != "" {
		m["classification"] = boxedString(f.Classification)
	}
	if f.Audit != "" {
		m["audit"] = boxedString(f.Audit)
	}
	if f.Explain != "" {
		m["explain"] = boxedString(f.Explain)
	}
	if f.PII != "" {
		m["pii"] = boxedString(f.PII)
	}
	if f.PolicyTag != "" {
		m["policy_tag"] = boxedString(f.PolicyTag)
	}
	if f.Owner != "" {
		m["owner"] = boxedString(f.Owner)
	}
	if f.Severity != "" {
		m["severity"] = boxedString(f.Severity)
	}
	for k, v := range f.Extensions {
		m[k] = c.value(v)
	}
	return m
}

func CompileBytes(src []byte, opts *Options) (*Normalized, error) {
	doc, err := Parse(src)
	if err != nil {
		return nil, err
	}
	return Compile(doc, opts)
}

func CompileFile(path string, opts *Options) (*Normalized, error) {
	doc, err := ParsePath(path)
	if err != nil {
		return nil, err
	}
	optsCopy := Options{}
	if opts != nil {
		optsCopy = *opts
	}
	optsCopy.BaseDir = filepath.Dir(path)
	return Compile(doc, &optsCopy)
}

func ResolveDocument(doc *Document, opts *Options) (*Document, []Diagnostic) {
	optsCopy := Options{}
	if opts != nil {
		optsCopy = *opts
	}
	opts = &optsCopy
	if opts.BaseDir == "" && doc.File != "" && doc.File != "<input>" {
		opts.BaseDir = filepath.Dir(doc.File)
	}
	c := &compiler{
		opts:        opts,
		out:         &Normalized{},
		consts:      map[string]Value{},
		sets:        map[string][]Value{},
		types:       map[string]string{},
		schemaDecls: map[string]*SchemaDecl{},
	}
	items := doc.Items
	if opts.ResolveImports {
		items = c.resolveImports(items, opts.BaseDir, map[string]bool{})
	}
	if opts.ResolveModules {
		items = c.resolveModules(items, opts.BaseDir, map[string]bool{})
	}
	resolved := &Document{File: doc.File, Items: items, Span: doc.Span}
	return resolved, c.errs
}

func ToJSON(src []byte, opts *Options) ([]byte, error) {
	n, err := CompileBytes(src, opts)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(n, "", "  ")
}

func resolveSourceFiles(pattern, baseDir string) ([]string, error) {
	if isRemoteSource(pattern) {
		return nil, fmt.Errorf("remote source %q requires module lock/fetch integration", pattern)
	}
	if !filepath.IsAbs(pattern) {
		pattern = filepath.Join(baseDir, pattern)
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		if _, err := os.Stat(pattern); err != nil {
			return nil, err
		}
		matches = []string{pattern}
	}
	sort.Strings(matches)
	return matches, nil
}

func resolveModuleFiles(source, baseDir string) ([]string, error) {
	if !filepath.IsAbs(source) {
		source = filepath.Join(baseDir, source)
	}
	st, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return []string{source}, nil
	}
	var matches []string
	for _, ext := range []string{"*.bcl", "*.schema"} {
		files, err := filepath.Glob(filepath.Join(source, ext))
		if err != nil {
			return nil, err
		}
		matches = append(matches, files...)
	}
	sort.Strings(matches)
	return matches, nil
}

func isRemoteSource(source string) bool {
	return strings.HasPrefix(source, "git::") || strings.HasSuffix(source, ".git") || strings.Contains(source, "://")
}

func blockString(b *Block, name string) string {
	for _, n := range b.Body {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		if lit, ok := a.Value.(*Literal); ok {
			if s, ok := lit.Data.(string); ok {
				return s
			}
		}
	}
	return ""
}

func blockObject(b *Block, name string, c *compiler) map[string]any {
	for _, n := range b.Body {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		if obj, ok := c.value(a.Value).(map[string]any); ok {
			return obj
		}
	}
	return nil
}

func mergeMap(dst, src map[string]any) {
	for k, v := range src {
		if v == nil {
			delete(dst, k)
			continue
		}
		if dm, ok := dst[k].(map[string]any); ok {
			if sm, ok := v.(map[string]any); ok {
				mergeMap(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			out[k] = cloneAny(v)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = cloneAny(v)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, v := range x {
			out[i], _ = cloneAny(v).(map[string]any)
		}
		return out
	default:
		return v
	}
}

// setNormalizedOverwrite replaces the value at key (dotted paths traverse
// nested maps), unlike setNormalized which accumulates duplicates into a
// list. Operator-continuation merging uses it: the merged expression
// replaces the left operand's value, it is not a second assignment.
func setNormalizedOverwrite(dst map[string]any, key string, value any) {
	for {
		dot := strings.IndexByte(key, '.')
		if dot < 0 {
			dst[key] = value
			return
		}
		part := key[:dot]
		next, _ := dst[part].(map[string]any)
		if next == nil {
			next = map[string]any{}
			dst[part] = next
		}
		dst = next
		key = key[dot+1:]
	}
}

func setNormalized(dst map[string]any, key string, value any) {
	if dot := strings.IndexByte(key, '.'); dot >= 0 {
		cur := dst
		start := 0
		for {
			dot := strings.IndexByte(key[start:], '.')
			if dot < 0 {
				key = key[start:]
				break
			}
			part := key[start : start+dot]
			start += dot + 1
			next, _ := cur[part].(map[string]any)
			if next == nil {
				next = map[string]any{}
				cur[part] = next
			}
			cur = next
		}
		dst = cur
	}
	if existing, ok := dst[key]; ok {
		dst[key] = appendBlock(existing, value)
		return
	}
	dst[key] = value
}
