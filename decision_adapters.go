package bcl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/oarkflow/convert"
)

type DecisionDatasetAdapter interface {
	OpenDataset(ctx context.Context, source DatasetSource, opts *Options) (DecisionRecordIterator, error)
}

type DecisionDatasetAdapterFunc func(ctx context.Context, source DatasetSource, opts *Options) (DecisionRecordIterator, error)

func (f DecisionDatasetAdapterFunc) OpenDataset(ctx context.Context, source DatasetSource, opts *Options) (DecisionRecordIterator, error) {
	return f(ctx, source, opts)
}

type DecisionRecordIterator interface {
	Next(ctx context.Context) (DecisionCandidate, bool, error)
	Close() error
}

// Dataset caps. A document may lower them via source config
// (max_bytes/max_response_bytes, max_records) but never raise them above the
// hard maxima, so a hostile or broken endpoint cannot exhaust memory.
const (
	DefaultDatasetMaxBytes   = 16 << 20 // 16 MiB
	HardDatasetMaxBytes      = 64 << 20 // 64 MiB
	DefaultDatasetMaxRecords = 100_000
	HardDatasetMaxRecords    = 1_000_000
)

func datasetByteCap(source DatasetSource) int64 {
	capBytes := int64(DefaultDatasetMaxBytes)
	for _, key := range []string{"max_bytes", "max_response_bytes"} {
		if n := intValue(source.Config[key]); n > 0 && n < capBytes {
			capBytes = n
		}
	}
	return capBytes
}

func datasetRecordCap(source DatasetSource) int {
	capRecords := DefaultDatasetMaxRecords
	if n := intValue(source.Config["max_records"]); n > 0 && n < int64(capRecords) {
		capRecords = int(n)
	}
	return capRecords
}

// cappedReader errors once more than limit bytes have been read, instead of
// silently truncating the payload.
type cappedReader struct {
	r     io.Reader
	left  int64
	limit int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		// Distinguish an exactly-at-cap EOF from overflow.
		var probe [1]byte
		n, err := c.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("dataset response exceeds %d byte cap", c.limit)
		}
		return 0, err
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

type cappedCloseReader struct {
	io.Reader
	io.Closer
}

func capDatasetBytes(r closeReader, source DatasetSource) closeReader {
	limit := datasetByteCap(source)
	return &cappedCloseReader{Reader: &cappedReader{r: r, left: limit, limit: limit}, Closer: r}
}

type cappedRecordIterator struct {
	inner DecisionRecordIterator
	limit int
	seen  int
}

func (it *cappedRecordIterator) Next(ctx context.Context) (DecisionCandidate, bool, error) {
	record, ok, err := it.inner.Next(ctx)
	if err != nil || !ok {
		return record, ok, err
	}
	it.seen++
	if it.seen > it.limit {
		return DecisionCandidate{}, false, fmt.Errorf("dataset exceeds %d record cap", it.limit)
	}
	return record, true, nil
}

func (it *cappedRecordIterator) Close() error { return it.inner.Close() }

var decisionDatasetAdapters = struct {
	sync.RWMutex
	m map[string]DecisionDatasetAdapter
}{m: map[string]DecisionDatasetAdapter{}}

var decisionFunctions = struct {
	sync.RWMutex
	m map[string]EvalFunction
}{m: map[string]EvalFunction{}}

func RegisterDecisionFunction(name string, fn EvalFunction) {
	name = strings.TrimSpace(name)
	if name == "" || fn == nil {
		return
	}
	decisionFunctions.Lock()
	defer decisionFunctions.Unlock()
	decisionFunctions.m[name] = fn
}

func RegisterDecisionDatasetAdapter(kind string, adapter DecisionDatasetAdapter) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" || adapter == nil {
		return
	}
	decisionDatasetAdapters.Lock()
	defer decisionDatasetAdapters.Unlock()
	decisionDatasetAdapters.m[kind] = adapter
}

