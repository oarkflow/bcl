package bcl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
)

const DefaultDecisionRequestLimit int64 = 1 << 20

// DecisionService serves immutable compiled decision programs. Replace and
// Reload publish a complete new snapshot atomically, so requests already in
// flight finish against the snapshot they loaded at the start of evaluation.
type DecisionService struct {
	current atomic.Pointer[DecisionProgram]
	opts    *Options
}

// NewDecisionService creates a service around a compiled program. A nil
// program leaves the service unready until Replace or Reload succeeds.
func NewDecisionService(program *DecisionProgram, opts *Options) *DecisionService {
	s := &DecisionService{opts: cloneDecisionOptions(opts)}
	if program != nil {
		s.current.Store(program)
	}
	return s
}

// Ready reports whether the service has an active compiled program.
func (s *DecisionService) Ready() bool {
	return s != nil && s.current.Load() != nil
}

// Evaluate executes one decision against the currently active program.
func (s *DecisionService) Evaluate(decision string, input map[string]any) (*DecisionResult, error) {
	if s == nil {
		return nil, errors.New("nil decision service")
	}
	program := s.current.Load()
	if program == nil {
		return nil, errors.New("decision service is not ready")
	}
	return EvaluateDecisionContext(context.Background(), program, decision, input, s.opts)
}

// EvaluateContext executes one decision, honoring ctx cancellation between
// rules and ranking candidates.
func (s *DecisionService) EvaluateContext(ctx context.Context, decision string, input map[string]any) (*DecisionResult, error) {
	if s == nil {
		return nil, errors.New("nil decision service")
	}
	program := s.current.Load()
	if program == nil {
		return nil, errors.New("decision service is not ready")
	}
	return EvaluateDecisionContext(ctx, program, decision, input, s.opts)
}

// Replace atomically activates a previously compiled decision program.
func (s *DecisionService) Replace(program *DecisionProgram) error {
	if s == nil {
		return errors.New("nil decision service")
	}
	if program == nil || len(program.Decisions) == 0 {
		return errors.New("replacement decision program has no decisions")
	}
	s.current.Store(program)
	return nil
}

// Reload compiles and validates a source file before publishing it. A parse,
// compile, or validation error leaves the currently active program untouched.
func (s *DecisionService) Reload(path string) error {
	if s == nil {
		return errors.New("nil decision service")
	}
	program, err := CompileDecisionFile(path, cloneDecisionOptions(s.opts))
	if err != nil {
		return err
	}
	return s.Replace(program)
}

func cloneDecisionOptions(opts *Options) *Options {
	if opts == nil {
		return &Options{}
	}
	out := *opts
	out.EnvFiles = append([]string(nil), opts.EnvFiles...)
	out.AllowedDatasetAdapters = append([]string(nil), opts.AllowedDatasetAdapters...)
	out.AllowedHTTPHosts = append([]string(nil), opts.AllowedHTTPHosts...)
	out.AllowedHTTPMethods = append([]string(nil), opts.AllowedHTTPMethods...)
	out.AllowedDatasetRoots = append([]string(nil), opts.AllowedDatasetRoots...)
	return &out
}

// DecisionHTTPOptions controls request size limits for the standard-library
// HTTP handler. A non-positive limit uses DefaultDecisionRequestLimit.
type DecisionHTTPOptions struct {
	MaxRequestBytes int64
}

// Handler returns a standard-library HTTP handler with bounded JSON request
// bodies and versioned responses. Authentication and transport security can be
// supplied by wrapping the returned handler in host middleware.
func (s *DecisionService) Handler() http.Handler {
	return s.HandlerWithOptions(DecisionHTTPOptions{})
}

