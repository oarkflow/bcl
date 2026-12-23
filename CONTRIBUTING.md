# Contributing to BCL

Thanks for working on BCL. This guide is the short version; the design
direction lives in the roadmap and in `docs/`.

## Ground rules

- **No silent wrong results.** A feature is implemented when it is parsed,
  validated, evaluated, formatted, documented, exampled and tested — not when
  it merely parses. Parsed-but-unenforced behaviour is a bug.
- **Compatibility by edition.** Existing documents keep working. Semantic
  changes go behind an edition or a deprecation with a machine-applicable fix,
  and are called out in `CHANGELOG.md`.
- **Deterministic by default.** Same source and inputs produce byte-identical
  output and diagnostics. Time, randomness, environment, filesystem and
  network access are explicit capabilities (see `SECURITY.md`).
- **Examples must run.** Every example under `examples/` is verified with the
  CLI (`bcl validate` / `bcl test` / `bcl check`) in CI or by the commands in
  its README.

## Development

```sh
go vet ./...
go test ./...
go test -race ./...
go run ./cmd/bcl fmt --check .
go run ./cmd/bcl check examples/next
```

Fuzz targets live beside the code they cover:

```sh
go test -run XXX -fuzz FuzzParseFormatCompile -fuzztime 60s .
```

## Pull requests

- Keep changes scoped; update docs, examples and `CHANGELOG.md` with the code.
- Add a failing-before/passing-after test for every bug fix.
- Do not commit build output, profiles (`*.out`), `.env` files, or editor
  metadata; `.gitignore` covers the common cases.
- Benchmark claims name the exact versions and hardware measured, and include
  allocations, not only ns/op.