func OpenDecisionDataset(ctx context.Context, program *DecisionProgram, datasetID string, opts *Options) (DecisionRecordIterator, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if program == nil {
		return nil, fmt.Errorf("nil decision program")
	}
	dataset := program.Datasets[datasetID]
	if dataset == nil {
		return nil, fmt.Errorf("unknown dataset %q", datasetID)
	}
	if dataset.Source.Adapter == "" || strings.EqualFold(dataset.Source.Adapter, "inline") {
		return &cappedRecordIterator{inner: &sliceDecisionIterator{records: dataset.Records}, limit: datasetRecordCap(dataset.Source)}, nil
	}
	if !datasetAdapterAllowed(dataset.Source.Adapter, opts) {
		return nil, fmt.Errorf("dataset adapter %q is not allowed", dataset.Source.Adapter)
	}
	adapter, ok := decisionDatasetAdapterFor(dataset.Source.Adapter, opts)
	if !ok {
		return nil, fmt.Errorf("unknown dataset adapter %q", dataset.Source.Adapter)
	}
	iterator, err := adapter.OpenDataset(ctx, dataset.Source, opts)
	if err != nil {
		return nil, err
	}
	return &cappedRecordIterator{inner: iterator, limit: datasetRecordCap(dataset.Source)}, nil
}

func decisionDatasetAdapterFor(kind string, opts *Options) (DecisionDatasetAdapter, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if opts != nil && opts.DecisionDatasetAdapters != nil {
		if adapter := opts.DecisionDatasetAdapters[kind]; adapter != nil {
			return adapter, true
		}
	}
	decisionDatasetAdapters.RLock()
	adapter := decisionDatasetAdapters.m[kind]
	decisionDatasetAdapters.RUnlock()
	if adapter != nil {
		return adapter, true
	}
	switch kind {
	case "inline":
		return DecisionDatasetAdapterFunc(func(_ context.Context, _ DatasetSource, _ *Options) (DecisionRecordIterator, error) {
			return &sliceDecisionIterator{}, nil
		}), true
	case "file":
		return DecisionDatasetAdapterFunc(openFileDecisionDataset), true
	case "http", "https":
		return DecisionDatasetAdapterFunc(openHTTPDecisionDataset), true
	default:
		return nil, false
	}
}

type sliceDecisionIterator struct {
	records []DecisionCandidate
	idx     int
}

func (it *sliceDecisionIterator) Next(ctx context.Context) (DecisionCandidate, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return DecisionCandidate{}, false, err
		}
	}
	if it.idx >= len(it.records) {
		return DecisionCandidate{}, false, nil
	}
	record := it.records[it.idx]
	it.idx++
	return record, true, nil
}

func (it *sliceDecisionIterator) Close() error { return nil }

func openFileDecisionDataset(ctx context.Context, source DatasetSource, opts *Options) (DecisionRecordIterator, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := scalarString(source.Config["path"])
	if path == "" {
		path = scalarString(source.Config["url"])
	}
	if path == "" {
		return nil, fmt.Errorf("file dataset source requires path")
	}
	if opts != nil && opts.BaseDir != "" && !filepath.IsAbs(path) {
		path = filepath.Join(opts.BaseDir, path)
	}
	if err := datasetPathAllowed(path, source, opts); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	format := strings.ToLower(firstNonEmpty(scalarString(source.Config["format"]), strings.TrimPrefix(filepath.Ext(path), ".")))
	switch format {
	case "jsonl", "ndjson":
		return newJSONLDecisionIterator(f, source), nil
	case "csv":
		return newCSVDecisionIterator(f, source)
	case "json", "":
		return newJSONDecisionIterator(f, source)
	default:
		_ = f.Close()
		return nil, fmt.Errorf("unsupported file dataset format %q", format)
	}
}

