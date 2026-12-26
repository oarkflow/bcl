package bcl

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func Parse(src []byte) (*Document, error) {
	return ParseFile("<input>", src)
}

func ParseFile(name string, src []byte) (*Document, error) {
	source := string(src)
	toks, errs := lexStringPooled(name, source)
	defer putTokenScratch(toks)
	if len(errs) > 0 {
		return nil, errs
	}
	p := &parser{file: name, source: source, toks: toks}
	p.presizeArenas()
	doc := &Document{File: name}
	doc.Items = p.parseNodes(tokEOF)
	if len(p.errs) > 0 {
		return nil, ErrorList(applyDiagnosticCodes(p.errs))
	}
	if len(doc.Items) > 0 {
		doc.Span.Start = doc.Items[0].GetSpan().Start
		doc.Span.End = doc.Items[len(doc.Items)-1].GetSpan().End
		doc.Span.File = name
	}
	return doc, nil
}

type TriviaDocument struct {
	Document *Document `json:"document"`
	Comments []Trivia  `json:"comments,omitempty"`
}

type Trivia struct {
	Text string `json:"text"`
	Span Span   `json:"span"`
}

func ParseFileWithTrivia(name string, src []byte) (*TriviaDocument, error) {
	doc, err := ParseFile(name, src)
	if err != nil {
		return nil, err
	}
	return &TriviaDocument{Document: doc, Comments: collectCommentTrivia(name, string(src))}, nil
}

func collectCommentTrivia(file, src string) []Trivia {
	var out []Trivia
	l := &lexer{file: file, src: src, line: 1, col: 1}
	for {
		r := l.peek()
		if r == 0 {
			return out
		}
		if r == '#' || r == '/' && l.peekN(1) == '/' {
			sp := l.spanAt()
			start := l.pos
			l.skipLine()
			sp.End = l.posn()
			out = append(out, Trivia{Text: src[start:l.pos], Span: sp})
			continue
		}
		if r == '/' && l.peekN(1) == '*' {
			sp := l.spanAt()
			start := l.pos
			_ = l.skipBlockComment()
			sp.End = l.posn()
			out = append(out, Trivia{Text: src[start:l.pos], Span: sp})
			continue
		}
		l.advance()
	}
}

func ParsePath(path string) (*Document, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseFile(path, b)
}

// MaxNestingDepth is the deepest a document may nest blocks, objects, lists and
// calls. The parser recurses once per level, so without a bound a large enough
// file crashes the process outright: at 200,000 levels (a 1.2 MB file) Go exceeds
// its 1 GB goroutine stack and dies with an unrecoverable fatal error, taking any
// host - a language server, a config loader in a service - with it. Real
// configuration nests in the tens of levels; 512 leaves enormous headroom while
// turning a crash into an ordinary diagnostic.
const MaxNestingDepth = 512

type parser struct {
	file   string
	source string
	toks   []token
	pos    int
	errs   ErrorList
	depth  int
	// Node arenas: AST nodes are allocated from slabs so a document with
	// dozens of assignments/values costs a handful of allocations instead
	// of one per node. Pointers into a slab stay valid across regrowth
	// (they keep the old backing array alive); the document retains the
	// slabs for its lifetime, which it would retain node-by-node anyway.
	assignArena []Assignment
	litArena    []Literal
	blockArena  []Block
	objectArena []Object
	exprArena   []Expr
	refArena    []Reference
	listArena   []List
	callArena   []Call
	condArena   []Condition
	spreadArena []Spread
	constArena  []ConstDecl
	schemaArena []SchemaDecl
	typeArena   []TypeDecl
	paramArena  []ParamDecl
	letArena    []LetDecl
	fnArena     []FnDecl
	importArena []ImportDecl
	// nodeArena/valueArena/condChildArena back parseNodes/parseList/
	// buildCondition slices via reserved segments (see reserveNodes).
	nodeArena      []Node
	valueArena     []Value
	condChildArena []*Condition
	// aborted stops the parse after the depth limit is reported. peek then yields
	// EOF, so every loop in the recursive descent unwinds instead of spinning on
	// input it has refused to descend into.
	aborted bool
}

// alloc helpers return a pointer to a copy of v stored in the parser arena.
func (p *parser) allocAssignment(v Assignment) *Assignment {
	p.assignArena = append(p.assignArena, v)
	return &p.assignArena[len(p.assignArena)-1]
}
func (p *parser) allocLiteral(v Literal) *Literal {
	switch data := v.Data.(type) {
	case string:
		v.Data = boxedString(data)
	case bool:
		v.Data = boxedBool(data)
	}
	p.litArena = append(p.litArena, v)
	return &p.litArena[len(p.litArena)-1]
}
func (p *parser) allocBlock(v Block) *Block {
	p.blockArena = append(p.blockArena, v)
	return &p.blockArena[len(p.blockArena)-1]
}
func (p *parser) allocObject(v Object) *Object {
	p.objectArena = append(p.objectArena, v)
	return &p.objectArena[len(p.objectArena)-1]
}
func (p *parser) allocExpr(v Expr) *Expr {
	p.exprArena = append(p.exprArena, v)
	return &p.exprArena[len(p.exprArena)-1]
}
func (p *parser) allocReference(v Reference) *Reference {
	p.refArena = append(p.refArena, v)
	return &p.refArena[len(p.refArena)-1]
}
func (p *parser) allocList(v List) *List {
	p.listArena = append(p.listArena, v)
	return &p.listArena[len(p.listArena)-1]
}
func (p *parser) allocCall(v Call) *Call {
	p.callArena = append(p.callArena, v)
	return &p.callArena[len(p.callArena)-1]
}
func (p *parser) allocCondition(v Condition) *Condition {
	p.condArena = append(p.condArena, v)
	return &p.condArena[len(p.condArena)-1]
}
func (p *parser) allocSpread(v Spread) *Spread {
	p.spreadArena = append(p.spreadArena, v)
	return &p.spreadArena[len(p.spreadArena)-1]
}
func (p *parser) allocConst(v ConstDecl) *ConstDecl {
	p.constArena = append(p.constArena, v)
	return &p.constArena[len(p.constArena)-1]
}
func (p *parser) allocSchema(v SchemaDecl) *SchemaDecl {
	p.schemaArena = append(p.schemaArena, v)
	return &p.schemaArena[len(p.schemaArena)-1]
}
func (p *parser) allocTypeDecl(v TypeDecl) *TypeDecl {
	p.typeArena = append(p.typeArena, v)
	return &p.typeArena[len(p.typeArena)-1]
}
func (p *parser) allocParam(v ParamDecl) *ParamDecl {
	p.paramArena = append(p.paramArena, v)
	return &p.paramArena[len(p.paramArena)-1]
}
func (p *parser) allocLet(v LetDecl) *LetDecl {
	p.letArena = append(p.letArena, v)
	return &p.letArena[len(p.letArena)-1]
}
func (p *parser) allocFn(v FnDecl) *FnDecl {
	p.fnArena = append(p.fnArena, v)
	return &p.fnArena[len(p.fnArena)-1]
}
func (p *parser) allocImport(v ImportDecl) *ImportDecl {
	p.importArena = append(p.importArena, v)
	return &p.importArena[len(p.importArena)-1]
}

// presizeArenas sizes node slabs from the token count so typical documents
// allocate each slab once.
func (p *parser) presizeArenas() {
	n := len(p.toks)
	if n < 16 {
		return
	}
	// Only the two dominant node kinds are presized; rarer kinds grow
	// lazily so small documents do not pay for nine slab allocations.
	p.assignArena = make([]Assignment, 0, n/6+2)
	p.litArena = make([]Literal, 0, n/8+2)
	p.blockArena = make([]Block, 0, n/16+2)
	p.objectArena = make([]Object, 0, n/24+2)
	p.refArena = make([]Reference, 0, n/24+2)
	p.condArena = make([]Condition, 0, 8)
	p.exprArena = make([]Expr, 0, 4)
	p.listArena = make([]List, 0, 4)
	p.callArena = make([]Call, 0, 4)
	p.nodeArena = make([]Node, 0, n/4+4)
	p.valueArena = make([]Value, 0, n/16+4)
	p.condChildArena = make([]*Condition, 0, 16)
}

// enter records one level of nesting, reporting the depth limit exactly once.
func (p *parser) enter(t token) bool {
	p.depth++
	if p.depth <= MaxNestingDepth {
		return true
	}
	if !p.aborted {
		p.errorCode(t, CodeNestingTooDeep, fmt.Sprintf("nesting is deeper than the %d level limit", MaxNestingDepth))
		p.aborted = true
	}
	return false
}

func (p *parser) leave() { p.depth-- }

func (p *parser) parseNodes(until tokenKind) []Node {
	if !p.enter(p.peek()) {
		return nil
	}
	defer p.leave()
	// Reserve an exact segment of the node arena for this node list. Nested
	// lists reserve after it, so the parent segment stays contiguous while
	// children parse. The three-index slice forces append to reallocate if
	// the count scan underestimates, never overwriting child segments.
	count := p.countNodes(until)
	start := len(p.nodeArena)
	if cap(p.nodeArena)-start < count {
		grown := make([]Node, start, start+count+8)
		copy(grown, p.nodeArena)
		p.nodeArena = grown
	}
	p.nodeArena = p.nodeArena[:start+count]
	nodes := p.nodeArena[start : start+count : start+count]
	idx := 0
	var pendingAnnotations []string
	for {
		p.skipNodeSeparators()
		// Annotations: @merge(append_unique), @deprecated("use x"), @sensitive
		// attach to the next assignment or block.
		if p.peek().kind == tokOperator && p.peek().text == "@" {
			if ann, ok := p.parseAnnotation(); ok {
				pendingAnnotations = append(pendingAnnotations, ann)
				continue
			}
		}
		if p.peek().kind == until || p.peek().kind == tokEOF {
			if until != tokEOF && p.peek().kind != until {
				p.error(p.peek(), "unexpected end of file, expected '}'")
			} else if until != tokEOF {
				p.next()
			}
			return nodes[:idx]
		}
		n := p.parseNode()
		if n != nil {
			if len(pendingAnnotations) > 0 {
				switch x := n.(type) {
				case *Assignment:
					x.Annotations = append(x.Annotations, pendingAnnotations...)
				case *Block:
					x.Annotations = append(x.Annotations, pendingAnnotations...)
				}
				pendingAnnotations = nil
			}
			if idx < count {
				nodes[idx] = n
				idx++
			} else {
				nodes = append(nodes, n)
				idx = len(nodes)
				count = idx
			}
		} else {
			pendingAnnotations = nil
			p.recoverLine()
		}
	}
}

// countNodes scans ahead counting top-level nodes in the upcoming node list
// (identifiers/strings/numbers/blocks at brace depth zero after a separator).
// It is a capacity hint only: underestimates fall back to append growth.
func (p *parser) countNodes(until tokenKind) int {
	count := 0
	depth := 0
	atStart := true
	for i := p.pos; i < len(p.toks); i++ {
		t := p.toks[i]
		if t.kind == tokEOF {
			break
		}
		if depth == 0 && until != tokEOF && t.kind == until {
			break
		}
		if depth == 0 && atStart && t.kind == tokOperator && t.text == "@" {
			// Annotation line: not a node; the annotated node follows.
			for i < len(p.toks) && p.toks[i].kind != tokNewline && p.toks[i].kind != tokEOF {
				i++
			}
			continue
		}
		if depth == 0 && atStart {
			switch t.kind {
			case tokIdent, tokString, tokNumber, tokLBrace:
				count++
				atStart = false
			case tokOperator:
				if t.text == "&" || t.text == "!" || t.text == "-" {
					count++
					atStart = false
				}
			case tokLParen:
				count++
				atStart = false
			}
		}
		switch t.kind {
		case tokLBrace, tokLBracket, tokLParen:
			depth++
		case tokRBrace, tokRBracket, tokRParen:
			if depth > 0 {
				depth--
			}
			if depth == 0 && t.kind == tokRBrace {
				atStart = true
				continue
			}
		case tokNewline:
			if depth == 0 {
				atStart = true
				continue
			}
		case tokOperator:
			if depth == 0 && t.text == ";" {
				atStart = true
				continue
			}
		}
		if depth == 0 && t.kind != tokNewline {
			atStart = false
		}
	}
	return count
}

