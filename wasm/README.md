# BCL in WebAssembly

The same Go implementation, compiled for the browser (or any JS host with
WebAssembly): compile documents, evaluate expressions and run decision
programs client-side with deny-by-default capabilities (no env, filesystem,
network or wall clock).

## Build

```sh
GOOS=js GOARCH=wasm go build -o bcl.wasm ./wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" .
# or, as a Makefile snippet:
# wasm:
#	GOOS=js GOARCH=wasm go build -trimpath -ldflags "-s -w" -o dist/bcl.wasm ./wasm
#	cp "$$(go env GOROOT)/lib/wasm/wasm_exec.js" dist/
```

The package carries a `js && wasm` build tag, so native builds and
`go test ./...` ignore it.

## Use

```html
<script src="wasm_exec.js"></script>
<script>
  const go = new Go();
  WebAssembly.instantiateStreaming(fetch("bcl.wasm"), go.importObject)
    .then(({ instance }) => {
      go.run(instance); // registers globalThis.bcl, then blocks
      console.log(bcl.version); // "2.0.0"

      const compiled = JSON.parse(bcl.compile(`
        server { host "example.com" port 8443 }
      `));
      console.log(compiled.ok, compiled.result.body.server.port); // true 8443

      const value = JSON.parse(bcl.evaluate("price * qty", '{"price": 12, "qty": 3}'));
      console.log(value.result); // 36

      const decision = JSON.parse(bcl.evaluateDecision(source, "credit_access",
        JSON.stringify({ applicant: { age: 32, score: 780 } })));
      console.log(decision.result.effect, decision.result.allowed);
    });
</script>
```

## API

Every function returns a JSON **string**: `{"ok":true,"result":...}` or
`{"ok":false,"error":"..."}` (compile failures also include
`result.diagnostics` when available).

| Member | Signature | Result |
| --- | --- | --- |
| `bcl.version` | string | library version |
| `bcl.compile` | `(source: string)` | normalized document (body, blocks, diagnostics) |
| `bcl.evaluate` | `(expression: string, inputJSON?: string)` | expression value |
| `bcl.evaluateDecision` | `(source: string, decisionID: string, inputJSON?: string)` | `DecisionResult` |

Strict mode is on and randomness (`uuid()`) is denied; documents that need
env/time/filesystem capabilities belong on the server, not in the browser.
