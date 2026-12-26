package bcl

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/oarkflow/convert"
)

func Validate(doc *Document, opts *Options) []Diagnostic {
	v := &validator{}
	v.walk(doc.Items, "", false, 0)
	for _, fn := range v.fnDecls {
		var seenParams map[string]bool
		if len(fn.Params) > 1 {
			seenParams = make(map[string]bool, len(fn.Params))
		}
		for _, param := range fn.Params {
			if seenParams[param.Name] {
				v.diags = append(v.diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate parameter %q in function %q", param.Name, fn.Name), Span: param.Span})
			}
			if seenParams != nil {
				seenParams[param.Name] = true
			}
			if param.Type != "" {
				checkTypeExprCtx(param.Type, v.schemas, v.aliases, "", param.Span, "parameter", param.Name, " of function \""+fn.Name+"\"", &v.diags)
			}
		}
		if fn.ReturnType != "" {
			checkTypeExprCtx(fn.ReturnType, v.schemas, v.aliases, "", fn.Span, "return type of function", fn.Name, "", &v.diags)
		}
	}
	if opts != nil && opts.Strict || documentStrict(doc) || documentEdition(doc) >= 2 {
		validateUnknownFunctionCalls(doc.Items, v.fnNames, opts, &v.diags)
	}
	validateDeclaredTypes(v.schemas, v.aliases, v.paramDecls, v.typeDecls, &v.diags)
	validateSchemas(doc.Items, v.schemas, v.aliases, &v.diags)
	strict := (opts != nil && opts.Strict) || documentStrict(doc)
	validateSchemaObjectAssignments(doc.Items, v.schemas, v.aliases, strict, &v.diags)
	validateSwallowedStatements(doc.Items, strict, &v.diags)
	validateReferences(v.blocks, v.refs, &v.diags)
	validateCycles(v.blocks, v.refs, &v.diags)
	validateWorkflowGraphs(doc.Items, &v.diags)
	validateEvaluationConflicts(doc.Items, &v.diags)
	validateIntegrations(doc.Items, &v.diags)
	validatePredicates(doc.Items, v.predicates, &v.diags)
	validateModuleParamContracts(doc.Items, opts, &v.diags)
	if opts != nil && opts.Strict || documentStrict(doc) {
		v.diags = append(v.diags, strictDiagnostics(doc, opts)...)
		validateUnknownSchemaFields(doc.Items, v.schemas, &v.diags)
	}
	return applyDiagnosticCodes(v.diags)
}

// validator carries the Validate pass state. Maps are allocated lazily, only
// for declaration kinds actually present, and duplicate detection keys on
// interned integer scope IDs instead of concatenated scope strings.
type validator struct {
	diags          []Diagnostic
	seen           map[declKey]Span
	seenConsts     map[declKey]Span
	seenLets       map[declKey]Span
	seenFns        map[declKey]Span
	seenSchemas    map[declKey]Span
	seenSets       map[declKey]Span
	seenPredicates map[declKey]Span
	blocks         map[string]*Block
	schemas        map[string]*SchemaDecl
	aliases        map[string]string
	predicates     map[string]*Block
	refs           map[string][]Span
	fnDecls        []*FnDecl
	fnNames        map[string]bool
	paramDecls     []*ParamDecl
	typeDecls      []*TypeDecl
	scopes         map[scopeKey]int
	nextScope      int
	seenDeclSpans  map[declSpanKey]bool
}

type declKey struct {
	scope int
	name  string
}

type scopeKey struct {
	parent         int
	kind, name, id string
}

type declSpanKey struct {
	kind, name, file string
	line, column     int
}

// declSeen reports whether this exact declaration (same span) was already
// reached through another import path; it is one declaration, not a duplicate.
func (v *validator) declSeen(kind, name string, span Span) bool {
	key := declSpanKey{kind, name, span.File, span.Start.Line, span.Start.Column}
	if v.seenDeclSpans[key] {
		return true
	}
	if v.seenDeclSpans == nil {
		v.seenDeclSpans = map[declSpanKey]bool{}
	}
	v.seenDeclSpans[key] = true
	return false
}

func (v *validator) childScope(parent int, kind, name, id string) int {
	key := scopeKey{parent, kind, name, id}
	if id, ok := v.scopes[key]; ok {
		return id
	}
	if v.scopes == nil {
		v.scopes = map[scopeKey]int{}
	}
	v.nextScope++
	v.scopes[key] = v.nextScope
	return v.nextScope
}

func (v *validator) dupCheck(seen *map[declKey]Span, kind, label, name string, scope int, span Span) {
	key := declKey{scope, name}
	if prev, dup := (*seen)[key]; dup && prev != span && !v.declSeen(kind, name, span) {
		v.diags = append(v.diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate %s %q", label, name), Span: span})
	}
	if *seen == nil {
		*seen = map[declKey]Span{}
	}
	(*seen)[key] = span
}

// walk descends the document collecting declarations and checking duplicates.
// insideValue is set while descending through an object literal whose value
// was already walked by validateValueAdvanced: the structural descent still
// happens (blocks and spreads can be declared inside an object), but
// re-running the value walk on every nested assignment made this pass
// quadratic in nesting depth.
func (v *validator) walk(nodes []Node, currentType string, insideValue bool, scope int) {
	for _, n := range nodes {
		switch x := n.(type) {
		case *ConstDecl:
			v.dupCheck(&v.seenConsts, "const", "constant", x.Name, scope, x.Span)
			validateValueAdvanced(x.Value, &v.diags, &v.refs, nil, nil)
		case *SchemaDecl:
			v.dupCheck(&v.seenSchemas, "schema", "schema", x.Name, scope, x.Span)
			if v.schemas == nil {
				v.schemas = map[string]*SchemaDecl{}
			}
			v.schemas[x.Name] = x
		case *LetDecl:
			for _, name := range x.Names {
				v.dupCheck(&v.seenLets, "let", "let binding", name, scope, x.Span)
			}
			if x.Value != nil {
				validateValueAdvanced(x.Value, &v.diags, &v.refs, nil, nil)
			}
			if o, ok := x.Value.(*Object); ok {
				v.walk(o.Fields, currentType, true, v.childScope(scope, "let", strings.Join(x.Names, ","), ""))
			}
		case *FnDecl:
			v.dupCheck(&v.seenFns, "fn", "function", x.Name, scope, x.Span)
			v.fnDecls = append(v.fnDecls, x)
			if v.fnNames == nil {
				v.fnNames = map[string]bool{}
			}
			v.fnNames[x.Name] = true
			if _, err := CompileExpression(x.Body); err != nil {
				v.diags = append(v.diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("invalid expression in function %q: %s", x.Name, err), Span: x.Span})
			}
		case *ParamDecl:
			v.paramDecls = append(v.paramDecls, x)
			if x.Default != nil {
				validateValueAdvanced(x.Default, &v.diags, &v.refs, nil, nil)
			}
		case *TypeDecl:
			if v.aliases == nil {
				v.aliases = map[string]string{}
			}
			v.aliases[x.Name] = x.Type
			v.typeDecls = append(v.typeDecls, x)
		case *Block:
			if x.ID != "" {
				key := x.Type + "." + x.ID
				declK := declKey{scope, key}
				if old, ok := v.seen[declK]; ok && old != x.Span && shouldCheckBlockDuplicate(x.Type) && !v.declSeen("block", key, x.Span) {
					v.diags = append(v.diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate block %s", key), Span: x.Span})
				}
				if _, ok := v.blocks[key]; !ok {
					if v.blocks == nil {
						v.blocks = map[string]*Block{}
					}
					v.blocks[key] = x
				}
				v.declSeen("block", key, x.Span)
				if v.seen == nil {
					v.seen = map[declKey]Span{}
				}
				v.seen[declK] = x.Span
			}
			if x.Type == "set" && x.ID != "" {
				key := declKey{scope, x.ID}
				if prev, dup := v.seenSets[key]; dup && prev != x.Span {
					v.diags = append(v.diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate set %q", x.ID), Span: x.Span})
				}
				if v.seenSets == nil {
					v.seenSets = map[declKey]Span{}
				}
				v.seenSets[key] = x.Span
			}
			if x.Type == "predicate" && x.ID != "" {
				key := declKey{scope, x.ID}
				if prev, dup := v.seenPredicates[key]; dup && prev != x.Span {
					v.diags = append(v.diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate predicate %q", x.ID), Span: x.Span})
				}
				if v.seenPredicates == nil {
					v.seenPredicates = map[declKey]Span{}
				}
				v.seenPredicates[key] = x.Span
				if v.predicates == nil {
					v.predicates = map[string]*Block{}
				}
				v.predicates[x.ID] = x
			}
			v.walk(x.Body, x.Type, false, v.childScope(scope, "block", x.Type, x.ID))
		case *Spread:
			target := x.Target
			if target != "" && !strings.Contains(target, ".") && currentType != "" {
				target = currentType + "." + target
			}
			if target != "" {
				if v.refs == nil {
					v.refs = map[string][]Span{}
				}
				v.refs[target] = append(v.refs[target], x.Span)
			}
			v.walk(x.Body, currentType, false, scope)
		case *Assignment:
			if !insideValue {
				validateValueAdvanced(x.Value, &v.diags, &v.refs, nil, nil)
			}
			if o, ok := x.Value.(*Object); ok {
				v.walk(o.Fields, currentType, true, v.childScope(scope, "field", x.Name, ""))
			}
		}
	}
}

func shouldCheckBlockDuplicate(blockType string) bool {
	// "notify" blocks are event hooks keyed by event name; stage-based
	// pipelines legitimately repeat one hook per stage.
	return blockType != "override" && blockType != "notify"
}

// isStagePipeline reports whether a pipeline block is declared in the
// stage-based dialect (stage/form/page/node) rather than the step/connection
// workflow-graph dialect. Graph rules such as entrypoint do not apply to it.
func isStagePipeline(p *Block) bool {
	if p == nil || p.Type != "pipeline" {
		return false
	}
	for _, n := range p.Body {
		if b, ok := n.(*Block); ok && b.Type == "stage" {
			return true
		}
	}
	return false
}

func validatePredicates(nodes []Node, predicates map[string]*Block, diags *[]Diagnostic) {
	graph := map[string][]string{}
	var walk func([]Node, string)
	// nestedBlocks finds blocks declared inside an object literal. It deliberately
	// does not revisit assignment values: collectPredicateRefs already walked the
	// whole value tree, and doing both made this pass quadratic in nesting depth.
	var nestedBlocks func([]Node, string)
	blockOwner := func(x *Block, owner string) string {
		if x.Type == "predicate" {
			return x.ID
		}
		return owner
	}
	walk = func(nodes []Node, owner string) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *Assignment:
				collectPredicateRefs(x.Value, owner, predicates, graph, diags)
				if obj, ok := x.Value.(*Object); ok {
					nestedBlocks(obj.Fields, owner)
				}
			case *Block:
				walk(x.Body, blockOwner(x, owner))
			}
		}
	}
	nestedBlocks = func(nodes []Node, owner string) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *Assignment:
				if obj, ok := x.Value.(*Object); ok {
					nestedBlocks(obj.Fields, owner)
				}
			case *Block:
				walk(x.Body, blockOwner(x, owner))
			}
		}
	}
	walk(nodes, "")
	visiting := map[string]bool{}
	visited := map[string]bool{}
	var visit func(string) bool
	visit = func(name string) bool {
		if visiting[name] {
			if p := predicates[name]; p != nil {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("cyclic predicate reference involving %q", name), Span: p.Span})
			}
			return true
		}
		if visited[name] {
			return false
		}
		visiting[name] = true
		for _, dep := range graph[name] {
			visit(dep)
		}
		visiting[name] = false
		visited[name] = true
		return false
	}
	for name := range predicates {
		visit(name)
	}
}

func collectPredicateRefs(v Value, owner string, predicates map[string]*Block, graph map[string][]string, diags *[]Diagnostic) {
	switch x := v.(type) {
	case *Expr:
		if name, ok := predicateRefName(x.Raw); ok {
			if predicates[name] == nil {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unknown predicate %q", name), Span: x.Span})
			}
			if owner != "" {
				graph[owner] = append(graph[owner], name)
			}
		}
	case *Condition:
		if x.Expr != nil {
			collectPredicateRefs(x.Expr, owner, predicates, graph, diags)
		}
		for _, child := range x.Children {
			collectPredicateRefs(child, owner, predicates, graph, diags)
		}
	case *Object:
		for _, n := range x.Fields {
			if a, ok := n.(*Assignment); ok {
				collectPredicateRefs(a.Value, owner, predicates, graph, diags)
			}
		}
	case *List:
		for _, item := range x.Items {
			collectPredicateRefs(item, owner, predicates, graph, diags)
		}
	case *Call:
		for _, arg := range x.Args {
			collectPredicateRefs(arg, owner, predicates, graph, diags)
		}
	}
}

func validateModuleParamContracts(nodes []Node, opts *Options, diags *[]Diagnostic) {
	if opts == nil || opts.BaseDir == "" {
		return
	}
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if b.Type != "module" {
			validateModuleParamContracts(b.Body, opts, diags)
			continue
		}
		src := blockString(b, "source")
		if src == "" || isRemoteSource(src) {
			continue
		}
		files, err := resolveModuleFiles(src, opts.BaseDir)
		if err != nil {
			continue
		}
		inputs := blockInputValues(b)
		for _, path := range files {
			doc, err := ParsePath(path)
			if err != nil {
				continue
			}
			moduleSchemas := map[string]*SchemaDecl{}
			moduleAliases := map[string]string{}
			for _, item := range doc.Items {
				switch decl := item.(type) {
				case *SchemaDecl:
					moduleSchemas[decl.Name] = decl
				case *TypeDecl:
					moduleAliases[decl.Name] = decl.Type
				}
			}
			for _, p := range collectParamDecls(doc.Items) {
				checkTypeExpr(p.Type, moduleSchemas, moduleAliases, p.Span, fmt.Sprintf("parameter %q", p.Name), diags)
				if p.Required {
					if _, ok := inputs[p.Name]; !ok {
						*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("module %q missing required input %q", b.ID, p.Name), Span: b.Span})
					}
				}
				if v, ok := inputs[p.Name]; ok && !astValueMatchesParamType(v, p.Type) {
					*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("module %q input %q must be %s", b.ID, p.Name, p.Type), Span: b.Span})
				}
			}
		}
	}
}