// reserveValues reserves count slots in the value arena and returns the
// segment (three-index, append-safe). Used for list/call item slices.
func (p *parser) reserveValues(count int) []Value {
	start := len(p.valueArena)
	if cap(p.valueArena)-start < count {
		grown := make([]Value, start, start+count+8)
		copy(grown, p.valueArena)
		p.valueArena = grown
	}
	p.valueArena = p.valueArena[:start+count]
	return p.valueArena[start : start+count : start+count]
}

// countListItems counts top-level items/args from the current position
// (just after '[' or '(') up to the matching close token.
func (p *parser) countListItems(closeKind tokenKind) int {
	count := 0
	depth := 0
	atStart := true
	for i := p.pos; i < len(p.toks); i++ {
		t := p.toks[i]
		if t.kind == tokEOF {
			break
		}
		if depth == 0 && t.kind == closeKind {
			break
		}
		if depth == 0 && atStart && t.kind != tokNewline && t.kind != tokComma {
			count++
			atStart = false
		}
		switch t.kind {
		case tokLBrace, tokLBracket, tokLParen:
			depth++
		case tokRBrace, tokRBracket, tokRParen:
			if depth > 0 {
				depth--
			}
		case tokComma:
			if depth == 0 {
				atStart = true
			}
		}
	}
	return count
}

func (p *parser) nodeCapacity(until tokenKind) int {
	remaining := len(p.toks) - p.pos
	if remaining <= 0 {
		return 0
	}
	if until == tokEOF {
		capHint := remaining / 5
		if capHint < 4 {
			return 4
		}
		if capHint > 32 {
			return 32
		}
		return capHint
	}
	if remaining < 16 {
		return 2
	}
	return 4
}

// parseAnnotation parses @name, @name(arg), @name("arg") and returns the
// normalized "name(arg)" form.
func (p *parser) parseAnnotation() (string, bool) {
	at := p.next() // @
	if p.peek().kind != tokIdent {
		p.errorCode(at, CodeSyntaxDeclaration, "expected annotation name after @")
		p.recoverLine()
		return "", false
	}
	name := p.next().text
	if p.peek().kind != tokLParen {
		return name, true
	}
	p.next()
	var args []string
	for p.peek().kind != tokRParen && p.peek().kind != tokEOF && p.peek().kind != tokNewline {
		t := p.next()
		if t.kind == tokComma {
			continue
		}
		args = append(args, t.text)
	}
	if p.peek().kind == tokRParen {
		p.next()
	}
	return name + "(" + strings.Join(args, ",") + ")", true
}

func (p *parser) parseNode() Node {
	t := p.peek()
	if t.kind == tokOperator && t.text == "&" {
		return p.parseSpread()
	}
	if t.kind == tokLBrace {
		lb := p.next()
		body := p.parseNodes(tokRBrace)
		return p.allocObject(Object{Fields: body, Span: lb.span})
	}
	if t.kind == tokOperator && (t.text == "!" || t.text == "-") {
		return p.parseExprNode(p.next())
	}
	if t.kind == tokLParen {
		return p.parseExprNode(p.next())
	}
	if t.kind != tokIdent && t.kind != tokString && t.kind != tokNumber {
		p.errorCode(t, CodeSyntaxDeclaration, "expected declaration, assignment, or block")
		return nil
	}
	if t.kind == tokNumber {
		name := p.next()
		if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			return p.allocAssignment(Assignment{Name: name.text, Value: p.allocReference(Reference{Path: "", Span: name.span}), Span: name.span})
		}
		v := p.parseValueUntilLine()
		return p.allocAssignment(Assignment{Name: name.text, Value: v, Span: spanJoin(name.span, v.GetSpan())})
	}
	if t.kind == tokString {
		name := p.next()
		if p.peek().kind == tokLBrace {
			lb := p.next()
			return p.allocAssignment(Assignment{Name: name.text, Value: p.allocObject(Object{Fields: p.parseNodes(tokRBrace), Span: spanJoin(name.span, lb.span)}), Span: name.span})
		}
		if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			return p.allocAssignment(Assignment{Name: name.text, Value: p.allocLiteral(Literal{Type: "string", Data: boxedString(name.text), Span: name.span}), Span: name.span})
		}
		v := p.parseValueUntilLine()
		return p.allocAssignment(Assignment{Name: name.text, Value: v, Span: spanJoin(name.span, v.GetSpan())})
	}
	switch t.text {
	case "let":
		if p.letDeclAhead() {
			return p.parseLet()
		}
	case "fn":
		if p.peekN(1).kind == tokIdent && p.peekN(2).kind == tokLParen {
			return p.parseFn()
		}
	case "import":
		// `import <id> { ... }` is a block whose type happens to be a
		// keyword, not an import declaration (which requires a string
		// path); let the generic block path below handle it. (Here the
		// name token is not yet consumed, hence peekN offsets.)
		if !(p.peekN(1).kind == tokIdent && p.peekN(2).kind == tokLBrace) {
			return p.parseImport()
		}
	case "param":
		if p.peekN(1).kind == tokIdent {
			return p.parseParam()
		}
	case "const":
		if p.peekN(1).kind == tokIdent {
			return p.parseConst()
		}
	case "schema":
		if p.peekN(1).kind == tokIdent && p.peekN(2).kind == tokLBrace {
			return p.parseSchema()
		}
	case "type":
		if p.peekN(1).kind == tokIdent && p.peekN(2).kind == tokEqual {
			return p.parseTypeDecl()
		}
		if p.peekN(1).kind == tokIdent && p.peekN(2).kind != tokLBrace {
			return p.parseLineStringAssignment(p.next())
		}
		// `type <id> { ... }` is a block, not a line-string assignment.
	}
	name := p.next()
	name.text = strings.TrimSuffix(name.text, ":")
	if name.text == "override" && p.peek().kind == tokIdent && p.peekN(1).kind == tokString && p.peekN(2).kind == tokLBrace {
		targetType := p.next()
		targetID := p.next()
		bodyStart := p.next()
		return p.allocBlock(Block{Type: "override", ID: targetType.text + "." + targetID.text, Body: p.parseNodes(tokRBrace), Span: spanJoin(name.span, bodyStart.span)})
	}
	if name.text == "use" && p.peek().kind == tokIdent && p.peekN(1).kind == tokString && p.peekN(2).kind == tokLBrace {
		targetType := p.next()
		targetID := p.next()
		bodyStart := p.next()
		return p.allocBlock(Block{Type: "use", ID: targetType.text + "." + targetID.text, Body: p.parseNodes(tokRBrace), Span: spanJoin(name.span, bodyStart.span)})
	}
	if name.text == "when" && p.peek().kind != tokLBrace && p.conditionalBlockAhead() {
		return p.parseConditionalBlock(name)
	}
	if strings.EqualFold(name.text, "not") && p.peek().kind != tokLBrace && p.peek().kind != tokEqual && !p.namedBlockAhead() {
		return p.parseExprNode(name)
	}
	if p.peek().kind == tokLParen && p.peek().span.Start.Offset <= name.span.End.Offset {
		// `name(args)` with no gap is a call statement. With a gap
		// (`x (4 + 2)`) it is an assignment of a parenthesized
		// expression — the form diagnostics themselves suggest — so
		// fall through to the assignment path below.
		return p.parseExprNode(name)
	}
	// Command-statement keywords (map/field/include) are also legitimate
	// block types: `map basic { ... }`, `field type { ... }` and the
	// unnamed `include { ... }` must parse as blocks, not raw $expr.
	// Only the non-block command forms (`map "x" to y`, `field user_uid`,
	// `include "path"`) stay command statements.
	if isCommandStatement(name.text) && p.peek().kind != tokLBrace && !p.namedBlockAhead() {
		return p.parseExprNode(name)
	}
	if p.peek().kind == tokDot && p.dottedAssignmentAhead() {
		return p.parseDottedAssignment(name)
	}
	if name.text == "override" && p.peek().kind == tokIdent && p.peekN(1).kind == tokLBrace {
		target := p.next()
		bodyStart := p.next()
		return p.allocBlock(Block{Type: "override", ID: target.text, Body: p.parseNodes(tokRBrace), Span: spanJoin(name.span, bodyStart.span)})
	}
	if p.peek().kind == tokString && p.peekN(1).kind == tokLBrace {
		id := p.next()
		bodyStart := p.next()
		return p.allocBlock(Block{Type: name.text, ID: id.text, Body: p.parseNodes(tokRBrace), Span: spanJoin(name.span, bodyStart.span)})
	}
	if p.peek().kind == tokNumber && p.peekN(1).kind == tokLBrace {
		id := p.next()
		bodyStart := p.next()
		return p.allocBlock(Block{Type: name.text, ID: id.text, Body: p.parseNodes(tokRBrace), Span: spanJoin(name.span, bodyStart.span)})
	}
	if p.peek().kind == tokIdent && p.peekN(1).kind == tokLBrace {
		id := p.next()
		bodyStart := p.next()
		return p.allocBlock(Block{Type: name.text, ID: id.text, Body: p.parseNodes(tokRBrace), Span: spanJoin(name.span, bodyStart.span)})
	}
	if p.peek().kind == tokIdent && (p.peekN(1).kind == tokString || p.peekN(1).kind == tokHeredoc) {
		kind := p.next()
		val := p.parseValue()
		obj := p.allocObject(Object{Fields: []Node{
			p.allocAssignment(Assignment{Name: "type", Value: p.allocLiteral(Literal{Type: "identifier", Data: boxedString(kind.text), Span: kind.span}), Span: kind.span}),
			p.allocAssignment(Assignment{Name: "value", Value: val, Span: val.GetSpan()}),
		}, Span: spanJoin(kind.span, val.GetSpan())})
		return p.allocAssignment(Assignment{Name: name.text, Value: obj, Span: spanJoin(name.span, val.GetSpan())})
	}
	if p.peek().kind == tokLBrace {
		lb := p.next()
		body := p.parseNodes(tokRBrace)
		if isKnownBlock(name.text) || isCapitalizedBlockName(name.text) {
			return p.allocBlock(Block{Type: name.text, Body: body, Span: spanJoin(name.span, lb.span)})
		}
		return p.allocAssignment(Assignment{Name: name.text, Value: p.blockValue(name.text, body, spanJoin(name.span, lb.span)), Span: name.span})
	}
	if p.startsExpressionAfterName() {
		return p.parseExprNode(name)
	}
	sawEqual := false
	if p.peek().kind == tokEqual {
		sawEqual = true
		p.next()
	}
	if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
		if sawEqual {
			p.errorCode(p.peek(), CodeSyntaxValue, "expected value after '='")
			return nil
		}
		return p.allocAssignment(Assignment{Name: name.text, Value: p.allocReference(Reference{Path: "", Span: name.span}), Span: name.span})
	}
	v := p.parseValueUntilLine()
	return p.allocAssignment(Assignment{Name: name.text, Value: v, Span: spanJoin(name.span, v.GetSpan())})
}