func openHTTPDecisionDataset(ctx context.Context, source DatasetSource, opts *Options) (DecisionRecordIterator, error) {
	url := firstNonEmpty(scalarString(source.Config["url"]), scalarString(source.Config["endpoint"]), scalarString(source.Config["base_url"]))
	if url == "" {
		return nil, fmt.Errorf("http dataset source requires url")
	}
	method := strings.ToUpper(firstNonEmpty(scalarString(source.Config["method"]), "GET"))
	if err := validateHTTPDatasetURL(ctx, url, method, opts); err != nil {
		return nil, err
	}
	var body io.Reader
	if payload := source.Config["body"]; payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range stringMap(source.Config["headers"]) {
		switch http.CanonicalHeaderKey(k) {
		case "Host", "Content-Length", "Connection", "Transfer-Encoding", "Keep-Alive", "Proxy-Authorization":
			continue // managed/hop-by-hop headers are not document-controlled
		}
		req.Header.Set(k, v)
	}
	client := datasetHTTPClient(opts, durationValue(source.Config["timeout"]), method)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if !statusAllowed(resp.StatusCode, intListAny(source.Config["expect_status"])) {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("http dataset source returned %s", resp.Status)
	}
	format := strings.ToLower(firstNonEmpty(scalarString(source.Config["format"]), "json"))
	cappedBody := capDatasetBytes(resp.Body, source)
	if responsePath := scalarString(firstNonNil(source.Config["response_path"], source.Config["records_path"])); responsePath != "" {
		defer resp.Body.Close()
		var payload any
		if err := json.NewDecoder(cappedBody).Decode(&payload); err != nil {
			return nil, err
		}
		return &sliceDecisionIterator{records: candidatesFromAny(lookupAny(payload, responsePath), source)}, nil
	}
	switch format {
	case "jsonl", "ndjson":
		return newJSONLDecisionIterator(cappedBody, source), nil
	case "json", "":
		return newJSONDecisionIterator(cappedBody, source)
	default:
		_ = resp.Body.Close()
		return nil, fmt.Errorf("unsupported http dataset format %q", format)
	}
}

// DefaultExternalTimeout bounds an outbound request when neither the document nor
// the embedder sets one. http.DefaultClient has no timeout at all, so an
// unreachable host used to hang the caller indefinitely.
const DefaultExternalTimeout = 30 * time.Second

func externalHTTPClient(opts *Options, configured time.Duration) *http.Client {
	if opts != nil && opts.HTTPClient != nil {
		return opts.HTTPClient
	}
	timeout := DefaultExternalTimeout
	switch {
	case opts != nil && opts.ExternalTimeout > 0:
		timeout = opts.ExternalTimeout
	case configured > 0:
		timeout = configured
	}
	return &http.Client{Timeout: timeout}
}

// datasetPathAllowed confines a file dataset to the directory of the document
// that declared it. Without this a document could read any file the process can,
// through an absolute path or "../", and return its contents in decision records.
func datasetPathAllowed(path string, source DatasetSource, opts *Options) error {
	var roots []string
	if opts != nil {
		for _, root := range opts.AllowedDatasetRoots {
			if strings.TrimSpace(root) == "*" {
				return nil
			}
			if root = strings.TrimSpace(root); root != "" {
				roots = append(roots, root)
			}
		}
	}
	if len(roots) == 0 {
		switch {
		case source.Root != "":
			roots = append(roots, source.Root)
		case opts != nil && opts.BaseDir != "":
			roots = append(roots, opts.BaseDir)
		default:
			// No document directory is known, so the process's own directory is the
			// only boundary left that is not "anywhere".
			if wd, err := os.Getwd(); err == nil {
				roots = append(roots, wd)
			}
		}
	}
	if len(roots) == 0 {
		return nil
	}
	target := resolvePathForContainment(path)
	for _, root := range roots {
		if pathContains(resolvePathForContainment(root), target) {
			return nil
		}
	}
	return fmt.Errorf("file dataset path %q is outside %s; add a directory to Options.AllowedDatasetRoots to permit it",
		path, strings.Join(roots, ", "))
}

