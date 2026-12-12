package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/oarkflow/bcl"
)

//go:embed studio/index.html
var studioAssets embed.FS

const studioRequestLimit int64 = 2 << 20

func runStudio(args []string) error {
	fsFlags := flag.NewFlagSet("studio", flag.ContinueOnError)
	fsFlags.SetOutput(os.Stderr)
	root := fsFlags.String("root", ".", "BCL project directory")
	addr := fsFlags.String("addr", "127.0.0.1:8090", "loopback HTTP listen address")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	if fsFlags.NArg() != 0 {
		return errors.New("studio accepts no positional arguments; use -root")
	}
	if !studioLoopbackAddress(*addr) {
		return errors.New("bcl studio only listens on loopback; use bcl serve for an explicitly configured remote API")
	}
	handler, projectRoot, err := newStudioHandler(*root)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	fmt.Fprintf(os.Stderr, "BCL Studio for %s listening on %s\n", projectRoot, *addr)
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func studioLoopbackAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newStudioHandler(root string) (http.Handler, string, error) {
	project, err := bcl.FindProject(root)
	if err != nil {
		return nil, "", fmt.Errorf("load BCL project: %w (run `bcl project init` first)", err)
	}
	root, err = filepath.EvalSymlinks(project.Root)
	if err != nil {
		return nil, "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, "", err
	}
	handler := http.NewServeMux()
	handler.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		page, err := studioAssets.ReadFile("studio/index.html")
		if err != nil {
			http.Error(w, "studio UI unavailable", http.StatusInternalServerError)
			return
		}
		setStudioHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	handler.HandleFunc("GET /api/files", func(w http.ResponseWriter, r *http.Request) {
		files, err := listStudioFiles(root)
		if err != nil {
			studioError(w, http.StatusInternalServerError, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, map[string]any{"files": files})
	})
	handler.HandleFunc("GET /api/file", func(w http.ResponseWriter, r *http.Request) {
		path, err := studioPath(root, r.URL.Query().Get("path"), false)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			studioError(w, http.StatusNotFound, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, map[string]any{"path": filepath.ToSlash(relativeStudioPath(root, path)), "content": string(data)})
	})
	handler.HandleFunc("GET /api/decisions", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		full, err := studioPath(root, path, false)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		program, err := compileStudioFile(root, full, nil)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		ids := make([]string, 0, len(program.Decisions))
		for id := range program.Decisions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		studioJSON(w, http.StatusOK, map[string]any{"decisions": ids})
	})
	handler.HandleFunc("PUT /api/file", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin write refused")
			return
		}
		path, err := studioPath(root, r.URL.Query().Get("path"), true)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".bcl" && ext != ".schema" {
			studioError(w, http.StatusBadRequest, "only .bcl and .schema source files can be edited")
			return
		}
		var request struct {
			Content string `json:"content"`
		}
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		if err := writeStudioSource(path, []byte(request.Content)); err != nil {
			studioError(w, http.StatusInternalServerError, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, map[string]any{"saved": true, "path": filepath.ToSlash(relativeStudioPath(root, path))})
	})
	handler.HandleFunc("POST /api/validate", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		var request studioSourceRequest
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		full, content, err := requestStudioSource(root, request)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		diagnostics, compileErr := validateStudioSource(root, full, content)
		if compileErr != nil {
			appendStudioError(&diagnostics, compileErr, full)
		}
		studioJSON(w, http.StatusOK, map[string]any{"valid": !studioHasErrors(diagnostics), "diagnostics": diagnostics})
	})
	handler.HandleFunc("POST /api/evaluate", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		var request struct {
			studioSourceRequest
			Decision        string         `json:"decision"`
			Input           map[string]any `json:"input"`
			Explain         bool           `json:"explain,omitempty"`
			Counterfactuals bool           `json:"counterfactuals,omitempty"`
		}
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		full, content, err := requestStudioSource(root, request.studioSourceRequest)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		program, err := compileStudioSource(root, full, content)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		var result *bcl.DecisionResult
		switch {
		case request.Counterfactuals:
			result, err = bcl.CounterfactualDecision(program, request.Decision, request.Input, nil)
		case request.Explain:
			result, err = bcl.ExplainDecision(program, request.Decision, request.Input, nil)
		default:
			result, err = bcl.EvaluateDecision(program, request.Decision, request.Input, nil)
		}
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, result)
	})
	handler.HandleFunc("POST /api/coverage", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		var request struct {
			studioSourceRequest
			Decision string `json:"decision"`
			Dataset  string `json:"dataset"`
		}
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		full, content, err := requestStudioSource(root, request.studioSourceRequest)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		program, err := compileStudioSource(root, full, content)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		report, err := bcl.EvaluateDecisionDatasetContext(r.Context(), program, request.Decision, request.Dataset, studioOptions(root, full))
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, report)
	})
	handler.HandleFunc("POST /api/gates", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		var request struct {
			studioSourceRequest
			Bundle string `json:"bundle,omitempty"`
		}
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		full, content, err := requestStudioSource(root, request.studioSourceRequest)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		program, err := compileStudioSource(root, full, content)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		report, err := bcl.EvaluateDecisionGates(program, request.Bundle, studioOptions(root, full))
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, report)
	})
	handler.HandleFunc("POST /api/compare", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		var request struct {
			studioSourceRequest
			BasePath string                  `json:"base_path"`
			Decision string                  `json:"decision"`
			Dataset  string                  `json:"dataset,omitempty"`
			Cases    []bcl.DecisionBatchCase `json:"cases,omitempty"`
		}
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		full, content, err := requestStudioSource(root, request.studioSourceRequest)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		basePath, err := studioPath(root, request.BasePath, false)
		if err != nil {
			studioError(w, http.StatusBadRequest, err.Error())
			return
		}
		base, err := compileStudioFile(root, basePath, nil)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		candidate, err := compileStudioSource(root, full, content)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		var report *bcl.DecisionCompareReport
		if request.Dataset != "" && len(request.Cases) == 0 {
			report, err = bcl.CompareDecisionDatasetContext(r.Context(), base, candidate, request.Decision, request.Dataset, studioOptions(root, full))
		} else if request.Dataset == "" && len(request.Cases) > 0 {
			report, err = bcl.CompareDecisionBatch(base, candidate, request.Decision, request.Cases, studioOptions(root, full))
		} else {
			studioError(w, http.StatusBadRequest, "provide a dataset or one or more cases")
			return
		}
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, report)
	})
	handler.HandleFunc("POST /api/project/test", func(w http.ResponseWriter, r *http.Request) {
		if !studioOriginAllowed(r) {
			studioError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		var request map[string]any
		if !decodeStudioJSON(w, r, &request) {
			return
		}
		report, err := studioProjectTests(root)
		if err != nil {
			studioError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		studioJSON(w, http.StatusOK, report)
	})
	return studioSecurityHeaders(handler), root, nil
}

type studioSourceRequest struct {
	Path    string  `json:"path"`
	Content *string `json:"content,omitempty"`
}

func requestStudioSource(root string, request studioSourceRequest) (string, []byte, error) {
	path, err := studioPath(root, request.Path, false)
	if err != nil {
		return "", nil, err
	}
	if request.Content != nil {
		return path, []byte(*request.Content), nil
	}
	contents, err := os.ReadFile(path)
	return path, contents, err
}

func studioPath(root, relative string, allowMissing bool) (string, error) {
	if relative == "" || filepath.IsAbs(relative) {
		return "", errors.New("workspace file path must be relative")
	}
	clean := filepath.Clean(filepath.FromSlash(relative))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("workspace file path escapes the project root")
	}
	for _, part := range strings.Split(filepath.ToSlash(clean), "/") {
		if part == ".git" || part == "node_modules" || part == ".codex" || part == ".agents" {
			return "", errors.New("workspace file path is excluded")
		}
	}
	path := filepath.Join(root, clean)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if !allowMissing || !os.IsNotExist(err) {
			return "", err
		}
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
		if parentErr != nil {
			return "", parentErr
		}
		resolved = filepath.Join(parent, filepath.Base(path))
	}
	if !studioWithin(root, resolved) {
		return "", errors.New("workspace path resolves outside the project root")
	}
	return path, nil
}

func studioWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func relativeStudioPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return rel
}

func listStudioFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if entry.IsDir() {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".bcl", ".schema", ".json", ".yaml", ".yml":
			out = append(out, filepath.ToSlash(relativeStudioPath(root, path)))
		}
		if entry.Name() == bcl.ProjectManifestName {
			out = append(out, bcl.ProjectManifestName)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

func studioOptions(root, source string) *bcl.Options {
	options := &bcl.Options{BaseDir: root, ResolveImports: true, ResolveModules: true}
	if project, err := bcl.FindProject(root); err == nil {
		options.Profile = project.DefaultProfile
		options.LockfilePath = filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
		options.AllowedDatasetRoots = project.DatasetRoots()
	} else {
		options.BaseDir = filepath.Dir(source)
	}
	return options
}

func compileStudioFile(root, full string, content *string) (*bcl.DecisionProgram, error) {
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	if content != nil {
		data = []byte(*content)
	}
	return compileStudioSource(root, full, data)
}

func compileStudioSource(root, full string, content []byte) (*bcl.DecisionProgram, error) {
	doc, err := bcl.ParseFile(full, content)
	if err != nil {
		return nil, err
	}
	opts := studioOptions(root, full)
	if project, err := bcl.FindProject(root); err == nil {
		return project.CompileDocument(doc, opts)
	} else if !errors.Is(err, bcl.ErrProjectNotFound) {
		return nil, err
	}
	return bcl.CompileDecisionDocument(doc, opts)
}

func validateStudioSource(root, full string, content []byte) ([]bcl.Diagnostic, error) {
	doc, err := bcl.ParseFile(full, content)
	if err != nil {
		return nil, err
	}
	opts := studioOptions(root, full)
	resolved, resolveDiags := bcl.ResolveDocument(doc, opts)
	diags := append([]bcl.Diagnostic(nil), resolveDiags...)
	if !studioHasErrors(resolveDiags) {
		diags = append(diags, bcl.Validate(resolved, opts)...)
	}
	_, compileErr := compileStudioSource(root, full, content)
	return diags, compileErr
}

func studioProjectTests(root string) (map[string]any, error) {
	project, err := bcl.LoadProject(root)
	if err != nil {
		return nil, err
	}
	files, err := project.ScenarioFiles()
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("project has no scenarios in scenario_dirs")
	}
	programs, err := project.Compile(&bcl.Options{ResolveImports: true, ResolveModules: true})
	if err != nil {
		return nil, err
	}
	byDecision := map[string]*bcl.DecisionProgram{}
	for _, program := range programs {
		for id := range program.Decisions {
			if byDecision[id] == nil {
				byDecision[id] = program
			}
		}
	}
	cases := make([]map[string]any, 0, len(files))
	passed := true
	for _, file := range files {
		item := map[string]any{"file": filepath.ToSlash(relativeStudioPath(root, file))}
		scenario, err := bcl.ReadDecisionScenarioFile(file)
		if err == nil {
			if program := byDecision[scenario.Decision]; program == nil {
				err = fmt.Errorf("scenario names unknown decision %q", scenario.Decision)
			} else {
				var result *bcl.DecisionScenarioResult
				result, err = bcl.EvaluateDecisionScenario(program, scenario, studioOptions(root, file))
				item["result"] = result
				if err == nil && !result.Passed {
					passed = false
				}
			}
		}
		if err != nil {
			passed = false
			item["error"] = err.Error()
		}
		cases = append(cases, item)
	}
	return map[string]any{"project": project.Name, "passed": passed, "cases": cases}, nil
}

