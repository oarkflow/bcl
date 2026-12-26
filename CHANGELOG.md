# Changelog

All notable changes to BCL are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and releases use
semantic versioning once a first tagged release is cut.

## [Unreleased]

### Added

- Repository packaging: MIT license, contributing guide, ignore rules, and a
  GitHub Actions workflow running vet, tests, race tests and a format check on
  Linux, macOS and Windows.
- A real VS Code extension under `editors/vscode` associating `.bcl` and
  `.schema` files, with language configuration, snippets and syntax
  highlighting; the bundled `bcl`/`bcl-lsp` binaries are built by
  `make install-extension`.
- CLI commands: `version` (also `--version`), `check`, `get`/`eval`,
  `convert`, `codes`/`explain-code`, and `init`; `fmt --check`; stdin (`-`)
  input for `validate`/`compile` (and the new read commands); `--json`
  diagnostics for `validate`/`lint`; explicit `-allow-env`/`-allow-time`
  capability flags on commands that previously enabled them silently.
- LSP: `textDocument/didClose` eviction, `--version`/`--stdio` flags, correct
  shutdown/exit status, and signature help.
- Documentation under `docs/` (language guide, decision guide, CLI reference,
  grammar, migration/edition guide) and runnable examples under
  `examples/next/`.
- `grammar.ebnf` describing the edition-2 core grammar (proposed syntax is
  marked as such; see `docs/migration.md`).

- Edition 2 language: `let` bindings with destructuring, pure typed `fn`
  declarations, comprehensions, lambdas, `?.`/`??`/ranges/pipes, overlays
  with merge strategies and provenance, scorecards, and decision analysis
  (completeness/conflicts/unreachable rules/equivalence counterexamples).
  Examples in `examples/edition2/`.
- Real expression bytecode VM with short-circuit jumps, fuel/depth limits
  and bounded caches; `has_any`/condition evaluation at 0 allocs/op.
- DMN-complete hit policies, score expressions, ranking top-K/normalization/
  tie-breaks, enforced gate transitions, parallel batch, context/budget
  APIs, verified counterfactuals, program hash in every decision result.
- Exact float codec round-trip, strict decode, canonical encoding + content
  hash, binary codec, TOML/YAML/JSON conversion, TypeScript/Python codegen,
  unified verified module fetch with portable transitive lockfiles.
- Modern Go API: `CompileContext`, `Program`, `CompileOptions` with
  capabilities, generic `DecodeNormalized[T]`.

- WASM build (`wasm/`, JS `globalThis.bcl`), OCI registry module fetch
  (`oci://` sources with digest verification), TypeScript and Python SDKs
  (`sdk/`), `@merge(...)` overlay annotations, document `fn`/`let` inside
  decision conditions, scorecards inside decision documents
  (`CompileDecisionSource`), near-spec TOML/YAML with round-trip fidelity.
- Performance: parse 151→30 allocs/op, compile 575→156, decision
  1,000-rule explain-on 13,752→1,018 allocs/op, explain-off 1 alloc/op,
  expression/condition evaluation 0 allocs/op (shared-VM measurements;
  boxed-string interning is a warm-cache effect, cold compile ~237 allocs).

### Fixed

- Block-vs-expression parsing: keyword-named blocks (`map basic { ... }`,
  `field type { ... }`, `errors { ... }`, `import`/`type`/`not` block
  forms) parse as real blocks instead of collapsing to raw `$expr`;
  nested named blocks nest arbitrarily; operand-less garbage (`!!!`)
  errors with position instead of compiling silently.
- Expression assignments evaluate whole: `workers 4 * 2` is 8 (was
  silently `workers: 4` plus a bogus `"*": 2` entry); parenthesized and
  unary assignments (`x (4 + 2)`, `x !true`), arithmetic `let`/`const`/
  param defaults, `**` and unary `+` in expressions; unknown variables
  error under Strict instead of producing `"<nil>..."` strings; bare
  statements evaluate or error under Strict instead of leaking `$expr`.
- One-line schemas parse every field (`schema s { required a string
  optional b int }` no longer swallows `b`).
- Silent-swallow audit: statements captured as raw `$expr` text and
  operator-named assignments left by truncated expressions are now
  positioned errors in validation (so CLI `check`/`validate`/`lint`/`fmt`
  and LSP diagnostics all fail on garbage instead of passing it);
  duplicate assignments in one scope are errors in strict mode (the
  repeatable `action`/`emit`/`ref` command idiom stays legal); a `schema`
  validates unnamed object assignments (`server { ... }`) exactly like
  named blocks instead of silently validating nothing; the formatter
  refuses unbalanced brackets; `Canonicalize` refuses swallowed
  statements instead of emitting invalid BCL; `Marshal` validates
  `$expr`/`$ref`/`$call` markers and rejects operator map keys instead
  of emitting output that does not re-parse; `bcl <command> --help`
  exits 0.
- Unknown schema types, named-schema refs and compositions no longer pass
  silently; numeric literals no longer corrupt (`1e10`, overflow, `1.2.3`);
  const cycles are diagnostics; `.env` is never read without `AllowEnv`;
  redaction actually redacts; diagnostics are deterministic.

### Changed

- README claims now match what ships in the tree; new commands are listed and
  capability defaults are documented.
