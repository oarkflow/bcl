# Decision workflows quickstart

This workspace is a runnable example of BCL project validation, scenarios,
decision evaluation, batch expectations, candidate comparison, release gates,
counterfactual suggestions, and the local HTTP service. It uses only the BCL
CLI and Go standard library.

From this directory, run the commands below. `go run ../../cmd/bcl` builds and
runs the CLI from a checkout; replace it with `bcl` if you installed the CLI.

## Check the workspace and run scenarios

```sh
go run ../../cmd/bcl project validate .
go run ../../cmd/bcl project test .
```

Both scenarios should pass. Validation compiles `main.bcl` and the schema in
`schemas/`; project tests read the JSON files in `scenarios/`. The schema is
also applied to decision inputs when commands compile this project.

## Evaluate one decision

```sh
go run ../../cmd/bcl decision eval -decision credit_access -input data/approved.json .
go run ../../cmd/bcl decision eval -decision credit_access -input data/denied.json -json .
```

Both evaluations exit successfully. The first prints `effect: allow`; the
second returns a versioned JSON response with `effect` set to `deny`. A valid
deny is a successful decision, not a CLI error.

## Run batch expectations

```sh
go run ../../cmd/bcl decision batch -decision credit_access -cases data/cases.json -json .
```

Both named cases should pass. Run this second batch to see a failed CI result:

```sh
go run ../../cmd/bcl decision batch -decision credit_access -cases data/failing-cases.json .
```

It reports `FAIL wrong-expectation` and exits nonzero because the expected
effect is `allow` while the policy returns `deny`.

## Compare a candidate policy

```sh
go run ../../cmd/bcl decision compare -decision credit_access -cases data/compare-cases.json -json main.bcl candidate.bcl
```

The `threshold-change` case changes from allow to deny because the candidate
raises the minimum score from 700 to 750. Add `-fail-on-change` to make that
change return a nonzero exit status for a CI release check.

## Evaluate release gates and counterfactuals

```sh
go run ../../cmd/bcl decision gates -bundle credit_access_bundle .
go run ../../cmd/bcl decision counterfactual -decision credit_access -input data/denied.json .
```

The gate checks the embedded dataset, confirms both explicit policy rows were
exercised, and rejects default-only outcomes. The counterfactual output
suggests the score needed to match the approval rule.

To see a rejected gate and nonzero exit status, run the deliberately invalid
release-gate example:

```sh
go run ../../cmd/bcl decision gates -bundle rejected_demo_bundle .
```

It fails because the gate requires `rule-that-does-not-exist`.

## Run the HTTP service

Start the server in one terminal:

```sh
go run ../../cmd/bcl serve -addr 127.0.0.1:18080 .
```

In another terminal, check readiness and evaluate a decision:

```sh
curl -s http://127.0.0.1:18080/readyz
curl -s -X POST http://127.0.0.1:18080/v1/decisions/credit_access/explain \
  -H 'content-type: application/json' \
  -d '{"input":{"applicant":{"age":32,"score":780}}}'
```

The service binds to loopback by default. `GET /openapi.json` lists its HTTP
contract.
