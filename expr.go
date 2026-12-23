package bcl

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oarkflow/convert"
)

type EvalOptions struct {
	AllowHash     bool
	AllowEncoding bool
	AllowTime     bool
	// StrictFunctions makes calling an unregistered, non-builtin function an
	// error instead of the legacy behavior of returning the sole argument
	// unchanged (for arity 1) or a {"$call": name, "args": args} map.
	StrictFunctions bool
	// AllowRandom gates uuid()/unique_id() and friends. When nil, randomness
	// is allowed for backward compatibility unless StrictFunctions is set, in
	// which case it is denied. Set it explicitly (true or false) to make the
	// capability decision independent of StrictFunctions.
	AllowRandom *bool
	// MaxSteps bounds expression evaluation work (interpreter steps, VM
	// instructions, lambda/comprehension iterations). Zero uses the default.
	MaxSteps int
	// MaxDepth bounds expression/pattern nesting depth. Zero uses the default.
	MaxDepth  int
	Variables map[string]any
	Functions map[string]EvalFunction
	Now       func() time.Time
	// AllowEnv gates env()/env.*() calls inside expressions, matching the
	// capability check Compile applies to a bare env() assignment. Env is
	// the lookup used when AllowEnv is set; nil means os.LookupEnv.
	AllowEnv bool
	Env      func(string) (string, bool)
	// Context and Session back context()/session() calls inside
	// expressions, mirroring Compile's Options.Context/Session.
	Context map[string]any
	Session map[string]any
}

type EvalFunction func(args []any, opts *EvalOptions) (any, error)

// Resource limits for expression parsing/evaluation. These exist so a
// hostile or accidental expression cannot exhaust the goroutine stack or
// allocate unbounded output; exceeding one is an error, never a crash.
const (
	defaultMaxExprDepth  = 256
	defaultMaxExprSteps  = 1_000_000
	maxPatternDepth      = 128
	maxExprStringBytes   = 1 << 20
	maxExprListItems     = 100_000
	exprProgramCacheCap  = 4096
	exprTokenCacheCap    = 4096
	regexCacheCap        = 1024
	matchProgramCacheCap = 1024
)

func (o *EvalOptions) maxDepth() int {
	if o != nil && o.MaxDepth > 0 {
		return o.MaxDepth
	}
	return defaultMaxExprDepth
}

func (o *EvalOptions) maxSteps() int {
	if o != nil && o.MaxSteps > 0 {
		return o.MaxSteps
	}
	return defaultMaxExprSteps
}

func randomAllowed(opts *EvalOptions) bool {
	if opts != nil && opts.AllowRandom != nil {
		return *opts.AllowRandom
	}
	return opts == nil || !opts.StrictFunctions
}

func Eval(raw string, vars map[string]any) (any, error) {
	return evalExpr(raw, vars, nil)
}

func EvalExpr(raw string, opts *EvalOptions) (any, error) {
	var vars map[string]any
	if opts != nil {
		vars = opts.Variables
	}
	return evalExpr(raw, vars, opts)
}

func evalExpr(raw string, vars map[string]any, opts *EvalOptions) (any, error) {
	if opts == nil {
		opts = defaultEvalOptions()
	}
	prog, err := CompileExpression(raw)
	if err != nil {
		return nil, err
	}
	return prog.Eval(vars, opts)
}

var evalDefaults = EvalOptions{}

func defaultEvalOptions() *EvalOptions {
	return &evalDefaults
}

func evalNow(opts *EvalOptions) time.Time {
	if opts != nil && opts.Now != nil {
		return opts.Now().UTC()
	}
	return time.Now().UTC()
}

func optionsNow(opts *Options) time.Time {
	if opts != nil && opts.Now != nil {
		return opts.Now().UTC()
	}
	return time.Now().UTC()
}

// boundedCache is a tiny mutex-guarded cache with a hard entry cap. When the
// cap is reached the whole map is cleared (simple eviction): expression
// caches are a pure optimization, so losing them is always safe, while
// unbounded growth keyed by attacker-influenced source text is not.
type boundedCache[V any] struct {
	mu  sync.Mutex
	m   map[string]V
	cap int
}

func newBoundedCache[V any](cap int) *boundedCache[V] {
	return &boundedCache[V]{m: make(map[string]V), cap: cap}
}

func (c *boundedCache[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *boundedCache[V]) put(key string, v V) V {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.m[key]; ok {
		return existing
	}
	if len(c.m) >= c.cap {
		clear(c.m)
	}
	c.m[key] = v
	return v
}

func (c *boundedCache[V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

var exprTokenCache = newBoundedCache[[]token](exprTokenCacheCap)
var regexCache = newBoundedCache[*regexp.Regexp](regexCacheCap)
var matchProgramCache = newBoundedCache[*matchProgram](matchProgramCacheCap)
var patternBindPool = sync.Pool{New: func() any { return map[string]any{} }}
var exprProgramCache = newBoundedCache[*ExpressionProgram](exprProgramCacheCap)

// ExpressionProgram is a compiled expression. When Instr is non-empty, Eval
// executes the bytecode VM; otherwise Eval falls back to the tree-walking
// interpreter over Raw (match programs, lambdas, comprehensions, and any
// construct outside the VM subset). A program built by hand as
// &ExpressionProgram{Raw: "..."} therefore still evaluates correctly.
type ExpressionProgram struct {
	Raw   string
	Instr []exprInstr
	// maxStack is the VM stack depth the bytecode needs; depth is the
	// expression nesting depth recorded at compile time so Eval can enforce
	// EvalOptions.MaxDepth without re-parsing.
	maxStack int
	depth    int
	// scalar marks programs the allocation-light scalar VM loop can run:
	// no calls, lists, ranges or indexing, and stack depth within 8.
	scalar bool
	// fallback records why the VM was not used, for tests and diagnostics.
	fallback string
}

// InstructionCount reports how many bytecode instructions the program holds.
// Zero means evaluation uses the interpreter fallback.
func (p *ExpressionProgram) InstructionCount() int {
	if p == nil {
		return 0
	}
	return len(p.Instr)
}

// UsesVM reports whether Eval will execute bytecode rather than re-parsing
// the raw expression text.
func (p *ExpressionProgram) UsesVM() bool {
	return p != nil && len(p.Instr) > 0
}

type Symbol string

const (
	SymbolANY  Symbol = "ANY"
	SymbolNONE Symbol = "NONE"
)

type OptionalValue struct {
	Present bool
	Value   any
}

type AllPattern struct {
	Pattern string
}

type AnyPattern struct {
	Pattern string
}

type exprOp byte

const (
	exprPushConst exprOp = iota
	exprPushRef
	exprMakeList
	exprCall
	exprBinary
	exprBetween
	exprExists
	exprEmpty
	exprUnary       // text: "not" | "neg"
	exprIndexOp     // pop idx, pop base, push base[idx]
	exprPart        // text: field name; replace top with top.field (nil-safe)
	exprRange       // pop hi, pop lo, push list; n=1 inclusive, n=0 exclusive
	exprIs          // text: "null"|"empty"|"true"|"false", n=1 negated
	exprToBool      // replace top with truthy(top)
	exprPop         // discard top
	exprJump        // n: target instruction index
	exprJumpIfFalse // pop; jump to n when not truthy
	exprJumpIfTrue  // pop; jump to n when truthy
	// exprJumpIfNotNil jumps to n keeping the top of stack when it is
	// non-nil (null-coalescing); otherwise execution falls through with the
	// nil still on the stack for the following exprPop.
	exprJumpIfNotNil
	// exprJumpIfPresent is like exprJumpIfNotNil but also requires the value
	// to be non-empty (coalesce semantics).
	exprJumpIfPresent
)

type exprInstr struct {
	op    exprOp
	text  string
	value any
	n     int
	parts []string
}

// CompileExpression syntax-checks raw and, for the VM-supported subset,
// compiles it to bytecode. Syntax errors are reported here, without needing
// variables; data problems (missing fields, division by zero, capability
// denials) surface at Eval time.
func CompileExpression(raw string) (*ExpressionProgram, error) {
	if prog, ok := exprProgramCache.get(raw); ok {
		return prog, nil
	}
	trimmed := strings.TrimSpace(raw)
	prog := &ExpressionProgram{Raw: raw}
	switch {
	case trimmed == "":
		prog.fallback = "empty expression"
	case strings.HasPrefix(trimmed, "match ") || strings.HasPrefix(trimmed, "match("):
		if err := checkExprSyntax(raw); err != nil {
			return nil, err
		}
		prog.fallback = "match program"
	case isLetExpr(trimmed):
		if err := checkExprSyntax(raw); err != nil {
			return nil, err
		}
		prog.fallback = "let expression"
	default:
		if err := checkExprSyntax(raw); err != nil {
			return nil, err
		}
		toks, err := exprTokens(raw)
		if err != nil {
			return nil, err
		}
		code, maxStack, depth, err := compileExprVM(toks)
		if err != nil {
			// Outside the VM subset (lambda, comprehension, ...): the
			// interpreter evaluates it. Syntax was already validated above.
			prog.fallback = err.Error()
		} else {
			prog.Instr = code
			prog.maxStack = maxStack
			prog.depth = depth
			prog.scalar = maxStack <= 8 && isScalarProgram(code)
		}
	}
	return exprProgramCache.put(raw, prog), nil
}

func (p *ExpressionProgram) Eval(vars map[string]any, opts *EvalOptions) (any, error) {
	if opts == nil {
		opts = defaultEvalOptions()
	}
	if vars == nil {
		vars = opts.Variables
	}
	if len(p.Instr) == 0 {
		return evalProgramRaw(p.Raw, vars, opts)
	}
	if opts.MaxDepth > 0 && p.depth > opts.MaxDepth {
		return nil, fmt.Errorf("expression nesting depth %d exceeds limit %d", p.depth, opts.MaxDepth)
	}
	if p.scalar {
		return p.evalVMScalar(vars, opts.maxSteps())
	}
	return p.evalVM(vars, opts)
}

func isScalarProgram(code []exprInstr) bool {
	for _, in := range code {
		switch in.op {
		case exprPushConst, exprPushRef, exprBinary, exprBetween, exprExists,
			exprEmpty, exprUnary, exprPart, exprIs, exprToBool, exprPop,
			exprJump, exprJumpIfFalse, exprJumpIfTrue, exprJumpIfNotNil,
			exprJumpIfPresent:
		default:
			return false
		}
	}
	return true
}

// evalVMScalar runs scalar programs on a fixed stack array with no slice
// header, so the stack itself does not escape to the heap.
func (p *ExpressionProgram) evalVMScalar(vars map[string]any, maxSteps int) (any, error) {
	var stack [8]any
	sp := 0
	if maxSteps <= 0 {
		maxSteps = defaultMaxExprSteps
	}
	steps := 0
	for pc := 0; pc < len(p.Instr); pc++ {
		steps++
		if steps > maxSteps {
			return nil, fmt.Errorf("expression step limit %d exceeded", maxSteps)
		}
		in := &p.Instr[pc]
		switch in.op {
		case exprPushConst:
			stack[sp] = in.value
			sp++
		case exprPushRef:
			stack[sp] = lookupParts(vars, in.parts)
			sp++
		case exprBinary:
			v, err := vmBinary(in.text, stack[sp-2], stack[sp-1])
			if err != nil {
				return nil, err
			}
			sp--
			stack[sp-1] = v
		case exprBetween:
			cl, okl := compare(stack[sp-3], stack[sp-2])
			ch, okh := compare(stack[sp-3], stack[sp-1])
			sp -= 2
			stack[sp-1] = okl && okh && cl >= 0 && ch <= 0
		case exprExists:
			stack[sp-1] = stack[sp-1] != nil
		case exprEmpty:
			stack[sp-1] = isEmpty(stack[sp-1])
		case exprUnary:
			if in.text == "not" {
				stack[sp-1] = !truthy(stack[sp-1])
			} else {
				f, ok := num(stack[sp-1])
				if !ok {
					return nil, fmt.Errorf("unary - requires numeric value")
				}
				stack[sp-1] = -f
			}
		case exprPart:
			stack[sp-1] = lookupPart(stack[sp-1], in.text)
		case exprIs:
			top := stack[sp-1]
			var r bool
			switch in.text {
			case "null":
				r = top == nil
			case "empty":
				r = isEmpty(top)
			case "true":
				r = truthy(top)
			case "false":
				r = !truthy(top)
			}
			if in.n == 1 {
				r = !r
			}
			stack[sp-1] = r
		case exprToBool:
			stack[sp-1] = truthy(stack[sp-1])
		case exprPop:
			sp--
			stack[sp] = nil
		case exprJump:
			pc = in.n - 1
		case exprJumpIfFalse:
			sp--
			if !truthy(stack[sp]) {
				pc = in.n - 1
			}
			stack[sp] = nil
		case exprJumpIfTrue:
			sp--
			if truthy(stack[sp]) {
				pc = in.n - 1
			}
			stack[sp] = nil
		case exprJumpIfNotNil:
			if stack[sp-1] != nil {
				pc = in.n - 1
			}
		case exprJumpIfPresent:
			top := stack[sp-1]
			if top != nil && !isEmpty(top) {
				pc = in.n - 1
			}
		default:
			return p.evalVM(vars, defaultEvalOptions())
		}
	}
	if sp == 0 {
		return nil, nil
	}
	return stack[sp-1], nil
}

// evalBool evaluates a compiled program as a boolean. Scalar programs (no
// calls) need no EvalOptions at all, so the decision hot path allocates
// nothing per rule; other programs go through Eval with caller options.
func (p *ExpressionProgram) evalBool(vars map[string]any, opts *EvalOptions) (bool, error) {
	if p.scalar && len(p.Instr) > 0 {
		if opts != nil && opts.MaxDepth > 0 && p.depth > opts.MaxDepth {
			return false, fmt.Errorf("expression nesting depth %d exceeds limit %d", p.depth, opts.MaxDepth)
		}
		v, err := p.evalVMScalar(vars, opts.maxSteps())
		if err != nil {
			return false, err
		}
		return truthy(v), nil
	}
	v, err := p.Eval(vars, opts)
	if err != nil {
		return false, err
	}
	return truthy(v), nil
}

func (p *ExpressionProgram) evalVM(vars map[string]any, opts *EvalOptions) (any, error) {
	// Small expressions run on a stack-allocated array; only deeper programs
	// allocate a heap stack sized exactly to the compiled max depth.
	var small [8]any
	var stack []any
	need := p.maxStack
	if need == 0 {
		need = len(p.Instr) // hand-built program: depth cannot exceed length
	}
	if need <= len(small) {
		stack = small[:]
	} else {
		stack = make([]any, need)
	}
	sp := 0
	maxSteps := opts.maxSteps()
	steps := 0
	for pc := 0; pc < len(p.Instr); pc++ {
		steps++
		if steps > maxSteps {
			return nil, fmt.Errorf("expression step limit %d exceeded", maxSteps)
		}
		in := &p.Instr[pc]
		switch in.op {
		case exprPushConst:
			stack[sp] = in.value
			sp++
		case exprPushRef:
			stack[sp] = lookupParts(vars, in.parts)
			sp++
		case exprMakeList:
			start := sp - in.n
			xs := make([]any, in.n)
			copy(xs, stack[start:sp])
			stack[start] = xs
			sp = start + 1
		case exprCall:
			start := sp - in.n
			v, err := evalCall(in.text, stack[start:sp], opts)
			if err != nil {
				return nil, err
			}
			stack[start] = v
			sp = start + 1
		case exprBinary:
			b := stack[sp-1]
			a := stack[sp-2]
			v, err := vmBinary(in.text, a, b)
			if err != nil {
				return nil, err
			}
			stack[sp-2] = v
			sp--
		case exprBetween:
			hi := stack[sp-1]
			lo := stack[sp-2]
			v := stack[sp-3]
			cl, okl := compare(v, lo)
			ch, okh := compare(v, hi)
			stack[sp-3] = okl && okh && cl >= 0 && ch <= 0
			sp -= 2
		case exprExists:
			stack[sp-1] = stack[sp-1] != nil
		case exprEmpty:
			stack[sp-1] = isEmpty(stack[sp-1])
		case exprUnary:
			top := stack[sp-1]
			if in.text == "not" {
				stack[sp-1] = !truthy(top)
			} else {
				f, ok := num(top)
				if !ok {
					return nil, fmt.Errorf("unary - requires numeric value")
				}
				stack[sp-1] = -f
			}
		case exprIndexOp:
			idx := stack[sp-1]
			base := stack[sp-2]
			v, err := exprIndex(base, idx)
			if err != nil {
				return nil, err
			}
			stack[sp-2] = v
			sp--
		case exprPart:
			stack[sp-1] = lookupPart(stack[sp-1], in.text)
		case exprRange:
			hi := stack[sp-1]
			lo := stack[sp-2]
			v, err := makeRangeValues(lo, hi, in.n == 1)
			if err != nil {
				return nil, err
			}
			stack[sp-2] = v
			sp--
		case exprIs:
			top := stack[sp-1]
			var r bool
			switch in.text {
			case "null":
				r = top == nil
			case "empty":
				r = isEmpty(top)
			case "true":
				r = truthy(top)
			case "false":
				r = !truthy(top)
			}
			if in.n == 1 {
				r = !r
			}
			stack[sp-1] = r
		case exprToBool:
			stack[sp-1] = truthy(stack[sp-1])
		case exprPop:
			sp--
			stack[sp] = nil
		case exprJump:
			pc = in.n - 1
		case exprJumpIfFalse:
			top := stack[sp-1]
			sp--
			stack[sp] = nil
			if !truthy(top) {
				pc = in.n - 1
			}
		case exprJumpIfTrue:
			top := stack[sp-1]
			sp--
			stack[sp] = nil
			if truthy(top) {
				pc = in.n - 1
			}
		case exprJumpIfNotNil:
			if stack[sp-1] != nil {
				pc = in.n - 1
			}
		case exprJumpIfPresent:
			top := stack[sp-1]
			if top != nil && !isEmpty(top) {
				pc = in.n - 1
			}
		}
	}
	if len(stack) == 0 {
		return nil, nil
	}
	return stack[sp-1], nil
}

// vmBinary fast-paths numeric/string/bool scalar operations without the
// string-normalizing evalOp switch; everything else delegates to evalOp so
// semantics stay identical to the interpreter.
func vmBinary(op string, a, b any) (any, error) {
	switch op {
	case "+", "-", "*", "/":
		af, aok := num(a)
		bf, bok := num(b)
		if aok && bok {
			switch op {
			case "+":
				return af + bf, nil
			case "-":
				return af - bf, nil
			case "*":
				return af * bf, nil
			default:
				if bf == 0 {
					return nil, fmt.Errorf("division by zero")
				}
				return af / bf, nil
			}
		}
	case "==", "!=":
		if af, aok := num(a); aok {
			if bf, bok := num(b); bok {
				if op == "==" {
					return af == bf, nil
				}
				return af != bf, nil
			}
		}
		if as, aok := a.(string); aok {
			if bs, bok := b.(string); bok {
				if op == "==" {
					return as == bs, nil
				}
				return as != bs, nil
			}
		}
		if ab, aok := a.(bool); aok {
			if bb, bok := b.(bool); bok {
				if op == "==" {
					return ab == bb, nil
				}
				return ab != bb, nil
			}
		}
	case ">", ">=", "<", "<=":
		if af, aok := num(a); aok {
			if bf, bok := num(b); bok {
				switch op {
				case ">":
					return af > bf, nil
				case ">=":
					return af >= bf, nil
				case "<":
					return af < bf, nil
				default:
					return af <= bf, nil
				}
			}
		}
	}
	return evalOp(op, a, b)
}

var errVMFallback = fmt.Errorf("expression outside VM subset")

// errVMStop tells parseExpr to stop consuming infix operators (precedence),
// mirroring the interpreter returning the left operand.
var errVMStop = fmt.Errorf("vm stop")

func vmFallbackf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errVMFallback, fmt.Sprintf(format, args...))
}

// vmCompiler compiles the token stream to bytecode. It mirrors the
// interpreter's precedence and semantics for the supported subset and
// returns errVMFallback for anything else (lambdas, comprehensions, object
// literals, pattern constructors in operand position, ...).
type vmCompiler struct {
	toks     []token
	pos      int
	code     []exprInstr
	depth    int
	maxDepth int
}

func compileExprVM(toks []token) (code []exprInstr, maxStack int, depth int, err error) {
	c := &vmCompiler{toks: toks}
	if err := c.parseExpr(0); err != nil {
		return nil, 0, 0, err
	}
	if t := c.peek(); t.kind != tokEOF && t.kind != tokNewline {
		return nil, 0, 0, vmFallbackf("leftover token %q", t.text)
	}
	folded := peepholeConstFold(c.code)
	return folded, vmMaxStack(folded), c.maxDepth, nil
}

// peepholeConstFold folds constant list literals that are consumed directly
// by membership operators (has_any/in/...) into a single constant push, and
// folds pure scalar calls over constants. Folded lists are never exposed to
// callers (the operator only reads them), so sharing them across
// evaluations is safe. Jump targets are remapped; a fold is skipped when a
// jump lands inside the folded segment.
func peepholeConstFold(code []exprInstr) []exprInstr {
	jumpTargets := map[int]bool{}
	for _, in := range code {
		switch in.op {
		case exprJump, exprJumpIfFalse, exprJumpIfTrue, exprJumpIfNotNil, exprJumpIfPresent:
			jumpTargets[in.n] = true
		}
	}
	out := make([]exprInstr, 0, len(code))
	remap := make([]int, len(code)+1)
	i := 0
	for i < len(code) {
		remap[i] = len(out)
		// Constant list consumed by a membership operator.
		if code[i].op == exprPushConst {
			j := i
			for j < len(code) && code[j].op == exprPushConst {
				j++
			}
			if j+1 < len(code) && code[j].op == exprMakeList && code[j].n == j-i &&
				code[j+1].op == exprBinary && isMembershipOp(code[j+1].text) &&
				!anyJumpInside(jumpTargets, i+1, j+1) {
				xs := make([]any, 0, j-i)
				for k := i; k < j; k++ {
					xs = append(xs, code[k].value)
				}
				out = append(out, exprInstr{op: exprPushConst, value: xs})
				for k := i + 1; k <= j; k++ {
					remap[k] = len(out)
				}
				i = j + 1
				continue
			}
			// Pure scalar call over constants: regex("..."), len("abc"), ...
			if j < len(code) && code[j].op == exprCall && code[j].n == j-i &&
				isPureConstCall(code[j].text) && !anyJumpInside(jumpTargets, i+1, j) {
				args := make([]any, 0, j-i)
				for k := i; k < j; k++ {
					args = append(args, code[k].value)
				}
				if v, err := evalCall(code[j].text, args, defaultEvalOptions()); err == nil && isScalarConst(v) {
					out = append(out, exprInstr{op: exprPushConst, value: v})
					for k := i + 1; k <= j; k++ {
						remap[k] = len(out)
					}
					i = j + 1
					continue
				}
			}
		}
		out = append(out, code[i])
		i++
	}
	remap[len(code)] = len(out)
	for idx := range out {
		switch out[idx].op {
		case exprJump, exprJumpIfFalse, exprJumpIfTrue, exprJumpIfNotNil, exprJumpIfPresent:
			if out[idx].n >= 0 && out[idx].n <= len(code) {
				out[idx].n = remap[out[idx].n]
			}
		}
	}
	return out
}

func anyJumpInside(targets map[int]bool, lo, hi int) bool {
	for t := lo; t < hi; t++ {
		if targets[t] {
			return true
		}
	}
	return false
}

func isMembershipOp(op string) bool {
	switch op {
	case "has_any", "has_all", "not_has_any", "not_has_all", "in", "not_in":
		return true
	}
	return false
}

func isPureConstCall(name string) bool {
	switch name {
	case "regex", "len", "length", "upper", "lower", "trim", "title",
		"abs", "floor", "ceil", "round", "sqrt", "sign",
		"starts_with", "startswith", "ends_with", "endswith",
		"contains", "index_of", "last_index_of", "empty", "exists":
		return true
	}
	return false
}

func isScalarConst(v any) bool {
	switch v.(type) {
	case nil, bool, string, int, int64, float64, *regexp.Regexp:
		return true
	}
	return false
}

func vmMaxStack(code []exprInstr) int {
	depth, max := 0, 0
	for _, in := range code {
		switch in.op {
		case exprPushConst, exprPushRef:
			depth++
		case exprMakeList, exprCall:
			depth -= in.n - 1
		case exprBinary, exprIndexOp, exprRange:
			depth--
		case exprBetween:
			depth -= 2
		case exprPop, exprJumpIfFalse, exprJumpIfTrue:
			depth--
		}
		if depth > max {
			max = depth
		}
		if depth < 0 {
			depth = 0
		}
	}
	if max < 1 {
		max = 1
	}
	return max
}

func (c *vmCompiler) emit(in exprInstr) int {
	c.code = append(c.code, in)
	return len(c.code) - 1
}

func (c *vmCompiler) patch(at, target int) {
	c.code[at].n = target
}

func (c *vmCompiler) peek() token {
	if c.pos >= len(c.toks) {
		return token{kind: tokEOF}
	}
	return c.toks[c.pos]
}

func (c *vmCompiler) peekN(n int) token {
	if c.pos+n >= len(c.toks) {
		return token{kind: tokEOF}
	}
	return c.toks[c.pos+n]
}

func (c *vmCompiler) next() token {
	t := c.peek()
	if c.pos < len(c.toks) {
		c.pos++
	}
	return t
}

func (c *vmCompiler) enter() error {
	c.depth++
	if c.depth > c.maxDepth {
		c.maxDepth = c.depth
	}
	if c.depth > defaultMaxExprDepth {
		return vmFallbackf("nesting too deep for VM")
	}
	return nil
}

func (c *vmCompiler) parseExpr(minPrec int) error {
	if err := c.enter(); err != nil {
		return err
	}
	defer func() { c.depth-- }()
	if err := c.prefix(); err != nil {
		return err
	}
	for {
		t := c.peek()
		if t.kind == tokEOF || t.kind == tokNewline || t.kind == tokRBrace ||
			t.kind == tokRParen || t.kind == tokRBracket || t.kind == tokComma {
			return nil
		}
		// Postfix index: expr[idx]
		if t.kind == tokLBracket {
			if 8 < minPrec {
				return nil
			}
			c.next()
			if err := c.parseExpr(0); err != nil {
				return err
			}
			if c.peek().kind != tokRBracket {
				return vmFallbackf("expected ']'")
			}
			c.next()
			c.emit(exprInstr{op: exprIndexOp})
			continue
		}
		// Optional chaining: expr?.field (nil-safe part access)
		if t.text == "?" && c.peekN(1).kind == tokDot {
			if 8 < minPrec {
				return nil
			}
			c.next()
			c.next()
			name := c.next()
			if name.kind != tokIdent {
				return vmFallbackf("expected field name after '?.'")
			}
			c.emit(exprInstr{op: exprPart, text: name.text})
			continue
		}
		// Plain part access after call/index/optional chain: expr.field
		if t.kind == tokDot && c.peekN(1).kind == tokIdent {
			if 8 < minPrec {
				return nil
			}
			c.next()
			name := c.next()
			c.emit(exprInstr{op: exprPart, text: name.text})
			continue
		}
		// Range: lo..hi / lo..<hi
		if t.kind == tokDot && c.peekN(1).kind == tokDot {
			if 4 < minPrec {
				return nil
			}
			c.next()
			c.next()
			inclusive := 1
			if c.peek().text == "<" {
				c.next()
				inclusive = 0
			}
			if err := c.parseExpr(5); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprRange, n: inclusive})
			continue
		}
		low := strings.ToLower(t.text)
		if low == "exists" || low == "empty" {
			if 8 < minPrec {
				return nil
			}
			c.next()
			if low == "exists" {
				c.emit(exprInstr{op: exprExists})
			} else {
				c.emit(exprInstr{op: exprEmpty})
			}
			continue
		}
		if low == "is" {
			if 4 < minPrec {
				return nil
			}
			c.next()
			neg := 0
			if strings.EqualFold(c.peek().text, "not") {
				neg = 1
				c.next()
			}
			switch strings.ToLower(c.peek().text) {
			case "null", "nil":
				c.next()
				c.emit(exprInstr{op: exprIs, text: "null", n: neg})
			case "empty":
				c.next()
				c.emit(exprInstr{op: exprIs, text: "empty", n: neg})
			case "true":
				c.next()
				c.emit(exprInstr{op: exprIs, text: "true", n: neg})
			case "false":
				c.next()
				c.emit(exprInstr{op: exprIs, text: "false", n: neg})
			default:
				if err := c.parseExpr(5); err != nil {
					return err
				}
				op := "=="
				if neg == 1 {
					op = "!="
				}
				c.emit(exprInstr{op: exprBinary, text: op})
			}
			continue
		}
		if low == "not" {
			if err := c.compileNotInfix(minPrec); err != nil {
				if err == errVMStop {
					return nil
				}
				return err
			}
			continue
		}
		if low == "between" {
			if 4 < minPrec {
				return nil
			}
			if err := c.compileBetween(false); err != nil {
				return err
			}
			continue
		}
		if low == "in" {
			if 4 < minPrec {
				return nil
			}
			c.next()
			if err := c.compileInOperand(); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprBinary, text: "in"})
			continue
		}
		// Pipe: expr |> fn(args...) == fn(expr, args...)
		if t.text == "|" && c.peekN(1).text == ">" {
			if 1 < minPrec {
				return nil
			}
			c.next()
			c.next()
			if err := c.compilePipeTarget(); err != nil {
				return err
			}
			continue
		}
		// Null coalescing: expr ?? fallback (right side only when nil)
		if t.text == "?" && c.peekN(1).text == "?" {
			if 1 < minPrec {
				return nil
			}
			c.next()
			c.next()
			jump := c.emit(exprInstr{op: exprJumpIfNotNil})
			c.emit(exprInstr{op: exprPop})
			if err := c.parseExpr(2); err != nil {
				return err
			}
			c.patch(jump, len(c.code))
			continue
		}
		// Ternary: cond ? then : else (only the taken branch runs)
		if t.text == "?" {
			if 1 < minPrec {
				return nil
			}
			c.next()
			jumpElse := c.emit(exprInstr{op: exprJumpIfFalse})
			if err := c.parseExpr(0); err != nil {
				return err
			}
			if c.peek().text != ":" {
				return vmFallbackf("expected ':' in ternary")
			}
			c.next()
			jumpEnd := c.emit(exprInstr{op: exprJump})
			c.patch(jumpElse, len(c.code))
			if err := c.parseExpr(1); err != nil {
				return err
			}
			c.patch(jumpEnd, len(c.code))
			continue
		}
		op := t.text
		if t.kind == tokIdent {
			op = strings.ToLower(op)
		}
		prec, ok := infixPrecedence(op)
		if !ok || prec < minPrec {
			return nil
		}
		c.next()
		// Short-circuit boolean operators compile to jumps so the right
		// side is never executed when the left side decides the result.
		if op == "and" || op == "&&" {
			jumpFalse := c.emit(exprInstr{op: exprJumpIfFalse})
			if err := c.parseExpr(prec + 1); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprToBool})
			jumpEnd := c.emit(exprInstr{op: exprJump})
			c.patch(jumpFalse, len(c.code))
			c.emit(exprInstr{op: exprPushConst, value: false})
			c.patch(jumpEnd, len(c.code))
			continue
		}
		if op == "or" || op == "||" {
			jumpTrue := c.emit(exprInstr{op: exprJumpIfTrue})
			if err := c.parseExpr(prec + 1); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprToBool})
			jumpEnd := c.emit(exprInstr{op: exprJump})
			c.patch(jumpTrue, len(c.code))
			c.emit(exprInstr{op: exprPushConst, value: true})
			c.patch(jumpEnd, len(c.code))
			continue
		}
		if err := c.parseExpr(prec + 1); err != nil {
			return err
		}
		c.emit(exprInstr{op: exprBinary, text: op})
	}
}

