# Decision table

A `decision_schema` declares the allowed effects and default; the
`decision_table` rows are evaluated in priority order under `hit_policy first`.

```sh
go run ./cmd/bcl validate examples/next/03-decision-table/decision.bcl
go run ./cmd/bcl test examples/next/03-decision-table/decision.bcl
go run ./cmd/bcl decision eval -decision credit_access -input examples/next/03-decision-table/input.json examples/next/03-decision-table/decision.bcl
```
