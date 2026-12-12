package bcl

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
)

const (
	ReleaseBundleFormatVersion = 1
	MaxReleaseBundleSize       = 32 << 20
	maxReleaseBundleFileSize   = 8 << 20
)

type ReleaseBundleFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SignedReleaseBundle contains the source files and module lock needed to
// reproduce a project build. Fetched module caches are intentionally omitted;
// consumers fetch them from the pinned lock entries and verify their digests.
type SignedReleaseBundle struct {
	FormatVersion int                 `json:"format_version"`
	Project       string              `json:"project"`
	Compiler      string              `json:"compiler"`
	Entrypoints   []string            `json:"entrypoints"`
	Files         []ReleaseBundleFile `json:"files"`
	Digest        string              `json:"digest"`
	PublicKey     []byte              `json:"public_key"`
	Signature     []byte              `json:"signature"`
}

type releaseBundlePayload struct {
	FormatVersion int                 `json:"format_version"`
	Project       string              `json:"project"`
	Compiler      string              `json:"compiler"`
	Entrypoints   []string            `json:"entrypoints"`
	Files         []ReleaseBundleFile `json:"files"`
}

func BuildSignedReleaseBundle(projectDir string, privateKey ed25519.PrivateKey) (*SignedReleaseBundle, error) {
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("release signing key must be an Ed25519 private key")
	}
	project, err := LoadProject(projectDir)
	if err != nil {
		return nil, err
	}
	lockPath := filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
	lock, err := ReadLockfile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("read project lockfile: %w (run `bcl modules lock` and `bcl modules fetch` first)", err)
	}
	for _, diagnostic := range VerifyModules(lockPath, nil) {
		if diagnostic.Severity == "error" {
			return nil, fmt.Errorf("project module verification failed: %s", diagnostic.Message)
		}
	}
	if _, err := project.Compile(&Options{Strict: true, ResolveImports: true, ResolveModules: true}); err != nil {
		return nil, fmt.Errorf("project compilation failed: %w", err)
	}
	files, err := releaseProjectFiles(project, lock)
	if err != nil {
		return nil, err
	}
	bundle := &SignedReleaseBundle{
		FormatVersion: ReleaseBundleFormatVersion,
		Project:       project.Name,
		Compiler:      releaseCompilerVersion(),
		Entrypoints:   append([]string(nil), project.EntryPoints...),
		Files:         files,
		PublicKey:     append([]byte(nil), privateKey.Public().(ed25519.PublicKey)...),
	}
	payload, err := releaseBundleCanonicalPayload(bundle)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(payload)
	bundle.Digest = "sha256:" + hex.EncodeToString(digest[:])
	bundle.Signature = ed25519.Sign(privateKey, digest[:])
	return bundle, nil
}

