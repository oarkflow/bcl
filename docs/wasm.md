# BCL in WebAssembly

BCL compiles to WebAssembly from the same Go implementation — no separate
JS port to drift. Build and usage details live in
[`wasm/README.md`](../wasm/README.md); the short version:

```sh
GOOS=js GOARCH=wasm go build -o bcl.wasm ./wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" .
```

Loading `bcl.wasm` registers `globalThis.bcl`:

| Member | Returns |
| --- | --- |
| `bcl.version` | version string |
| `bcl.compile(source)` | JSON string: normalized document or diagnostics |
| `bcl.evaluate(expression, inputJSON?)` | JSON string: expression value |
| `bcl.evaluateDecision(source, decisionID, inputJSON?)` | JSON string: `DecisionResult` |

All results are JSON strings in an `{ok, result|error}` envelope.

Capabilities are deny-by-default in the browser build: strict mode on, no
env/filesystem/network/wall-clock, `uuid()` denied. That makes it suitable
for playgrounds, form validation and client-side decision previews with the
exact server semantics; anything needing capabilities stays server-side
(see [sdk.md](sdk.md) for calling the decision service instead).