func (p *parser) parseSpread() Node {
	start := p.next()
	target := p.parseSpreadTarget()
	sp := spanJoin(start.span, target.span)
	var body []Node
	if p.peek().kind == tokLBrace {
		lb := p.next()
		sp = spanJoin(sp, lb.span)
		body = p.parseNodes(tokRBrace)
		if len(body) > 0 {
			sp = spanJoin(sp, body[len(body)-1].GetSpan())
		}
	}
	return p.allocSpread(Spread{Target: target.text, Body: body, Span: sp})
}

func (p *parser) parseSpreadTarget() token {
	t := p.peek()
	if t.kind != tokIdent && t.kind != tokString && t.kind != tokNumber {
		p.error(t, "expected spread target")
		return token{text: "", span: t.span}
	}
	first := p.next()
	sp := first.span
	if p.peek().kind != tokDot {
		return token{text: first.text, span: sp}
	}
	var b strings.Builder
	b.Grow(32)
	b.WriteString(first.text)
	for p.peek().kind == tokDot {
		p.next()
		next := p.peek()
		if next.kind != tokIdent && next.kind != tokString && next.kind != tokNumber {
			p.error(next, "expected spread target path segment")
			break
		}
		part := p.next()
		b.WriteByte('.')
		b.WriteString(part.text)
		sp = spanJoin(sp, part.span)
	}
	return token{text: b.String(), span: sp}
}

// conditionalBlockAhead reports whether the upcoming tokens form a
// `when <condition> { ... }` block, i.e. a `{` appears before the
// condition's line ends. Without this check, `when` used as a plain
// attribute (e.g. `when "some expression"`) would be misparsed as an
// unterminated conditional block.
func (p *parser) conditionalBlockAhead() bool {
	depth := 0
	for i := p.pos; i < len(p.toks); i++ {
		t := p.toks[i]
		if depth == 0 && t.kind == tokLBrace {
			return true
		}
		if depth == 0 && (t.kind == tokNewline || t.kind == tokRBrace || t.kind == tokEOF) {
			return false
		}
		if t.kind == tokLBracket || t.kind == tokLParen {
			depth++
		}
		if t.kind == tokRBracket || t.kind == tokRParen {
			depth--
		}
	}
	return false
}

func (p *parser) parseConditionalBlock(first token) Node {
	start := first.span
	depth := 0
	rawStart := first.span.End.Offset
	rawEnd := rawStart
	for {
		t := p.peek()
		if t.kind == tokEOF || (depth == 0 && t.kind == tokLBrace) {
			break
		}
		if t.kind == tokLBracket || t.kind == tokLParen {
			depth++
		}
		if t.kind == tokRBracket || t.kind == tokRParen {
			depth--
		}
		rawEnd = p.next().span.End.Offset
	}
	bodyStart := p.expect(tokLBrace, "expected conditional block body")
	body := p.parseNodes(tokRBrace)
	cond := p.allocExpr(Expr{Raw: p.rawExpr(rawStart, rawEnd), Span: spanJoin(start, bodyStart.span)})
	return p.allocBlock(Block{Type: first.text, ID: cond.Raw, Body: body, Span: spanJoin(start, bodyStart.span)})
}

// namedBlockAhead reports whether the upcoming tokens are `<id> {`, the
// tail of a named block `type id { ... }` whose type token has already
// been consumed. It is the disambiguator that lets builtin/keyword names
// (map, field, include, not, import, type, ...) serve as block types
// without disturbing their statement/declaration forms, which never have
// an identifier/string/number immediately followed by '{'.
func (p *parser) namedBlockAhead() bool {
	id := p.peek()
	if id.kind != tokIdent && id.kind != tokString && id.kind != tokNumber {
		return false
	}
	return p.peekN(1).kind == tokLBrace
}

func (p *parser) startsExpressionAfterName() bool {
	t := p.peek()
	// A unary !/+ after a field name is an assignment value
	// (`x !true`, `x +5`), not an expression statement — unless it is
	// a compound assignment (`score += 1`, operator followed by '=').
	// Spaced `-` stays an expression statement (`x - 5` is subtraction
	// syntax and errors as such; `x -5` is the negative literal).
	if t.kind == tokOperator && (t.text == "!" || t.text == "+") &&
		p.peekN(1).kind != tokEqual {
		return false
	}
	return t.kind == tokDot || t.kind == tokOperator || (t.kind == tokIdent && isExprOperator(t.text))
}

func (p *parser) dottedAssignmentAhead() bool {
	i := p.pos
	for i+1 < len(p.toks) && p.toks[i].kind == tokDot && p.toks[i+1].kind == tokIdent {
		i += 2
	}
	if i >= len(p.toks) {
		return false
	}
	t := p.toks[i]
	if t.kind == tokNewline || t.kind == tokRBrace || t.kind == tokEOF {
		return false
	}
	if t.kind == tokLParen {
		return false
	}
	if t.kind == tokOperator || (t.kind == tokIdent && isExprOperator(t.text)) {
		return false
	}
	return true
}

func (p *parser) parseDottedAssignment(first token) Node {
	name := p.collectRef(first)
	if p.peek().kind == tokEqual {
		p.next()
	}
	v := p.parseValueUntilLine()
	return p.allocAssignment(Assignment{Name: name, Value: v, Span: spanJoin(first.span, v.GetSpan())})
}

func (p *parser) parseExprNode(first token) Node {
	start := first.span
	startIdx := p.pos - 1 // first token already consumed by every caller
	depth := 0
	rawStart := first.span.Start.Offset
	rawEnd := first.span.End.Offset
	for {
		t := p.peek()
		if t.kind == tokEOF || (depth == 0 && (t.kind == tokNewline || t.kind == tokRBrace)) {
			break
		}
		if t.kind == tokLBrace || t.kind == tokLBracket || t.kind == tokLParen {
			depth++
		}
		if t.kind == tokRBrace || t.kind == tokRBracket || t.kind == tokRParen {
			depth--
		}
		rawEnd = p.next().span.End.Offset
	}
	end := start
	if p.pos > 0 {
		end = p.toks[p.pos-1].span
	}
	out := p.allocExpr(Expr{Raw: p.rawExpr(rawStart, rawEnd), Span: spanJoin(start, end)})
	// An expression statement that starts with an operator/paren/not but
	// contains no operand at all (`!!!`, `---`, `(((`, a lone `!`) is
	// garbage, not an expression: it previously slipped through as a
	// silent $expr because validation filters "unexpected expression
	// token" errors. Report it here, with position. Lines containing
	// operands are left alone — juxtaposed conditions (`!a !b`) and
	// command statements are validated elsewhere.
	if first.kind == tokOperator || first.kind == tokLParen || strings.EqualFold(first.text, "not") {
		hasOperand := false
		for i := startIdx; i < p.pos && i < len(p.toks); i++ {
			switch p.toks[i].kind {
			case tokIdent, tokNumber, tokString, tokHeredoc:
				if !strings.EqualFold(p.toks[i].text, "not") {
					hasOperand = true
				}
			}
		}
		if !hasOperand {
			if _, err := CompileExpression(out.Raw); err != nil {
				p.errorCode(first, CodeInvalidExpression, "invalid expression: "+err.Error())
			}
		}
	}
	return p.allocAssignment(Assignment{Name: "$expr", Value: out, Span: out.Span})
}

func (p *parser) parseLineStringAssignment(name token) Node {
	rawStart := p.peek().span.Start.Offset
	rawEnd := rawStart
	depth := 0
	for {
		t := p.peek()
		if t.kind == tokEOF || (depth == 0 && (t.kind == tokNewline || t.kind == tokRBrace)) {
			break
		}
		if t.kind == tokLBrace || t.kind == tokLBracket || t.kind == tokLParen {
			depth++
		}
		if t.kind == tokRBrace || t.kind == tokRBracket || t.kind == tokRParen {
			depth--
		}
		rawEnd = p.next().span.End.Offset
	}
	sp := name.span
	if p.pos > 0 {
		sp = spanJoin(sp, p.toks[p.pos-1].span)
	}
	return p.allocAssignment(Assignment{
		Name:  name.text,
		Value: p.allocLiteral(Literal{Type: "string", Data: boxedString(p.rawExpr(rawStart, rawEnd)), Span: sp}),
		Span:  sp,
	})
}

// letDeclAhead reports whether the upcoming tokens are a let declaration
// rather than a field that happens to be named "let": `let name = ...`,
// `let name type = ...`, or `let { a, b } = ...`.
func (p *parser) letDeclAhead() bool {
	if p.peekN(1).kind == tokLBrace {
		// Destructuring: only identifiers/commas/newlines up to '}', then '='.
		for i := p.pos + 2; i < len(p.toks); i++ {
			t := p.toks[i]
			if t.kind == tokRBrace {
				return i+1 < len(p.toks) && p.toks[i+1].kind == tokEqual
			}
			if t.kind != tokIdent && t.kind != tokComma && t.kind != tokNewline {
				return false
			}
		}
		return false
	}
	if p.peekN(1).kind != tokIdent {
		return false
	}
	// let name = ... | let name type = ... | let name list<int> = ...
	for i := p.pos + 2; i < len(p.toks) && i < p.pos+12; i++ {
		t := p.toks[i]
		if t.kind == tokEqual {
			return true
		}
		if t.kind == tokNewline || t.kind == tokRBrace || t.kind == tokEOF || t.kind == tokLBrace {
			return false
		}
	}
	return false
}

func (p *parser) parseLet() Node {
	start := p.next() // let
	decl := p.allocLet(LetDecl{Span: start.span})
	if p.peek().kind == tokLBrace {
		p.next()
		decl.Destructure = true
		for {
			p.skipNodeSeparators()
			if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
				p.next()
				break
			}
			name := p.expect(tokIdent, "expected name in let destructuring pattern")
			decl.Names = append(decl.Names, name.text)
		}
	} else {
		name := p.expect(tokIdent, "expected let binding name")
		decl.Names = []string{name.text}
		if p.peek().kind != tokEqual {
			// Optional type annotation: let workers int = ...
			decl.Type = p.parseFnType()
		}
	}
	if p.peek().kind != tokEqual {
		p.errorCode(p.peek(), CodeSyntaxValue, "expected '=' in let declaration")
		p.recoverLine()
		return decl
	}
	p.next()
	if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
		p.errorCode(p.peek(), CodeSyntaxValue, "expected value after '=' in let declaration")
		return decl
	}
	decl.Value = p.parseBindingValue()
	decl.Span = spanJoin(start.span, decl.Value.GetSpan())
	return decl
}

// parseFnType collects a type expression (int, list<string>, map<string, int>,
// string|int, float?) stopping before ',', ')', '=', '=>' or '{'.
func (p *parser) parseFnType() string {
	var b strings.Builder
	depth := 0
	for {
		t := p.peek()
		if t.kind == tokEOF || t.kind == tokNewline || t.kind == tokRBrace {
			break
		}
		if depth == 0 && (t.kind == tokComma || t.kind == tokRParen || t.kind == tokEqual || t.kind == tokLBrace) {
			break
		}
		if t.text == "<" || t.text == "[" {
			depth++
		}
		if (t.text == ">" || t.text == "]") && depth > 0 {
			// A '>' at depth 0 after '=' was already excluded; inside
			// generics it closes the bracket.
			depth--
		} else if t.text == ">" && depth == 0 {
			break
		}
		text := p.next().text
		if text == "," {
			b.WriteString(", ")
		} else {
			b.WriteString(text)
		}
	}
	return b.String()
}

// fnArrowAhead reports whether the next tokens are => or ->.
func (p *parser) fnArrowAhead() bool {
	t, n := p.peek(), p.peekN(1)
	return (t.kind == tokEqual && n.kind == tokOperator && n.text == ">") ||
		(t.kind == tokOperator && t.text == "-" && n.kind == tokOperator && n.text == ">")
}

