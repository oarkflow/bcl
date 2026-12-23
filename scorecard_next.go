package bcl

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Scorecard is a compiled credit/risk-style scorecard (roadmap §9.2):
// a base score, characteristics that contribute points, an optional clamp,
// and bands mapping the final score to an effect.
//
// Semantics, defined once here:
//   - Each characteristic contributes the points of its FIRST matching
//     `when` row; `when _` (or `else`) is the catch-all row.
//   - Points are already weighted by the author: score = clamp(base +
//     Σ points). The declared `weight` is reported for explanation and
//     calibration tooling; it is NOT multiplied into points, so authoring
//     `weight 0.35` with `+120` contributes exactly +120.
//   - Bands are tested in declaration order; the first matching band wins.
//   - A characteristic with no matching row contributes 0 and is reported
//     with Matched=false plus a warning, never silently.
//   - Reason codes come from row/characteristic `reason_code` declarations
//     and are reported in characteristic order, de-duplicated. They are the
//     adverse-action reasons: declare them on the rows that lose points.
type Scorecard struct {
	ID              string                    `json:"id"`
	Base            float64                   `json:"base"`
	HasClamp        bool                      `json:"has_clamp,omitempty"`
	ClampMin        float64                   `json:"clamp_min,omitempty"`
	ClampMax        float64                   `json:"clamp_max,omitempty"`
	DefaultEffect   string                    `json:"default_effect,omitempty"`
	Characteristics []ScorecardCharacteristic `json:"characteristics"`
	Bands           []ScorecardBand           `json:"bands,omitempty"`
}

// ScorecardCharacteristic is one scored attribute of a Scorecard.
type ScorecardCharacteristic struct {
	Name       string         `json:"name"`
	Weight     float64        `json:"weight,omitempty"`
	HasWeight  bool           `json:"has_weight,omitempty"`
	ReasonCode string         `json:"reason_code,omitempty"`
	Rows       []ScorecardRow `json:"rows"`
	Span       Span           `json:"span,omitempty"`
}

// ScorecardRow is one `when <condition> => <points>` line. Condition "_"
// is the catch-all.
type ScorecardRow struct {
	Condition  string  `json:"condition"`
	Points     float64 `json:"points"`
	ReasonCode string  `json:"reason_code,omitempty"`
}

// ScorecardBand maps a score range to an effect. Operator is one of
// ">=", ">", "<=", "<", "between" (Threshold..Max), or "_" (catch-all).
type ScorecardBand struct {
	Operator  string  `json:"operator"`
	Threshold float64 `json:"threshold,omitempty"`
	Max       float64 `json:"max,omitempty"`
	Effect    string  `json:"effect"`
}

// ScorecardCharacteristicResult explains one characteristic's contribution.
type ScorecardCharacteristicResult struct {
	Name       string  `json:"name"`
	Points     float64 `json:"points"`
	Weight     float64 `json:"weight,omitempty"`
	Matched    bool    `json:"matched"`
	Condition  string  `json:"condition,omitempty"`
	ReasonCode string  `json:"reason_code,omitempty"`
}

// ScorecardResult is the outcome of Scorecard.Evaluate.
type ScorecardResult struct {
	ScorecardID     string                          `json:"scorecard_id"`
	Score           float64                         `json:"score"`     // after clamp
	RawScore        float64                         `json:"raw_score"` // before clamp
	Base            float64                         `json:"base"`
	Clamped         bool                            `json:"clamped,omitempty"`
	Band            string                          `json:"band,omitempty"` // matched band effect
	Effect          string                          `json:"effect"`         // band effect, else DefaultEffect
	Characteristics []ScorecardCharacteristicResult `json:"characteristics"`
	ReasonCodes     []string                        `json:"reason_codes,omitempty"`
	Warnings        []string                        `json:"warnings,omitempty"`
}

