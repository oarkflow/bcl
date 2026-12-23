package bcl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ociTestLayer(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("module \"greeting\" { version \"1\" }\n")
	if err := tw.WriteHeader(&tar.Header{Name: "greeting.bcl", Mode: 0644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func ociDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func ociManifestJSON(layer []byte) []byte {
	manifest := map[string]any{
		"schemaVersion": 2,
		"mediaType":     ociManifestMediaType,
		"config":        map[string]any{"mediaType": "application/vnd.bcl.module.config.v1+json", "digest": ociDigest([]byte("{}")), "size": 2},
		"layers": []map[string]any{
			{"mediaType": bclModuleLayerMedia, "digest": ociDigest(layer), "size": len(layer)},
		},
	}
	data, _ := json.Marshal(manifest)
	return data
}

// fakeOCIRegistry serves one repository "team/greeting" with the given
// manifest/blob behaviour knobs.
type fakeOCIRegistry struct {
	layer        []byte
	manifest     []byte
	blobOverride []byte // serve these bytes instead of layer
	requireToken bool
	redirectBlob string // redirect blob GETs here
	tokenHits    int
}

func (f *fakeOCIRegistry) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			f.tokenHits++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"token":"test-token"}`)
		case strings.HasPrefix(r.URL.Path, "/v2/team/greeting/manifests/"):
			if f.requireToken && r.Header.Get("Authorization") != "Bearer test-token" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/token",service="fake",scope="repository:team/greeting:pull"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", ociManifestMediaType)
			w.Header().Set("Docker-Content-Digest", ociDigest(f.manifest))
			w.Write(f.manifest)
		case strings.HasPrefix(r.URL.Path, "/v2/team/greeting/blobs/"):
			if f.redirectBlob != "" {
				http.Redirect(w, r, f.redirectBlob, http.StatusTemporaryRedirect)
				return
			}
			data := f.layer
			if f.blobOverride != nil {
				data = f.blobOverride
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(data)
		default:
			http.NotFound(w, r)
		}
	})
}

func ociSource(server *httptest.Server, ref string) string {
	return "oci://" + strings.TrimPrefix(server.URL, "http://") + "/team/greeting:" + ref
}

func TestOCIFetchModule(t *testing.T) {
	layer := ociTestLayer(t)
	fake := &fakeOCIRegistry{layer: layer, manifest: ociManifestJSON(layer)}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	entry := lockEntry(ociSource(server, "1.2.3"), "")
	if entry.Kind != "registry" || entry.Provenance != "oci" || entry.Version != "1.2.3" {
		t.Fatalf("lock entry = %+v", entry)
	}
	cache := t.TempDir()
	if err := FetchOCIModule(&entry, cache, server.Client(), nil); err != nil {
		t.Fatal(err)
	}
	if entry.Checksum != ociDigest(layer) {
		t.Fatalf("checksum = %s want %s", entry.Checksum, ociDigest(layer))
	}
	if entry.Revision != ociDigest(fake.manifest) {
		t.Fatalf("revision = %s want manifest digest %s", entry.Revision, ociDigest(fake.manifest))
	}
	if entry.ContentChecksum == "" || entry.Extracted == "" {
		t.Fatalf("entry not completed: %+v", entry)
	}
	data, err := os.ReadFile(filepath.Join(entry.Extracted, "greeting.bcl"))
	if err != nil || !strings.Contains(string(data), "greeting") {
		t.Fatalf("extracted module = %q, %v", data, err)
	}
	if err := VerifyLockEntry(entry); err != nil {
		t.Fatalf("verify fetched OCI module: %v", err)
	}
}

func TestOCIFetchIndexAndBearerToken(t *testing.T) {
	layer := ociTestLayer(t)
	manifest := ociManifestJSON(layer)
	index, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     ociIndexMediaType,
		"manifests": []map[string]any{
			{"mediaType": ociManifestMediaType, "digest": ociDigest(manifest), "size": len(manifest),
				"platform": map[string]any{"os": "linux", "architecture": "amd64"}},
		},
	})
	// Serve the index for the tag, the manifest for its digest.
	fake := &fakeOCIRegistry{layer: layer, manifest: manifest, requireToken: true}
	inner := fake.handler(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/manifests/latest") {
			if r.Header.Get("Authorization") != "Bearer test-token" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/token",service="fake"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", ociIndexMediaType)
			w.Header().Set("Docker-Content-Digest", ociDigest(index))
			w.Write(index)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer server.Close()

	entry := lockEntry(ociSource(server, "latest"), "")
	if err := FetchOCIModule(&entry, t.TempDir(), server.Client(), nil); err != nil {
		t.Fatal(err)
	}
	if fake.tokenHits == 0 {
		t.Fatal("bearer token flow was not exercised")
	}
	if entry.Revision != ociDigest(manifest) {
		t.Fatalf("revision = %s want child manifest digest", entry.Revision)
	}
}

func TestOCIFetchDigestMismatchRejected(t *testing.T) {
	layer := ociTestLayer(t)
	fake := &fakeOCIRegistry{layer: layer, manifest: ociManifestJSON(layer), blobOverride: []byte("tampered")}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	entry := lockEntry(ociSource(server, "1.0.0"), "")
	err := FetchOCIModule(&entry, t.TempDir(), server.Client(), nil)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected digest mismatch, got %v", err)
	}
}

func TestOCIFetchRedirectPolicy(t *testing.T) {
	layer := ociTestLayer(t)
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(layer)
	}))
	defer storage.Close()

	// Redirect to a loopback http storage URL: allowed, digest verified.
	fake := &fakeOCIRegistry{layer: layer, manifest: ociManifestJSON(layer), redirectBlob: storage.URL + "/blob"}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()
	entry := lockEntry(ociSource(server, "1.0.0"), "")
	if err := FetchOCIModule(&entry, t.TempDir(), server.Client(), nil); err != nil {
		t.Fatalf("loopback redirect fetch: %v", err)
	}

	// Redirect downgrading to a non-loopback http host: refused.
	fake.redirectBlob = "http://storage.example.com/blob"
	entry = lockEntry(ociSource(server, "1.0.0"), "")
	err := FetchOCIModule(&entry, t.TempDir(), server.Client(), nil)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect refusal, got %v", err)
	}
}

func TestOCIFetchAllowlistAndReferenceParsing(t *testing.T) {
	layer := ociTestLayer(t)
	fake := &fakeOCIRegistry{layer: layer, manifest: ociManifestJSON(layer)}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	entry := lockEntry(ociSource(server, "1.0.0"), "")
	err := FetchOCIModule(&entry, t.TempDir(), server.Client(), []string{"ghcr.io"})
	if err == nil || !strings.Contains(err.Error(), "AllowedHosts") {
		t.Fatalf("expected allowlist refusal, got %v", err)
	}

	for _, bad := range []string{
		"oci://ghcr.io/Team/Mod:1",          // uppercase repository
		"oci://ghcr.io/team/mod@sha256:xyz", // bad digest
		"oci://ghcr.io",                     // no repository
		"oci://ghcr.io/team/mod:bad tag",    // bad tag
		"https://ghcr.io/team/mod:1",        // not oci
	} {
		if _, err := parseOCIReference(bad); err == nil {
			t.Fatalf("parseOCIReference(%q) should fail", bad)
		}
	}
	ref, err := parseOCIReference("oci://ghcr.io/oarkflow/http:v1.4.0")
	if err != nil || ref.scheme != "https" || ref.repository != "oarkflow/http" || ref.reference != "v1.4.0" {
		t.Fatalf("ref = %+v, %v", ref, err)
	}
	ref, err = parseOCIReference("oci://localhost:5000/team/mod")
	if err != nil || ref.scheme != "http" || ref.reference != "latest" {
		t.Fatalf("loopback ref = %+v, %v", ref, err)
	}
}