func (c *vmCompiler) compileNotInfix(minPrec int) error {
	nextLow := strings.ToLower(c.peekN(1).text)
	switch nextLow {
	case "exists", "empty":
		if 8 < minPrec {
			return errVMStop
		}
		c.next()
		c.next()
		if nextLow == "exists" {
			c.emit(exprInstr{op: exprExists})
		} else {
			c.emit(exprInstr{op: exprEmpty})
		}
		c.emit(exprInstr{op: exprUnary, text: "not"})
		return nil
	case "between":
		if 4 < minPrec {
			return errVMStop
		}
		c.next() // not
		return c.compileBetween(true)
	case "in":
		if 4 < minPrec {
			return errVMStop
		}
		c.next()
		c.next()
		if err := c.compileInOperand(); err != nil {
			return err
		}
		c.emit(exprInstr{op: exprBinary, text: "not_in"})
		return nil
	}
	negated := map[string]string{
		"like": "not_like", "ilike": "not_ilike", "matches": "not_matches",
		"contains": "not_contains", "has": "not_contains",
		"has_any": "not_has_any", "has_all": "not_has_all",
		"starts_with": "not_starts_with", "startswith": "not_starts_with",
		"ends_with": "not_ends_with", "endswith": "not_ends_with",
		"equals": "!=",
	}
	op, ok := negated[nextLow]
	if !ok {
		return errVMFallback
	}
	if 4 < minPrec {
		return errVMStop
	}
	c.next()
	c.next()
	if err := c.parseExpr(5); err != nil {
		return err
	}
	c.emit(exprInstr{op: exprBinary, text: op})
	return nil
}

func (c *vmCompiler) compileBetween(negated bool) error {
	c.next() // between
	if err := c.parseExpr(4); err != nil {
		return err
	}
	if !strings.EqualFold(c.peek().text, "and") {
		return vmFallbackf("expected 'AND' in between")
	}
	c.next()
	if err := c.parseExpr(4); err != nil {
		return err
	}
	c.emit(exprInstr{op: exprBetween})
	if negated {
		c.emit(exprInstr{op: exprUnary, text: "not"})
	}
	return nil
}

func (c *vmCompiler) compileInOperand() error {
	if c.peek().kind == tokLParen {
		c.next()
		count := 0
		for c.peek().kind != tokRParen && c.peek().kind != tokEOF {
			if err := c.parseExpr(0); err != nil {
				return err
			}
			count++
			if c.peek().kind == tokComma {
				c.next()
			}
		}
		if c.peek().kind != tokRParen {
			return vmFallbackf("expected ')' after IN list")
		}
		c.next()
		c.emit(exprInstr{op: exprMakeList, n: count})
		return nil
	}
	if err := c.parseExpr(5); err != nil {
		return err
	}
	// Allow `x in 1..5` without parentheses.
	if c.peek().kind == tokDot && c.peekN(1).kind == tokDot {
		c.next()
		c.next()
		inclusive := 1
		if c.peek().text == "<" {
			c.next()
			inclusive = 0
		}
		if err := c.parseExpr(5); err != nil {
			return err
		}
		c.emit(exprInstr{op: exprRange, n: inclusive})
	}
	return nil
}

func (c *vmCompiler) compilePipeTarget() error {
	nameTok := c.next()
	if nameTok.kind != tokIdent {
		return vmFallbackf("pipe target must be a function name")
	}
	name := nameTok.text
	for c.peek().kind == tokDot && c.peekN(1).kind == tokIdent {
		c.next()
		name += "." + c.next().text
	}
	if name == "coalesce" {
		return vmFallbackf("pipe into coalesce")
	}
	argc := 1 // piped value already on the stack
	if c.peek().kind == tokLParen {
		c.next()
		for c.peek().kind != tokRParen && c.peek().kind != tokEOF {
			if err := c.parseExpr(0); err != nil {
				return err
			}
			argc++
			if c.peek().kind == tokComma {
				c.next()
			}
		}
		if c.peek().kind != tokRParen {
			return vmFallbackf("expected ')' after pipe call")
		}
		c.next()
	}
	c.emit(exprInstr{op: exprCall, text: name, n: argc})
	return nil
}

func (c *vmCompiler) prefix() error {
	t := c.next()
	switch t.kind {
	case tokString:
		c.emit(exprInstr{op: exprPushConst, value: t.text})
		return nil
	case tokNumber:
		c.emit(exprInstr{op: exprPushConst, value: parseNumber(t).ToInterface(false)})
		return nil
	case tokOperator:
		switch t.text {
		case "!":
			if err := c.parseExpr(8); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprUnary, text: "not"})
			return nil
		case "-":
			if err := c.parseExpr(8); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprUnary, text: "neg"})
			return nil
		}
		return vmFallbackf("unexpected token %q", t.text)
	case tokLParen:
		if isLambdaStart(c.toks, c.pos-1) {
			return vmFallbackf("lambda")
		}
		if c.peek().kind == tokRParen {
			c.next()
			c.emit(exprInstr{op: exprMakeList, n: 0})
			return nil
		}
		if err := c.parseExpr(0); err != nil {
			return err
		}
		if c.peek().kind == tokComma {
			count := 1
			for c.peek().kind == tokComma {
				c.next()
				if c.peek().kind == tokRParen {
					break
				}
				if err := c.parseExpr(0); err != nil {
					return err
				}
				count++
			}
			if c.peek().kind != tokRParen {
				return vmFallbackf("expected ')'")
			}
			c.next()
			c.emit(exprInstr{op: exprMakeList, n: count})
			return nil
		}
		if c.peek().kind != tokRParen {
			return vmFallbackf("expected ')'")
		}
		c.next()
		return nil
	case tokLBracket:
		if isComprehensionStart(c.toks, c.pos-1) {
			return vmFallbackf("comprehension")
		}
		count := 0
		for c.peek().kind != tokRBracket && c.peek().kind != tokEOF {
			if err := c.parseExpr(0); err != nil {
				return err
			}
			count++
			if c.peek().kind == tokComma {
				c.next()
			}
		}
		if c.peek().kind != tokRBracket {
			return vmFallbackf("expected ']'")
		}
		c.next()
		c.emit(exprInstr{op: exprMakeList, n: count})
		return nil
	case tokIdent:
		if isLambdaStart(c.toks, c.pos-1) {
			return vmFallbackf("lambda")
		}
		if strings.EqualFold(t.text, "true") && c.peek().kind != tokDot {
			c.emit(exprInstr{op: exprPushConst, value: true})
			return nil
		}
		if strings.EqualFold(t.text, "false") && c.peek().kind != tokDot {
			c.emit(exprInstr{op: exprPushConst, value: false})
			return nil
		}
		if (strings.EqualFold(t.text, "null") || strings.EqualFold(t.text, "nil")) && c.peek().kind != tokDot {
			c.emit(exprInstr{op: exprPushConst, value: nil})
			return nil
		}
		if strings.EqualFold(t.text, "not") && c.peek().kind != tokDot {
			if err := c.parseExpr(8); err != nil {
				return err
			}
			c.emit(exprInstr{op: exprUnary, text: "not"})
			return nil
		}
		if t.text == "ANY" && c.peek().kind != tokDot && c.peek().kind != tokLParen {
			c.emit(exprInstr{op: exprPushConst, value: SymbolANY})
			return nil
		}
		if t.text == "NONE" && c.peek().kind != tokDot && c.peek().kind != tokLParen {
			c.emit(exprInstr{op: exprPushConst, value: OptionalValue{Present: false}})
			return nil
		}
		// Collect a plain dotted path; stop before ?. so the postfix loop
		// can emit nil-safe part access.
		parts := []string{t.text}
		for c.peek().kind == tokDot && c.peekN(1).kind == tokIdent {
			c.next()
			parts = append(parts, c.next().text)
		}
		if len(parts) == 2 && parts[0] == "time" && parts[1] == "now" && c.peek().kind != tokLParen {
			c.emit(exprInstr{op: exprCall, text: "now", n: 0})
			return nil
		}
		if c.peek().kind == tokLParen {
			return c.call(strings.Join(parts, "."))
		}
		c.emit(exprInstr{op: exprPushRef, parts: parts})
		return nil
	default:
		return vmFallbackf("unexpected token %q", t.text)
	}
}

func (c *vmCompiler) call(name string) error {
	c.next() // '('
	if name == "coalesce" {
		// Short-circuit: stop at the first present argument; later
		// arguments are compiled behind jumps and never execute.
		var jumps []int
		for c.peek().kind != tokRParen && c.peek().kind != tokEOF {
			if err := c.parseExpr(0); err != nil {
				return err
			}
			jumps = append(jumps, c.emit(exprInstr{op: exprJumpIfPresent}))
			c.emit(exprInstr{op: exprPop})
			if c.peek().kind == tokComma {
				c.next()
			}
		}
		if c.peek().kind != tokRParen {
			return vmFallbackf("expected ')' after coalesce arguments")
		}
		c.next()
		c.emit(exprInstr{op: exprPushConst, value: nil})
		for _, j := range jumps {
			c.patch(j, len(c.code))
		}
		return nil
	}
	argc := 0
	for c.peek().kind != tokRParen && c.peek().kind != tokEOF {
		if err := c.parseExpr(0); err != nil {
			return err
		}
		argc++
		if c.peek().kind == tokComma {
			c.next()
		}
	}
	if c.peek().kind != tokRParen {
		return vmFallbackf("expected ')' after call arguments")
	}
	c.next()
	c.emit(exprInstr{op: exprCall, text: name, n: argc})
	return nil
}

func exprTokens(raw string) ([]token, error) {
	if cached, ok := exprTokenCache.get(raw); ok {
		return cached, nil
	}
	toks, errs := lexString("<expr>", raw)
	if len(errs) > 0 {
		return nil, errs
	}
	toks = splitRangeNumberTokens(toks)
	return exprTokenCache.put(raw, toks), nil
}

// splitRangeNumberTokens rewrites number tokens that swallowed a range
// operator: the lexer consumes digits and dots greedily, so "1..10" arrives
// as one number token and "1..<10" as "1.." followed by "<". Splitting here
// (expression tokenization only) makes ranges work without touching the
// document lexer.
func splitRangeNumberTokens(toks []token) []token {
	needs := false
	for _, t := range toks {
		if t.kind == tokNumber && strings.Contains(t.text, "..") {
			needs = true
			break
		}
	}
	if !needs {
		return toks
	}
	out := make([]token, 0, len(toks)+4)
	for _, t := range toks {
		if t.kind != tokNumber || !strings.Contains(t.text, "..") {
			out = append(out, t)
			continue
		}
		i := strings.Index(t.text, "..")
		lo, hi := t.text[:i], t.text[i+2:]
		if lo != "" {
			out = append(out, token{kind: tokNumber, text: lo, span: t.span})
		}
		out = append(out,
			token{kind: tokDot, text: ".", span: t.span},
			token{kind: tokDot, text: ".", span: t.span})
		if hi != "" {
			out = append(out, token{kind: tokNumber, text: hi, span: t.span})
		}
	}
	return out
}

// isLambdaStart reports whether toks[i:] begins a lambda: `x => ...` or
// `(x, y) => ...`.
func isLambdaStart(toks []token, i int) bool {
	if i < 0 || i >= len(toks) {
		return false
	}
	if toks[i].kind == tokIdent {
		return i+2 < len(toks) && toks[i+1].kind == tokEqual && toks[i+2].text == ">"
	}
	if toks[i].kind == tokLParen {
		depth := 0
		for j := i; j < len(toks); j++ {
			switch toks[j].kind {
			case tokLParen:
				depth++
			case tokRParen:
				depth--
				if depth == 0 {
					return j+2 < len(toks) && toks[j+1].kind == tokEqual && toks[j+2].text == ">"
				}
			case tokEOF, tokNewline:
				return false
			}
		}
	}
	return false
}

