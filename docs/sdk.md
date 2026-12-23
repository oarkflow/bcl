# Client SDKs

The decision service (`bcl serve`, or `DecisionService.Handler()` embedded
in a Go program) speaks versioned JSON envelopes over HTTP:

```json
{"api_version": 1, "result": {"effect": "allow", "allowed": true, "evaluated": 2}}
{"api_version": 1, "error": {"code": "unknown_decision", "message": "..."}}
```

Endpoints: `GET /healthz`, `GET /readyz`, `GET /v1/decisions`,
`POST /v1/decisions/{id}/evaluate`, `.../explain`, `.../batch`
(inline cases or a declared dataset). Gates and platform features are
requested through evaluate (`include_gates` / `include_features`).

Official clients unwrap the envelope and raise typed errors:

| Language | Path | Notes |
| --- | --- | --- |
| TypeScript | [`sdk/typescript`](../sdk/typescript/README.md) | zero runtime deps, global `fetch`, typed `DecisionResult`/`BatchReport`/`GateReport` |
| Python | [`sdk/python`](../sdk/python/README.md) | standard library only (`urllib`), TypedDict result shapes |
| Go | the `bcl` package itself | `DecisionService.Evaluate` in-process, or any HTTP client |
| Browser (no server) | [`wasm`](../wasm/README.md) | compile/evaluate/decide client-side, deny-by-default capabilities |

Authentication and TLS are deployment concerns: put the service behind your
gateway/middleware and pass headers through the client's `headers` option.