func blockInputValues(b *Block) map[string]Value {
	out := map[string]Value{}
	for _, n := range b.Body {
		a, ok := n.(*Assignment)
		if !ok || a.Name != "inputs" {
			continue
		}
		if obj, ok := a.Value.(*Object); ok {
			for _, item := range obj.Fields {
				if ia, ok := item.(*Assignment); ok {
					out[ia.Name] = ia.Value
				}
			}
		}
	}
	return out
}

func astValueMatchesParamType(v Value, typ string) bool {
	if typ == "" || typ == "any" {
		return true
	}
	if !typeExprKnown(typ, nil, nil) {
		return true
	}
	return typeMatchesIn(typ, v, nil, nil, 0)
}

func validateEvaluationConflicts(nodes []Node, diags *[]Diagnostic) {
	strategy := "deny_overrides"
	for _, n := range nodes {
		if b, ok := n.(*Block); ok && b.Type == "evaluation" {
			if s := blockString(b, "strategy"); s != "" {
				strategy = s
			}
		}
	}
	var seen map[policyConflictKey]string
	validateEvaluationConflictsWalk(nodes, strategy, &seen, diags)
}

type policyConflictKey struct {
	tenant   string
	priority string
}

func validateEvaluationConflictsWalk(nodes []Node, strategy string, seen *map[policyConflictKey]string, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if b.Type == "policy" || b.Type == "rule" {
			var effect, tenant, priority string
			for _, item := range b.Body {
				a, ok := item.(*Assignment)
				if !ok {
					continue
				}
				switch a.Name {
				case "effect":
					effect = literalString(a.Value)
				case "tenant":
					tenant = literalString(a.Value)
				case "priority":
					priority = literalScalar(a.Value)
				}
			}
			key := policyConflictKey{tenant: tenant, priority: priority}
			if prev, ok := (*seen)[key]; ok && prev != "" && effect != "" && prev != effect {
				switch strategy {
				case "deny_overrides", "allow_overrides", "highest_priority":
					*diags = append(*diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("conflicting %s/%s at priority %s for tenant %s", prev, effect, priority, tenant), Span: b.Span})
				}
			}
			if effect != "" {
				if *seen == nil {
					*seen = map[policyConflictKey]string{}
				}
				(*seen)[key] = effect
			}
		}
		validateEvaluationConflictsWalk(b.Body, strategy, seen, diags)
	}
}

func blockAssignments(b *Block) map[string]Value {
	out := map[string]Value{}
	for _, n := range b.Body {
		if a, ok := n.(*Assignment); ok {
			out[a.Name] = a.Value
		}
	}
	return out
}

func routeCatalogDiagnostics(doc *Document) []Diagnostic {
	if doc == nil {
		return nil
	}
	var diags []Diagnostic
	var walk func([]Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			b, ok := n.(*Block)
			if !ok {
				continue
			}
			if b.Type == "routes" {
				diags = append(diags, lintRouteCatalog(b)...)
			}
			walk(b.Body)
		}
	}
	walk(doc.Items)
	return diags
}

func lintRouteCatalog(catalog *Block) []Diagnostic {
	var diags []Diagnostic
	ids := map[string]Span{}
	patterns := map[string]Span{}
	shapes := map[string]Span{}
	for _, n := range catalog.Body {
		route, ok := n.(*Block)
		if !ok || route.Type != "route" {
			continue
		}
		if route.ID == "" {
			diags = append(diags, Diagnostic{Severity: "error", Message: "route is missing id", Span: route.Span})
		} else if first, ok := ids[route.ID]; ok {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate route id %q", route.ID), Span: first})
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate route id %q", route.ID), Span: route.Span})
		} else {
			ids[route.ID] = route.Span
		}
		fields := blockAssignments(route)
		method := strings.ToUpper(strings.TrimSpace(literalString(fields["method"])))
		if method == "" {
			method = "GET"
		}
		pattern := literalString(fields["pattern"])
		parts, err := lintRoutePatternParts(pattern)
		if err != nil {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("route %q has invalid pattern %q: %v", route.ID, pattern, err), Span: route.Span})
			continue
		}
		normalized := method + " " + lintRoutePatternRender(parts)
		if first, ok := patterns[normalized]; ok {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate route %s", normalized), Span: first})
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate route %s", normalized), Span: route.Span})
		} else {
			patterns[normalized] = route.Span
		}
		shape := method + " " + lintRoutePatternShape(parts)
		if first, ok := shapes[shape]; ok {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate route %s %s", method, lintRoutePatternConflictTemplate(parts)), Span: first})
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate route %s %s", method, lintRoutePatternConflictTemplate(parts)), Span: route.Span})
			diags = append(diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("ambiguous route shape %s", shape), Span: first})
			diags = append(diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("ambiguous route shape %s", shape), Span: route.Span})
		} else {
			shapes[shape] = route.Span
		}
	}
	return diags
}

func lifecycleReferenceDiagnostics(doc *Document) []Diagnostic {
	if doc == nil {
		return nil
	}
	decisions := map[string]Span{}
	chains := map[string]Span{}
	routes := map[string]Span{}
	var lifecycles []*Block
	var walk func([]Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			b, ok := n.(*Block)
			if !ok {
				continue
			}
			switch b.Type {
			case "decision", "decision_table":
				if b.ID != "" {
					decisions[b.ID] = b.Span
				}
			case "chain":
				if b.ID != "" {
					chains[b.ID] = b.Span
				}
			case "routes":
				if b.ID != "" {
					routes[b.ID] = b.Span
				}
			case "lifecycle":
				lifecycles = append(lifecycles, b)
			}
			walk(b.Body)
		}
	}
	walk(doc.Items)
	var diags []Diagnostic
	for _, lifecycle := range lifecycles {
		if ref := blockString(lifecycle, "routes"); ref != "" {
			if _, ok := routes[ref]; !ok {
				diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("lifecycle %q references unknown routes %q", lifecycle.ID, ref), Span: lifecycle.Span})
			}
		}
		for _, n := range lifecycle.Body {
			phase, ok := n.(*Block)
			if !ok || phase.Type != "phase" {
				continue
			}
			for _, item := range phase.Body {
				a, ok := item.(*Assignment)
				if !ok {
					continue
				}
				ref := literalString(a.Value)
				switch a.Name {
				case "decision":
					if ref != "" {
						if _, ok := decisions[ref]; !ok {
							diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("lifecycle %q phase %q references unknown decision %q", lifecycle.ID, phase.ID, ref), Span: a.Span})
						}
					}
				case "chain":
					if ref != "" {
						if _, ok := chains[ref]; !ok {
							diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("lifecycle %q phase %q references unknown chain %q", lifecycle.ID, phase.ID, ref), Span: a.Span})
						}
					}
				}
			}
		}
	}
	return diags
}

func resultReferenceDiagnostics(doc *Document) []Diagnostic {
	if doc == nil {
		return nil
	}
	results := map[string]Span{}
	var refs []struct {
		value string
		span  Span
	}
	var diags []Diagnostic
	var walk func([]Node, string, string)
	walk = func(nodes []Node, chainID, watchID string) {
		for _, n := range nodes {
			if a, ok := n.(*Assignment); ok {
				if a.Name == "result" {
					if value := literalString(a.Value); value != "" {
						refs = append(refs, struct {
							value string
							span  Span
						}{value: value, span: a.Span})
					}
				}
				if obj, ok := a.Value.(*Object); ok {
					walk(obj.Fields, chainID, watchID)
				}
				continue
			}
			b, ok := n.(*Block)
			if !ok {
				continue
			}
			nextChain, nextWatch := chainID, watchID
			switch b.Type {
			case "chain":
				nextChain = b.ID
				nextWatch = ""
			case "watch":
				nextWatch = b.ID
			case "step":
				if chainID != "" && watchID != "" && b.ID != "" {
					results[chainID+"."+watchID+"."+b.ID] = b.Span
				}
				if alias := blockString(b, "id"); alias != "" {
					if _, exists := results[alias]; exists {
						diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate result id %q", alias), Span: b.Span})
					} else {
						results[alias] = b.Span
					}
				}
			}
			walk(b.Body, nextChain, nextWatch)
		}
	}
	walk(doc.Items, "", "")
	for _, ref := range refs {
		if _, ok := results[ref.value]; !ok {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unknown result %q", ref.value), Span: ref.span})
		}
	}
	return diags
}

type lintRouteSegment struct {
	kind string
	name string
	raw  string
}

func lintRoutePatternParts(pattern string) ([]lintRouteSegment, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, fmt.Errorf("empty pattern")
	}
	if pattern == "/" {
		return nil, nil
	}
	raw := strings.Split(strings.Trim(pattern, "/"), "/")
	out := make([]lintRouteSegment, 0, len(raw))
	for i, part := range raw {
		if part == "" {
			continue
		}
		seg := lintRouteSegment{kind: "static", raw: part}
		switch {
		case part == "*":
			seg.kind = "wildcard"
		case strings.HasPrefix(part, "*"):
			seg.kind = "catchall"
			seg.name = strings.TrimPrefix(part, "*")
		case strings.HasPrefix(part, ":"):
			seg.kind = "param"
			seg.name = strings.TrimPrefix(part, ":")
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "...}"):
			seg.kind = "catchall"
			seg.name = strings.TrimSuffix(strings.TrimPrefix(part, "{"), "...}")
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}"):
			seg.kind = "param"
			seg.name = strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")
		}
		if (seg.kind == "param" || seg.kind == "catchall") && seg.name == "" {
			return nil, fmt.Errorf("empty parameter")
		}
		if seg.kind == "catchall" && i != len(raw)-1 {
			return nil, fmt.Errorf("catch-all must be the final segment")
		}
		out = append(out, seg)
	}
	return out, nil
}

func lintRoutePatternRender(parts []lintRouteSegment) string {
	if len(parts) == 0 {
		return "/"
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.kind {
		case "param":
			out = append(out, "{"+part.name+"}")
		case "wildcard":
			out = append(out, "*")
		case "catchall":
			out = append(out, "{"+part.name+"...}")
		default:
			out = append(out, part.raw)
		}
	}
	return "/" + strings.Join(out, "/")
}

func lintRoutePatternShape(parts []lintRouteSegment) string {
	if len(parts) == 0 {
		return "/"
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.kind {
		case "param":
			out = append(out, ":")
		case "wildcard":
			out = append(out, "*")
		case "catchall":
			out = append(out, "**")
		default:
			out = append(out, "="+part.raw)
		}
	}
	return "/" + strings.Join(out, "/")
}

func lintRoutePatternConflictTemplate(parts []lintRouteSegment) string {
	if len(parts) == 0 {
		return "/"
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.kind {
		case "param":
			out = append(out, "{param}")
		case "wildcard":
			out = append(out, "*")
		case "catchall":
			out = append(out, "{rest...}")
		default:
			out = append(out, part.raw)
		}
	}
	return "/" + strings.Join(out, "/")
}

func literalString(v Value) string {
	if lit, ok := v.(*Literal); ok {
		if s, ok := lit.Data.(string); ok {
			return s
		}
	}
	if ref, ok := v.(*Reference); ok {
		return ref.Path
	}
	return ""
}

func literalScalar(v Value) string {
	if v == nil {
		return ""
	}
	if lit, ok := v.(*Literal); ok {
		if s, err := convert.ToString(lit.Data); err == nil {
			return s
		}
		return fmt.Sprint(lit.Data)
	}
	return literalString(v)
}

func Lint(doc *Document, opts *Options) []Diagnostic {
	diags := Validate(doc, opts)
	diags = append(diags, routeCatalogDiagnostics(doc)...)
	diags = append(diags, lifecycleReferenceDiagnostics(doc)...)
	diags = append(diags, resultReferenceDiagnostics(doc)...)
	if opts != nil && opts.Partial {
		return applyDiagnosticCodes(diags)
	}
	decls, uses := declarationUsage(doc)
	for name, sp := range decls.consts {
		if sameSourceFile(sp.File, doc.File) && uses.consts[name] == 0 {
			diags = append(diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("unused constant %q", name), Span: sp})
		}
	}
	for name, sp := range decls.sets {
		if sameSourceFile(sp.File, doc.File) && uses.sets[name] == 0 {
			diags = append(diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("unused set %q", name), Span: sp})
		}
	}
	return applyDiagnosticCodes(diags)
}

func sameSourceFile(a, b string) bool {
	return a == b || a == "" || b == "" || a == "<input>" || b == "<input>"
}