// isComprehensionStart reports whether toks[i:] begins `[for x in ...]`.
func isComprehensionStart(toks []token, i int) bool {
	if i+3 >= len(toks) || toks[i].kind != tokLBracket {
		return false
	}
	if toks[i+1].kind != tokIdent || toks[i+1].text != "for" {
		return false
	}
	if toks[i+2].kind != tokIdent {
		return false
	}
	// [for x in ...] or [for k, v in ...]
	if toks[i+3].kind == tokIdent && toks[i+3].text == "in" {
		return true
	}
	return toks[i+3].kind == tokComma && i+5 < len(toks) &&
		toks[i+4].kind == tokIdent &&
		toks[i+5].kind == tokIdent && toks[i+5].text == "in"
}

type exprParser struct {
	toks []token
	pos  int
	vars map[string]any
	opts *EvalOptions
	// checkOnly makes the parser validate grammar only: names and calls
	// produce a nil placeholder instead of looking up variables or invoking
	// functions, and operators skip their arithmetic/comparison. This lets
	// CompileExpression detect syntax errors without any data.
	checkOnly bool
	// skip > 0 means the parser is walking an untaken short-circuit branch:
	// grammar is consumed but nothing is evaluated, so errors, capability
	// checks and host calls in that branch never fire.
	skip  int
	depth int
	steps int
	// noLambda suppresses lambda detection while parsing a comprehension
	// iterable, where `xs => ...` is the comprehension arrow, not a lambda.
	noLambda int
}

// inactive reports whether evaluation is suppressed (syntax check or an
// untaken short-circuit branch).
func (e *exprParser) inactive() bool {
	return e.checkOnly || e.skip > 0
}

func (e *exprParser) enter() error {
	e.depth++
	e.steps++
	if e.depth > e.opts.maxDepth() {
		return fmt.Errorf("expression nesting depth exceeds limit %d", e.opts.maxDepth())
	}
	if e.steps > e.opts.maxSteps() {
		return fmt.Errorf("expression step limit %d exceeded", e.opts.maxSteps())
	}
	return nil
}

// parseSkipped parses an expression for grammar only, without evaluating it.
// Used for untaken &&/||/ternary/??/coalesce branches.
func (e *exprParser) parseSkipped(minPrec int) error {
	e.skip++
	_, err := e.parseExpr(minPrec)
	e.skip--
	return err
}

// checkExprSyntax validates the grammar of a raw expression (or `match ...`
// program) without computing a value, so it needs no variables and calls no
// custom functions. It is what CompileExpression uses to catch typos like
// `(a`, `a ==`, or `x y` at compile time instead of first evaluation.
func checkExprSyntax(raw string) error {
	return checkExprSyntaxDepth(raw, 0)
}

func checkExprSyntaxDepth(raw string, depth int) error {
	if depth > defaultMaxExprDepth {
		return fmt.Errorf("expression nesting depth exceeds limit %d", defaultMaxExprDepth)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "match ") || strings.HasPrefix(raw, "match(") {
		return checkMatchSyntaxDepth(raw, depth)
	}
	if isLetExpr(raw) {
		bindings, body, err := splitLetExpr(raw)
		if err != nil {
			return err
		}
		for _, b := range bindings {
			if err := checkExprSyntaxDepth(b.expr, depth+1); err != nil {
				return err
			}
		}
		return checkExprSyntaxDepth(body, depth+1)
	}
	toks, err := exprTokens(raw)
	if err != nil {
		return err
	}
	_, err = (&exprParser{toks: toks, opts: defaultEvalOptions(), checkOnly: true}).parse()
	return err
}

type letBinding struct {
	names       []string
	destructure bool
	expr        string
}

// isLetExpr reports whether raw is an expression-level let:
// `let x = 5 in x * 2`, `let x = 5, y = x + 1 in y`, or
// `let { host, port } = server in port`. The first top-level `in`
// separates bindings from the body, so a binding that itself uses the
// `in` operator must parenthesize it: `let ok = (a in b) in ok`.
func isLetExpr(raw string) bool {
	return strings.HasPrefix(raw, "let ") || strings.HasPrefix(raw, "let\t") || strings.HasPrefix(raw, "let{")
}

func splitLetExpr(raw string) ([]letBinding, string, error) {
	toks, err := exprTokens(raw)
	if err != nil {
		return nil, "", err
	}
	// Find the first top-level `in`.
	depth := 0
	inIdx := -1
	for i, t := range toks {
		switch t.kind {
		case tokLParen, tokLBracket, tokLBrace:
			depth++
		case tokRParen, tokRBracket, tokRBrace:
			depth--
		case tokIdent:
			if depth == 0 && t.text == "in" && i > 1 {
				inIdx = i
			}
		}
		if inIdx >= 0 {
			break
		}
	}
	if inIdx < 0 {
		return nil, "", fmt.Errorf("let expression requires 'in': let name = value in body")
	}
	bodyStart := toks[inIdx].span.End.Offset
	if bodyStart > len(raw) {
		return nil, "", fmt.Errorf("invalid let expression")
	}
	body := strings.TrimSpace(raw[bodyStart:])
	if body == "" {
		return nil, "", fmt.Errorf("let expression requires a body after 'in'")
	}
	// Binding segment is between `let` and `in`; split on top-level commas
	// that start another binding (ident or { ... } followed by '=').
	seg := toks[1:inIdx]
	var groups [][]token
	depth = 0
	start := 0
	for i, t := range seg {
		switch t.kind {
		case tokLParen, tokLBracket, tokLBrace:
			depth++
		case tokRParen, tokRBracket, tokRBrace:
			depth--
		case tokComma:
			if depth == 0 && i+2 < len(seg) && seg[i+1].kind == tokIdent && seg[i+2].kind == tokEqual {
				groups = append(groups, seg[start:i])
				start = i + 1
			}
		}
	}
	groups = append(groups, seg[start:])
	var bindings []letBinding
	for _, g := range groups {
		// Skip newlines at group edges.
		for len(g) > 0 && g[0].kind == tokNewline {
			g = g[1:]
		}
		for len(g) > 0 && g[len(g)-1].kind == tokNewline {
			g = g[:len(g)-1]
		}
		if len(g) < 3 {
			return nil, "", fmt.Errorf("invalid let binding, expected: let name = value in body")
		}
		var b letBinding
		eq := -1
		if g[0].kind == tokLBrace {
			b.destructure = true
			for i, t := range g {
				if t.kind == tokRBrace {
					if i+1 < len(g) && g[i+1].kind == tokEqual {
						eq = i + 1
					}
					break
				}
				if t.kind == tokIdent {
					b.names = append(b.names, t.text)
				}
			}
		} else if g[0].kind == tokIdent {
			b.names = []string{g[0].text}
			// Optional type annotation: let x int = 5 in x
			for i := 1; i < len(g); i++ {
				if g[i].kind == tokEqual {
					eq = i
					break
				}
			}
		}
		if eq < 0 || eq+1 >= len(g) || len(b.names) == 0 {
			return nil, "", fmt.Errorf("invalid let binding, expected: let name = value in body")
		}
		exprStart := g[eq+1].span.Start.Offset
		exprEnd := g[len(g)-1].span.End.Offset
		if exprStart < 0 || exprEnd > len(raw) || exprStart >= exprEnd {
			return nil, "", fmt.Errorf("invalid let binding value")
		}
		b.expr = strings.TrimSpace(raw[exprStart:exprEnd])
		bindings = append(bindings, b)
	}
	return bindings, body, nil
}

func checkMatchSyntaxDepth(raw string, depth int) error {
	prog, err := compileMatchProgram(raw)
	if err != nil {
		return err
	}
	if err := checkExprSyntaxDepth(prog.Subject, depth+1); err != nil {
		return err
	}
	for _, c := range prog.Cases {
		if c.Guard != "" {
			if err := checkExprSyntaxDepth(c.Guard, depth+1); err != nil {
				return err
			}
		}
		if err := checkExprSyntaxDepth(c.Result, depth+1); err != nil {
			return err
		}
	}
	if prog.Default != "" {
		return checkExprSyntaxDepth(prog.Default, depth+1)
	}
	return nil
}

func evalProgramRaw(raw string, vars map[string]any, opts *EvalOptions) (any, error) {
	return evalProgramRawDepth(raw, vars, opts, 0)
}

func evalProgramRawDepth(raw string, vars map[string]any, opts *EvalOptions, depth int) (any, error) {
	if opts == nil {
		opts = defaultEvalOptions()
	}
	if depth > opts.maxDepth() {
		return nil, fmt.Errorf("expression nesting depth exceeds limit %d", opts.maxDepth())
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.HasPrefix(raw, "match ") || strings.HasPrefix(raw, "match(") {
		return evalMatchRawDepth(raw, vars, opts, depth)
	}
	if isLetExpr(raw) {
		bindings, body, err := splitLetExpr(raw)
		if err != nil {
			return nil, err
		}
		scope := make(map[string]any, len(vars)+len(bindings))
		for k, v := range vars {
			scope[k] = v
		}
		for _, b := range bindings {
			v, err := evalProgramRawDepth(b.expr, scope, opts, depth+1)
			if err != nil {
				return nil, err
			}
			if b.destructure {
				obj, ok := v.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("let destructuring requires an object value, got %T", v)
				}
				for _, name := range b.names {
					field, ok := obj[name]
					if !ok {
						return nil, fmt.Errorf("let destructuring: object has no field %q", name)
					}
					scope[name] = field
				}
			} else {
				scope[b.names[0]] = v
			}
		}
		return evalProgramRawDepth(body, scope, opts, depth+1)
	}
	toks, err := exprTokens(raw)
	if err != nil {
		return nil, err
	}
	return (&exprParser{toks: toks, vars: vars, opts: opts, depth: depth}).parse()
}

func (e *exprParser) parse() (any, error) {
	v, err := e.parseExpr(0)
	if err != nil {
		return nil, err
	}
	if t := e.peek(); t.kind != tokEOF && t.kind != tokNewline {
		return nil, fmt.Errorf("unexpected token %q after expression", t.text)
	}
	return v, nil
}

func (e *exprParser) parseExpr(minPrec int) (any, error) {
	if err := e.enter(); err != nil {
		return nil, err
	}
	defer func() { e.depth-- }()
	left, err := e.prefix()
	if err != nil {
		return nil, err
	}
	for {
		t := e.peek()
		if t.kind == tokEOF || t.kind == tokNewline || t.kind == tokRBrace || t.kind == tokRParen || t.kind == tokRBracket || t.kind == tokComma {
			return left, nil
		}
		if t.kind == tokLBracket {
			if 8 < minPrec {
				return left, nil
			}
			e.next()
			idx, err := e.parseExpr(0)
			if err != nil {
				return nil, err
			}
			if e.peek().kind != tokRBracket {
				return nil, fmt.Errorf("expected ']'")
			}
			e.next()
			if e.inactive() {
				left = nil
				continue
			}
			left, err = exprIndex(left, idx)
			if err != nil {
				return nil, err
			}
			continue
		}
		// Optional chaining: expr?.field is nil-safe part access.
		if t.text == "?" && e.peekN(1).kind == tokDot {
			if 8 < minPrec {
				return left, nil
			}
			e.next()
			e.next()
			name := e.next()
			if name.kind != tokIdent {
				return nil, fmt.Errorf("expected field name after '?.'")
			}
			if e.inactive() {
				left = nil
			} else {
				left = lookupPart(left, name.text)
			}
			continue
		}
		// Range: lo..hi (inclusive) / lo..<hi (exclusive).
		if t.kind == tokDot && e.peekN(1).kind == tokDot {
			if 4 < minPrec {
				return left, nil
			}
			e.next()
			e.next()
			inclusive := true
			if e.peek().text == "<" {
				e.next()
				inclusive = false
			}
			right, err := e.parseExpr(5)
			if err != nil {
				return nil, err
			}
			if e.inactive() {
				left = nil
				continue
			}
			left, err = makeRangeValues(left, right, inclusive)
			if err != nil {
				return nil, err
			}
			continue
		}
		// Plain part access after call/index/optional chain: expr.field.
		if t.kind == tokDot && e.peekN(1).kind == tokIdent {
			if 8 < minPrec {
				return left, nil
			}
			e.next()
			name := e.next()
			if e.inactive() {
				left = nil
			} else {
				left = lookupPart(left, name.text)
			}
			continue
		}
		low := strings.ToLower(t.text)
		if low == "exists" || low == "empty" {
			if 8 < minPrec {
				return left, nil
			}
			e.next()
			if e.inactive() {
				left = nil
			} else if low == "exists" {
				left = left != nil
			} else {
				left = isEmpty(left)
			}
			continue
		}
		if low == "is" {
			if 4 < minPrec {
				return left, nil
			}
			e.next() // consume "is"
			isNeg := false
			if strings.EqualFold(e.peek().text, "not") {
				isNeg = true
				e.next() // consume "not"
			}
			nextLow := strings.ToLower(e.peek().text)
			switch nextLow {
			case "null", "nil":
				e.next()
				if e.inactive() {
					left = nil
				} else if isNeg {
					left = (left != nil)
				} else {
					left = (left == nil)
				}
				continue
			case "empty":
				e.next()
				if e.inactive() {
					left = nil
				} else if isNeg {
					left = !isEmpty(left)
				} else {
					left = isEmpty(left)
				}
				continue
			case "true":
				e.next()
				if e.inactive() {
					left = nil
				} else if isNeg {
					left = !truthy(left)
				} else {
					left = truthy(left)
				}
				continue
			case "false":
				e.next()
				if e.inactive() {
					left = nil
				} else if isNeg {
					left = truthy(left)
				} else {
					left = !truthy(left)
				}
				continue
			default:
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else if isNeg {
					left = !equalLoose(left, right)
				} else {
					left = equalLoose(left, right)
				}
				continue
			}
		}
		if low == "not" {
			nextLow := strings.ToLower(e.peekN(1).text)
			switch nextLow {
			case "in":
				if 4 < minPrec {
					return left, nil
				}
				e.next() // consume "not"
				e.next() // consume "in"
				var right any
				if e.peek().kind == tokLParen {
					e.next() // consume '('
					var items []any
					for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
						item, err := e.parseExpr(0)
						if err != nil {
							return nil, err
						}
						items = append(items, item)
						if e.peek().kind == tokComma {
							e.next()
						}
					}
					if e.peek().kind != tokRParen {
						return nil, fmt.Errorf("expected ')' after NOT IN list")
					}
					e.next() // consume ')'
					right = items
				} else {
					var err error
					right, err = e.parseExpr(5)
					if err != nil {
						return nil, err
					}
					right, err = e.maybeRange(right)
					if err != nil {
						return nil, err
					}
				}
				if e.inactive() {
					left = nil
				} else {
					v, err := evalOp("not_in", left, right)
					if err != nil {
						return nil, err
					}
					left = v
				}
				continue
			case "between":
				if 4 < minPrec {
					return left, nil
				}
				e.next() // consume "not"
				e.next() // consume "between"
				lo, err := e.parseExpr(4)
				if err != nil {
					return nil, err
				}
				if !strings.EqualFold(e.peek().text, "and") {
					return nil, fmt.Errorf("expected 'AND' in not between expression")
				}
				e.next() // consume "and"
				hi, err := e.parseExpr(4)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					cl, okl := compare(left, lo)
					ch, okh := compare(left, hi)
					left = !(okl && okh && cl >= 0 && ch <= 0)
				}
				continue
			case "like":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_like", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "ilike":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_ilike", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "matches":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_matches", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "contains", "has":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_contains", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "has_any":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_has_any", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "has_all":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_has_all", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "starts_with", "startswith":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_starts_with", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "ends_with", "endswith":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("not_ends_with", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "equals":
				if 4 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				right, err := e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				if e.inactive() {
					left = nil
				} else {
					left, err = evalOp("!=", left, right)
					if err != nil {
						return nil, err
					}
				}
				continue
			case "exists":
				if 8 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				if e.inactive() {
					left = nil
				} else {
					left = (left == nil)
				}
				continue
			case "empty":
				if 8 < minPrec {
					return left, nil
				}
				e.next()
				e.next()
				if e.inactive() {
					left = nil
				} else {
					left = !isEmpty(left)
				}
				continue
			}
		}
		if low == "between" {
			if 4 < minPrec {
				return left, nil
			}
			e.next() // consume "between"
			lo, err := e.parseExpr(4)
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(e.peek().text, "and") {
				return nil, fmt.Errorf("expected 'AND' in between expression")
			}
			e.next() // consume "and"
			hi, err := e.parseExpr(4)
			if err != nil {
				return nil, err
			}
			if e.inactive() {
				left = nil
				continue
			}
			cl, okl := compare(left, lo)
			ch, okh := compare(left, hi)
			left = okl && okh && cl >= 0 && ch <= 0
			continue
		}
		if low == "in" {
			if 4 < minPrec {
				return left, nil
			}
			e.next() // consume "in"
			var right any
			if e.peek().kind == tokLParen {
				e.next() // consume '('
				var items []any
				for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
					item, err := e.parseExpr(0)
					if err != nil {
						return nil, err
					}
					items = append(items, item)
					if e.peek().kind == tokComma {
						e.next()
					}
				}
				if e.peek().kind != tokRParen {
					return nil, fmt.Errorf("expected ')' after IN list")
				}
				e.next() // consume ')'
				right = items
			} else {
				var err error
				right, err = e.parseExpr(5)
				if err != nil {
					return nil, err
				}
				right, err = e.maybeRange(right)
				if err != nil {
					return nil, err
				}
			}
			if e.inactive() {
				left = nil
			} else {
				v, err := evalOp("in", left, right)
				if err != nil {
					return nil, err
				}
				left = v
			}
			continue
		}
		// Pipe: expr |> fn(args...) is fn(expr, args...).
		if t.text == "|" && e.peekN(1).text == ">" {
			if 1 < minPrec {
				return left, nil
			}
			e.next()
			e.next()
			v, err := e.parsePipeTarget(left)
			if err != nil {
				return nil, err
			}
			left = v
			continue
		}
		// Null coalescing: expr ?? fallback evaluates fallback only when
		// expr is nil. (Unlike coalesce(), empty values are kept.)
		if t.text == "?" && e.peekN(1).text == "?" {
			if 1 < minPrec {
				return left, nil
			}
			e.next()
			e.next()
			if !e.inactive() && left != nil {
				if err := e.parseSkipped(2); err != nil {
					return nil, err
				}
				continue
			}
			right, err := e.parseExpr(2)
			if err != nil {
				return nil, err
			}
			if e.inactive() {
				left = nil
			} else {
				left = right
			}
			continue
		}
		if t.text == "?" {
			if 1 < minPrec {
				return left, nil
			}
			cond := !e.inactive() && truthy(left)
			e.next()
			var thenVal any
			if e.inactive() || cond {
				v, err := e.parseExpr(0)
				if err != nil {
					return nil, err
				}
				thenVal = v
			} else if err := e.parseSkipped(0); err != nil {
				return nil, err
			}
			if e.peek().text != ":" {
				return nil, fmt.Errorf("expected ':' in ternary expression")
			}
			e.next()
			var elseVal any
			if e.inactive() || !cond {
				v, err := e.parseExpr(1)
				if err != nil {
					return nil, err
				}
				elseVal = v
			} else if err := e.parseSkipped(1); err != nil {
				return nil, err
			}
			if e.inactive() {
				left = nil
			} else if cond {
				left = thenVal
			} else {
				left = elseVal
			}
			continue
		}
		op := t.text
		if t.kind == tokIdent {
			op = strings.ToLower(op)
		}
		prec, ok := infixPrecedence(op)
		if !ok || prec < minPrec {
			return left, nil
		}
		e.next()
		if !e.inactive() && (op == "and" || op == "&&") && !truthy(left) {
			if err := e.parseSkipped(prec + 1); err != nil {
				return nil, err
			}
			left = false
			continue
		}
		if !e.inactive() && (op == "or" || op == "||") && truthy(left) {
			if err := e.parseSkipped(prec + 1); err != nil {
				return nil, err
			}
			left = true
			continue
		}
		right, err := e.parseExpr(prec + 1)
		if err != nil {
			return nil, err
		}
		if e.inactive() {
			left = nil
			continue
		}
		left, err = evalOp(op, left, right)
		if err != nil {
			return nil, err
		}
	}
}