func (p *parser) parseFn() Node {
	start := p.next() // fn
	name := p.expect(tokIdent, "expected function name after fn")
	decl := p.allocFn(FnDecl{Name: name.text, Span: spanJoin(start.span, name.span)})
	p.expect(tokLParen, "expected '(' after function name")
	for {
		p.skipNewlines()
		if p.peek().kind == tokRParen || p.peek().kind == tokEOF {
			p.next()
			break
		}
		paramTok := p.expect(tokIdent, "expected parameter name")
		param := FnParam{Name: paramTok.text, Span: paramTok.span}
		if p.peek().kind != tokComma && p.peek().kind != tokRParen && p.peek().kind != tokNewline {
			param.Type = p.parseFnType()
		}
		decl.Params = append(decl.Params, param)
		p.skipNewlines()
		if p.peek().kind == tokComma {
			p.next()
		}
	}
	// Optional return type before => or {.
	if p.peek().kind == tokIdent {
		decl.ReturnType = p.parseFnType()
	}
	switch {
	case p.fnArrowAhead():
		p.next()
		p.next()
		p.skipNewlines()
		decl.Body = p.captureExprRaw()
	case p.peek().kind == tokLBrace:
		lb := p.next()
		body := p.captureBlockRaw(lb)
		decl.Body = fnBlockBodyToExpr(body, p, name)
	default:
		p.errorCode(p.peek(), CodeSyntaxValue, "expected '=>' or '{' in fn declaration")
		p.recoverLine()
	}
	if p.pos > 0 {
		decl.Span = spanJoin(start.span, p.toks[p.pos-1].span)
	}
	return decl
}

// captureExprRaw captures one expression's raw source: tokens up to a
// newline at bracket depth zero, continuing across lines while brackets
// are open or the line ends with an operator/comma.
func (p *parser) captureExprRaw() string {
	if p.peek().kind == tokEOF {
		return ""
	}
	rawStart := p.peek().span.Start.Offset
	rawEnd := rawStart
	depth := 0
	for {
		t := p.peek()
		if t.kind == tokEOF {
			break
		}
		if t.kind == tokNewline && depth == 0 {
			// Continue only if previous token suggests continuation.
			prev := token{}
			if p.pos > 0 {
				prev = p.toks[p.pos-1]
			}
			if prev.kind == tokOperator || prev.kind == tokComma || prev.kind == tokEqual {
				p.next()
				continue
			}
			break
		}
		if t.kind == tokRBrace && depth == 0 {
			break
		}
		if t.kind == tokLBrace || t.kind == tokLBracket || t.kind == tokLParen {
			depth++
		}
		if t.kind == tokRBrace || t.kind == tokRBracket || t.kind == tokRParen {
			depth--
		}
		rawEnd = p.next().span.End.Offset
	}
	return p.rawExpr(rawStart, rawEnd)
}

// captureBlockRaw captures the raw source inside a { ... } block whose
// opening brace was just consumed, consuming the closing brace.
func (p *parser) captureBlockRaw(lb token) string {
	rawStart := lb.span.End.Offset
	rawEnd := rawStart
	depth := 1
	for {
		t := p.peek()
		if t.kind == tokEOF {
			break
		}
		if t.kind == tokLBrace {
			depth++
		}
		if t.kind == tokRBrace {
			depth--
			if depth == 0 {
				rawEnd = t.span.Start.Offset
				p.next()
				break
			}
		}
		rawEnd = p.next().span.End.Offset
	}
	if rawStart > rawEnd {
		return ""
	}
	return strings.TrimSpace(p.source[rawStart:rawEnd])
}

// fnBlockBodyToExpr converts a block fn body — optional let lines followed
// by `return <expr>` (or a bare final expression) — into one expression,
// chaining lets as expression-level let bindings.
func fnBlockBodyToExpr(body string, p *parser, name token) string {
	var lets []string
	var result string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ";"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "let ") {
			lets = append(lets, strings.TrimSpace(strings.TrimPrefix(line, "let ")))
			continue
		}
		if strings.HasPrefix(line, "return ") {
			result = strings.TrimSpace(strings.TrimPrefix(line, "return "))
			continue
		}
		if result == "" {
			result = line
			continue
		}
		p.errorCode(name, CodeSyntaxValue, "fn block body supports let lines and one return expression")
		return result
	}
	if result == "" {
		p.errorCode(name, CodeSyntaxValue, "fn block body requires a return expression")
		return "null"
	}
	for i := len(lets) - 1; i >= 0; i-- {
		result = "let " + lets[i] + " in " + result
	}
	return result
}

func (p *parser) parseImport() Node {
	start := p.next()
	path := p.expect(tokString, "expected import path string")
	imp := p.allocImport(ImportDecl{Path: path.text, Span: spanJoin(start.span, path.span)})
	if p.peek().kind == tokIdent && p.peek().text == "as" {
		p.next()
		alias := p.expect(tokIdent, "expected import alias")
		imp.Alias = alias.text
		imp.Span = spanJoin(imp.Span, alias.span)
	}
	return imp
}

func (p *parser) parseParam() Node {
	start := p.next()
	name := p.expect(tokIdent, "expected param name")
	typ := p.parseSchemaType()
	param := p.allocParam(ParamDecl{Name: name.text, Type: typ, Span: spanJoin(start.span, name.span)})
	if p.peek().kind == tokLBrace {
		lb := p.next()
		param.Span = spanJoin(param.Span, lb.span)
		for {
			p.skipNewlines()
			if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
				if p.peek().kind == tokRBrace {
					param.Span = spanJoin(param.Span, p.next().span)
				}
				return param
			}
			key := p.expect(tokIdent, "expected param option")
			switch key.text {
			case "required":
				v := p.parseBindingValue()
				if lit, ok := v.(*Literal); ok {
					if b, ok := lit.Data.(bool); ok {
						param.Required = b
					}
				}
			case "default":
				param.Default = p.parseBindingValue()
			case "description", "doc":
				param.Description = p.schemaStringClause()
			default:
				p.skipLineTail()
			}
		}
	}
	return param
}

func (p *parser) parseTypeDecl() Node {
	start := p.next()
	name := p.expect(tokIdent, "expected type alias name")
	if p.peek().kind == tokEqual {
		p.next()
	}
	typ := p.parseSchemaType()
	return p.allocTypeDecl(TypeDecl{Name: name.text, Type: typ, Span: spanJoin(start.span, name.span)})
}

func (p *parser) parseConst() Node {
	start := p.next()
	name := p.expect(tokIdent, "expected constant name")
	if p.peek().kind == tokEqual {
		p.next()
	}
	v := p.parseBindingValue()
	return p.allocConst(ConstDecl{Name: name.text, Value: v, Span: spanJoin(start.span, v.GetSpan())})
}

// upsertSchemaField merges field into fields by name (linear: schemas are
// small, and this avoids a map allocation per schema).
func upsertSchemaField(fields []SchemaField, field SchemaField) []SchemaField {
	for i := range fields {
		if fields[i].Name == field.Name {
			fields[i] = mergeSchemaField(fields[i], field)
			return fields
		}
	}
	return append(fields, field)
}

func (p *parser) parseSchema() Node {
	start := p.next()
	name := p.expect(tokIdent, "expected schema name")
	p.expect(tokLBrace, "expected schema body")
	s := p.allocSchema(SchemaDecl{Name: name.text, Span: spanJoin(start.span, name.span), Fields: make([]SchemaField, 0, 8)})
	for {
		p.skipNewlines()
		if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			if p.peek().kind == tokRBrace {
				s.Span = spanJoin(s.Span, p.next().span)
			}
			return s
		}
		if p.peek().kind == tokIdent && p.peek().text == "type" {
			p.parseLegacySchemaTypeClause(s)
			continue
		}
		if p.peek().kind == tokIdent && p.peekN(1).kind == tokLBrace {
			name := p.next()
			p.next()
			switch name.text {
			case "options":
				s.Options = p.parseSchemaOptionsBlock()
			case "fields":
				for _, field := range p.parseSchemaFieldsSection() {
					s.Fields = upsertSchemaField(s.Fields, field)
				}
			default:
				if s.Sections == nil {
					s.Sections = map[string]Value{}
				}
				s.Sections[name.text] = p.allocObject(Object{Fields: p.parseNodes(tokRBrace), Span: name.span})
			}
			continue
		}
		s.Fields = upsertSchemaField(s.Fields, p.parseSchemaField())
	}
}

func (p *parser) parseSchemaOptionsBlock() map[string]Value {
	options := make(map[string]Value, 8)
	for {
		p.skipNewlines()
		if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			if p.peek().kind == tokRBrace {
				p.next()
			}
			return options
		}
		name := p.expect(tokIdent, "expected schema option name")
		if p.peek().kind == tokEqual {
			p.next()
		}
		if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			options[name.text] = p.allocLiteral(Literal{Type: "bool", Data: true, Span: name.span})
			continue
		}
		options[name.text] = p.parseBindingValue()
	}
}

func (p *parser) parseSchemaFieldsSection() []SchemaField {
	fields := make([]SchemaField, 0, 16)
	for {
		p.skipNewlines()
		if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			if p.peek().kind == tokRBrace {
				p.next()
			}
			return fields
		}
		fields = append(fields, p.parseSchemaSectionField())
	}
}

func (p *parser) parseSchemaSectionField() SchemaField {
	name := p.parseSchemaFieldName()
	field := SchemaField{Name: name.text, Required: false, Span: name.span}
	field.Type = p.parseSchemaType()
	for p.peek().kind != tokNewline && p.peek().kind != tokRBrace && p.peek().kind != tokEOF {
		if p.peek().kind == tokLBrace {
			p.next()
			for {
				p.skipNewlines()
				if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
					if p.peek().kind == tokRBrace {
						field.Span = spanJoin(field.Span, p.next().span)
					}
					break
				}
				if p.peek().kind == tokIdent && (p.peek().text == "required" || p.peek().text == "optional") {
					field.Fields = append(field.Fields, p.parseSchemaField())
					continue
				}
				if p.peek().kind == tokIdent && p.parseSchemaFieldBlockClause(&field) {
					continue
				}
				p.skipLineTail()
			}
			continue
		}
		if p.peek().kind != tokIdent {
			p.next()
			continue
		}
		switch p.peek().text {
		case "required":
			p.next()
			field.Required = true
		case "optional":
			p.next()
			field.Required = false
		default:
			if !p.parseSchemaFieldBlockClause(&field) {
				p.skipLineTail()
			}
		}
	}
	return field
}

func (p *parser) parseLegacySchemaTypeClause(s *SchemaDecl) {
	p.next()
	name := p.parseSchemaFieldName()
	typ := p.parseSchemaType()
	if typ == "" {
		typ = "any"
	}
	field := SchemaField{Name: name.text, Type: typ, Span: name.span}
	s.Fields = upsertSchemaField(s.Fields, field)
}