// resolvePathForContainment makes a path absolute and follows symlinks where it
// can, so a link inside an allowed root cannot point outside it.
func resolvePathForContainment(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	// The file may not exist yet; the parent still tells us where it would live.
	if parent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(filepath.Clean(parent), filepath.Base(abs))
	}
	return filepath.Clean(abs)
}

func pathContains(root, target string) bool {
	if root == target {
		return true
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func datasetAdapterAllowed(adapter string, opts *Options) bool {
	if opts == nil || len(opts.AllowedDatasetAdapters) == 0 {
		return true
	}
	adapter = strings.ToLower(strings.TrimSpace(adapter))
	for _, allowed := range opts.AllowedDatasetAdapters {
		if strings.EqualFold(strings.TrimSpace(allowed), adapter) {
			return true
		}
	}
	return false
}

func validateHTTPDatasetPolicy(rawURL, method string, opts *Options) error {
	return validateHTTPDatasetURL(context.Background(), rawURL, method, opts)
}

// validateHTTPDatasetURL enforces the embedder allowlist. An explicitly listed
// host is trusted as named (including 127.0.0.1 for local services); the "*"
// wildcard allows any public host but never loopback, private, link-local,
// multicast or unspecified addresses, nor localhost names.
func validateHTTPDatasetURL(ctx context.Context, rawURL, method string, opts *Options) error {
	if opts != nil && len(opts.AllowedHTTPMethods) > 0 {
		allowed := false
		for _, candidate := range opts.AllowedHTTPMethods {
			if strings.EqualFold(strings.TrimSpace(candidate), method) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("http dataset method %q is not allowed", method)
		}
	}
	// A document names the URL, so reaching the network needs the embedder's
	// explicit consent rather than its explicit refusal.
	if opts == nil || len(opts.AllowedHTTPHosts) == 0 {
		return fmt.Errorf("http datasets are not enabled: list the hosts a document may reach in Options.AllowedHTTPHosts (or %q to allow any)", "*")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("http dataset url scheme %q is not allowed", parsed.Scheme)
	}
	if parsed.User != nil {
		return fmt.Errorf("http dataset url must not contain credentials")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return fmt.Errorf("http dataset url requires a host")
	}
	wildcard := false
	for _, allowed := range opts.AllowedHTTPHosts {
		allowed = strings.TrimSpace(allowed)
		if allowed == "*" {
			wildcard = true
			continue
		}
		if strings.EqualFold(allowed, host) {
			return nil // explicitly named host is trusted
		}
	}
	if !wildcard {
		return fmt.Errorf("http dataset host %q is not allowed; add it to Options.AllowedHTTPHosts", host)
	}
	return checkPublicHost(ctx, host)
}

func isPrivateOrReservedIP(ip net.IP) bool {
	return ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast()
}

func checkPublicHost(ctx context.Context, host string) error {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return fmt.Errorf("http dataset host %q is local and not allowed under wildcard allowlist; name it explicitly in Options.AllowedHTTPHosts to permit it", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateOrReservedIP(ip) {
			return fmt.Errorf("http dataset host %q is a private/reserved address and not allowed under wildcard allowlist; name it explicitly in Options.AllowedHTTPHosts to permit it", host)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("http dataset host %q: %w", host, err)
	}
	for _, addr := range ips {
		if isPrivateOrReservedIP(addr.IP) {
			return fmt.Errorf("http dataset host %q resolves to private/reserved address %s and is not allowed under wildcard allowlist", host, addr.IP)
		}
	}
	return nil
}

// datasetHTTPClient returns a client that revalidates every redirect target
// against the same policy and, for the default transport, validates the
// resolved IP at dial time so DNS rebinding cannot swap in a private address
// after validation. A caller-supplied client keeps its transport (dial-level
// rebinding protection is then the caller's responsibility) but still gets
// redirect revalidation.
func datasetHTTPClient(opts *Options, configured time.Duration, method string) *http.Client {
	base := externalHTTPClient(opts, configured)
	client := *base
	previous := base.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("http dataset: too many redirects")
		}
		if err := validateHTTPDatasetURL(req.Context(), req.URL.String(), req.Method, opts); err != nil {
			return err
		}
		if previous != nil {
			return previous(req, via)
		}
		return nil
	}
	if opts == nil || opts.HTTPClient == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		dialer := &net.Dialer{Timeout: 10 * time.Second}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			explicit := false
			wildcard := false
			if opts != nil {
				for _, allowed := range opts.AllowedHTTPHosts {
					allowed = strings.TrimSpace(allowed)
					if allowed == "*" {
						wildcard = true
					} else if strings.EqualFold(allowed, host) {
						explicit = true
					}
				}
			}
			if explicit || !wildcard {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, resolved := range ips {
				if isPrivateOrReservedIP(resolved.IP) {
					return nil, fmt.Errorf("http dataset host %q resolves to private/reserved address %s", host, resolved.IP)
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("http dataset host %q did not resolve", host)
			}
			return nil, lastErr
		}
		client.Transport = transport
	}
	return &client
}

type closeReader interface {
	io.Reader
	io.Closer
}

type jsonArrayDecisionIterator struct {
	closer io.Closer
	dec    *json.Decoder
	source DatasetSource
	done   bool
}

func newJSONDecisionIterator(r closeReader, source DatasetSource) (DecisionRecordIterator, error) {
	br := bufio.NewReader(r)
	for {
		b, err := br.Peek(1)
		if err != nil {
			_ = r.Close()
			return nil, err
		}
		if b[0] != ' ' && b[0] != '\n' && b[0] != '\r' && b[0] != '\t' {
			break
		}
		_, _ = br.ReadByte()
	}
	if b, _ := br.Peek(1); len(b) == 1 && b[0] == '[' {
		dec := json.NewDecoder(br)
		if _, err := dec.Token(); err != nil {
			_ = r.Close()
			return nil, err
		}
		return &jsonArrayDecisionIterator{closer: r, dec: dec, source: source}, nil
	}
	defer r.Close()
	var payload any
	if err := json.NewDecoder(br).Decode(&payload); err != nil {
		return nil, err
	}
	return &sliceDecisionIterator{records: candidatesFromAny(payload, source)}, nil
}

func (it *jsonArrayDecisionIterator) Next(ctx context.Context) (DecisionCandidate, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return DecisionCandidate{}, false, err
		}
	}
	if it.done || !it.dec.More() {
		it.done = true
		return DecisionCandidate{}, false, nil
	}
	var item any
	if err := it.dec.Decode(&item); err != nil {
		return DecisionCandidate{}, false, err
	}
	return candidateFromAny(item, it.source), true, nil
}