func (e *exprParser) prefix() (any, error) {
	t := e.next()
	switch t.kind {
	case tokString:
		return t.text, nil
	case tokNumber:
		return parseNumber(t).ToInterface(false), nil
	case tokOperator:
		switch t.text {
		case "!":
			v, err := e.parseExpr(8)
			if err != nil {
				return nil, err
			}
			if e.inactive() {
				return nil, nil
			}
			return !truthy(v), nil
		case "-":
			v, err := e.parseExpr(8)
			if err != nil {
				return nil, err
			}
			if e.inactive() {
				return nil, nil
			}
			f, ok := num(v)
			if !ok {
				return nil, fmt.Errorf("unary - requires numeric value")
			}
			return -f, nil
		}
		return nil, fmt.Errorf("unexpected expression token %q", t.text)
	case tokLParen:
		if e.noLambda == 0 && isLambdaStart(e.toks, e.pos-1) {
			return e.parseLambda(t)
		}
		if e.peek().kind == tokRParen {
			e.next()
			return []any{}, nil
		}
		v, err := e.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if e.peek().kind == tokComma {
			items := []any{v}
			for e.peek().kind == tokComma {
				e.next()
				if e.peek().kind == tokRParen {
					break
				}
				item, err := e.parseExpr(0)
				if err != nil {
					return nil, err
				}
				items = append(items, item)
			}
			if e.peek().kind != tokRParen {
				return nil, fmt.Errorf("expected ')'")
			}
			e.next()
			if e.inactive() {
				return nil, nil
			}
			return items, nil
		}
		if e.peek().kind != tokRParen {
			return nil, fmt.Errorf("expected ')'")
		}
		e.next()
		return v, nil
	case tokLBracket:
		if isComprehensionStart(e.toks, e.pos-1) {
			return e.parseComprehension()
		}
		var out []any
		for e.peek().kind != tokRBracket && e.peek().kind != tokEOF {
			v, err := e.parseExpr(0)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			if e.peek().kind == tokComma {
				e.next()
			}
		}
		if e.peek().kind != tokRBracket {
			return nil, fmt.Errorf("expected ']'")
		}
		e.next()
		return out, nil
	case tokIdent:
		if e.noLambda == 0 && isLambdaStart(e.toks, e.pos-1) {
			return e.parseLambda(t)
		}
		if strings.EqualFold(t.text, "true") && e.peek().kind != tokDot {
			return true, nil
		}
		if strings.EqualFold(t.text, "false") && e.peek().kind != tokDot {
			return false, nil
		}
		if (strings.EqualFold(t.text, "null") || strings.EqualFold(t.text, "nil")) && e.peek().kind != tokDot {
			return nil, nil
		}
		if strings.EqualFold(t.text, "not") && e.peek().kind != tokDot {
			v, err := e.parseExpr(8)
			if err != nil {
				return nil, err
			}
			if e.inactive() {
				return nil, nil
			}
			return !truthy(v), nil
		}
		if t.text == "ANY" && e.peek().kind != tokDot && e.peek().kind != tokLParen {
			return SymbolANY, nil
		}
		if t.text == "NONE" && e.peek().kind != tokDot && e.peek().kind != tokLParen {
			return OptionalValue{Present: false}, nil
		}
		if e.isTimeNow(t) {
			if e.inactive() {
				return nil, nil
			}
			if !e.opts.AllowTime {
				return nil, fmt.Errorf("time.now requires time capability")
			}
			return evalNow(e.opts).Format(time.RFC3339), nil
		}
		if e.isDottedCall() {
			path := e.collectRef(t)
			return e.call(path)
		}
		if e.peek().kind == tokLParen {
			return e.call(t.text)
		}
		if e.inactive() {
			for e.peek().kind == tokDot && e.peekN(1).kind == tokIdent {
				e.next()
				e.next()
			}
			return nil, nil
		}
		return e.lookupRef(t), nil
	default:
		return nil, fmt.Errorf("unexpected expression token %q", t.text)
	}
}

func (e *exprParser) call(name string) (any, error) {
	e.next()
	if name == "coalesce" && !e.inactive() {
		// Short-circuit: arguments after the first present value are parsed
		// for grammar only and never evaluated.
		var result any
		found := false
		for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
			if found {
				if err := e.parseSkipped(0); err != nil {
					return nil, err
				}
			} else {
				v, err := e.parseExpr(0)
				if err != nil {
					return nil, err
				}
				if v != nil && !isEmpty(v) {
					result, found = v, true
				}
			}
			if e.peek().kind == tokComma {
				e.next()
			}
		}
		if e.peek().kind != tokRParen {
			return nil, fmt.Errorf("expected ')' after call arguments")
		}
		e.next()
		return result, nil
	}
	var args []any
	for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
		if e.peek().kind == tokIdent && e.peek().text == "default" &&
			e.peekN(1).kind != tokComma && e.peekN(1).kind != tokRParen &&
			e.peekN(1).kind != tokOperator && e.peekN(1).kind != tokDot {
			// Named default argument: env.string("APP_ENV", default "dev")
			e.next()
		}
		v, err := e.parseExpr(0)
		if err != nil {
			return nil, err
		}
		args = append(args, v)
		if e.peek().kind == tokComma {
			e.next()
		}
	}
	if e.peek().kind != tokRParen {
		return nil, fmt.Errorf("expected ')' after call arguments")
	}
	e.next()
	if e.inactive() {
		if e.checkOnly && e.opts != nil && e.opts.StrictFunctions && !isKnownFunctionName(name, e.opts) {
			return nil, fmt.Errorf("unknown function %q", name)
		}
		return nil, nil
	}
	return evalCall(name, args, e.opts)
}

// maybeRange completes a range operand after IN/NOT IN, so `x in 1..5`
// works without parentheses. right is the already-parsed lower bound.
func (e *exprParser) maybeRange(right any) (any, error) {
	if e.peek().kind != tokDot || e.peekN(1).kind != tokDot {
		return right, nil
	}
	e.next()
	e.next()
	inclusive := true
	if e.peek().text == "<" {
		e.next()
		inclusive = false
	}
	hi, err := e.parseExpr(5)
	if err != nil {
		return nil, err
	}
	if e.inactive() {
		return nil, nil
	}
	return makeRangeValues(right, hi, inclusive)
}

// parsePipeTarget parses `fn(args...)` or bare `fn` after |> and calls it
// with left as the first argument.
func (e *exprParser) parsePipeTarget(left any) (any, error) {
	nameTok := e.next()
	if nameTok.kind != tokIdent {
		return nil, fmt.Errorf("pipe target must be a function name")
	}
	name := nameTok.text
	for e.peek().kind == tokDot && e.peekN(1).kind == tokIdent {
		e.next()
		name += "." + e.next().text
	}
	if e.peek().kind != tokLParen {
		if e.inactive() {
			return nil, nil
		}
		return evalCall(name, []any{left}, e.opts)
	}
	e.next()
	if name == "coalesce" && !e.inactive() {
		result := left
		found := left != nil && !isEmpty(left)
		for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
			if found {
				if err := e.parseSkipped(0); err != nil {
					return nil, err
				}
			} else {
				v, err := e.parseExpr(0)
				if err != nil {
					return nil, err
				}
				if v != nil && !isEmpty(v) {
					result, found = v, true
				}
			}
			if e.peek().kind == tokComma {
				e.next()
			}
		}
		if e.peek().kind != tokRParen {
			return nil, fmt.Errorf("expected ')' after pipe call")
		}
		e.next()
		if !found {
			return nil, nil
		}
		return result, nil
	}
	args := []any{left}
	for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
		v, err := e.parseExpr(0)
		if err != nil {
			return nil, err
		}
		args = append(args, v)
		if e.peek().kind == tokComma {
			e.next()
		}
	}
	if e.peek().kind != tokRParen {
		return nil, fmt.Errorf("expected ')' after pipe call")
	}
	e.next()
	if e.inactive() {
		return nil, nil
	}
	return evalCall(name, args, e.opts)
}

// exprLambda is a first-class lambda value: `x => expr` or `(x, y) => expr`.
// The body is kept as tokens and re-parsed per invocation with the captured
// variables plus the parameters bound. Lambdas are consumed by the
// filter/map/sort_by/find/any/all/count/reduce builtins.
type exprLambda struct {
	params []string
	body   []token // terminated by tokEOF
	vars   map[string]any
	opts   *EvalOptions
	depth  int
}

func (l *exprLambda) call(args []any) (any, error) {
	if len(args) != len(l.params) {
		return nil, fmt.Errorf("lambda expects %d argument(s), got %d", len(l.params), len(args))
	}
	vars := make(map[string]any, len(l.vars)+len(l.params))
	for k, v := range l.vars {
		vars[k] = v
	}
	for i, name := range l.params {
		vars[name] = args[i]
	}
	return (&exprParser{toks: l.body, vars: vars, opts: l.opts, depth: l.depth}).parse()
}

// scanExprExtent returns the index of the first token at or after start that
// ends an expression at bracket depth zero: a comma, a closing bracket, a
// newline, or EOF.
func scanExprExtent(toks []token, start int) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		switch toks[i].kind {
		case tokLParen, tokLBracket, tokLBrace:
			depth++
		case tokRParen, tokRBracket, tokRBrace:
			if depth == 0 {
				return i
			}
			depth--
		case tokComma, tokNewline, tokEOF:
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}

func (e *exprParser) checkTokenSyntax(toks []token) error {
	if len(toks) == 0 {
		return fmt.Errorf("empty expression")
	}
	body := make([]token, 0, len(toks)+1)
	body = append(body, toks...)
	body = append(body, token{kind: tokEOF})
	_, err := (&exprParser{toks: body, opts: e.opts, checkOnly: true, depth: e.depth}).parse()
	return err
}

func (e *exprParser) evalTokens(toks []token, vars map[string]any) (any, error) {
	body := make([]token, 0, len(toks)+1)
	body = append(body, toks...)
	body = append(body, token{kind: tokEOF})
	p := &exprParser{toks: body, vars: vars, opts: e.opts, depth: e.depth + 1, steps: e.steps}
	v, err := p.parse()
	e.steps = p.steps
	return v, err
}

// parseLambda parses a lambda whose first token (parameter or '(') has
// already been consumed by prefix.
func (e *exprParser) parseLambda(first token) (any, error) {
	var params []string
	if first.kind == tokIdent {
		params = []string{first.text}
	} else {
		for e.peek().kind != tokRParen && e.peek().kind != tokEOF {
			param := e.next()
			if param.kind != tokIdent {
				return nil, fmt.Errorf("lambda parameter must be a name")
			}
			params = append(params, param.text)
			if e.peek().kind == tokComma {
				e.next()
			}
		}
		if e.peek().kind != tokRParen {
			return nil, fmt.Errorf("expected ')' after lambda parameters")
		}
		e.next()
	}
	if e.peek().kind != tokEqual || e.peekN(1).text != ">" {
		return nil, fmt.Errorf("expected '=>' in lambda")
	}
	e.next()
	e.next()
	end := scanExprExtent(e.toks, e.pos)
	body := e.toks[e.pos:end]
	e.pos = end
	if err := e.checkTokenSyntax(body); err != nil {
		return nil, err
	}
	full := make([]token, 0, len(body)+1)
	full = append(full, body...)
	full = append(full, token{kind: tokEOF})
	return &exprLambda{params: params, body: full, vars: e.vars, opts: e.opts, depth: e.depth + 1}, nil
}

// parseComprehension parses `[for x in xs if cond => expr]` (the '[' has
// been consumed) and `[for k, v in map => expr]`.
func (e *exprParser) parseComprehension() (any, error) {
	e.next() // for
	var1 := e.next()
	if var1.kind != tokIdent {
		return nil, fmt.Errorf("comprehension variable must be a name")
	}
	var2 := ""
	if e.peek().kind == tokComma {
		e.next()
		second := e.next()
		if second.kind != tokIdent {
			return nil, fmt.Errorf("comprehension variable must be a name")
		}
		var2 = second.text
	}
	if e.peek().kind != tokIdent || e.peek().text != "in" {
		return nil, fmt.Errorf("expected 'in' in comprehension")
	}
	e.next()
	e.noLambda++
	iterable, err := e.parseExpr(0)
	e.noLambda--
	if err != nil {
		return nil, err
	}
	var cond []token
	if e.peek().kind == tokIdent && e.peek().text == "if" {
		e.next()
		arrow := scanForArrow(e.toks, e.pos)
		if arrow < 0 {
			return nil, fmt.Errorf("expected '=>' in comprehension")
		}
		cond = e.toks[e.pos:arrow]
		e.pos = arrow
		if err := e.checkTokenSyntax(cond); err != nil {
			return nil, err
		}
	}
	if e.peek().kind != tokEqual || e.peekN(1).text != ">" {
		return nil, fmt.Errorf("expected '=>' in comprehension")
	}
	e.next()
	e.next()
	end := scanExprExtent(e.toks, e.pos)
	value := e.toks[e.pos:end]
	e.pos = end
	if err := e.checkTokenSyntax(value); err != nil {
		return nil, err
	}
	if e.peek().kind != tokRBracket {
		return nil, fmt.Errorf("expected ']' after comprehension")
	}
	e.next()
	if e.inactive() {
		return nil, nil
	}
	type pair struct{ k, v any }
	var items []pair
	if var2 != "" {
		m, ok := mapValue(iterable)
		if !ok {
			return nil, fmt.Errorf("two-variable comprehension requires a map")
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			items = append(items, pair{k, m[k]})
		}
	} else {
		xs, ok := sliceValues(iterable)
		if !ok {
			return nil, fmt.Errorf("comprehension requires a list")
		}
		for _, x := range xs {
			items = append(items, pair{nil, x})
		}
	}
	if len(items) > maxExprListItems {
		return nil, fmt.Errorf("comprehension input exceeds %d items", maxExprListItems)
	}
	out := []any{}
	for _, item := range items {
		e.steps++
		if e.steps > e.opts.maxSteps() {
			return nil, fmt.Errorf("expression step limit %d exceeded", e.opts.maxSteps())
		}
		vars := make(map[string]any, len(e.vars)+2)
		for k, v := range e.vars {
			vars[k] = v
		}
		if var2 != "" {
			vars[var1.text] = item.k
			vars[var2] = item.v
		} else {
			vars[var1.text] = item.v
		}
		if cond != nil {
			ok, err := e.evalTokens(cond, vars)
			if err != nil {
				return nil, err
			}
			if !truthy(ok) {
				continue
			}
		}
		v, err := e.evalTokens(value, vars)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// scanForArrow finds the depth-zero `=>` at or after start, or -1.
func scanForArrow(toks []token, start int) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		switch toks[i].kind {
		case tokLParen, tokLBracket, tokLBrace:
			depth++
		case tokRParen, tokRBracket, tokRBrace:
			if depth == 0 {
				return -1
			}
			depth--
		case tokEqual:
			if depth == 0 && i+1 < len(toks) && toks[i+1].text == ">" {
				return i
			}
		case tokEOF, tokNewline:
			return -1
		}
	}
	return -1
}

func infixPrecedence(op string) (int, bool) {
	op = strings.ToLower(strings.TrimSpace(op))
	op = strings.ReplaceAll(op, " ", "_")
	switch op {
	case "or", "||":
		return 2, true
	case "and", "&&":
		return 3, true
	case "==", "!=", ">", ">=", "<", "<=",
		"is", "is_not",
		"in", "not_in",
		"like", "not_like", "ilike", "not_ilike",
		"matches", "not_matches",
		"contains", "not_contains", "has", "not_has", "has_any", "not_has_any", "has_all", "not_has_all",
		"starts_with", "startswith", "not_starts_with", "not_startswith",
		"ends_with", "endswith", "not_ends_with", "not_endswith",
		"equals", "not_equals",
		"greater_than", "less_than", "greater_or_equal", "less_or_equal":
		return 4, true
	case "+", "-":
		return 5, true
	case "*", "/", "%":
		return 6, true
	default:
		return 0, false
	}
}

var builtinCallNames = map[string]bool{
	"SOME": true, "ALL": true, "ANY": true, "EXISTS": true,
	"lower": true, "upper": true, "trim": true, "title": true,
	"starts_with": true, "startswith": true, "ends_with": true, "endswith": true,
	"trim_prefix": true, "trim_suffix": true,
	"repeat": true, "pad_left": true, "pad_right": true, "substr": true, "substring": true,
	"len": true, "length": true, "replace": true, "split": true, "join": true,
	"contains": true, "index_of": true, "last_index_of": true, "exists": true, "empty": true,
	"not_empty": true, "first": true, "last": true, "at": true, "slice": true,
	"append": true, "push": true, "prepend": true, "reverse": true, "sort": true,
	"unique": true, "compact": true, "flatten": true, "union": true, "intersect": true,
	"intersection": true, "difference": true, "without": true, "range": true,
	"keys": true, "values": true, "get": true, "has_key": true, "has_path": true,
	"entries": true, "merge": true, "pick": true, "omit": true,
	"str": true, "string": true, "to_string": true, "int": true, "to_int": true,
	"float": true, "to_float": true, "bool": true, "to_bool": true,
	"abs": true, "floor": true, "ceil": true, "round": true, "sqrt": true, "pow": true,
	"log": true, "ln": true, "log10": true, "exp": true, "sin": true, "cos": true,
	"tan": true, "asin": true, "acos": true, "atan": true, "sign": true,
	"min": true, "max": true, "sum": true, "avg": true, "product": true, "median": true,
	"clamp": true, "regex": true, "regex_match": true, "regex_replace": true,
	"cidr": true, "ip": true, "time": true, "date": true, "datetime": true,
	"timestamp": true, "current_timestamp": true, "today": true, "current_date": true,
	"current_time": true, "unix_timestamp": true, "unix_millis": true, "duration": true,
	"now": true, "uuid": true, "uuid_v4": true, "random_uuid": true,
	"unique_id": true, "uid": true, "json": true, "concat": true, "coalesce": true,
	"base64": true, "sha256": true,
	"like": true, "ilike": true, "between": true, "not_between": true,
	"in": true, "not_in": true,
	"filter": true, "map": true, "sort_by": true, "find": true,
	"any": true, "all": true, "count": true, "reduce": true,
	"env": true, "env.string": true, "env.required": true, "env.int": true,
	"env.bool": true, "env.float": true, "env.duration": true, "env.bytes": true, "env.list": true,
	"context": true, "context.string": true, "context.required": true, "context.int": true,
	"context.bool": true, "context.float": true, "context.duration": true, "context.bytes": true, "context.list": true,
	"session": true, "session.string": true, "session.required": true, "session.int": true,
	"session.bool": true, "session.float": true, "session.duration": true, "session.bytes": true, "session.list": true,
}

// isKnownFunctionName reports whether name is callable without error: either
// registered in opts.Functions or one of evalCall's builtins. It performs no
// side effects, so it is safe to use during a syntax-only check.
func isKnownFunctionName(name string, opts *EvalOptions) bool {
	if opts != nil && opts.Functions != nil && opts.Functions[name] != nil {
		return true
	}
	return builtinCallNames[name]
}