func mergeSchemaField(base, next SchemaField) SchemaField {
	if next.Required {
		base.Required = true
	}
	if base.Type == "" || base.Type == "any" {
		base.Type = next.Type
	}
	if next.Ref != "" {
		base.Ref = next.Ref
	}
	if next.Const != nil {
		base.Const = next.Const
	}
	if next.Default != nil {
		base.Default = next.Default
	}
	if len(next.Enum) > 0 {
		base.Enum = next.Enum
	}
	if len(next.Fields) > 0 {
		base.Fields = next.Fields
	}
	if next.Items != "" {
		base.Items = next.Items
	}
	if len(next.PrefixItems) > 0 {
		base.PrefixItems = next.PrefixItems
	}
	if next.Contains != "" {
		base.Contains = next.Contains
	}
	if next.Description != "" {
		base.Description = next.Description
	}
	if next.Title != "" {
		base.Title = next.Title
	}
	if next.Deprecated != "" {
		base.Deprecated = next.Deprecated
	}
	base.Sensitive = base.Sensitive || next.Sensitive
	base.Generated = base.Generated || next.Generated
	base.Derived = base.Derived || next.Derived
	base.ReadOnly = base.ReadOnly || next.ReadOnly
	base.WriteOnly = base.WriteOnly || next.WriteOnly
	base.Nullable = base.Nullable || next.Nullable
	base.UniqueItems = base.UniqueItems || next.UniqueItems
	if next.ClosedSet {
		base.ClosedSet = true
		base.Closed = next.Closed
	}
	if next.AdditionalProperties != nil {
		base.AdditionalProperties = next.AdditionalProperties
	}
	if next.Min != nil {
		base.Min = next.Min
	}
	if next.Max != nil {
		base.Max = next.Max
	}
	if next.ExclusiveMin != nil {
		base.ExclusiveMin = next.ExclusiveMin
	}
	if next.ExclusiveMax != nil {
		base.ExclusiveMax = next.ExclusiveMax
	}
	if next.MultipleOf != nil {
		base.MultipleOf = next.MultipleOf
	}
	if next.MinLen != nil {
		base.MinLen = next.MinLen
	}
	if next.MaxLen != nil {
		base.MaxLen = next.MaxLen
	}
	if next.MinItems != nil {
		base.MinItems = next.MinItems
	}
	if next.MaxItems != nil {
		base.MaxItems = next.MaxItems
	}
	if next.MinProps != nil {
		base.MinProps = next.MinProps
	}
	if next.MaxProps != nil {
		base.MaxProps = next.MaxProps
	}
	if next.Pattern != "" {
		base.Pattern = next.Pattern
	}
	if next.Format != "" {
		base.Format = next.Format
	}
	if next.ContentEncoding != "" {
		base.ContentEncoding = next.ContentEncoding
	}
	if next.ContentMediaType != "" {
		base.ContentMediaType = next.ContentMediaType
	}
	if len(next.Examples) > 0 {
		base.Examples = next.Examples
	}
	if next.PatternProperties != nil {
		base.PatternProperties = next.PatternProperties
	}
	if next.DependentRequired != nil {
		base.DependentRequired = next.DependentRequired
	}
	if next.LTField != "" {
		base.LTField = next.LTField
	}
	if next.LTEField != "" {
		base.LTEField = next.LTEField
	}
	if next.GTField != "" {
		base.GTField = next.GTField
	}
	if next.GTEField != "" {
		base.GTEField = next.GTEField
	}
	if next.EqField != "" {
		base.EqField = next.EqField
	}
	if len(next.AllOf) > 0 {
		base.AllOf = next.AllOf
	}
	if len(next.AnyOf) > 0 {
		base.AnyOf = next.AnyOf
	}
	if len(next.OneOf) > 0 {
		base.OneOf = next.OneOf
	}
	if next.Not != "" {
		base.Not = next.Not
	}
	if next.If != "" {
		base.If = next.If
	}
	if next.Then != "" {
		base.Then = next.Then
	}
	if next.Else != "" {
		base.Else = next.Else
	}
	if next.Classification != "" {
		base.Classification = next.Classification
	}
	if next.Audit != "" {
		base.Audit = next.Audit
	}
	if next.Explain != "" {
		base.Explain = next.Explain
	}
	if next.PII != "" {
		base.PII = next.PII
	}
	if next.PolicyTag != "" {
		base.PolicyTag = next.PolicyTag
	}
	if next.Owner != "" {
		base.Owner = next.Owner
	}
	if next.Severity != "" {
		base.Severity = next.Severity
	}
	if len(next.Extensions) > 0 {
		if base.Extensions == nil {
			base.Extensions = map[string]Value{}
		}
		for k, v := range next.Extensions {
			base.Extensions[k] = v
		}
	}
	return base
}

func (p *parser) parseSchemaField() SchemaField {
	if !p.enter(p.peek()) {
		return SchemaField{}
	}
	defer p.leave()
	req := p.expect(tokIdent, "expected required or optional")
	field := SchemaField{Required: req.text == "required", Span: req.span}
	name := p.parseSchemaFieldName()
	field.Name = name.text
	field.Span = spanJoin(field.Span, name.span)
	field.Type = p.parseSchemaType()
	if field.Type == "" && p.peek().kind == tokIdent && p.peek().text == "enum" {
		field.Type = "enum"
	}
	for p.peek().kind != tokNewline && p.peek().kind != tokRBrace && p.peek().kind != tokEOF {
		// One-line schemas: `required address string optional workers int`
		// — a required/optional after this field's type/clauses starts
		// the next field, it is not a clause of this one. (Previously it
		// hit the unknown-clause path and skipLineTail swallowed the
		// rest of the line, silently dropping the following fields.)
		if p.peek().kind == tokIdent && (p.peek().text == "required" || p.peek().text == "optional") {
			break
		}
		if p.peek().kind == tokLBrace {
			p.next()
			for {
				p.skipNewlines()
				if p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
					if p.peek().kind == tokRBrace {
						field.Span = spanJoin(field.Span, p.next().span)
					}
					break
				}
				if p.peek().kind == tokIdent && (p.peek().text == "required" || p.peek().text == "optional") {
					field.Fields = append(field.Fields, p.parseSchemaField())
					continue
				}
				if p.peek().kind == tokIdent && p.parseSchemaFieldBlockClause(&field) {
					continue
				}
				p.skipLineTail()
			}
			continue
		}
		if p.peek().kind != tokIdent {
			p.next()
			continue
		}
		switch p.peek().text {
		case "ref":
			p.next()
			field.Ref = p.schemaStringClause()
		case "const":
			p.next()
			field.Const = p.parseValue()
		case "enum":
			p.next()
			if l, ok := p.parseValue().(*List); ok {
				field.Enum = l.Items
			}
		case "default":
			p.next()
			field.Default = p.parseValue()
		case "description", "doc":
			p.next()
			field.Description = p.schemaStringClause()
		case "title":
			p.next()
			field.Title = p.schemaStringClause()
		case "deprecated":
			p.next()
			if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
				field.Deprecated = "true"
			} else {
				field.Deprecated = p.schemaStringClause()
			}
		case "sensitive":
			p.next()
			field.Sensitive = true
		case "generated":
			p.next()
			field.Generated = true
		case "derived":
			p.next()
			field.Derived = true
		case "read_only":
			p.next()
			field.ReadOnly = true
		case "write_only":
			p.next()
			field.WriteOnly = true
		case "nullable":
			p.next()
			field.Nullable = true
		case "unique_items":
			p.next()
			field.UniqueItems = true
		case "closed":
			p.next()
			field.ClosedSet = true
			field.Closed = p.schemaBoolClause(true)
		case "additional_properties":
			p.next()
			v := p.schemaBoolClause(true)
			field.AdditionalProperties = &v
		case "min":
			p.next()
			field.Min = p.parseValue()
		case "max":
			p.next()
			field.Max = p.parseValue()
		case "exclusive_min":
			p.next()
			field.ExclusiveMin = p.parseValue()
		case "exclusive_max":
			p.next()
			field.ExclusiveMax = p.parseValue()
		case "multiple_of":
			p.next()
			field.MultipleOf = p.parseValue()
		case "min_len":
			p.next()
			field.MinLen = p.parseValue()
		case "max_len":
			p.next()
			field.MaxLen = p.parseValue()
		case "min_items":
			p.next()
			field.MinItems = p.parseValue()
		case "max_items":
			p.next()
			field.MaxItems = p.parseValue()
		case "min_props":
			p.next()
			field.MinProps = p.parseValue()
		case "max_props":
			p.next()
			field.MaxProps = p.parseValue()
		case "pattern":
			p.next()
			field.Pattern = p.schemaStringClause()
		case "format":
			p.next()
			field.Format = p.schemaStringClause()
		case "content_encoding":
			p.next()
			field.ContentEncoding = p.schemaStringClause()
		case "content_media_type":
			p.next()
			field.ContentMediaType = p.schemaStringClause()
		case "examples":
			p.next()
			if l, ok := p.parseValue().(*List); ok {
				field.Examples = l.Items
			}
		case "items":
			p.next()
			field.Items = p.parseSchemaType()
		case "prefix_items":
			p.next()
			field.PrefixItems = p.schemaTypeListClause()
		case "contains":
			p.next()
			field.Contains = p.parseSchemaType()
		case "pattern_properties":
			p.next()
			field.PatternProperties = p.parseValue()
		case "dependent_required":
			p.next()
			field.DependentRequired = p.parseValue()
		case "lt_field":
			p.next()
			field.LTField = p.schemaStringClause()
		case "lte_field":
			p.next()
			field.LTEField = p.schemaStringClause()
		case "gt_field":
			p.next()
			field.GTField = p.schemaStringClause()
		case "gte_field":
			p.next()
			field.GTEField = p.schemaStringClause()
		case "eq_field":
			p.next()
			field.EqField = p.schemaStringClause()
		case "all_of":
			p.next()
			field.AllOf = p.schemaTypeListClause()
		case "any_of":
			p.next()
			field.AnyOf = p.schemaTypeListClause()
		case "one_of":
			p.next()
			field.OneOf = p.schemaTypeListClause()
		case "not":
			p.next()
			field.Not = p.parseSchemaType()
		case "if":
			p.next()
			field.If = p.parseSchemaType()
		case "then":
			p.next()
			field.Then = p.parseSchemaType()
		case "else":
			p.next()
			field.Else = p.parseSchemaType()
		case "classification":
			p.next()
			field.Classification = p.schemaStringClause()
		case "audit":
			p.next()
			field.Audit = p.schemaStringClause()
		case "explain":
			p.next()
			field.Explain = p.schemaStringClause()
		case "pii":
			p.next()
			field.PII = p.schemaStringClause()
		case "policy_tag":
			p.next()
			field.PolicyTag = p.schemaStringClause()
		case "owner":
			p.next()
			field.Owner = p.schemaStringClause()
		case "severity":
			p.next()
			field.Severity = p.schemaStringClause()
		default:
			if strings.HasPrefix(p.peek().text, "x_") {
				key := p.next().text
				if field.Extensions == nil {
					field.Extensions = map[string]Value{}
				}
				field.Extensions[key] = p.parseValue()
				continue
			}
			p.skipLineTail()
		}
	}
	return field
}

func (p *parser) parseSchemaFieldName() token {
	first := p.expect(tokIdent, "expected field name")
	if p.peek().kind != tokDot {
		return first
	}
	sp := first.span
	var b strings.Builder
	b.Grow(32)
	b.WriteString(first.text)
	for p.peek().kind == tokDot {
		p.next()
		part := p.expect(tokIdent, "expected field path segment")
		b.WriteByte('.')
		b.WriteString(part.text)
		sp = spanJoin(sp, part.span)
	}
	first.text = b.String()
	first.span = sp
	return first
}

func (p *parser) schemaBoolClause(defaultValue bool) bool {
	if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokLBrace || p.peek().kind == tokEOF {
		return defaultValue
	}
	v := p.parseValue()
	if lit, ok := v.(*Literal); ok {
		if b, ok := lit.Data.(bool); ok {
			return b
		}
	}
	return defaultValue
}