// ParseScorecard parses the first scorecard block in src:
//
//	scorecard "credit_score" {
//	  base 300
//	  clamp 300..850
//	  characteristic "payment_history" weight 0.35 {
//	    when customer.late_payments == 0 => +120
//	    when customer.late_payments <= 2 => +60
//	    when _ => -80 reason_code "LATE_PAYMENTS"
//	  }
//	  band {
//	    >= 750 => approve
//	    >= 650 => require_review
//	    _ => deny
//	  }
//	}
//
// The scorecard DSL is parsed directly from source because its row syntax
// (`when … => points`, `>= 750 => effect`, `clamp lo..hi`) is not part of
// the core block grammar; every condition is still validated with the
// expression compiler, and evaluation uses the normal expression evaluator.
func ParseScorecard(src []byte) (*Scorecard, error) {
	cards, err := ParseScorecards(src)
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		return nil, fmt.Errorf("no scorecard block found")
	}
	if len(cards) > 1 {
		return nil, fmt.Errorf("found %d scorecard blocks; use ParseScorecards", len(cards))
	}
	return cards[0], nil
}

// ParseScorecards parses every top-level scorecard block in src, in order.
func ParseScorecards(src []byte) ([]*Scorecard, error) {
	text := string(src)
	var out []*Scorecard
	seen := map[string]bool{}
	for i := 0; i < len(text); {
		idx := indexScorecardKeyword(text, i)
		if idx < 0 {
			break
		}
		card, next, err := parseScorecardAt(text, idx)
		if err != nil {
			return nil, err
		}
		if seen[card.ID] {
			return nil, fmt.Errorf("duplicate scorecard %q", card.ID)
		}
		seen[card.ID] = true
		out = append(out, card)
		i = next
	}
	return out, nil
}

// CompileScorecard builds a Scorecard from an already-parsed Document,
// for the AST-shaped variant (assignments and nested blocks). The exact
// row DSL of ParseScorecard does not survive core parsing, so documents
// authored in that syntax should use ParseScorecard on the source.
func CompileScorecard(doc *Document) (*Scorecard, error) {
	if doc == nil {
		return nil, fmt.Errorf("nil document")
	}
	var found *Block
	var walk func(nodes []Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			b, ok := n.(*Block)
			if !ok {
				continue
			}
			if b.Type == "scorecard" && found == nil {
				found = b
			}
			walk(b.Body)
		}
	}
	walk(doc.Items)
	if found == nil {
		return nil, fmt.Errorf("no scorecard block found")
	}
	return scorecardFromBlock(found)
}

// compileScorecardsFromDocument builds every AST-shaped scorecard block in
// a parsed document (the row DSL form needs CompileDecisionSource).
func compileScorecardsFromDocument(doc *Document) ([]*Scorecard, []Diagnostic) {
	if doc == nil {
		return nil, nil
	}
	var out []*Scorecard
	var diags []Diagnostic
	var walk func(nodes []Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			b, ok := n.(*Block)
			if !ok {
				continue
			}
			if b.Type == "scorecard" {
				card, err := scorecardFromBlock(b)
				if err != nil {
					diags = append(diags, Diagnostic{Severity: "error", Message: err.Error(), Span: b.Span})
				} else {
					out = append(out, card)
				}
				continue
			}
			walk(b.Body)
		}
	}
	walk(doc.Items)
	return out, diags
}

func scorecardFromBlock(found *Block) (*Scorecard, error) {
	card := &Scorecard{ID: found.ID}
	for _, n := range found.Body {
		switch x := n.(type) {
		case *Assignment:
			v := x.Value.ToInterface(false)
			switch x.Name {
			case "base":
				f, ok := scorecardNumber(v)
				if !ok {
					return nil, fmt.Errorf("scorecard %q: base must be a number", card.ID)
				}
				card.Base = f
			case "clamp_min":
				f, _ := scorecardNumber(v)
				card.ClampMin, card.HasClamp = f, true
			case "clamp_max":
				f, _ := scorecardNumber(v)
				card.ClampMax, card.HasClamp = f, true
			case "default", "default_effect":
				card.DefaultEffect = fmt.Sprint(v)
			}
		case *Block:
			switch x.Type {
			case "characteristic":
				ch, err := scorecardCharacteristicFromBlock(x)
				if err != nil {
					return nil, err
				}
				card.Characteristics = append(card.Characteristics, ch)
			case "band", "bands":
				for _, bn := range x.Body {
					a, ok := bn.(*Assignment)
					if !ok {
						continue
					}
					// AST form: `approve 750` means score >= 750.
					if f, ok := scorecardNumber(a.Value.ToInterface(false)); ok {
						card.Bands = append(card.Bands, ScorecardBand{Operator: ">=", Threshold: f, Effect: a.Name})
					}
				}
			}
		}
	}
	if err := card.validate(); err != nil {
		return nil, err
	}
	return card, nil
}