func releaseProjectFiles(project *Project, lock *Lockfile) ([]ReleaseBundleFile, error) {
	selected := map[string]bool{ProjectManifestName: true, filepath.ToSlash(project.Lockfile): true}
	err := filepath.WalkDir(project.Root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == project.Root {
			return nil
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".bcl", ".schema":
			rel, err := filepath.Rel(project.Root, path)
			if err != nil {
				return err
			}
			selected[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if lock == nil {
		return nil, errors.New("project has no module lockfile")
	}
	copyLock := *lock
	copyLock.Modules = append([]LockEntry(nil), lock.Modules...)
	for i := range copyLock.Modules {
		entry := &copyLock.Modules[i]
		entry.Extracted = ""
		if entry.Kind == "local" && entry.Resolved != "" {
			resolved := entry.Resolved
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(project.Root, resolved)
			}
			rel, err := filepath.Rel(project.Root, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("local module %q resolves outside the project and cannot be included in a portable release", entry.Source)
			}
			entry.Resolved = filepath.ToSlash(rel)
		}
	}
	lockData, err := json.MarshalIndent(&copyLock, "", "  ")
	if err != nil {
		return nil, err
	}
	lockData = append(lockData, '\n')
	contents := map[string][]byte{}
	for rel := range selected {
		if rel == filepath.ToSlash(project.Lockfile) {
			contents[rel] = lockData
			continue
		}
		path := filepath.Join(project.Root, filepath.FromSlash(rel))
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if len(data) > maxReleaseBundleFileSize {
			return nil, fmt.Errorf("release bundle file %q exceeds %d bytes", rel, maxReleaseBundleFileSize)
		}
		contents[rel] = data
	}
	paths := make([]string, 0, len(contents))
	total := 0
	for path, data := range contents {
		if err := validateReleaseBundlePath(path); err != nil {
			return nil, err
		}
		total += len(data)
		if total > MaxReleaseBundleSize/2 {
			return nil, fmt.Errorf("release bundle source exceeds %d bytes", MaxReleaseBundleSize/2)
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	files := make([]ReleaseBundleFile, 0, len(paths))
	for _, path := range paths {
		files = append(files, ReleaseBundleFile{Path: path, Content: string(contents[path])})
	}
	return files, nil
}

func releaseBundleCanonicalPayload(bundle *SignedReleaseBundle) ([]byte, error) {
	return json.Marshal(releaseBundlePayload{
		FormatVersion: bundle.FormatVersion,
		Project:       bundle.Project,
		Compiler:      bundle.Compiler,
		Entrypoints:   bundle.Entrypoints,
		Files:         bundle.Files,
	})
}

func VerifySignedReleaseBundle(bundle *SignedReleaseBundle, trustedKeys []ed25519.PublicKey) error {
	if bundle == nil {
		return errors.New("nil release bundle")
	}
	if bundle.FormatVersion != ReleaseBundleFormatVersion {
		return fmt.Errorf("unsupported release bundle format %d", bundle.FormatVersion)
	}
	if bundle.Project == "" || bundle.Compiler == "" || len(bundle.Files) == 0 {
		return errors.New("release bundle is missing project, compiler, or source files")
	}
	if len(bundle.PublicKey) != ed25519.PublicKeySize || len(bundle.Signature) != ed25519.SignatureSize {
		return errors.New("release bundle has an invalid key or signature size")
	}
	total := 0
	for _, file := range bundle.Files {
		if len(file.Content) > maxReleaseBundleFileSize {
			return fmt.Errorf("release bundle file %q exceeds %d bytes", file.Path, maxReleaseBundleFileSize)
		}
		total += len(file.Content)
		if total > MaxReleaseBundleSize/2 {
			return fmt.Errorf("release bundle source exceeds %d bytes", MaxReleaseBundleSize/2)
		}
	}
	trusted := false
	for _, key := range trustedKeys {
		if bytes.Equal(key, bundle.PublicKey) {
			trusted = true
			break
		}
	}
	if !trusted {
		return errors.New("release bundle signer is not trusted")
	}
	last := ""
	for _, file := range bundle.Files {
		if err := validateReleaseBundlePath(file.Path); err != nil {
			return err
		}
		if file.Path <= last {
			return fmt.Errorf("release bundle files must be unique and sorted: %q", file.Path)
		}
		last = file.Path
	}
	payload, err := releaseBundleCanonicalPayload(bundle)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	wantDigest := "sha256:" + hex.EncodeToString(digest[:])
	if bundle.Digest != wantDigest {
		return fmt.Errorf("release bundle digest mismatch: got %s want %s", bundle.Digest, wantDigest)
	}
	if !ed25519.Verify(ed25519.PublicKey(bundle.PublicKey), digest[:], bundle.Signature) {
		return errors.New("release bundle signature is invalid")
	}
	return nil
}

func validateReleaseBundlePath(path string) error {
	if path == "" || strings.Contains(path, "\\") || filepath.IsAbs(path) {
		return fmt.Errorf("invalid release bundle path %q", path)
	}
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("release bundle path %q escapes its root", path)
	}
	if filepath.ToSlash(clean) != path {
		return fmt.Errorf("release bundle path %q is not canonical", path)
	}
	return nil
}

func WriteSignedReleaseBundle(path string, bundle *SignedReleaseBundle) error {
	if bundle == nil {
		return errors.New("nil release bundle")
	}
	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	if len(data) > MaxReleaseBundleSize {
		return fmt.Errorf("release bundle exceeds %d bytes", MaxReleaseBundleSize)
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0644)
}

func ReadSignedReleaseBundle(path string) (*SignedReleaseBundle, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, MaxReleaseBundleSize+1))
	var bundle SignedReleaseBundle
	if err := decoder.Decode(&bundle); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("release bundle file contains trailing data or exceeds the size limit")
	}
	return &bundle, nil
}

func ExtractSignedReleaseBundle(bundle *SignedReleaseBundle, trustedKeys []ed25519.PublicKey, target string) error {
	if err := VerifySignedReleaseBundle(bundle, trustedKeys); err != nil {
		return err
	}
	if target == "" {
		return errors.New("release extraction target is required")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(abs); err == nil {
		return fmt.Errorf("release extraction target %s already exists", abs)
	} else if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(abs)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".bcl-release-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, file := range bundle.Files {
		if err := validateReleaseBundlePath(file.Path); err != nil {
			return err
		}
		path := filepath.Join(tmp, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		if err := writeNewFile(path, []byte(file.Content)); err != nil {
			return err
		}
	}
	return os.Rename(tmp, abs)
}

func GenerateReleaseSigningKeyPair(privatePath, publicPath string) error {
	if privatePath == "" || publicPath == "" || filepath.Clean(privatePath) == filepath.Clean(publicPath) {
		return errors.New("distinct private and public key paths are required")
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return err
	}
	publicDER, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		return err
	}
	privatePEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	if err := writeNewFile(privatePath, privatePEM); err != nil {
		return err
	}
	if err := writeNewFile(publicPath, publicPEM); err != nil {
		_ = os.Remove(privatePath)
		return err
	}
	if err := os.Chmod(privatePath, 0600); err != nil {
		_ = os.Remove(privatePath)
		_ = os.Remove(publicPath)
		return err
	}
	return nil
}

func ReadReleasePrivateKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("release private key is not PEM encoded")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	private, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("release private key must be Ed25519")
	}
	return private, nil
}

func ReadReleasePublicKey(path string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("release public key is not PEM encoded")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	public, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("release public key must be Ed25519")
	}
	return public, nil
}

func releaseCompilerVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "devel"
}