func (p *parser) parseSchemaFieldBlockClause(field *SchemaField) bool {
	switch p.peek().text {
	case "ref":
		p.next()
		field.Ref = p.schemaStringClause()
	case "const":
		p.next()
		field.Const = p.parseValue()
	case "enum":
		p.next()
		if l, ok := p.parseValue().(*List); ok {
			field.Enum = l.Items
		}
	case "default":
		p.next()
		field.Default = p.parseValue()
	case "description", "doc":
		p.next()
		field.Description = p.schemaStringClause()
	case "title":
		p.next()
		field.Title = p.schemaStringClause()
	case "deprecated":
		p.next()
		if p.peek().kind == tokNewline || p.peek().kind == tokRBrace || p.peek().kind == tokEOF {
			field.Deprecated = "true"
		} else {
			field.Deprecated = p.schemaStringClause()
		}
	case "sensitive":
		p.next()
		field.Sensitive = true
	case "generated":
		p.next()
		field.Generated = true
	case "derived":
		p.next()
		field.Derived = true
	case "read_only":
		p.next()
		field.ReadOnly = true
	case "write_only":
		p.next()
		field.WriteOnly = true
	case "nullable":
		p.next()
		field.Nullable = true
	case "unique_items":
		p.next()
		field.UniqueItems = true
	case "closed":
		p.next()
		field.ClosedSet = true
		field.Closed = p.schemaBoolClause(true)
	case "additional_properties":
		p.next()
		v := p.schemaBoolClause(true)
		field.AdditionalProperties = &v
	case "min":
		p.next()
		field.Min = p.parseValue()
	case "max":
		p.next()
		field.Max = p.parseValue()
	case "exclusive_min":
		p.next()
		field.ExclusiveMin = p.parseValue()
	case "exclusive_max":
		p.next()
		field.ExclusiveMax = p.parseValue()
	case "multiple_of":
		p.next()
		field.MultipleOf = p.parseValue()
	case "min_len":
		p.next()
		field.MinLen = p.parseValue()
	case "max_len":
		p.next()
		field.MaxLen = p.parseValue()
	case "min_items":
		p.next()
		field.MinItems = p.parseValue()
	case "max_items":
		p.next()
		field.MaxItems = p.parseValue()
	case "min_props":
		p.next()
		field.MinProps = p.parseValue()
	case "max_props":
		p.next()
		field.MaxProps = p.parseValue()
	case "pattern":
		p.next()
		field.Pattern = p.schemaStringClause()
	case "format":
		p.next()
		field.Format = p.schemaStringClause()
	case "content_encoding":
		p.next()
		field.ContentEncoding = p.schemaStringClause()
	case "content_media_type":
		p.next()
		field.ContentMediaType = p.schemaStringClause()
	case "examples":
		p.next()
		if l, ok := p.parseValue().(*List); ok {
			field.Examples = l.Items
		}
	case "items":
		p.next()
		field.Items = p.parseSchemaType()
	case "prefix_items":
		p.next()
		field.PrefixItems = p.schemaTypeListClause()
	case "contains":
		p.next()
		field.Contains = p.parseSchemaType()
	case "pattern_properties":
		p.next()
		field.PatternProperties = p.parseValue()
	case "dependent_required":
		p.next()
		field.DependentRequired = p.parseValue()
	case "lt_field":
		p.next()
		field.LTField = p.schemaStringClause()
	case "lte_field":
		p.next()
		field.LTEField = p.schemaStringClause()
	case "gt_field":
		p.next()
		field.GTField = p.schemaStringClause()
	case "gte_field":
		p.next()
		field.GTEField = p.schemaStringClause()
	case "eq_field":
		p.next()
		field.EqField = p.schemaStringClause()
	case "all_of":
		p.next()
		field.AllOf = p.schemaTypeListClause()
	case "any_of":
		p.next()
		field.AnyOf = p.schemaTypeListClause()
	case "one_of":
		p.next()
		field.OneOf = p.schemaTypeListClause()
	case "not":
		p.next()
		field.Not = p.parseSchemaType()
	case "if":
		p.next()
		field.If = p.parseSchemaType()
	case "then":
		p.next()
		field.Then = p.parseSchemaType()
	case "else":
		p.next()
		field.Else = p.parseSchemaType()
	case "classification":
		p.next()
		field.Classification = p.schemaStringClause()
	case "audit":
		p.next()
		field.Audit = p.schemaStringClause()
	case "explain":
		p.next()
		field.Explain = p.schemaStringClause()
	case "pii":
		p.next()
		field.PII = p.schemaStringClause()
	case "policy_tag":
		p.next()
		field.PolicyTag = p.schemaStringClause()
	case "owner":
		p.next()
		field.Owner = p.schemaStringClause()
	case "severity":
		p.next()
		field.Severity = p.schemaStringClause()
	default:
		if strings.HasPrefix(p.peek().text, "x_") {
			key := p.next().text
			if field.Extensions == nil {
				field.Extensions = map[string]Value{}
			}
			field.Extensions[key] = p.parseValue()
			return true
		}
		return false
	}
	return true
}

func (p *parser) schemaTypeListClause() []string {
	if p.peek().kind != tokLBracket {
		if typ := p.parseSchemaType(); typ != "" {
			return []string{typ}
		}
		return nil
	}
	p.next()
	var out []string
	for {
		p.skipNewlines()
		if p.peek().kind == tokRBracket || p.peek().kind == tokEOF {
			if p.peek().kind == tokRBracket {
				p.next()
			}
			return out
		}
		if typ := p.parseSchemaType(); typ != "" {
			out = append(out, typ)
		} else {
			p.next()
		}
		p.skipNewlines()
		if p.peek().kind == tokComma {
			p.next()
		}
	}
}

func (p *parser) schemaStringClause() string {
	v := p.parseValue()
	switch x := v.(type) {
	case *Literal:
		return literalScalar(x)
	case *Reference:
		return x.Path
	default:
		return ""
	}
}

func (p *parser) parseSchemaType() string {
	var b strings.Builder
	first := ""
	count := 0
	depth := 0
	for {
		t := p.peek()
		if t.kind == tokEOF || t.kind == tokNewline || t.kind == tokRBrace || t.kind == tokRBracket || t.kind == tokLBrace {
			break
		}
		if t.kind == tokComma && depth == 0 {
			break
		}
		if depth == 0 && t.kind == tokIdent && isSchemaClause(t.text) {
			break
		}
		if t.text == "<" {
			depth++
		}
		if t.text == ">" && depth > 0 {
			depth--
		}
		text := p.next().text
		count++
		if count == 1 {
			first = text
			continue
		}
		if count == 2 {
			b.Grow(16)
			b.WriteString(first)
		}
		if text == "," {
			b.WriteString(", ")
		} else {
			b.WriteString(text)
		}
	}
	if count == 0 {
		return "any"
	}
	if count == 1 {
		return first
	}
	return b.String()
}

func isSchemaClause(s string) bool {
	switch s {
	case "required", "optional", "ref", "const", "enum", "default", "description", "doc", "title", "deprecated", "sensitive", "generated", "derived", "read_only", "write_only", "nullable", "unique_items", "closed", "additional_properties", "min", "max", "exclusive_min", "exclusive_max", "multiple_of", "min_len", "max_len", "min_items", "max_items", "min_props", "max_props", "pattern", "format", "content_encoding", "content_media_type", "examples", "items", "prefix_items", "contains", "pattern_properties", "dependent_required", "lt_field", "lte_field", "gt_field", "gte_field", "eq_field", "all_of", "any_of", "one_of", "not", "if", "then", "else", "classification", "audit", "explain", "pii", "policy_tag", "owner", "severity":
		return true
	default:
		if strings.HasPrefix(s, "x_") {
			return true
		}
		return false
	}
}

// parseBindingValue is parseValueUntilLine for let/const/param/schema
// option bindings, where no operator-continuation merging exists in the
// compiler, so `*`/`**` must make the whole line an expression
// (`let t = 30 * 2`). Plain assignments keep the split-and-merge path,
// which preserves integral types (`workers 4 * 2` is int64 8).
func (p *parser) parseBindingValue() Value {
	if p.isExpressionLine(true) {
		return p.parseExprLine()
	}
	return p.parseValueUntilLine()
}

func (p *parser) parseValueUntilLine() Value {
	// A parenthesized or unary-prefixed value (`x (4 + 2)`, `x !true`,
	// `let t = (30 * 2)`) is a bounded primary: capture just it so a
	// following field on the same line (`app { x !true y 3 }`) is not
	// swallowed. Only when a binary operator continues the expression
	// (`(4 + 2) * 3`, `!true && false`) is the whole line the value.
	if t := p.peek(); t.kind == tokLParen ||
		(t.kind == tokOperator && (t.text == "!" || t.text == "+" || t.text == "-")) {
		if end := p.scanPrimaryEnd(p.pos); end > p.pos && !isBinaryOperatorToken(p.toks[end]) {
			return p.parseValue()
		}
		return p.parseExprLine()
	}
	if p.isExpressionLine(false) {
		return p.parseExprLine()
	}
	return p.parseValue()
}

// isBinaryOperatorToken reports whether t can continue an expression
// after a primary operand. `*`/`**` lex as identifiers (glob patterns),
// so they are matched by text.
func isBinaryOperatorToken(t token) bool {
	if t.kind == tokOperator {
		return true
	}
	return t.kind == tokIdent && (t.text == "*" || t.text == "**" || isExprOperator(t.text))
}

// scanPrimaryEnd returns the token index just past the primary expression
// starting at i (unary prefixes, literal/reference/call, parenthesized,
// list/object, postfix .field and [index]), or i if there is none.
func (p *parser) scanPrimaryEnd(i int) int {
	for i < len(p.toks) && p.toks[i].kind == tokOperator &&
		(p.toks[i].text == "!" || p.toks[i].text == "+" || p.toks[i].text == "-") {
		i++
	}
	if i >= len(p.toks) {
		return i
	}
	switch p.toks[i].kind {
	case tokLParen, tokLBracket, tokLBrace:
		i = p.scanBalancedEnd(i)
	case tokIdent, tokString, tokNumber, tokHeredoc:
		i++
		// Dotted reference path.
		for i+1 < len(p.toks) && p.toks[i].kind == tokDot && p.toks[i+1].kind == tokIdent {
			i += 2
		}
		// Call arguments.
		if i < len(p.toks) && p.toks[i].kind == tokLParen {
			i = p.scanBalancedEnd(i)
		}
	default:
		return i
	}
	// Postfix .field / [index] / call.
	for i < len(p.toks) {
		if p.toks[i].kind == tokDot && i+1 < len(p.toks) && p.toks[i+1].kind == tokIdent {
			i += 2
			continue
		}
		if p.toks[i].kind == tokLBracket || p.toks[i].kind == tokLParen {
			i = p.scanBalancedEnd(i)
			continue
		}
		break
	}
	return i
}

// scanBalancedEnd returns the index just past the bracket group opening
// at i, or len(toks) if it never closes.
func (p *parser) scanBalancedEnd(i int) int {
	depth := 0
	for i < len(p.toks) {
		switch p.toks[i].kind {
		case tokLParen, tokLBracket, tokLBrace:
			depth++
		case tokRParen, tokRBracket, tokRBrace:
			depth--
			if depth == 0 {
				return i + 1
			}
		case tokEOF:
			return i
		}
		i++
	}
	return i
}

func (p *parser) parseValue() Value {
	t := p.next()
	switch t.kind {
	case tokString, tokHeredoc:
		return p.allocLiteral(Literal{Type: "string", Data: boxedString(t.text), Span: t.span})
	case tokNumber:
		p.litArena = append(p.litArena, Literal{})
		v := &p.litArena[len(p.litArena)-1]
		diag := parseNumberCheckedInto(t, v)
		if diag != nil {
			p.errs = append(p.errs, *diag)
		}
		return v
	case tokIdent:
		path := p.collectRef(t)
		switch t.text {
		case "true":
			return p.allocLiteral(Literal{Type: "bool", Data: true, Span: t.span})
		case "false":
			return p.allocLiteral(Literal{Type: "bool", Data: false, Span: t.span})
		case "null":
			return p.allocLiteral(Literal{Type: "null", Data: nil, Span: t.span})
		}
		if p.peek().kind == tokLParen {
			t.text = path
			return p.parseCall(t)
		}
		if path == t.text && !looksConstantName(path) {
			return p.allocLiteral(Literal{Type: "identifier", Data: boxedString(path), Span: t.span})
		}
		return p.allocReference(Reference{Path: path, Span: t.span})
	case tokLBracket:
		return p.parseList(t)
	case tokLBrace:
		body := p.parseNodes(tokRBrace)
		return p.allocObject(Object{Fields: body, Span: t.span})
	case tokLParen:
		// Parenthesized expression value: `x (4 + 2)`, `let t = (30 * 2)`.
		return p.capturePrimaryExpr(t)
	case tokOperator:
		if t.text == "!" || t.text == "+" || t.text == "-" {
			// Unary expression value: `x !true`, `x +5`, `x -flag`.
			return p.capturePrimaryExpr(t)
		}
		p.errorCode(t, CodeSyntaxValue, "expected value")
		return p.allocLiteral(Literal{Type: "null", Data: nil, Span: t.span})
	default:
		p.errorCode(t, CodeSyntaxValue, "expected value")
		return p.allocLiteral(Literal{Type: "null", Data: nil, Span: t.span})
	}
}