func scorecardCharacteristicFromBlock(b *Block) (ScorecardCharacteristic, error) {
	ch := ScorecardCharacteristic{Name: b.ID, Span: b.Span}
	for _, n := range b.Body {
		a, ok := n.(*Assignment)
		if !ok {
			continue
		}
		switch a.Name {
		case "weight":
			if f, ok := scorecardNumber(a.Value.ToInterface(false)); ok {
				ch.Weight, ch.HasWeight = f, true
			}
		case "reason_code":
			ch.ReasonCode = fmt.Sprint(a.Value.ToInterface(false))
		case "when", "else":
			raw := ""
			if e, ok := a.Value.(*Expr); ok {
				raw = e.Raw
			} else {
				raw = fmt.Sprint(a.Value.ToInterface(false))
			}
			row, err := parseScorecardRowText(raw, a.Name == "else")
			if err != nil {
				return ch, fmt.Errorf("characteristic %q: %w", ch.Name, err)
			}
			ch.Rows = append(ch.Rows, row)
		}
	}
	return ch, nil
}

func (s *Scorecard) validate() error {
	if s == nil {
		return fmt.Errorf("nil scorecard")
	}
	if s.ID == "" {
		return fmt.Errorf("scorecard requires an id")
	}
	if len(s.Characteristics) == 0 {
		return fmt.Errorf("scorecard %q has no characteristics", s.ID)
	}
	if s.HasClamp && s.ClampMin > s.ClampMax {
		return fmt.Errorf("scorecard %q: clamp min %v exceeds max %v", s.ID, s.ClampMin, s.ClampMax)
	}
	seen := map[string]bool{}
	for _, ch := range s.Characteristics {
		if ch.Name == "" {
			return fmt.Errorf("scorecard %q: characteristic requires a name", s.ID)
		}
		if seen[ch.Name] {
			return fmt.Errorf("scorecard %q: duplicate characteristic %q", s.ID, ch.Name)
		}
		seen[ch.Name] = true
		if ch.HasWeight && (ch.Weight < 0 || math.IsNaN(ch.Weight)) {
			return fmt.Errorf("scorecard %q characteristic %q: weight must be >= 0", s.ID, ch.Name)
		}
		if len(ch.Rows) == 0 {
			return fmt.Errorf("scorecard %q characteristic %q has no rows", s.ID, ch.Name)
		}
		for i, row := range ch.Rows {
			if row.Condition == "" {
				return fmt.Errorf("scorecard %q characteristic %q row %d: empty condition", s.ID, ch.Name, i+1)
			}
			if row.Condition == "_" && i != len(ch.Rows)-1 {
				return fmt.Errorf("scorecard %q characteristic %q: catch-all row must be last", s.ID, ch.Name)
			}
			if row.Condition != "_" {
				if _, err := CompileExpression(row.Condition); err != nil {
					return fmt.Errorf("scorecard %q characteristic %q row %d: %w", s.ID, ch.Name, i+1, err)
				}
			}
		}
	}
	for i, band := range s.Bands {
		if band.Effect == "" {
			return fmt.Errorf("scorecard %q band %d: empty effect", s.ID, i+1)
		}
		if band.Operator == "_" && i != len(s.Bands)-1 {
			return fmt.Errorf("scorecard %q: catch-all band must be last", s.ID)
		}
	}
	return nil
}

// Evaluate scores input against the scorecard. Input is the usual nested
// fact map; conditions reference it by path (customer.late_payments).
func (s *Scorecard) Evaluate(input map[string]any) (*ScorecardResult, error) {
	return s.EvaluateWithOptions(input, nil)
}

// EvaluateWithOptions is Evaluate with explicit expression options
// (capabilities, host functions, clock). StrictFunctions is forced on so
// an unknown function in a condition is an error, not a silent pass.
func (s *Scorecard) EvaluateWithOptions(input map[string]any, opts *EvalOptions) (*ScorecardResult, error) {
	return s.evaluateWithState(input, opts, nil)
}

