package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/oarkflow/bcl"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "version", "--version", "-version":
		err = runVersion(os.Args[2:], os.Stdout)
	case "help", "--help", "-h":
		usage()
		return
	case "check":
		err = runCheck(os.Args[2:], os.Stdout)
	case "get", "eval":
		err = runGet(os.Args[2:], os.Stdout)
	case "convert":
		err = runConvert(os.Args[2:], os.Stdout)
	case "codes", "explain-code":
		err = runCodes(os.Args[2:], os.Stdout)
	case "init":
		err = runInit(os.Args[2:], os.Stdout)
	case "studio":
		err = runStudio(os.Args[2:])
	case "project":
		err = runProject(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	case "decision":
		err = runDecision(os.Args[2:])
	case "release":
		err = runRelease(os.Args[2:])
	case "fmt":
		err = runFmt(os.Args[2:])
	case "lint":
		err = runLint(os.Args[2:])
	case "validate":
		err = runValidate(os.Args[2:])
	case "compile":
		err = runCompile(os.Args[2:])
	case "domain":
		err = runDomain(os.Args[2:])
	case "explain":
		err = runExplain(os.Args[2:])
	case "simulate":
		err = runSimulate(os.Args[2:])
	case "test":
		err = runTest(os.Args[2:])
	case "export":
		err = runExport(os.Args[2:])
	case "codegen":
		err = runCodegen(os.Args[2:])
	case "docs":
		err = runDocs(os.Args[2:])
	case "migrate":
		err = runMigrate(os.Args[2:])
	case "modules":
		err = runModules(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		// `bcl <command> --help` is a success, not a failure: commands
		// using ContinueOnError surface flag.ErrHelp here.
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runFmt(args []string) error {
	fs := flag.NewFlagSet("fmt", flag.ExitOnError)
	write := fs.Bool("w", false, "write result to source file")
	list := fs.Bool("l", false, "list files whose formatting differs")
	check := fs.Bool("check", false, "exit nonzero and list files whose formatting differs (CI)")
	indent := fs.Int("indent", 2, "spaces per indent level")
	tabs := fs.Bool("tabs", false, "indent with tabs")
	canonical := fs.Bool("canonical", false, "rewrite from the AST (normalizes and sorts declarations, drops comments)")
	fs.Parse(args)
	// An explicit flag beats the project's .bclfmt; the file beats the defaults.
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	paths, err := formatTargets(fs.Args())
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("fmt requires at least one file or directory")
	}
	configs := map[string]bcl.FormatOptions{}
	differing := 0
	for _, path := range paths {
		src, _, err := readSource(path)
		if err != nil {
			return err
		}
		formatOpts, err := formatOptionsFor(path, configs, explicit, *indent, *tabs)
		if err != nil {
			return err
		}
		if err := rejectSwallowedForFmt(path, src); err != nil {
			return err
		}
		var out []byte
		if *canonical {
			out, err = bcl.Canonicalize(src)
		} else {
			out, err = bcl.FormatWithOptions(src, formatOpts)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		switch {
		case *check:
			if !bytes.Equal(src, out) {
				differing++
				fmt.Fprintln(os.Stdout, path)
			}
		case *list:
			if !bytes.Equal(src, out) {
				fmt.Fprintln(os.Stdout, path)
			}
		case *write && path == "-":
			return fmt.Errorf("fmt -w cannot write to stdin")
		case *write:
			if bytes.Equal(src, out) {
				continue
			}
			if err := os.WriteFile(path, out, 0644); err != nil {
				return err
			}
		default:
			os.Stdout.Write(out)
		}
	}
	if *check && differing > 0 {
		return fmt.Errorf("fmt --check: %d file(s) are not formatted", differing)
	}
	return nil
}

// formatOptionsFor resolves the formatting style for one file: the project's
// .bclfmt if there is one, with any flag the user actually typed overriding it.
// Results are cached per directory so a tree-wide format reads each config once.
func formatOptionsFor(path string, cache map[string]bcl.FormatOptions, explicit map[string]bool, indent int, tabs bool) (bcl.FormatOptions, error) {
	dir := filepath.Dir(path)
	opts, cached := cache[dir]
	if !cached {
		found, configPath, err := bcl.FindFormatConfig(dir)
		if err != nil {
			return bcl.FormatOptions{}, fmt.Errorf("%s: %w", configPath, err)
		}
		opts = found
		cache[dir] = opts
	}
	if explicit["indent"] || opts.IndentWidth == 0 && !opts.UseTabs {
		opts.IndentWidth = indent
	}
	if explicit["tabs"] {
		opts.UseTabs = tabs
	}
	return opts, nil
}

// formatTargets expands directory arguments into the BCL files beneath them so
// "bcl fmt -w ." formats a whole tree.
func formatTargets(args []string) ([]string, error) {
	var out []string
	for _, arg := range args {
		if !isDir(arg) {
			out = append(out, arg)
			continue
		}
		err := filepath.WalkDir(arg, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name != "." && (strings.HasPrefix(name, ".") || name == "node_modules") {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(path) {
			case ".bcl", ".schema":
				out = append(out, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func runLint(args []string) error {
	fs := flag.NewFlagSet("lint", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "emit JSON diagnostics")
	caps := addCapabilityFlags(fs, false, false)
	fs.Parse(args)
	caps.capture(fs)
	doc, err := oneDoc(fs.Args())
	if err != nil {
		return err
	}
	opts := &bcl.Options{BaseDir: baseDirFor(fs.Arg(0))}
	caps.apply(opts)
	diags := bcl.Lint(doc, opts)
	if *jsonOut {
		if err := writeDiagnosticsJSON(os.Stdout, diags); err != nil {
			return err
		}
	} else {
		printDiags(diags)
	}
	return hasErrors(diags)
}

func runValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	strict := fs.Bool("strict", false, "enable strict validation")
	jsonOut := fs.Bool("json", false, "emit JSON diagnostics")
	// Historical defaults: directory validation allowed env, file validation
	// did not. The flags make either explicit and overridable.
	caps := addCapabilityFlags(fs, true, false)
	fs.Parse(args)
	caps.capture(fs)
	emit := func(diags []bcl.Diagnostic) error {
		if *jsonOut {
			return writeDiagnosticsJSON(os.Stdout, diags)
		}
		printDiags(diags)
		return nil
	}
	if fs.NArg() == 1 && isDir(fs.Arg(0)) {
		opts := &bcl.Options{Strict: *strict}
		caps.apply(opts)
		prog, err := bcl.CompileDomainDir(fs.Arg(0), opts)
		if prog != nil {
			if jerr := emit(prog.Diagnostics); jerr != nil {
				return jerr
			}
		}
		if err != nil {
			if prog == nil {
				return err
			}
			return hasErrors(prog.Diagnostics)
		}
		return nil
	}
	doc, err := oneDoc(fs.Args())
	if err != nil {
		return err
	}
	opts := &bcl.Options{Strict: *strict, ResolveImports: true, ResolveModules: true, BaseDir: baseDirFor(fs.Arg(0))}
	caps.apply(opts)
	if !caps.explicit["allow-env"] {
		opts.AllowEnv = false // file validation historically denied env
	}
	resolved, resolveDiags := bcl.ResolveDocument(doc, opts)
	diags := append(resolveDiags, bcl.Validate(resolved, opts)...)
	if err := emit(diags); err != nil {
		return err
	}
	return hasErrors(diags)
}

func runCompile(args []string) error {
	fs := flag.NewFlagSet("compile", flag.ExitOnError)
	outPath := fs.String("out", "", "output JSON path")
	profile := fs.String("profile", "", "active profile")
	caps := addCapabilityFlags(fs, false, false)
	strict := fs.Bool("strict", false, "enable strict mode")
	lockfile := fs.String("lockfile", "", "lockfile path")
	envFiles := multiFlag{}
	fs.Var(&envFiles, "env-file", "load KEY=VALUE entries from env file")
	fs.Parse(args)
	caps.capture(fs)
	if fs.NArg() != 1 {
		return fmt.Errorf("compile requires one file or directory")
	}
	if fs.Arg(0) == "-" {
		doc, err := parseSourceArg("-")
		if err != nil {
			return err
		}
		opts := &bcl.Options{Profile: *profile, Strict: *strict, ResolveImports: true, ResolveModules: true, BaseDir: ".", EnvFiles: envFiles}
		caps.apply(opts)
		n, err := bcl.Compile(doc, opts)
		if err != nil {
			return err
		}
		out, err := json.MarshalIndent(n, "", "  ")
		if err != nil {
			return err
		}
		out = append(out, '\n')
		if *outPath != "" {
			return os.WriteFile(*outPath, out, 0644)
		}
		_, err = os.Stdout.Write(out)
		return err
	}
	var n any
	var err error
	source := fs.Arg(0)
	project, projectErr := bcl.FindProject(source)
	if projectErr == nil {
		if isDir(source) {
			source, err = project.DefaultEntryFile()
			if err != nil {
				return err
			}
		}
		projectOpts := &bcl.Options{
			Profile:        *profile,
			AllowEnv:       *caps.allowEnv,
			AllowTime:      *caps.allowTime,
			Strict:         *strict,
			ResolveImports: true,
			ResolveModules: true,
			BaseDir:        project.Root,
			LockfilePath:   filepath.Join(project.Root, filepath.FromSlash(project.Lockfile)),
			EnvFiles:       envFiles,
		}
		if projectOpts.Profile == "" {
			projectOpts.Profile = project.DefaultProfile
		}
		if *lockfile != "" {
			projectOpts.LockfilePath = *lockfile
		}
		var doc *bcl.Document
		doc, err = bcl.ParsePath(source)
		if err == nil {
			n, err = bcl.Compile(doc, projectOpts)
		}
	} else if !errors.Is(projectErr, bcl.ErrProjectNotFound) {
		return projectErr
	} else if isDir(source) {
		dirOpts := &bcl.Options{Profile: *profile, AllowEnv: true, AllowTime: true, Strict: *strict, EnvFiles: envFiles}
		if caps.explicit["allow-env"] {
			dirOpts.AllowEnv = *caps.allowEnv
		}
		if caps.explicit["allow-time"] {
			dirOpts.AllowTime = *caps.allowTime
		}
		n, err = bcl.CompileDomainDir(source, dirOpts)
	} else {
		opts := &bcl.Options{Profile: *profile, Strict: *strict, ResolveImports: true, ResolveModules: true, EnvFiles: envFiles}
		caps.apply(opts)
		if *lockfile != "" {
			opts.LockfilePath = *lockfile
		}
		n, err = bcl.CompileFile(source, opts)
	}
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(n, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if *outPath != "" {
		return os.WriteFile(*outPath, out, 0644)
	}
	_, err = os.Stdout.Write(out)
	return err
}

func runDomain(args []string) error {
	fs := flag.NewFlagSet("domain", flag.ExitOnError)
	outPath := fs.String("out", "", "output JSON path")
	caps := addCapabilityFlags(fs, true, true)
	fs.Parse(args)
	caps.capture(fs)
	if fs.NArg() != 1 {
		return fmt.Errorf("domain requires one config directory")
	}
	opts := &bcl.Options{}
	caps.apply(opts)
	prog, err := bcl.CompileDomainDir(fs.Arg(0), opts)
	if prog != nil {
		printDiags(prog.Diagnostics)
	}
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(prog, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if *outPath != "" {
		return os.WriteFile(*outPath, out, 0644)
	}
	_, err = os.Stdout.Write(out)
	return err
}

func runExplain(args []string) error {
	fs := flag.NewFlagSet("explain", flag.ExitOnError)
	inputPath := fs.String("input", "", "input JSON path")
	caps := addCapabilityFlags(fs, true, false)
	fs.Parse(args)
	caps.capture(fs)
	if fs.NArg() != 1 {
		return fmt.Errorf("explain requires one file (or a diagnostic code such as BCL0100)")
	}
	if isDiagnosticCode(strings.ToUpper(fs.Arg(0))) {
		return runCodes([]string{fs.Arg(0)}, os.Stdout)
	}
	opts := &bcl.Options{}
	caps.apply(opts)
	result, err := bcl.ExplainFile(fs.Arg(0), opts)
	if err != nil {
		return err
	}
	if *inputPath != "" {
		input, err := bcl.ReadJSONFile(*inputPath)
		if err != nil {
			return err
		}
		sim := bcl.Simulate(result.Normalized, input, &bcl.Options{})
		result.Explain = append(result.Explain, sim.Trace...)
		result.Diagnostics = append(result.Diagnostics, sim.Diagnostics...)
	}
	printDiags(result.Diagnostics)
	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	_, err = os.Stdout.Write(out)
	return err
}

func runSimulate(args []string) error {
	fs := flag.NewFlagSet("simulate", flag.ExitOnError)
	inputPath := fs.String("input", "", "input JSON path (required)")
	caps := addCapabilityFlags(fs, true, false)
	fs.Parse(args)
	caps.capture(fs)
	if fs.NArg() != 1 {
		return fmt.Errorf("simulate requires one file")
	}
	if *inputPath == "" {
		return fmt.Errorf("simulate requires -input <input.json>")
	}
	input, err := bcl.ReadJSONFile(*inputPath)
	if err != nil {
		return err
	}
	opts := &bcl.Options{ResolveImports: true, ResolveModules: true}
	caps.apply(opts)
	result, err := bcl.SimulateFile(fs.Arg(0), input, opts)
	if err != nil {
		return err
	}
	printDiags(result.Diagnostics)
	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	_, err = os.Stdout.Write(out)
	return err
}

func runTest(args []string) error {
	fs := flag.NewFlagSet("test", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "emit JSON test result")
	caps := addCapabilityFlags(fs, true, true)
	fs.Parse(args)
	caps.capture(fs)
	if fs.NArg() != 1 {
		return fmt.Errorf("test requires one file")
	}
	opts := &bcl.Options{}
	caps.apply(opts)
	result, err := bcl.TestFile(fs.Arg(0), opts)
	if *jsonOut {
		out, jerr := json.MarshalIndent(result, "", "  ")
		if jerr != nil {
			return jerr
		}
		out = append(out, '\n')
		_, _ = os.Stdout.Write(out)
	} else {
		for _, t := range result.Tests {
			status := "PASS"
			if !t.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(os.Stdout, "%s %s\n", status, t.Name)
			printDiags(t.Diagnostics)
		}
		if len(result.Tests) == 0 {
			fmt.Fprintln(os.Stdout, "no tests")
		}
	}
	if err != nil {
		return err
	}
	if !result.Passed {
		return fmt.Errorf("tests failed")
	}
	return nil
}

func runExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	format := fs.String("format", "json", "json or yaml")
	outPath := fs.String("out", "", "output path")
	fields := fs.String("fields", "", "comma-separated fields to include")
	redact := fs.String("redact", "", "comma-separated paths to redact")
	caps := addCapabilityFlags(fs, true, false)
	fs.Parse(args)
	caps.capture(fs)
	if fs.NArg() != 1 {
		return fmt.Errorf("export requires one file")
	}
	opts := &bcl.Options{ResolveImports: true, ResolveModules: true}
	caps.apply(opts)
	n, err := bcl.CompileFile(fs.Arg(0), opts)
	if err != nil {
		return err
	}
	out, err := bcl.Export(n, bcl.ExportOptions{Format: *format, Fields: splitCSV(*fields), Redact: splitCSV(*redact)})
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if *outPath != "" {
		return os.WriteFile(*outPath, out, 0644)
	}
	_, err = os.Stdout.Write(out)
	return err
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

type multiFlag []string

func (m *multiFlag) String() string {
	return strings.Join(*m, ",")
}

func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func runCodegen(args []string) error {
	fs := flag.NewFlagSet("codegen", flag.ExitOnError)
	pkg := fs.String("package", "config", "Go package name")
	fs.Parse(args)
	doc, err := oneDoc(fs.Args())
	if err != nil {
		return err
	}
	out, err := bcl.GenerateGoTypes(doc, *pkg)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(out)
	return err
}

func runDocs(args []string) error {
	doc, err := oneDoc(args)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(bcl.GenerateDocs(doc))
	return err
}

func runMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	version := fs.String("version", "1.0", "target BCL version")
	fs.Parse(args)
	doc, err := oneDoc(fs.Args())
	if err != nil {
		return err
	}
	doc, _ = bcl.MigrateDocument(doc, *version)
	var nodes []byte
	nodes, err = bcl.FormatDocument(doc)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(nodes)
	return err
}

func runModules(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("expected modules <lock|fetch|verify>")
	}
	switch args[0] {
	case "lock":
		if len(args) != 2 {
			return fmt.Errorf("modules lock requires one file")
		}
		lockPath := "bcl.lock"
		if project, findErr := bcl.FindProject(filepath.Dir(args[1])); findErr == nil {
			files, err := project.EntryFiles()
			if err != nil {
				return err
			}
			merged := &bcl.Lockfile{Version: "1"}
			seen := map[string]bool{}
			for _, file := range files {
				doc, err := bcl.ParsePath(file)
				if err != nil {
					return err
				}
				part, err := bcl.GenerateLockfile(doc, project.Root)
				if err != nil {
					return err
				}
				for _, module := range part.Modules {
					if !seen[module.Source] {
						merged.Modules = append(merged.Modules, module)
						seen[module.Source] = true
					}
				}
			}
			lockPath = filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
			return bcl.WriteLockfile(lockPath, merged)
		}
		doc, err := bcl.ParsePath(args[1])
		if err != nil {
			return err
		}
		lock, err := bcl.GenerateLockfile(doc, filepath.Dir(args[1]))
		if err != nil {
			return err
		}
		return bcl.WriteLockfile(lockPath, lock)
	case "fetch":
		fs := flag.NewFlagSet("modules fetch", flag.ExitOnError)
		lockfile := fs.String("lockfile", "", "lockfile path (defaults to the workspace lockfile or ./bcl.lock)")
		cacheDir := fs.String("cache", "", "module cache directory")
		timeout := fs.Duration("timeout", bcl.DefaultFetchTimeout, "timeout for each remote fetch")
		offline := fs.Bool("offline", false, "use only previously verified cached modules")
		allowedHosts := multiFlag{}
		fs.Var(&allowedHosts, "allow-host", "allow remote module host (repeatable)")
		fs.Parse(args[1:])
		if fs.NArg() != 1 {
			return fmt.Errorf("modules fetch requires one file")
		}
		if *lockfile == "" {
			if project, err := bcl.FindProject(filepath.Dir(fs.Arg(0))); err == nil {
				*lockfile = filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
			} else {
				*lockfile = "bcl.lock"
			}
		}
		return bcl.FetchModules(fs.Arg(0), *lockfile, &bcl.ModuleFetchOptions{
			CacheDir:     *cacheDir,
			Timeout:      *timeout,
			AllowedHosts: allowedHosts,
			Offline:      *offline,
		})
	case "verify":
		fs := flag.NewFlagSet("modules verify", flag.ExitOnError)
		cacheDir := fs.String("cache", "", "module cache directory")
		fs.Parse(args[1:])
		lockfile := "bcl.lock"
		if fs.NArg() > 0 {
			lockfile = fs.Arg(0)
		} else if project, err := bcl.FindProject("."); err == nil {
			lockfile = filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
		}
		diags := bcl.VerifyModules(lockfile, &bcl.ModuleVerifyOptions{CacheDir: *cacheDir})
		printDiags(diags)
		return hasErrors(diags)
	default:
		return fmt.Errorf("expected modules <lock|fetch|verify>")
	}
}

func oneDoc(args []string) (*bcl.Document, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("requires one file (or - for stdin)")
	}
	return parseSourceArg(args[0])
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func printDiags(diags []bcl.Diagnostic) {
	if len(diags) == 0 {
		return
	}
	fmt.Fprintln(os.Stderr, bcl.FormatDiagnostics(diags))
}

func hasErrors(diags []bcl.Diagnostic) error {
	for _, d := range diags {
		if d.Severity == "error" {
			return fmt.Errorf("validation failed")
		}
	}
	return nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bcl <version|check|get|eval|convert|codes|init|fmt|lint|validate|compile|domain|explain|simulate|test|export|codegen|docs|migrate|modules|project|decision|serve|studio|release> [args]")
	fmt.Fprintln(os.Stderr, "capability flags: commands that compile/evaluate accept -allow-env and -allow-time; defaults preserve historical per-command behaviour (see docs/cli.md), pass -allow-env=false to deny")
}

// rejectSwallowedForFmt makes `bcl fmt` (and fmt --check in CI) fail on
// source whose statements would be silently dropped or truncated
// (top-level garbage, swallowed blocks, truncated expression
// assignments) instead of formatting it and exiting 0. Other validation
// problems do not block formatting a work in progress.
func rejectSwallowedForFmt(path string, src []byte) error {
	doc, err := bcl.ParseFile(path, src)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, d := range bcl.Validate(doc, &bcl.Options{Strict: true}) {
		if d.Severity == "error" && (d.Code == bcl.CodeSyntaxDeclaration || d.Code == bcl.CodeInvalidExpression) {
			return fmt.Errorf("%s: %s", path, bcl.FormatDiagnostics([]bcl.Diagnostic{d}))
		}
	}
	return nil
}