// capturePrimaryExpr captures the bounded primary expression whose first
// token (already consumed) is first, as an Expr value for the evaluator.
func (p *parser) capturePrimaryExpr(first token) Value {
	end := p.scanPrimaryEnd(p.pos - 1)
	if end <= p.pos {
		end = p.pos
	}
	rawEnd := first.span.End.Offset
	for p.pos < end {
		rawEnd = p.next().span.End.Offset
	}
	sp := first.span
	if p.pos > 0 {
		sp = spanJoin(sp, p.toks[p.pos-1].span)
	}
	return p.allocExpr(Expr{Raw: p.rawExpr(first.span.Start.Offset, rawEnd), Span: sp})
}

func (p *parser) parseList(start token) Value {
	if !p.enter(start) {
		return p.allocLiteral(Literal{Type: "null", Data: nil, Span: start.span})
	}
	defer p.leave()
	items := p.reserveValues(p.countListItems(tokRBracket))
	idx := 0
	for {
		p.skipNewlines()
		if p.peek().kind == tokRBracket || p.peek().kind == tokEOF {
			end := p.next()
			return p.allocList(List{Items: items[:idx], Tuple: idx > 0, Span: spanJoin(start.span, end.span)})
		}
		var item Value
		if p.peek().kind == tokLBrace {
			lb := p.next()
			item = p.allocObject(Object{Fields: p.parseNodes(tokRBrace), Span: lb.span})
		} else {
			item = p.parseValue()
		}
		if idx < len(items) {
			items[idx] = item
			idx++
		} else {
			items = append(items, item)
			idx = len(items)
		}
		p.skipNewlines()
		if p.peek().kind == tokComma {
			p.next()
		}
	}
}

func (p *parser) parseCall(name token) Value {
	if !p.enter(name) {
		return p.allocLiteral(Literal{Type: "null", Data: nil, Span: name.span})
	}
	defer p.leave()
	p.next()
	args := p.reserveValues(p.countListItems(tokRParen))
	call := p.allocCall(Call{Name: name.text, Args: args[:0], Span: name.span})
	idx := 0
	for {
		p.skipNewlines()
		if p.peek().kind == tokRParen || p.peek().kind == tokEOF {
			call.Args = args[:idx]
			call.Span = spanJoin(call.Span, p.next().span)
			return call
		}
		if p.peek().kind == tokIdent && p.peek().text == "default" && p.peekN(1).kind != tokComma && p.peekN(1).kind != tokRParen && p.peekN(1).kind != tokNewline {
			// Named default argument: env.string("APP_ENV", default "dev")
			p.next()
		}
		arg := p.parseValue()
		if idx < len(args) {
			args[idx] = arg
			idx++
		} else {
			args = append(args, arg)
			idx = len(args)
		}
		p.skipNewlines()
		if p.peek().kind == tokComma {
			p.next()
		}
	}
}

func (p *parser) parseExprLine() Value {
	start := p.peek().span
	depth := 0
	rawStart := start.Start.Offset
	rawEnd := start.End.Offset
	for {
		t := p.peek()
		if t.kind == tokEOF || (depth == 0 && (t.kind == tokNewline || t.kind == tokRBrace)) {
			break
		}
		if t.kind == tokLBrace || t.kind == tokLBracket || t.kind == tokLParen {
			depth++
		}
		if t.kind == tokRBrace || t.kind == tokRBracket || t.kind == tokRParen {
			depth--
		}
		rawEnd = p.next().span.End.Offset
	}
	end := start
	if p.pos > 0 {
		end = p.toks[p.pos-1].span
	}
	return p.allocExpr(Expr{Raw: p.rawExpr(rawStart, rawEnd), Span: spanJoin(start, end)})
}

func (p *parser) isExpressionLine(starExpr bool) bool {
	if p.peek().kind == tokIdent && p.peek().text == "match" {
		return true
	}
	// Comprehensions, lambdas and ranges are expression-only syntax:
	// [for p in prices => p], map(xs, p => p * 2), 1..5.
	if p.peek().kind == tokLBracket && p.peekN(1).kind == tokIdent && p.peekN(1).text == "for" {
		return true
	}
	if p.peek().kind == tokNumber && strings.Contains(p.peek().text, "..") {
		return true
	}
	for i := p.pos; i+1 < len(p.toks); i++ {
		t := p.toks[i]
		if t.kind == tokNewline || t.kind == tokEOF {
			break
		}
		if t.kind == tokEqual && p.toks[i+1].kind == tokOperator && p.toks[i+1].text == ">" {
			return true
		}
	}
	depth := 0
	for i := p.pos; i < len(p.toks); i++ {
		t := p.toks[i]
		if depth == 0 && (t.kind == tokNewline || t.kind == tokRBrace || t.kind == tokEOF) {
			return false
		}
		if depth == 0 && (t.kind == tokOperator || (t.kind == tokIdent && isExprOperator(t.text))) {
			return true
		}
		// `*`/`**` lex as identifiers (glob patterns), so a bare one
		// after a left operand is multiplication/power, not a field:
		// `let t = 30 * 2` is an expression line. A leading `*` stays
		// a wildcard value (`host *`).
		if starExpr && depth == 0 && i > p.pos && t.kind == tokIdent && (t.text == "*" || t.text == "**") {
			return true
		}
		if t.kind == tokLBracket || t.kind == tokLParen || t.kind == tokLBrace {
			depth++
		}
		if t.kind == tokRBracket || t.kind == tokRParen || t.kind == tokRBrace {
			depth--
		}
	}
	return false
}

func blockValue(name string, body []Node, sp Span) Value {
	return (*parser)(nil).blockValue(name, body, sp)
}

func (p *parser) blockValue(name string, body []Node, sp Span) Value {
	if name == "when" {
		return p.buildCondition("all", body, sp)
	}
	if name == "then" {
		if p != nil {
			return p.allocObject(Object{Fields: body, Span: sp})
		}
		return &Object{Fields: body, Span: sp}
	}
	if len(body) > 0 {
		allObjects := true
		for _, n := range body {
			if _, ok := n.(*Object); !ok {
				allObjects = false
				break
			}
		}
		if allObjects {
			var objects []Value
			if p != nil {
				objects = p.reserveValues(len(body))
			} else {
				objects = make([]Value, len(body))
			}
			for i, n := range body {
				objects[i] = n.(*Object)
			}
			if p != nil {
				return p.allocList(List{Items: objects, Span: sp})
			}
			return &List{Items: objects, Span: sp}
		}
	}
	allBare := len(body) > 0
	for _, n := range body {
		a, ok := n.(*Assignment)
		if !ok || a.Value == nil || a.Name == "" {
			allBare = false
			break
		}
		if ref, ok := a.Value.(*Reference); !ok || ref.Path != "" {
			allBare = false
			break
		}
	}
	if allBare {
		var items []Value
		if p != nil {
			items = p.reserveValues(len(body))
		} else {
			items = make([]Value, len(body))
		}
		for i, n := range body {
			a := n.(*Assignment)
			if p != nil {
				items[i] = p.allocLiteral(Literal{Type: "identifier", Data: boxedString(a.Name), Span: a.Span})
			} else {
				items[i] = &Literal{Type: "identifier", Data: boxedString(a.Name), Span: a.Span}
			}
		}
		if p != nil {
			return p.allocList(List{Items: items, Span: sp})
		}
		return &List{Items: items, Span: sp}
	}
	if p != nil {
		return p.allocObject(Object{Fields: body, Span: sp})
	}
	return &Object{Fields: body, Span: sp}
}

// newCondition/newExpr allocate from the parser arenas, or on the heap when
// called through the free buildCondition wrapper (nil parser).
func (p *parser) newCondition(c Condition) *Condition {
	if p != nil {
		return p.allocCondition(c)
	}
	return &c
}

func (p *parser) newExpr(raw string, span Span) *Expr {
	if p != nil {
		return p.allocExpr(Expr{Raw: raw, Span: span})
	}
	return &Expr{Raw: raw, Span: span}
}

func buildCondition(op string, body []Node, sp Span) Value {
	return (*parser)(nil).buildCondition(op, body, sp)
}

func (p *parser) buildCondition(op string, body []Node, sp Span) Value {
	var children []*Condition
	if p != nil {
		// Reserve a segment of the condition-children arena.
		start := len(p.condChildArena)
		count := len(body) + 2
		if cap(p.condChildArena)-start < count {
			grown := make([]*Condition, start, start+count+8)
			copy(grown, p.condChildArena)
			p.condChildArena = grown
		}
		p.condChildArena = p.condChildArena[:start+count]
		children = p.condChildArena[start : start : start+count]
	} else {
		children = make([]*Condition, 0, len(body))
	}
	cond := p.newCondition(Condition{Op: op, Span: sp})
	for _, n := range body {
		switch x := n.(type) {
		case *Assignment:
			if expr, ok := x.Value.(*Expr); ok {
				// One line may carry several juxtaposed conditions:
				// when { a >= 70 b < 0.9 } is two conditions, not one
				// invalid expression.
				forEachJuxtaposedExpr(expr.Raw, func(part string) {
					children = append(children, p.newCondition(Condition{Op: "expr", Expr: p.newExpr(part, expr.Span), Span: expr.Span}))
				})
			} else if strings.EqualFold(x.Name, "true") || strings.EqualFold(x.Name, "false") {
				children = append(children, p.newCondition(Condition{Op: "expr", Expr: p.newExpr(strings.ToLower(x.Name), x.Span), Span: x.Span}))
			} else if lit, ok := x.Value.(*Literal); ok && lit.Type == "bool" {
				raw := "false"
				if lit.Data == true {
					raw = "true"
				}
				children = append(children, p.newCondition(Condition{Op: "expr", Expr: p.newExpr(raw, lit.Span), Span: lit.Span}))
			}
		case *Block:
			if x.Type == "all" || x.Type == "any" || x.Type == "not" || x.Type == "none" {
				if child, ok := p.buildCondition(x.Type, x.Body, x.Span).(*Condition); ok {
					children = append(children, child)
				}
			}
		}
	}
	cond.Children = children
	if len(children) == 1 && op == "all" {
		return children[0]
	}
	return cond
}

// splitJuxtaposedExprs splits "a >= 70 b < 0.9" into its top-level
// expressions using the expression parser's own extent. A single valid
// expression returns itself; unparseable input returns itself so the
// validator reports the original error.
func splitJuxtaposedExprs(raw string) []string {
	var parts []string
	forEachJuxtaposedExpr(raw, func(part string) { parts = append(parts, part) })
	return parts
}

