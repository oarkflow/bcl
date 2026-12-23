# Datasets, bundles and gates

The inline `dataset` is the smoke corpus; the `gate` requires both explicit
rows to be exercised with no default-only outcomes before the bundle ships.

```sh
go run ./cmd/bcl validate examples/next/05-datasets-gates/decision.bcl
go run ./cmd/bcl decision gates -bundle credit_access_bundle examples/next/05-datasets-gates/decision.bcl
```
