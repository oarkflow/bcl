package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oarkflow/bcl"
)

func TestModuleCommandsUseWorkspaceLockfile(t *testing.T) {
	dir := t.TempDir()
	project, err := bcl.InitProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(project.Path)
	if err != nil {
		t.Fatal(err)
	}
	manifestText := strings.Replace(string(manifest), `lockfile "bcl.lock"`, `lockfile "locks/workspace.lock"`, 1)
	if err := os.WriteFile(project.Path, []byte(manifestText), 0644); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "main.bcl")
	if err := runModules([]string{"lock", entry}); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, "locks", "workspace.lock")
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("workspace lockfile was not created: %v", err)
	}
	if err := runModules([]string{"fetch", entry}); err != nil {
		t.Fatalf("workspace default fetch: %v", err)
	}
	if diags := bcl.VerifyModules(lock, nil); len(diags) != 0 {
		t.Fatalf("workspace lock verification diagnostics: %#v", diags)
	}
}