// validateValueAdvanced walks a value once, collecting reference and set usage
// alongside the diagnostics. It deliberately does not delegate to a second
// recursive pass: doing so re-walked every node's whole subtree at every level,
// which made linting a deeply nested document cubic in its depth - 800 levels of
// nesting (under 5 KB of source) took 1.2 seconds, and an editor lints on
// every edit.
func validateValueAdvanced(v Value, diags *[]Diagnostic, refs *map[string][]Span, constUses map[string]int, setUses map[string]int) {
	switch x := v.(type) {
	case *Reference:
		if x.Path != "" {
			if refs != nil {
				if *refs == nil {
					*refs = map[string][]Span{}
				}
				(*refs)[x.Path] = append((*refs)[x.Path], x.Span)
			}
			if constUses != nil {
				constUses[x.Path]++
			}
		}
	case *Expr:
		if x.Raw == "" {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: "empty expression", Span: x.Span})
		}
		// Raw text captured after a command-statement keyword (e.g. `include
		// { ... }`) is a nested block, not an arithmetic/comparison
		// expression, and isn't meant to go through CompileExpression.
		if !isCommandStatement(leadingIdentifier(x.Raw)) {
			if _, err := CompileExpression(x.Raw); err != nil && !strings.Contains(err.Error(), "unexpected expression token") {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid expression: " + err.Error(), Span: x.Span})
			}
		}
		validateMatchExpressionSyntax(x.Raw, x.Span, diags)
	case *List:
		for _, item := range x.Items {
			validateValueAdvanced(item, diags, refs, constUses, setUses)
		}
	case *Object:
		for _, item := range x.Fields {
			if a, ok := item.(*Assignment); ok {
				validateValueAdvanced(a.Value, diags, refs, constUses, setUses)
			}
		}
	case *Call:
		if x.Name == "set" && len(x.Args) == 1 && setUses != nil {
			if lit, ok := x.Args[0].(*Literal); ok {
				if s, ok := lit.Data.(string); ok {
					setUses[s]++
				}
			}
		}
		if x.Name == "ref" && len(x.Args) == 1 && refs != nil {
			if ref, ok := x.Args[0].(*Reference); ok {
				if *refs == nil {
					*refs = map[string][]Span{}
				}
				(*refs)[ref.Path] = append((*refs)[ref.Path], ref.Span)
			}
		}
		for _, arg := range x.Args {
			validateValueAdvanced(arg, diags, refs, constUses, setUses)
		}
	case *Condition:
		for _, child := range x.Children {
			validateValueAdvanced(child, diags, refs, constUses, setUses)
		}
		if x.Expr != nil {
			validateValueAdvanced(x.Expr, diags, refs, constUses, setUses)
		}
	}
}

func validateMatchExpressionSyntax(raw string, sp Span, diags *[]Diagnostic) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "match ") {
		open := strings.IndexByte(raw, '{')
		close := strings.LastIndexByte(raw, '}')
		if open < 0 || close < open {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid match expression", Span: sp})
			return
		}
		hasCatchAll := false
		catchAllSeen := false
		literals := map[string]bool{}
		for _, rawCase := range splitMatchCases(raw[open+1 : close]) {
			pat, guard, _, err := parseRawCase(rawCase)
			if err != nil {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid match case: " + err.Error(), Span: sp})
				continue
			}
			validateMatchPatternCase(pat, guard, catchAllSeen, literals, sp, diags)
			if guard == "" && patternIsCatchAll(pat) {
				catchAllSeen = true
			}
			if guard == "" && patternIsCatchAll(pat) {
				hasCatchAll = true
			}
			if guard != "" {
				if _, err := CompileExpression(guard); err != nil {
					*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid match guard: " + err.Error(), Span: sp})
				}
			}
		}
		if !hasCatchAll {
			*diags = append(*diags, Diagnostic{Severity: "warning", Message: "match expression has no catch-all case", Span: sp})
		}
		return
	}
	if strings.HasPrefix(raw, "match(") && strings.HasSuffix(raw, ")") {
		args := splitTopLevel(raw[len("match("):len(raw)-1], ',')
		hasCatchAll := false
		catchAllSeen := false
		literals := map[string]bool{}
		for _, arg := range args[1:] {
			arg = strings.TrimSpace(arg)
			if !strings.HasPrefix(arg, "case(") || !strings.HasSuffix(arg, ")") {
				hasCatchAll = true
				continue
			}
			parts := splitTopLevel(arg[len("case("):len(arg)-1], ',')
			if len(parts) < 2 {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid match case: case requires pattern and result", Span: sp})
				continue
			}
			pat, guard := splitPatternGuard(parts[0])
			validateMatchPatternCase(pat, guard, catchAllSeen, literals, sp, diags)
			if guard == "" && patternIsCatchAll(pat) {
				catchAllSeen = true
			}
			if guard == "" && patternIsCatchAll(pat) {
				hasCatchAll = true
			}
			if guard != "" {
				if _, err := CompileExpression(guard); err != nil {
					*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid match guard: " + err.Error(), Span: sp})
				}
			}
		}
		if !hasCatchAll {
			*diags = append(*diags, Diagnostic{Severity: "warning", Message: "match expression has no catch-all case", Span: sp})
		}
	}
}

func validateMatchPatternCase(pattern, guard string, catchAllSeen bool, literals map[string]bool, sp Span, diags *[]Diagnostic) {
	if patternHasInvalid(compilePatternNode(pattern)) {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: "invalid match pattern", Span: sp})
	}
	if catchAllSeen {
		*diags = append(*diags, Diagnostic{Severity: "warning", Message: "unreachable match case after catch-all", Span: sp})
	}
	if guard == "" {
		if lit, ok := parsePatternLiteral(strings.TrimSpace(pattern)); ok {
			key := fmt.Sprintf("%#v", lit)
			if literals[key] {
				*diags = append(*diags, Diagnostic{Severity: "warning", Message: "duplicate match literal case", Span: sp})
			}
			literals[key] = true
		}
	}
	validatePatternBindings(pattern, sp, diags)
	validatePatternAlternativeBindings(pattern, sp, diags)
}

func patternHasInvalid(node *patternNode) bool {
	if node == nil {
		return true
	}
	if node.Kind == patternInvalid {
		return true
	}
	if patternHasInvalid(node.Child) && node.Child != nil {
		return true
	}
	for _, child := range node.Children {
		if patternHasInvalid(child) {
			return true
		}
	}
	for _, field := range node.Fields {
		if patternHasInvalid(field.Node) {
			return true
		}
	}
	return false
}

func validatePatternBindings(pattern string, sp Span, diags *[]Diagnostic) {
	seen := map[string]bool{}
	for _, name := range patternBindingNames(pattern) {
		if seen[name] {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("duplicate pattern binding %q", name), Span: sp})
		}
		seen[name] = true
	}
}

func validatePatternAlternativeBindings(pattern string, sp Span, diags *[]Diagnostic) {
	alts := splitTopLevel(strings.TrimSpace(pattern), '|')
	if len(alts) < 2 {
		return
	}
	var base []string
	for i, alt := range alts {
		names := patternBindingNames(alt)
		sortStrings(names)
		if i == 0 {
			base = names
			continue
		}
		if !stringSlicesEqual(base, names) {
			*diags = append(*diags, Diagnostic{Severity: "warning", Message: "pattern alternatives bind different names", Span: sp})
			return
		}
	}
}

func sortStrings(xs []string) {
	sort.Strings(xs)
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func patternBindingNames(pattern string) []string {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "_" || pattern == "ANY" || pattern == "NONE" || pattern == "NULL" || pattern == "MISSING" {
		return nil
	}
	if alts := splitTopLevel(pattern, '|'); len(alts) > 1 {
		seen := map[string]bool{}
		var out []string
		for _, alt := range alts {
			for _, name := range patternBindingNames(alt) {
				if !seen[name] {
					seen[name] = true
					out = append(out, name)
				}
			}
		}
		return out
	}
	if strings.HasPrefix(pattern, "not ") {
		return nil
	}
	if parts := splitTopLevelWord(pattern, "as"); len(parts) == 2 {
		out := patternBindingNames(parts[0])
		name := strings.TrimSpace(parts[1])
		if isBindName(name) && name != "_" {
			out = append(out, name)
		}
		return out
	}
	if strings.HasPrefix(pattern, "SOME(") && strings.HasSuffix(pattern, ")") {
		return patternBindingNames(pattern[len("SOME(") : len(pattern)-1])
	}
	if (strings.HasPrefix(pattern, "ANY(") || strings.HasPrefix(pattern, "EXISTS(")) && strings.HasSuffix(pattern, ")") {
		open := strings.IndexByte(pattern, '(')
		return patternBindingNames(pattern[open+1 : len(pattern)-1])
	}
	if strings.HasPrefix(pattern, "ALL(") && strings.HasSuffix(pattern, ")") {
		return patternBindingNames(pattern[len("ALL(") : len(pattern)-1])
	}
	if strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}") {
		var out []string
		for _, field := range splitTopLevel(pattern[1:len(pattern)-1], ',') {
			field = strings.TrimSpace(field)
			if field == "" {
				continue
			}
			if strings.HasPrefix(field, "...") {
				name := strings.TrimSpace(strings.TrimPrefix(field, "..."))
				if isBindName(name) && name != "_" {
					out = append(out, name)
				}
				continue
			}
			parts := splitTopLevel(field, ':')
			if len(parts) >= 2 {
				out = append(out, patternBindingNames(strings.Join(parts[1:], ":"))...)
			}
		}
		return out
	}
	if strings.HasPrefix(pattern, "[") && strings.HasSuffix(pattern, "]") {
		var out []string
		for _, item := range splitTopLevel(pattern[1:len(pattern)-1], ',') {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if strings.HasPrefix(item, "...") {
				name := strings.TrimSpace(strings.TrimPrefix(item, "..."))
				if isBindName(name) && name != "_" {
					out = append(out, name)
				}
				continue
			}
			out = append(out, patternBindingNames(item)...)
		}
		return out
	}
	if name, _, ok := splitTypedPattern(pattern); ok && name != "_" {
		return []string{name}
	}
	if isBindName(pattern) {
		return []string{pattern}
	}
	return nil
}

func patternIsCatchAll(pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	return pattern == "_" || pattern == "ANY"
}

// --- Declared-type checking -------------------------------------------------
//
// A type name is known when it is a builtin, a declared type alias, or a
// declared schema. Before Phase 0 an unknown name (a typo such as "itn")
// silently matched every value; now it is a diagnostic with a suggestion.

var builtinTypeNames = map[string]bool{
	"any": true, "expression": true, "enum": true, "string": true,
	"identifier": true, "int": true, "integer": true, "float": true,
	"number": true, "bool": true, "boolean": true, "duration": true,
	"bytes": true, "date": true, "datetime": true, "time": true,
	"regex": true, "cidr": true, "url": true, "email": true, "ip": true,
	"uuid": true, "decimal": true, "money": true, "null": true,
	"list": true, "array": true, "set": true, "map": true, "object": true,
	"block": true, "tuple": true,
	// Long-standing domain aliases resolved by resolveBuiltinAlias.
	"Action": true, "TenantID": true, "Permission": true,
}

// forEachTypePart calls fn for each part of a type expression split on sep
// at bracket depth zero, without allocating a slice. fn returns false to stop.
func forEachTypePart(s string, sep byte, fn func(string) bool) {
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
				if !fn(strings.TrimSpace(s[start:i])) {
					return
				}
				start = i + 1
			}
		}
	}
	fn(strings.TrimSpace(s[start:]))
}

// splitTypeUnion splits a type expression on sep at bracket depth zero.
func splitTypeUnion(s string, sep byte) []string {
	var out []string
	forEachTypePart(s, sep, func(part string) bool {
		out = append(out, part)
		return true
	})
	return out
}

// firstTypeListPart returns the first comma-separated generic argument
// without allocating the full split.
func firstTypeListPart(s string) string {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			depth++
		case '>':
			depth--
		case ',':
			if depth == 0 {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func typeBaseName(typ string) string {
	typ = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(typ), "?"))
	if i := strings.IndexAny(typ, "<[("); i >= 0 {
		return strings.TrimSpace(typ[:i])
	}
	return typ
}

func isKnownTypeName(name string, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	// Namespaced type names (ns.Type) resolve by their final segment.
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	if builtinTypeNames[name] {
		return true
	}
	if _, ok := aliases[name]; ok {
		return true
	}
	_, ok := schemas[name]
	return ok
}

// typeExprKnown reports whether every name in a type expression resolves.
// nextTypePart returns the next sep-separated part at bracket depth zero
// starting at start, plus the offset to resume from (-1 when done).
func nextTypePart(s string, sep byte, start int) (string, int) {
	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '<', '[', '(':
			depth++
		case '>', ']', ')':
			depth--
		default:
			if s[i] == sep && depth == 0 {
				return strings.TrimSpace(s[start:i]), i + 1
			}
		}
	}
	return strings.TrimSpace(s[start:]), -1
}

func typeExprKnown(typ string, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return true
	}
	for start := 0; start >= 0; {
		var part string
		part, start = nextTypePart(typ, '|', start)
		var seen map[string]bool
		if !typePartKnown(part, schemas, aliases, &seen) {
			return false
		}
	}
	return true
}

func typePartKnown(typ string, schemas map[string]*SchemaDecl, aliases map[string]string, seen *map[string]bool) bool {
	typ = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(typ), "?"))
	if typ == "" {
		return false
	}
	base := typeBaseName(typ)
	if !isKnownTypeName(base, schemas, aliases) {
		return false
	}
	if inner := genericInner(typ); inner != "" {
		for start := 0; start >= 0; {
			var part string
			part, start = nextTypePart(inner, ',', start)
			for astart := 0; astart >= 0; {
				var alt string
				alt, astart = nextTypePart(part, '|', astart)
				if !typePartKnown(alt, schemas, aliases, seen) {
					return false
				}
			}
		}
	}
	if target, ok := aliases[base]; ok && !(*seen)[base] {
		if *seen == nil {
			*seen = map[string]bool{}
		}
		(*seen)[base] = true
		return typeExprKnown(target, schemas, aliases)
	}
	return true
}

