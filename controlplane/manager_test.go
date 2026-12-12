package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/oarkflow/bcl"
)

func signedTestBundle(t *testing.T, dir string, private ed25519.PrivateKey, threshold int) *bcl.SignedReleaseBundle {
	t.Helper()
	project, err := bcl.InitProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(project.Path)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(manifest), `entrypoints ["main.bcl"]`, `entrypoints ["main.bcl"]`, 1)
	if err := os.WriteFile(project.Path, []byte(updated), 0644); err != nil {
		t.Fatal(err)
	}
	source := `decision_table "demo" {
  default deny
  row "age-rule" {
		when { user.age >= ` + strconv.Itoa(threshold) + ` }
    then { decision allow }
  }
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.bcl"), []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	bundle, err := bcl.BuildSignedReleaseBundle(dir, private)
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

func setupManager(t *testing.T, required int) (*Manager, ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(NewMemoryStore(), ManagerOptions{TrustedKeys: []ed25519.PublicKey{public}, RequiredApprovals: required})
	if err != nil {
		t.Fatal(err)
	}
	return manager, public, private
}

func TestGovernanceShadowPromotionCanaryAndRollback(t *testing.T) {
	ctx := context.Background()
	manager, _, private := setupManager(t, 2)
	first := signedTestBundle(t, filepath.Join(t.TempDir(), "first"), private, 18)
	second := signedTestBundle(t, filepath.Join(t.TempDir(), "second"), private, 30)
	r1, err := manager.Submit(ctx, "publisher", first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = manager.Approve(ctx, "reviewer-a", r1.ID, "checked"); err != nil {
		t.Fatal(err)
	}
	if _, err = manager.Approve(ctx, "reviewer-b", r1.ID, "approved"); err != nil {
		t.Fatal(err)
	}
	if err = manager.Promote(ctx, "operator", r1.ID, "production"); err != nil {
		t.Fatal(err)
	}
	r2, err := manager.Submit(ctx, "publisher", second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = manager.Approve(ctx, "reviewer-a", r2.ID, "checked"); err != nil {
		t.Fatal(err)
	}
	if err = manager.Promote(ctx, "operator", r2.ID, "production"); err == nil || !strings.Contains(err.Error(), "requires 2") {
		t.Fatalf("approval threshold error=%v", err)
	}
	if _, err = manager.Approve(ctx, "reviewer-b", r2.ID, "approved"); err != nil {
		t.Fatal(err)
	}
	report, err := manager.ShadowCompare(ctx, "reviewer-a", "production", r2.ID, "demo", []bcl.DecisionBatchCase{{ID: "age-25", Input: map[string]any{"user": map[string]any{"age": 25}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Comparison.ChangedCases) != 1 {
		t.Fatalf("shadow comparison did not find changed result: %#v", report.Comparison)
	}
	liveShadow, err := manager.ShadowEvaluate(ctx, "reviewer-a", "production", r2.ID, "demo", map[string]any{"user": map[string]any{"age": 25}})
	if err != nil || !liveShadow.Changed || liveShadow.Base.Effect != "allow" || liveShadow.CandidateResult.Effect != "deny" {
		t.Fatalf("live shadow evaluation=%#v err=%v", liveShadow, err)
	}
	if err = manager.SetCanary(ctx, "operator", "production", r2.ID, 99); err != nil {
		t.Fatal(err)
	}
	key := "cohort-1"
	for routingBucket(key) >= 99 {
		key += "x"
	}
	canary, err := manager.EvaluateCanary(ctx, "production", "demo", key, map[string]any{"user": map[string]any{"age": 25}})
	if err != nil {
		t.Fatal(err)
	}
	if !canary.Canary || canary.ReleaseID != r2.ID || canary.Decision.Effect != "deny" {
		t.Fatalf("canary evaluation=%#v", canary)
	}
	if err = manager.Promote(ctx, "operator", r2.ID, "production"); err != nil {
		t.Fatal(err)
	}
	if err = manager.Rollback(ctx, "operator", "production", ""); err != nil {
		t.Fatal(err)
	}
	channel, err := manager.Channel(ctx, "production")
	if err != nil {
		t.Fatal(err)
	}
	if channel.ActiveRelease != r1.ID {
		t.Fatalf("rollback active=%s want %s", channel.ActiveRelease, r1.ID)
	}
	rolled, err := manager.Release(ctx, r2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rolled.State != "rolled_back" {
		t.Fatalf("release state after rollback=%s", rolled.State)
	}
	audit, err := manager.Audit(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var encoded []byte
	encoded, err = json.Marshal(audit)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "cohort-1") || strings.Contains(string(encoded), `"age":25`) {
		t.Fatalf("audit retained raw request data: %s", encoded)
	}
}

func TestGovernanceRejectsUntrustedBundleAndDuplicateApproval(t *testing.T) {
	manager, _, private := setupManager(t, 1)
	bundle := signedTestBundle(t, filepath.Join(t.TempDir(), "project"), private, 18)
	bundle.Signature[0] ^= 0xff
	if _, err := manager.Submit(context.Background(), "publisher", bundle); err == nil {
		t.Fatal("accepted invalid signature")
	}
	bundle = signedTestBundle(t, filepath.Join(t.TempDir(), "trusted"), private, 18)
	release, err := manager.Submit(context.Background(), "publisher", bundle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Approve(context.Background(), "reviewer", release.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Approve(context.Background(), "reviewer", release.ID, ""); err == nil {
		t.Fatal("accepted duplicate approval")
	}
}

func TestControlPlaneHTTPIdentityAndBodyLimit(t *testing.T) {
	manager, _, _ := setupManager(t, 1)
	handler := manager.Handler(HTTPOptions{Identity: APIKeyIdentity{"secret": {Subject: "reader", Roles: []string{"reader"}}}, MaxRequestBytes: 64})
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/v1/releases", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", unauthorized.Code)
	}
	authorizedReq := httptest.NewRequest(http.MethodGet, "/v1/releases", nil)
	authorizedReq.Header.Set("Authorization", "Bearer secret")
	authorized := httptest.NewRecorder()
	handler.ServeHTTP(authorized, authorizedReq)
	if authorized.Code != http.StatusOK {
		t.Fatalf("authorized status=%d body=%s", authorized.Code, authorized.Body.String())
	}
	oversizedJSON := `{"bundle":"` + strings.Repeat("x", 256) + `"}`
	large := httptest.NewRequest(http.MethodPost, "/v1/releases", strings.NewReader(oversizedJSON))
	large.Header.Set("Authorization", "Bearer secret")
	large.Header.Set("Content-Type", "application/json")
	tooLarge := httptest.NewRecorder()
	handler.ServeHTTP(tooLarge, large)
	if tooLarge.Code != http.StatusForbidden {
		t.Fatalf("reader role should reject write before reading body: %d", tooLarge.Code)
	}
	publisherHandler := manager.Handler(HTTPOptions{Identity: APIKeyIdentity{"secret": {Subject: "publisher", Roles: []string{"publisher"}}}, MaxRequestBytes: 64})
	large = httptest.NewRequest(http.MethodPost, "/v1/releases", strings.NewReader(oversizedJSON))
	large.Header.Set("Authorization", "Bearer secret")
	large.Header.Set("Content-Type", "application/json")
	tooLarge = httptest.NewRecorder()
	publisherHandler.ServeHTTP(tooLarge, large)
	if tooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status=%d body=%s", tooLarge.Code, tooLarge.Body.String())
	}
}
