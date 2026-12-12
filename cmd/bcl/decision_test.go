package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oarkflow/bcl"
)

const decisionFixture = `module "cli-test" {
  decision_table "demo" {
    default deny
    row "allow-adult" {
      when { user.age >= 18 }
      then { decision allow }
    }
  }
  dataset "cases" {
    record "adult" { user.age 20 }
    record "minor" { user.age 12 }
  }
  gate "smoke" {
    decision "demo"
    dataset "cases"
    min_pass_rate 1.0
    no_default_only true
    required_rules ["allow-adult"]
  }
  decision_bundle "demo_bundle" { decisions ["demo"] }
}`

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
}

func runDecisionCapture(args ...string) (string, error) {
	var out bytes.Buffer
	err := runDecisionWithOutput(args, &out)
	return out.String(), err
}

func TestDecisionCLIEvalAllowsAndDeniesAndEmitsVersionedJSON(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "decision.bcl")
	writeFile(t, program, decisionFixture)
	input := filepath.Join(dir, "input.json")
	writeFile(t, input, `{"user":{"age":25}}`)

	text, err := runDecisionCapture([]string{"eval", "-decision", "demo", "-input", input, program}...)
	if err != nil || !strings.Contains(text, "effect: allow") {
		t.Fatalf("allow evaluation output=%q err=%v", text, err)
	}
	writeFile(t, input, `{"user":{"age":12}}`)
	text, err = runDecisionCapture([]string{"eval", "-decision", "demo", "-input", input, program}...)
	if err != nil || !strings.Contains(text, "effect: deny") {
		t.Fatalf("deny evaluation output=%q err=%v", text, err)
	}
	text, err = runDecisionCapture([]string{"eval", "-decision", "demo", "-input", input, "-json", program}...)
	if err != nil {
		t.Fatal(err)
	}
	var got decisionJSONEnvelope
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != decisionJSONVersion || got.Command != "eval" {
		t.Fatalf("unexpected JSON envelope: %#v", got)
	}
}

func TestDecisionCLIBatchExpectationFailureReturnsError(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "decision.bcl")
	writeFile(t, program, decisionFixture)
	cases := filepath.Join(dir, "cases.json")
	writeFile(t, cases, `[{"id":"wrong-expectation","input":{"user":{"age":12}},"expect":{"effect":"allow"}}]`)
	text, err := runDecisionCapture([]string{"batch", "-decision", "demo", "-cases", cases, program}...)
	if err == nil || !strings.Contains(err.Error(), "batch failed") || !strings.Contains(text, "FAIL wrong-expectation") {
		t.Fatalf("batch output=%q err=%v", text, err)
	}
}

func TestDecisionCLICompareReportsChangedCasesAndCanFailCI(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.bcl")
	candidate := filepath.Join(dir, "candidate.bcl")
	writeFile(t, base, decisionFixture)
	writeFile(t, candidate, strings.Replace(decisionFixture, "then { decision allow }", "then { decision deny }", 1))
	cases := filepath.Join(dir, "cases.json")
	writeFile(t, cases, `[{"id":"adult","input":{"user":{"age":25}}}]`)
	text, err := runDecisionCapture([]string{"compare", "-decision", "demo", "-cases", cases, "-fail-on-change", base, candidate}...)
	if err == nil || !strings.Contains(err.Error(), "changed case") || !strings.Contains(text, "CHANGED adult allow -> deny") {
		t.Fatalf("compare output=%q err=%v", text, err)
	}
}

func TestDecisionCLIGatesReturnFailureForRejectedGate(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "decision.bcl")
	bad := strings.Replace(decisionFixture, `required_rules ["allow-adult"]`, `required_rules ["missing-rule"]`, 1)
	writeFile(t, program, bad)
	text, err := runDecisionCapture([]string{"gates", "-bundle", "demo_bundle", program}...)
	if err == nil || !strings.Contains(err.Error(), "gates failed") || !strings.Contains(text, "FAIL smoke") {
		t.Fatalf("gate output=%q err=%v", text, err)
	}
}

func TestProjectCLIInitValidateAndDirectoryDefault(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := runProjectWithOutput([]string{"init", dir}, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runProjectWithOutput([]string{"validate", "-json", dir}, &out); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "input.json")
	writeFile(t, input, `{}`)
	output, err := runDecisionCapture([]string{"eval", "-decision", "example", "-input", input, "-json", dir}...)
	if err != nil {
		t.Fatalf("decision directory did not select workspace default: %v\n%s", err, output)
	}
	manifest := filepath.Join(dir, bcl.ProjectManifestName)
	contents, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(contents), `entrypoints ["main.bcl"]`, "entrypoints [\"main.bcl\"]\n  scenario_dirs [\"scenarios\"]", 1)
	if err := os.WriteFile(manifest, []byte(updated), 0644); err != nil {
		t.Fatal(err)
	}
	scenarios := filepath.Join(dir, "scenarios")
	if err := os.MkdirAll(scenarios, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(scenarios, "denied.json"), `{"name":"empty input","decision":"example","input":{},"expect":{"effect":"deny"}}`)
	out.Reset()
	if err := runProjectTest([]string{"-json", dir}, &out); err != nil {
		t.Fatalf("project scenario test failed: %v\n%s", err, out.String())
	}
}

func TestReleaseCLIKeygenPackVerifyAndUnpack(t *testing.T) {
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "project")
	if _, err := bcl.InitProject(projectDir); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(dir, "signing.key")
	public := filepath.Join(dir, "signing.pub")
	if err := runReleaseWithOutput([]string{"keygen", "-private", private, "-public", public}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(dir, "release.json")
	if err := runReleaseWithOutput([]string{"pack", "-key", private, "-out", bundle, projectDir}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := runReleaseWithOutput([]string{"verify", "-key", public, bundle}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "unpacked")
	if err := runReleaseWithOutput([]string{"unpack", "-key", public, "-to", target, bundle}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, bcl.ProjectManifestName)); err != nil {
		t.Fatalf("unpacked project manifest: %v", err)
	}
}
