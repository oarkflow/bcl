package bcl

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/oarkflow/convert"
)

func Validate(doc *Document, opts *Options) []Diagnostic {
	var diags []Diagnostic
	seen := map[string]Span{}
	seenConsts := map[string]Span{}
	seenLets := map[string]Span{}
	seenFns := map[string]Span{}
	var fnDecls []*FnDecl
	fnNames := map[string]bool{}
	seenSchemas := map[string]Span{}
	seenSets := map[string]Span{}
	seenPredicates := map[string]Span{}
	blocks := map[string]*Block{}
	consts := map[string]bool{}
	constUses := map[string]int{}
	sets := map[string]bool{}
	setUses := map[string]int{}
	schemas := map[string]*SchemaDecl{}
	aliases := map[string]string{}
	var paramDecls []*ParamDecl
	var typeDecls []*TypeDecl
	predicates := map[string]*Block{}
	refs := map[string][]Span{}
	// The same declaration imported through several paths keeps its span;
	// it is one declaration, not a duplicate.
	seenDeclSpans := map[string]bool{}
	declSeen := func(kind, name string, span Span) bool {
		key := kind + "\x00" + name + "\x00" + span.File + "\x00" +
			fmt.Sprint(span.Start.Line) + ":" + fmt.Sprint(span.Start.Column)
		if seenDeclSpans[key] {
			return true
		}
		seenDeclSpans[key] = true
		return false
	}
	// insideValue is set while descending through an object literal whose value was
	// already walked by validateValueAdvanced. The structural descent still has to
	// happen (blocks and spreads can be declared inside an object), but re-running
	// the value walk on every nested assignment made this pass quadratic in nesting
	// depth: linting 800 levels of nesting took over a second.
	var walk func(nodes []Node, currentType string, insideValue bool, scope string)
	walk = func(nodes []Node, currentType string, insideValue bool, scope string) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *ConstDecl:
				declKey := scope + "\x00" + x.Name
				if prev, dup := seenConsts[declKey]; dup && prev != x.Span && !declSeen("const", x.Name, x.Span) {
					diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate constant %q", x.Name), Span: x.Span})
				}
				seenConsts[declKey] = x.Span
				consts[x.Name] = true
				validateValueAdvanced(x.Value, &diags, refs, constUses, setUses)
			case *SchemaDecl:
				declKey := scope + "\x00" + x.Name
				if prev, dup := seenSchemas[declKey]; dup && prev != x.Span && !declSeen("schema", x.Name, x.Span) {
					diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate schema %q", x.Name), Span: x.Span})
				}
				seenSchemas[declKey] = x.Span
				schemas[x.Name] = x
			case *LetDecl:
				for _, name := range x.Names {
					declKey := scope + "\x00" + name
					if prev, dup := seenLets[declKey]; dup && prev != x.Span && !declSeen("let", name, x.Span) {
						diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate let binding %q", name), Span: x.Span})
					}
					seenLets[declKey] = x.Span
				}
				if x.Value != nil {
					validateValueAdvanced(x.Value, &diags, refs, constUses, setUses)
				}
				if o, ok := x.Value.(*Object); ok {
					childScope := declarationChildScope(scope, "let", strings.Join(x.Names, ","), "")
					walk(o.Fields, currentType, true, childScope)
				}
			case *FnDecl:
				declKey := scope + "\x00" + x.Name
				if prev, dup := seenFns[declKey]; dup && prev != x.Span && !declSeen("fn", x.Name, x.Span) {
					diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate function %q", x.Name), Span: x.Span})
				}
				seenFns[declKey] = x.Span
				fnDecls = append(fnDecls, x)
				fnNames[x.Name] = true
				if _, err := CompileExpression(x.Body); err != nil {
					diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("invalid expression in function %q: %s", x.Name, err), Span: x.Span})
				}
			case *ParamDecl:
				paramDecls = append(paramDecls, x)
				if x.Default != nil {
					validateValueAdvanced(x.Default, &diags, refs, constUses, setUses)
				}
			case *TypeDecl:
				aliases[x.Name] = x.Type
				typeDecls = append(typeDecls, x)
			case *Block:
				if x.ID != "" {
					key := x.Type + "." + x.ID
					declKey := scope + "\x00" + key
					if old, ok := seen[declKey]; ok && old != x.Span && shouldCheckBlockDuplicate(x.Type) && !declSeen("block", key, x.Span) {
						diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate block %s", key), Span: x.Span})
					}
					if _, ok := blocks[key]; !ok {
						blocks[key] = x
					}
					declSeen("block", key, x.Span)
					seen[declKey] = x.Span
				}
				if x.Type == "set" && x.ID != "" {
					declKey := scope + "\x00" + x.ID
					if prev, dup := seenSets[declKey]; dup && prev != x.Span {
						diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate set %q", x.ID), Span: x.Span})
					}
					seenSets[declKey] = x.Span
					sets[x.ID] = true
				}
				if x.Type == "predicate" && x.ID != "" {
					declKey := scope + "\x00" + x.ID
					if prev, dup := seenPredicates[declKey]; dup && prev != x.Span {
						diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate predicate %q", x.ID), Span: x.Span})
					}
					seenPredicates[declKey] = x.Span
					predicates[x.ID] = x
				}
				childScope := declarationChildScope(scope, "block", x.Type, x.ID)
				walk(x.Body, x.Type, false, childScope)
			case *Spread:
				target := x.Target
				if target != "" && !strings.Contains(target, ".") && currentType != "" {
					target = currentType + "." + target
				}
				if target != "" {
					refs[target] = append(refs[target], x.Span)
				}
				walk(x.Body, currentType, false, scope)
			case *Assignment:
				if !insideValue {
					validateValueAdvanced(x.Value, &diags, refs, constUses, setUses)
				}
				if o, ok := x.Value.(*Object); ok {
					childScope := declarationChildScope(scope, "field", x.Name, "")
					walk(o.Fields, currentType, true, childScope)
				}
			}
		}
	}
	walk(doc.Items, "", false, "")
	for _, fn := range fnDecls {
		seenParams := map[string]bool{}
		for _, param := range fn.Params {
			if seenParams[param.Name] {
				diags = append(diags, Diagnostic{Severity: "error", Code: CodeDuplicateDeclaration, Message: fmt.Sprintf("duplicate parameter %q in function %q", param.Name, fn.Name), Span: param.Span})
			}
			seenParams[param.Name] = true
			if param.Type != "" {
				checkTypeExpr(param.Type, schemas, aliases, param.Span, fmt.Sprintf("parameter %q of function %q", param.Name, fn.Name), &diags)
			}
		}
		if fn.ReturnType != "" {
			checkTypeExpr(fn.ReturnType, schemas, aliases, fn.Span, fmt.Sprintf("return type of function %q", fn.Name), &diags)
		}
	}
	if opts != nil && opts.Strict || documentStrict(doc) || documentEdition(doc) >= 2 {
		validateUnknownFunctionCalls(doc.Items, fnNames, opts, &diags)
	}
	validateDeclaredTypes(schemas, aliases, paramDecls, typeDecls, &diags)
	validateSchemas(doc.Items, schemas, aliases, &diags)
	validateReferences(blocks, refs, &diags)
	validateCycles(blocks, refs, &diags)
	validateWorkflowGraphs(doc.Items, &diags)
	validateEvaluationConflicts(doc.Items, &diags)
	validateIntegrations(doc.Items, &diags)
	validatePredicates(doc.Items, predicates, &diags)
	validateModuleParamContracts(doc.Items, opts, &diags)
	if opts != nil && opts.Strict || documentStrict(doc) {
		diags = append(diags, strictDiagnostics(doc, opts)...)
		validateUnknownSchemaFields(doc.Items, schemas, &diags)
	}
	return applyDiagnosticCodes(diags)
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

