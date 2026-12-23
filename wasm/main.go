//go:build js && wasm

// Command wasm exposes BCL to JavaScript when built with
// GOOS=js GOARCH=wasm. It registers a global `bcl` object:
//
//	bcl.version                          -> "2.0.0"
//	bcl.compile(source)                  -> JSON string {ok, result|error}
//	bcl.evaluate(expression, inputJSON)  -> JSON string {ok, result|error}
//	bcl.evaluateDecision(source, decisionID, inputJSON)
//	                                     -> JSON string {ok, result|error}
//
// Every function returns a JSON string so callers never have to handle Go
// values crossing the boundary. Capabilities are deny-by-default: no env,
// no filesystem, no network, no wall clock unless the document only uses
// pure computation. The build tag keeps this package out of native builds
// and `go test ./...` on linux/darwin/windows.
package main

import (
	"encoding/json"
	"fmt"
	"syscall/js"

	"github.com/oarkflow/bcl"
)

// Version is stamped at release time with
// -ldflags "-X main.Version=2.0.0"; the default matches the current release.
var Version = "2.0.0"

func main() {
	api := map[string]any{
		"version":          Version,
		"compile":          js.FuncOf(compile),
		"evaluate":         js.FuncOf(evaluate),
		"evaluateDecision": js.FuncOf(evaluateDecision),
	}
	js.Global().Set("bcl", js.ValueOf(api))
	// Block forever; the page owns the lifetime. Callbacks above stay
	// registered because the Go runtime never exits.
	select {}
}

func reply(result any, err error) string {
	envelope := map[string]any{"ok": err == nil}
	if err != nil {
		envelope["error"] = err.Error()
	} else {
		envelope["result"] = result
	}
	data, marshalErr := json.Marshal(envelope)
	if marshalErr != nil {
		return fmt.Sprintf(`{"ok":false,"error":%q}`, "encode result: "+marshalErr.Error())
	}
	return string(data)
}

func argString(args []js.Value, i int) (string, error) {
	if i >= len(args) || args[i].Type() != js.TypeString {
		return "", fmt.Errorf("argument %d must be a string", i+1)
	}
	return args[i].String(), nil
}

func compile(_ js.Value, args []js.Value) any {
	source, err := argString(args, 0)
	if err != nil {
		return reply(nil, err)
	}
	normalized, err := bcl.CompileBytes([]byte(source), &bcl.Options{Strict: true})
	if err != nil {
		// Surface diagnostics alongside the error when compilation got
		// far enough to produce them.
		if normalized != nil && len(normalized.Diagnostics) > 0 {
			return reply(map[string]any{"diagnostics": normalized.Diagnostics}, err)
		}
		return reply(nil, err)
	}
	return reply(normalized, nil)
}

func evaluate(_ js.Value, args []js.Value) any {
	expression, err := argString(args, 0)
	if err != nil {
		return reply(nil, err)
	}
	vars := map[string]any{}
	if len(args) > 1 && args[1].Type() == js.TypeString && args[1].String() != "" {
		if err := json.Unmarshal([]byte(args[1].String()), &vars); err != nil {
			return reply(nil, fmt.Errorf("input must be a JSON object: %w", err))
		}
	}
	allowRandom := false
	value, err := bcl.EvalExpr(expression, &bcl.EvalOptions{
		Variables:       vars,
		StrictFunctions: true,
		AllowRandom:     &allowRandom,
	})
	return reply(value, err)
}

func evaluateDecision(_ js.Value, args []js.Value) any {
	source, err := argString(args, 0)
	if err != nil {
		return reply(nil, err)
	}
	decisionID, err := argString(args, 1)
	if err != nil {
		return reply(nil, err)
	}
	input := map[string]any{}
	if len(args) > 2 && args[2].Type() == js.TypeString && args[2].String() != "" {
		if err := json.Unmarshal([]byte(args[2].String()), &input); err != nil {
			return reply(nil, fmt.Errorf("input must be a JSON object: %w", err))
		}
	}
	doc, err := bcl.Parse([]byte(source))
	if err != nil {
		return reply(nil, err)
	}
	program, err := bcl.CompileDecisionDocument(doc, &bcl.Options{Strict: true})
	if err != nil {
		return reply(nil, err)
	}
	result, err := bcl.EvaluateDecision(program, decisionID, input, &bcl.Options{Strict: true})
	return reply(result, err)
}