func (s *DecisionService) HandlerWithOptions(opts DecisionHTTPOptions) http.Handler {
	maxBytes := opts.MaxRequestBytes
	if maxBytes <= 0 {
		maxBytes = DefaultDecisionRequestLimit
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeServiceJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.Ready() {
			writeServiceError(w, http.StatusServiceUnavailable, "not_ready", "no decision program is loaded")
			return
		}
		writeServiceJSON(w, http.StatusOK, map[string]any{"status": "ready"})
	})
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		writeOpenAPIDocument(w, decisionOpenAPI)
	})
	mux.HandleFunc("GET /v1/decisions", func(w http.ResponseWriter, _ *http.Request) {
		program := s.current.Load()
		if program == nil {
			writeServiceError(w, http.StatusServiceUnavailable, "not_ready", "no decision program is loaded")
			return
		}
		ids := make([]string, 0, len(program.Decisions))
		for id := range program.Decisions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		writeServiceJSON(w, http.StatusOK, map[string]any{"decisions": ids})
	})
	mux.Handle("POST /v1/decisions/{id}/evaluate", s.decisionRequest(maxBytes, false))
	mux.Handle("POST /v1/decisions/{id}/explain", s.decisionRequest(maxBytes, true))
	mux.Handle("POST /v1/decisions/{id}/batch", s.decisionBatchRequest(maxBytes))
	return mux
}

type decisionHTTPRequest struct {
	Input           map[string]any `json:"input"`
	IncludeExplain  bool           `json:"include_explain,omitempty"`
	IncludeGates    bool           `json:"include_gates,omitempty"`
	IncludeFeatures bool           `json:"include_features,omitempty"`
	Counterfactuals bool           `json:"counterfactuals,omitempty"`
	Strict          bool           `json:"strict,omitempty"`
	Bundle          string         `json:"bundle,omitempty"`
}

func (s *DecisionService) decisionRequest(maxBytes int64, forceExplain bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request decisionHTTPRequest
		if !decodeDecisionHTTPRequest(w, r, maxBytes, &request) {
			return
		}
		program := s.current.Load()
		if program == nil {
			writeServiceError(w, http.StatusServiceUnavailable, "not_ready", "no decision program is loaded")
			return
		}
		decisionID := r.PathValue("id")
		if program.Decisions[decisionID] == nil {
			writeServiceError(w, http.StatusNotFound, "unknown_decision", fmt.Sprintf("unknown decision %q", decisionID))
			return
		}
		result, err := evaluateDecisionContextInternal(r.Context(), program, decisionID, request.Input, s.opts, DecisionEvaluateOptions{
			Explain:       forceExplain || request.IncludeExplain,
			ValidateInput: true,
			Strict:        request.Strict,
			Verbose:       s.opts != nil && s.opts.Verbose,
		}, nil)
		if err != nil {
			writeServiceError(w, http.StatusUnprocessableEntity, "evaluation_failed", err.Error())
			return
		}
		if request.Counterfactuals {
			result, err = CounterfactualDecisionContext(r.Context(), program, decisionID, request.Input, s.opts)
			if err != nil {
				writeServiceError(w, http.StatusUnprocessableEntity, "evaluation_failed", err.Error())
				return
			}
		}
		if request.IncludeGates || request.Bundle != "" {
			bundleID := request.Bundle
			if bundleID == "" {
				bundleID = decisionBundleFor(program, decisionID)
			}
			gates, err := EvaluateDecisionGatesContext(r.Context(), program, bundleID, s.opts)
			if err != nil {
				writeServiceError(w, http.StatusUnprocessableEntity, "gate_evaluation_failed", err.Error())
				return
			}
			writeServiceJSON(w, http.StatusOK, map[string]any{"decision": result, "gates": gates})
			return
		}
		if request.IncludeFeatures {
			writeServiceJSON(w, http.StatusOK, map[string]any{"decision": result, "features": InspectDecisionPlatform(program)})
			return
		}
		writeServiceJSON(w, http.StatusOK, result)
	})
}

type decisionBatchHTTPRequest struct {
	Cases   []DecisionBatchCase `json:"cases,omitempty"`
	Dataset string              `json:"dataset,omitempty"`
}

