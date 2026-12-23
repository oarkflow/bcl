package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"

	"github.com/oarkflow/bcl"
)

// version is stamped by release builds with -ldflags "-X main.version=vX.Y.Z".
// Unstamped builds report the module version from build info, or "dev".
var version = "dev"

func cliVersion() string {
	if version != "dev" && version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				return "dev+" + s.Value[:12]
			}
		}
	}
	return "dev"
}

func runVersion(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(out).Encode(map[string]any{
			"name": "bcl", "version": cliVersion(), "go": runtime.Version(),
			"os": runtime.GOOS, "arch": runtime.GOARCH,
		})
	}
	_, err := fmt.Fprintf(out, "bcl %s (%s %s/%s)\n", cliVersion(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return err
}

// capabilityFlags are the explicit env/time grants for commands that compile
// or evaluate documents. Defaults preserve each command's historical behaviour
// (documented in usage and docs/cli.md); pass -allow-env=false or
// -allow-time=false to deny. The library default remains deny.
type capabilityFlags struct {
	allowEnv  *bool
	allowTime *bool
	explicit  map[string]bool
}

func addCapabilityFlags(fs *flag.FlagSet, envDefault, timeDefault bool) *capabilityFlags {
	c := &capabilityFlags{explicit: map[string]bool{}}
	c.allowEnv = fs.Bool("allow-env", envDefault, "allow env() access (pass -allow-env=false to deny)")
	c.allowTime = fs.Bool("allow-time", timeDefault, "allow wall-clock time access (pass -allow-time=false to deny)")
	return c
}

func (c *capabilityFlags) capture(fs *flag.FlagSet) {
	fs.Visit(func(f *flag.Flag) { c.explicit[f.Name] = true })
}

func (c *capabilityFlags) apply(opts *bcl.Options) {
	opts.AllowEnv = *c.allowEnv
	opts.AllowTime = *c.allowTime
}

// readSource reads a file argument, or stdin when the argument is "-".
func readSource(path string) ([]byte, string, error) {
	if path == "-" {
		data, err := io.ReadAll(os.Stdin)
		return data, "stdin.bcl", err
	}
	data, err := os.ReadFile(path)
	return data, path, err
}

func parseSourceArg(path string) (*bcl.Document, error) {
	data, name, err := readSource(path)
	if err != nil {
		return nil, err
	}
	return bcl.ParseFile(name, data)
}

func baseDirFor(path string) string {
	if path == "-" {
		return "."
	}
	return filepath.Dir(path)
}

type diagnosticsReport struct {
	Passed      bool             `json:"passed"`
	Diagnostics []bcl.Diagnostic `json:"diagnostics"`
}

func writeDiagnosticsJSON(out io.Writer, diags []bcl.Diagnostic) error {
	if diags == nil {
		diags = []bcl.Diagnostic{}
	}
	passed := true
	for _, d := range diags {
		if d.Severity == "error" {
			passed = false
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(diagnosticsReport{Passed: passed, Diagnostics: diags})
}

// runCheck is the CI gate: format check + validate + in-language tests for
// every BCL file under the given paths (default: current directory).
func runCheck(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	strict := fs.Bool("strict", false, "enable strict validation")
	caps := addCapabilityFlags(fs, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	caps.capture(fs)
	paths := fs.Args()
	if len(paths) == 0 {
		paths = []string{"."}
	}
	files, err := formatTargets(paths)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("check: no .bcl or .schema files found")
	}
	sort.Strings(files)
	failed := 0
	for _, file := range files {
		problems := checkOneFile(file, *strict, caps)
		if len(problems) == 0 {
			fmt.Fprintf(out, "ok %s\n", file)
			continue
		}
		failed++
		fmt.Fprintf(out, "FAIL %s\n", file)
		for _, p := range problems {
			fmt.Fprintf(out, "  %s\n", p)
		}
	}
	if failed > 0 {
		return fmt.Errorf("check failed for %d of %d file(s)", failed, len(files))
	}
	fmt.Fprintf(out, "check passed (%d file(s))\n", len(files))
	return nil
}

func checkOneFile(file string, strict bool, caps *capabilityFlags) []string {
	var problems []string
	src, err := os.ReadFile(file)
	if err != nil {
		return []string{err.Error()}
	}
	if formatted, err := bcl.Format(src); err != nil {
		problems = append(problems, "format: "+err.Error())
	} else if !bytes.Equal(src, formatted) {
		problems = append(problems, "format: file is not formatted (run: bcl fmt -w "+file+")")
	}
	doc, err := bcl.ParseFile(file, src)
	if err != nil {
		return append(problems, err.Error())
	}
	opts := &bcl.Options{Strict: strict, ResolveImports: true, ResolveModules: true, BaseDir: filepath.Dir(file)}
	caps.apply(opts)
	resolved, resolveDiags := bcl.ResolveDocument(doc, opts)
	diags := append(resolveDiags, bcl.Validate(resolved, opts)...)
	for _, d := range diags {
		if d.Severity == "error" {
			problems = append(problems, "validate: "+d.Message)
		}
	}
	if filepath.Ext(file) == ".bcl" {
		testOpts := &bcl.Options{BaseDir: filepath.Dir(file)}
		caps.apply(testOpts)
		result, err := bcl.TestFile(file, testOpts)
		if err != nil {
			problems = append(problems, "test: "+err.Error())
		} else if result != nil && !result.Passed {
			for _, t := range result.Tests {
				if !t.Passed {
					problems = append(problems, "test failed: "+t.Name)
				}
			}
		}
	}
	return problems
}

// runGet implements `bcl get <path> <file|->` and `bcl eval <path> <file|->`:
// compile the document and print the value at a dotted path.
func runGet(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profile := fs.String("profile", "", "active profile")
	jsonOut := fs.Bool("json", false, "emit JSON (always used for composite values)")
	caps := addCapabilityFlags(fs, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	caps.capture(fs)
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: bcl get [-profile name] [-json] <path> <file|->")
	}
	path, file := fs.Arg(0), fs.Arg(1)
	doc, err := parseSourceArg(file)
	if err != nil {
		return err
	}
	opts := &bcl.Options{Profile: *profile, ResolveImports: true, ResolveModules: true, BaseDir: baseDirFor(file)}
	caps.apply(opts)
	normalized, err := bcl.Compile(doc, opts)
	if err != nil {
		return err
	}
	value, ok := lookupPath(normalized, path)
	if !ok {
		return fmt.Errorf("get: path %q not found in %s", path, file)
	}
	if *jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"path": path, "value": value})
	}
	switch v := value.(type) {
	case string:
		_, err = fmt.Fprintln(out, v)
		return err
	case bool, int, int64, float64, json.Number:
		_, err = fmt.Fprintln(out, v)
		return err
	default:
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(data))
		return err
	}
}