func declarationChildScope(scope, kind, name, id string) string {
	scope += "\x00" + kind + "." + name
	if id != "" {
		scope += "." + id
	}
	return scope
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
	type policyKey struct {
		tenant   string
		priority string
	}
	seen := map[policyKey]string{}
	var walk func([]Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			b, ok := n.(*Block)
			if !ok {
				continue
			}
			if b.Type == "policy" || b.Type == "rule" {
				body := blockAssignments(b)
				effect := literalString(body["effect"])
				tenant := literalString(body["tenant"])
				priority := literalScalar(body["priority"])
				key := policyKey{tenant: tenant, priority: priority}
				if prev, ok := seen[key]; ok && prev != "" && effect != "" && prev != effect {
					switch strategy {
					case "deny_overrides", "allow_overrides", "highest_priority":
						*diags = append(*diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("conflicting %s/%s at priority %s for tenant %s", prev, effect, priority, tenant), Span: b.Span})
					}
				}
				if effect != "" {
					seen[key] = effect
				}
			}
			walk(b.Body)
		}
	}
	walk(nodes)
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
func validateValueAdvanced(v Value, diags *[]Diagnostic, refs map[string][]Span, constUses map[string]int, setUses map[string]int) {
	switch x := v.(type) {
	case *Reference:
		if x.Path != "" {
			refs[x.Path] = append(refs[x.Path], x.Span)
			constUses[x.Path]++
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
		if x.Name == "set" && len(x.Args) == 1 {
			if lit, ok := x.Args[0].(*Literal); ok {
				if s, ok := lit.Data.(string); ok {
					setUses[s]++
				}
			}
		}
		if x.Name == "ref" && len(x.Args) == 1 {
			if ref, ok := x.Args[0].(*Reference); ok {
				refs[ref.Path] = append(refs[ref.Path], ref.Span)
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

// splitTypeUnion splits a type expression on sep at bracket depth zero.
func splitTypeUnion(s string, sep byte) []string {
	var out []string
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
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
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
func typeExprKnown(typ string, schemas map[string]*SchemaDecl, aliases map[string]string) bool {
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return true
	}
	for _, part := range splitTypeUnion(typ, '|') {
		if !typePartKnown(part, schemas, aliases, map[string]bool{}) {
			return false
		}
	}
	return true
}

func typePartKnown(typ string, schemas map[string]*SchemaDecl, aliases map[string]string, seen map[string]bool) bool {
	typ = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(typ), "?"))
	if typ == "" {
		return false
	}
	base := typeBaseName(typ)
	if !isKnownTypeName(base, schemas, aliases) {
		return false
	}
	if inner := genericInner(typ); inner != "" {
		for _, part := range splitTypeList(inner) {
			for _, alt := range splitTypeUnion(part, '|') {
				if !typePartKnown(alt, schemas, aliases, seen) {
					return false
				}
			}
		}
	}
	if target, ok := aliases[base]; ok && !seen[base] {
		seen[base] = true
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
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return
	}
	for _, part := range splitTypeUnion(typ, '|') {
		part = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(part), "?"))
		if part == "" {
			continue
		}
		base := typeBaseName(part)
		if !isKnownTypeName(base, schemas, aliases) {
			msg := fmt.Sprintf("unknown type %q in %s", base, context)
			if suggestion := didYouMeanType(base, schemas, aliases); suggestion != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", suggestion)
			}
			*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeUnknownType, Message: msg, Span: span})
			continue
		}
		if inner := genericInner(part); inner != "" {
			for _, arg := range splitTypeList(inner) {
				checkTypeExpr(arg, schemas, aliases, span, context, diags)
			}
		}
	}
}