func forEachJuxtaposedExpr(raw string, fn func(string)) {
	toks, err := exprTokens(raw)
	if err != nil || len(toks) == 0 {
		fn(raw)
		return
	}
	count := 0
	pos := 0
	for pos < len(toks) {
		for pos < len(toks) && toks[pos].kind == tokNewline {
			pos++
		}
		if pos >= len(toks) || toks[pos].kind == tokEOF {
			break
		}
		ep := &exprParser{toks: toks, pos: pos, opts: defaultEvalOptions(), checkOnly: true}
		if _, err := ep.parseExpr(0); err != nil {
			if count == 0 {
				fn(raw)
			}
			return
		}
		if ep.pos <= pos {
			if count == 0 {
				fn(raw)
			}
			return
		}
		start := toks[pos].span.Start.Offset
		end := toks[ep.pos-1].span.End.Offset
		if start < 0 || end > len(raw) || start >= end {
			if count == 0 {
				fn(raw)
			}
			return
		}
		fn(raw[start:end])
		count++
		pos = ep.pos
	}
	if count == 0 {
		fn(raw)
	}
}

func parseNumber(t token) Value {
	v, _ := parseNumberChecked(t)
	return v
}

// parseNumberChecked parses a numeric/date/duration/bytes literal and reports
// malformed literals instead of silently producing 0 or a bogus duration.
// parseNumber keeps the old signature for expression evaluation; the document
// parser uses this checked form so bad literals are diagnostics.
func parseNumberChecked(t token) (Value, *Diagnostic) {
	lit := &Literal{}
	diag := parseNumberCheckedInto(t, lit)
	return lit, diag
}

// parseNumberCheckedInto fills out with the parsed literal, letting the
// document parser allocate numeric literals from its arena.
func parseNumberCheckedInto(t token, out *Literal) *Diagnostic {
	raw := t.text
	invalid := func(reason string) *Diagnostic {
		*out = Literal{Type: "null", Raw: raw, Data: nil, Span: t.span}
		return &Diagnostic{Severity: "error", Code: CodeInvalidLiteral, Message: fmt.Sprintf("invalid literal %q: %s", raw, reason), Span: t.span}
	}
	ok := func(typ string, data any) *Diagnostic {
		*out = Literal{Type: typ, Raw: raw, Data: data, Span: t.span}
		return nil
	}
	if looksDateTime(raw) {
		typ := "date"
		layouts := []string{"2006-01-02"}
		if strings.Contains(raw, "T") || strings.Count(raw, ":") > 0 {
			typ = "datetime"
			layouts = []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02T15:04:05.999999999Z07:00"}
		}
		for _, layout := range layouts {
			if _, err := time.Parse(layout, raw); err == nil {
				return ok(typ, raw)
			}
		}
		return invalid("not a valid " + typ)
	}
	// Time-of-day literal, e.g. 15:04:05.
	if strings.Count(raw, ":") >= 1 && !strings.ContainsAny(raw, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		for _, layout := range []string{"15:04:05", "15:04"} {
			if _, err := time.Parse(layout, raw); err == nil {
				return ok("time", raw)
			}
		}
		return invalid("not a valid time")
	}
	if !validUnderscores(raw) {
		return invalid("misplaced '_' separator")
	}
	clean := strings.ReplaceAll(raw, "_", "")
	// Based integers: 0xFF, 0o755, 0b1010 (optionally negative).
	if body, neg := strings.TrimPrefix(clean, "-"), strings.HasPrefix(clean, "-"); len(body) > 2 && body[0] == '0' {
		var base int
		switch body[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			i, err := strconv.ParseInt(body[2:], base, 64)
			if err != nil {
				return invalid("malformed or out-of-range based integer")
			}
			if neg {
				i = -i
			}
			return ok("int", i)
		}
	}
	// Split leading numeric part from a unit suffix. An exponent belongs to
	// the number, so 1e10 and 1.5e-3 are floats, never durations.
	i := 0
	if i < len(clean) && clean[i] == '-' {
		i++
	}
	seenDigit, seenDot := false, false
	for i < len(clean) {
		c := clean[i]
		if c >= '0' && c <= '9' {
			seenDigit = true
			i++
			continue
		}
		if c == '.' {
			if seenDot {
				return invalid("more than one decimal point")
			}
			seenDot = true
			i++
			continue
		}
		if (c == 'e' || c == 'E') && seenDigit {
			j := i + 1
			if j < len(clean) && (clean[j] == '+' || clean[j] == '-') {
				j++
			}
			k := j
			for k < len(clean) && clean[k] >= '0' && clean[k] <= '9' {
				k++
			}
			if k == j {
				return invalid("exponent has no digits")
			}
			i = k
			// Exponent form is a float; anything after it is an error
			// unless it is a valid unit (handled below via unit check).
			break
		}
		break
	}
	if !seenDigit {
		return invalid("no digits")
	}
	num, unit := clean[:i], clean[i:]
	if unit != "" {
		if isByteUnit(unit) {
			return ok("bytes", raw)
		}
		if isDurationUnit(unit) || isDurationLiteral(clean) {
			return ok("duration", raw)
		}
		return invalid(fmt.Sprintf("unknown unit %q (durations use ns/us/ms/s/m/h/d/w, sizes use B/KB/MB/GB/TB/KiB/MiB/GiB/TiB)", unit))
	}
	if seenDot || strings.ContainsAny(num, "eE") {
		f, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return invalid("malformed or out-of-range float")
		}
		return ok("float", f)
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil {
		return invalid("integer out of range")
	}
	return ok("int", n)
}

func validUnderscores(raw string) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '_' {
			continue
		}
		if i == 0 || i == len(raw)-1 {
			return false
		}
		prev, next := raw[i-1], raw[i+1]
		isAlnum := func(c byte) bool {
			return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
		}
		if !isAlnum(prev) || !isAlnum(next) {
			return false
		}
	}
	return true
}

func isDurationUnit(u string) bool {
	switch u {
	case "ns", "us", "µs", "μs", "ms", "s", "m", "h", "d", "w":
		return true
	}
	return false
}

// isDurationLiteral reports whether s is a (possibly compound) duration such
// as 5s, 1.5h or 1h30m. A bare number is not a duration.
func isDurationLiteral(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if s == "" {
		return false
	}
	units := []string{"ns", "us", "µs", "μs", "ms", "s", "m", "h", "d", "w"}
	parts := 0
	for len(s) > 0 {
		i := 0
		seenDigit, seenDot := false, false
		for i < len(s) {
			c := s[i]
			if c >= '0' && c <= '9' {
				seenDigit = true
				i++
				continue
			}
			if c == '.' && !seenDot {
				seenDot = true
				i++
				continue
			}
			break
		}
		if !seenDigit {
			return false
		}
		s = s[i:]
		matched := ""
		for _, u := range units {
			if strings.HasPrefix(s, u) && len(u) > len(matched) {
				matched = u
			}
		}
		if matched == "" {
			return false
		}
		s = s[len(matched):]
		parts++
	}
	return parts > 0
}

func looksDateTime(s string) bool {
	if len(s) < 10 {
		return false
	}
	return len(s) >= 10 && s[4] == '-' && s[7] == '-'
}

func looksConstantName(s string) bool {
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			return true
		}
	}
	return false
}

func (p *parser) collectRef(first token) string {
	if p.peek().kind != tokDot {
		return first.text
	}
	// Contiguous dotted paths slice the source directly: no allocation and
	// no builder. Spaced paths (a . b) fall back to joining segments.
	start := first.span.Start.Offset
	end := first.span.End.Offset
	contiguous := true
	name := first.text
	for p.peek().kind == tokDot {
		dot := p.next()
		seg := p.expect(tokIdent, "expected reference segment")
		if dot.span.Start.Offset != end || seg.span.Start.Offset != dot.span.End.Offset {
			contiguous = false
		}
		end = seg.span.End.Offset
		if !contiguous {
			name += "." + seg.text
		}
	}
	if contiguous && start >= 0 && end <= len(p.source) && start < end {
		return p.source[start:end]
	}
	return name
}

func (p *parser) skipNewlines() {
	for p.peek().kind == tokNewline {
		p.next()
	}
}

func (p *parser) skipNodeSeparators() {
	for p.peek().kind == tokNewline || p.peek().kind == tokComma {
		p.next()
	}
}

func (p *parser) skipLineTail() {
	for p.peek().kind != tokNewline && p.peek().kind != tokRBrace && p.peek().kind != tokEOF {
		p.next()
	}
}

func (p *parser) recoverLine() {
	for p.peek().kind != tokNewline && p.peek().kind != tokEOF {
		p.next()
	}
}

func (p *parser) expect(k tokenKind, msg string) token {
	t := p.peek()
	if t.kind != k {
		p.error(t, msg)
		return t
	}
	return p.next()
}

func (p *parser) next() token {
	t := p.peek()
	if p.pos < len(p.toks) {
		p.pos++
	}
	return t
}

func (p *parser) peek() token {
	if p.aborted || p.pos >= len(p.toks) {
		return token{kind: tokEOF}
	}
	return p.toks[p.pos]
}

func (p *parser) peekN(n int) token {
	if p.pos+n >= len(p.toks) {
		return token{kind: tokEOF}
	}
	return p.toks[p.pos+n]
}

func (p *parser) error(t token, msg string) {
	p.errorCode(t, CodeSyntaxDeclaration, msg)
}

func (p *parser) errorCode(t token, code, msg string) {
	p.errs = append(p.errs, Diagnostic{Severity: "error", Code: code, Message: msg, Span: t.span})
}

func (p *parser) rawExpr(start, end int) string {
	if start < 0 || end < start || end > len(p.source) {
		return ""
	}
	return strings.TrimSpace(p.source[start:end])
}

func spanJoin(a Span, b Span) Span {
	if a.File == "" {
		a.File = b.File
	}
	a.End = b.End
	return a
}

func isExprOperator(s string) bool {
	switch strings.ToLower(s) {
	case "in", "not_in", "contains", "not_contains", "starts_with", "startswith", "not_starts_with", "not_startswith",
		"ends_with", "endswith", "not_ends_with", "not_endswith", "matches", "not_matches", "like", "not_like",
		"ilike", "not_ilike", "has", "not_has", "has_any", "not_has_any", "has_all", "not_has_all", "between", "not_between",
		"exists", "not_exists", "empty", "not_empty", "equals", "not_equals", "greater_than", "less_than",
		"greater_or_equal", "less_or_equal", "and", "or", "not", "is", "is_not":
		return true
	default:
		return false
	}
}

func isCommandStatement(s string) bool {
	switch s {
	case "map", "field", "include":
		return true
	default:
		return false
	}
}

func isKnownBlock(s string) bool {
	switch s {
	case "bcl", "namespace", "profile", "module", "override", "runtime", "evaluation", "audit", "context", "session", "all", "any", "not", "none",
		// Command-statement keywords and "errors" in unnamed block form
		// (`include { ... }`, `errors { ... }`) are blocks, not raw
		// $expr captures or plain assignment objects.
		"map", "field", "include", "errors":
		return true
	default:
		return false
	}
}

func isCapitalizedBlockName(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && unicode.IsUpper(r)
}

func isByteUnit(s string) bool {
	switch len(s) {
	case 1:
		return s[0] == 'B' || s[0] == 'b'
	case 2:
		return (s[1] == 'B' || s[1] == 'b') && (s[0] == 'K' || s[0] == 'k' || s[0] == 'M' || s[0] == 'm' || s[0] == 'G' || s[0] == 'g' || s[0] == 'T' || s[0] == 't' || s[0] == 'P' || s[0] == 'p')
	case 3:
		return (s[1] == 'I' || s[1] == 'i') && (s[2] == 'B' || s[2] == 'b') && (s[0] == 'K' || s[0] == 'k' || s[0] == 'M' || s[0] == 'm' || s[0] == 'G' || s[0] == 'g' || s[0] == 'T' || s[0] == 't' || s[0] == 'P' || s[0] == 'p')
	default:
		return false
	}
}