func (it *jsonArrayDecisionIterator) Close() error {
	if it.closer == nil {
		return nil
	}
	return it.closer.Close()
}

type jsonlDecisionIterator struct {
	closer  io.Closer
	scanner *bufio.Scanner
	source  DatasetSource
}

func newJSONLDecisionIterator(r closeReader, source DatasetSource) DecisionRecordIterator {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	return &jsonlDecisionIterator{closer: r, scanner: scanner, source: source}
}

func (it *jsonlDecisionIterator) Next(ctx context.Context) (DecisionCandidate, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return DecisionCandidate{}, false, err
		}
	}
	for it.scanner.Scan() {
		line := bytes.TrimSpace(it.scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var item any
		if err := json.Unmarshal(line, &item); err != nil {
			return DecisionCandidate{}, false, err
		}
		return candidateFromAny(item, it.source), true, nil
	}
	if err := it.scanner.Err(); err != nil {
		return DecisionCandidate{}, false, err
	}
	return DecisionCandidate{}, false, nil
}

func (it *jsonlDecisionIterator) Close() error { return it.closer.Close() }

type csvDecisionIterator struct {
	closer  io.Closer
	reader  *csv.Reader
	headers []string
	source  DatasetSource
}

func newCSVDecisionIterator(r closeReader, source DatasetSource) (DecisionRecordIterator, error) {
	reader := csv.NewReader(r)
	headers, err := reader.Read()
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return &csvDecisionIterator{closer: r, reader: reader, headers: headers, source: source}, nil
}

