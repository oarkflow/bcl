# @oarkflow/bcl — TypeScript SDK

Typed client for the BCL decision service (`bcl serve`, or
`DecisionService.Handler()` in Go). Zero runtime dependencies; uses global
`fetch` (Node 18+, Deno, Bun, browsers).

```ts
import { BCLClient, BCLServiceError } from "@oarkflow/bcl";

const client = new BCLClient("http://127.0.0.1:8080", {
  headers: { Authorization: `Bearer ${process.env.BCL_TOKEN}` },
});

const result = await client.evaluate("credit_access", {
  applicant: { age: 32, score: 780 },
});
console.log(result.effect, result.allowed, result.reason_code);

const explained = await client.explain("credit_access", {
  applicant: { age: 32, score: 650 },
});
console.log(explained.trace);

const report = await client.batch("credit_access", [
  { id: "prime", input: { applicant: { age: 32, score: 780 } },
    expect: { effect: "allow" } },
  { id: "weak", input: { applicant: { age: 32, score: 650 } },
    expect: { effect: "deny" } },
]);
console.log(report.failed_count ?? 0, report.effect_counts);

const gates = await client.gates("credit_access", {
  applicant: { age: 32, score: 780 },
});
console.log("gates passed:", gates.passed);

try {
  await client.evaluate("nope", {});
} catch (err) {
  if (err instanceof BCLServiceError) {
    console.error(err.status, err.code, err.message); // 404 unknown_decision ...
  }
}
```

Methods: `health`, `ready`, `listDecisions`, `evaluate`,
`evaluateWithExtras` (gates/features), `explain`, `batch`, `batchDataset`,
`gates`. Types mirror the Go JSON shapes (`DecisionResult`, `BatchReport`,
`GateReport`, ...). The versioned response envelope is unwrapped for you.

Build from source: `npm install && npm run build` (TypeScript is a
devDependency only).
