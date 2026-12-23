# Edition 2 examples

Runnable examples for the edition-2 language and decision depth.
Verify all of them with:

```sh
bcl check examples/edition2
go run ./examples/edition2/09-scorecard-analysis
```

| File | Shows |
| --- | --- |
| `01-let-fn.bcl` | `let` bindings, destructuring, pure typed `fn` |
| `02-expressions.bcl` | comprehensions, lambdas, `?.`, `??`, ranges, pipes |
| `03-overlays.bcl` | overlays with `extends` and merge strategies (apply via `CompileOptions{Overlay: "production"}`) |
| `04-types.bcl` | type aliases, generics, unions, tuple types in schemas |
| `05-decision-hit-policies.bcl` | `collect_sum` hit policy, score expressions |
| `06-ranking-topk.bcl` | ranking `top_2` selection, tie-breaks, per-metric explanation |
| `09-scorecard-analysis/` | scorecard evaluation with reason codes (Go) |
