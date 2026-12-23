package bcl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// OCI registry module sources use the form
//
//	oci://<registry>/<repository>[:<tag>]
//	oci://<registry>/<repository>@sha256:<digest>
//
// Fetching follows the OCI distribution spec pull flow: GET the manifest
// (resolving an index to one image manifest), verify its digest, GET the
// archive layer blob, verify the blob digest against the manifest
// descriptor, then extract through the same budgeted, path-safe extractor
// as registry archives. Anonymous bearer-token challenges
// (WWW-Authenticate: Bearer realm=...,service=...,scope=...) are answered
// with a token request, as public registries such as GHCR require.
//
// Transport policy: HTTPS everywhere, except plain HTTP to a loopback
// registry (local development registries and tests). Redirects (blob
// downloads commonly redirect to object storage) must stay on HTTPS, or
// loopback HTTP; integrity does not depend on the redirect target because
// the blob digest is verified. When an allowlist is configured the
// registry host itself must be on it.
const (
	ociManifestMediaType  = "application/vnd.oci.image.manifest.v1+json"
	ociIndexMediaType     = "application/vnd.oci.image.index.v1+json"
	dockerManifestMedia   = "application/vnd.docker.distribution.manifest.v2+json"
	dockerManifestList    = "application/vnd.docker.distribution.manifest.list.v2+json"
	maxOCIManifestBytes   = 4 << 20
	maxOCITokenBytes      = 1 << 20
	maxOCIRedirects       = 5
	ociAcceptHeader       = ociManifestMediaType + ", " + ociIndexMediaType + ", " + dockerManifestMedia + ", " + dockerManifestList
	ociLayerTarGzip       = "application/vnd.oci.image.layer.v1.tar+gzip"
	ociLayerTar           = "application/vnd.oci.image.layer.v1.tar"
	dockerLayerTarGzip    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	bclModuleLayerMedia   = "application/vnd.bcl.module.v1.tar+gzip"
	bclModuleLayerZipType = "application/vnd.bcl.module.v1.zip"
)

type ociReference struct {
	registry   string // host[:port]
	repository string
	reference  string // tag or sha256:<digest>
	isDigest   bool
	scheme     string
}

func isOCIReference(source string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(source)), "oci://")
}

func parseOCIReference(source string) (ociReference, error) {
	raw := strings.TrimSpace(source)
	if !isOCIReference(raw) {
		return ociReference{}, fmt.Errorf("not an OCI module source: %q", source)
	}
	rest := raw[len("oci://"):]
	// Strip any query (?ref= style pins are for git; OCI pins live in the
	// reference itself).
	if i := strings.Index(rest, "?"); i >= 0 {
		rest = rest[:i]
	}
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return ociReference{}, fmt.Errorf("OCI module source %q needs a repository path: oci://<registry>/<repository>[:<tag>]", source)
	}
	ref := ociReference{registry: strings.ToLower(rest[:slash])}
	path := rest[slash+1:]
	if ref.registry == "" || path == "" {
		return ociReference{}, fmt.Errorf("OCI module source %q needs a registry and repository", source)
	}
	if at := strings.LastIndex(path, "@"); at >= 0 {
		ref.repository = path[:at]
		ref.reference = path[at+1:]
		ref.isDigest = true
		if !validOCIDigest(ref.reference) {
			return ociReference{}, fmt.Errorf("OCI module source %q has an invalid digest %q (want sha256:<64 hex>)", source, ref.reference)
		}
	} else if colon := strings.LastIndex(path, ":"); colon > strings.LastIndex(path, "/") {
		ref.repository = path[:colon]
		ref.reference = path[colon+1:]
	} else {
		ref.repository = path
		ref.reference = "latest"
	}
	if ref.repository == "" || ref.reference == "" {
		return ociReference{}, fmt.Errorf("OCI module source %q needs a repository and reference", source)
	}
	for _, r := range ref.repository {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' || r == '/') {
			return ociReference{}, fmt.Errorf("OCI repository %q contains invalid character %q (repositories are lowercase)", ref.repository, r)
		}
	}
	if strings.Contains(ref.repository, "..") || strings.HasPrefix(ref.repository, "/") || strings.HasSuffix(ref.repository, "/") {
		return ociReference{}, fmt.Errorf("OCI repository %q is not a clean path", ref.repository)
	}
	if !ref.isDigest && !validOCITag(ref.reference) {
		return ociReference{}, fmt.Errorf("OCI tag %q is invalid", ref.reference)
	}
	ref.scheme = "https"
	if isLoopbackHost(ref.registry) {
		ref.scheme = "http"
	}
	return ref, nil
}