func evalCall(name string, args []any, opts *EvalOptions) (any, error) {
	if opts == nil {
		opts = defaultEvalOptions()
	}
	// env()/context()/session() inside an expression (env("X") + "/path")
	// resolve exactly like the bare-assignment call Compile handles,
	// capability check included, instead of falling through to the
	// unknown-function $call marker.
	switch name {
	case "env", "env.string", "env.required", "env.int", "env.bool", "env.float", "env.duration", "env.bytes", "env.list":
		return evalEnvCall(name, args, opts)
	case "context", "context.string", "context.required", "context.int", "context.bool", "context.float", "context.duration", "context.bytes", "context.list":
		return evalScopeCall("context", name, args, opts.Context)
	case "session", "session.string", "session.required", "session.int", "session.bool", "session.float", "session.duration", "session.bytes", "session.list":
		return evalScopeCall("session", name, args, opts.Session)
	}
	if opts.Functions != nil {
		if fn := opts.Functions[name]; fn != nil {
			// The VM passes a slice of its operand stack, which it
			// overwrites with the call result; a host function that
			// retains args must not observe that mutation (it made
			// the retained slice cyclic). Builtins below never
			// retain args, so they keep the zero-copy path.
			copied := make([]any, len(args))
			copy(copied, args)
			return fn(copied, opts)
		}
	}
	switch name {
	case "SOME":
		if len(args) != 1 {
			return nil, fmt.Errorf("SOME requires 1 argument")
		}
		return OptionalValue{Present: true, Value: args[0]}, nil
	case "ALL":
		if len(args) != 1 {
			return nil, fmt.Errorf("ALL requires 1 argument")
		}
		return AllPattern{Pattern: fmt.Sprint(args[0])}, nil
	case "ANY", "EXISTS":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		return AnyPattern{Pattern: fmt.Sprint(args[0])}, nil
	case "lower":
		if len(args) != 1 {
			return nil, fmt.Errorf("lower requires 1 argument")
		}
		return strings.ToLower(fmt.Sprint(args[0])), nil
	case "upper":
		if len(args) != 1 {
			return nil, fmt.Errorf("upper requires 1 argument")
		}
		return strings.ToUpper(fmt.Sprint(args[0])), nil
	case "trim":
		if len(args) != 1 {
			return nil, fmt.Errorf("trim requires 1 argument")
		}
		return strings.TrimSpace(fmt.Sprint(args[0])), nil
	case "title":
		if len(args) != 1 {
			return nil, fmt.Errorf("title requires 1 argument")
		}
		return strings.Title(fmt.Sprint(args[0])), nil
	case "starts_with", "startswith":
		if len(args) != 2 {
			return nil, fmt.Errorf("starts_with requires 2 arguments")
		}
		return strings.HasPrefix(fmt.Sprint(args[0]), fmt.Sprint(args[1])), nil
	case "ends_with", "endswith":
		if len(args) != 2 {
			return nil, fmt.Errorf("ends_with requires 2 arguments")
		}
		return strings.HasSuffix(fmt.Sprint(args[0]), fmt.Sprint(args[1])), nil
	case "like":
		if len(args) != 2 {
			return nil, fmt.Errorf("like requires 2 arguments")
		}
		return evalLike(args[0], args[1], false)
	case "ilike":
		if len(args) != 2 {
			return nil, fmt.Errorf("ilike requires 2 arguments")
		}
		return evalLike(args[0], args[1], true)
	case "between":
		if len(args) != 3 {
			return nil, fmt.Errorf("between requires 3 arguments")
		}
		cl, okl := compare(args[0], args[1])
		ch, okh := compare(args[0], args[2])
		return okl && okh && cl >= 0 && ch <= 0, nil
	case "not_between":
		if len(args) != 3 {
			return nil, fmt.Errorf("not_between requires 3 arguments")
		}
		cl, okl := compare(args[0], args[1])
		ch, okh := compare(args[0], args[2])
		return !(okl && okh && cl >= 0 && ch <= 0), nil
	case "in":
		if len(args) != 2 {
			return nil, fmt.Errorf("in requires 2 arguments")
		}
		return evalOp("in", args[0], args[1])
	case "not_in":
		if len(args) != 2 {
			return nil, fmt.Errorf("not_in requires 2 arguments")
		}
		return evalOp("not_in", args[0], args[1])
	case "trim_prefix":
		if len(args) != 2 {
			return nil, fmt.Errorf("trim_prefix requires 2 arguments")
		}
		return strings.TrimPrefix(fmt.Sprint(args[0]), fmt.Sprint(args[1])), nil
	case "trim_suffix":
		if len(args) != 2 {
			return nil, fmt.Errorf("trim_suffix requires 2 arguments")
		}
		return strings.TrimSuffix(fmt.Sprint(args[0]), fmt.Sprint(args[1])), nil
	case "repeat":
		if len(args) != 2 {
			return nil, fmt.Errorf("repeat requires 2 arguments")
		}
		count, ok := intScalarValue(args[1])
		if !ok {
			return nil, fmt.Errorf("repeat count must be an integer")
		}
		if count < 0 {
			return nil, fmt.Errorf("repeat count must be non-negative")
		}
		text := fmt.Sprint(args[0])
		if len(text) > 0 && count > maxExprStringBytes/len(text) {
			return nil, fmt.Errorf("repeat output exceeds %d bytes", maxExprStringBytes)
		}
		return strings.Repeat(text, count), nil
	case "pad_left", "pad_right":
		if len(args) != 2 && len(args) != 3 {
			return nil, fmt.Errorf("%s requires 2 or 3 arguments", name)
		}
		width, ok := intScalarValue(args[1])
		if !ok {
			return nil, fmt.Errorf("%s width must be an integer", name)
		}
		if width > maxExprStringBytes {
			return nil, fmt.Errorf("%s width exceeds %d", name, maxExprStringBytes)
		}
		pad := " "
		if len(args) == 3 {
			pad = fmt.Sprint(args[2])
		}
		return padString(fmt.Sprint(args[0]), width, pad, name == "pad_left"), nil
	case "substr", "substring":
		if len(args) != 2 && len(args) != 3 {
			return nil, fmt.Errorf("%s requires 2 or 3 arguments", name)
		}
		start, ok := intScalarValue(args[1])
		if !ok {
			return nil, fmt.Errorf("%s start must be an integer", name)
		}
		length := -1
		if len(args) == 3 {
			var lengthOK bool
			length, lengthOK = intScalarValue(args[2])
			if !lengthOK {
				return nil, fmt.Errorf("%s length must be an integer", name)
			}
		}
		return substringRunes(fmt.Sprint(args[0]), start, length), nil
	case "len", "length":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		return length(args[0]), nil
	case "replace":
		if len(args) != 3 {
			return nil, fmt.Errorf("replace requires 3 arguments")
		}
		return strings.ReplaceAll(fmt.Sprint(args[0]), fmt.Sprint(args[1]), fmt.Sprint(args[2])), nil
	case "split":
		if len(args) != 2 {
			return nil, fmt.Errorf("split requires 2 arguments")
		}
		parts := strings.Split(fmt.Sprint(args[0]), fmt.Sprint(args[1]))
		out := make([]any, 0, len(parts))
		for _, part := range parts {
			out = append(out, part)
		}
		return out, nil
	case "join":
		if len(args) != 2 {
			return nil, fmt.Errorf("join requires 2 arguments")
		}
		var parts []string
		switch xs := args[0].(type) {
		case []any:
			for _, x := range xs {
				parts = append(parts, fmt.Sprint(x))
			}
		case []string:
			parts = xs
		default:
			rv := reflect.ValueOf(args[0])
			if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
				return nil, fmt.Errorf("join requires a list")
			}
			for i := 0; i < rv.Len(); i++ {
				parts = append(parts, fmt.Sprint(rv.Index(i).Interface()))
			}
		}
		return strings.Join(parts, fmt.Sprint(args[1])), nil
	case "contains":
		if len(args) != 2 {
			return nil, fmt.Errorf("contains requires 2 arguments")
		}
		return contains(args[0], args[1]), nil
	case "index_of":
		if len(args) != 2 {
			return nil, fmt.Errorf("index_of requires 2 arguments")
		}
		return indexOf(args[0], args[1]), nil
	case "last_index_of":
		if len(args) != 2 {
			return nil, fmt.Errorf("last_index_of requires 2 arguments")
		}
		return lastIndexOf(args[0], args[1]), nil
	case "exists":
		if len(args) != 1 {
			return nil, fmt.Errorf("exists requires 1 argument")
		}
		return args[0] != nil, nil
	case "empty":
		if len(args) != 1 {
			return nil, fmt.Errorf("empty requires 1 argument")
		}
		return isEmpty(args[0]), nil
	case "not_empty":
		if len(args) != 1 {
			return nil, fmt.Errorf("not_empty requires 1 argument")
		}
		return !isEmpty(args[0]), nil
	case "first":
		if len(args) != 1 {
			return nil, fmt.Errorf("first requires 1 argument")
		}
		return indexValue(args[0], 0), nil
	case "last":
		if len(args) != 1 {
			return nil, fmt.Errorf("last requires 1 argument")
		}
		return indexValue(args[0], -1), nil
	case "at":
		if len(args) != 2 {
			return nil, fmt.Errorf("at requires 2 arguments")
		}
		i, ok := intScalarValue(args[1])
		if !ok {
			return nil, fmt.Errorf("at index must be an integer")
		}
		return indexValue(args[0], i), nil
	case "slice":
		if len(args) != 2 && len(args) != 3 {
			return nil, fmt.Errorf("slice requires 2 or 3 arguments")
		}
		start, ok := intScalarValue(args[1])
		if !ok {
			return nil, fmt.Errorf("slice start must be an integer")
		}
		end := int(^uint(0) >> 1)
		if len(args) == 3 {
			var endOK bool
			end, endOK = intScalarValue(args[2])
			if !endOK {
				return nil, fmt.Errorf("slice end must be an integer")
			}
		}
		return sliceValue(args[0], start, end), nil
	case "append", "push":
		if len(args) < 2 {
			return nil, fmt.Errorf("%s requires at least 2 arguments", name)
		}
		xs, ok := sliceValues(args[0])
		if !ok {
			return nil, fmt.Errorf("%s requires a list", name)
		}
		out := append([]any(nil), xs...)
		return append(out, args[1:]...), nil
	case "prepend":
		if len(args) < 2 {
			return nil, fmt.Errorf("prepend requires at least 2 arguments")
		}
		xs, ok := sliceValues(args[0])
		if !ok {
			return nil, fmt.Errorf("prepend requires a list")
		}
		out := append([]any(nil), args[1:]...)
		return append(out, xs...), nil
	case "reverse":
		if len(args) != 1 {
			return nil, fmt.Errorf("reverse requires 1 argument")
		}
		xs, ok := sliceValues(args[0])
		if !ok {
			return nil, fmt.Errorf("reverse requires a list")
		}
		out := append([]any(nil), xs...)
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		return out, nil
	case "sort":
		if len(args) != 1 {
			return nil, fmt.Errorf("sort requires 1 argument")
		}
		return sortValues(args[0])
	case "unique":
		if len(args) != 1 {
			return nil, fmt.Errorf("unique requires 1 argument")
		}
		xs, ok := sliceValues(args[0])
		if !ok {
			return nil, fmt.Errorf("unique requires a list")
		}
		seen := make(map[string]struct{}, len(xs))
		out := make([]any, 0, len(xs))
		for _, x := range xs {
			key := typeAndString(x)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, x)
		}
		return out, nil
	case "compact":
		if len(args) != 1 {
			return nil, fmt.Errorf("compact requires 1 argument")
		}
		xs, ok := sliceValues(args[0])
		if !ok {
			return nil, fmt.Errorf("compact requires a list")
		}
		out := make([]any, 0, len(xs))
		for _, x := range xs {
			if x != nil && !isEmpty(x) {
				out = append(out, x)
			}
		}
		return out, nil
	case "flatten":
		if len(args) != 1 {
			return nil, fmt.Errorf("flatten requires 1 argument")
		}
		xs, ok := sliceValues(args[0])
		if !ok {
			return nil, fmt.Errorf("flatten requires a list")
		}
		out := make([]any, 0, len(xs))
		for _, x := range xs {
			if inner, ok := sliceValues(x); ok {
				out = append(out, inner...)
			} else {
				out = append(out, x)
			}
		}
		return out, nil
	case "union", "intersect", "intersection", "difference":
		if len(args) < 2 {
			return nil, fmt.Errorf("%s requires at least 2 arguments", name)
		}
		return listSetOp(name, args)
	case "without":
		if len(args) < 2 {
			return nil, fmt.Errorf("without requires a list and at least one value")
		}
		return listWithout(args[0], args[1:])
	case "range":
		if len(args) < 1 || len(args) > 3 {
			return nil, fmt.Errorf("range requires 1 to 3 arguments")
		}
		start := 0
		end, ok := intScalarValue(args[0])
		if !ok {
			return nil, fmt.Errorf("range end must be an integer")
		}
		step := 1
		if len(args) >= 2 {
			start = end
			end, ok = intScalarValue(args[1])
			if !ok {
				return nil, fmt.Errorf("range end must be an integer")
			}
		}
		if len(args) == 3 {
			step, ok = intScalarValue(args[2])
			if !ok {
				return nil, fmt.Errorf("range step must be an integer")
			}
		}
		return rangeValues(start, end, step)
	case "keys":
		if len(args) != 1 {
			return nil, fmt.Errorf("keys requires 1 argument")
		}
		return mapKeys(args[0]), nil
	case "values":
		if len(args) != 1 {
			return nil, fmt.Errorf("values requires 1 argument")
		}
		return mapValues(args[0]), nil
	case "get":
		if len(args) != 2 && len(args) != 3 {
			return nil, fmt.Errorf("get requires 2 or 3 arguments")
		}
		v := getValue(args[0], fmt.Sprint(args[1]))
		if v == nil && len(args) == 3 {
			return args[2], nil
		}
		return v, nil
	case "has_key", "has_path":
		if len(args) != 2 {
			return nil, fmt.Errorf("%s requires 2 arguments", name)
		}
		_, ok := getValuePresence(args[0], fmt.Sprint(args[1]))
		return ok, nil
	case "entries":
		if len(args) != 1 {
			return nil, fmt.Errorf("entries requires 1 argument")
		}
		return mapEntries(args[0]), nil
	case "merge":
		if len(args) == 0 {
			return map[string]any{}, nil
		}
		out := map[string]any{}
		for _, arg := range args {
			m, ok := mapValue(arg)
			if !ok {
				return nil, fmt.Errorf("merge requires objects")
			}
			for k, v := range m {
				out[k] = v
			}
		}
		return out, nil
	case "pick", "omit":
		if len(args) < 2 {
			return nil, fmt.Errorf("%s requires an object and at least one key", name)
		}
		m, ok := mapValue(args[0])
		if !ok {
			return nil, fmt.Errorf("%s requires an object", name)
		}
		keys := map[string]bool{}
		for _, arg := range args[1:] {
			if xs, ok := sliceValues(arg); ok {
				for _, x := range xs {
					keys[fmt.Sprint(x)] = true
				}
			} else {
				keys[fmt.Sprint(arg)] = true
			}
		}
		out := map[string]any{}
		for k, v := range m {
			keep := keys[k]
			if name == "omit" {
				keep = !keep
			}
			if keep {
				out[k] = v
			}
		}
		return out, nil
	case "str", "string", "to_string":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		return fmt.Sprint(args[0]), nil
	case "int", "to_int":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		return toInt(args[0])
	case "float", "to_float":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		return toFloat(args[0])
	case "bool", "to_bool":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		return toBool(args[0])
	case "abs":
		if len(args) != 1 {
			return nil, fmt.Errorf("abs requires 1 argument")
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("abs requires a numeric value")
		}
		return math.Abs(f), nil
	case "floor":
		if len(args) != 1 {
			return nil, fmt.Errorf("floor requires 1 argument")
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("floor requires a numeric value")
		}
		return math.Floor(f), nil
	case "ceil":
		if len(args) != 1 {
			return nil, fmt.Errorf("ceil requires 1 argument")
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("ceil requires a numeric value")
		}
		return math.Ceil(f), nil
	case "round":
		if len(args) != 1 {
			return nil, fmt.Errorf("round requires 1 argument")
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("round requires a numeric value")
		}
		return math.Round(f), nil
	case "sqrt":
		if len(args) != 1 {
			return nil, fmt.Errorf("sqrt requires 1 argument")
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("sqrt requires a numeric value")
		}
		return math.Sqrt(f), nil
	case "pow":
		if len(args) != 2 {
			return nil, fmt.Errorf("pow requires 2 arguments")
		}
		a, aok := num(args[0])
		b, bok := num(args[1])
		if !aok || !bok {
			return nil, fmt.Errorf("pow requires numeric values")
		}
		return math.Pow(a, b), nil
	case "log", "ln", "log10", "exp", "sin", "cos", "tan", "asin", "acos", "atan":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 1 argument", name)
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("%s requires a numeric value", name)
		}
		switch name {
		case "log", "ln":
			return math.Log(f), nil
		case "log10":
			return math.Log10(f), nil
		case "exp":
			return math.Exp(f), nil
		case "sin":
			return math.Sin(f), nil
		case "cos":
			return math.Cos(f), nil
		case "tan":
			return math.Tan(f), nil
		case "asin":
			return math.Asin(f), nil
		case "acos":
			return math.Acos(f), nil
		default:
			return math.Atan(f), nil
		}
	case "sign":
		if len(args) != 1 {
			return nil, fmt.Errorf("sign requires 1 argument")
		}
		f, ok := num(args[0])
		if !ok {
			return nil, fmt.Errorf("sign requires a numeric value")
		}
		switch {
		case f < 0:
			return float64(-1), nil
		case f > 0:
			return float64(1), nil
		default:
			return float64(0), nil
		}
	case "min", "max":
		if len(args) == 0 {
			return nil, fmt.Errorf("%s requires at least 1 argument", name)
		}
		values := numericArgs(args)
		if len(args) == 1 {
			if xs, ok := sliceValues(args[0]); ok {
				values = numericArgs(xs)
			}
		}
		if len(values) == 0 {
			return nil, fmt.Errorf("%s requires numeric values", name)
		}
		best := values[0]
		for _, v := range values[1:] {
			if name == "min" && v < best || name == "max" && v > best {
				best = v
			}
		}
		return best, nil
	case "sum", "avg", "product", "median":
		if len(args) == 0 {
			return nil, fmt.Errorf("%s requires at least 1 argument", name)
		}
		values := numericArgs(args)
		if len(args) == 1 {
			if xs, ok := sliceValues(args[0]); ok {
				values = numericArgs(xs)
			}
		}
		if len(values) == 0 {
			return nil, fmt.Errorf("%s requires numeric values", name)
		}
		if name == "product" {
			total := float64(1)
			for _, v := range values {
				total *= v
			}
			return total, nil
		}
		if name == "median" {
			return median(values), nil
		}
		var total float64
		for _, v := range values {
			total += v
		}
		if name == "avg" {
			return total / float64(len(values)), nil
		}
		return total, nil
	case "clamp":
		if len(args) != 3 {
			return nil, fmt.Errorf("clamp requires 3 arguments")
		}
		v, vok := num(args[0])
		lo, look := num(args[1])
		hi, hiok := num(args[2])
		if !vok || !look || !hiok {
			return nil, fmt.Errorf("clamp requires numeric values")
		}
		if v < lo {
			return lo, nil
		}
		if v > hi {
			return hi, nil
		}
		return v, nil
	case "regex":
		if len(args) != 1 {
			return nil, fmt.Errorf("regex requires 1 argument")
		}
		return compileRegexCached(fmt.Sprint(args[0]))
	case "regex_match":
		if len(args) != 2 {
			return nil, fmt.Errorf("regex_match requires 2 arguments")
		}
		re, err := compileRegexCached(fmt.Sprint(args[1]))
		if err != nil {
			return nil, err
		}
		return re.MatchString(fmt.Sprint(args[0])), nil
	case "regex_replace":
		if len(args) != 3 {
			return nil, fmt.Errorf("regex_replace requires 3 arguments")
		}
		re, err := compileRegexCached(fmt.Sprint(args[1]))
		if err != nil {
			return nil, err
		}
		return re.ReplaceAllString(fmt.Sprint(args[0]), fmt.Sprint(args[2])), nil
	case "cidr":
		if len(args) != 1 {
			return nil, fmt.Errorf("cidr requires 1 argument")
		}
		_, ipnet, err := net.ParseCIDR(fmt.Sprint(args[0]))
		return ipnet, err
	case "ip":
		if len(args) != 1 {
			return nil, fmt.Errorf("ip requires 1 argument")
		}
		return net.ParseIP(fmt.Sprint(args[0])), nil
	case "time":
		if len(args) == 0 {
			if !opts.AllowTime {
				return nil, fmt.Errorf("time requires time capability")
			}
			return evalNow(opts).Format("15:04:05"), nil
		}
		if len(args) != 1 {
			return nil, fmt.Errorf("time requires 0 or 1 arguments")
		}
		return fmt.Sprint(args[0]), nil
	case "date":
		if len(args) == 0 {
			if !opts.AllowTime {
				return nil, fmt.Errorf("date requires time capability")
			}
			return evalNow(opts).Format("2006-01-02"), nil
		}
		if len(args) != 1 {
			return nil, fmt.Errorf("date requires 0 or 1 arguments")
		}
		return fmt.Sprint(args[0]), nil
	case "datetime", "timestamp", "current_timestamp":
		if len(args) == 0 {
			if !opts.AllowTime {
				return nil, fmt.Errorf("%s requires time capability", name)
			}
			return evalNow(opts).Format(time.RFC3339), nil
		}
		if len(args) != 1 {
			return nil, fmt.Errorf("%s requires 0 or 1 arguments", name)
		}
		return fmt.Sprint(args[0]), nil
	case "today", "current_date":
		if len(args) != 0 {
			return nil, fmt.Errorf("%s requires 0 arguments", name)
		}
		if !opts.AllowTime {
			return nil, fmt.Errorf("%s requires time capability", name)
		}
		return evalNow(opts).Format("2006-01-02"), nil
	case "current_time":
		if len(args) != 0 {
			return nil, fmt.Errorf("current_time requires 0 arguments")
		}
		if !opts.AllowTime {
			return nil, fmt.Errorf("current_time requires time capability")
		}
		return evalNow(opts).Format("15:04:05"), nil
	case "unix_timestamp":
		if len(args) != 0 {
			return nil, fmt.Errorf("unix_timestamp requires 0 arguments")
		}
		if !opts.AllowTime {
			return nil, fmt.Errorf("unix_timestamp requires time capability")
		}
		return evalNow(opts).Unix(), nil
	case "unix_millis":
		if len(args) != 0 {
			return nil, fmt.Errorf("unix_millis requires 0 arguments")
		}
		if !opts.AllowTime {
			return nil, fmt.Errorf("unix_millis requires time capability")
		}
		return evalNow(opts).UnixMilli(), nil
	case "duration":
		if len(args) != 1 {
			return nil, fmt.Errorf("duration requires 1 argument")
		}
		return time.ParseDuration(fmt.Sprint(args[0]))
	case "now":
		if len(args) != 0 {
			return nil, fmt.Errorf("now requires 0 arguments")
		}
		if !opts.AllowTime {
			return nil, fmt.Errorf("now requires time capability")
		}
		return evalNow(opts).Format(time.RFC3339), nil
	case "uuid", "uuid_v4", "random_uuid":
		if len(args) != 0 {
			return nil, fmt.Errorf("%s requires 0 arguments", name)
		}
		if !randomAllowed(opts) {
			return nil, fmt.Errorf("%s requires random capability", name)
		}
		return randomUUID()
	case "unique_id", "uid":
		if !randomAllowed(opts) {
			return nil, fmt.Errorf("%s requires random capability", name)
		}
		prefix := "id"
		if len(args) > 0 && fmt.Sprint(args[0]) != "" {
			prefix = fmt.Sprint(args[0])
		}
		id, err := randomHex(12)
		if err != nil {
			return nil, err
		}
		return prefix + "_" + id, nil
	case "json":
		if len(args) != 1 {
			return nil, fmt.Errorf("json requires 1 argument")
		}
		b, err := json.Marshal(args[0])
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case "concat":
		var b strings.Builder
		for _, a := range args {
			fmt.Fprint(&b, a)
		}
		return b.String(), nil
	case "coalesce":
		for _, a := range args {
			if a != nil && !isEmpty(a) {
				return a, nil
			}
		}
		return nil, nil
	case "base64":
		if len(args) != 1 {
			return nil, fmt.Errorf("base64 requires 1 argument")
		}
		if !opts.AllowEncoding {
			return nil, fmt.Errorf("base64 requires encoding capability")
		}
		return base64.StdEncoding.EncodeToString([]byte(fmt.Sprint(args[0]))), nil
	case "sha256":
		if len(args) != 1 {
			return nil, fmt.Errorf("sha256 requires 1 argument")
		}
		if !opts.AllowHash {
			return nil, fmt.Errorf("sha256 requires hash capability")
		}
		sum := sha256.Sum256([]byte(fmt.Sprint(args[0])))
		return hex.EncodeToString(sum[:]), nil
	case "filter", "map", "find", "any", "all", "count", "sort_by", "reduce":
		return evalLambdaBuiltin(name, args)
	default:
		if opts.StrictFunctions {
			return nil, fmt.Errorf("unknown function %q", name)
		}
		if len(args) == 1 {
			return args[0], nil
		}
		// Copy: args may alias the VM operand stack, whose first slot
		// is overwritten with this very map, making it self-referential
		// (any later fmt/JSON walk then recurses until stack overflow).
		copied := make([]any, len(args))
		copy(copied, args)
		return map[string]any{"$call": name, "args": copied}, nil
	}
}