// validateDeclaredTypes checks every declared type in the document: schema
// field types and composition references, parameter types and type aliases.
func validateDeclaredTypes(schemas map[string]*SchemaDecl, aliases map[string]string, params []*ParamDecl, typeDecls []*TypeDecl, diags *[]Diagnostic) {
	// Sorted iteration keeps diagnostics deterministic before final sorting
	// and makes duplicate reports stable.
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		validateSchemaFieldTypes(schemas[name].Fields, schemas, aliases, diags)
	}
	for _, p := range params {
		checkTypeExpr(p.Type, schemas, aliases, p.Span, fmt.Sprintf("parameter %q", p.Name), diags)
	}
	for _, td := range typeDecls {
		// An alias may reference itself only through a schema; a direct
		// self-reference is a cycle, reported by checkTypeExpr consumers.
		withoutSelf := map[string]string{}
		for k, v := range aliases {
			if k != td.Name {
				withoutSelf[k] = v
			}
		}
		if typeBaseName(td.Type) == td.Name {
			*diags = append(*diags, Diagnostic{Severity: "error", Code: CodeCyclicReference, Message: fmt.Sprintf("cyclic type alias %q", td.Name), Span: td.Span})
			continue
		}
		checkTypeExpr(td.Type, schemas, withoutSelf, td.Span, fmt.Sprintf("type %q", td.Name), diags)
	}
}