func validOCIDigest(d string) bool {
	hexPart, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(hexPart) != 64 {
		return false
	}
	for _, r := range hexPart {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func validOCITag(tag string) bool {
	if len(tag) == 0 || len(tag) > 128 {
		return false
	}
	for i, r := range tag {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_':
		case i > 0 && (r == '.' || r == '-'):
		default:
			return false
		}
	}
	return true
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ociManifest struct {
	MediaType string          `json:"mediaType"`
	Config    *ociDescriptor  `json:"config,omitempty"`
	Layers    []ociDescriptor `json:"layers,omitempty"`
	Manifests []ociDescriptor `json:"manifests,omitempty"`
}

// FetchOCIModule pulls one oci:// module into cacheDir and updates the lock
// entry (checksum = layer blob digest, revision = manifest digest,
// extracted path, content checksum). It is the same code path FetchModules
// uses for oci:// sources.
func FetchOCIModule(entry *LockEntry, cacheDir string, client *http.Client, allowedHosts []string) error {
	return fetchOCIModuleContext(context.Background(), entry, cacheDir, client, allowedHosts)
}

func fetchOCIModuleContext(ctx context.Context, entry *LockEntry, cacheDir string, client *http.Client, allowedHosts []string) error {
	source := firstNonEmpty(entry.Resolved, entry.Source)
	if !isOCIReference(source) {
		source = entry.Source
	}
	ref, err := parseOCIReference(source)
	if err != nil {
		return err
	}
	if err := checkFetchHost(source, allowedHosts); err != nil {
		return err
	}
	if client == nil {
		client = &http.Client{Timeout: DefaultFetchTimeout}
	}
	oci := &ociClient{client: ociRedirectClient(client), ref: ref}

	manifest, manifestDigest, err := oci.pullManifest(ctx, ref.reference)
	if err != nil {
		return fmt.Errorf("pull OCI manifest for %s: %w", entry.Source, err)
	}
	if ref.isDigest && manifestDigest != ref.reference {
		return fmt.Errorf("OCI manifest digest mismatch for %s: got %s want %s", entry.Source, manifestDigest, ref.reference)
	}
	layer, format, err := selectOCILayer(manifest)
	if err != nil {
		return fmt.Errorf("OCI module %s: %w", entry.Source, err)
	}
	if layer.Size > maxRegistryResponse {
		return fmt.Errorf("OCI layer for %s is %d bytes, over the %d byte limit", entry.Source, layer.Size, maxRegistryResponse)
	}
	data, err := oci.pullBlob(ctx, layer.Digest)
	if err != nil {
		return fmt.Errorf("pull OCI layer for %s: %w", entry.Source, err)
	}
	sum := sha256.Sum256(data)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if got != layer.Digest {
		return fmt.Errorf("OCI layer digest mismatch for %s: got %s want %s", entry.Source, got, layer.Digest)
	}
	if layer.Size > 0 && int64(len(data)) != layer.Size {
		return fmt.Errorf("OCI layer size mismatch for %s: got %d bytes want %d", entry.Source, len(data), layer.Size)
	}
	if entry.Checksum != "" && entry.Checksum != got {
		return fmt.Errorf("module checksum mismatch for %s: got %s want %s", entry.Source, got, entry.Checksum)
	}
	if format == "" {
		format = sniffArchiveFormat(data)
	}
	if format == "" {
		return fmt.Errorf("OCI layer for %s is not a zip or tar.gz archive (mediaType %q)", entry.Source, layer.MediaType)
	}
	dst, contentChecksum, err := installModuleArchive(entry, cacheDir, data, format)
	if err != nil {
		return err
	}
	// Kind remains "registry" (see lockEntry) so all fetch/verify paths route it.
	entry.Checksum = got
	entry.Revision = manifestDigest
	if !ref.isDigest {
		entry.Version = ref.reference
	}
	entry.Format = format
	entry.Extracted = dst
	entry.ContentChecksum = contentChecksum
	entry.Provenance = "oci"
	return nil
}

// installModuleArchive extracts data into the module cache slot and returns
// the destination and its content checksum. Shared by registry and OCI
// fetch so both get identical extraction budgets and path safety.
func installModuleArchive(entry *LockEntry, cacheDir string, data []byte, format string) (string, string, error) {
	dst := filepath.Join(cacheDir, cacheKey(entry.Source))
	if err := os.RemoveAll(dst); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dst, 0755); err != nil {
		return "", "", err
	}
	if err := extractArchive(data, format, dst); err != nil {
		return "", "", err
	}
	contentChecksum, err := moduleTreeChecksum(dst)
	if err != nil {
		return "", "", err
	}
	return dst, contentChecksum, nil
}

func selectOCILayer(manifest *ociManifest) (ociDescriptor, string, error) {
	if len(manifest.Layers) == 0 {
		return ociDescriptor{}, "", fmt.Errorf("manifest has no layers")
	}
	var fallback *ociDescriptor
	for i := range manifest.Layers {
		layer := &manifest.Layers[i]
		if !validOCIDigest(layer.Digest) {
			continue
		}
		switch layer.MediaType {
		case bclModuleLayerMedia, ociLayerTarGzip, dockerLayerTarGzip:
			return *layer, "tar.gz", nil
		case bclModuleLayerZipType:
			return *layer, "zip", nil
		case ociLayerTar:
			// Uncompressed tar is not an extractArchive format; only use
			// it if nothing else exists and let sniffing reject it.
			if fallback == nil {
				fallback = layer
			}
		default:
			if strings.Contains(layer.MediaType, "tar") && strings.Contains(layer.MediaType, "gzip") {
				return *layer, "tar.gz", nil
			}
			if strings.Contains(layer.MediaType, "zip") {
				return *layer, "zip", nil
			}
			if fallback == nil {
				fallback = layer
			}
		}
	}
	if fallback != nil {
		return *fallback, "", nil
	}
	return ociDescriptor{}, "", fmt.Errorf("manifest has no layer with a valid sha256 digest")
}

func sniffArchiveFormat(data []byte) string {
	if len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && data[2] == 3 && data[3] == 4 {
		return "zip"
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return "tar.gz"
	}
	return ""
}

// ociRedirectClient clones the client with a redirect policy: at most
// maxOCIRedirects hops, never downgrade https to http except to loopback.
func ociRedirectClient(client *http.Client) *http.Client {
	clone := *client
	previous := client.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxOCIRedirects {
			return fmt.Errorf("OCI fetch stopped after %d redirects", maxOCIRedirects)
		}
		if req.URL.Scheme != "https" && !(req.URL.Scheme == "http" && isLoopbackHost(req.URL.Host)) {
			return fmt.Errorf("OCI fetch redirect to %q refused: only https (or loopback http) is allowed", req.URL.Redacted())
		}
		if previous != nil {
			return previous(req, via)
		}
		return nil
	}
	return &clone
}