func didYouMeanType(name string, schemas map[string]*SchemaDecl, aliases map[string]string) string {
	best, bestDist := "", 3 // only suggest within edit distance 2
	consider := func(candidate string) {
		d := editDistance(strings.ToLower(name), strings.ToLower(candidate))
		if d < bestDist || d == bestDist && candidate < best {
			best, bestDist = candidate, d
		}
	}
	for candidate := range builtinTypeNames {
		consider(candidate)
	}
	for candidate := range aliases {
		consider(candidate)
	}
	for candidate := range schemas {
		consider(candidate)
	}
	if bestDist <= 2 {
		return best
	}
	return ""
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			cur[j] = min3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

func min3(a, b, c int) int {
	if a < b {
		if a < c {
			return a
		}
		return c
	}
	if b < c {
		return b
	}
	return c
}

// checkTypeExpr emits an unknown-type diagnostic for every unresolved name in
// a type expression (union members and generic arguments included).
func checkTypeExpr(typ string, schemas map[string]*SchemaDecl, aliases map[string]string, span Span, context string, diags *[]Diagnostic) {
	checkTypeExprCtx(typ, schemas, aliases, "", span, context, "", "", diags)
}

// checkTypeExprCtx is checkTypeExpr with the diagnostic context built only
// when a diagnostic is emitted: context is ctxPrefix + quoted ctxName +
// ctxSuffix (or ctxPrefix alone when ctxName is empty). excludeAlias names
// one alias treated as unknown (self-reference checks) without copying the
// alias map.
func checkTypeExprCtx(typ string, schemas map[string]*SchemaDecl, aliases map[string]string, excludeAlias string, span Span, ctxPrefix, ctxName, ctxSuffix string, diags *[]Diagnostic) {
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return
	}
	for start := 0; start >= 0; {
		var part string
		part, start = nextTypePart(typ, '|', start)
		part = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(part), "?"))
		if part == "" {
			continue
		}
		base := typeBaseName(part)
		known := isKnownTypeName(base, schemas, aliases)
		if known && excludeAlias != "" {
			name := base
			if i := strings.LastIndexByte(name, '.'); i >= 0 {
				name = name[i+1:]
			}
			if name == excludeAlias && !builtinTypeNames[name] {
				if _, isSchema := schemas[name]; !isSchema {
					known = false
				}
			}
		}
		if !known {
			context := ctxPrefix
			if ctxName != "" {
				context += " \"" + ctxName + "\"" + ctxSuffix
			}
			msg := fmt.Sprintf("unknown type %q in %s", base, context)
			if suggestion := didYouMeanType(base, schemas, aliases); suggestion != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", suggestion)
			}
			*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeUnknownType, Message: msg, Span: span})
			continue
		}
		if inner := genericInner(part); inner != "" {
			for istart := 0; istart >= 0; {
				var arg string
				arg, istart = nextTypePart(inner, ',', istart)
				checkTypeExprCtx(arg, schemas, aliases, excludeAlias, span, ctxPrefix, ctxName, ctxSuffix, diags)
			}
		}
	}
}

// validateDeclaredTypes checks every declared type in the document: schema
// field types and composition references, parameter types and type aliases.
func validateDeclaredTypes(schemas map[string]*SchemaDecl, aliases map[string]string, params []*ParamDecl, typeDecls []*TypeDecl, diags *[]Diagnostic) {
	if len(schemas) <= 1 {
		for _, decl := range schemas {
			validateSchemaFieldTypes(decl.Fields, schemas, aliases, diags)
		}
	} else {
		// Sorted iteration keeps diagnostics deterministic before final
		// sorting and makes duplicate reports stable.
		names := make([]string, 0, len(schemas))
		for name := range schemas {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			validateSchemaFieldTypes(schemas[name].Fields, schemas, aliases, diags)
		}
	}
	for _, p := range params {
		checkTypeExprCtx(p.Type, schemas, aliases, "", p.Span, "parameter", p.Name, "", diags)
	}
	for _, td := range typeDecls {
		if typeBaseName(td.Type) == td.Name {
			*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeCyclicReference, Message: fmt.Sprintf("cyclic type alias %q", td.Name), Span: td.Span})
			continue
		}
		// An alias may reference itself only through a schema; a direct
		// self-reference is a cycle.
		checkTypeExprCtx(td.Type, schemas, aliases, td.Name, td.Span, "type", td.Name, "", diags)
	}
}

func validateSchemaFieldTypes(fields []SchemaField, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	for _, f := range fields {
		if f.Type == "" && f.Ref == "" && f.Items == "" && len(f.PrefixItems) == 0 &&
			f.Contains == "" && len(f.AllOf) == 0 && len(f.AnyOf) == 0 && len(f.OneOf) == 0 &&
			f.Not == "" && f.If == "" && f.Then == "" && f.Else == "" {
			validateSchemaFieldTypes(f.Fields, schemas, aliases, diags)
			continue
		}
		checkTypeExprCtx(f.Type, schemas, aliases, "", f.Span, "schema field", f.Name, "", diags)
		if f.Ref != "" {
			checkTypeExprCtx(f.Ref, schemas, aliases, "", f.Span, "schema field", f.Name, " ref", diags)
		}
		if f.Items != "" {
			checkTypeExprCtx(f.Items, schemas, aliases, "", f.Span, "schema field", f.Name, " items", diags)
		}
		for _, t := range f.PrefixItems {
			checkTypeExprCtx(t, schemas, aliases, "", f.Span, "schema field", f.Name, " prefix_items", diags)
		}
		if f.Contains != "" {
			checkTypeExprCtx(f.Contains, schemas, aliases, "", f.Span, "schema field", f.Name, " contains", diags)
		}
		for _, t := range f.AllOf {
			checkTypeExprCtx(t, schemas, aliases, "", f.Span, "schema field", f.Name, " composition", diags)
		}
		for _, t := range f.AnyOf {
			checkTypeExprCtx(t, schemas, aliases, "", f.Span, "schema field", f.Name, " composition", diags)
		}
		for _, t := range f.OneOf {
			checkTypeExprCtx(t, schemas, aliases, "", f.Span, "schema field", f.Name, " composition", diags)
		}
		if f.Not != "" {
			checkTypeExprCtx(f.Not, schemas, aliases, "", f.Span, "schema field", f.Name, " conditional", diags)
		}
		if f.If != "" {
			checkTypeExprCtx(f.If, schemas, aliases, "", f.Span, "schema field", f.Name, " conditional", diags)
		}
		if f.Then != "" {
			checkTypeExprCtx(f.Then, schemas, aliases, "", f.Span, "schema field", f.Name, " conditional", diags)
		}
		if f.Else != "" {
			checkTypeExprCtx(f.Else, schemas, aliases, "", f.Span, "schema field", f.Name, " conditional", diags)
		}
		validateSchemaFieldTypes(f.Fields, schemas, aliases, diags)
	}
}

// schemaValidationCache builds each schema's validation map once per
// Validate run instead of once per block. The named-schema registry and
// alias types are attached only when a field type actually references a
// non-builtin name; building them for builtin-only schemas was pure waste.
type schemaValidationCache struct {
	maps     map[*SchemaDecl]map[string]any
	registry map[string]any
	types    map[string]string
	schemas  map[string]*SchemaDecl
	aliases  map[string]string
}

func newSchemaValidationCache(schemas map[string]*SchemaDecl, aliases map[string]string) *schemaValidationCache {
	return &schemaValidationCache{schemas: schemas, aliases: aliases}
}

func (c *schemaValidationCache) schemaMap(schema *SchemaDecl) map[string]any {
	if m, ok := c.maps[schema]; ok {
		return m
	}
	m := schemaDeclValidationMap(schema)
	if c.maps == nil {
		c.maps = map[*SchemaDecl]map[string]any{}
	}
	c.maps[schema] = m
	if schemaNeedsRegistry(schema, c.schemas, c.aliases) {
		if c.registry == nil && len(c.schemas) > 0 {
			c.registry = make(map[string]any, len(c.schemas))
			for name, decl := range c.schemas {
				c.registry[name] = c.schemaMap(decl)
			}
		}
		if c.registry != nil {
			m["schemas"] = c.registry
		}
		if len(c.aliases) > 0 {
			m["types"] = c.aliases
		}
	}
	return m
}

// schemaNeedsRegistry reports whether any field type in the schema names a
// schema or alias (so runtime validation needs the registry/types maps).
func schemaNeedsRegistry(schema *SchemaDecl, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	return fieldsNeedRegistry(schema.Fields, schemas, aliases)
}

func fieldsNeedRegistry(fields []SchemaField, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	for _, f := range fields {
		if typeNeedsRegistry(f.Type, schemas, aliases) || typeNeedsRegistry(f.Ref, schemas, aliases) ||
			typeNeedsRegistry(f.Items, schemas, aliases) || typeNeedsRegistry(f.Contains, schemas, aliases) ||
			typeNeedsRegistry(f.Not, schemas, aliases) || typeNeedsRegistry(f.If, schemas, aliases) ||
			typeNeedsRegistry(f.Then, schemas, aliases) || typeNeedsRegistry(f.Else, schemas, aliases) {
			return true
		}
		for _, typ := range f.PrefixItems {
			if typeNeedsRegistry(typ, schemas, aliases) {
				return true
			}
		}
		for _, typ := range f.AllOf {
			if typeNeedsRegistry(typ, schemas, aliases) {
				return true
			}
		}
		for _, typ := range f.AnyOf {
			if typeNeedsRegistry(typ, schemas, aliases) {
				return true
			}
		}
		for _, typ := range f.OneOf {
			if typeNeedsRegistry(typ, schemas, aliases) {
				return true
			}
		}
		if fieldsNeedRegistry(f.Fields, schemas, aliases) {
			return true
		}
	}
	return false
}

func typeNeedsRegistry(typ string, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	if typ == "" {
		return false
	}
	for start := 0; start >= 0; {
		var part string
		part, start = nextTypePart(typ, '|', start)
		base := typeBaseName(part)
		if i := strings.LastIndexByte(base, '.'); i >= 0 {
			base = base[i+1:]
		}
		if _, ok := schemas[base]; ok {
			return true
		}
		if _, ok := aliases[base]; ok {
			return true
		}
		if inner := genericInner(part); inner != "" && typeNeedsRegistry(inner, schemas, aliases) {
			return true
		}
	}
	return false
}

func validateSchemas(nodes []Node, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	if len(schemas) == 0 {
		return
	}
	validateSchemasCached(nodes, schemas, aliases, newSchemaValidationCache(schemas, aliases), diags)
}

func validateSchemasCached(nodes []Node, schemas map[string]*SchemaDecl, aliases map[string]string, cache *schemaValidationCache, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if schema := schemas[b.Type]; schema != nil {
			validateBlockAgainstSchemaCached(b, schema, schemas, aliases, cache, diags)
		}
		validateSchemasCached(b.Body, schemas, aliases, cache, diags)
	}
}

func validateBlockAgainstSchema(b *Block, schema *SchemaDecl, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	validateBlockAgainstSchemaCached(b, schema, schemas, aliases, newSchemaValidationCache(schemas, aliases), diags)
}

func validateBlockAgainstSchemaCached(b *Block, schema *SchemaDecl, schemas map[string]*SchemaDecl, aliases map[string]string, cache *schemaValidationCache, diags *[]Diagnostic) {
	for _, f := range schema.Fields {
		var v Value
		ok := false
		for _, n := range b.Body {
			if a, isAssign := n.(*Assignment); isAssign && a.Name == f.Name {
				v = a.Value
				ok = true
			}
		}
		if !ok {
			if blocks := matchingSchemaBlocksIn(b.Body, f.Name); len(blocks) > 0 {
				v = blocksToSchemaListValue(blocks)
				ok = true
			}
		}
		if !ok {
			if f.Required && f.Default == nil {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("%s %q missing required field %q", b.Type, b.ID, f.Name), Span: b.Span})
			}
			continue
		}
		if typeExprKnown(f.Type, schemas, aliases) && !typeMatchesIn(f.Type, v, schemas, aliases, 0) {
			*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeTypeMismatch, Message: fmt.Sprintf("field %q should be %s, got %s", f.Name, f.Type, v.Kind()), Span: v.GetSpan()})
		}
		if len(f.Enum) > 0 {
			found := false
			for _, ev := range f.Enum {
				if enumValueEqual(ev, v) {
					found = true
					break
				}
			}
			if !found {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("field %q value is not in enum", f.Name), Span: v.GetSpan()})
			}
		}
		validateSchemaConstraints(f, v, diags)
		if len(f.Fields) > 0 {
			if obj, isObj := v.(*Object); isObj {
				validateObjectAgainstFields(obj, f.Fields, schemas, aliases, diags)
			}
		}
	}
	if simpleSchemaForAST(schema, schemas, aliases) {
		if astDiags, ok := validateBlockSchemaAST(b, schema, schemas, aliases); ok {
			*diags = append(*diags, astDiags...)
			return
		}
	}
	validationMap := cache.schemaMap(schema)
	for _, d := range validateSchemaValueInternal(schema.Name, validationMap, blockValidationMap(b), schemas, aliases) {
		*diags = append(*diags, d)
	}
}

// enumValueEqual is reflect.DeepEqual on the interface forms, with a scalar
// fast path that avoids building list/object maps for literal enums.
func enumValueEqual(a, b Value) bool {
	la, aok := a.(*Literal)
	lb, bok := b.(*Literal)
	if aok && bok {
		return reflect.DeepEqual(la.Data, lb.Data)
	}
	return reflect.DeepEqual(a.ToInterface(false), b.ToInterface(false))
}

func matchingSchemaBlocksIn(nodes []Node, fieldName string) []*Block {
	var out []*Block
	for _, n := range nodes {
		if blk, ok := n.(*Block); ok && sameCollectionName(fieldName, blk.Type) {
			out = append(out, blk)
		}
	}
	return out
}

// simpleSchemaForAST reports whether the schema uses only features the
// AST-native validator replicates exactly. Anything richer (compositions,
// conditionals, refs, nested fields, closed schemas, cross-field rules,
// named-schema/alias types, options) takes the map-based path.
func simpleSchemaForAST(schema *SchemaDecl, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	if len(schema.Options) > 0 || schemaNeedsRegistry(schema, schemas, aliases) {
		return false
	}
	for _, f := range schema.Fields {
		if f.Ref != "" || f.Const != nil || len(f.PrefixItems) > 0 || f.Contains != "" ||
			len(f.AllOf) > 0 || len(f.AnyOf) > 0 || len(f.OneOf) > 0 ||
			f.Not != "" || f.If != "" || f.Then != "" || f.Else != "" ||
			f.PatternProperties != nil || f.DependentRequired != nil ||
			f.LTField != "" || f.LTEField != "" || f.GTField != "" || f.GTEField != "" || f.EqField != "" ||
			f.ClosedSet || f.AdditionalProperties != nil || f.MinProps != nil || f.MaxProps != nil ||
			len(f.Fields) > 0 || f.UniqueItems || strings.Contains(f.Name, ".") {
			return false
		}
	}
	return true
}

