# Migration and editions

## Versions today

Documents declare their version in a header block:

```bcl
bcl {
  version "1.0"
  strict true
}
```

`bcl migrate -version 1.0 file.bcl` rewrites a document for a target version.
The CLI and language server report their own version with `bcl --version` and
`bcl-lsp --version`; release builds are stamped, development builds report
`dev` (plus a commit suffix when available).

## Compatibility promise

- Existing documents keep compiling and evaluating with the same results.
  Security fixes are never gated behind a version flag.
- Semantic changes ship as opt-in editions or as deprecations with a warning
  period and a machine-applicable fix, and are listed in
  [CHANGELOG.md](../CHANGELOG.md).
- Diagnostic codes are stable: a code keeps its meaning forever and retired
  codes are never reused (`bcl codes`).

## Edition 2 (implemented)

Edition 2 is opt-in per document and makes unknown types/functions compile
errors, enforces short-circuit semantics, and enables `let`/`fn`,
comprehensions, lambdas, optional chaining, ranges, pipes and overlays with
provenance. Runnable examples live in
[`examples/edition2`](../examples/edition2/README.md).

```bcl
bcl { edition 2 strict true }

fn worker_count(cpu int) int => clamp(cpu * 2, 2, 64)
let workers = worker_count(8)
```

From Go, `CompileOptions{Edition: 2}` forces strict compilation, and
`CompileOptions{Overlay: "production"}` applies an overlay chain and records
provenance (`Program.Provenance().Explain("server.workers")`).
`MigrateDocument` stamps `edition`/`version` and refuses unsupported targets
without mutating the document.

Known limits: document `fn`/`let` are not yet visible inside decision rule
conditions; scorecards are parsed via `ParseScorecard` rather than mixed into
decision documents; `@merge(...)` annotations are not parsed (use the
`merge {}` block inside an overlay).