func (s *Scorecard) evaluateWithState(input map[string]any, opts *EvalOptions, state *decisionProgramState) (*ScorecardResult, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if input == nil {
		input = map[string]any{}
	}
	evalOpts := EvalOptions{StrictFunctions: true, Variables: input}
	if opts != nil {
		evalOpts = *opts
		evalOpts.StrictFunctions = true
		evalOpts.Variables = input
	}
	result := &ScorecardResult{ScorecardID: s.ID, Base: s.Base}
	score := s.Base
	seenCodes := map[string]bool{}
	for _, ch := range s.Characteristics {
		cr := ScorecardCharacteristicResult{Name: ch.Name, Weight: ch.Weight}
		for _, row := range ch.Rows {
			matched := row.Condition == "_"
			if !matched {
				var v any
				var err error
				if prog := state.compiledCondition(row.Condition); prog != nil {
					v, err = prog.Eval(input, &evalOpts)
				} else {
					v, err = EvalExpr(row.Condition, &evalOpts)
				}
				if err != nil {
					return nil, fmt.Errorf("scorecard %q characteristic %q condition %q: %w", s.ID, ch.Name, row.Condition, err)
				}
				b, ok := v.(bool)
				if !ok {
					return nil, fmt.Errorf("scorecard %q characteristic %q condition %q returned %T, want bool", s.ID, ch.Name, row.Condition, v)
				}
				matched = b
			}
			if matched {
				cr.Matched = true
				cr.Points = row.Points
				cr.Condition = row.Condition
				cr.ReasonCode = row.ReasonCode
				if cr.ReasonCode == "" {
					cr.ReasonCode = ch.ReasonCode
				}
				break
			}
		}
		if !cr.Matched {
			result.Warnings = append(result.Warnings, fmt.Sprintf("characteristic %q matched no row; contributed 0", ch.Name))
		}
		score += cr.Points
		if cr.ReasonCode != "" && !seenCodes[cr.ReasonCode] {
			seenCodes[cr.ReasonCode] = true
			result.ReasonCodes = append(result.ReasonCodes, cr.ReasonCode)
		}
		result.Characteristics = append(result.Characteristics, cr)
	}
	result.RawScore = score
	if s.HasClamp {
		clamped := math.Min(math.Max(score, s.ClampMin), s.ClampMax)
		result.Clamped = clamped != score
		score = clamped
	}
	result.Score = score
	for _, band := range s.Bands {
		if band.matches(score) {
			result.Band = band.Effect
			break
		}
	}
	result.Effect = result.Band
	if result.Effect == "" {
		result.Effect = s.DefaultEffect
	}
	if len(s.Bands) > 0 && result.Band == "" && s.DefaultEffect == "" {
		return nil, fmt.Errorf("scorecard %q: score %v matched no band and no default effect is declared", s.ID, score)
	}
	return result, nil
}

func (b ScorecardBand) matches(score float64) bool {
	switch b.Operator {
	case "_":
		return true
	case ">=":
		return score >= b.Threshold
	case ">":
		return score > b.Threshold
	case "<=":
		return score <= b.Threshold
	case "<":
		return score < b.Threshold
	case "between":
		return score >= b.Threshold && score <= b.Max
	}
	return false
}

func scorecardNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.ReplaceAll(n, "_", ""), 64)
		return f, err == nil
	}
	return 0, false
}

// --- source parsing -------------------------------------------------------

func indexScorecardKeyword(text string, from int) int {
	for i := from; i+len("scorecard") <= len(text); i++ {
		if text[i:i+len("scorecard")] != "scorecard" {
			continue
		}
		if i > 0 && isScorecardIdentByte(text[i-1]) {
			continue
		}
		rest := strings.TrimSpace(text[i+len("scorecard"):])
		if strings.HasPrefix(rest, "\"") || strings.HasPrefix(rest, "'") {
			return i
		}
	}
	return -1
}

func isScorecardIdentByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// parseScorecardAt parses one scorecard block starting at the keyword and
// returns the index just past its closing brace.
func parseScorecardAt(text string, start int) (*Scorecard, int, error) {
	p := &scorecardParser{text: text, pos: start + len("scorecard")}
	p.skipSpace()
	id, err := p.readStringOrIdent()
	if err != nil {
		return nil, 0, fmt.Errorf("scorecard: %w", err)
	}
	p.skipSpace()
	body, err := p.readBraced()
	if err != nil {
		return nil, 0, fmt.Errorf("scorecard %q: %w", id, err)
	}
	card := &Scorecard{ID: id}
	if err := parseScorecardBody(card, body); err != nil {
		return nil, 0, err
	}
	if err := card.validate(); err != nil {
		return nil, 0, err
	}
	return card, p.pos, nil
}

