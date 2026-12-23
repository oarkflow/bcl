package main

import (
	"strings"

	"github.com/oarkflow/bcl"
)

// closeFile handles textDocument/didClose: the editor no longer owns the
// buffer, so drop the in-memory text, its analysis, pending debounce timer
// and dependency edges, and clear its diagnostics. Without this, closed
// documents leak memory and keep publishing stale diagnostics for a whole
// session. Files still imported by open documents are re-analyzed from disk
// when a dependent next asks.
func (s *server) closeFile(uri string) {
	s.mu.Lock()
	s.initMaps()
	if timer, ok := s.pending[uri]; ok {
		timer.Stop()
		delete(s.pending, uri)
	}
	delete(s.files, uri)
	delete(s.index, uri)
	delete(s.owners, uriPath(uri))
	for _, dep := range s.deps[uri] {
		importers := s.importers[dep]
		kept := importers[:0]
		for _, importer := range importers {
			if importer != uri {
				kept = append(kept, importer)
			}
		}
		if len(kept) == 0 {
			delete(s.importers, dep)
		} else {
			s.importers[dep] = kept
		}
	}
	delete(s.deps, uri)
	s.mu.Unlock()
	// Clear diagnostics for the closed document.
	s.notify("textDocument/publishDiagnostics", map[string]any{
		"uri":         uri,
		"diagnostics": []any{},
	})
}

// signatureHelp implements textDocument/signatureHelp for builtin and
// host-style function calls: it finds the innermost unclosed call before the
// cursor, counts top-level commas to pick the active parameter, and looks
// the signature up in the library completion catalog.
func (s *server) signatureHelp(uri string, pos position) any {
	text := s.fileText(uri)
	offset := offsetForPosition(text, pos)
	if offset > len(text) {
		offset = len(text)
	}
	name, activeParam, ok := enclosingCall(text[:offset])
	if !ok {
		return nil
	}
	for _, completion := range bcl.DefaultCompletions() {
		if completion.Label != name || completion.Kind != "function" {
			continue
		}
		label := completion.Detail
		if label == "" {
			label = name + "(...)"
		}
		params := signatureParams(label)
		if activeParam >= len(params) && len(params) > 0 {
			activeParam = len(params) - 1
		}
		paramInfos := make([]any, len(params))
		for i, param := range params {
			paramInfos[i] = map[string]any{"label": param}
		}
		signature := map[string]any{"label": label, "parameters": paramInfos}
		if completion.Documentation != "" {
			signature["documentation"] = map[string]any{
				"kind":  "markdown",
				"value": completion.Documentation,
			}
		}
		return map[string]any{
			"signatures":      []any{signature},
			"activeSignature": 0,
			"activeParameter": activeParam,
		}
	}
	// Unknown function: still show the call shape so the editor UI is stable.
	return map[string]any{
		"signatures": []any{
			map[string]any{"label": name + "(...)", "parameters": []any{}},
		},
		"activeSignature": 0,
		"activeParameter": activeParam,
	}
}

// enclosingCall scans backwards from the cursor for the innermost '(' that
// is not closed, then reads the dotted identifier before it.
func enclosingCall(prefix string) (string, int, bool) {
	depth := 0
	activeParam := 0
	inString := byte(0)
	// First pass forward to know string state is overkill; scan backwards
	// skipping quoted spans approximately by toggling on quote bytes.
	for i := len(prefix) - 1; i >= 0; i-- {
		c := prefix[i]
		if inString != 0 {
			if c == inString && (i == 0 || prefix[i-1] != '\\') {
				inString = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inString = c
		case ')', ']', '}':
			depth++
		case '(', '[', '{':
			if depth > 0 {
				depth--
				continue
			}
			if c != '(' {
				return "", 0, false
			}
			// Read identifier ending just before '('.
			end := i
			for end > 0 && (prefix[end-1] == ' ' || prefix[end-1] == '\t') {
				end--
			}
			start := end
			for start > 0 {
				r := prefix[start-1]
				if r == '_' || r == '.' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
					start--
					continue
				}
				break
			}
			if start == end {
				return "", 0, false
			}
			return prefix[start:end], activeParam, true
		case ',':
			if depth == 0 {
				activeParam++
			}
		case '\n':
			// Calls may span lines; keep scanning.
		}
	}
	return "", 0, false
}

func signatureParams(label string) []string {
	open := strings.Index(label, "(")
	closeIdx := strings.LastIndex(label, ")")
	if open < 0 || closeIdx <= open {
		return nil
	}
	inner := strings.TrimSpace(label[open+1 : closeIdx])
	if inner == "" {
		return nil
	}
	var params []string
	depth := 0
	start := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
		case ',':
			if depth == 0 {
				params = append(params, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	params = append(params, strings.TrimSpace(inner[start:]))
	return params
}

// offsetForPosition converts a zero-based LSP position to a byte offset,
// treating Character as a UTF-16 code-unit column as the protocol requires.
func offsetForPosition(text string, pos position) int {
	line := 0
	i := 0
	for i < len(text) && line < pos.Line {
		if text[i] == '\n' {
			line++
		}
		i++
	}
	col := 0
	for i < len(text) && col < pos.Character && text[i] != '\n' {
		// Advance one rune, counting UTF-16 units.
		size := 1
		units := 1
		switch {
		case text[i] >= 0xF0:
			size, units = 4, 2
		case text[i] >= 0xE0:
			size = 3
		case text[i] >= 0xC0:
			size = 2
		}
		if i+size > len(text) {
			size = len(text) - i
		}
		i += size
		col += units
	}
	return i
}
