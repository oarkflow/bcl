package bcl

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

const decisionServiceFixture = `module "service-test" {
  decision_table "demo" {
    default deny
    row "allow-adult" { when { user.age >= 18 } then { decision allow } }
  }
}`

func compileServiceFixture(t *testing.T, body string) *DecisionProgram {
	t.Helper()
	doc, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	program, err := CompileDecisionDocument(doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	return program
}

func TestDecisionServiceHTTPEvaluateExplainAndReadiness(t *testing.T) {
	service := NewDecisionService(nil, nil)
	handler := service.Handler()
	ready := httptest.NewRecorder()
	handler.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("unready status = %d", ready.Code)
	}
	if err := service.Replace(compileServiceFixture(t, decisionServiceFixture)); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/decisions/demo/evaluate", bytes.NewBufferString(`{"input":{"user":{"age":21}}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("evaluate status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		APIVersion int `json:"api_version"`
		Result     struct {
			Effect string `json:"effect"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.APIVersion != 1 || payload.Result.Effect != "allow" {
		t.Fatalf("unexpected response: %#v", payload)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/decisions/demo/explain", bytes.NewBufferString(`{"input":{"user":{"age":21}}}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte(`"explain"`)) {
		t.Fatalf("explain response status=%d body=%s", response.Code, response.Body.String())
	}
	docs := httptest.NewRecorder()
	handler.ServeHTTP(docs, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	var openapi map[string]any
	if docs.Code != http.StatusOK || json.Unmarshal(docs.Body.Bytes(), &openapi) != nil || openapi["openapi"] != "3.1.0" {
		t.Fatalf("OpenAPI endpoint is not a raw OpenAPI document: status=%d body=%s", docs.Code, docs.Body.String())
	}
}

func TestDecisionServiceHTTPBoundsAndRejectsInvalidRequests(t *testing.T) {
	service := NewDecisionService(compileServiceFixture(t, decisionServiceFixture), nil)
	handler := service.HandlerWithOptions(DecisionHTTPOptions{MaxRequestBytes: 32})
	tooLarge := httptest.NewRequest(http.MethodPost, "/v1/decisions/demo/evaluate", bytes.NewBufferString(`{"input":{"user":{"age":1000000000000000000}}}`))
	tooLarge.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, tooLarge)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status=%d body=%s", response.Code, response.Body.String())
	}
	wrongType := httptest.NewRequest(http.MethodPost, "/v1/decisions/demo/evaluate", bytes.NewBufferString(`{}`))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, wrongType)
	if response.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("content type status=%d", response.Code)
	}
	unknown := httptest.NewRequest(http.MethodPost, "/v1/decisions/nope/evaluate", bytes.NewBufferString(`{"input":{}}`))
	unknown.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, unknown)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown decision status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDecisionServiceBatchHTTPAndAtomicReload(t *testing.T) {
	dir := t.TempDir()
	initial := filepath.Join(dir, "initial.bcl")
	if err := os.WriteFile(initial, []byte(decisionServiceFixture), 0644); err != nil {
		t.Fatal(err)
	}
	service := NewDecisionService(compileServiceFixture(t, decisionServiceFixture), &Options{BaseDir: dir})
	invalid := filepath.Join(dir, "invalid.bcl")
	if err := os.WriteFile(invalid, []byte("module {"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := service.Reload(invalid); err == nil {
		t.Fatal("expected invalid reload to fail")
	}
	result, err := service.Evaluate("demo", map[string]any{"user": map[string]any{"age": 21}})
	if err != nil || result.Effect != "allow" {
		t.Fatalf("active snapshot changed after failed reload: result=%#v err=%v", result, err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/decisions/demo/batch", bytes.NewBufferString(`{"cases":[{"id":"adult","input":{"user":{"age":21}}}]}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	service.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte(`"adult"`)) {
		t.Fatalf("batch response status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDecisionServiceConcurrentSnapshots(t *testing.T) {
	allow := compileServiceFixture(t, decisionServiceFixture)
	deny := compileServiceFixture(t, `module "service-test" { decision_table "demo" { default deny } }`)
	service := NewDecisionService(allow, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if _, err := service.Evaluate("demo", map[string]any{"user": map[string]any{"age": 21}}); err != nil {
					t.Errorf("concurrent evaluate: %v", err)
					return
				}
			}
		}()
	}
	for i := 0; i < 100; i++ {
		if err := service.Replace(allow); err != nil {
			t.Fatal(err)
		}
		if err := service.Replace(deny); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}