type ociClient struct {
	client *http.Client
	ref    ociReference
	token  string
}

func (c *ociClient) url(path string) string {
	return c.ref.scheme + "://" + c.ref.registry + path
}

// get performs one GET with the bearer-token dance: on a 401 challenge it
// fetches an anonymous token from the realm and retries once.
func (c *ociClient) get(ctx context.Context, rawURL, accept string, limit int64) ([]byte, http.Header, error) {
	data, header, status, challenge, err := c.getOnce(ctx, rawURL, accept, limit)
	if err != nil {
		return nil, nil, err
	}
	if status == http.StatusUnauthorized && challenge != "" && c.token == "" {
		token, err := c.fetchToken(ctx, challenge)
		if err != nil {
			return nil, nil, err
		}
		c.token = token
		data, header, status, _, err = c.getOnce(ctx, rawURL, accept, limit)
		if err != nil {
			return nil, nil, err
		}
	}
	if status < 200 || status >= 300 {
		return nil, nil, fmt.Errorf("GET %s: %s", rawURL, http.StatusText(status))
	}
	return data, header, nil
}

func (c *ociClient) getOnce(ctx context.Context, rawURL, accept string, limit int64) ([]byte, http.Header, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, 0, "", err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, nil, 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, resp.StatusCode, "", err
	}
	if int64(len(data)) > limit {
		return nil, nil, resp.StatusCode, "", fmt.Errorf("GET %s: response larger than the %d byte limit", rawURL, limit)
	}
	return data, resp.Header, resp.StatusCode, resp.Header.Get("WWW-Authenticate"), nil
}