func parseScorecardBody(card *Scorecard, body string) error {
	p := &scorecardParser{text: body}
	for {
		p.skipSpace()
		if p.pos >= len(p.text) {
			return nil
		}
		word := p.readWord()
		switch word {
		case "base":
			f, err := p.readNumber()
			if err != nil {
				return fmt.Errorf("scorecard %q base: %w", card.ID, err)
			}
			card.Base = f
		case "clamp":
			p.skipSpace()
			rest := p.text[p.pos:]
			// clamp lo..hi  |  clamp lo hi  |  clamp { min lo max hi }
			if strings.HasPrefix(rest, "{") {
				inner, err := p.readBraced()
				if err != nil {
					return err
				}
				ip := &scorecardParser{text: inner}
				for {
					ip.skipSpace()
					if ip.pos >= len(ip.text) {
						break
					}
					switch ip.readWord() {
					case "min":
						card.ClampMin, err = ip.readNumber()
					case "max":
						card.ClampMax, err = ip.readNumber()
					default:
						return fmt.Errorf("scorecard %q clamp: expected min/max", card.ID)
					}
					if err != nil {
						return err
					}
				}
				card.HasClamp = true
				continue
			}
			lo, err := p.readNumber()
			if err != nil {
				return fmt.Errorf("scorecard %q clamp: %w", card.ID, err)
			}
			p.skipSpace()
			if strings.HasPrefix(p.text[p.pos:], "..") {
				p.pos += 2
			}
			hi, err := p.readNumber()
			if err != nil {
				return fmt.Errorf("scorecard %q clamp: %w", card.ID, err)
			}
			card.ClampMin, card.ClampMax, card.HasClamp = lo, hi, true
		case "clamp_min":
			f, err := p.readNumber()
			if err != nil {
				return err
			}
			card.ClampMin, card.HasClamp = f, true
		case "clamp_max":
			f, err := p.readNumber()
			if err != nil {
				return err
			}
			card.ClampMax, card.HasClamp = f, true
		case "default", "default_effect":
			effect, err := p.readStringOrIdent()
			if err != nil {
				return err
			}
			card.DefaultEffect = effect
		case "characteristic":
			ch, err := parseScorecardCharacteristic(p)
			if err != nil {
				return fmt.Errorf("scorecard %q: %w", card.ID, err)
			}
			card.Characteristics = append(card.Characteristics, ch)
		case "band", "bands":
			p.skipSpace()
			inner, err := p.readBraced()
			if err != nil {
				return fmt.Errorf("scorecard %q band: %w", card.ID, err)
			}
			bands, err := parseScorecardBands(inner)
			if err != nil {
				return fmt.Errorf("scorecard %q: %w", card.ID, err)
			}
			card.Bands = append(card.Bands, bands...)
		case "":
			return fmt.Errorf("scorecard %q: unexpected character %q", card.ID, string(body[p.pos]))
		default:
			return fmt.Errorf("scorecard %q: unknown statement %q (want base, clamp, characteristic, band, default)", card.ID, word)
		}
	}
}

func parseScorecardCharacteristic(p *scorecardParser) (ScorecardCharacteristic, error) {
	var ch ScorecardCharacteristic
	p.skipSpace()
	name, err := p.readStringOrIdent()
	if err != nil {
		return ch, err
	}
	ch.Name = name
	// Header attributes until '{': weight <num>, reason_code "X".
	for {
		p.skipSpace()
		if p.pos < len(p.text) && p.text[p.pos] == '{' {
			break
		}
		switch p.readWord() {
		case "weight":
			f, err := p.readNumber()
			if err != nil {
				return ch, fmt.Errorf("characteristic %q weight: %w", name, err)
			}
			ch.Weight, ch.HasWeight = f, true
		case "reason_code":
			code, err := p.readStringOrIdent()
			if err != nil {
				return ch, err
			}
			ch.ReasonCode = code
		default:
			return ch, fmt.Errorf("characteristic %q: expected weight, reason_code or {", name)
		}
	}
	inner, err := p.readBraced()
	if err != nil {
		return ch, fmt.Errorf("characteristic %q: %w", name, err)
	}
	for _, line := range scorecardRowStatements(inner) {
		row, err := parseScorecardRowText(line, false)
		if err != nil {
			return ch, fmt.Errorf("characteristic %q: %w", name, err)
		}
		ch.Rows = append(ch.Rows, row)
	}
	return ch, nil
}