// validateBlockSchemaAST replicates ValidateSchemaValue diagnostics for a
// simple schema directly on the block AST, without building the schema
// validation map or the block validation map. It returns ok=false when a
// value shape needs the map path (child-block collections, wrapper values
// in container positions), in which case no diagnostics are produced here.
func validateBlockSchemaAST(b *Block, schema *SchemaDecl, schemas map[string]*SchemaDecl, aliases map[string]string) ([]Diagnostic, bool) {
	av := &astSchemaValidator{schemaName: schema.Name}
	for _, f := range schema.Fields {
		if f.Name == "" {
			continue
		}
		var v Value
		ok := false
		for _, n := range b.Body {
			if a, isAssign := n.(*Assignment); isAssign && a.Name == f.Name {
				v = a.Value
				ok = true
			}
		}
		if !ok {
			// Child-block collection fields take the map path.
			for _, n := range b.Body {
				if blk, isBlock := n.(*Block); isBlock && sameCollectionName(f.Name, blk.Type) {
					return nil, false
				}
			}
			if f.Required {
				av.add(f.Name, CodeMissingRequiredField, "is required")
			}
			continue
		}
		if isNullValue(v) {
			if f.Required && !f.Nullable {
				av.add(f.Name, CodeMissingRequiredField, "is required")
			}
			continue
		}
		if f.Type != "" {
			matched, supported := astTypeRefMatches(f.Type, v, schemas, aliases, 0)
			if !supported {
				return nil, false
			}
			if !matched {
				if typeExprKnown(f.Type, schemas, aliases) {
					av.add(f.Name, CodeTypeMismatch, fmt.Sprintf("should be %s", f.Type))
				} else {
					av.add(f.Name, CodeUnknownType, fmt.Sprintf("has unknown type %q", f.Type))
				}
				continue
			}
		}
		if len(f.Enum) > 0 {
			found := false
			for _, ev := range f.Enum {
				if enumLooseEqual(v, ev) {
					found = true
					break
				}
			}
			if !found {
				av.add(f.Name, CodeConstraintViolation, "is not in enum")
			}
		}
		// Number constraints on the converted value.
		if got, isNum := astNumericValue(v); isNum {
			if f.Min != nil {
				if min, ok := numericFloat(valueInterface(f.Min)); ok && got < min {
					av.add(f.Name, CodeConstraintViolation, "is below minimum")
				}
			}
			if f.Max != nil {
				if max, ok := numericFloat(valueInterface(f.Max)); ok && got > max {
					av.add(f.Name, CodeConstraintViolation, "is above maximum")
				}
			}
			if f.ExclusiveMin != nil {
				if min, ok := numericFloat(valueInterface(f.ExclusiveMin)); ok && got <= min {
					av.add(f.Name, CodeConstraintViolation, "must be greater than exclusive minimum")
				}
			}
			if f.ExclusiveMax != nil {
				if max, ok := numericFloat(valueInterface(f.ExclusiveMax)); ok && got >= max {
					av.add(f.Name, CodeConstraintViolation, "must be less than exclusive maximum")
				}
			}
			if f.MultipleOf != nil {
				if multiple, ok := numericFloat(valueInterface(f.MultipleOf)); ok && multiple != 0 {
					q := got / multiple
					if math.Abs(q-math.Round(q)) > 1e-9 {
						av.add(f.Name, CodeConstraintViolation, "is not a multiple of required value")
					}
				}
			}
		}
		// String constraints.
		if str, isStr := astStringValue(v); isStr {
			if f.MinLen != nil {
				if min, ok := intScalarValue(valueInterface(f.MinLen)); ok && len([]rune(str)) < min {
					av.add(f.Name, CodeConstraintViolation, "is shorter than minimum length")
				}
			}
			if f.MaxLen != nil {
				if max, ok := intScalarValue(valueInterface(f.MaxLen)); ok && len([]rune(str)) > max {
					av.add(f.Name, CodeConstraintViolation, "is longer than maximum length")
				}
			}
			if f.Pattern != "" {
				re, err := regexp.Compile(f.Pattern)
				if err != nil {
					av.add(f.Name, CodeConstraintViolation, fmt.Sprintf("has invalid pattern: %v", err))
				} else if !re.MatchString(str) {
					av.add(f.Name, CodeConstraintViolation, "does not match pattern")
				}
			}
			if f.Format != "" && !schemaFormatMatches(f.Format, str) {
				av.add(f.Name, CodeConstraintViolation, fmt.Sprintf("does not match format %s", f.Format))
			}
		}
		// List constraints.
		if list, isList := v.(*List); isList {
			if f.MinItems != nil {
				if min, ok := intScalarValue(valueInterface(f.MinItems)); ok && len(list.Items) < min {
					av.add(f.Name, CodeConstraintViolation, "has too few items")
				}
			}
			if f.MaxItems != nil {
				if max, ok := intScalarValue(valueInterface(f.MaxItems)); ok && len(list.Items) > max {
					av.add(f.Name, CodeConstraintViolation, "has too many items")
				}
			}
			if f.Items != "" {
				for i, item := range list.Items {
					matched, supported := astTypeRefMatches(f.Items, item, schemas, aliases, 0)
					if !supported {
						return nil, false
					}
					if !matched {
						path := fmt.Sprintf("%s[%d]", f.Name, i)
						if typeExprKnown(f.Items, schemas, aliases) {
							av.add(path, CodeTypeMismatch, fmt.Sprintf("should match %s", f.Items))
						} else {
							av.add(path, CodeUnknownType, fmt.Sprintf("has unknown type %q", f.Items))
						}
					}
				}
			}
		}
	}
	if len(av.diags) == 0 {
		return nil, true
	}
	return sortDiagnostics(applyDiagnosticCodes(av.diags)), true
}

type astSchemaValidator struct {
	schemaName string
	diags      []Diagnostic
}

func (av *astSchemaValidator) add(path, code, msg string) {
	av.diags = append(av.diags, Diagnostic{Severity: "error", Code: code, Message: fmt.Sprintf("schema %q value %q %s", av.schemaName, path, msg)})
}

func enumLooseEqual(v, ev Value) bool {
	if lit, ok := v.(*Literal); ok {
		if elit, ok := ev.(*Literal); ok {
			return equalLoose(lit.Data, elit.Data)
		}
	}
	return equalLoose(validationValue(v), valueInterface(ev))
}

func isNullValue(v Value) bool {
	lit, ok := v.(*Literal)
	return ok && lit.Data == nil
}

// astNumericValue mirrors numericFloat(validationValue(v)).
func astNumericValue(v Value) (float64, bool) {
	switch x := v.(type) {
	case *Literal:
		return numericFloat(x.Data)
	case *Reference:
		return numericFloat(x.Path)
	}
	return 0, false
}

// astStringValue mirrors validationValue(v).(string).
func astStringValue(v Value) (string, bool) {
	switch x := v.(type) {
	case *Literal:
		s, ok := x.Data.(string)
		return s, ok
	case *Reference:
		return x.Path, true
	}
	return "", false
}

// astTypeRefMatches mirrors schemaValidationContext.typeRefMatches on
// validationValue(v) for builtin-only type expressions. supported=false
// means the caller must use the map path.
func astTypeRefMatches(typ string, v Value, schemas map[string]*SchemaDecl, aliases map[string]string, depth int) (bool, bool) {
	if depth > 100 {
		return false, true
	}
	typ = strings.TrimSpace(typ)
	if typ == "" || typ == "any" {
		return true, true
	}
	for start := 0; start >= 0; {
		var alt string
		alt, start = nextTypePart(typ, '|', start)
		matched, supported := astTypePartMatches(alt, v, schemas, aliases, depth)
		if !supported {
			return false, false
		}
		if matched {
			return true, true
		}
	}
	return false, true
}

func astTypePartMatches(typ string, v Value, schemas map[string]*SchemaDecl, aliases map[string]string, depth int) (bool, bool) {
	typ = strings.TrimSpace(typ)
	if strings.HasSuffix(typ, "?") {
		if isNullValue(v) {
			return true, true
		}
		typ = strings.TrimSpace(strings.TrimSuffix(typ, "?"))
	}
	base := resolveBuiltinAlias(typeBaseName(typ))
	inner := genericInner(typ)
	switch base {
	case "list", "array", "set":
		if list, ok := v.(*List); ok {
			if inner == "" {
				return true, true
			}
			elem := firstTypeListPart(inner)
			for _, item := range list.Items {
				matched, supported := astTypeRefMatches(elem, item, schemas, aliases, depth+1)
				if !supported {
					return false, false
				}
				if !matched {
					return false, true
				}
			}
			return true, true
		}
		if obj, ok := v.(*Object); ok {
			// Set-expanded collection map, as in the runtime validator.
			if len(obj.Fields) == 0 {
				return false, true
			}
			for _, n := range obj.Fields {
				a, isAssign := n.(*Assignment)
				if !isAssign {
					return false, false
				}
				if a.Name == "use" || isNullValue(a.Value) {
					continue
				}
				if s, isStr := astStringValue(a.Value); isStr && s == "" {
					continue
				}
				return false, true
			}
			return true, true
		}
		return false, true
	case "map":
		obj, ok := v.(*Object)
		if !ok {
			if _, isMap := v.(*Condition); isMap {
				return false, false
			}
			if _, isMap := v.(*Call); isMap {
				return false, false
			}
			if _, isMap := v.(*Expr); isMap {
				return false, false
			}
			return false, true
		}
		if inner == "" {
			return true, true
		}
		parts := splitTypeList(inner)
		if len(parts) != 2 {
			return false, true
		}
		for _, n := range obj.Fields {
			a, isAssign := n.(*Assignment)
			if !isAssign {
				return false, false
			}
			keyLit := &Literal{Type: "string", Data: a.Name}
			matched, supported := astTypeRefMatches(parts[0], keyLit, schemas, aliases, depth+1)
			if !supported {
				return false, false
			}
			if !matched {
				return false, true
			}
			matched, supported = astTypeRefMatches(parts[1], a.Value, schemas, aliases, depth+1)
			if !supported {
				return false, false
			}
			if !matched {
				return false, true
			}
		}
		return true, true
	case "tuple":
		list, ok := v.(*List)
		if !ok {
			return false, true
		}
		if inner == "" {
			return true, true
		}
		parts := splitTypeList(inner)
		if len(parts) != len(list.Items) {
			return false, true
		}
		for i, part := range parts {
			matched, supported := astTypeRefMatches(part, list.Items[i], schemas, aliases, depth+1)
			if !supported {
				return false, false
			}
			if !matched {
				return false, true
			}
		}
		return true, true
	}
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		base = base[i+1:]
	}
	if !builtinTypeNames[base] {
		return false, true
	}
	switch base {
	case "any", "expression", "enum":
		return true, true
	case "int", "integer":
		if lit, ok := v.(*Literal); ok {
			_, ok := intScalarValue(lit.Data)
			return ok, true
		}
		if ref, ok := v.(*Reference); ok {
			_, ok := intScalarValue(ref.Path)
			return ok, true
		}
		return false, true
	case "float", "number", "decimal", "money":
		_, ok := astNumericValue(v)
		return ok, true
	case "bool", "boolean":
		lit, ok := v.(*Literal)
		if !ok {
			return false, true
		}
		_, isBool := lit.Data.(bool)
		return isBool, true
	case "object", "block":
		switch v.(type) {
		case *Object, *Condition, *Call, *Expr:
			return true, true
		}
		return false, true
	case "null":
		return isNullValue(v), true
	}
	// String-shaped builtins, including typed wrappers {"$duration": "5s"}.
	if _, isStr := astStringValue(v); isStr {
		return true, true
	}
	switch x := v.(type) {
	case *Call:
		if schemaWrapperCall(x.Name) {
			return x.Name == base, true
		}
		return false, true
	case *Expr:
		return base == "expr", true
	case *Object:
		for _, n := range x.Fields {
			if a, ok := n.(*Assignment); ok && a.Name == "$"+base {
				return true, true
			}
		}
		return false, true
	}
	return false, true
}

func schemaDeclValidationMap(schema *SchemaDecl) map[string]any {
	fields := make([]map[string]any, 0, len(schema.Fields))
	for _, f := range schema.Fields {
		fields = append(fields, schemaFieldValidationMap(f))
	}
	m := map[string]any{"fields": fields}
	if len(schema.Options) > 0 {
		options := map[string]any{}
		for key, value := range schema.Options {
			options[key] = valueInterface(value)
		}
		m["options"] = options
	}
	return m
}