// fetchToken answers a Bearer challenge with an anonymous token request.
// The realm must be https (or loopback http), like every other hop.
func (c *ociClient) fetchToken(ctx context.Context, challenge string) (string, error) {
	params := parseBearerChallenge(challenge)
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("OCI registry auth challenge has no realm")
	}
	realmURL, err := url.Parse(realm)
	if err != nil || (realmURL.Scheme != "https" && !(realmURL.Scheme == "http" && isLoopbackHost(realmURL.Host))) {
		return "", fmt.Errorf("OCI token realm %q refused: only https (or loopback http) is allowed", realm)
	}
	query := realmURL.Query()
	if service := params["service"]; service != "" {
		query.Set("service", service)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + c.ref.repository + ":pull"
	}
	query.Set("scope", scope)
	realmURL.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realmURL.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("OCI token request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("OCI token request: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOCITokenBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxOCITokenBytes {
		return "", fmt.Errorf("OCI token response larger than the %d byte limit", maxOCITokenBytes)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return "", fmt.Errorf("OCI token response is not JSON: %w", err)
	}
	token := firstNonEmpty(body.Token, body.AccessToken)
	if token == "" {
		return "", fmt.Errorf("OCI token response contains no token")
	}
	return token, nil
}

func parseBearerChallenge(challenge string) map[string]string {
	params := map[string]string{}
	rest := strings.TrimSpace(challenge)
	if !strings.HasPrefix(strings.ToLower(rest), "bearer") {
		return params
	}
	rest = strings.TrimSpace(rest[len("bearer"):])
	for rest != "" {
		eq := strings.Index(rest, "=")
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(rest[:eq])
		rest = rest[eq+1:]
		var value string
		if strings.HasPrefix(rest, "\"") {
			end := strings.Index(rest[1:], "\"")
			if end < 0 {
				break
			}
			value = rest[1 : 1+end]
			rest = strings.TrimSpace(rest[1+end+1:])
			rest = strings.TrimPrefix(rest, ",")
			rest = strings.TrimSpace(rest)
		} else {
			end := strings.Index(rest, ",")
			if end < 0 {
				value = strings.TrimSpace(rest)
				rest = ""
			} else {
				value = strings.TrimSpace(rest[:end])
				rest = strings.TrimSpace(rest[end+1:])
			}
		}
		params[strings.ToLower(key)] = value
	}
	return params
}

// pullManifest fetches a manifest by tag or digest, resolving an index to
// a single image manifest (preferring linux/amd64, then platform-less,
// then the first entry). The returned digest is the sha256 of the image
// manifest bytes actually used, cross-checked against the registry's
// Docker-Content-Digest header when present.
func (c *ociClient) pullManifest(ctx context.Context, reference string) (*ociManifest, string, error) {
	rawURL := c.url("/v2/" + c.ref.repository + "/manifests/" + reference)
	data, header, err := c.get(ctx, rawURL, ociAcceptHeader, maxOCIManifestBytes)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if declared := header.Get("Docker-Content-Digest"); declared != "" && declared != digest {
		return nil, "", fmt.Errorf("manifest digest mismatch: registry declared %s, body hashes to %s", declared, digest)
	}
	var manifest ociManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, "", fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if len(manifest.Manifests) == 0 {
		return &manifest, digest, nil
	}
	// Index: choose one child manifest and pull it by digest.
	child := chooseIndexManifest(manifest.Manifests)
	if child == nil || !validOCIDigest(child.Digest) {
		return nil, "", fmt.Errorf("manifest index has no child with a valid digest")
	}
	childManifest, childDigest, err := c.pullManifest(ctx, child.Digest)
	if err != nil {
		return nil, "", err
	}
	if childDigest != child.Digest {
		return nil, "", fmt.Errorf("index child manifest digest mismatch: got %s want %s", childDigest, child.Digest)
	}
	return childManifest, childDigest, nil
}

func chooseIndexManifest(manifests []ociDescriptor) *ociDescriptor {
	var platformless, first *ociDescriptor
	for i := range manifests {
		m := &manifests[i]
		if first == nil {
			first = m
		}
		if m.Platform == nil {
			if platformless == nil {
				platformless = m
			}
			continue
		}
		if m.Platform.OS == "linux" && m.Platform.Architecture == "amd64" {
			return m
		}
	}
	if platformless != nil {
		return platformless
	}
	return first
}

func (c *ociClient) pullBlob(ctx context.Context, digest string) ([]byte, error) {
	rawURL := c.url("/v2/" + c.ref.repository + "/blobs/" + digest)
	data, _, err := c.get(ctx, rawURL, "", maxRegistryResponse)
	return data, err
}