// parseScorecardRowText parses `when <cond> => <points> [reason_code "X"]`,
// `else => <points>`, or a bare `<cond> => <points>` (AST form).
func parseScorecardRowText(line string, forceElse bool) (ScorecardRow, error) {
	var row ScorecardRow
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ";"))
	if forceElse {
		text = "when _ => " + strings.TrimPrefix(text, "=>")
	}
	// Find the arrow whose right side starts with a signed number; a
	// condition may itself contain => (lambda/match), so scan candidates.
	arrow := -1
	for i := 0; i+1 < len(text); i++ {
		if text[i] == '=' && text[i+1] == '>' {
			rest := strings.TrimSpace(text[i+2:])
			if rest != "" && (rest[0] == '+' || rest[0] == '-' || rest[0] >= '0' && rest[0] <= '9') {
				arrow = i
				break
			}
		}
	}
	if arrow < 0 {
		return row, fmt.Errorf("row %q: expected `when <condition> => <points>`", line)
	}
	cond := strings.TrimSpace(text[:arrow])
	cond = strings.TrimSpace(strings.TrimPrefix(cond, "when"))
	if cond == "else" || cond == "_" {
		cond = "_"
	}
	cond = strings.TrimSpace(cond)
	if strings.HasPrefix(cond, "{") && strings.HasSuffix(cond, "}") {
		cond = strings.TrimSpace(cond[1 : len(cond)-1])
	}
	row.Condition = cond
	rest := strings.TrimSpace(text[arrow+2:])
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return row, fmt.Errorf("row %q: missing points", line)
	}
	points, err := strconv.ParseFloat(strings.ReplaceAll(fields[0], "_", ""), 64)
	if err != nil {
		return row, fmt.Errorf("row %q: points %q is not a number", line, fields[0])
	}
	row.Points = points
	// Optional trailing: reason_code "X" | reason_code X
	if idx := strings.Index(rest, "reason_code"); idx >= 0 {
		tail := strings.TrimSpace(rest[idx+len("reason_code"):])
		tail = strings.TrimSpace(strings.TrimPrefix(tail, "="))
		if tail != "" {
			tok := strings.Fields(tail)[0]
			if unq, err := strconv.Unquote(tok); err == nil {
				row.ReasonCode = unq
			} else {
				row.ReasonCode = strings.Trim(tok, `"'`)
			}
		}
	}
	return row, nil
}

func parseScorecardBands(inner string) ([]ScorecardBand, error) {
	var bands []ScorecardBand
	// Expand single-line band rows: `>= 750 => approve _ => deny`.
	var lines []string
	for _, stmt := range scorecardStatements(inner) {
		for strings.Count(stmt, "=>") > 1 {
			arrow := strings.Index(stmt, "=>")
			rest := strings.TrimSpace(stmt[arrow+2:])
			effect := strings.Fields(rest)[0]
			cut := strings.Index(stmt[arrow+2:], effect) + arrow + 2 + len(effect)
			lines = append(lines, strings.TrimSpace(stmt[:cut]))
			stmt = strings.TrimSpace(stmt[cut:])
		}
		lines = append(lines, stmt)
	}
	for _, line := range lines {
		text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ";"))
		arrow := strings.LastIndex(text, "=>")
		if arrow < 0 {
			return nil, fmt.Errorf("band %q: expected `<comparison> => <effect>`", line)
		}
		lhs := strings.TrimSpace(text[:arrow])
		effect := strings.TrimSpace(text[arrow+2:])
		if unq, err := strconv.Unquote(effect); err == nil {
			effect = unq
		}
		effect = strings.Fields(effect)[0]
		band := ScorecardBand{Effect: effect}
		switch {
		case lhs == "_" || lhs == "else":
			band.Operator = "_"
		case strings.Contains(lhs, ".."):
			parts := strings.SplitN(lhs, "..", 2)
			lo, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			hi, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("band %q: invalid range", line)
			}
			band.Operator, band.Threshold, band.Max = "between", lo, hi
		default:
			matched := false
			for _, op := range []string{">=", "<=", ">", "<"} {
				if strings.HasPrefix(lhs, op) {
					f, err := strconv.ParseFloat(strings.TrimSpace(lhs[len(op):]), 64)
					if err != nil {
						return nil, fmt.Errorf("band %q: invalid threshold", line)
					}
					band.Operator, band.Threshold = op, f
					matched = true
					break
				}
			}
			if !matched {
				return nil, fmt.Errorf("band %q: expected >=, >, <=, <, lo..hi or _", line)
			}
		}
		bands = append(bands, band)
	}
	if len(bands) == 0 {
		return nil, fmt.Errorf("band block has no rows")
	}
	return bands, nil
}