func schemaFieldValidationMap(f SchemaField) map[string]any {
	count := 3
	if f.Ref != "" {
		count++
	}
	if f.Const != nil {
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
	if len(f.PrefixItems) > 0 {
		count++
	}
	if f.Contains != "" {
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
	for _, v := range []Value{f.Min, f.Max, f.ExclusiveMin, f.ExclusiveMax, f.MultipleOf, f.MinLen, f.MaxLen, f.MinItems, f.MaxItems, f.MinProps, f.MaxProps, f.PatternProperties, f.DependentRequired} {
		if v != nil {
			count++
		}
	}
	for _, str := range []string{f.Pattern, f.Format, f.LTField, f.LTEField, f.GTField, f.GTEField, f.EqField, f.Not, f.If, f.Then, f.Else} {
		if str != "" {
			count++
		}
	}
	for _, group := range [][]string{f.AllOf, f.AnyOf, f.OneOf} {
		if len(group) > 0 {
			count++
		}
	}
	m := make(map[string]any, count)
	m["name"] = boxedString(f.Name)
	m["type"] = boxedString(f.Type)
	m["required"] = boxedBool(f.Required)
	if f.Ref != "" {
		m["ref"] = boxedString(f.Ref)
	}
	if f.Const != nil {
		m["const"] = valueInterface(f.Const)
	}
	if len(f.Enum) > 0 {
		vals := make([]any, 0, len(f.Enum))
		for _, v := range f.Enum {
			vals = append(vals, valueInterface(v))
		}
		m["enum"] = vals
	}
	if len(f.Fields) > 0 {
		children := make([]map[string]any, 0, len(f.Fields))
		for _, child := range f.Fields {
			children = append(children, schemaFieldValidationMap(child))
		}
		m["fields"] = children
	}
	if f.Items != "" {
		m["items"] = boxedString(f.Items)
	}
	if len(f.PrefixItems) > 0 {
		m["prefix_items"] = append([]string(nil), f.PrefixItems...)
	}
	if f.Contains != "" {
		m["contains"] = boxedString(f.Contains)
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
		m["min"] = valueInterface(f.Min)
	}
	if f.Max != nil {
		m["max"] = valueInterface(f.Max)
	}
	if f.ExclusiveMin != nil {
		m["exclusive_min"] = valueInterface(f.ExclusiveMin)
	}
	if f.ExclusiveMax != nil {
		m["exclusive_max"] = valueInterface(f.ExclusiveMax)
	}
	if f.MultipleOf != nil {
		m["multiple_of"] = valueInterface(f.MultipleOf)
	}
	if f.MinLen != nil {
		m["min_len"] = valueInterface(f.MinLen)
	}
	if f.MaxLen != nil {
		m["max_len"] = valueInterface(f.MaxLen)
	}
	if f.MinItems != nil {
		m["min_items"] = valueInterface(f.MinItems)
	}
	if f.MaxItems != nil {
		m["max_items"] = valueInterface(f.MaxItems)
	}
	if f.MinProps != nil {
		m["min_props"] = valueInterface(f.MinProps)
	}
	if f.MaxProps != nil {
		m["max_props"] = valueInterface(f.MaxProps)
	}
	if f.Pattern != "" {
		m["pattern"] = boxedString(f.Pattern)
	}
	if f.Format != "" {
		m["format"] = boxedString(f.Format)
	}
	if f.PatternProperties != nil {
		m["pattern_properties"] = valueInterface(f.PatternProperties)
	}
	if f.DependentRequired != nil {
		m["dependent_required"] = valueInterface(f.DependentRequired)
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
	return m
}

func blockValidationMap(b *Block) map[string]any {
	out := make(map[string]any, len(b.Body))
	for _, n := range b.Body {
		switch x := n.(type) {
		case *Assignment:
			out[x.Name] = validationValue(x.Value)
		case *Block:
			block := map[string]any{"type": x.Type, "body": blockValidationMap(x)}
			if x.ID != "" {
				block["id"] = x.ID
			}
			out[x.Type] = appendBlock(out[x.Type], block)
			plural := pluralName(x.Type)
			if plural != x.Type {
				out[plural] = appendBlock(out[plural], block)
			}
		}
	}
	return out
}

func matchingSchemaBlocks(blocks map[string][]*Block, fieldName string) []*Block {
	for name, xs := range blocks {
		if sameCollectionName(fieldName, name) {
			return xs
		}
	}
	return nil
}

func blocksToSchemaListValue(blocks []*Block) Value {
	items := make([]Value, 0, len(blocks))
	for _, b := range blocks {
		fields := make([]Node, 0, len(b.Body)+1)
		if b.ID != "" {
			fields = append(fields, &Assignment{Name: "id", Value: &Literal{Type: "string", Data: b.ID, Span: b.Span}, Span: b.Span})
		}
		fields = append(fields, b.Body...)
		items = append(items, &Object{Fields: fields, Span: b.Span})
	}
	return &List{Items: items}
}

func validationValue(v Value) any {
	if ref, ok := v.(*Reference); ok {
		return ref.Path
	}
	if call, ok := v.(*Call); ok && schemaWrapperCall(call.Name) && len(call.Args) == 1 {
		return map[string]any{"$" + call.Name: validationValue(call.Args[0])}
	}
	if obj, ok := v.(*Object); ok {
		out := make(map[string]any, len(obj.Fields))
		for _, n := range obj.Fields {
			if a, ok := n.(*Assignment); ok {
				out[a.Name] = validationValue(a.Value)
			}
		}
		return out
	}
	return valueInterface(v)
}

func schemaWrapperCall(name string) bool {
	switch name {
	case "regex", "cidr", "duration", "ip", "url", "email", "bytes":
		return true
	default:
		return false
	}
}

func validateObjectAgainstFields(obj *Object, schemaFields []SchemaField, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	fields := map[string]Value{}
	for _, n := range obj.Fields {
		if a, ok := n.(*Assignment); ok {
			fields[a.Name] = a.Value
		}
	}
	for _, f := range schemaFields {
		v, ok := fields[f.Name]
		if !ok {
			if f.Required && f.Default == nil {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("nested field %q missing required field %q", obj.Kind(), f.Name), Span: obj.Span})
			}
			continue
		}
		if typeExprKnown(f.Type, schemas, aliases) && !typeMatchesIn(f.Type, v, schemas, aliases, 0) {
			*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeTypeMismatch, Message: fmt.Sprintf("field %q should be %s, got %s", f.Name, f.Type, v.Kind()), Span: v.GetSpan()})
		}
		validateSchemaConstraints(f, v, diags)
		if len(f.Fields) > 0 {
			if child, ok := v.(*Object); ok {
				validateObjectAgainstFields(child, f.Fields, schemas, aliases, diags)
			}
		}
	}
}

func validateSchemaConstraints(f SchemaField, v Value, diags *[]Diagnostic) {
	if f.Pattern != "" {
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("schema field %q has invalid pattern: %v", f.Name, err), Span: f.Span})
		} else if !re.MatchString(literalScalar(v)) {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("field %q does not match pattern", f.Name), Span: v.GetSpan()})
		}
	}
	if f.Min != nil || f.Max != nil {
		got, ok := numericFloat(valueInterface(v))
		if !ok {
			return
		}
		if f.Min != nil {
			if min, ok := numericFloat(valueInterface(f.Min)); ok && got < min {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("field %q is below minimum", f.Name), Span: v.GetSpan()})
			}
		}
		if f.Max != nil {
			if max, ok := numericFloat(valueInterface(f.Max)); ok && got > max {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("field %q is above maximum", f.Name), Span: v.GetSpan()})
			}
		}
	}
}

func valueInterface(v Value) any {
	if v == nil {
		return nil
	}
	return v.ToInterface(false)
}

func typeMatches(want string, v Value) bool {
	return typeMatchesIn(want, v, nil, nil, 0)
}

// typeMatchesIn checks a value against a type expression: unions, optionals,
// generic list/set/map/tuple element types, aliases and named schemas.
// Unknown type names do not match (validateDeclaredTypes reports them).
func typeMatchesIn(want string, v Value, schemas map[string]*SchemaDecl, aliases map[string]string, depth int) bool {
	if depth > 100 {
		return false
	}
	want = strings.TrimSpace(want)
	if want == "" {
		return true
	}
	// References, expressions and calls are resolved later; their type is
	// not known statically here.
	switch v.(type) {
	case *Reference, *Expr, *Call:
		// A wrapper call such as duration("5s") does carry its type.
		if c, ok := v.(*Call); ok && resolveBuiltinAlias(typeBaseName(want)) == c.Name {
			return true
		}
		if _, isRef := v.(*Reference); isRef {
			return true
		}
		if _, isExpr := v.(*Expr); isExpr {
			return true
		}
		return true
	}
	for start := 0; start >= 0; {
		var alt string
		alt, start = nextTypePart(want, '|', start)
		if typePartMatches(alt, v, schemas, aliases, depth) {
			return true
		}
	}
	return false
}

func typePartMatches(want string, v Value, schemas map[string]*SchemaDecl, aliases map[string]string, depth int) bool {
	want = strings.TrimSpace(want)
	if strings.HasSuffix(want, "?") {
		if v.Kind() == "null" {
			return true
		}
		want = strings.TrimSpace(strings.TrimSuffix(want, "?"))
	}
	base := resolveBuiltinAlias(typeBaseName(want))
	inner := genericInner(want)
	switch base {
	case "list", "array", "set":
		l, ok := v.(*List)
		if !ok {
			return isSetExpandedCollection(v)
		}
		if inner == "" {
			return true
		}
		elem := firstTypeListPart(inner)
		for _, item := range l.Items {
			if !typeMatchesIn(elem, item, schemas, aliases, depth+1) {
				return false
			}
		}
		return true
	case "map":
		obj, ok := v.(*Object)
		if !ok {
			return false
		}
		if inner == "" {
			return true
		}
		parts := splitTypeList(inner)
		if len(parts) != 2 {
			return false
		}
		for _, n := range obj.Fields {
			if a, ok := n.(*Assignment); ok {
				if !typeMatchesIn(parts[0], &Literal{Type: "string", Data: a.Name}, schemas, aliases, depth+1) {
					return false
				}
				if !typeMatchesIn(parts[1], a.Value, schemas, aliases, depth+1) {
					return false
				}
			}
		}
		return true
	case "tuple":
		l, ok := v.(*List)
		if !ok {
			return false
		}
		if inner == "" {
			return true
		}
		parts := splitTypeList(inner)
		if len(parts) != len(l.Items) {
			return false
		}
		for i, part := range parts {
			if !typeMatchesIn(part, l.Items[i], schemas, aliases, depth+1) {
				return false
			}
		}
		return true
	}
	if target, ok := aliases[base]; ok {
		return typeMatchesIn(target, v, schemas, aliases, depth+1)
	}
	if schema, ok := schemas[base]; ok {
		obj, isObj := v.(*Object)
		if !isObj {
			return false
		}
		var diags []Diagnostic
		validateObjectAgainstFields(obj, schema.Fields, schemas, aliases, &diags)
		return len(diags) == 0
	}
	switch base {
	case "any", "expression", "enum":
		return true
	case "string", "identifier":
		return v.Kind() == "string" || v.Kind() == "identifier" || v.Kind() == "reference"
	case "int", "integer":
		return v.Kind() == "int"
	case "float", "number", "decimal", "money":
		return v.Kind() == "int" || v.Kind() == "float"
	case "bool", "boolean":
		return v.Kind() == "bool"
	case "duration", "bytes", "date", "datetime", "time", "regex", "cidr", "url", "email", "ip", "uuid", "null":
		if c, ok := v.(*Call); ok && c.Name == base {
			return true
		}
		if base == "url" || base == "email" || base == "uuid" || base == "ip" || base == "regex" || base == "cidr" {
			// These are string-shaped values in BCL documents.
			return v.Kind() == "string" || v.Kind() == base
		}
		return v.Kind() == base
	case "object", "block":
		return v.Kind() == "object"
	default:
		return false
	}
}

// isSetExpandedCollection recognizes a brace collection that mixes bare values
// with a reusable set expansion, such as actions { read; use set("writes") }.
// blockValue retains that mixed form as an object, but it is a list at the schema
// boundary.
func isSetExpandedCollection(v Value) bool {
	obj, ok := v.(*Object)
	if !ok || len(obj.Fields) == 0 {
		return false
	}
	for _, node := range obj.Fields {
		a, ok := node.(*Assignment)
		if !ok {
			return false
		}
		if ref, ok := a.Value.(*Reference); ok && ref.Path == "" {
			continue
		}
		call, ok := a.Value.(*Call)
		if !ok || a.Name != "use" || call.Name != "set" || len(call.Args) != 1 {
			return false
		}
	}
	return true
}