func appendStudioError(diags *[]bcl.Diagnostic, err error, file string) {
	if list, ok := err.(bcl.ErrorList); ok {
		for _, d := range list {
			d.Message = file + ": " + d.Message
			*diags = append(*diags, d)
		}
		return
	}
	*diags = append(*diags, bcl.Diagnostic{Severity: "error", Message: file + ": " + err.Error()})
}

func studioHasErrors(diags []bcl.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == "error" {
			return true
		}
	}
	return false
}

func writeStudioSource(path string, contents []byte) error {
	dir := filepath.Dir(path)
	mode := os.FileMode(0644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".bcl-studio-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(contents); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return nil
}

func decodeStudioJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		studioError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, studioRequestLimit)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		studioError(w, http.StatusBadRequest, "invalid or oversized JSON request")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		studioError(w, http.StatusBadRequest, "request must contain one JSON value")
		return false
	}
	return true
}

func studioOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host != r.Host {
		return false
	}
	if r.TLS != nil {
		return u.Scheme == "https"
	}
	return u.Scheme == "http"
}

func studioSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setStudioHeaders(w)
		next.ServeHTTP(w, r)
	})
}

func setStudioHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self'; object-src 'none'; frame-ancestors 'none'")
}

func studioJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func studioError(w http.ResponseWriter, status int, message string) {
	studioJSON(w, status, map[string]any{"error": map[string]string{"message": message}})
}