// scorecardRowStatements splits characteristic rows, which may share one
// line: `when a => +1 when _ => -1`. Rows start at a depth-zero `when` or
// `else` keyword; everything before the first row must be blank/comment.
func scorecardRowStatements(body string) []string {
	var starts []int
	depth := 0
	inString := byte(0)
	for i := 0; i < len(body); i++ {
		c := body[i]
		if inString != 0 {
			if c == '\\' {
				i++
			} else if c == inString {
				inString = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inString = c
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			depth--
		default:
			if depth != 0 || i > 0 && isScorecardIdentByte(body[i-1]) {
				continue
			}
			for _, kw := range []string{"when", "else"} {
				if strings.HasPrefix(body[i:], kw) {
					end := i + len(kw)
					if end >= len(body) || !isScorecardIdentByte(body[end]) {
						starts = append(starts, i)
					}
				}
			}
		}
	}
	if len(starts) == 0 {
		return scorecardStatements(body)
	}
	var out []string
	for i, start := range starts {
		end := len(body)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		if s := strings.TrimSpace(body[start:end]); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// scorecardStatements splits a block body into statements by newline or
// semicolon at brace depth zero, dropping blanks and comments.
func scorecardStatements(body string) []string {
	var out []string
	depth := 0
	start := 0
	inString := byte(0)
	flush := func(end int) {
		s := strings.TrimSpace(body[start:end])
		if s != "" && !strings.HasPrefix(s, "#") && !strings.HasPrefix(s, "//") {
			out = append(out, s)
		}
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if inString != 0 {
			if c == '\\' {
				i++
			} else if c == inString {
				inString = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inString = c
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			depth--
		case '\n', ';':
			if depth == 0 {
				flush(i)
				start = i + 1
			}
		}
	}
	flush(len(body))
	return out
}

type scorecardParser struct {
	text string
	pos  int
}

func (p *scorecardParser) skipSpace() {
	for p.pos < len(p.text) {
		c := p.text[p.pos]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' {
			p.pos++
			continue
		}
		if c == '#' || c == '/' && p.pos+1 < len(p.text) && p.text[p.pos+1] == '/' {
			for p.pos < len(p.text) && p.text[p.pos] != '\n' {
				p.pos++
			}
			continue
		}
		break
	}
}

func (p *scorecardParser) readWord() string {
	p.skipSpace()
	start := p.pos
	for p.pos < len(p.text) && isScorecardIdentByte(p.text[p.pos]) {
		p.pos++
	}
	return p.text[start:p.pos]
}

func (p *scorecardParser) readStringOrIdent() (string, error) {
	p.skipSpace()
	if p.pos >= len(p.text) {
		return "", fmt.Errorf("expected a string or identifier, found end of input")
	}
	if q := p.text[p.pos]; q == '"' || q == '\'' {
		start := p.pos
		p.pos++
		for p.pos < len(p.text) && p.text[p.pos] != q {
			if p.text[p.pos] == '\\' {
				p.pos++
			}
			p.pos++
		}
		if p.pos >= len(p.text) {
			return "", fmt.Errorf("unterminated string")
		}
		p.pos++
		raw := p.text[start:p.pos]
		if q == '"' {
			if unq, err := strconv.Unquote(raw); err == nil {
				return unq, nil
			}
		}
		return strings.Trim(raw, `"'`), nil
	}
	word := p.readWord()
	if word == "" {
		return "", fmt.Errorf("expected a string or identifier at %q", p.text[p.pos:])
	}
	// Allow hyphenated identifiers (require-review style ids/effects).
	for p.pos < len(p.text) && p.text[p.pos] == '-' && p.pos+1 < len(p.text) && isScorecardIdentByte(p.text[p.pos+1]) {
		p.pos++
		word += "-" + p.readWord()
	}
	return word, nil
}

func (p *scorecardParser) readNumber() (float64, error) {
	p.skipSpace()
	start := p.pos
	if p.pos < len(p.text) && (p.text[p.pos] == '+' || p.text[p.pos] == '-') {
		p.pos++
	}
	seenDigit := false
	for p.pos < len(p.text) {
		c := p.text[p.pos]
		if c >= '0' && c <= '9' || c == '_' {
			seenDigit = seenDigit || c >= '0' && c <= '9'
			p.pos++
			continue
		}
		// Decimal point only when followed by a digit, so `300..850`
		// reads as 300, then the range operator, then 850.
		if c == '.' && p.pos+1 < len(p.text) && p.text[p.pos+1] >= '0' && p.text[p.pos+1] <= '9' {
			p.pos++
			continue
		}
		break
	}
	if !seenDigit {
		return 0, fmt.Errorf("expected a number at %q", p.text[start:])
	}
	return strconv.ParseFloat(strings.ReplaceAll(p.text[start:p.pos], "_", ""), 64)
}

// readBraced consumes a `{ … }` group (pos must be at or before '{',
// after skipping space) and returns its inner text.
func (p *scorecardParser) readBraced() (string, error) {
	p.skipSpace()
	if p.pos >= len(p.text) || p.text[p.pos] != '{' {
		return "", fmt.Errorf("expected {")
	}
	p.pos++
	start := p.pos
	depth := 1
	inString := byte(0)
	for p.pos < len(p.text) {
		c := p.text[p.pos]
		if inString != 0 {
			if c == '\\' {
				p.pos++
			} else if c == inString {
				inString = 0
			}
			p.pos++
			continue
		}
		switch c {
		case '"', '\'':
			inString = c
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				inner := p.text[start:p.pos]
				p.pos++
				return inner, nil
			}
		}
		p.pos++
	}
	return "", fmt.Errorf("unterminated block")
}

// SortedScorecardIDs is a small deterministic-order helper for callers
// holding several scorecards.
func SortedScorecardIDs(cards []*Scorecard) []string {
	ids := make([]string, 0, len(cards))
	for _, c := range cards {
		if c != nil {
			ids = append(ids, c.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// extractScorecards removes top-level (and module-level) scorecard blocks
// from src, returning the parsed cards and a blanked copy of the source in
// which every scorecard byte except newlines is replaced by a space. Line
// and column positions of everything else are therefore unchanged, so
// diagnostics from parsing the remainder point at the original source.
// Scorecard-shaped text inside strings, comments, or nested blocks is left
// alone.
func extractScorecards(src []byte) ([]*Scorecard, []byte, error) {
	text := string(src)
	blanked := []byte(text)
	var cards []*Scorecard
	seen := map[string]bool{}
	depth := 0
	i := 0
	for i < len(text) {
		c := text[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			i = skipScorecardString(text, i)
			continue
		case c == '#' || (c == '/' && i+1 < len(text) && text[i+1] == '/'):
			for i < len(text) && text[i] != '\n' {
				i++
			}
			continue
		case c == '{':
			depth++
			i++
			continue
		case c == '}':
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if depth <= 1 && strings.HasPrefix(text[i:], "scorecard") &&
			(i == 0 || !isScorecardIdentByte(text[i-1])) &&
			indexScorecardKeyword(text, i) == i {
			card, next, err := parseScorecardAt(text, i)
			if err != nil {
				return nil, nil, err
			}
			if seen[card.ID] {
				return nil, nil, fmt.Errorf("duplicate scorecard %q", card.ID)
			}
			seen[card.ID] = true
			cards = append(cards, card)
			for j := i; j < next && j < len(blanked); j++ {
				if blanked[j] != '\n' {
					blanked[j] = ' '
				}
			}
			i = next
			continue
		}
		i++
	}
	return cards, blanked, nil
}

func skipScorecardString(text string, i int) int {
	quote := text[i]
	i++
	for i < len(text) {
		if text[i] == '\\' && quote != '`' {
			i += 2
			continue
		}
		if text[i] == quote {
			return i + 1
		}
		if text[i] == '\n' && quote != '`' {
			return i
		}
		i++
	}
	return i
}
