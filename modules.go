package bcl

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Lockfile struct {
	Version string      `json:"version"`
	Modules []LockEntry `json:"modules"`
}

type LockEntry struct {
	Source     string `json:"source"`
	Resolved   string `json:"resolved,omitempty"`
	Revision   string `json:"revision,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Version    string `json:"version,omitempty"`
	Checksum   string `json:"checksum,omitempty"`
	Kind       string `json:"kind"`
	Provenance string `json:"provenance,omitempty"`
	ArchiveURL string `json:"archive_url,omitempty"`
	Format     string `json:"format,omitempty"`
	Extracted  string `json:"extracted,omitempty"`
	// ContentChecksum is the deterministic tree hash of the extracted
	// module contents, verified by VerifyLockEntry/VerifyModules so
	// tampering after fetch is detected.
	ContentChecksum string `json:"content_checksum,omitempty"`
}

type ModuleFetchOptions struct {
	CacheDir     string
	Client       *http.Client
	Timeout      time.Duration
	AllowedHosts []string
	Offline      bool
}

type ModuleVerifyOptions struct {
	CacheDir string
}

// GenerateLockfile builds a lockfile for doc, following local imports and
// module sources transitively. Local entries are portable: Source is the
// authored import path (or a path relative to baseDir) and Resolved is
// relative to baseDir, never an absolute machine path.
func GenerateLockfile(doc *Document, baseDir string) (*Lockfile, error) {
	lock := &Lockfile{Version: "1"}
	seenFiles := map[string]bool{}
	seenEntries := map[string]bool{}
	type work struct {
		doc     *Document
		baseDir string
	}
	queue := []work{{doc: doc, baseDir: baseDir}}
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		for _, source := range documentModuleSources(item.doc) {
			entries := lockEntriesForSource(source, item.baseDir)
			for _, entry := range entries {
				// Rebase Resolved onto the lockfile root for portability.
				if entry.Kind == "local" && entry.Resolved != "" && !filepath.IsAbs(entry.Resolved) {
					abs := filepath.Join(item.baseDir, entry.Resolved)
					if rel, err := filepath.Rel(baseDir, abs); err == nil {
						entry.Resolved = filepath.ToSlash(rel)
					}
					// Follow transitively into local BCL files.
					if !seenFiles[abs] && (strings.HasSuffix(abs, ".bcl") || strings.HasSuffix(abs, ".schema")) {
						seenFiles[abs] = true
						if child, err := ParsePath(abs); err == nil {
							queue = append(queue, work{doc: child, baseDir: filepath.Dir(abs)})
						}
					}
				}
				key := entry.Kind + "\x00" + entry.Source + "\x00" + entry.Resolved
				if seenEntries[key] {
					continue
				}
				seenEntries[key] = true
				lock.Modules = append(lock.Modules, entry)
			}
		}
	}
	sort.SliceStable(lock.Modules, func(i, j int) bool {
		if lock.Modules[i].Resolved != lock.Modules[j].Resolved {
			return lock.Modules[i].Resolved < lock.Modules[j].Resolved
		}
		return lock.Modules[i].Source < lock.Modules[j].Source
	})
	return lock, nil
}

func documentModuleSources(doc *Document) []string {
	var sources []string
	var walk func([]Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *ImportDecl:
				sources = append(sources, x.Path)
			case *Block:
				if x.Type == "module" {
					for _, item := range x.Body {
						if a, ok := item.(*Assignment); ok && a.Name == "source" {
							if lit, ok := a.Value.(*Literal); ok {
								if str, ok := lit.Data.(string); ok {
									sources = append(sources, str)
								}
							}
						}
					}
				}
				walk(x.Body)
			}
		}
	}
	if doc != nil {
		walk(doc.Items)
	}
	return sources
}

func WriteLockfile(path string, lock *Lockfile) error {
	b, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0644)
}

func ReadLockfile(path string) (*Lockfile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lock Lockfile
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, err
	}
	return &lock, nil
}

func (l *Lockfile) Find(source string) *LockEntry {
	if l == nil {
		return nil
	}
	for i := range l.Modules {
		if l.Modules[i].Source == source || l.Modules[i].Resolved == source {
			return &l.Modules[i]
		}
	}
	// Portable entries store paths relative to the lockfile root while
	// callers may query with a path relative to an importing file; accept a
	// unique suffix match (checksum verification still guards content).
	clean := filepath.ToSlash(filepath.Clean(source))
	var match *LockEntry
	for i := range l.Modules {
		for _, candidate := range []string{l.Modules[i].Source, l.Modules[i].Resolved} {
			c := filepath.ToSlash(filepath.Clean(candidate))
			if strings.HasSuffix(c, "/"+clean) || strings.HasSuffix(clean, "/"+c) {
				if match != nil && match != &l.Modules[i] {
					return nil // ambiguous
				}
				match = &l.Modules[i]
			}
		}
	}
	return match
}

func VerifyLockEntry(entry LockEntry) error {
	if entry.Kind == "git" {
		if entry.Commit == "" || entry.Checksum == "" || entry.Resolved == "" || entry.Extracted == "" {
			return fmt.Errorf("git module %q is locked but does not have a fetched, pinned commit", entry.Source)
		}
		return verifyGitModule(entry.Extracted, entry)
	}
	if entry.Kind != "local" && entry.Extracted != "" {
		// Fetched registry module: verify extracted contents, not mere
		// existence, so post-fetch tampering is detected.
		if entry.ContentChecksum == "" {
			return fmt.Errorf("module %q was fetched without a content checksum; refetch to verify its contents", entry.Source)
		}
		got, err := moduleTreeChecksum(entry.Extracted)
		if err != nil {
			return err
		}
		if got != entry.ContentChecksum {
			return fmt.Errorf("module content checksum mismatch for %s: got %s want %s", entry.Source, got, entry.ContentChecksum)
		}
		return nil
	}
	if entry.Checksum == "" || entry.Resolved == "" {
		return nil
	}
	b, err := readLockResolvedFile(entry.Resolved)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if got != entry.Checksum {
		return fmt.Errorf("lock checksum mismatch for %s: got %s want %s", entry.Resolved, got, entry.Checksum)
	}
	return nil
}

// moduleTreeChecksum hashes a directory deterministically: sorted relative
// paths, each with its file SHA-256. Symlinks are hashed by target text and
// never followed.
func moduleTreeChecksum(root string) (string, error) {
	var files []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			// A fetched git checkout carries its own metadata; registry
			// archives should not, but skip VCS dirs either way.
			if info.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	h := sha256.New()
	for _, rel := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		var digest string
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256([]byte("symlink:" + target))
			digest = hex.EncodeToString(sum[:])
		} else {
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256(data)
			digest = hex.EncodeToString(sum[:])
		}
		fmt.Fprintf(h, "%s\x00%s\n", rel, digest)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// readLockResolvedFile reads a lockfile Resolved path, tolerating the
// historical join of a root-relative path onto an importing directory by
// trying ancestor/suffix combinations when the direct path is missing.
// Checksum verification by the caller guards against wrong-file matches.
func readLockResolvedFile(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil {
		return b, nil
	}
	parts := strings.Split(filepath.ToSlash(path), "/")
	for start := 1; start < len(parts); start++ {
		suffix := filepath.FromSlash(strings.Join(parts[start:], "/"))
		if b, err := os.ReadFile(suffix); err == nil {
			return b, nil
		}
		dir := filepath.Dir(path)
		for dir != "." && dir != string(filepath.Separator) && dir != "" {
			if b, err := os.ReadFile(filepath.Join(dir, suffix)); err == nil {
				return b, nil
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return os.ReadFile(path)
}

func lockEntry(source, baseDir string) LockEntry {
	e := LockEntry{Source: source}
	switch {
	case strings.HasPrefix(source, "git::") || strings.HasSuffix(source, ".git"):
		e.Kind = "git"
		e.Resolved = source
		if i := strings.Index(source, "?ref="); i >= 0 {
			e.Resolved = source[:i]
			e.Revision = source[i+5:]
		}
	case isOCIReference(source):
		// Kind stays "registry" so every existing fetch/verify path
		// (including FetchRemoteModules) routes it; fetchRegistryArchive
		// dispatches oci:// sources to the OCI pull implementation.
		e.Kind = "registry"
		e.Resolved = source
		e.Provenance = "oci"
		if ref, err := parseOCIReference(source); err == nil && !ref.isDigest {
			e.Version = ref.reference
		}
	case strings.Contains(source, "://"):
		e.Kind = "registry"
		e.Resolved = source
		e.Provenance = "remote"
	default:
		e.Kind = "local"
		abs := source
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(baseDir, source)
		}
		abs = filepath.Clean(abs)
		e.Resolved = filepath.ToSlash(source)
		if baseDir != "" {
			if rel, err := filepath.Rel(baseDir, abs); err == nil {
				e.Resolved = filepath.ToSlash(rel)
			}
		} else if filepath.IsAbs(source) {
			e.Resolved = filepath.Base(source)
		}
		if b, err := os.ReadFile(abs); err == nil {
			sum := sha256.Sum256(b)
			e.Checksum = "sha256:" + hex.EncodeToString(sum[:])
		}
	}
	return e
}

func FetchModules(path string, lockfile string, opts *ModuleFetchOptions) error {
	doc, err := ParsePath(path)
	if err != nil {
		return err
	}
	lock, err := GenerateLockfile(doc, filepath.Dir(path))
	if err != nil {
		return err
	}
	if lockfile != "" {
		if existing, err := ReadLockfile(lockfile); err == nil {
			lock = existing
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("read lockfile: %w", err)
		}
	}
	cacheDir := moduleCacheDir("")
	// http.DefaultClient has no timeout, so an unreachable registry hangs the fetch
	// forever rather than failing.
	client := &http.Client{Timeout: DefaultFetchTimeout}
	timeout := DefaultFetchTimeout
	var allowedHosts []string
	offline := false
	if opts != nil {
		if opts.CacheDir != "" {
			cacheDir = opts.CacheDir
		}
		if opts.Client != nil {
			client = opts.Client
		}
		if opts.Timeout > 0 {
			timeout = opts.Timeout
			if opts.Client == nil {
				client = &http.Client{Timeout: timeout}
			}
		}
		allowedHosts = append([]string(nil), opts.AllowedHosts...)
		offline = opts.Offline
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return err
	}
	for i := range lock.Modules {
		entry := &lock.Modules[i]
		if entry.Kind == "local" {
			continue
		}
		if strings.HasPrefix(entry.Source, "git::") || strings.HasSuffix(entry.Source, ".git") {
			if err := fetchGitModule(entry, cacheDir, timeout, allowedHosts, offline); err != nil {
				return err
			}
			continue
		}
		if offline {
			return fmt.Errorf("offline mode: cannot fetch registry module %s", entry.Source)
		}
		if isOCIReference(firstNonEmpty(entry.Resolved, entry.Source)) {
			if err := fetchOCIModuleContext(context.Background(), entry, cacheDir, client, allowedHosts); err != nil {
				return err
			}
			continue
		}
		if err := checkFetchHost(firstNonEmpty(entry.ArchiveURL, entry.Resolved), allowedHosts); err != nil {
			return err
		}
		if err := fetchRegistryArchive(entry, cacheDir, client); err != nil {
			return err
		}
	}
	if lockfile != "" {
		return WriteLockfile(lockfile, lock)
	}
	return nil
}

func fetchGitModule(entry *LockEntry, cacheDir string, timeout time.Duration, allowedHosts []string, offline bool) error {
	return fetchGitModuleContext(context.Background(), entry, cacheDir, timeout, allowedHosts, offline)
}

func fetchGitModuleContext(ctx context.Context, entry *LockEntry, cacheDir string, timeout time.Duration, allowedHosts []string, offline bool) error {
	if entry == nil {
		return fmt.Errorf("nil git module lock entry")
	}
	source := strings.TrimPrefix(entry.Resolved, "git::")
	if source == "" {
		source = strings.TrimPrefix(entry.Source, "git::")
	}
	if err := validateGitSource(source, allowedHosts); err != nil {
		return err
	}
	if entry.Revision == "" || !validGitRevision(entry.Revision) {
		return fmt.Errorf("git module %q requires a pinned, usable ref in ?ref=", entry.Source)
	}
	if timeout <= 0 {
		timeout = DefaultFetchTimeout
	}
	dst := filepath.Join(cacheDir, cacheKey(entry.Source))
	if _, err := os.Stat(dst); err == nil && entry.Commit != "" {
		if err := verifyGitModule(dst, *entry); err != nil {
			return err
		}
		entry.Extracted = dst
		return nil
	}
	if offline {
		return fmt.Errorf("offline mode: verified git module %s is not cached", entry.Source)
	}
	tmpRoot, err := os.MkdirTemp(cacheDir, ".bcl-git-module-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpRoot)
	checkout := filepath.Join(tmpRoot, "checkout")
	if err := runGit(ctx, timeout, "", "clone", "--no-checkout", "--", source, checkout); err != nil {
		return fmt.Errorf("clone git module %s: %w", entry.Source, err)
	}
	if err := runGit(ctx, timeout, checkout, "checkout", "--detach", entry.Revision); err != nil {
		return fmt.Errorf("checkout git module %s at %s: %w", entry.Source, entry.Revision, err)
	}
	commit, err := runGitOutput(ctx, timeout, checkout, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("resolve git module commit %s: %w", entry.Source, err)
	}
	if !validGitCommit(commit) {
		return fmt.Errorf("git module %s returned invalid commit id %q", entry.Source, commit)
	}
	if entry.Commit != "" && !strings.EqualFold(entry.Commit, commit) {
		return fmt.Errorf("git module commit mismatch for %s: got %s want %s", entry.Source, commit, entry.Commit)
	}
	if entry.Checksum != "" && entry.Checksum != "git:"+commit {
		return fmt.Errorf("git module checksum mismatch for %s: got git:%s want %s", entry.Source, commit, entry.Checksum)
	}
	if err := verifyGitModule(checkout, LockEntry{Source: entry.Source, Commit: commit, Checksum: "git:" + commit}); err != nil {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.Rename(checkout, dst); err != nil {
		return err
	}
	entry.Commit = commit
	entry.Checksum = "git:" + commit
	entry.Extracted = dst
	return nil
}

func validGitCommit(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	for _, r := range commit {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

func verifyGitModule(path string, entry LockEntry) error {
	if !validGitCommit(entry.Commit) {
		return fmt.Errorf("git module %q has no pinned commit in lockfile", entry.Source)
	}
	commit, err := runGitOutput(context.Background(), DefaultFetchTimeout, path, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("verify git module %s: %w", entry.Source, err)
	}
	if !strings.EqualFold(commit, entry.Commit) {
		return fmt.Errorf("git module commit mismatch for %s: got %s want %s", entry.Source, commit, entry.Commit)
	}
	if entry.Checksum != "" && !strings.EqualFold(entry.Checksum, "git:"+commit) {
		return fmt.Errorf("git module checksum mismatch for %s: got git:%s want %s", entry.Source, commit, entry.Checksum)
	}
	status, err := runGitOutput(context.Background(), DefaultFetchTimeout, path, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("verify git module worktree %s: %w", entry.Source, err)
	}
	if status != "" {
		return fmt.Errorf("git module %s has a modified or untracked worktree", entry.Source)
	}
	return nil
}

func VerifyModules(lockfile string, opts *ModuleVerifyOptions) []Diagnostic {
	lock, err := ReadLockfile(lockfile)
	if err != nil {
		return []Diagnostic{{Severity: "error", Message: err.Error()}}
	}
	cacheDir := moduleCacheDir("")
	if opts != nil && opts.CacheDir != "" {
		cacheDir = opts.CacheDir
	}
	var diags []Diagnostic
	for _, entry := range lock.Modules {
		if entry.Kind == "local" {
			if entry.Resolved != "" && !filepath.IsAbs(entry.Resolved) {
				entry.Resolved = filepath.Join(filepath.Dir(lockfile), entry.Resolved)
			}
			if err := VerifyLockEntry(entry); err != nil {
				diags = append(diags, Diagnostic{Severity: "error", Message: err.Error()})
			}
			continue
		}
		extracted := entry.Extracted
		if extracted == "" {
			extracted = filepath.Join(cacheDir, cacheKey(entry.Source))
		}
		if entry.Kind == "git" {
			if err := verifyGitModule(extracted, entry); err != nil {
				diags = append(diags, Diagnostic{Severity: "error", Message: err.Error()})
			}
			continue
		}
		verifyEntry := entry
		verifyEntry.Extracted = extracted
		if err := VerifyLockEntry(verifyEntry); err != nil {
			diags = append(diags, Diagnostic{Severity: "error", Message: err.Error()})
		}
	}
	return diags
}

func fetchRegistryArchive(entry *LockEntry, cacheDir string, client *http.Client) error {
	return fetchRegistryArchiveContext(context.Background(), entry, cacheDir, client)
}

func fetchRegistryArchiveContext(ctx context.Context, entry *LockEntry, cacheDir string, client *http.Client) error {
	if isOCIReference(firstNonEmpty(entry.Resolved, entry.Source)) {
		// No allowlist reaches this path (FetchRemoteModules checks the
		// host before calling); FetchModules passes its allowlist through
		// fetchOCIModuleContext directly.
		return fetchOCIModuleContext(ctx, entry, cacheDir, client, nil)
	}
	archiveURL := entry.ArchiveURL
	if archiveURL == "" {
		archiveURL = entry.Resolved
	}
	data, err := readArchiveContext(ctx, archiveURL, client)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if entry.Checksum != "" && entry.Checksum != got {
		return fmt.Errorf("module checksum mismatch for %s: got %s want %s", entry.Source, got, entry.Checksum)
	}
	entry.Checksum = got
	format := archiveFormat(archiveURL, entry.Format)
	if format == "" {
		return fmt.Errorf("unsupported module archive format for %q", archiveURL)
	}
	dst, contentChecksum, err := installModuleArchive(entry, cacheDir, data, format)
	if err != nil {
		return err
	}
	entry.ArchiveURL = archiveURL
	entry.Format = format
	entry.Extracted = dst
	entry.ContentChecksum = contentChecksum
	return nil
}

func readArchive(source string, client *http.Client) ([]byte, error) {
	return readArchiveContext(context.Background(), source, client)
}

func readArchiveContext(ctx context.Context, source string, client *http.Client) ([]byte, error) {
	u, err := url.Parse(source)
	if err == nil && u.Scheme == "file" {
		return readArchiveFile(u.Path)
	}
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("fetch %s: %s", source, resp.Status)
		}
		// Bounded so a hostile or endless response cannot exhaust memory. The
		// extra byte distinguishes "exactly at the cap" from "over it".
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxRegistryResponse+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxRegistryResponse {
			return nil, fmt.Errorf("module archive %s is larger than the %d byte limit", source, maxRegistryResponse)
		}
		return data, nil
	}
	return readArchiveFile(source)
}

func readArchiveFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRegistryResponse+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRegistryResponse {
		return nil, fmt.Errorf("module archive %s is larger than the %d byte limit", path, maxRegistryResponse)
	}
	return data, nil
}

func archiveFormat(source, explicit string) string {
	switch explicit {
	case "zip", "tar.gz", "tgz":
		if explicit == "tgz" {
			return "tar.gz"
		}
		return explicit
	}
	if strings.HasSuffix(source, ".zip") {
		return "zip"
	}
	if strings.HasSuffix(source, ".tar.gz") || strings.HasSuffix(source, ".tgz") {
		return "tar.gz"
	}
	return ""
}

// Archive extraction limits: a small compressed archive must not expand
// into unbounded disk usage (zip/tar bombs).
const (
	maxArchiveFiles      = 10000
	maxArchiveFileBytes  = 64 << 20
	maxArchiveTotalBytes = 256 << 20
)

type archiveBudget struct {
	files int
	total int64
}

func (b *archiveBudget) addFile() error {
	b.files++
	if b.files > maxArchiveFiles {
		return fmt.Errorf("module archive contains more than %d files", maxArchiveFiles)
	}
	return nil
}

func (b *archiveBudget) copy(dst io.Writer, src io.Reader) error {
	remaining := maxArchiveTotalBytes - b.total
	limit := int64(maxArchiveFileBytes)
	if remaining < limit {
		limit = remaining
	}
	written, err := io.Copy(dst, io.LimitReader(src, limit+1))
	b.total += written
	if err != nil {
		return err
	}
	if written > limit {
		return fmt.Errorf("module archive exceeds extraction limits (%d bytes per file, %d bytes total)", maxArchiveFileBytes, maxArchiveTotalBytes)
	}
	return nil
}

func extractArchive(data []byte, format, dst string) error {
	budget := &archiveBudget{}
	switch format {
	case "zip":
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return err
		}
		if len(zr.File) > maxArchiveFiles {
			return fmt.Errorf("module archive contains more than %d files", maxArchiveFiles)
		}
		for _, f := range zr.File {
			if err := extractZipFile(f, dst, budget); err != nil {
				return err
			}
		}
		return nil
	case "tar.gz":
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		defer gr.Close()
		tr := tar.NewReader(gr)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := extractTarFile(h, tr, dst, budget); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported archive format %q", format)
	}
}

func safeArchiveMode(mode os.FileMode) os.FileMode {
	// Strip setuid/setgid/sticky and group/other write bits from archives.
	return mode.Perm() & 0o755
}

func extractZipFile(f *zip.File, dst string, budget *archiveBudget) error {
	target, err := safeExtractPath(dst, f.Name)
	if err != nil {
		return err
	}
	if f.FileInfo().IsDir() {
		return os.MkdirAll(target, 0755)
	}
	if f.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("module archive contains a symlink %q, which is not allowed", f.Name)
	}
	if err := budget.addFile(); err != nil {
		return err
	}
	if f.UncompressedSize64 > maxArchiveFileBytes {
		return fmt.Errorf("module archive file %q exceeds the %d byte limit", f.Name, maxArchiveFileBytes)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeArchiveMode(f.Mode()))
	if err != nil {
		return err
	}
	defer out.Close()
	return budget.copy(out, rc)
}

func extractTarFile(h *tar.Header, r io.Reader, dst string, budget *archiveBudget) error {
	target, err := safeExtractPath(dst, h.Name)
	if err != nil {
		return err
	}
	switch h.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(target, 0755)
	case tar.TypeReg, tar.TypeRegA:
		if err := budget.addFile(); err != nil {
			return err
		}
		if h.Size > maxArchiveFileBytes {
			return fmt.Errorf("module archive file %q exceeds the %d byte limit", h.Name, maxArchiveFileBytes)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeArchiveMode(os.FileMode(h.Mode)))
		if err != nil {
			return err
		}
		defer out.Close()
		return budget.copy(out, r)
	case tar.TypeSymlink, tar.TypeLink:
		return fmt.Errorf("module archive contains a link %q, which is not allowed", h.Name)
	default:
		return nil
	}
}

func safeExtractPath(root, name string) (string, error) {
	clean := filepath.Clean(name)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	target := filepath.Join(root, clean)
	if !strings.HasPrefix(target, filepath.Clean(root)+string(filepath.Separator)) && filepath.Clean(target) != filepath.Clean(root) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	return target, nil
}

func moduleCacheDir(base string) string {
	if base != "" {
		return base
	}
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "bcl", "modules")
	}
	return filepath.Join(os.TempDir(), "bcl-modules")
}

func cacheKey(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

func lockEntriesForSource(source, baseDir string) []LockEntry {
	if isRemoteSource(source) {
		return []LockEntry{lockEntry(source, baseDir)}
	}
	files, err := resolveModuleOrSource(source, baseDir)
	if err != nil {
		return []LockEntry{lockEntry(source, baseDir)}
	}
	out := make([]LockEntry, 0, len(files))
	for _, f := range files {
		entry := lockEntry(f, baseDir)
		if len(files) == 1 {
			entry.Source = source
		} else if baseDir != "" {
			if rel, err := filepath.Rel(baseDir, f); err == nil {
				entry.Source = filepath.ToSlash(rel)
			}
		}
		out = append(out, entry)
	}
	return out
}

func resolveModuleOrSource(source, baseDir string) ([]string, error) {
	if strings.ContainsAny(source, "*?[") {
		return resolveSourceFiles(source, baseDir)
	}
	if !filepath.IsAbs(source) {
		source = filepath.Join(baseDir, source)
	}
	st, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return resolveModuleFiles(source, "")
	}
	return []string{source}, nil
}

type WatchEvent struct {
	Path        string
	Normalized  *Normalized
	Diagnostics []Diagnostic
	Error       error
	Dependency  string
}

type Watcher struct {
	Path     string
	Options  *Options
	Interval time.Duration
}

func Watch(path string, opts *Options, onChange func(WatchEvent)) chan struct{} {
	w := &Watcher{Path: path, Options: opts, Interval: time.Second}
	return w.Start(onChange)
}

func (w *Watcher) Start(onChange func(WatchEvent)) chan struct{} {
	stop := make(chan struct{})
	if w.Interval <= 0 {
		w.Interval = time.Second
	}
	go func() {
		var last time.Time
		tick := time.NewTicker(w.Interval)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				st, err := os.Stat(w.Path)
				if err != nil {
					onChange(WatchEvent{Path: w.Path, Error: err})
					continue
				}
				if st.ModTime().Equal(last) {
					continue
				}
				last = st.ModTime()
				n, err := CompileFile(w.Path, w.Options)
				ev := WatchEvent{Path: w.Path, Normalized: n, Error: err}
				if err != nil {
					if e, ok := err.(ErrorList); ok {
						ev.Diagnostics = e
					}
				}
				onChange(ev)
			}
		}
	}()
	return stop
}