func (it *csvDecisionIterator) Next(ctx context.Context) (DecisionCandidate, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return DecisionCandidate{}, false, err
		}
	}
	row, err := it.reader.Read()
	if err == io.EOF {
		return DecisionCandidate{}, false, nil
	}
	if err != nil {
		return DecisionCandidate{}, false, err
	}
	m := map[string]any{}
	for i, header := range it.headers {
		if i < len(row) {
			m[header] = parseCSVScalar(row[i])
		}
	}
	return candidateFromMap(m, it.source), true, nil
}

func (it *csvDecisionIterator) Close() error { return it.closer.Close() }

func candidatesFromAny(v any, source DatasetSource) []DecisionCandidate {
	items := asAnySlice(v)
	out := make([]DecisionCandidate, 0, len(items))
	for _, item := range items {
		out = append(out, candidateFromAny(item, source))
	}
	return out
}

func candidateFromAny(v any, source DatasetSource) DecisionCandidate {
	if m, ok := v.(map[string]any); ok {
		return candidateFromMap(m, source)
	}
	return DecisionCandidate{Facts: map[string]any{"value": v}}
}

func candidateFromMap(m map[string]any, source DatasetSource) DecisionCandidate {
	idPath := firstNonEmpty(scalarString(source.Config["id_path"]), "id")
	factsPath := scalarString(source.Config["facts_path"])
	id := scalarString(lookupAny(m, idPath))
	var facts map[string]any
	if factsPath != "" {
		facts, _ = lookupAny(m, factsPath).(map[string]any)
	} else if nested, ok := m["facts"].(map[string]any); ok {
		facts = nested
	} else if nested, ok := m["input"].(map[string]any); ok {
		facts = nested
	}
	if facts == nil {
		facts = map[string]any{}
		for k, v := range m {
			if k != idPath {
				facts[k] = v
			}
		}
	}
	return DecisionCandidate{ID: id, Facts: facts}
}

func parseCSVScalar(s string) any {
	if i, err := convert.ToInt64(s); err == nil {
		return i
	}
	if f, err := convert.ToFloat64(s); err == nil {
		return f
	}
	if b, err := convert.ToBool(s); err == nil {
		return b
	}
	return s
}

func lookupAny(v any, path string) any {
	if path == "" {
		return v
	}
	if m, ok := v.(map[string]any); ok {
		return lookup(m, path)
	}
	return nil
}

func stringMap(v any) map[string]string {
	out := map[string]string{}
	for k, value := range decisionMapValue(v) {
		out[k] = scalarString(value)
	}
	return out
}

func intListAny(v any) []int {
	var out []int
	for _, item := range asAnySlice(v) {
		if n := intValue(item); n != 0 {
			out = append(out, int(n))
		}
	}
	return out
}

func statusAllowed(status int, allowed []int) bool {
	if len(allowed) == 0 {
		return status >= 200 && status < 300
	}
	for _, code := range allowed {
		if status == code {
			return true
		}
	}
	return false
}

func durationValue(v any) time.Duration {
	switch x := v.(type) {
	case time.Duration:
		return x
	case int64:
		return time.Duration(x) * time.Second
	case int:
		return time.Duration(x) * time.Second
	case float64:
		return time.Duration(x * float64(time.Second))
	case string:
		d, _ := time.ParseDuration(x)
		return d
	default:
		return 0
	}
}

func firstNonNil(values ...any) any {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}
