package bcl

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type DiagnosticFormatOptions struct {
	SourceFiles  map[string][]byte
	ContextLines int
}

func FormatDiagnostics(diags []Diagnostic) string {
	return FormatDiagnosticsWithOptions(diags, DiagnosticFormatOptions{})
}

func FormatDiagnosticsWithOptions(diags []Diagnostic, opts DiagnosticFormatOptions) string {
	if len(diags) == 0 {
		return ""
	}
	if opts.ContextLines < 0 {
		opts.ContextLines = 0
	}
	cache := make(map[string][]byte, len(opts.SourceFiles))
	for k, v := range opts.SourceFiles {
		cache[k] = v
	}
	var b strings.Builder
	for i, d := range diags {
		if i > 0 {
			b.WriteByte('\n')
		}
		formatDiagnostic(&b, d, opts.ContextLines, cache)
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatDiagnostic(b *strings.Builder, d Diagnostic, contextLines int, cache map[string][]byte) {
	severity := d.Severity
	if severity == "" {
		severity = "error"
	}
	if d.Code != "" {
		fmt.Fprintf(b, "%s[%s]: %s\n", severity, d.Code, d.Message)
	} else {
		fmt.Fprintf(b, "%s: %s\n", severity, d.Message)
	}
	if d.Span.Start.Line <= 0 {
		if hint := diagnosticHintFor(d); hint != "" {
			fmt.Fprintf(b, "help: %s\n", hint)
		}
		return
	}
	file := d.Span.File
	if file == "" {
		file = "<input>"
	}
	fmt.Fprintf(b, " --> %s:%d:%d\n", file, d.Span.Start.Line, d.Span.Start.Column)
	source := diagnosticSource(file, cache)
	if len(source) > 0 {
		writeSourceExcerpt(b, source, d.Span, contextLines)
	}
	if hint := diagnosticHintFor(d); hint != "" {
		fmt.Fprintf(b, "help: %s\n", hint)
	}
}

func diagnosticSource(file string, cache map[string][]byte) []byte {
	if file == "" {
		return nil
	}
	if src, ok := cache[file]; ok {
		return src
	}
	if strings.HasPrefix(file, "<") && strings.HasSuffix(file, ">") {
		return nil
	}
	src, err := os.ReadFile(file)
	if err != nil {
		cache[file] = nil
		return nil
	}
	cache[file] = src
	return src
}

func writeSourceExcerpt(b *strings.Builder, source []byte, sp Span, contextLines int) {
	lines := bytes.Split(source, []byte{'\n'})
	line := sp.Start.Line
	if line <= 0 || line > len(lines) {
		return
	}
	start := line - contextLines
	if start < 1 {
		start = 1
	}
	end := line + contextLines
	if end > len(lines) {
		end = len(lines)
	}
	width := len(strconv.Itoa(end))
	pipePad := strings.Repeat(" ", width)
	fmt.Fprintf(b, "%s |\n", pipePad)
	for n := start; n <= end; n++ {
		text := string(lines[n-1])
		fmt.Fprintf(b, "%*d | %s\n", width, n, text)
		if n == line {
			col := sp.Start.Column
			if col < 1 {
				col = 1
			}
			length := sp.End.Column - sp.Start.Column
			if sp.End.Line != sp.Start.Line || length < 1 {
				length = 1
			}
			if length > 80 {
				length = 80
			}
			fmt.Fprintf(b, "%s | %s%s\n", pipePad, strings.Repeat(" ", col-1), strings.Repeat("^", length))
		}
	}
}

func diagnosticHint(msg string) string {
	_, hint := classifyDiagnostic(msg)
	return hint
}

// diagnosticHintFor prefers the hint registered for the diagnostic's code;
// message classification is only a fallback for uncoded diagnostics.
func diagnosticHintFor(d Diagnostic) string {
	if hint := hintForCode(d.Code); hint != "" {
		return hint
	}
	return diagnosticHint(d.Message)
}
