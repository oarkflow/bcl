package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestDidCloseEvictsDocument(t *testing.T) {
	var out bytes.Buffer
	s := newServer(strings.NewReader(""), &out)
	uri := "file:///tmp/app.bcl"
	s.setFile(uri, "server {\n  workers 4\n}\n")
	if _, ok := s.files[uri]; !ok {
		t.Fatal("didOpen text was not stored")
	}
	s.handleMessage(rpcMessage{
		Method: "textDocument/didClose",
		Params: json.RawMessage(`{"textDocument":{"uri":"` + uri + `"}}`),
	})
	if _, ok := s.files[uri]; ok {
		t.Fatal("didClose did not evict document text")
	}
	if _, ok := s.index[uri]; ok {
		t.Fatal("didClose did not evict analysis")
	}
	if !strings.Contains(out.String(), "publishDiagnostics") {
		t.Fatalf("didClose should clear diagnostics, output %q", out.String())
	}
}

func TestShutdownExitCodes(t *testing.T) {
	s := newServer(strings.NewReader(""), &bytes.Buffer{})
	s.handleMessage(rpcMessage{Method: "exit"})
	if !s.exited || s.exitCode != 1 {
		t.Fatalf("exit without shutdown: exited=%v code=%d, want true/1", s.exited, s.exitCode)
	}
	s2 := newServer(strings.NewReader(""), &bytes.Buffer{})
	s2.handleMessage(rpcMessage{ID: float64(1), Method: "shutdown"})
	s2.handleMessage(rpcMessage{Method: "exit"})
	if !s2.exited || s2.exitCode != 0 {
		t.Fatalf("exit after shutdown: exited=%v code=%d, want true/0", s2.exited, s2.exitCode)
	}
}

func TestSignatureHelp(t *testing.T) {
	s := newServer(strings.NewReader(""), &bytes.Buffer{})
	uri := "file:///tmp/app.bcl"
	text := "name env(\"APP_ENV\", "
	s.storeFile(uri, text)
	result := s.signatureHelp(uri, position{Line: 0, Character: len(text)})
	help, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("signatureHelp = %#v", result)
	}
	if help["activeParameter"] != 1 {
		t.Fatalf("activeParameter = %v, want 1", help["activeParameter"])
	}
	signatures, ok := help["signatures"].([]any)
	if !ok || len(signatures) != 1 {
		t.Fatalf("signatures = %#v", help["signatures"])
	}
	signature := signatures[0].(map[string]any)
	if label, _ := signature["label"].(string); !strings.Contains(label, "env(") {
		t.Fatalf("signature label %q", label)
	}
	if got := s.signatureHelp(uri, position{Line: 0, Character: 0}); got != nil {
		t.Fatalf("signatureHelp outside call = %#v, want nil", got)
	}
}

func TestServerVersion(t *testing.T) {
	if serverVersion() == "" {
		t.Fatal("serverVersion is empty")
	}
}
