package bcl

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitTestCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func TestFetchGitModulePinsAndVerifiesCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "init", "--quiet")
	gitTestCommand(t, repo, "config", "user.email", "bcl-test@example.invalid")
	gitTestCommand(t, repo, "config", "user.name", "BCL test")
	if err := os.WriteFile(filepath.Join(repo, "policy.bcl"), []byte("const answer 42\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "policy.bcl")
	gitTestCommand(t, repo, "commit", "--quiet", "-m", "initial policy")
	commit := gitTestCommand(t, repo, "rev-parse", "HEAD")
	entrypoint := filepath.Join(dir, "main.bcl")
	lockfile := filepath.Join(dir, "bcl.lock")
	cache := filepath.Join(dir, "cache")
	source := fmt.Sprintf("git::%s?ref=%s", repo, commit)
	contents := fmt.Sprintf("module \"dependency\" { source %q }\n", source)
	if err := os.WriteFile(entrypoint, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	if err := FetchModules(entrypoint, lockfile, &ModuleFetchOptions{CacheDir: cache}); err != nil {
		t.Fatal(err)
	}
	lock, err := ReadLockfile(lockfile)
	if err != nil {
		t.Fatal(err)
	}
	if len(lock.Modules) != 1 || lock.Modules[0].Commit != commit || lock.Modules[0].Checksum != "git:"+commit {
		t.Fatalf("git lock entry is not pinned: %#v", lock.Modules)
	}
	if diags := VerifyModules(lockfile, &ModuleVerifyOptions{CacheDir: cache}); len(diags) != 0 {
		t.Fatalf("verified module produced diagnostics: %#v", diags)
	}
	lock.Modules[0].Commit = strings.Repeat("0", len(commit))
	if err := WriteLockfile(lockfile, lock); err != nil {
		t.Fatal(err)
	}
	diags := VerifyModules(lockfile, &ModuleVerifyOptions{CacheDir: cache})
	if len(diags) == 0 || !strings.Contains(diags[0].Message, "commit mismatch") {
		t.Fatalf("tampered commit was not rejected: %#v", diags)
	}
}

func TestFetchGitModuleRequiresAllowlistedHostAndRevision(t *testing.T) {
	dir := t.TempDir()
	entrypoint := filepath.Join(dir, "main.bcl")
	lockfile := filepath.Join(dir, "bcl.lock")
	source := "git::https://blocked.example/policy.git?ref=deadbeef"
	if err := os.WriteFile(entrypoint, []byte(fmt.Sprintf("module \"dependency\" { source %q }\n", source)), 0644); err != nil {
		t.Fatal(err)
	}
	err := FetchModules(entrypoint, lockfile, &ModuleFetchOptions{
		CacheDir:     filepath.Join(dir, "cache"),
		AllowedHosts: []string{"github.com"},
	})
	if err == nil || !strings.Contains(err.Error(), "blocked.example") {
		t.Fatalf("disallowed Git host error = %v", err)
	}
	if err := os.WriteFile(entrypoint, []byte("module \"dependency\" { source \"git::https://github.com/org/policy.git\" }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	err = FetchModules(entrypoint, lockfile, &ModuleFetchOptions{
		CacheDir:     filepath.Join(dir, "cache"),
		AllowedHosts: []string{"github.com"},
	})
	if err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("un-pinned Git source error = %v", err)
	}
}