func resolveAlias(s string, aliases map[string]string) string {
	var seen map[string]bool
	for aliases != nil && !seen[s] {
		v, ok := aliases[s]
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

func resolveBuiltinAlias(s string) string {
	switch s {
	case "Action", "TenantID", "Permission":
		return "string"
	default:
		return s
	}
}

func genericInner(s string) string {
	start := strings.IndexByte(s, '<')
	end := strings.LastIndexByte(s, '>')
	if start < 0 || end <= start {
		return ""
	}
	return s[start+1 : end]
}

func splitTypeList(s string) []string {
	out := make([]string, 0, strings.Count(s, ",")+1)
	depth := 0
	start := 0
	for i, r := range s {
		switch r {
		case '<':
			depth++
		case '>':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

func validateReferences(blocks map[string]*Block, refs map[string][]Span, diags *[]Diagnostic) {
	blockTypes := map[string]bool{}
	for key := range blocks {
		if root, _, ok := strings.Cut(key, "."); ok {
			blockTypes[root] = true
		}
	}
	for ref, spans := range refs {
		root, _, dotted := strings.Cut(ref, ".")
		if ref == "" || !dotted || !blockTypes[root] || blocks[ref] != nil || hasBlockPathPrefix(blocks, ref) {
			continue
		}
		seen := map[string]bool{}
		for _, sp := range spans {
			key := fmt.Sprintf("%d:%d:%d:%d", sp.Start.Line, sp.Start.Column, sp.End.Line, sp.End.Column)
			if seen[key] {
				continue
			}
			seen[key] = true
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unknown reference %q", ref), Span: sp})
		}
	}
}

func hasBlockPathPrefix(blocks map[string]*Block, ref string) bool {
	parts := strings.Split(ref, ".")
	if len(parts) < 3 {
		return false
	}
	for i := len(parts) - 1; i >= 2; i-- {
		if blocks[strings.Join(parts[:i], ".")] != nil {
			return true
		}
	}
	return false
}

func validateCycles(blocks map[string]*Block, _ map[string][]Span, diags *[]Diagnostic) {
	graph := map[string][]string{}
	// A block's references include everything its nested blocks reference, so the
	// subtree result is memoized and reused by ancestors. Recomputing it per block
	// re-walked the same nodes once per enclosing level, which is quadratic on a
	// deeply nested document.
	subtreeRefs := map[*Block]map[string]bool{}
	var dummy []Diagnostic
	var refsOf func(*Block) map[string]bool
	refsOf = func(b *Block) map[string]bool {
		if cached, ok := subtreeRefs[b]; ok {
			return cached
		}
		out := map[string]bool{}
		subtreeRefs[b] = out // guards against a cyclic block graph revisiting b
		for _, n := range b.Body {
			switch x := n.(type) {
			case *Assignment:
				localRefs := map[string][]Span{}
				validateValueAdvanced(x.Value, &dummy, &localRefs, map[string]int{}, map[string]int{})
				for ref := range localRefs {
					out[ref] = true
				}
			case *Block:
				for ref := range refsOf(x) {
					out[ref] = true
				}
			}
		}
		return out
	}
	for id, b := range blocks {
		for ref := range refsOf(b) {
			if blocks[ref] != nil {
				graph[id] = append(graph[id], ref)
			}
		}
	}
	visiting := map[string]bool{}
	visited := map[string]bool{}
	var dfs func(string) bool
	dfs = func(n string) bool {
		if visiting[n] {
			return true
		}
		if visited[n] {
			return false
		}
		visiting[n] = true
		for _, next := range graph[n] {
			if dfs(next) {
				return true
			}
		}
		visiting[n] = false
		visited[n] = true
		return false
	}
	for id, b := range blocks {
		if dfs(id) {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("cyclic reference involving %s", id), Span: b.Span})
			return
		}
	}
}

type usageSet struct {
	consts map[string]Span
	sets   map[string]Span
}

type usageCount struct {
	consts map[string]int
	sets   map[string]int
}

func declarationUsage(doc *Document) (usageSet, usageCount) {
	decls := usageSet{consts: map[string]Span{}, sets: map[string]Span{}}
	uses := usageCount{consts: map[string]int{}, sets: map[string]int{}}
	var collectDecls func([]Node)
	collectDecls = func(nodes []Node) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *ConstDecl:
				decls.consts[x.Name] = x.Span
			case *Block:
				if x.Type == "set" && x.ID != "" {
					decls.sets[x.ID] = x.Span
				}
				collectDecls(x.Body)
			case *Assignment:
				if o, ok := x.Value.(*Object); ok {
					collectDecls(o.Fields)
				}
			}
		}
	}
	var countUses func([]Node)
	countUses = func(nodes []Node) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *ConstDecl:
				countDeclarationValueUsage(x.Value, decls, uses)
			case *Block:
				countUses(x.Body)
			case *Assignment:
				countDeclarationValueUsage(x.Value, decls, uses)
			}
		}
	}
	collectDecls(doc.Items)
	countUses(doc.Items)
	return decls, uses
}

func countDeclarationValueUsage(v Value, decls usageSet, uses usageCount) {
	validateValueAdvanced(v, &[]Diagnostic{}, nil, uses.consts, uses.sets)
	countExprConstUsage(v, decls.consts, uses.consts)
}

func countExprConstUsage(v Value, consts map[string]Span, uses map[string]int) {
	switch x := v.(type) {
	case *Expr:
		for _, name := range exprIdentifierNames(x.Raw) {
			if _, ok := consts[name]; ok {
				uses[name]++
			}
		}
	case *List:
		for _, item := range x.Items {
			countExprConstUsage(item, consts, uses)
		}
	case *Object:
		for _, item := range x.Fields {
			if a, ok := item.(*Assignment); ok {
				countExprConstUsage(a.Value, consts, uses)
			}
		}
	case *Call:
		for _, arg := range x.Args {
			countExprConstUsage(arg, consts, uses)
		}
	case *Condition:
		for _, child := range x.Children {
			countExprConstUsage(child, consts, uses)
		}
		if x.Expr != nil {
			countExprConstUsage(x.Expr, consts, uses)
		}
	}
}

func exprIdentifierNames(raw string) []string {
	toks, err := exprTokens(raw)
	if err != nil {
		return nil
	}
	var names []string
	for _, tok := range toks {
		if tok.kind == tokIdent && !isExprOperator(tok.text) && !isKeyword(strings.ToLower(tok.text)) {
			names = append(names, tok.text)
		}
	}
	return names
}

// documentEdition returns the edition declared by `bcl { edition N }`, or 0.
func documentEdition(doc *Document) int {
	if doc == nil {
		return 0
	}
	for _, n := range doc.Items {
		b, ok := n.(*Block)
		if !ok || b.Type != "bcl" {
			continue
		}
		for _, item := range b.Body {
			a, ok := item.(*Assignment)
			if !ok || a.Name != "edition" {
				continue
			}
			if lit, ok := a.Value.(*Literal); ok {
				switch v := lit.Data.(type) {
				case int64:
					return int(v)
				case int:
					return v
				case float64:
					return int(v)
				case string:
					var edition int
					if _, err := fmt.Sscanf(v, "%d", &edition); err == nil {
						return edition
					}
				}
			}
		}
	}
	return 0
}

// validateUnknownFunctionCalls diagnoses calls to functions that are neither
// builtins, document constructs, user fn declarations, nor host-registered
// EvalFunctions. It runs in strict mode and edition 2 documents, where a
// typo'd function name must not silently become a $call marker.
func validateUnknownFunctionCalls(nodes []Node, fnNames map[string]bool, opts *Options, diags *[]Diagnostic) {
	known := func(name string) bool {
		if fnNames[name] || isKnownDocumentCall(name) {
			return true
		}
		return opts != nil && opts.EvalFunctions[name] != nil
	}
	var walkValue func(v Value)
	var walkNodes func(nodes []Node)
	checkExpr := func(raw string, span Span) {
		if !strings.Contains(raw, "(") {
			return
		}
		toks, err := exprTokens(raw)
		if err != nil {
			return
		}
		for i, t := range toks {
			if t.kind != tokIdent || i+1 >= len(toks) {
				continue
			}
			if i > 0 && toks[i-1].kind == tokDot {
				continue // dotted segment, checked at the head
			}
			name := t.text
			j := i + 1
			for j+1 < len(toks) && toks[j].kind == tokDot && toks[j+1].kind == tokIdent {
				name += "." + toks[j+1].text
				j += 2
			}
			if j >= len(toks) || toks[j].kind != tokLParen {
				continue
			}
			switch name {
			case "match", "case", "for", "if", "let":
				continue
			}
			if isExprOperator(name) {
				continue // word operator with a tuple operand: x IN (1, 2)
			}
			if !known(name) {
				*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("unknown function %q", name), Span: span})
			}
		}
	}
	walkValue = func(v Value) {
		switch x := v.(type) {
		case *Expr:
			if !isCommandStatement(leadingIdentifier(x.Raw)) {
				checkExpr(x.Raw, x.Span)
			}
		case *Call:
			if !known(x.Name) {
				*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeUnknownReference, Message: fmt.Sprintf("unknown function %q", x.Name), Span: x.Span})
			}
			for _, arg := range x.Args {
				walkValue(arg)
			}
		case *List:
			for _, item := range x.Items {
				walkValue(item)
			}
		case *Object:
			walkNodes(x.Fields)
		case *Condition:
			if x.Expr != nil {
				checkExpr(x.Expr.Raw, x.Expr.Span)
			}
			for _, child := range x.Children {
				walkValue(child)
			}
		}
	}
	walkNodes = func(nodes []Node) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *Assignment:
				walkValue(x.Value)
			case *Block:
				walkNodes(x.Body)
			case *Spread:
				walkNodes(x.Body)
			case *LetDecl:
				walkValue(x.Value)
			case *FnDecl:
				checkExpr(x.Body, x.Span)
			case *ConstDecl:
				walkValue(x.Value)
			case *ParamDecl:
				if x.Default != nil {
					walkValue(x.Default)
				}
			}
		}
	}
	walkNodes(nodes)
}

func documentStrict(doc *Document) bool {
	for _, n := range doc.Items {
		b, ok := n.(*Block)
		if !ok || b.Type != "bcl" {
			continue
		}
		for _, item := range b.Body {
			a, ok := item.(*Assignment)
			if !ok || a.Name != "strict" {
				continue
			}
			if lit, ok := a.Value.(*Literal); ok {
				if v, ok := lit.Data.(bool); ok {
					return v
				}
			}
		}
	}
	return false
}

// declaresInlineContent reports whether a block defines declarations of its own,
// as opposed to only carrying scalar settings such as version or metadata.
func declaresInlineContent(b *Block) bool {
	for _, n := range b.Body {
		switch n.(type) {
		case *Block, *SchemaDecl, *ConstDecl, *TypeDecl, *ParamDecl:
			return true
		}
	}
	return false
}

func strictDiagnostics(doc *Document, _ *Options) []Diagnostic {
	var diags []Diagnostic
	strictDiagnosticsWalk(doc.Items, &diags)
	return diags
}

func strictDiagnosticsWalk(nodes []Node, diags *[]Diagnostic) {
	for _, n := range nodes {
		if x, ok := n.(*Block); ok {
			// "source" points at a module to load. A module that declares its
			// contents inline is complete on its own - requiring source there
			// flagged every inline module in the language's own examples.
			if x.Type == "module" && blockString(x, "source") == "" && !declaresInlineContent(x) {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: "module requires source or an inline body in strict mode", Span: x.Span})
			}
			if hasBoolField(x, "deprecated", true) && blockString(x, "replaced_by") == "" {
				*diags = append(*diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("%s %q is deprecated without replaced_by", x.Type, x.ID), Span: x.Span})
			}
			strictDiagnosticsWalk(x.Body, diags)
		}
	}
}

func validateUnknownSchemaFields(nodes []Node, schemas map[string]*SchemaDecl, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if schema := schemas[b.Type]; schema != nil {
			for _, item := range b.Body {
				a, ok := item.(*Assignment)
				if !ok || isStructuralFieldName(a.Name) {
					continue
				}
				allowed := false
				for _, f := range schema.Fields {
					if f.Name == a.Name {
						allowed = true
						break
					}
					if prefix, ok := dottedSchemaTopLevel(f.Name); ok && prefix == a.Name {
						allowed = true
						break
					}
				}
				if !allowed {
					*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeUnknownField, Message: fmt.Sprintf("unknown field %q for schema %s", a.Name, schema.Name), Span: a.Span})
				}
			}
		}
		validateUnknownSchemaFields(b.Body, schemas, diags)
	}
}

// isStructuralFieldName names condition/structure assignments that may appear
// in a block without being schema fields.
func isStructuralFieldName(name string) bool {
	switch name {
	case "when", "then", "all", "any", "not", "none", "else", "meta", "metadata":
		return true
	}
	return false
}

func dottedSchemaTopLevel(name string) (string, bool) {
	head, _, ok := strings.Cut(name, ".")
	return head, ok && head != ""
}

func validateWorkflowGraphs(nodes []Node, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if b.Type == "pipeline" && !isStagePipeline(b) {
			validatePipelineGraph(b, diags)
		}
		validateWorkflowGraphs(b.Body, diags)
	}
}

func validatePipelineGraph(p *Block, diags *[]Diagnostic) {
	steps := map[string]Span{}
	var connections []*Block
	entry := blockString(p, "entrypoint")
	for _, n := range p.Body {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if b.Type == "step" {
			steps[b.ID] = b.Span
		}
		if b.Type == "connection" {
			connections = append(connections, b)
		}
	}
	if entry == "" {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("pipeline %q missing entrypoint", p.ID), Span: p.Span})
	} else if _, ok := steps[entry]; !ok {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("pipeline %q entrypoint %q does not exist", p.ID, entry), Span: p.Span})
	}
	graph := map[string][]string{}
	for _, c := range connections {
		from := refTargetID(blockRef(c, "from"))
		to := refTargetID(blockRef(c, "to"))
		if _, ok := steps[from]; !ok {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("connection %q references unknown from step %q", c.ID, from), Span: c.Span})
		}
		if _, ok := steps[to]; !ok {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("connection %q references unknown to step %q", c.ID, to), Span: c.Span})
		}
		if from != "" && to != "" {
			graph[from] = append(graph[from], to)
		}
	}
	if entry != "" {
		seen := map[string]bool{}
		var dfs func(string)
		dfs = func(id string) {
			if seen[id] {
				return
			}
			seen[id] = true
			for _, next := range graph[id] {
				dfs(next)
			}
		}
		dfs(entry)
		for id, sp := range steps {
			if !seen[id] {
				*diags = append(*diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("workflow step %q is unreachable", id), Span: sp})
			}
		}
	}
}

func validateIntegrations(nodes []Node, diags *[]Diagnostic) {
	validateIntegrationsIn(nil, nodes, diags)
}

func validateIntegrationsIn(parent *Block, nodes []Node, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		switch b.Type {
		case "http":
			if blockString(b, "base_url") == "" {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("http %q requires base_url", b.ID), Span: b.Span})
			}
			if isDeniedHost(blockString(b, "base_url")) {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("http %q uses denied host", b.ID), Span: b.Span})
			}
			validateHTTPBlock(b, diags)
			validateProxyRedirect(b, diags)
		case "connector", "source", "action":
			if b.Type == "action" && parent != nil && parent.Type == "stage" {
				// Stage actions are workflow transitions (label/outcome), not
				// integration actions, so they carry no type.
				break
			}
			if blockString(b, "type") == "" && !isActionCatalogEntry(b) {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("%s %q requires type", b.Type, b.ID), Span: b.Span})
			}
			validateRequestResponseBlocks(b, diags)
		case "file":
			if blockString(b, "path") == "" || blockString(b, "mode") == "" {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("file %q requires path and mode", b.ID), Span: b.Span})
			}
		case "command":
			if blockString(b, "exec") == "" && !blockHasList(b, "exec") {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("command %q requires structured exec", b.ID), Span: b.Span})
			}
		}
		validateIntegrationsIn(b, b.Body, diags)
	}
}

