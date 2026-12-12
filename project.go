package bcl

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const ProjectManifestName = "bcl.project"

var ErrProjectNotFound = errors.New("no bcl.project found")

// Project describes a BCL workspace. Paths in the manifest are relative to
// Root and are resolved only after rejecting absolute paths and parent escapes.
type Project struct {
	Path              string   `json:"path"`
	Root              string   `json:"root"`
	Name              string   `json:"name,omitempty"`
	Version           string   `json:"version"`
	DefaultProfile    string   `json:"default_profile,omitempty"`
	DefaultEntrypoint string   `json:"default_entrypoint,omitempty"`
	EntryPoints       []string `json:"entrypoints"`
	SchemaDirs        []string `json:"schema_dirs,omitempty"`
	DatasetDirs       []string `json:"dataset_dirs,omitempty"`
	ScenarioDirs      []string `json:"scenario_dirs,omitempty"`
	Lockfile          string   `json:"lockfile,omitempty"`
}

// FindProject walks upward from start and loads the closest bcl.project.
func FindProject(start string) (*Project, error) {
	if start == "" {
		start = "."
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(abs); err == nil && !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	for dir := abs; ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, ProjectManifestName)
		if _, err := os.Stat(path); err == nil {
			return LoadProject(path)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return nil, ErrProjectNotFound
}

// LoadProject loads a manifest path or searches upward when given a directory.
func LoadProject(path string) (*Project, error) {
	if path == "" {
		return FindProject(".")
	}
	info, err := os.Stat(path)
	if err == nil && info.IsDir() {
		return FindProject(path)
	}
	if os.IsNotExist(err) {
		if filepath.Base(path) != ProjectManifestName {
			return FindProject(path)
		}
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	doc, err := ParsePath(abs)
	if err != nil {
		return nil, err
	}
	var root *Block
	for _, node := range doc.Items {
		block, ok := node.(*Block)
		if ok && block.Type == "project" {
			if root != nil {
				return nil, fmt.Errorf("%s contains more than one project block", abs)
			}
			root = block
		}
	}
	if root == nil {
		return nil, fmt.Errorf("%s must contain a project block", abs)
	}
	p := &Project{Path: abs, Root: filepath.Dir(abs), Version: "1", Lockfile: "bcl.lock"}
	for _, node := range root.Body {
		assignment, ok := node.(*Assignment)
		if !ok {
			continue
		}
		switch assignment.Name {
		case "name":
			p.Name = projectString(assignment.Value)
		case "version":
			p.Version = projectString(assignment.Value)
		case "default_profile":
			p.DefaultProfile = projectString(assignment.Value)
		case "default_entrypoint":
			p.DefaultEntrypoint = projectString(assignment.Value)
		case "entrypoints":
			p.EntryPoints = projectStringList(assignment.Value)
		case "schema_dirs":
			p.SchemaDirs = projectStringList(assignment.Value)
		case "dataset_dirs":
			p.DatasetDirs = projectStringList(assignment.Value)
		case "scenario_dirs":
			p.ScenarioDirs = projectStringList(assignment.Value)
		case "lockfile":
			p.Lockfile = projectString(assignment.Value)
		default:
			return nil, fmt.Errorf("%s has unknown project field %q", abs, assignment.Name)
		}
	}
	if p.Name == "" {
		p.Name = filepath.Base(p.Root)
	}
	if len(p.EntryPoints) == 0 {
		p.EntryPoints = []string{"main.bcl"}
	}
	if p.DefaultEntrypoint == "" {
		p.DefaultEntrypoint = p.EntryPoints[0]
	}
	if p.Lockfile == "" {
		p.Lockfile = "bcl.lock"
	}
	if err := validateProjectPath(p.Lockfile); err != nil {
		return nil, fmt.Errorf("invalid lockfile: %w", err)
	}
	if !stringIn(p.DefaultEntrypoint, p.EntryPoints) {
		return nil, fmt.Errorf("default_entrypoint %q must appear in entrypoints", p.DefaultEntrypoint)
	}
	if p.Version != "1" {
		return nil, fmt.Errorf("unsupported bcl.project version %q", p.Version)
	}
	return p, nil
}

func projectString(v Value) string {
	literal, ok := v.(*Literal)
	if !ok {
		return ""
	}
	return fmt.Sprint(literal.Data)
}

func projectStringList(v Value) []string {
	list, ok := v.(*List)
	if !ok {
		if value := projectString(v); value != "" {
			return []string{value}
		}
		return nil
	}
	out := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		if value := projectString(item); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// InitProject creates a starter project without overwriting existing files.
func InitProject(dir string) (*Project, error) {
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return nil, err
	}
	manifest := filepath.Join(abs, ProjectManifestName)
	if _, err := os.Stat(manifest); err == nil {
		return nil, fmt.Errorf("%s already exists", manifest)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	entrypoint := filepath.Join(abs, "main.bcl")
	if _, err := os.Stat(entrypoint); os.IsNotExist(err) {
		if err := writeNewFile(entrypoint, []byte("decision_table \"example\" {\n  default deny\n}\n")); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	projectName := strconv.Quote(filepath.Base(abs))
	contents := "project " + projectName + " {\n  version \"1\"\n  name " + projectName + "\n  default_entrypoint \"main.bcl\"\n  entrypoints [\"main.bcl\"]\n  lockfile \"bcl.lock\"\n}\n"
	if err := writeNewFile(manifest, []byte(contents)); err != nil {
		return nil, err
	}
	lockfile := filepath.Join(abs, "bcl.lock")
	if _, err := os.Stat(lockfile); os.IsNotExist(err) {
		if err := WriteLockfile(lockfile, &Lockfile{Version: "1"}); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return LoadProject(manifest)
}

func writeNewFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func (p *Project) EntryFiles() ([]string, error) {
	if p == nil {
		return nil, errors.New("nil BCL project")
	}
	return p.resolveFiles(p.EntryPoints)
}

func (p *Project) DefaultEntryFile() (string, error) {
	if p == nil {
		return "", errors.New("nil BCL project")
	}
	paths, err := p.resolveFiles([]string{p.DefaultEntrypoint})
	if err != nil {
		return "", err
	}
	if len(paths) != 1 {
		return "", fmt.Errorf("default_entrypoint %q matched %d files", p.DefaultEntrypoint, len(paths))
	}
	return paths[0], nil
}

func (p *Project) resolveFiles(patterns []string) ([]string, error) {
	var out []string
	for _, pattern := range patterns {
		if err := validateProjectPath(pattern); err != nil {
			return nil, err
		}
		full := filepath.Join(p.Root, filepath.FromSlash(pattern))
		matches, err := filepath.Glob(full)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			if _, err := os.Stat(full); err != nil {
				return nil, fmt.Errorf("project path %q: %w", pattern, err)
			}
			matches = []string{full}
		}
		for _, match := range matches {
			out = append(out, match)
		}
	}
	return out, nil
}

func validateProjectPath(path string) error {
	if path == "" || filepath.IsAbs(path) {
		return fmt.Errorf("project path %q must be relative", path)
	}
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("project path %q escapes the project root", path)
	}
	return nil
}

// Compile compiles every declared decision entrypoint using the project's
// default profile unless the caller supplied a profile explicitly.
func (p *Project) Compile(opts *Options) (map[string]*DecisionProgram, error) {
	files, err := p.EntryFiles()
	if err != nil {
		return nil, err
	}
	programs := make(map[string]*DecisionProgram, len(files))
	for _, file := range files {
		compileOpts := cloneDecisionOptions(opts)
		compileOpts.BaseDir = p.Root
		if compileOpts.Profile == "" {
			compileOpts.Profile = p.DefaultProfile
		}
		if compileOpts.LockfilePath == "" {
			compileOpts.LockfilePath = filepath.Join(p.Root, filepath.FromSlash(p.Lockfile))
		}
		compileOpts.AllowedDatasetRoots = p.DatasetRoots()
		program, err := p.compileEntry(file, compileOpts)
		if err != nil {
			return programs, fmt.Errorf("project entrypoint %s: %w", filepath.Base(file), err)
		}
		programs[file] = program
	}
	return programs, nil
}

func (p *Project) compileEntry(file string, opts *Options) (*DecisionProgram, error) {
	doc, err := ParsePath(file)
	if err != nil {
		return nil, err
	}
	return p.CompileDocument(doc, opts)
}

// CompileDocument compiles unsaved or generated BCL source using the project's
// import root, schema directories, dataset roots, profile, and lockfile.
func (p *Project) CompileDocument(doc *Document, opts *Options) (*DecisionProgram, error) {
	if p == nil {
		return nil, errors.New("nil BCL project")
	}
	if doc == nil {
		return nil, errors.New("nil BCL document")
	}
	if opts == nil {
		opts = &Options{}
	}
	compileOpts := cloneDecisionOptions(opts)
	compileOpts.BaseDir = p.Root
	if compileOpts.LockfilePath == "" {
		compileOpts.LockfilePath = filepath.Join(p.Root, filepath.FromSlash(p.Lockfile))
	}
	compileOpts.AllowedDatasetRoots = p.DatasetRoots()
	compileOpts.ResolveImports = true
	compileOpts.ResolveModules = true
	if compileOpts.Profile == "" {
		compileOpts.Profile = p.DefaultProfile
	}
	resolved, resolveDiags := ResolveDocument(doc, compileOpts)
	if hasErrorDiagnostics(resolveDiags) {
		return nil, ErrorList(resolveDiags)
	}
	knownSchemas := map[string]bool{}
	collectProjectSchemaNames(resolved.Items, knownSchemas)
	for _, schemaDir := range p.SchemaDirs {
		if err := validateProjectPath(schemaDir); err != nil {
			return nil, err
		}
		schemaFiles, globErr := filepath.Glob(filepath.Join(p.Root, filepath.FromSlash(schemaDir), "*.schema"))
		if globErr != nil {
			return nil, globErr
		}
		for _, schemaFile := range schemaFiles {
			schemaDoc, parseErr := ParsePath(schemaFile)
			if parseErr != nil {
				return nil, parseErr
			}
			var additions []Node
			collectMissingProjectSchemas(schemaDoc.Items, knownSchemas, &additions)
			resolved.Items = append(resolved.Items, additions...)
		}
	}
	return CompileDecisionDocument(resolved, compileOpts)
}

func collectProjectSchemaNames(nodes []Node, names map[string]bool) {
	for _, node := range nodes {
		switch x := node.(type) {
		case *SchemaDecl:
			names[x.Name] = true
		case *Block:
			if x.Type == "schema" && x.ID != "" {
				names[x.ID] = true
			}
			collectProjectSchemaNames(x.Body, names)
		case *Assignment:
			if object, ok := x.Value.(*Object); ok {
				collectProjectSchemaNames(object.Fields, names)
			}
		}
	}
}

func collectMissingProjectSchemas(nodes []Node, names map[string]bool, out *[]Node) {
	for _, node := range nodes {
		name := ""
		switch x := node.(type) {
		case *SchemaDecl:
			name = x.Name
		case *Block:
			if x.Type == "schema" {
				name = x.ID
			}
		}
		if name == "" || names[name] {
			continue
		}
		names[name] = true
		*out = append(*out, node)
	}
}

// DatasetRoots returns absolute roots that project-declared file datasets may
// read. An empty list retains the compiler's default document-directory limit.
func (p *Project) DatasetRoots() []string {
	if p == nil || len(p.DatasetDirs) == 0 {
		return nil
	}
	roots := make([]string, 0, len(p.DatasetDirs))
	for _, dir := range p.DatasetDirs {
		if validateProjectPath(dir) != nil {
			continue
		}
		roots = append(roots, filepath.Join(p.Root, filepath.FromSlash(dir)))
	}
	return roots
}

// ScenarioFiles returns JSON and YAML scenario files from declared directories.
func (p *Project) ScenarioFiles() ([]string, error) {
	if p == nil {
		return nil, errors.New("nil BCL project")
	}
	var files []string
	for _, dir := range p.ScenarioDirs {
		if err := validateProjectPath(dir); err != nil {
			return nil, err
		}
		full := filepath.Join(p.Root, filepath.FromSlash(dir))
		info, err := os.Stat(full)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("scenario path %q is not a directory", dir)
		}
		for _, ext := range []string{"*.json", "*.yaml", "*.yml"} {
			matches, err := filepath.Glob(filepath.Join(full, ext))
			if err != nil {
				return nil, err
			}
			files = append(files, matches...)
		}
	}
	sort.Strings(files)
	return files, nil
}

// ValidateProject validates the manifest, entrypoints, schemas, and declared
// scenario files. Dataset directories are checked for existence; their files
// are consumed by the dataset adapter when a decision batch runs.
func ValidateProject(path string) ([]Diagnostic, error) {
	p, err := LoadProject(path)
	if err != nil {
		return nil, err
	}
	var diags []Diagnostic
	entryFiles, err := p.EntryFiles()
	if err != nil {
		return []Diagnostic{{Severity: "error", Message: err.Error()}}, nil
	}
	for _, file := range entryFiles {
		opts := &Options{BaseDir: p.Root, Profile: p.DefaultProfile, ResolveImports: true, ResolveModules: true, LockfilePath: filepath.Join(p.Root, filepath.FromSlash(p.Lockfile)), AllowedDatasetRoots: p.DatasetRoots()}
		if _, err := p.compileEntry(file, opts); err != nil {
			appendProjectError(&diags, err, file)
		}
	}
	projectDirs := append(append(append([]string(nil), p.SchemaDirs...), p.DatasetDirs...), p.ScenarioDirs...)
	for _, dir := range projectDirs {
		if err := validateProjectPath(dir); err != nil {
			diags = append(diags, Diagnostic{Severity: "error", Message: err.Error()})
			continue
		}
		full := filepath.Join(p.Root, filepath.FromSlash(dir))
		info, err := os.Stat(full)
		if err != nil {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("project directory %q: %v", dir, err)})
		} else if !info.IsDir() {
			diags = append(diags, Diagnostic{Severity: "error", Message: fmt.Sprintf("project path %q is not a directory", dir)})
		}
	}
	for _, dir := range p.SchemaDirs {
		files, err := p.resolveFiles([]string{filepath.ToSlash(filepath.Join(dir, "*.schema"))})
		if err != nil {
			continue
		}
		for _, file := range files {
			if _, err := ParsePath(file); err != nil {
				appendProjectError(&diags, err, file)
			}
		}
	}
	for _, dir := range p.ScenarioDirs {
		if err := validateProjectPath(dir); err != nil {
			diags = append(diags, Diagnostic{Severity: "error", Message: err.Error()})
			continue
		}
		full := filepath.Join(p.Root, filepath.FromSlash(dir))
		files := []string{}
		for _, ext := range []string{"*.json", "*.yaml", "*.yml"} {
			matches, globErr := filepath.Glob(filepath.Join(full, ext))
			if globErr != nil {
				diags = append(diags, Diagnostic{Severity: "error", Message: globErr.Error()})
				continue
			}
			files = append(files, matches...)
		}
		sort.Strings(files)
		for _, file := range files {
			if _, err := ReadDecisionScenarioFile(file); err != nil {
				appendProjectError(&diags, err, file)
			}
		}
	}
	return diags, nil
}

func appendProjectError(diags *[]Diagnostic, err error, file string) {
	if list, ok := err.(ErrorList); ok {
		for _, d := range list {
			d.Message = file + ": " + d.Message
			*diags = append(*diags, d)
		}
		return
	}
	*diags = append(*diags, Diagnostic{Severity: "error", Message: file + ": " + err.Error()})
}