func validateSchemaFieldTypes(fields []SchemaField, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	for _, f := range fields {
		context := fmt.Sprintf("schema field %q", f.Name)
		checkTypeExpr(f.Type, schemas, aliases, f.Span, context, diags)
		if f.Ref != "" {
			checkTypeExpr(f.Ref, schemas, aliases, f.Span, context+" ref", diags)
		}
		if f.Items != "" {
			checkTypeExpr(f.Items, schemas, aliases, f.Span, context+" items", diags)
		}
		for _, t := range f.PrefixItems {
			checkTypeExpr(t, schemas, aliases, f.Span, context+" prefix_items", diags)
		}
		if f.Contains != "" {
			checkTypeExpr(f.Contains, schemas, aliases, f.Span, context+" contains", diags)
		}
		for _, group := range [][]string{f.AllOf, f.AnyOf, f.OneOf} {
			for _, t := range group {
				checkTypeExpr(t, schemas, aliases, f.Span, context+" composition", diags)
			}
		}
		for _, t := range []string{f.Not, f.If, f.Then, f.Else} {
			if t != "" {
				checkTypeExpr(t, schemas, aliases, f.Span, context+" conditional", diags)
			}
		}
		validateSchemaFieldTypes(f.Fields, schemas, aliases, diags)
	}
}

func validateSchemas(nodes []Node, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if schema := schemas[b.Type]; schema != nil {
			validateBlockAgainstSchema(b, schema, schemas, aliases, diags)
		}
		validateSchemas(b.Body, schemas, aliases, diags)
	}
}