func isActionCatalogEntry(b *Block) bool {
	if b == nil || b.Type != "action" {
		return false
	}
	for _, key := range []string{"sink", "sinks", "severity", "approval", "retries", "payload_schema", "description", "title", "name"} {
		if blockString(b, key) != "" {
			return true
		}
	}
	return false
}

func validateHTTPBlock(b *Block, diags *[]Diagnostic) {
	for _, n := range b.Body {
		name, fields, span, ok := namedFields(n)
		if !ok {
			continue
		}
		switch name {
		case "auth":
			validateAuthFields(b.ID, fields, span, diags)
		case "security":
			_ = fields
		}
	}
}

func validateRequestResponseBlocks(b *Block, diags *[]Diagnostic) {
	for _, n := range b.Body {
		name, fields, span, ok := namedFields(n)
		if !ok {
			continue
		}
		switch name {
		case "request":
			method := stringFromFields(fields, "method")
			if method != "" && !allowedHTTPMethod(method) {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unsupported HTTP method %q", method), Span: span})
			}
			for _, rn := range fields {
				body, ok := rn.(*Block)
				if ok && body.Type == "body" {
					switch body.ID {
					case "json", "form", "text", "raw", "":
					default:
						*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unsupported body type %q", body.ID), Span: body.Span})
					}
				}
			}
			validateHeaderSensitivity(fields, diags)
		case "response":
			if hasFieldInNodes(fields, "expect_status") && !statusValueValidNodes(fields, "expect_status") {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: "response expect_status must be int or list<int>", Span: span})
			}
		}
	}
}

func validateAuthFields(id string, fields []Node, span Span, diags *[]Diagnostic) {
	authType := stringFromFields(fields, "type")
	if authType == "" {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("http %q auth requires type", id), Span: span})
	}
	switch authType {
	case "none", "bearer", "basic", "api_key", "mtls", "oauth2", "":
	default:
		*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unsupported auth type %q", authType), Span: span})
	}
	if authType == "bearer" && !hasFieldInNodes(fields, "token") {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: "bearer auth requires token", Span: span})
	}
	if authType == "bearer" && hasFieldInNodes(fields, "token") && !fieldSensitive(fields, "token") {
		*diags = append(*diags, Diagnostic{Severity: "warning", Message: "bearer auth token should be sensitive", Span: span})
	}
	if authType == "basic" && (!hasFieldInNodes(fields, "username") || !hasFieldInNodes(fields, "password")) {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: "basic auth requires username and password", Span: span})
	}
	if authType == "basic" && hasFieldInNodes(fields, "password") && !fieldSensitive(fields, "password") {
		*diags = append(*diags, Diagnostic{Severity: "warning", Message: "basic auth password should be sensitive", Span: span})
	}
	if authType == "api_key" && (!hasFieldInNodes(fields, "location") || !hasFieldInNodes(fields, "name") || !hasFieldInNodes(fields, "value")) {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: "api_key auth requires location, name, and value", Span: span})
	}
	if authType == "api_key" && hasFieldInNodes(fields, "value") && !fieldSensitive(fields, "value") {
		*diags = append(*diags, Diagnostic{Severity: "warning", Message: "api_key auth value should be sensitive", Span: span})
	}
	if authType == "mtls" && (!hasFieldInNodes(fields, "cert_file") || !hasFieldInNodes(fields, "key_file")) {
		*diags = append(*diags, Diagnostic{Severity: "error", Message: "mtls auth requires cert_file and key_file", Span: span})
	}
	if authType == "mtls" && hasFieldInNodes(fields, "key_file") && !fieldSensitive(fields, "key_file") {
		*diags = append(*diags, Diagnostic{Severity: "warning", Message: "mtls key_file should be sensitive", Span: span})
	}
}

func validateProxyRedirect(b *Block, diags *[]Diagnostic) {
	for _, n := range b.Body {
		name, fields, span, ok := namedFields(n)
		if !ok {
			continue
		}
		if name == "proxy" && !hasFieldInNodes(fields, "url") {
			*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("http %q proxy requires url", b.ID), Span: span})
		}
		if name == "redirects" {
			mode := stringFromFields(fields, "mode")
			if mode != "" && mode != "disabled" && mode != "same_host" && mode != "allowlist" {
				*diags = append(*diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("unsupported redirect mode %q", mode), Span: span})
			}
		}
	}
}

func validateHeaderSensitivity(nodes []Node, diags *[]Diagnostic) {
	for _, n := range nodes {
		name, fields, _, ok := namedFields(n)
		if !ok || name != "headers" {
			continue
		}
		for _, field := range fields {
			a, ok := field.(*Assignment)
			if !ok {
				continue
			}
			if strings.EqualFold(a.Name, "authorization") || strings.EqualFold(a.Name, "proxy-authorization") {
				if !isSensitiveValue(a.Value) {
					*diags = append(*diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("header %q should be sensitive", a.Name), Span: a.Span})
				}
			}
		}
	}
}

func fieldSensitive(nodes []Node, name string) bool {
	for _, n := range nodes {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		return isSensitiveValue(a.Value)
	}
	return false
}

func namedFields(n Node) (string, []Node, Span, bool) {
	switch x := n.(type) {
	case *Block:
		return x.Type, x.Body, x.Span, true
	case *Assignment:
		if obj, ok := x.Value.(*Object); ok {
			return x.Name, obj.Fields, x.Span, true
		}
	}
	return "", nil, Span{}, false
}

func hasFieldInNodes(nodes []Node, name string) bool {
	for _, n := range nodes {
		if a, ok := n.(*Assignment); ok && a.Name == name {
			return true
		}
	}
	return false
}

func stringFromFields(nodes []Node, name string) string {
	for _, n := range nodes {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		if lit, ok := a.Value.(*Literal); ok {
			if s, ok := lit.Data.(string); ok {
				return s
			}
		}
		if ref, ok := a.Value.(*Reference); ok {
			return ref.Path
		}
	}
	return ""
}

func allowedHTTPMethod(method string) bool {
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return true
	default:
		return false
	}
}

func statusValueValidNodes(nodes []Node, name string) bool {
	for _, n := range nodes {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		if a.Value.Kind() == "int" {
			return true
		}
		if l, ok := a.Value.(*List); ok {
			for _, item := range l.Items {
				if item.Kind() != "int" {
					return false
				}
			}
			return true
		}
		return false
	}
	return true
}

func blockRef(b *Block, name string) string {
	for _, n := range b.Body {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		if r, ok := a.Value.(*Reference); ok {
			return r.Path
		}
		if lit, ok := a.Value.(*Literal); ok {
			if s, ok := lit.Data.(string); ok {
				return s
			}
		}
	}
	return ""
}

func refTargetID(ref string) string {
	if i := strings.LastIndexByte(ref, '.'); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

func hasBoolField(b *Block, name string, want bool) bool {
	for _, n := range b.Body {
		a, ok := n.(*Assignment)
		if !ok || a.Name != name {
			continue
		}
		if lit, ok := a.Value.(*Literal); ok {
			if v, ok := lit.Data.(bool); ok {
				return v == want
			}
		}
	}
	return false
}

func isDeniedHost(u string) bool {
	return strings.Contains(u, "localhost") || strings.Contains(u, "127.0.0.1") || strings.Contains(u, "169.254.169.254")
}

func Explain(doc *Document, opts *Options) (*Normalized, []Diagnostic) {
	n, err := Compile(doc, opts)
	if err != nil {
		if e, ok := err.(ErrorList); ok {
			return n, e
		}
		return n, []Diagnostic{{Severity: "error", Message: err.Error()}}
	}
	diags := Lint(doc, opts)
	n.Diagnostics = append(n.Diagnostics, diags...)
	return n, diags
}

// blockHasList reports whether the block has a non-empty list assignment.
func blockHasList(b *Block, name string) bool {
	for _, n := range b.Body {
		if a, ok := n.(*Assignment); ok && a.Name == name {
			if list, ok := a.Value.(*List); ok && len(list.Items) > 0 {
				return true
			}
		}
	}
	return false
}

// validateSwallowedStatements flags statements the parser captured as raw
// expression text ($expr assignments) or as operator-named assignments.
// Both shapes mean source text was silently dropped or truncated instead
// of becoming a declaration: a block whose type is a command keyword
// (`map foo { ... }`, nested `field type { ... }`), top-level garbage
// (`!!!`), or the tail of an expression assignment (`workers 4 * 2`
// leaving a "*" assignment). None of these is ever a legitimate
// declaration, so they are errors in every mode. Duplicate assignments
// in one scope are errors under Strict (last-wins layering stays legal
// in the default mode, matching strict decode).
func validateSwallowedStatements(nodes []Node, strict bool, diags *[]Diagnostic) {
	seen := map[string]Span{}
	prevAssignment := false
	for _, n := range nodes {
		switch x := n.(type) {
		case *Assignment:
			mergeable := prevAssignment
			prevAssignment = x.Name != "$expr" && !isOperatorName(x.Name)
			if x.Name == "$expr" {
				raw := ""
				if e, ok := x.Value.(*Expr); ok {
					raw = e.Raw
				}
				if isValidCompoundAssignStatement(raw) || isExpressionStatement(raw) {
					// `score += 30` in a decision then-block is a
					// legitimate statement the decision engine reads
					// from the raw text, not a swallowed declaration.
					continue
				}
				*diags = append(*diags, Diagnostic{
					Severity: "error",
					Code:     CodeSyntaxDeclaration,
					Message:  fmt.Sprintf("statement was not parsed as a declaration and would be silently dropped: %q", truncateForDiagnostic(raw)),
					Span:     x.Span,
				})
				continue
			}
			if isOperatorName(x.Name) {
				if mergeable {
					// Tail of an expression assignment (`workers 4 * 2`):
					// the compiler merges it back and evaluates whole.
					continue
				}
				*diags = append(*diags, Diagnostic{
					Severity: "error",
					Code:     CodeInvalidExpression,
					Message:  fmt.Sprintf("operator %q where a field name was expected: the preceding expression assignment was truncated", x.Name),
					Span:     x.Span,
				})
				continue
			}
			if strict && !repeatableAssignmentName(x.Name) {
				if prev, dup := seen[x.Name]; dup && sameSourceFile(prev.File, x.Span.File) {
					*diags = append(*diags, Diagnostic{
						Severity: "error",
						Code:     CodeDuplicateDeclaration,
						Message:  fmt.Sprintf("duplicate assignment %q in the same scope", x.Name),
						Span:     x.Span,
					})
				}
				seen[x.Name] = x.Span
			}
			validateSwallowedValue(x.Value, strict, diags)
		case *Block:
			prevAssignment = false
			validateSwallowedStatements(x.Body, strict, diags)
		case *Spread:
			prevAssignment = false
			validateSwallowedStatements(x.Body, strict, diags)
		}
	}
}

func validateSwallowedValue(v Value, strict bool, diags *[]Diagnostic) {
	switch x := v.(type) {
	case *Object:
		validateSwallowedStatements(x.Fields, strict, diags)
	case *List:
		for _, item := range x.Items {
			validateSwallowedValue(item, strict, diags)
		}
	}
}

// repeatableAssignmentName names command assignments that legitimately
// repeat in one scope as a collection idiom (a workflow step's actions,
// emitted events). They are not silent overwrites; every other repeated
// assignment in strict mode is.
// isExpressionStatement reports whether raw is a standalone condition or
// reference statement (`context.request.path starts_with "/admin"`,
// `session.attrs.mfa == true`, `predicate.admin_mfa_request`) — the
// shape predicate/condition blocks legitimately carry as raw text. It
// must compile as an expression and must not be block-shaped; garbage
// and swallowed blocks fail one of those checks.
func isExpressionStatement(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "{") {
		return false
	}
	_, err := CompileExpression(raw)
	return err == nil
}

// isValidCompoundAssignStatement reports whether raw is `name <op>= <expr>`
// with a compilable right-hand side.
func isValidCompoundAssignStatement(raw string) bool {
	raw = strings.TrimSpace(raw)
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
		if strings.HasPrefix(rest, op) {
			rhs := strings.TrimSpace(rest[len(op):])
			if rhs == "" {
				return false
			}
			_, err := CompileExpression(rhs)
			return err == nil
		}
	}
	return false
}

func repeatableAssignmentName(name string) bool {
	switch name {
	case "action", "emit", "ref":
		return true
	}
	return false
}

func isOperatorName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		switch r {
		case '*', '+', '-', '/', '%', '=', '!', '<', '>', '&', '|', '^', '~', '?', ':':
		default:
			return false
		}
	}
	return true
}

func truncateForDiagnostic(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

// validateSchemaObjectAssignments applies schemas to unnamed blocks.
// `server { workers "many" }` parses as an assignment of an object, not
// a Block, so schema validation keyed on Block.Type never saw it and a
// declared schema silently validated nothing. When the assignment name
// matches a schema, validate the object body exactly like a named block.
func validateSchemaObjectAssignments(nodes []Node, schemas map[string]*SchemaDecl, aliases map[string]string, strict bool, diags *[]Diagnostic) {
	if len(schemas) == 0 {
		return
	}
	for _, n := range nodes {
		switch x := n.(type) {
		case *Assignment:
			if obj, ok := x.Value.(*Object); ok {
				if schema := schemas[x.Name]; schema != nil {
					synthetic := &Block{Type: x.Name, Body: obj.Fields, Span: x.Span}
					validateBlockAgainstSchema(synthetic, schema, schemas, aliases, diags)
					if strict {
						validateUnknownSchemaFields([]Node{synthetic}, schemas, diags)
					}
				}
				validateSchemaObjectAssignments(obj.Fields, schemas, aliases, strict, diags)
			}
		case *Block:
			validateSchemaObjectAssignments(x.Body, schemas, aliases, strict, diags)
		case *Spread:
			validateSchemaObjectAssignments(x.Body, schemas, aliases, strict, diags)
		}
	}
}