// lookupPath resolves a dotted path against a compiled document: first the
// body map, then blocks (by type, then by id for labelled blocks), then
// constants/params. Numeric segments index into lists.
func lookupPath(n *bcl.Normalized, path string) (any, bool) {
	if n == nil || path == "" {
		return nil, false
	}
	segments := strings.Split(path, ".")
	if v, ok := lookupSegments(n.Body, segments); ok {
		return v, true
	}
	if v, ok := lookupSegments(n.Constants, segments); ok {
		return v, true
	}
	if v, ok := lookupSegments(n.Params, segments); ok {
		return v, true
	}
	// Blocks: server.workers, or rule.my-rule.priority for labelled blocks.
	for _, block := range n.Blocks {
		typ, _ := block["type"].(string)
		id, _ := block["id"].(string)
		if typ != segments[0] {
			continue
		}
		rest := segments[1:]
		if id != "" && len(rest) > 0 && rest[0] == id {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return block, true
		}
		if v, ok := lookupSegments(block, rest); ok {
			return v, true
		}
		if body, ok := block["body"]; ok {
			if v, ok := lookupSegments(body, rest); ok {
				return v, true
			}
		}
	}
	return nil, false
}

func lookupSegments(root any, segments []string) (any, bool) {
	current := root
	for _, seg := range segments {
		switch node := current.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return nil, false
			}
			current = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			current = node[i]
		case []map[string]any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			current = node[i]
		default:
			return nil, false
		}
	}
	return current, true
}

// diagnostic code catalog, mirroring codes.go in the library. Kept in the CLI
// so `bcl codes` works without a document; update both together.
type codeInfo struct {
	Code    string `json:"code"`
	Stage   string `json:"stage"`
	Meaning string `json:"meaning"`
}