func validateBlockAgainstSchema(b *Block, schema *SchemaDecl, schemas map[string]*SchemaDecl, aliases map[string]string, diags *[]Diagnostic) {
	fields := map[string]Value{}
	blockFields := map[string][]*Block{}
	for _, n := range b.Body {
		switch x := n.(type) {
		case *Assignment:
			fields[x.Name] = x.Value
		case *Block:
			blockFields[x.Type] = append(blockFields[x.Type], x)
		}
	}
	for _, f := range schema.Fields {
		v, ok := fields[f.Name]
		if !ok {
			if blocks := matchingSchemaBlocks(blockFields, f.Name); len(blocks) > 0 {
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
			var found bool
			for _, ev := range f.Enum {
				if reflect.DeepEqual(ev.ToInterface(false), v.ToInterface(false)) {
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
			if obj, ok := v.(*Object); ok {
				validateObjectAgainstFields(obj, f.Fields, schemas, aliases, diags)
			}
		}
	}
	validationMap := schemaDeclValidationMap(schema)
	registry := make(map[string]any, len(schemas))
	for name, decl := range schemas {
		registry[name] = schemaDeclValidationMap(decl)
	}
	validationMap["schemas"] = registry
	if len(aliases) > 0 {
		types := make(map[string]any, len(aliases))
		for name, decl := range aliases {
			types[name] = decl
		}
		validationMap["types"] = types
	}
	for _, d := range ValidateSchemaValue(schema.Name, validationMap, blockValidationMap(b)) {
		*diags = append(*diags, d)
	}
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
	m := map[string]any{"name": f.Name, "type": f.Type, "required": f.Required}
	if f.Ref != "" {
		m["ref"] = f.Ref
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
		m["items"] = f.Items
	}
	if len(f.PrefixItems) > 0 {
		m["prefix_items"] = append([]string(nil), f.PrefixItems...)
	}
	if f.Contains != "" {
		m["contains"] = f.Contains
	}
	if f.Nullable {
		m["nullable"] = true
	}
	if f.UniqueItems {
		m["unique_items"] = true
	}
	if f.ClosedSet {
		m["closed"] = f.Closed
	}
	if f.AdditionalProperties != nil {
		m["additional_properties"] = *f.AdditionalProperties
	}
	for key, value := range map[string]Value{
		"min": f.Min, "max": f.Max, "exclusive_min": f.ExclusiveMin, "exclusive_max": f.ExclusiveMax,
		"multiple_of": f.MultipleOf, "min_len": f.MinLen, "max_len": f.MaxLen, "min_items": f.MinItems,
		"max_items": f.MaxItems, "min_props": f.MinProps, "max_props": f.MaxProps,
	} {
		if value != nil {
			m[key] = valueInterface(value)
		}
	}
	if f.Pattern != "" {
		m["pattern"] = f.Pattern
	}
	if f.Format != "" {
		m["format"] = f.Format
	}
	if f.PatternProperties != nil {
		m["pattern_properties"] = valueInterface(f.PatternProperties)
	}
	if f.DependentRequired != nil {
		m["dependent_required"] = valueInterface(f.DependentRequired)
	}
	if f.LTField != "" {
		m["lt_field"] = f.LTField
	}
	if f.LTEField != "" {
		m["lte_field"] = f.LTEField
	}
	if f.GTField != "" {
		m["gt_field"] = f.GTField
	}
	if f.GTEField != "" {
		m["gte_field"] = f.GTEField
	}
	if f.EqField != "" {
		m["eq_field"] = f.EqField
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
		m["not"] = f.Not
	}
	if f.If != "" {
		m["if"] = f.If
	}
	if f.Then != "" {
		m["then"] = f.Then
	}
	if f.Else != "" {
		m["else"] = f.Else
	}
	return m
}

func blockValidationMap(b *Block) map[string]any {
	out := map[string]any{}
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
		out := map[string]any{}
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
	for _, alt := range splitTypeUnion(want, '|') {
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
		elem := splitTypeList(inner)[0]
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
	seen := map[string]bool{}
	for aliases != nil && !seen[s] {
		seen[s] = true
		v, ok := aliases[s]
		if !ok {
			return s
		}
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
	var out []string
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
				validateValueAdvanced(x.Value, &dummy, localRefs, map[string]int{}, map[string]int{})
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
	validateValueAdvanced(v, &[]Diagnostic{}, map[string][]Span{}, uses.consts, uses.sets)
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
	var walk func([]Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *Block:
				// "source" points at a module to load. A module that declares its
				// contents inline is complete on its own - requiring source there
				// flagged every inline module in the language's own examples.
				if x.Type == "module" && blockString(x, "source") == "" && !declaresInlineContent(x) {
					diags = append(diags, Diagnostic{Severity: "error", Message: "module requires source or an inline body in strict mode", Span: x.Span})
				}
				if hasBoolField(x, "deprecated", true) && blockString(x, "replaced_by") == "" {
					diags = append(diags, Diagnostic{Severity: "warning", Message: fmt.Sprintf("%s %q is deprecated without replaced_by", x.Type, x.ID), Span: x.Span})
				}
				walk(x.Body)
			}
		}
	}
	walk(doc.Items)
	return diags
}

func validateUnknownSchemaFields(nodes []Node, schemas map[string]*SchemaDecl, diags *[]Diagnostic) {
	for _, n := range nodes {
		b, ok := n.(*Block)
		if !ok {
			continue
		}
		if schema := schemas[b.Type]; schema != nil {
			allowed := map[string]bool{}
			for _, f := range schema.Fields {
				allowed[f.Name] = true
				if prefix, ok := dottedSchemaTopLevel(f.Name); ok {
					allowed[prefix] = true
				}
			}
			for _, item := range b.Body {
				a, ok := item.(*Assignment)
				if ok && !allowed[a.Name] && !isStructuralFieldName(a.Name) {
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
