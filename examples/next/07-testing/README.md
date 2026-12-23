# Testing with test_matrix

One `test_matrix` block carries several decision cases, each with its own
input and expected effect/reason code. `bcl test` runs them all and exits
nonzero on any failure, so it drops straight into CI.

```sh
go run ./cmd/bcl test examples/next/07-testing/decision.bcl
go run ./cmd/bcl test -json examples/next/07-testing/decision.bcl
```