// evalEnvCall mirrors compiler.envCall for env() used inside an expression.
func evalEnvCall(name string, args []any, opts *EvalOptions) (any, error) {
	if !opts.AllowEnv {
		return nil, fmt.Errorf("env function requires AllowEnv capability")
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("env call requires a key")
	}
	key, _ := args[0].(string)
	lookupEnv := opts.Env
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	val, ok := lookupEnv(key)
	if !ok {
		if name == "env.required" {
			return nil, fmt.Errorf("required env %q is not set", key)
		}
		if len(args) > 1 {
			return args[1], nil
		}
		return "", nil
	}
	switch name {
	case "env.int":
		if i, err := convert.ToInt64(val); err == nil {
			return i, nil
		}
		return int64(0), nil
	case "env.bool":
		if b, err := convert.ToBool(val); err == nil {
			return b, nil
		}
		return false, nil
	case "env.float":
		if f, err := convert.ToFloat64(val); err == nil {
			return f, nil
		}
		return float64(0), nil
	case "env.list":
		sep := ","
		if len(args) > 1 {
			if s, ok := args[1].(string); ok {
				sep = s
			}
		}
		return strings.Split(val, sep), nil
	case "env.duration":
		return map[string]any{"$duration": val}, nil
	case "env.bytes":
		return map[string]any{"$bytes": val}, nil
	default:
		return val, nil
	}
}

// evalScopeCall mirrors compiler.scopeCall for context()/session() used
// inside an expression.
func evalScopeCall(scopeName, name string, args []any, scope map[string]any) (any, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("%s call requires a key", scopeName)
	}
	key, _ := args[0].(string)
	val := lookup(scope, key)
	if val == nil {
		if name == scopeName+".required" {
			return nil, fmt.Errorf("required %s %q is not set", scopeName, key)
		}
		if len(args) > 1 {
			return args[1], nil
		}
		return nil, nil
	}
	switch name {
	case scopeName + ".int":
		if i, ok := numericInt(val); ok {
			return i, nil
		}
		return int64(0), nil
	case scopeName + ".bool":
		if b, ok := val.(bool); ok {
			return b, nil
		}
		s := strings.ToLower(sprintValue(val))
		return s == "true" || s == "1" || s == "yes", nil
	case scopeName + ".float":
		if f, ok := numericFloat(val); ok {
			return f, nil
		}
		return float64(0), nil
	case scopeName + ".list":
		switch xs := val.(type) {
		case []any:
			return xs, nil
		case []string:
			out := make([]any, 0, len(xs))
			for _, item := range xs {
				out = append(out, item)
			}
			return out, nil
		}
		sep := ","
		if len(args) > 1 {
			if s, ok := args[1].(string); ok {
				sep = s
			}
		}
		return strings.Split(sprintValue(val), sep), nil
	case scopeName + ".duration":
		return map[string]any{"$duration": sprintValue(val)}, nil
	case scopeName + ".bytes":
		return map[string]any{"$bytes": sprintValue(val)}, nil
	default:
		return val, nil
	}
}

// evalLambdaBuiltin implements filter/map/sort_by/find/any/all/count/reduce
// over a list and an exprLambda. Iteration is capped like comprehensions.
func evalLambdaBuiltin(name string, args []any) (any, error) {
	if name == "reduce" {
		if len(args) != 2 && len(args) != 3 {
			return nil, fmt.Errorf("reduce requires a list, a lambda and an optional initial value")
		}
	} else if name == "sort_by" {
		if len(args) != 2 && len(args) != 3 {
			return nil, fmt.Errorf("sort_by requires a list, a lambda and an optional descending flag")
		}
	} else if len(args) != 2 {
		return nil, fmt.Errorf("%s requires a list and a lambda", name)
	}
	xs, ok := sliceValues(args[0])
	if !ok {
		return nil, fmt.Errorf("%s requires a list", name)
	}
	if len(xs) > maxExprListItems {
		return nil, fmt.Errorf("%s input exceeds %d items", name, maxExprListItems)
	}
	lambda, ok := args[1].(*exprLambda)
	if !ok {
		return nil, fmt.Errorf("%s requires a lambda argument, e.g. %s(xs, x => x > 0)", name, name)
	}
	switch name {
	case "filter":
		out := []any{}
		for _, x := range xs {
			keep, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			if truthy(keep) {
				out = append(out, x)
			}
		}
		return out, nil
	case "map":
		out := make([]any, 0, len(xs))
		for _, x := range xs {
			v, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case "find":
		for _, x := range xs {
			match, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			if truthy(match) {
				return x, nil
			}
		}
		return nil, nil
	case "any":
		for _, x := range xs {
			match, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			if truthy(match) {
				return true, nil
			}
		}
		return false, nil
	case "all":
		for _, x := range xs {
			match, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			if !truthy(match) {
				return false, nil
			}
		}
		return true, nil
	case "count":
		n := 0
		for _, x := range xs {
			match, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			if truthy(match) {
				n++
			}
		}
		return n, nil
	case "sort_by":
		descending := false
		if len(args) == 3 {
			switch v := args[2].(type) {
			case bool:
				descending = v
			case string:
				descending = v == "desc" || v == "descending"
			default:
				return nil, fmt.Errorf("sort_by descending flag must be a bool or %q", "desc")
			}
		}
		type keyed struct {
			key any
			val any
		}
		items := make([]keyed, 0, len(xs))
		for _, x := range xs {
			key, err := lambda.call([]any{x})
			if err != nil {
				return nil, err
			}
			items = append(items, keyed{key, x})
		}
		sort.SliceStable(items, func(i, j int) bool {
			c, ok := compare(items[i].key, items[j].key)
			if !ok {
				c = strings.Compare(fmt.Sprint(items[i].key), fmt.Sprint(items[j].key))
			}
			if descending {
				return c > 0
			}
			return c < 0
		})
		out := make([]any, 0, len(items))
		for _, item := range items {
			out = append(out, item.val)
		}
		return out, nil
	case "reduce":
		var acc any
		start := 0
		if len(args) == 3 {
			acc = args[2]
		} else {
			if len(xs) == 0 {
				return nil, fmt.Errorf("reduce of empty list requires an initial value")
			}
			acc = xs[0]
			start = 1
		}
		for _, x := range xs[start:] {
			v, err := lambda.call([]any{acc, x})
			if err != nil {
				return nil, err
			}
			acc = v
		}
		return acc, nil
	}
	return nil, fmt.Errorf("unknown function %q", name)
}

func isCompositeValue(v any) bool {
	if v == nil {
		return false
	}
	switch reflect.TypeOf(v).Kind() {
	case reflect.Map, reflect.Slice, reflect.Array:
		return true
	}
	return false
}

func evalOp(op string, a, b any) (any, error) {
	op = strings.ToLower(strings.TrimSpace(op))
	op = strings.ReplaceAll(op, " ", "_")
	switch op {
	case "equals", "is":
		return evalOp("==", a, b)
	case "not_equals", "is_not":
		return evalOp("!=", a, b)
	case "greater_than":
		return evalOp(">", a, b)
	case "less_than":
		return evalOp("<", a, b)
	case "greater_or_equal":
		return evalOp(">=", a, b)
	case "less_or_equal":
		return evalOp("<=", a, b)
	case "==":
		return equalLoose(a, b), nil
	case "!=":
		return !equalLoose(a, b), nil
	case "+":
		if af, ok := num(a); ok {
			if bf, bok := num(b); bok {
				return af + bf, nil
			}
		}
		// Never fmt.Sprint a composite: a cyclic map/slice (which a
		// host function or a $call marker can legitimately hold) would
		// recurse until the goroutine stack overflows, unrecoverably.
		if isCompositeValue(a) || isCompositeValue(b) {
			return nil, fmt.Errorf("+ requires numeric or scalar values, got %T and %T", a, b)
		}
		return fmt.Sprint(a) + fmt.Sprint(b), nil
	case "-":
		af, aok := num(a)
		bf, bok := num(b)
		if !aok || !bok {
			return nil, fmt.Errorf("- requires numeric values")
		}
		return af - bf, nil
	case "*":
		af, aok := num(a)
		bf, bok := num(b)
		if !aok || !bok {
			return nil, fmt.Errorf("* requires numeric values")
		}
		return af * bf, nil
	case "/":
		af, aok := num(a)
		bf, bok := num(b)
		if !aok || !bok {
			return nil, fmt.Errorf("/ requires numeric values")
		}
		if bf == 0 {
			return nil, fmt.Errorf("division by zero")
		}
		return af / bf, nil
	case "%":
		ai, aok := intScalarValue(a)
		bi, bok := intScalarValue(b)
		if !aok || !bok {
			return nil, fmt.Errorf("%% requires integer values")
		}
		if bi == 0 {
			return nil, fmt.Errorf("modulo by zero")
		}
		return ai % bi, nil
	case ">", ">=", "<", "<=":
		c, ok := compare(a, b)
		if !ok {
			return false, nil
		}
		switch op {
		case ">":
			return c > 0, nil
		case ">=":
			return c >= 0, nil
		case "<":
			return c < 0, nil
		default:
			return c <= 0, nil
		}
	case "in":
		if ipnet, ok := b.(*net.IPNet); ok {
			return ipnet.Contains(net.ParseIP(fmt.Sprint(a))), nil
		}
		return contains(b, a), nil
	case "not_in":
		ok, err := evalOp("in", a, b)
		if err != nil {
			return nil, err
		}
		return !ok.(bool), nil
	case "contains", "has":
		if ipnet, ok := a.(*net.IPNet); ok {
			return ipnet.Contains(net.ParseIP(fmt.Sprint(b))), nil
		}
		return contains(a, b) || contains(b, a), nil
	case "not_contains", "not_has":
		ok, err := evalOp("contains", a, b)
		if err != nil {
			return nil, err
		}
		return !ok.(bool), nil
	case "like":
		return evalLike(a, b, false)
	case "not_like":
		ok, err := evalLike(a, b, false)
		if err != nil {
			return nil, err
		}
		return !ok, nil
	case "ilike":
		return evalLike(a, b, true)
	case "not_ilike":
		ok, err := evalLike(a, b, true)
		if err != nil {
			return nil, err
		}
		return !ok, nil
	case "starts_with", "startswith":
		return strings.HasPrefix(fmt.Sprint(a), fmt.Sprint(b)), nil
	case "not_starts_with", "not_startswith":
		return !strings.HasPrefix(fmt.Sprint(a), fmt.Sprint(b)), nil
	case "ends_with", "endswith":
		return strings.HasSuffix(fmt.Sprint(a), fmt.Sprint(b)), nil
	case "not_ends_with", "not_endswith":
		return !strings.HasSuffix(fmt.Sprint(a), fmt.Sprint(b)), nil
	case "matches":
		if isPatternValue(b) {
			binds := patternBindPool.Get().(map[string]any)
			clear(binds)
			matched := matchPatternValue(a, b, binds)
			patternBindPool.Put(binds)
			return matched, nil
		}
		re, err := compileRegexCached(fmt.Sprint(b))
		if err != nil {
			return false, err
		}
		return re.MatchString(fmt.Sprint(a)), nil
	case "not_matches":
		ok, err := evalOp("matches", a, b)
		if err != nil {
			return nil, err
		}
		return !ok.(bool), nil
	case "has_any":
		return hasAny(a, b), nil
	case "not_has_any":
		return !hasAny(a, b), nil
	case "has_all":
		return hasAll(a, b), nil
	case "not_has_all":
		return !hasAll(a, b), nil
	case "and", "&&":
		return truthy(a) && truthy(b), nil
	case "or", "||":
		return truthy(a) || truthy(b), nil
	default:
		return nil, fmt.Errorf("unsupported operator %q", op)
	}
}

func evalMatchRawDepth(raw string, vars map[string]any, opts *EvalOptions, depth int) (any, error) {
	raw = strings.TrimSpace(raw)
	prog, err := compileMatchProgram(raw)
	if err != nil {
		return nil, err
	}
	return prog.evalDepth(vars, opts, depth)
}

type matchCaseProgram struct {
	Pattern string
	Node    *patternNode
	Guard   string
	Result  string
}

type matchProgram struct {
	Subject string
	Cases   []matchCaseProgram
	Default string
}

func compileMatchProgram(raw string) (*matchProgram, error) {
	if cached, ok := matchProgramCache.get(raw); ok {
		return cached, nil
	}
	prog, err := parseMatchProgram(raw)
	if err != nil {
		return nil, err
	}
	return matchProgramCache.put(raw, prog), nil
}

func parseMatchProgram(raw string) (*matchProgram, error) {
	if strings.HasPrefix(raw, "match(") {
		return parseMatchCallProgram(raw)
	}
	open := strings.IndexByte(raw, '{')
	if open < 0 || !strings.HasPrefix(raw, "match ") {
		return nil, fmt.Errorf("malformed match expression")
	}
	subjectExpr := strings.TrimSpace(raw[len("match "):open])
	close := strings.LastIndexByte(raw, '}')
	if close < open {
		return nil, fmt.Errorf("malformed match expression")
	}
	prog := &matchProgram{Subject: subjectExpr}
	for _, rawCase := range splitMatchCases(raw[open+1 : close]) {
		pat, guard, result, err := parseRawCase(rawCase)
		if err != nil {
			return nil, err
		}
		node := compilePatternNode(pat)
		prog.Cases = append(prog.Cases, matchCaseProgram{Pattern: pat, Node: node, Guard: guard, Result: result})
	}
	return prog, nil
}

func parseMatchCallProgram(raw string) (*matchProgram, error) {
	inner := strings.TrimSpace(raw[len("match("):])
	if !strings.HasSuffix(inner, ")") {
		return nil, fmt.Errorf("malformed match call")
	}
	args := splitTopLevel(inner[:len(inner)-1], ',')
	if len(args) < 2 {
		return nil, fmt.Errorf("match requires a value and at least one case")
	}
	prog := &matchProgram{Subject: strings.TrimSpace(args[0])}
	for _, arg := range args[1:] {
		arg = strings.TrimSpace(arg)
		if !strings.HasPrefix(arg, "case(") || !strings.HasSuffix(arg, ")") {
			prog.Default = arg
			return prog, nil
		}
		parts := splitTopLevel(arg[len("case("):len(arg)-1], ',')
		if len(parts) < 2 {
			return nil, fmt.Errorf("case requires pattern and result")
		}
		pat, guard := splitPatternGuard(parts[0])
		result := strings.Join(parts[1:], ",")
		node := compilePatternNode(pat)
		prog.Cases = append(prog.Cases, matchCaseProgram{Pattern: pat, Node: node, Guard: guard, Result: result})
	}
	return prog, nil
}

func (p *matchProgram) evalDepth(vars map[string]any, opts *EvalOptions, depth int) (any, error) {
	subject, err := evalProgramRawDepth(p.Subject, vars, opts, depth+1)
	if err != nil {
		return nil, err
	}
	binds := patternBindPool.Get().(map[string]any)
	defer putPatternBinds(binds)
	for _, c := range p.Cases {
		clear(binds)
		if !matchPatternCompiled(subject, c.Node, binds) {
			continue
		}
		caseVars := vars
		if c.Guard != "" {
			ok, handled, err := evalSimpleExprBoolOverlay(c.Guard, vars, binds)
			if !handled {
				caseVars = mergeVars(vars, binds)
				v, evalErr := evalProgramRawDepth(c.Guard, caseVars, opts, depth+1)
				err = evalErr
				ok = truthy(v)
			}
			if err != nil {
				return nil, err
			}
			if !truthy(ok) {
				continue
			}
		}
		if len(binds) > 0 && resultMayUseBindings(c.Result, binds) {
			caseVars = mergeVars(vars, binds)
		}
		return evalProgramRawDepth(c.Result, caseVars, opts, depth+1)
	}
	if p.Default != "" {
		return evalProgramRawDepth(p.Default, vars, opts, depth+1)
	}
	return nil, nil
}

func putPatternBinds(binds map[string]any) {
	clear(binds)
	patternBindPool.Put(binds)
}

func evalSimpleExprBoolOverlay(expr string, vars, binds map[string]any) (bool, bool, error) {
	if strings.HasPrefix(expr, "match ") || strings.HasPrefix(expr, "match(") {
		return false, false, nil
	}
	exprLower := strings.ToLower(expr)

	// Range checks: between / not between
	for _, bOp := range []struct {
		name  string
		isNot bool
	}{
		{" not between ", true},
		{" not_between ", true},
		{" between ", false},
	} {
		idx := strings.Index(exprLower, bOp.name)
		if idx >= 0 {
			leftRaw := strings.TrimSpace(expr[:idx])
			restRaw := strings.TrimSpace(expr[idx+len(bOp.name):])
			idxAnd := strings.Index(strings.ToLower(restRaw), " and ")
			if idxAnd >= 0 {
				loRaw := strings.TrimSpace(restRaw[:idxAnd])
				hiRaw := strings.TrimSpace(restRaw[idxAnd+5:])
				left, ok1 := simplePatternOperand(leftRaw, vars, binds)
				lo, ok2 := simplePatternOperand(loRaw, vars, binds)
				hi, ok3 := simplePatternOperand(hiRaw, vars, binds)
				if ok1 && ok2 && ok3 {
					cl, okl := compare(left, lo)
					ch, okh := compare(left, hi)
					inRange := okl && okh && cl >= 0 && ch <= 0
					if bOp.isNot {
						inRange = !inRange
					}
					return inRange, true, nil
				}
			}
		}
	}

	for _, op := range []string{
		" not_in ", " not in ",
		" not_like ", " not like ",
		" like ",
		" not_ilike ", " not ilike ",
		" ilike ",
		" not_matches ", " not matches ",
		" matches ",
		" not_contains ", " not contains ",
		" contains ",
		" not_has_any ", " not has_any ",
		" has_any ",
		" not_has_all ", " not has_all ",
		" has_all ",
		" not_has ", " not has ",
		" has ",
		" not_starts_with ", " not starts_with ", " not_startswith ",
		" starts_with ", " startswith ",
		" not_ends_with ", " not ends_with ", " not_endswith ",
		" ends_with ", " endswith ",
		" is not ", " is_not ",
		" is ",
		" equals ", " not_equals ",
		" greater_or_equal ", " less_or_equal ",
		" greater_than ", " less_than ",
		" == ", " != ", " >= ", " <= ", " > ", " < ",
		" in ",
	} {
		idx := strings.Index(exprLower, op)
		if idx < 0 {
			continue
		}
		left, ok := simplePatternOperand(strings.TrimSpace(expr[:idx]), vars, binds)
		if !ok {
			return false, false, nil
		}
		right, ok := simplePatternOperand(strings.TrimSpace(expr[idx+len(op):]), vars, binds)
		if !ok {
			return false, false, nil
		}
		v, err := evalOp(strings.TrimSpace(op), left, right)
		if err != nil {
			return false, true, err
		}
		return truthy(v), true, nil
	}
	return false, false, nil
}

func simplePatternOperand(raw string, vars, binds map[string]any) (any, bool) {
	if raw == "" || strings.ContainsAny(raw, " ()[]{}+-*/%,") {
		return nil, false
	}
	if v, ok := parseSimpleOperandLiteral(raw); ok {
		return v, true
	}
	if v, ok := binds[raw]; ok {
		return v, true
	}
	return lookup(vars, raw), true
}

func resultMayUseBindings(result string, binds map[string]any) bool {
	for name := range binds {
		if strings.Contains(result, name) {
			return true
		}
	}
	return false
}

func parseRawCase(raw string) (pattern, guard, result string, err error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "case ") {
		raw = strings.TrimSpace(raw[len("case "):])
	}
	arrow := findTopLevelArrow(raw)
	if arrow < 0 {
		return "", "", "", fmt.Errorf("case missing =>")
	}
	pattern, guard = splitPatternGuard(raw[:arrow])
	result = strings.TrimSpace(raw[arrow+2:])
	if pattern == "" || result == "" {
		return "", "", "", fmt.Errorf("case requires pattern and result")
	}
	return pattern, guard, result, nil
}

func splitPatternGuard(raw string) (string, string) {
	parts := splitTopLevelWord(raw, "if")
	if len(parts) == 2 {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	}
	return strings.TrimSpace(raw), ""
}

func splitMatchCases(body string) []string {
	var cases []string
	depth := 0
	quote := rune(0)
	start := -1
	for i, r := range body {
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'', '`':
			quote = r
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
		}
		if depth == 0 && strings.HasPrefix(body[i:], "case ") {
			if start >= 0 {
				cases = append(cases, strings.TrimSpace(body[start:i]))
			}
			start = i
		}
	}
	if start >= 0 {
		cases = append(cases, strings.TrimSpace(body[start:]))
	}
	return cases
}

func findTopLevelArrow(s string) int {
	depth := 0
	quote := rune(0)
	for i, r := range s {
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'', '`':
			quote = r
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
		case '=':
			if depth == 0 && i+1 < len(s) && s[i+1] == '>' {
				return i
			}
		}
	}
	return -1
}

