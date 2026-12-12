package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oarkflow/bcl"
)

func studioRequest(t *testing.T, handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if method == http.MethodPut || method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestStudioPreservesEditedSourceAndRestrictsWorkspacePaths(t *testing.T) {
	dir := t.TempDir()
	if _, err := bcl.InitProject(dir); err != nil {
		t.Fatal(err)
	}
	handler, _, err := newStudioHandler(dir)
	if err != nil {
		t.Fatal(err)
	}
	contents := "# first comment\ndecision_table \"demo\" {\n  default deny\n}\n"
	body, _ := json.Marshal(map[string]string{"content": contents})
	response := studioRequest(t, handler, http.MethodPut, "/api/file?path=main.bcl", string(body))
	if response.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", response.Code, response.Body.String())
	}
	written, err := os.ReadFile(filepath.Join(dir, "main.bcl"))
	if err != nil || !bytes.Equal(written, []byte(contents)) {
		t.Fatalf("studio changed source bytes: got=%q err=%v", written, err)
	}
	response = studioRequest(t, handler, http.MethodGet, "/api/file?path=../outside.bcl", "")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("path traversal status=%d body=%s", response.Code, response.Body.String())
	}
	response = studioRequest(t, handler, http.MethodPut, "/api/file?path=.git/config", `{"content":"x"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("excluded path status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestStudioValidatesAndEvaluatesUnsavedSource(t *testing.T) {
	dir := t.TempDir()
	if _, err := bcl.InitProject(dir); err != nil {
		t.Fatal(err)
	}
	handler, _, err := newStudioHandler(dir)
	if err != nil {
		t.Fatal(err)
	}
	content := `decision_table "demo" {
  default deny
  row "adult" { when { user.age >= 18 } then { decision allow } }
}`
	validation, _ := json.Marshal(map[string]any{"path": "main.bcl", "content": content})
	response := studioRequest(t, handler, http.MethodPost, "/api/validate", string(validation))
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte(`"valid":true`)) {
		t.Fatalf("validation status=%d body=%s", response.Code, response.Body.String())
	}
	evaluation, _ := json.Marshal(map[string]any{
		"path":     "main.bcl",
		"content":  content,
		"decision": "demo",
		"input":    map[string]any{"user": map[string]any{"age": 20}},
	})
	response = studioRequest(t, handler, http.MethodPost, "/api/evaluate", string(evaluation))
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte(`"effect":"allow"`)) {
		t.Fatalf("evaluation status=%d body=%s", response.Code, response.Body.String())
	}
	request := httptest.NewRequest(http.MethodPut, "/api/file?path=main.bcl", strings.NewReader(`{"content":"x"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://attacker.invalid")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin write status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestStudioListsFilesAndRejectsRemoteBinding(t *testing.T) {
	if studioLoopbackAddress("0.0.0.0:8090") {
		t.Fatal("Studio accepted a remote listen address")
	}
	if !studioLoopbackAddress("127.0.0.1:8090") {
		t.Fatal("Studio rejected loopback")
	}
	dir := t.TempDir()
	if _, err := bcl.InitProject(dir); err != nil {
		t.Fatal(err)
	}
	handler, _, err := newStudioHandler(dir)
	if err != nil {
		t.Fatal(err)
	}
	response := studioRequest(t, handler, http.MethodGet, "/api/files", "")
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte("main.bcl")) || !bytes.Contains(response.Body.Bytes(), []byte(bcl.ProjectManifestName)) {
		t.Fatalf("file listing status=%d body=%s", response.Code, response.Body.String())
	}
}
