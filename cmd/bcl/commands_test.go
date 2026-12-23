package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempBCL(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

const sampleConfig = "bcl {\n  version \"1.0\"\n  strict true\n}\n\nserver {\n  address \":8080\"\n  workers 4\n}\n\nschema server {\n  required address string\n  optional workers int default 1 min 1 max 64\n}\n"

func TestRunVersion(t *testing.T) {
	var out bytes.Buffer
	if err := runVersion(nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "bcl ") {
		t.Fatalf("unexpected version output %q", out.String())
	}
	out.Reset()
	if err := runVersion([]string{"-json"}, &out); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["name"] != "bcl" || decoded["version"] == "" {
		t.Fatalf("unexpected version JSON %v", decoded)
	}
}

func TestRunGet(t *testing.T) {
	path := writeTempBCL(t, "app.bcl", sampleConfig)
	var out bytes.Buffer
	if err := runGet([]string{"server.workers", path}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "4" {
		t.Fatalf("get server.workers = %q, want 4", out.String())
	}
	out.Reset()
	if err := runGet([]string{"-json", "server.address", path}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `":8080"`) {
		t.Fatalf("get -json output %q", out.String())
	}
	if err := runGet([]string{"server.missing", path}, &bytes.Buffer{}); err == nil {
		t.Fatal("get of missing path should fail")
	}
}

func TestRunCodes(t *testing.T) {
	var out bytes.Buffer
	if err := runCodes([]string{"BCL0100"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "BCL0100") {
		t.Fatalf("codes output %q", out.String())
	}
	out.Reset()
	if err := runCodes(nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "BCL0702") {
		t.Fatalf("codes list missing BCL0702: %q", out.String())
	}
	if err := runCodes([]string{"BCL9999"}, &bytes.Buffer{}); err == nil {
		t.Fatal("unknown code should fail")
	}
	if !isDiagnosticCode("BCL0100") || isDiagnosticCode("app.bcl") {
		t.Fatal("isDiagnosticCode misclassified")
	}
}

func TestRunConvertRoundTrip(t *testing.T) {
	jsonPath := writeTempBCL(t, "app.json", `{"name":"billing","server":{"address":":8080","workers":4},"tags":["api","internal"]}`)
	var out bytes.Buffer
	if err := runConvert([]string{"-to", "bcl", jsonPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "billing") {
		t.Fatalf("json->bcl output %q", out.String())
	}
	bclPath := writeTempBCL(t, "app.bcl", out.String())
	for _, format := range []string{"json", "yaml", "toml"} {
		out.Reset()
		if err := runConvert([]string{"-to", format, bclPath}, &out); err != nil {
			t.Fatalf("bcl->%s: %v", format, err)
		}
		if !strings.Contains(out.String(), "billing") {
			t.Fatalf("bcl->%s output %q", format, out.String())
		}
	}
	yamlPath := writeTempBCL(t, "app.yaml", "name: billing\nserver:\n  address: \":8080\"\n  workers: 4\ntags:\n  - api\n  - internal\n")
	out.Reset()
	if err := runConvert([]string{"-to", "json", yamlPath}, &out); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("yaml->json not JSON: %v (%q)", err, out.String())
	}
	if decoded["name"] != "billing" {
		t.Fatalf("yaml->json decoded %v", decoded)
	}
	if err := runConvert([]string{"-to", "toml", "-from", "toml", jsonPath}, &bytes.Buffer{}); err == nil {
		t.Fatal("toml input should be rejected")
	}
}

func TestParseSimpleYAMLAndTOML(t *testing.T) {
	value, err := parseSimpleYAML([]byte("a: 1\nb:\n  - x\n  - y\nc:\n  d: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	root := value.(map[string]any)
	if root["a"] != int64(1) {
		t.Fatalf("a = %#v", root["a"])
	}
	toml, err := encodeTOML(map[string]any{
		"name":   "billing",
		"server": map[string]any{"workers": int64(4)},
		"tags":   []any{"api"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(toml), "[server]") || !strings.Contains(string(toml), "workers = 4") {
		t.Fatalf("toml output %q", toml)
	}
}

func TestRunCheckAndFmtCheck(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "app.bcl")
	if err := os.WriteFile(good, []byte(sampleConfig), 0644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runCheck([]string{dir}, &out); err != nil {
		t.Fatalf("check good dir: %v (%s)", err, out.String())
	}
	if err := runFmt([]string{"--check", good}); err != nil {
		t.Fatalf("fmt --check formatted file: %v", err)
	}
	bad := filepath.Join(dir, "bad.bcl")
	if err := os.WriteFile(bad, []byte("server {\nworkers    4\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runFmt([]string{"--check", bad}); err == nil {
		t.Fatal("fmt --check should fail on unformatted file")
	}
	out.Reset()
	if err := runCheck([]string{dir}, &out); err == nil {
		t.Fatalf("check should fail with unformatted file: %s", out.String())
	}
}

func TestRunInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my-config")
	var out bytes.Buffer
	if err := runInit([]string{dir}, &out); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bcl.project", "main.bcl", "README.md"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("init missing %s: %v", name, err)
		}
	}
	// The scaffold must pass its own check gate.
	out.Reset()
	if err := runCheck([]string{dir}, &out); err != nil {
		t.Fatalf("init scaffold fails check: %v (%s)", err, out.String())
	}
	if err := runInit([]string{dir}, &bytes.Buffer{}); err == nil {
		t.Fatal("second init should fail")
	}
}

func TestValidateJSONAndStdin(t *testing.T) {
	path := writeTempBCL(t, "app.bcl", sampleConfig)
	// --json diagnostics go to stdout; capture by swapping os.Stdout.
	original := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	validateErr := runValidate([]string{"--json", path})
	_ = w.Close()
	os.Stdout = original
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	if validateErr != nil {
		t.Fatalf("validate --json: %v", validateErr)
	}
	var report diagnosticsReport
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		t.Fatalf("validate --json output not JSON: %v (%q)", err, buf.String())
	}
	if !report.Passed {
		t.Fatalf("validate --json report %+v", report)
	}

	// stdin input for validate and compile.
	stdin := writeTempBCL(t, "stdin.bcl", sampleConfig)
	f, err := os.Open(stdin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	originalStdin := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = originalStdin }()
	if err := runValidate([]string{"-"}); err != nil {
		t.Fatalf("validate stdin: %v", err)
	}
}