func splitTopLevel(s string, sep rune) []string {
	var out []string
	depth := 0
	quote := rune(0)
	start := 0
	for i, r := range s {
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'', '`':
			quote = r
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
		default:
			if r == sep && depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + len(string(r))
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

func splitTopLevelWord(s, word string) []string {
	depth := 0
	quote := rune(0)
	for i, r := range s {
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'', '`':
			quote = r
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
		}
		if depth == 0 && strings.HasPrefix(s[i:], word) && isWordBoundary(s, i-1) && isWordBoundary(s, i+len(word)) {
			return []string{s[:i], s[i+len(word):]}
		}
	}
	return []string{s}
}

func isWordBoundary(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return true
	}
	c := s[i]
	return !(c == '_' || c == '-' || c == '.' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z')
}

type patternKind byte

const (
	patternInvalid patternKind = iota
	patternAny
	patternNone
	patternNull
	patternMissing
	patternSome
	patternAnyCollection
	patternAllCollection
	patternObject
	patternList
	patternTypedBind
	patternBind
	patternLiteral
	patternNot
	patternAlt
	patternAlias
	patternTypeCtor
)

type patternField struct {
	Key  string
	Node *patternNode
}

type patternNode struct {
	Kind     patternKind
	Name     string
	Type     string
	Literal  any
	Child    *patternNode
	Children []*patternNode
	Fields   []patternField
	Rest     string
}

func compilePatternNode(pattern string) *patternNode {
	return compilePatternNodeDepth(pattern, 0)
}

func compilePatternNodeDepth(pattern string, depth int) *patternNode {
	if depth > maxPatternDepth {
		return &patternNode{Kind: patternInvalid}
	}
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return &patternNode{Kind: patternInvalid}
	}
	alts := splitTopLevel(pattern, '|')
	if len(alts) > 1 {
		node := &patternNode{Kind: patternAlt, Children: make([]*patternNode, 0, len(alts))}
		for _, alt := range alts {
			node.Children = append(node.Children, compilePatternNodeDepth(alt, depth+1))
		}
		return node
	}
	if strings.HasPrefix(pattern, "not ") {
		return &patternNode{Kind: patternNot, Child: compilePatternNodeDepth(pattern[len("not "):], depth+1)}
	}
	if parts := splitTopLevelWord(pattern, "as"); len(parts) == 2 {
		name := strings.TrimSpace(parts[1])
		if isBindName(name) && name != "_" {
			return &patternNode{Kind: patternAlias, Name: name, Child: compilePatternNodeDepth(parts[0], depth+1)}
		}
		return &patternNode{Kind: patternInvalid}
	}
	if pattern == "_" || pattern == "ANY" {
		return &patternNode{Kind: patternAny}
	}
	if pattern == "NONE" {
		return &patternNode{Kind: patternNone}
	}
	if pattern == "NULL" {
		return &patternNode{Kind: patternNull}
	}
	if pattern == "MISSING" {
		return &patternNode{Kind: patternMissing}
	}
	if strings.HasPrefix(pattern, "SOME(") && strings.HasSuffix(pattern, ")") {
		return &patternNode{Kind: patternSome, Child: compilePatternNodeDepth(pattern[len("SOME("):len(pattern)-1], depth+1)}
	}
	if (strings.HasPrefix(pattern, "ANY(") || strings.HasPrefix(pattern, "EXISTS(")) && strings.HasSuffix(pattern, ")") {
		open := strings.IndexByte(pattern, '(')
		return &patternNode{Kind: patternAnyCollection, Child: compilePatternNodeDepth(pattern[open+1:len(pattern)-1], depth+1)}
	}
	if strings.HasPrefix(pattern, "ALL(") && strings.HasSuffix(pattern, ")") {
		return &patternNode{Kind: patternAllCollection, Child: compilePatternNodeDepth(pattern[len("ALL("):len(pattern)-1], depth+1)}
	}
	if strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}") {
		node := &patternNode{Kind: patternObject}
		for _, field := range splitTopLevel(pattern[1:len(pattern)-1], ',') {
			field = strings.TrimSpace(field)
			if field == "" {
				continue
			}
			if strings.HasPrefix(field, "...") {
				name := strings.TrimSpace(strings.TrimPrefix(field, "..."))
				if isBindName(name) && name != "_" {
					node.Rest = name
				}
				continue
			}
			parts := splitTopLevel(field, ':')
			if len(parts) < 2 {
				return &patternNode{Kind: patternInvalid}
			}
			node.Fields = append(node.Fields, patternField{Key: unquotePatternKey(parts[0]), Node: compilePatternNodeDepth(strings.Join(parts[1:], ":"), depth+1)})
		}
		return node
	}
	if strings.HasPrefix(pattern, "[") && strings.HasSuffix(pattern, "]") {
		node := &patternNode{Kind: patternList}
		for _, item := range splitTopLevel(pattern[1:len(pattern)-1], ',') {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if strings.HasPrefix(item, "...") {
				name := strings.TrimSpace(strings.TrimPrefix(item, "..."))
				if isBindName(name) && name != "_" {
					node.Rest = name
				}
				continue
			}
			node.Children = append(node.Children, compilePatternNodeDepth(item, depth+1))
		}
		return node
	}
	if name, typ, ok := splitTypedPattern(pattern); ok {
		return &patternNode{Kind: patternTypedBind, Name: name, Type: typ}
	}
	if isBindName(pattern) {
		return &patternNode{Kind: patternBind, Name: pattern}
	}
	if lit, ok := parsePatternLiteral(pattern); ok {
		return &patternNode{Kind: patternLiteral, Literal: lit}
	}
	if strings.Contains(pattern, "(") && strings.HasSuffix(pattern, ")") {
		name := strings.TrimSpace(pattern[:strings.IndexByte(pattern, '(')])
		inner := pattern[strings.IndexByte(pattern, '(')+1 : len(pattern)-1]
		node := &patternNode{Kind: patternTypeCtor, Name: name}
		for _, part := range splitTopLevel(inner, ',') {
			if part = strings.TrimSpace(part); part != "" {
				node.Children = append(node.Children, compilePatternNodeDepth(part, depth+1))
			}
		}
		return node
	}
	return &patternNode{Kind: patternInvalid}
}

func matchPatternCompiled(v any, node *patternNode, binds map[string]any) bool {
	return matchPatternCompiledDepth(v, node, binds, 0)
}

