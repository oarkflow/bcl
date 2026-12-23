package bcl

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type apiNextConfig struct {
	Server struct {
		Address string `bcl:"address"`
		Workers int    `bcl:"workers"`
	} `bcl:"server"`
	Name string `bcl:"name"`
}

func TestAPINextCompileContextAndProgram(t *testing.T) {
	src := []byte("bcl { edition 2 }\nname \"billing\"\nserver { address \":8080\" workers 4 }\n")
	prog, err := CompileProgram(context.Background(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prog.Edition() != 2 {
		t.Fatalf("edition = %d, want 2 (inferred from document)", prog.Edition())
	}
	if !strings.HasPrefix(prog.Hash(), "sha256:") || prog.Hash() != prog.Hash() {
		t.Fatalf("hash = %q, want stable sha256:...", prog.Hash())
	}
	if v, ok := prog.Get("server.workers"); !ok || v != int64(4) {
		t.Fatalf("Get(server.workers) = %v, %v", v, ok)
	}
	if _, ok := prog.Get("server.missing"); ok {
		t.Fatal("Get(server.missing) should miss")
	}
	// Body is a copy: mutating it must not mutate the program.
	body := prog.Body()
	body["name"] = "mutated"
	if v, _ := prog.Get("name"); v != "billing" {
		t.Fatalf("program mutated through Body copy: %v", v)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CompileContext(ctx, src, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled CompileContext err = %v, want context.Canceled", err)
	}
	if _, err := DecodeSource[apiNextConfig](ctx, src, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled DecodeSource err = %v", err)
	}
}

func TestAPINextGenericDecodeStrict(t *testing.T) {
	src := []byte("name \"billing\"\nserver { address \":8080\" workers 4 }\n")
	cfg, err := DecodeSource[apiNextConfig](context.Background(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "billing" || cfg.Server.Workers != 4 || cfg.Server.Address != ":8080" {
		t.Fatalf("decoded = %+v", cfg)
	}

	n, err := CompileContext(context.Background(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg2, err := DecodeNormalized[apiNextConfig](n)
	if err != nil || cfg2 != cfg {
		t.Fatalf("DecodeNormalized = %+v, %v", cfg2, err)
	}

	// Strict: unknown field and type mismatch are errors, not silence.
	if _, err := DecodeSource[apiNextConfig](context.Background(),
		[]byte("name \"x\"\nserver { address \":1\" workers 1 bogus true }\n"), nil); err == nil {
		t.Fatal("unknown field should fail strict decode")
	}
	if _, err := DecodeSource[apiNextConfig](context.Background(),
		[]byte("name \"x\"\nserver { address \":1\" workers \"many\" }\n"), nil); err == nil {
		t.Fatal("type mismatch should fail strict decode")
	}
	if _, err := DecodeNormalized[apiNextConfig](nil); err == nil {
		t.Fatal("nil Normalized should error")
	}
}

func TestAPINextCompileWithEditionAndCapabilities(t *testing.T) {
	// Edition 2 forces strict: an unknown schema type fails compilation.
	bad := []byte("schema server { required port itn }\nserver { port 8080 }\n")
	if _, err := CompileWith(context.Background(), bad, CompileOptions{Edition: 2}); err == nil {
		t.Fatal("edition 2 should reject unknown schema type")
	}
	if _, err := CompileWith(context.Background(), bad, CompileOptions{Edition: 3}); err == nil {
		t.Fatal("edition 3 should be rejected")
	}

	// Capabilities are deny-by-default once specified: granting only the
	// env allow-list must not silently grant time.
	co := CompileOptions{Capabilities: Capabilities{EnvAllowList: []string{"APP_ENV"}}}
	opts, err := co.options()
	if err != nil {
		t.Fatal(err)
	}
	if !opts.AllowEnv || opts.AllowTime || opts.AllowHash || opts.AllowEncoding {
		t.Fatalf("capability translation = %+v", opts)
	}
	if _, ok := opts.Env("PATH"); ok {
		t.Fatal("env allow-list leaked PATH")
	}
	// Zero capabilities leave Options untouched.
	co = CompileOptions{Options: Options{AllowEnv: true, AllowTime: true}}
	opts, err = co.options()
	if err != nil || !opts.AllowEnv || !opts.AllowTime {
		t.Fatalf("zero capabilities changed options: %+v, %v", opts, err)
	}
}

const overlayNextSrc = `
overlay "base" {
  server { workers 2 timeout 5 }
  features ["search", "billing"]
  endpoints [ { id "api" url "https://api.example.com" } ]
  legacy true
}
overlay "production" {
  extends "base"
  server { workers 16 }
  features ["billing", "audit-log"]
  endpoints [ { id "api" timeout 2 } { id "metrics" url "https://metrics.example.com" } ]
  merge {
    features append_unique
    endpoints by_id
    legacy delete
  }
}
`

func TestOverlayNextParseAndApply(t *testing.T) {
	overlays, err := ParseOverlays([]byte(overlayNextSrc))
	if err != nil {
		t.Fatal(err)
	}
	if len(overlays) != 2 || overlays[1].Name != "production" ||
		len(overlays[1].Extends) != 1 || overlays[1].Extends[0] != "base" ||
		overlays[1].Merge["features"] != "append_unique" {
		t.Fatalf("parsed overlays = %+v", overlays)
	}

	base := map[string]any{"region": "np", "server": map[string]any{"workers": int64(1), "host": "a"}}
	result, prov, err := ApplyOverlay(base, "production", overlays...)
	if err != nil {
		t.Fatal(err)
	}
	if got := result["server"].(map[string]any)["workers"]; got != int64(16) {
		t.Fatalf("server.workers = %v, want 16", got)
	}
	if got := result["server"].(map[string]any)["timeout"]; got != int64(5) {
		t.Fatalf("server.timeout = %v, want inherited 5", got)
	}
	if got := result["server"].(map[string]any)["host"]; got != "a" {
		t.Fatalf("server.host = %v, want base value kept", got)
	}
	features := result["features"].([]any)
	if len(features) != 3 || features[2] != "audit-log" {
		t.Fatalf("features = %v, want append_unique without duplicate billing", features)
	}
	endpoints := result["endpoints"].([]any)
	if len(endpoints) != 2 {
		t.Fatalf("endpoints = %v, want by_id merge + append", endpoints)
	}
	api := endpoints[0].(map[string]any)
	if api["url"] != "https://api.example.com" || api["timeout"] != int64(2) {
		t.Fatalf("api endpoint = %v, want merged url+timeout", api)
	}
	if _, ok := result["legacy"]; ok {
		t.Fatal("legacy should be deleted")
	}
	// Base not mutated.
	if base["server"].(map[string]any)["workers"] != int64(1) {
		t.Fatal("base map was mutated")
	}

	explain := prov.Explain("server.workers")
	if !strings.Contains(explain, `"production"`) || !strings.Contains(explain, `"base"`) {
		t.Fatalf("Explain(server.workers) = %q", explain)
	}
	if got := prov.Explain("legacy"); !strings.Contains(got, "deleted") {
		t.Fatalf("Explain(legacy) = %q", got)
	}
	if got := prov.Explain("nope"); !strings.Contains(got, "not set") {
		t.Fatalf("Explain(nope) = %q", got)
	}
	if order := prov.Order(); len(order) != 2 || order[0] != "base" || order[1] != "production" {
		t.Fatalf("order = %v", order)
	}
}

func TestOverlayNextStrategiesAndErrors(t *testing.T) {
	base := map[string]any{"tags": []any{"a"}, "n": int64(1)}
	result, _, err := ApplyOverlays(base,
		Overlay{Name: "a", Values: map[string]any{"tags": []any{"b"}, "n": int64(2)},
			Merge: map[string]string{"tags": "append"}},
		Overlay{Name: "b", Extends: []string{"a"}, Values: map[string]any{"n": int64(3)}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(result["tags"].([]any)) != 2 || result["n"] != int64(3) {
		t.Fatalf("result = %v", result)
	}

	if _, _, err := ApplyOverlay(base, "missing"); err == nil {
		t.Fatal("unknown overlay should error")
	}
	if _, _, err := ApplyOverlays(base,
		Overlay{Name: "x", Extends: []string{"y"}},
		Overlay{Name: "y", Extends: []string{"x"}},
	); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle err = %v", err)
	}
	if _, _, err := ApplyOverlays(base,
		Overlay{Name: "x", Extends: []string{"ghost"}},
	); err == nil || !strings.Contains(err.Error(), "unknown overlay") {
		t.Fatalf("unknown extends err = %v", err)
	}
	if _, _, err := ApplyOverlays(base,
		Overlay{Name: "x", Values: map[string]any{"n": int64(2)},
			Merge: map[string]string{"n": "frobnicate"}},
	); err == nil || !strings.Contains(err.Error(), "unknown merge strategy") {
		t.Fatalf("bad strategy err = %v", err)
	}
	if _, _, err := ApplyOverlays(base,
		Overlay{Name: "x", Values: map[string]any{"tags": "notalist"},
			Merge: map[string]string{"tags": "append"}},
	); err == nil {
		t.Fatal("append of non-list should error")
	}
}

func TestOverlayNextCompileWithOverlay(t *testing.T) {
	src := []byte("name \"billing\"\nserver { workers 1 }\n" + overlayNextSrc)
	prog, err := CompileProgramWith(context.Background(), src, CompileOptions{Edition: 2, Overlay: "production"})
	if err != nil {
		t.Fatal(err)
	}
	if prog.Overlay() != "production" || prog.Provenance() == nil {
		t.Fatalf("overlay/provenance = %q / %v", prog.Overlay(), prog.Provenance())
	}
	if v, ok := prog.Get("server.workers"); !ok || v != int64(16) {
		t.Fatalf("server.workers = %v, %v; want overlay value 16", v, ok)
	}
	if v, _ := prog.Get("name"); v != "billing" {
		t.Fatalf("name = %v, want base document value", v)
	}
	cfg, err := DecodeSourceWith[apiNextConfig](context.Background(),
		[]byte("name \"billing\"\nserver { address \":8080\" workers 1 }\n"+
			"overlay \"production\" { server { workers 16 } }\n"),
		CompileOptions{Overlay: "production"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Workers != 16 {
		t.Fatalf("decoded workers = %d, want overlay 16", cfg.Server.Workers)
	}
	if _, err := CompileProgramWith(context.Background(), src,
		CompileOptions{Overlay: "ghost"}); err == nil {
		t.Fatal("unknown overlay in CompileOptions should error")
	}
}