func (s *DecisionService) decisionBatchRequest(maxBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request decisionBatchHTTPRequest
		if !decodeDecisionHTTPRequest(w, r, maxBytes, &request) {
			return
		}
		program := s.current.Load()
		if program == nil {
			writeServiceError(w, http.StatusServiceUnavailable, "not_ready", "no decision program is loaded")
			return
		}
		decisionID := r.PathValue("id")
		if program.Decisions[decisionID] == nil {
			writeServiceError(w, http.StatusNotFound, "unknown_decision", fmt.Sprintf("unknown decision %q", decisionID))
			return
		}
		var report *DecisionBatchReport
		var err error
		switch {
		case request.Dataset != "" && len(request.Cases) > 0:
			writeServiceError(w, http.StatusBadRequest, "invalid_request", "provide cases or dataset, not both")
			return
		case request.Dataset != "":
			report, err = EvaluateDecisionDatasetContext(r.Context(), program, decisionID, request.Dataset, s.opts)
		case len(request.Cases) > 0:
			report, err = EvaluateDecisionBatchContext(r.Context(), program, decisionID, request.Cases, s.opts)
		default:
			writeServiceError(w, http.StatusBadRequest, "invalid_request", "provide at least one case or a dataset id")
			return
		}
		if err != nil {
			writeServiceError(w, http.StatusUnprocessableEntity, "batch_evaluation_failed", err.Error())
			return
		}
		writeServiceJSON(w, http.StatusOK, report)
	})
}

func decodeDecisionHTTPRequest(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	contentType, _, mediaTypeErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaTypeErr != nil || contentType != "application/json" {
		writeServiceError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeServiceError(w, http.StatusRequestEntityTooLarge, "request_too_large", "JSON request exceeds the configured size limit")
		} else {
			writeServiceError(w, http.StatusBadRequest, "invalid_json", "request body must contain one valid JSON object")
		}
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeServiceError(w, http.StatusBadRequest, "invalid_json", "request body must contain one JSON object")
		return false
	}
	return true
}

type decisionHTTPEnvelope struct {
	APIVersion int `json:"api_version"`
	Result     any `json:"result,omitempty"`
	Error      any `json:"error,omitempty"`
}

func writeServiceJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(decisionHTTPEnvelope{APIVersion: 1, Result: value})
}

func writeServiceError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(decisionHTTPEnvelope{APIVersion: 1, Error: map[string]string{"code": code, "message": message}})
}

func writeOpenAPIDocument(w http.ResponseWriter, document map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(document)
}

var decisionOpenAPI = map[string]any{
	"openapi": "3.1.0",
	"info":    map[string]any{"title": "BCL Decision Service", "version": "1.0.0"},
	"paths": map[string]any{
		"/healthz":                    map[string]any{"get": map[string]any{"summary": "Liveness"}},
		"/readyz":                     map[string]any{"get": map[string]any{"summary": "Readiness"}},
		"/v1/decisions":               map[string]any{"get": map[string]any{"summary": "List decision IDs"}},
		"/v1/decisions/{id}/evaluate": map[string]any{"post": map[string]any{"summary": "Evaluate a decision"}},
		"/v1/decisions/{id}/explain":  map[string]any{"post": map[string]any{"summary": "Evaluate with a trace"}},
		"/v1/decisions/{id}/batch":    map[string]any{"post": map[string]any{"summary": "Evaluate a case batch or declared dataset"}},
	},
}

func init() {
	paths := decisionOpenAPI["paths"].(map[string]any)
	for path, raw := range paths {
		item := raw.(map[string]any)
		if strings.HasPrefix(path, "/v1/decisions/{id}/") {
			operation := item["post"].(map[string]any)
			operation["parameters"] = []any{map[string]any{"name": "id", "in": "path", "required": true, "schema": map[string]any{"type": "string"}}}
			operation["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}
			operation["responses"] = map[string]any{"200": map[string]any{"description": "Decision result"}, "400": map[string]any{"description": "Invalid request"}, "413": map[string]any{"description": "Request is too large"}, "422": map[string]any{"description": "Evaluation failed"}}
		} else {
			for _, method := range []string{"get"} {
				if operation, ok := item[method].(map[string]any); ok {
					operation["responses"] = map[string]any{"200": map[string]any{"description": "Service response"}}
				}
			}
		}
	}
}