func matchPatternCompiledDepth(v any, node *patternNode, binds map[string]any, depth int) bool {
	if depth > maxPatternDepth {
		return false
	}
	if node == nil {
		return false
	}
	switch node.Kind {
	case patternAny:
		return true
	case patternNone:
		if opt, ok := v.(OptionalValue); ok {
			return !opt.Present
		}
		return v == nil || v == SymbolNONE
	case patternNull:
		return v == nil
	case patternMissing:
		_, ok := v.(missingValue)
		return ok
	case patternSome:
		opt, ok := v.(OptionalValue)
		return ok && opt.Present && matchPatternCompiledDepth(opt.Value, node.Child, binds, depth+1)
	case patternAnyCollection:
		xs, ok := sliceValues(v)
		if !ok {
			return false
		}
		for _, item := range xs {
			if matchPatternCompiledDepth(item, node.Child, binds, depth+1) {
				return true
			}
		}
		return false
	case patternAllCollection:
		xs, ok := sliceValues(v)
		if !ok {
			return false
		}
		for _, item := range xs {
			if !matchPatternCompiledDepth(item, node.Child, binds, depth+1) {
				return false
			}
		}
		return true
	case patternObject:
		for _, field := range node.Fields {
			val, exists := lookupPartPresence(v, field.Key)
			if !exists {
				val = missingValue{}
			}
			if !matchPatternCompiledDepth(val, field.Node, binds, depth+1) {
				return false
			}
		}
		if node.Rest != "" {
			bindObjectRest(v, node.Fields, node.Rest, binds)
		}
		return true
	case patternList:
		items, ok := sliceValues(v)
		if !ok || len(items) < len(node.Children) {
			return false
		}
		if node.Rest == "" && len(items) != len(node.Children) {
			return false
		}
		for i, child := range node.Children {
			if !matchPatternCompiledDepth(items[i], child, binds, depth+1) {
				return false
			}
		}
		if node.Rest != "" {
			binds[node.Rest] = append([]any(nil), items[len(node.Children):]...)
		}
		return true
	case patternTypedBind:
		if !matchesTypeName(v, node.Type) {
			return false
		}
		if node.Name != "_" {
			binds[node.Name] = v
		}
		return true
	case patternBind:
		binds[node.Name] = v
		return true
	case patternLiteral:
		return equalLoose(v, node.Literal)
	case patternNot:
		scratch := patternBindPool.Get().(map[string]any)
		ok := !matchPatternCompiledDepth(v, node.Child, scratch, depth+1)
		putPatternBinds(scratch)
		return ok
	case patternAlt:
		for _, child := range node.Children {
			local := patternBindPool.Get().(map[string]any)
			if matchPatternCompiledDepth(v, child, local, depth+1) {
				for k, val := range local {
					binds[k] = val
				}
				putPatternBinds(local)
				return true
			}
			putPatternBinds(local)
		}
		return false
	case patternAlias:
		if !matchPatternCompiledDepth(v, node.Child, binds, depth+1) {
			return false
		}
		binds[node.Name] = v
		return true
	case patternTypeCtor:
		if fmt.Sprint(lookupPart(v, "type")) != node.Name && fmt.Sprint(lookupPart(v, "__type")) != node.Name {
			return false
		}
		for _, child := range node.Children {
			if !matchPatternCompiledDepth(v, child, binds, depth+1) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

type missingValue struct{}

func bindObjectRest(v any, fields []patternField, restName string, binds map[string]any) {
	used := make(map[string]bool, len(fields))
	for _, field := range fields {
		used[field.Key] = true
	}
	rest := map[string]any{}
	switch m := v.(type) {
	case map[string]any:
		for k, val := range m {
			if !used[k] {
				rest[k] = val
			}
		}
	default:
		rv := reflect.ValueOf(v)
		if rv.IsValid() && rv.Kind() == reflect.Struct {
			rt := rv.Type()
			for i := 0; i < rv.NumField(); i++ {
				field := rt.Field(i)
				if field.PkgPath != "" || used[field.Name] {
					continue
				}
				rest[field.Name] = rv.Field(i).Interface()
			}
		}
	}
	binds[restName] = rest
}

func matchPatternRaw(v any, pattern string, binds map[string]any) bool {
	return matchPatternRawDepth(v, pattern, binds, 0)
}

func matchPatternRawDepth(v any, pattern string, binds map[string]any, depth int) bool {
	if depth > maxPatternDepth {
		return false
	}
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	for _, alt := range splitTopLevel(pattern, '|') {
		if alt == pattern {
			break
		}
		local := map[string]any{}
		if matchPatternRawDepth(v, alt, local, depth+1) {
			for k, val := range local {
				binds[k] = val
			}
			return true
		}
	}
	if strings.HasPrefix(pattern, "not ") {
		return !matchPatternRawDepth(v, strings.TrimSpace(pattern[len("not "):]), map[string]any{}, depth+1)
	}
	if parts := splitTopLevelWord(pattern, "as"); len(parts) == 2 {
		name := strings.TrimSpace(parts[1])
		if !isBindName(name) || name == "_" {
			return false
		}
		if !matchPatternRawDepth(v, parts[0], binds, depth+1) {
			return false
		}
		binds[name] = v
		return true
	}
	if pattern == "_" || pattern == "ANY" {
		return true
	}
	if pattern == "NONE" {
		if opt, ok := v.(OptionalValue); ok {
			return !opt.Present
		}
		return v == nil || v == SymbolNONE
	}
	if pattern == "NULL" {
		return v == nil
	}
	if pattern == "MISSING" {
		_, ok := v.(missingValue)
		return ok
	}
	if strings.HasPrefix(pattern, "SOME(") && strings.HasSuffix(pattern, ")") {
		opt, ok := v.(OptionalValue)
		if !ok || !opt.Present {
			return false
		}
		return matchPatternRawDepth(opt.Value, pattern[len("SOME("):len(pattern)-1], binds, depth+1)
	}
	if (strings.HasPrefix(pattern, "ANY(") || strings.HasPrefix(pattern, "EXISTS(")) && strings.HasSuffix(pattern, ")") {
		xs, ok := sliceValues(v)
		if !ok {
			return false
		}
		open := strings.IndexByte(pattern, '(')
		inner := pattern[open+1 : len(pattern)-1]
		for _, item := range xs {
			local := map[string]any{}
			if matchPatternRawDepth(item, inner, local, depth+1) {
				for k, val := range local {
					binds[k] = val
				}
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(pattern, "ALL(") && strings.HasSuffix(pattern, ")") {
		xs, ok := sliceValues(v)
		if !ok {
			return false
		}
		inner := pattern[len("ALL(") : len(pattern)-1]
		for _, item := range xs {
			if !matchPatternRawDepth(item, inner, map[string]any{}, depth+1) {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}") {
		return matchObjectPatternDepth(v, pattern[1:len(pattern)-1], binds, depth)
	}
	if strings.HasPrefix(pattern, "[") && strings.HasSuffix(pattern, "]") {
		return matchListPatternDepth(v, pattern[1:len(pattern)-1], binds, depth)
	}
	if name, typ, ok := splitTypedPattern(pattern); ok {
		if !matchesTypeName(v, typ) {
			return false
		}
		if name != "_" {
			binds[name] = v
		}
		return true
	}
	if isBindName(pattern) {
		binds[pattern] = v
		return true
	}
	if lit, ok := parsePatternLiteral(pattern); ok {
		return equalLoose(v, lit)
	}
	if strings.Contains(pattern, "(") && strings.HasSuffix(pattern, ")") {
		name := strings.TrimSpace(pattern[:strings.IndexByte(pattern, '(')])
		inner := pattern[strings.IndexByte(pattern, '(')+1 : len(pattern)-1]
		if fmt.Sprint(lookupPart(v, "type")) != name && fmt.Sprint(lookupPart(v, "__type")) != name {
			return false
		}
		parts := splitTopLevel(inner, ',')
		for _, part := range parts {
			if part == "" {
				continue
			}
			if !matchPatternRawDepth(v, part, binds, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

func matchPatternValue(v, pattern any, binds map[string]any) bool {
	return matchPatternValueDepth(v, pattern, binds, 0)
}

func matchPatternValueDepth(v, pattern any, binds map[string]any, depth int) bool {
	if depth > maxPatternDepth {
		return false
	}
	switch p := pattern.(type) {
	case Symbol:
		return p == SymbolANY || (p == SymbolNONE && v == nil)
	case OptionalValue:
		if !p.Present {
			return v == nil
		}
		return matchPatternValueDepth(v, p.Value, binds, depth+1)
	case AllPattern:
		return matchPatternRawDepth(v, "ALL("+p.Pattern+")", binds, depth+1)
	case AnyPattern:
		return matchPatternRawDepth(v, "ANY("+p.Pattern+")", binds, depth+1)
	default:
		return equalLoose(v, p)
	}
}

func isPatternValue(v any) bool {
	switch v.(type) {
	case Symbol, OptionalValue, AllPattern, AnyPattern:
		return true
	default:
		return false
	}
}

func matchObjectPatternDepth(v any, body string, binds map[string]any, depth int) bool {
	used := map[string]bool{}
	restName := ""
	for _, field := range splitTopLevel(body, ',') {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if strings.HasPrefix(field, "...") {
			name := strings.TrimSpace(strings.TrimPrefix(field, "..."))
			if isBindName(name) && name != "_" {
				restName = name
			}
			continue
		}
		parts := splitTopLevel(field, ':')
		if len(parts) < 2 {
			return false
		}
		key := unquotePatternKey(parts[0])
		used[key] = true
		pat := strings.Join(parts[1:], ":")
		val, exists := lookupPartPresence(v, key)
		if !exists {
			val = missingValue{}
		}
		if !matchPatternRawDepth(val, pat, binds, depth+1) {
			return false
		}
	}
	if restName != "" {
		rest := map[string]any{}
		switch m := v.(type) {
		case map[string]any:
			for k, val := range m {
				if !used[k] {
					rest[k] = val
				}
			}
		default:
			rv := reflect.ValueOf(v)
			if rv.IsValid() && rv.Kind() == reflect.Struct {
				rt := rv.Type()
				for i := 0; i < rv.NumField(); i++ {
					field := rt.Field(i)
					if field.PkgPath != "" || used[field.Name] {
						continue
					}
					rest[field.Name] = rv.Field(i).Interface()
				}
			}
		}
		binds[restName] = rest
	}
	return true
}

func matchListPatternDepth(v any, body string, binds map[string]any, depth int) bool {
	items, ok := sliceValues(v)
	if !ok {
		return false
	}
	parts := splitTopLevel(body, ',')
	need := 0
	hasRest := false
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.HasPrefix(part, "...") {
			name := strings.TrimSpace(strings.TrimPrefix(part, "..."))
			if isBindName(name) && name != "_" {
				binds[name] = append([]any(nil), items[need:]...)
			}
			hasRest = true
			continue
		}
		if need >= len(items) || !matchPatternRawDepth(items[need], part, binds, depth+1) {
			return false
		}
		need++
	}
	return hasRest || need == len(items)
}

func splitTypedPattern(pattern string) (string, string, bool) {
	parts := splitTopLevel(pattern, ':')
	if len(parts) != 2 {
		return "", "", false
	}
	name := strings.TrimSpace(parts[0])
	typ := strings.TrimSpace(parts[1])
	return name, typ, isBindName(name) || name == "_"
}

func parsePatternLiteral(pattern string) (any, bool) {
	switch pattern {
	case "true":
		return true, true
	case "false":
		return false, true
	case "null":
		return nil, true
	}
	if len(pattern) >= 2 {
		q := pattern[0]
		if (q == '"' || q == '\'' || q == '`') && pattern[len(pattern)-1] == q {
			if q == '`' {
				return pattern[1 : len(pattern)-1], true
			}
			var s string
			if err := json.Unmarshal([]byte(strconvQuotePattern(pattern)), &s); err == nil {
				return s, true
			}
			return pattern[1 : len(pattern)-1], true
		}
	}
	if strings.Contains(pattern, ".") {
		if f, err := convert.ToFloat64(pattern); err == nil {
			return f, true
		}
	} else {
		if i, err := convert.ToInt64(pattern); err == nil {
			return i, true
		}
	}
	return nil, false
}

func strconvQuotePattern(pattern string) string {
	if strings.HasPrefix(pattern, "'") {
		b, _ := json.Marshal(pattern[1 : len(pattern)-1])
		return string(b)
	}
	return pattern
}

func unquotePatternKey(s string) string {
	s = strings.TrimSpace(s)
	if v, ok := parsePatternLiteral(s); ok {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(s, ":")
}

func isBindName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !(r == '_' || r >= 'a' && r <= 'z') {
				return false
			}
			continue
		}
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func matchesTypeName(v any, typ string) bool {
	switch typ {
	case "string":
		_, ok := v.(string)
		return ok
	case "int":
		_, ok := intScalarValue(v)
		return ok
	case "float", "number":
		_, ok := num(v)
		return ok
	case "bool":
		_, ok := v.(bool)
		return ok
	case "list", "array":
		_, ok := sliceValues(v)
		return ok
	case "object", "map":
		rv := reflect.ValueOf(v)
		return rv.IsValid() && rv.Kind() == reflect.Map || rv.IsValid() && rv.Kind() == reflect.Struct
	default:
		return fmt.Sprint(lookupPart(v, "type")) == typ || fmt.Sprint(lookupPart(v, "__type")) == typ
	}
}

func sliceValues(v any) ([]any, bool) {
	switch xs := v.(type) {
	case []any:
		return xs, true
	case []string:
		out := make([]any, len(xs))
		for i, x := range xs {
			out[i] = x
		}
		return out, true
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}
	out := make([]any, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out, true
}

func mergeVars(vars map[string]any, binds map[string]any) map[string]any {
	if len(binds) == 0 {
		return vars
	}
	out := make(map[string]any, len(vars)+len(binds))
	for k, v := range vars {
		out[k] = v
	}
	for k, v := range binds {
		out[k] = v
	}
	return out
}

func EvalCondition(c *Condition, vars map[string]any, opts *EvalOptions) (bool, error) {
	return evalConditionDepth(c, vars, opts, 0)
}

func evalConditionDepth(c *Condition, vars map[string]any, opts *EvalOptions, depth int) (bool, error) {
	if depth > defaultMaxExprDepth {
		return false, fmt.Errorf("condition nesting depth exceeds limit %d", defaultMaxExprDepth)
	}
	if c == nil {
		return true, nil
	}
	switch c.Op {
	case "expr":
		if c.Expr == nil {
			return true, nil
		}
		v, err := evalExpr(c.Expr.Raw, evalVars(vars, opts), opts)
		if err != nil {
			return false, err
		}
		return truthy(v), nil
	case "all":
		for _, child := range c.Children {
			ok, err := evalConditionDepth(child, vars, opts, depth+1)
			if err != nil || !ok {
				return ok, err
			}
		}
		return true, nil
	case "any":
		for _, child := range c.Children {
			ok, err := evalConditionDepth(child, vars, opts, depth+1)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	case "not":
		if len(c.Children) == 0 {
			return true, nil
		}
		ok, err := evalConditionDepth(c.Children[0], vars, opts, depth+1)
		return !ok, err
	case "none":
		for _, child := range c.Children {
			ok, err := evalConditionDepth(child, vars, opts, depth+1)
			if err != nil {
				return false, err
			}
			if ok {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown condition op %q", c.Op)
	}
}

func evalVars(vars map[string]any, opts *EvalOptions) map[string]any {
	if opts != nil && opts.Variables != nil {
		return opts.Variables
	}
	return vars
}

func lookup(vars map[string]any, path string) any {
	var cur any = vars
	for path != "" {
		part := path
		if i := strings.IndexByte(path, '.'); i >= 0 {
			part = path[:i]
			path = path[i+1:]
		} else {
			path = ""
		}
		if m, ok := cur.(map[string]any); ok {
			cur = m[part]
			continue
		}
		rv := reflect.ValueOf(cur)
		if rv.Kind() == reflect.Struct {
			f := rv.FieldByName(part)
			if f.IsValid() {
				cur = f.Interface()
				continue
			}
		}
		return nil
	}
	return cur
}

func exprIndex(v any, idx any) (any, error) {
	if m, ok := v.(map[string]any); ok {
		return m[fmt.Sprint(idx)], nil
	}
	i, ok := num(idx)
	if !ok {
		return nil, fmt.Errorf("index must be numeric")
	}
	return indexValue(v, int(i)), nil
}

func lookupPart(cur any, part string) any {
	if m, ok := cur.(map[string]any); ok {
		return m[part]
	}
	rv := reflect.ValueOf(cur)
	if rv.Kind() == reflect.Struct {
		f := rv.FieldByName(part)
		if f.IsValid() {
			return f.Interface()
		}
	}
	return nil
}

func lookupPartPresence(cur any, part string) (any, bool) {
	if m, ok := cur.(map[string]any); ok {
		v, ok := m[part]
		return v, ok
	}
	rv := reflect.ValueOf(cur)
	if rv.IsValid() && rv.Kind() == reflect.Struct {
		f := rv.FieldByName(part)
		if f.IsValid() {
			return f.Interface(), true
		}
	}
	return nil, false
}

func lookupParts(vars map[string]any, parts []string) any {
	var cur any = vars
	for _, part := range parts {
		cur = lookupPart(cur, part)
		if cur == nil {
			return nil
		}
	}
	return cur
}

func contains(container, value any) bool {
	if s, ok := container.(string); ok {
		return strings.Contains(s, fmt.Sprint(value))
	}
	return containsValue(container, value)
}

func containsValue(container, value any) bool {
	switch xs := container.(type) {
	case []any:
		for _, v := range xs {
			if equalLoose(v, value) {
				return true
			}
		}
		return false
	case []string:
		if vs, ok := value.(string); ok {
			for _, v := range xs {
				if v == vs {
					return true
				}
			}
		} else {
			needle := fmt.Sprint(value)
			for _, v := range xs {
				if v == needle {
					return true
				}
			}
		}
		return false
	case []int:
		n, ok := intScalarValue(value)
		if !ok {
			return false
		}
		for _, v := range xs {
			if v == n {
				return true
			}
		}
		return false
	}
	rv := reflect.ValueOf(container)
	if rv.Kind() == reflect.Map {
		for _, k := range rv.MapKeys() {
			if equalLoose(k.Interface(), value) {
				return true
			}
		}
		return false
	}
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return false
	}
	for i := 0; i < rv.Len(); i++ {
		if equalLoose(rv.Index(i).Interface(), value) {
			return true
		}
	}
	return false
}

func substringRunes(s string, start, length int) string {
	rs := []rune(s)
	start = normalizeIndex(start, len(rs))
	if start > len(rs) {
		start = len(rs)
	}
	end := len(rs)
	if length >= 0 {
		end = start + length
		if end > len(rs) {
			end = len(rs)
		}
	}
	if end < start {
		end = start
	}
	return string(rs[start:end])
}

func padString(s string, width int, pad string, left bool) string {
	if width <= 0 {
		return s
	}
	if pad == "" {
		pad = " "
	}
	need := width - len([]rune(s))
	if need <= 0 {
		return s
	}
	prefix := repeatRunes(pad, need)
	if left {
		return prefix + s
	}
	return s + prefix
}

func repeatRunes(s string, n int) string {
	rs := []rune(s)
	if len(rs) == 0 || n <= 0 {
		return ""
	}
	var b strings.Builder
	for b.Len() < n {
		for _, r := range rs {
			if b.Len() >= n {
				break
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

func indexOf(container, value any) int {
	if s, ok := container.(string); ok {
		return strings.Index(s, fmt.Sprint(value))
	}
	xs, ok := sliceValues(container)
	if !ok {
		return -1
	}
	for i, x := range xs {
		if equalLoose(x, value) {
			return i
		}
	}
	return -1
}

func lastIndexOf(container, value any) int {
	if s, ok := container.(string); ok {
		return strings.LastIndex(s, fmt.Sprint(value))
	}
	xs, ok := sliceValues(container)
	if !ok {
		return -1
	}
	for i := len(xs) - 1; i >= 0; i-- {
		if equalLoose(xs[i], value) {
			return i
		}
	}
	return -1
}

func normalizeIndex(i, n int) int {
	if i < 0 {
		i = n + i
	}
	if i < 0 {
		return 0
	}
	return i
}

func indexValue(v any, i int) any {
	if s, ok := v.(string); ok {
		rs := []rune(s)
		i = normalizeIndex(i, len(rs))
		if i < 0 || i >= len(rs) {
			return nil
		}
		return string(rs[i])
	}
	xs, ok := sliceValues(v)
	if !ok {
		return nil
	}
	i = normalizeIndex(i, len(xs))
	if i < 0 || i >= len(xs) {
		return nil
	}
	return xs[i]
}

func sliceValue(v any, start, end int) any {
	if s, ok := v.(string); ok {
		rs := []rune(s)
		start = normalizeIndex(start, len(rs))
		end = normalizeIndex(end, len(rs))
		if start > len(rs) {
			start = len(rs)
		}
		if end > len(rs) {
			end = len(rs)
		}
		if end < start {
			end = start
		}
		return string(rs[start:end])
	}
	xs, ok := sliceValues(v)
	if !ok {
		return nil
	}
	start = normalizeIndex(start, len(xs))
	end = normalizeIndex(end, len(xs))
	if start > len(xs) {
		start = len(xs)
	}
	if end > len(xs) {
		end = len(xs)
	}
	if end < start {
		end = start
	}
	return append([]any(nil), xs[start:end]...)
}

func sortValues(v any) (any, error) {
	xs, ok := sliceValues(v)
	if !ok {
		return nil, fmt.Errorf("sort requires a list")
	}
	out := append([]any(nil), xs...)
	allNumeric := len(out) > 0
	for _, x := range out {
		if _, ok := num(x); !ok {
			allNumeric = false
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if allNumeric {
			a, _ := num(out[i])
			b, _ := num(out[j])
			return a < b
		}
		return fmt.Sprint(out[i]) < fmt.Sprint(out[j])
	})
	return out, nil
}

func listSetOp(name string, args []any) ([]any, error) {
	first, ok := sliceValues(args[0])
	if !ok {
		return nil, fmt.Errorf("%s requires lists", name)
	}
	switch name {
	case "union":
		out := append([]any(nil), first...)
		for _, arg := range args[1:] {
			xs, ok := sliceValues(arg)
			if !ok {
				return nil, fmt.Errorf("union requires lists")
			}
			for _, x := range xs {
				if !containsValue(out, x) {
					out = append(out, x)
				}
			}
		}
		return uniqueList(out), nil
	case "intersect", "intersection":
		out := make([]any, 0, len(first))
		for _, x := range first {
			inAll := true
			for _, arg := range args[1:] {
				xs, ok := sliceValues(arg)
				if !ok {
					return nil, fmt.Errorf("%s requires lists", name)
				}
				if !containsValue(xs, x) {
					inAll = false
					break
				}
			}
			if inAll && !containsValue(out, x) {
				out = append(out, x)
			}
		}
		return out, nil
	default:
		out := make([]any, 0, len(first))
		for _, x := range first {
			remove := false
			for _, arg := range args[1:] {
				xs, ok := sliceValues(arg)
				if !ok {
					return nil, fmt.Errorf("difference requires lists")
				}
				if containsValue(xs, x) {
					remove = true
					break
				}
			}
			if !remove {
				out = append(out, x)
			}
		}
		return out, nil
	}
}

func listWithout(container any, values []any) ([]any, error) {
	xs, ok := sliceValues(container)
	if !ok {
		return nil, fmt.Errorf("without requires a list")
	}
	out := make([]any, 0, len(xs))
	for _, x := range xs {
		if !containsValue(values, x) {
			out = append(out, x)
		}
	}
	return out, nil
}

func uniqueList(xs []any) []any {
	out := make([]any, 0, len(xs))
	for _, x := range xs {
		if !containsValue(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// makeRangeValues builds lo..hi (inclusive) or lo..<hi (exclusive) as a
// list of ints, ascending or descending, capped at maxExprListItems.
func makeRangeValues(lo, hi any, inclusive bool) ([]any, error) {
	start, ok := intScalarValue(lo)
	if !ok {
		return nil, fmt.Errorf("range bounds must be integers")
	}
	end, ok := intScalarValue(hi)
	if !ok {
		return nil, fmt.Errorf("range bounds must be integers")
	}
	if inclusive {
		if end >= start {
			end++
		} else {
			end--
		}
	}
	step := 1
	if end < start {
		step = -1
	}
	return rangeValues(start, end, step)
}

func rangeValues(start, end, step int) ([]any, error) {
	if step == 0 {
		return nil, fmt.Errorf("range step must not be zero")
	}
	// Count first (int64 math) so a huge range errors instead of allocating.
	var count int64
	if step > 0 && end > start {
		count = (int64(end) - int64(start) + int64(step) - 1) / int64(step)
	} else if step < 0 && end < start {
		count = (int64(start) - int64(end) - int64(step) - 1) / (-int64(step))
	}
	if count > maxExprListItems {
		return nil, fmt.Errorf("range output exceeds %d items", maxExprListItems)
	}
	out := make([]any, 0, count)
	if step > 0 {
		for i := start; i < end; i += step {
			out = append(out, i)
		}
		return out, nil
	}
	for i := start; i > end; i += step {
		out = append(out, i)
	}
	return out, nil
}

func mapValue(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil, false
	}
	switch rv.Kind() {
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			out[fmt.Sprint(iter.Key().Interface())] = iter.Value().Interface()
		}
		return out, true
	case reflect.Struct:
		rt := rv.Type()
		out := make(map[string]any, rv.NumField())
		for i := 0; i < rv.NumField(); i++ {
			field := rt.Field(i)
			if field.PkgPath != "" {
				continue
			}
			out[field.Name] = rv.Field(i).Interface()
		}
		return out, true
	default:
		return nil, false
	}
}

func mapKeys(v any) []any {
	m, ok := mapValue(v)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, k)
	}
	return out
}

func mapValues(v any) []any {
	m, ok := mapValue(v)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}

func mapEntries(v any) []any {
	m, ok := mapValue(v)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"key": k, "value": m[k]})
	}
	return out
}

func getValue(v any, path string) any {
	got, _ := getValuePresence(v, path)
	return got
}

func getValuePresence(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	cur := v
	for _, part := range strings.Split(path, ".") {
		if xs, ok := sliceValues(cur); ok {
			i, err := strconv.Atoi(part)
			if err != nil {
				return nil, false
			}
			i = normalizeIndex(i, len(xs))
			if i < 0 || i >= len(xs) {
				return nil, false
			}
			cur = xs[i]
			continue
		}
		var ok bool
		cur, ok = lookupPartPresence(cur, part)
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func numericArgs(args []any) []float64 {
	out := make([]float64, 0, len(args))
	for _, arg := range args {
		f, ok := num(arg)
		if !ok {
			continue
		}
		out = append(out, f)
	}
	return out
}

func median(values []float64) float64 {
	xs := append([]float64(nil), values...)
	sort.Float64s(xs)
	mid := len(xs) / 2
	if len(xs)%2 == 1 {
		return xs[mid]
	}
	return (xs[mid-1] + xs[mid]) / 2
}

func toInt(v any) (int, error) {
	return convert.ToInt(v)
}

func toFloat(v any) (float64, error) {
	return convert.ToFloat64(v)
}

func toBool(v any) (bool, error) {
	return convert.ToBool(v)
}

// equalLoose compares two values the way a configuration language should: across
// numeric widths, and structurally for sequences and maps. Comparing sequences
// element-wise matters because a list written in BCL arrives as []any while the
// value it is compared against is typically a concrete []string - identical
// content that a type-strict comparison would call different.
func equalLoose(a, b any) bool {
	if seqA, ok := valueSequence(a); ok {
		seqB, ok := valueSequence(b)
		if !ok || len(seqA) != len(seqB) {
			return false
		}
		for i := range seqA {
			if !equalLoose(seqA[i], seqB[i]) {
				return false
			}
		}
		return true
	}
	if _, ok := valueSequence(b); ok {
		return false
	}
	if mapA, ok := valueStringMap(a); ok {
		mapB, ok := valueStringMap(b)
		if !ok || len(mapA) != len(mapB) {
			return false
		}
		for key, av := range mapA {
			bv, present := mapB[key]
			if !present || !equalLoose(av, bv) {
				return false
			}
		}
		return true
	}
	if _, ok := valueStringMap(b); ok {
		return false
	}
	switch x := a.(type) {
	case string:
		y, ok := b.(string)
		return ok && x == y
	case int:
		if y, ok := intScalarValue(b); ok {
			return x == y
		}
		return false
	case int64:
		if y, ok := intScalarValue(b); ok {
			return x == int64(y)
		}
		return false
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case nil:
		return b == nil
	case float64:
		if y, ok := b.(float64); ok {
			return x == y
		}
		if y, ok := b.(float32); ok {
			return x == float64(y)
		}
		if y, ok := intScalarValue(b); ok {
			return x == float64(y)
		}
		return false
	case float32:
		if y, ok := b.(float32); ok {
			return x == y
		}
		if y, ok := b.(float64); ok {
			return float64(x) == y
		}
		if y, ok := intScalarValue(b); ok {
			return float64(x) == float64(y)
		}
		return false
	}
	switch y := b.(type) {
	case string:
		x, ok := a.(string)
		return ok && x == y
	case int:
		if x, ok := intScalarValue(a); ok {
			return x == y
		}
		return false
	case bool:
		x, ok := a.(bool)
		return ok && x == y
	case nil:
		return a == nil
	case float64:
		if x, ok := a.(float64); ok {
			return x == y
		}
		if x, ok := a.(float32); ok {
			return float64(x) == y
		}
		if x, ok := intScalarValue(a); ok {
			return float64(x) == y
		}
		return false
	case float32:
		if x, ok := a.(float32); ok {
			return x == y
		}
		if x, ok := a.(float64); ok {
			return x == float64(y)
		}
		if x, ok := intScalarValue(a); ok {
			return float64(x) == float64(y)
		}
		return false
	}
	return false
}

// valueSequence views any slice or array (except []byte, which reads as a scalar
// blob) as []any without copying element values.
func valueSequence(v any) ([]any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case []any:
		return x, true
	case string, []byte:
		return nil, false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = rv.Index(i).Interface()
		}
		return out, true
	}
	return nil, false
}

// valueStringMap views any string-keyed map as map[string]any.
func valueStringMap(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	out := make(map[string]any, rv.Len())
	for _, key := range rv.MapKeys() {
		out[key.String()] = rv.MapIndex(key).Interface()
	}
	return out, true
}

func hasAny(container, needles any) bool {
	switch xs := needles.(type) {
	case []any:
		for _, x := range xs {
			if contains(container, x) {
				return true
			}
		}
		return false
	case []string:
		for _, x := range xs {
			if contains(container, x) {
				return true
			}
		}
		return false
	}
	rv := reflect.ValueOf(needles)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return false
	}
	for i := 0; i < rv.Len(); i++ {
		if contains(container, rv.Index(i).Interface()) {
			return true
		}
	}
	return false
}

func hasAll(container, needles any) bool {
	switch xs := needles.(type) {
	case []any:
		for _, x := range xs {
			if !contains(container, x) {
				return false
			}
		}
		return true
	case []string:
		for _, x := range xs {
			if !contains(container, x) {
				return false
			}
		}
		return true
	}
	rv := reflect.ValueOf(needles)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return false
	}
	for i := 0; i < rv.Len(); i++ {
		if !contains(container, rv.Index(i).Interface()) {
			return false
		}
	}
	return true
}

func length(v any) int {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map, reflect.String:
		return rv.Len()
	default:
		return 0
	}
}

func isEmpty(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	case int:
		return x == 0
	case int64:
		return x == 0
	case float64:
		return x == 0
	case float32:
		return x == 0
	}
	return false
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case nil:
		return false
	case string:
		return x != ""
	case int, int64, float64, float32:
		f, _ := num(x)
		return f != 0
	default:
		return true
	}
}

// compare returns the ordering of a and b, and false if they are not
// comparable (e.g. nil, or mismatched non-numeric/non-string types).
// Callers must treat a false ok as "the comparison does not hold" rather
// than falling back to string comparison, which previously let a nil
// operand compare as greater than any number.
func likeToRegex(pattern string, caseInsensitive bool) string {
	var sb strings.Builder
	sb.WriteString("(?s)")
	if caseInsensitive {
		sb.WriteString("(?i)")
	}
	sb.WriteString("^")
	escaped := false
	for _, r := range pattern {
		if escaped {
			sb.WriteString(regexp.QuoteMeta(string(r)))
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '%' {
			sb.WriteString(".*")
			continue
		}
		if r == '_' {
			sb.WriteString(".")
			continue
		}
		sb.WriteString(regexp.QuoteMeta(string(r)))
	}
	if escaped {
		sb.WriteString(regexp.QuoteMeta("\\"))
	}
	sb.WriteString("$")
	return sb.String()
}

// compileRegexCached compiles pattern through the bounded regex cache.
func compileRegexCached(pattern string) (*regexp.Regexp, error) {
	return compileRegexCachedAs(pattern, pattern)
}

func compileRegexCachedAs(key, pattern string) (*regexp.Regexp, error) {
	if cached, ok := regexCache.get(key); ok {
		return cached, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	return regexCache.put(key, re), nil
}

func evalLike(a, b any, caseInsensitive bool) (bool, error) {
	as := fmt.Sprint(a)
	bs := fmt.Sprint(b)
	key := "like:"
	if caseInsensitive {
		key = "ilike:"
	}
	key += bs
	re, err := compileRegexCachedAs(key, likeToRegex(bs, caseInsensitive))
	if err != nil {
		return false, err
	}
	return re.MatchString(as), nil
}

func toTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t.UTC(), true
	case *time.Time:
		if t != nil {
			return t.UTC(), true
		}
		return time.Time{}, false
	case string:
		t = strings.TrimSpace(t)
		if len(t) < 4 {
			return time.Time{}, false
		}
		if t[0] < '0' || t[0] > '9' {
			return time.Time{}, false
		}
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
			"2006-01-02 15:04",
			"2006-01-02",
			"2006/01/02",
			"15:04:05",
			"15:04",
		}
		for _, layout := range layouts {
			if parsed, err := time.Parse(layout, t); err == nil {
				return parsed.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

func compare(a, b any) (int, bool) {
	af, aok := num(a)
	bf, bok := num(b)
	if aok && bok {
		if af < bf {
			return -1, true
		}
		if af > bf {
			return 1, true
		}
		return 0, true
	}
	_, aIsTime := a.(time.Time)
	if !aIsTime {
		_, aIsTime = a.(*time.Time)
	}
	_, bIsTime := b.(time.Time)
	if !bIsTime {
		_, bIsTime = b.(*time.Time)
	}
	if aIsTime || bIsTime {
		if at, okA := toTime(a); okA {
			if bt, okB := toTime(b); okB {
				if at.Before(bt) {
					return -1, true
				}
				if at.After(bt) {
					return 1, true
				}
				return 0, true
			}
		}
	}
	as, aIsStr := a.(string)
	bs, bIsStr := b.(string)
	if aIsStr && bIsStr {
		return strings.Compare(as, bs), true
	}
	return 0, false
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case float32:
		return float64(x), true
	default:
		return 0, false
	}
}

func typeAndString(v any) string {
	switch x := v.(type) {
	case nil:
		return "nil"
	case string:
		return "str:" + x
	case int:
		return "int:" + intToStr(x)
	case int64:
		return "int64:" + intToStr(int(x))
	case float64:
		return "float64:" + floatToStr(x)
	case bool:
		if x {
			return "bool:true"
		}
		return "bool:false"
	default:
		return fmt.Sprintf("%T:%v", v, v)
	}
}

func intToStr(x int) string {
	var buf [20]byte
	i := len(buf)
	neg := x < 0
	if neg {
		x = -x
	}
	for {
		i--
		buf[i] = byte('0' + x%10)
		x /= 10
		if x == 0 {
			break
		}
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func floatToStr(f float64) string {
	var buf [32]byte
	i := len(buf)
	if f < 0 {
		i--
		buf[i] = '-'
		f = -f
	}
	intPart := int64(f)
	fracPart := f - float64(intPart)
	for {
		i--
		buf[i] = byte('0' + intPart%10)
		intPart /= 10
		if intPart == 0 {
			break
		}
	}
	if fracPart > 0 {
		i--
		buf[i] = '.'
		for j := 0; j < 6; j++ {
			fracPart *= 10
			digit := int(fracPart)
			i--
			buf[i] = byte('0' + digit)
			fracPart -= float64(digit)
		}
	}
	return string(buf[i:])
}

func intScalarValue(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		i := int(x)
		return i, float64(i) == x
	case float32:
		i := int(x)
		return i, float32(i) == x
	default:
		return 0, false
	}
}

func (e *exprParser) collectRef(first token) string {
	if e.peek().kind != tokDot {
		return first.text
	}
	var b strings.Builder
	b.WriteString(first.text)
	for e.peek().kind == tokDot && e.peekN(1).kind == tokIdent {
		e.next()
		b.WriteByte('.')
		b.WriteString(e.next().text)
	}
	return b.String()
}

func (e *exprParser) lookupRef(first token) any {
	cur := lookupPart(e.vars, first.text)
	for e.peek().kind == tokDot && e.peekN(1).kind == tokIdent {
		e.next()
		cur = lookupPart(cur, e.next().text)
	}
	return cur
}

func (e *exprParser) isTimeNow(first token) bool {
	if first.text != "time" || e.peek().kind != tokDot || e.peekN(1).text != "now" {
		return false
	}
	e.next()
	e.next()
	return true
}

func (e *exprParser) isDottedCall() bool {
	i := e.pos
	for i+1 < len(e.toks) && e.toks[i].kind == tokDot && e.toks[i+1].kind == tokIdent {
		i += 2
	}
	return i < len(e.toks) && e.toks[i].kind == tokLParen
}

func (e *exprParser) next() token {
	t := e.peek()
	if e.pos < len(e.toks) {
		e.pos++
	}
	return t
}

func (e *exprParser) peek() token {
	if e.pos >= len(e.toks) {
		return token{kind: tokEOF}
	}
	return e.toks[e.pos]
}

func (e *exprParser) peekN(n int) token {
	i := e.pos + n
	if i >= len(e.toks) {
		return token{kind: tokEOF}
	}
	return e.toks[i]
}
