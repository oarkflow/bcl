package bcl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitProjectCreatesNativeManifestAndCompilableEntrypoint(t *testing.T) {
	dir := t.TempDir()
	project, err := InitProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(project.Path) != ProjectManifestName || project.DefaultEntrypoint != "main.bcl" {
		t.Fatalf("unexpected initialized project: %#v", project)
	}
	if _, err := os.Stat(filepath.Join(dir, "main.bcl")); err != nil {
		t.Fatal(err)
	}
	if _, err := FindProject(filepath.Join(dir, "subdir")); err != nil {
		t.Fatalf("find from nested path: %v", err)
	}
	diags, err := ValidateProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("initialized project diagnostics: %#v", diags)
	}
	programs, err := project.Compile(nil)
	if err != nil || len(programs) != 1 {
		t.Fatalf("compiled project programs=%d err=%v", len(programs), err)
	}
}

func TestProjectPathsStayWithinWorkspaceAndInitDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	if _, err := InitProject(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := InitProject(dir); err == nil {
		t.Fatal("project init overwrote an existing manifest")
	}
	manifest := filepath.Join(dir, ProjectManifestName)
	contents := `project "unsafe" {
  version "1"
  entrypoints ["../outside.bcl"]
}`
	if err := os.WriteFile(manifest, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	diags, err := ValidateProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) == 0 || !strings.Contains(diags[0].Message, "escapes") {
		t.Fatalf("parent escape was not diagnosed: %#v", diags)
	}
}

func TestLoadProjectUsesDefaultEntrypointAndProfile(t *testing.T) {
	dir := t.TempDir()
	manifest := `project "test" {
  version "1"
  default_profile "production"
  default_entrypoint "app/main.bcl"
  entrypoints ["app/main.bcl", "jobs/main.bcl"]
}`
	if err := os.WriteFile(filepath.Join(dir, ProjectManifestName), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"app/main.bcl", "jobs/main.bcl"} {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`decision_table "demo" { default deny }`), 0644); err != nil {
			t.Fatal(err)
		}
	}
	project, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if project.DefaultProfile != "production" || project.DefaultEntrypoint != "app/main.bcl" {
		t.Fatalf("unexpected workspace defaults: %#v", project)
	}
	path, err := project.DefaultEntryFile()
	if err != nil || path != filepath.Join(dir, "app/main.bcl") {
		t.Fatalf("default entry file=%q err=%v", path, err)
	}
	files, err := project.EntryFiles()
	if err != nil || len(files) != 2 {
		t.Fatalf("entry files=%v err=%v", files, err)
	}
}

func TestProjectLoadsSchemaDirsAndScenarioFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"schemas", "datasets", "scenarios"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ProjectManifestName), []byte(`project "workspace" {
  version "1"
  entrypoints ["main.bcl"]
  schema_dirs ["schemas"]
  dataset_dirs ["datasets"]
  scenario_dirs ["scenarios"]
}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.bcl"), []byte(`decision_table "demo" { default deny }`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schemas", "external.schema"), []byte(`schema external { required name string }`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scenarios", "adult.json"), []byte(`{"decision":"demo","input":{},"expect":{"effect":"deny"}}`), 0644); err != nil {
		t.Fatal(err)
	}
	project, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	programs, err := project.Compile(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, program := range programs {
		if _, ok := program.Schemas["external"]; !ok {
			t.Fatal("project schema directory was not compiled")
		}
	}
	files, err := project.ScenarioFiles()
	if err != nil || len(files) != 1 {
		t.Fatalf("scenario files=%v err=%v", files, err)
	}
	if roots := project.DatasetRoots(); len(roots) != 1 || roots[0] != filepath.Join(dir, "datasets") {
		t.Fatalf("dataset roots=%v", roots)
	}
	if diags, err := ValidateProject(dir); err != nil || len(diags) != 0 {
		t.Fatalf("project validation diagnostics=%#v err=%v", diags, err)
	}
}