var codeCatalog = []codeInfo{
	{"BCL0001", "syntax", "a statement did not start with a name, block, or declaration"},
	{"BCL0002", "syntax", "a field name was not followed by a value"},
	{"BCL0003", "syntax", "a string, heredoc, or block comment was never closed"},
	{"BCL0010", "syntax", "the document nests deeper than MaxNestingDepth (512)"},
	{"BCL0100", "references", "two declarations share a name"},
	{"BCL0101", "references", "a reference names something that is not declared"},
	{"BCL0102", "references", "a predicate reference has no matching predicate"},
	{"BCL0103", "references", "declarations reference each other in a cycle"},
	{"BCL0200", "schemas", "a schema requires a field the document omits"},
	{"BCL0201", "schemas", "a field is not declared by the block's schema"},
	{"BCL0202", "schemas", "a value does not match its declared type"},
	{"BCL0203", "schemas", "a value breaks a schema constraint such as min or pattern"},
	{"BCL0300", "expressions", "an expression does not compile"},
	{"BCL0301", "expressions", "a match expression can fall through with no case"},
	{"BCL0400", "capabilities", "the document needs a capability the caller did not grant"},
	{"BCL0401", "capabilities", "a required environment variable is not set"},
	{"BCL0402", "capabilities", "a host, path, or adapter is outside what the caller allows"},
	{"BCL0500", "modules", "a module declares neither a source nor an inline body"},
	{"BCL0501", "modules", "a module is not recorded in the lockfile"},
	{"BCL0502", "modules", "a fetched module does not match its recorded checksum"},
	{"BCL0503", "modules", "a module invocation does not satisfy its parameters"},
	{"BCL0504", "modules", "an imported path does not exist"},
	{"BCL0600", "decisions", "a decision uses an effect its schema does not declare"},
	{"BCL0601", "decisions", "a decision uses an unknown strategy or hit policy"},
	{"BCL0602", "decisions", "a decision declares the same rule twice"},
	{"BCL0603", "decisions", "rules disagree for equivalent conditions"},
	{"BCL0700", "hygiene", "the document declares no bcl version"},
	{"BCL0701", "hygiene", "a constant, set, or step is declared but never used"},
	{"BCL0702", "hygiene", "a declaration is marked deprecated"},
}

func isDiagnosticCode(s string) bool {
	if len(s) != 7 || !strings.HasPrefix(s, "BCL") {
		return false
	}
	for _, r := range s[3:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// runCodes implements `bcl codes [-json] [BCL0100]` and
// `bcl explain-code BCL0100`.
func runCodes(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("codes", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: bcl codes [-json] [BCL0100]")
	}
	if fs.NArg() == 1 {
		want := strings.ToUpper(fs.Arg(0))
		for _, c := range codeCatalog {
			if c.Code == want {
				if *jsonOut {
					return json.NewEncoder(out).Encode(c)
				}
				_, err := fmt.Fprintf(out, "%s (%s): %s\n", c.Code, c.Stage, c.Meaning)
				return err
			}
		}
		return fmt.Errorf("codes: unknown diagnostic code %q (try: bcl codes)", fs.Arg(0))
	}
	if *jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(codeCatalog)
	}
	for _, c := range codeCatalog {
		fmt.Fprintf(out, "%s  %-12s %s\n", c.Code, c.Stage, c.Meaning)
	}
	return nil
}

// runInit scaffolds a new BCL project: bcl.project + main.bcl (via
// bcl.InitProject), then a richer starter document and README.
func runInit(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: bcl init [directory]")
	}
	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	project, err := bcl.InitProject(dir)
	if err != nil {
		return err
	}
	entry := filepath.Join(project.Root, "main.bcl")
	starter := `bcl {
  version "1.0"
  strict true
}

server {
  address ":8080"
  workers 4
}

schema server {
  required address string
  optional workers int default 1 min 1 max 64
}

decision_table "example" {
  default deny
  hit_policy first

  row "allow-admin" {
    priority 10
    when { subject.role == "admin" }
    then { decision allow }
    reason "admins may proceed"
  }
}

test "admin is allowed" {
  decision "example"
  input {
    subject.role "admin"
  }
  expect {
    effect allow
    diagnostics none
  }
}
`
	if err := os.WriteFile(entry, []byte(starter), 0644); err != nil {
		return err
	}
	readme := filepath.Join(project.Root, "README.md")
	if _, err := os.Stat(readme); errors.Is(err, os.ErrNotExist) {
		content := "# BCL project\n\n```sh\nbcl check .\nbcl validate main.bcl\nbcl test main.bcl\nbcl get server.workers main.bcl\n```\n"
		if err := os.WriteFile(readme, []byte(content), 0644); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "created %s\nentrypoint: main.bcl\nnext: bcl check %s\n", project.Path, dir)
	return err
}
