package controlplane

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/oarkflow/bcl"
)

const DefaultMaxRequestBytes int64 = 32 << 20

type Principal struct {
	Subject string   `json:"subject"`
	Roles   []string `json:"roles"`
}

func (p Principal) HasRole(roles ...string) bool {
	for _, current := range p.Roles {
		for _, role := range roles {
			if current == role {
				return true
			}
		}
	}
	return false
}

// Identity lets deployments plug in their own OIDC, SSO, or gateway identity.
type Identity interface {
	Authenticate(context.Context, *http.Request) (Principal, error)
}

// APIKeyIdentity is a small self-hosted option. Keys are supplied at startup;
// callers should source them from a secret store and rotate them regularly.
type APIKeyIdentity map[string]Principal

func (i APIKeyIdentity) Authenticate(_ context.Context, r *http.Request) (Principal, error) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if token == "" {
		return Principal{}, errors.New("missing bearer token")
	}
	for key, principal := range i {
		if len(key) == len(token) && subtle.ConstantTimeCompare([]byte(key), []byte(token)) == 1 && principal.Subject != "" {
			return principal, nil
		}
	}
	return Principal{}, errors.New("invalid bearer token")
}

type HTTPOptions struct {
	Identity        Identity
	MaxRequestBytes int64
}

func (m *Manager) Handler(options HTTPOptions) http.Handler {
	maxBytes := options.MaxRequestBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxRequestBytes
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /v1/releases", m.auth(options.Identity, []string{"reader", "publisher", "approver", "deployer", "admin", "auditor"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		items, err := m.Releases(r.Context())
		respond(w, items, err)
	}))
	mux.HandleFunc("POST /v1/releases", m.authBody(options.Identity, []string{"publisher", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			Bundle bcl.SignedReleaseBundle `json:"bundle"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		release, err := m.Submit(r.Context(), p.Subject, &body.Bundle)
		respond(w, release, err)
	}))
	mux.HandleFunc("GET /v1/releases/{id}", m.auth(options.Identity, []string{"reader", "publisher", "approver", "deployer", "admin", "auditor"}, func(w http.ResponseWriter, r *http.Request, _ Principal) {
		release, err := m.Release(r.Context(), r.PathValue("id"))
		respond(w, release, err)
	}))
	mux.HandleFunc("GET /v1/releases/{id}/approvals", m.auth(options.Identity, []string{"reader", "approver", "deployer", "admin", "auditor"}, func(w http.ResponseWriter, r *http.Request, _ Principal) {
		approvals, err := m.Approvals(r.Context(), r.PathValue("id"))
		respond(w, approvals, err)
	}))
	mux.HandleFunc("POST /v1/releases/{id}/approvals", m.authBody(options.Identity, []string{"approver", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			Comment string `json:"comment"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		approval, err := m.Approve(r.Context(), p.Subject, r.PathValue("id"), body.Comment)
		respond(w, approval, err)
	}))
	mux.HandleFunc("GET /v1/channels/{channel}", m.auth(options.Identity, []string{"reader", "publisher", "approver", "deployer", "admin", "auditor"}, func(w http.ResponseWriter, r *http.Request, _ Principal) {
		channel, err := m.Channel(r.Context(), r.PathValue("channel"))
		respond(w, channel, err)
	}))
	mux.HandleFunc("POST /v1/channels/{channel}/promote", m.authBody(options.Identity, []string{"deployer", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			ReleaseID string `json:"release_id"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		err := m.Promote(r.Context(), p.Subject, body.ReleaseID, r.PathValue("channel"))
		respond(w, map[string]any{"promoted": err == nil}, err)
	}))
	mux.HandleFunc("POST /v1/channels/{channel}/rollback", m.authBody(options.Identity, []string{"deployer", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			ReleaseID string `json:"release_id,omitempty"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		err := m.Rollback(r.Context(), p.Subject, r.PathValue("channel"), body.ReleaseID)
		respond(w, map[string]any{"rolled_back": err == nil}, err)
	}))
	mux.HandleFunc("PUT /v1/channels/{channel}/canary", m.authBody(options.Identity, []string{"deployer", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			ReleaseID string `json:"release_id"`
			Percent   *int   `json:"percent"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		if body.Percent == nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "percent is required")
			return
		}
		err := m.SetCanary(r.Context(), p.Subject, r.PathValue("channel"), body.ReleaseID, *body.Percent)
		respond(w, map[string]any{"configured": err == nil}, err)
	}))
	mux.HandleFunc("POST /v1/channels/{channel}/evaluate", m.authBody(options.Identity, []string{"reader", "publisher", "approver", "deployer", "admin"}, func(w http.ResponseWriter, r *http.Request, _ Principal) {
		var body struct {
			Decision   string         `json:"decision"`
			RoutingKey string         `json:"routing_key"`
			Input      map[string]any `json:"input"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		result, err := m.EvaluateCanary(r.Context(), r.PathValue("channel"), body.Decision, body.RoutingKey, body.Input)
		respond(w, result, err)
	}))
	mux.HandleFunc("POST /v1/shadow", m.authBody(options.Identity, []string{"reader", "approver", "deployer", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			Channel   string                  `json:"channel"`
			Candidate string                  `json:"candidate_release"`
			Decision  string                  `json:"decision"`
			Cases     []bcl.DecisionBatchCase `json:"cases"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		report, err := m.ShadowCompare(r.Context(), p.Subject, body.Channel, body.Candidate, body.Decision, body.Cases)
		respond(w, report, err)
	}))
	mux.HandleFunc("POST /v1/shadow/evaluate", m.authBody(options.Identity, []string{"reader", "approver", "deployer", "admin"}, func(w http.ResponseWriter, r *http.Request, p Principal) {
		var body struct {
			Channel   string         `json:"channel"`
			Candidate string         `json:"candidate_release"`
			Decision  string         `json:"decision"`
			Input     map[string]any `json:"input"`
		}
		if !decodeJSON(w, r, maxBytes, &body) {
			return
		}
		report, err := m.ShadowEvaluate(r.Context(), p.Subject, body.Channel, body.Candidate, body.Decision, body.Input)
		respond(w, report, err)
	}))
	mux.HandleFunc("GET /v1/audit", m.auth(options.Identity, []string{"auditor", "admin"}, func(w http.ResponseWriter, r *http.Request, _ Principal) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		events, err := m.Audit(r.Context(), limit)
		respond(w, events, err)
	}))
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(controlPlaneOpenAPI)
	})
	return mux
}

type authedHandler func(http.ResponseWriter, *http.Request, Principal)

func (m *Manager) auth(identity Identity, allowed []string, handler authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m.authenticateAndCall(w, r, identity, allowed, handler)
	}
}

func (m *Manager) authBody(identity Identity, roles []string, handler authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { m.authenticateAndCall(w, r, identity, roles, handler) }
}

func (m *Manager) authenticateAndCall(w http.ResponseWriter, r *http.Request, identity Identity, roles []string, handler authedHandler) {
	if identity == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "identity provider is not configured")
		return
	}
	principal, err := identity.Authenticate(r.Context(), r)
	if err != nil || principal.Subject == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !principal.HasRole(roles...) {
		writeError(w, http.StatusForbidden, "forbidden", "role is not allowed to perform this operation")
		return
	}
	handler(w, r, principal)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	contentType, _, mediaTypeErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaTypeErr != nil || contentType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxRequestBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	d := json.NewDecoder(r.Body)
	if err := d.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds the configured limit")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain valid JSON")
		}
		return false
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain one JSON value")
		return false
	}
	return true
}

type apiEnvelope struct {
	APIVersion int       `json:"api_version"`
	Result     any       `json:"result,omitempty"`
	Error      *apiError `json:"error,omitempty"`
}
type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiEnvelope{APIVersion: 1, Result: v})
}
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiEnvelope{APIVersion: 1, Error: &apiError{Code: code, Message: msg}})
}
func respond(w http.ResponseWriter, value any, err error) {
	if err == nil {
		writeJSON(w, http.StatusOK, value)
		return
	}
	status := http.StatusUnprocessableEntity
	code := "operation_failed"
	if errors.Is(err, ErrNotFound) {
		status = http.StatusNotFound
		code = "not_found"
	} else if errors.Is(err, ErrConflict) {
		status = http.StatusConflict
		code = "conflict"
	}
	if strings.Contains(err.Error(), "requires") || strings.Contains(err.Error(), "required") || strings.Contains(err.Error(), "valid channel") || strings.Contains(err.Error(), "must be between") {
		status = http.StatusBadRequest
		code = "invalid_request"
	}
	writeError(w, status, code, fmt.Sprint(err))
}

var controlPlaneOpenAPI = map[string]any{
	"openapi":    "3.0.3",
	"info":       map[string]any{"title": "BCL Control Plane API", "version": "1.0.0"},
	"components": map[string]any{"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"}}},
	"security":   []any{map[string]any{"bearerAuth": []any{}}},
	"paths": map[string]any{
		"/v1/releases":                    map[string]any{"get": map[string]any{"summary": "List signed releases"}, "post": map[string]any{"summary": "Submit a signed release candidate"}},
		"/v1/releases/{id}":               map[string]any{"get": map[string]any{"summary": "Inspect a release"}},
		"/v1/releases/{id}/approvals":     map[string]any{"get": map[string]any{"summary": "List release approvals"}, "post": map[string]any{"summary": "Approve a release candidate"}},
		"/v1/channels/{channel}":          map[string]any{"get": map[string]any{"summary": "Inspect a deployment channel"}},
		"/v1/channels/{channel}/evaluate": map[string]any{"post": map[string]any{"summary": "Evaluate through active and deterministic canary routing"}},
		"/v1/channels/{channel}/promote":  map[string]any{"post": map[string]any{"summary": "Promote an approved release"}},
		"/v1/channels/{channel}/rollback": map[string]any{"post": map[string]any{"summary": "Roll back the active release"}},
		"/v1/channels/{channel}/canary":   map[string]any{"put": map[string]any{"summary": "Configure deterministic canary routing"}},
		"/v1/shadow":                      map[string]any{"post": map[string]any{"summary": "Compare candidate behavior against an active release"}},
		"/v1/shadow/evaluate":             map[string]any{"post": map[string]any{"summary": "Evaluate one input against active and candidate releases"}},
		"/v1/audit":                       map[string]any{"get": map[string]any{"summary": "Read append-only governance audit events"}},
	},
}

func init() {
	paths := controlPlaneOpenAPI["paths"].(map[string]any)
	for path, rawItem := range paths {
		item := rawItem.(map[string]any)
		for method, rawOperation := range item {
			operation := rawOperation.(map[string]any)
			operation["responses"] = map[string]any{"200": map[string]any{"description": "Operation completed"}, "400": map[string]any{"description": "Invalid request"}, "401": map[string]any{"description": "Authentication required"}, "403": map[string]any{"description": "Role is not authorized"}, "413": map[string]any{"description": "Request is too large"}, "422": map[string]any{"description": "Operation failed"}}
			if strings.Contains(path, "{") {
				parameters := []any{}
				for _, name := range []string{"id", "channel"} {
					if strings.Contains(path, "{"+name+"}") {
						parameters = append(parameters, map[string]any{"name": name, "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
					}
				}
				operation["parameters"] = parameters
			}
			if method == "post" || method == "put" {
				operation["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}}}
			}
		}
	}
}
