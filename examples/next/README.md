# BCL examples — next

Runnable examples using only syntax that exists today. From the repository
root, verify the whole tree with the CI gate:

```sh
go run ./cmd/bcl check examples/next
```

| Example | Shows | Verify |
| --- | --- | --- |
| `01-config-schema` | Blocks, assignments, schema validation, in-language test | `go run ./cmd/bcl validate examples/next/01-config-schema/app.bcl` |
| `02-profiles` | Environment profiles and overrides | `go run ./cmd/bcl compile -profile dev examples/next/02-profiles/app.bcl` |
| `03-decision-table` | Decision schema, table rows, reason codes, tests | `go run ./cmd/bcl test examples/next/03-decision-table/decision.bcl` |
| `04-ranking` | Candidate dataset, eligibility rules, weighted ranking | `go run ./cmd/bcl test examples/next/04-ranking/ranking.bcl` |
| `05-datasets-gates` | Inline dataset, bundle and release gate | `go run ./cmd/bcl decision gates -bundle credit_access_bundle examples/next/05-datasets-gates/decision.bcl` |
| `06-modules-project` | Imports, local module with inputs, `bcl.project` workspace | `go run ./cmd/bcl project validate examples/next/06-modules-project` |
| `07-testing` | `test_matrix` cases with expected effects and reason codes | `go run ./cmd/bcl test examples/next/07-testing/decision.bcl` |
| `08-codec` | Go struct decode/encode with `bcl.Unmarshal`/`bcl.Marshal` | `go run ./examples/next/08-codec` |

Each directory has its own README with the exact commands. For the larger
decision-workflow walkthrough (scenarios, batch, compare, HTTP service), see
[`../decision_workflows`](../decision_workflows/README.md).
