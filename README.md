# BCL

A configuration language for Go, and a decision engine that runs on it.

BCL reads like a config file and behaves like a small typed language: blocks and
assignments, schemas that validate them, expressions and pattern matching,
modules with a lockfile, and profiles that layer environment-specific overrides.
On top of that sits a decision engine — decision tables, rule sets, bundles,
datasets and gates — for policy that belongs in a reviewable file rather than in
code.

It has one third-party dependency, no cgo, and ships a language server and a
VS Code extension (in [`editors/vscode`](editors/vscode)). Documentation lives
in [`docs/`](docs/README.md); runnable examples in
[`examples/next`](examples/next/README.md).

```bcl
# A comment, preserved by the formatter.
server {
  address ":8080"
  workers 4
}

schema server {
  required address string
  optional workers int default 1 min 1 max 64
}
```

## Install

```sh
go get github.com/oarkflow/bcl          # library
go install github.com/oarkflow/bcl/cmd/bcl@latest      # CLI
go install github.com/oarkflow/bcl/cmd/bcl-lsp@latest  # language server
```

## Using it from Go

Decode into a struct, the way you would with `encoding/json`:

```go
type Server struct {
    Address string `bcl:"address"`
    Workers int    `bcl:"workers"`
}

var cfg struct {
    Server Server `bcl:"server"`
}
if err := bcl.Unmarshal(src, &cfg); err != nil {
    return err
}
```

For flat structs and hot data paths that contain only top-level string, bool,
and signed integer assignments, `UnmarshalSimple` avoids the compiler and uses
less memory. It supports up to 16 assignments and returns
`ErrSimpleUnmarshalUnsupported` without changing the destination when the input
needs the full BCL language. Use `Unmarshal` for expressions, blocks, and other
BCL features.

Or compile to a normalized document when you want the diagnostics, the block
index, and the schema results:

```go
normalized, err := bcl.CompileBytes(src, &bcl.Options{
    Strict:         true,
    ResolveImports: true,
    BaseDir:        dir,
})
```

`Options` is also the capability model: env access, wall-clock time, hashing,
encoding, filesystem and network reach are each off or bounded by default. See
[SECURITY.md](SECURITY.md) before compiling a document you did not write.

## The CLI

| Command | What it does |
| --- | --- |
| `bcl version` / `bcl --version` | CLI version |
| `bcl init [dir]` | Scaffold a project with starter document and README |
| `bcl check [path…]` | CI gate: format check + validate + in-language tests |
| `bcl get <path> <file>` | Print the compiled value at a dotted path (`eval` is an alias) |
| `bcl convert -to json\|yaml\|toml\|bcl <file>` | Convert between BCL, JSON, YAML and TOML (output) |
| `bcl codes [BCL0100]` | List or explain diagnostic codes |
| `bcl fmt [-w] [-l] [--check] [-indent n] [-tabs] [path…]` | Format files or a whole directory. `-l` lists what differs; `--check` also exits nonzero; `-canonical` rewrites from the AST instead |
| `bcl lint [--json] <file>` | Diagnostics only |
| `bcl validate [-strict] [--json] <file\|dir\|->` | Validation, including schemas and cross-references; `-` reads stdin |
| `bcl compile [-out x.json] <file\|dir\|->` | Normalized JSON |
| `bcl explain [-input in.json] <file>` | Why the document resolves the way it does |
| `bcl simulate -input in.json <file>` | Evaluate against sample input |
| `bcl test [-json] <file>` | Run `test` blocks |
| `bcl decision eval\|batch\|compare\|gates\|counterfactual` | Evaluate decisions in a readable or versioned JSON CI workflow |
| `bcl project init\|validate\|test` | Create and check a `bcl.project` workspace |
| `bcl serve [-addr 127.0.0.1:8080] <file\|project>` | Serve bounded HTTP decision, batch, and explain endpoints |
| `bcl studio [-root .]` | Open the local browser authoring workspace (loopback only) |
| `bcl release keygen\|pack\|verify\|unpack` | Sign, verify, and extract portable source bundles |
| `bcl export [-format json\|yaml] [-fields …] [-redact …] <file>` | Export with field selection and redaction |
| `bcl codegen [-package p] <file>` | Generate Go types |
| `bcl docs <file>` | Generate documentation |
| `bcl domain <dir>` | Compile a directory as one domain |
| `bcl migrate [-version 1.0] <file>` | Rewrite a document for a target BCL version |
| `bcl modules lock\|fetch\|verify` | Module lockfile operations |

Decision commands return success for either an `allow` or `deny`. Batch cases
with failed expectations, rejected gates, and comparisons with
`--fail-on-change` return a nonzero status for CI. JSON output has a stable
`schema_version` envelope. Each subcommand prints its accepted flags in its usage text.

Commands that compile or evaluate accept explicit `-allow-env` and
`-allow-time` capability flags; defaults preserve each command's historical
behaviour and are tabled in the [CLI reference](docs/cli.md). Pass
`-allow-env=false` to deny. The Go library denies both by default.

For a complete runnable CLI and HTTP walkthrough, start with
[`examples/decision_workflows`](examples/decision_workflows/README.md). It
includes a project manifest, source policies, passing scenarios, batch cases,
a changed candidate, a release gate, and copyable `curl` requests.

### Workspaces and service

`bcl project init` creates a `bcl.project`, starter entrypoint, and lockfile.
The manifest can select entrypoints, a default profile, schema directories,
dataset roots, and scenario directories. `bcl project validate` compiles the
workspace; `bcl project test` runs its JSON/YAML scenarios. Commands that accept
a source file also discover the nearest workspace and use its defaults.

`bcl serve` listens on `127.0.0.1:8080` by default. It serves `/healthz`,
`/readyz`, `/openapi.json`, `/v1/decisions`, and per-decision evaluate, explain,
and batch endpoints. Requests are size bounded and inputs are not logged.
Pass `-addr` explicitly when you need a different bind address, and put remote
deployments behind your own authentication and TLS middleware.

`bcl studio` serves a local-first browser workspace for source editing,
validation, evaluation, explanations, coverage, gate results, scenario tests,
and candidate comparisons. It binds to loopback, edits BCL and schema source
files directly, and saves the original text so comments and declaration order
remain intact.

### Releases and governance

Generate an Ed25519 key pair once, keep the private key outside the repository,
then build and verify a signed release:

```sh
bcl release keygen -private release.key -public release.pub
bcl release pack -key release.key -out release.json ./my-project
bcl release verify -key release.pub release.json
bcl release unpack -key release.pub -to ./verified-source release.json
```

Release bundles include BCL source, schemas, `bcl.project`, and the lockfile;
fetched module caches and dataset contents are not embedded. Bundle verification
requires an explicitly trusted public key.

The optional `controlplane` package provides signed candidate submission,
separate approvals, audit events, shadow comparisons, canary routing,
promotion, and rollback. Its storage and identity are interfaces. It includes
an in-memory store for local use and a `database/sql` PostgreSQL store and
schema for hosted or self-hosted deployments; applications supply their
PostgreSQL driver and identity provider. See
[`controlplane/README.md`](controlplane/README.md).

## Editor support

The VS Code extension lives in [`editors/vscode`](editors/vscode): syntax
highlighting and snippets for `.bcl`/`.schema` files, plus language-server
diagnostics, completion, hover, go-to-definition, references, rename, symbols,
semantic tokens, formatting, code actions and signature help.

```sh
make install-extension     # build the server and CLI, compile and link the extension
```

`make install-extension` bundles the `bcl` and `bcl-lsp` binaries it builds
under `editors/vscode/bin/<os>-<arch>/`, so the linked extension works in any
window on that platform; otherwise set `bcl.serverPath`/`bcl.cliPath` or put
the binaries on `PATH`. Any editor that speaks LSP can run `bcl-lsp --stdio`
directly (`bcl-lsp --version` prints its version).

## Formatting

`bcl fmt` re-indents by real bracket depth, normalizes spacing, and collapses
runs of blank lines. It preserves every comment, every declaration's order, and
every token's text, so formatting never changes what a document means — a
property checked by a fuzz target and by a repository-wide test that compares the
canonical form before and after. It also formats files the validator still
rejects, which is what an editor needs.

A project can fix its own style in a `.bclfmt` file, written in BCL and found by
walking up from the file being formatted (stopping at the repository root):

```bcl
indent 4
tabs false
keep_blank_lines false
```

It beats the editor's own tab settings, because formatting is shared output. A
`-indent` or `-tabs` flag you type beats both.

## Diagnostics

Every diagnostic carries a stable code — `error[BCL0100]: duplicate block a.x` —
so tooling can suppress, explain, or fix a class of problem without matching on
message text. Codes are grouped by the stage that reports them (parsing,
references, schemas, expressions, capabilities, modules, decisions, hygiene),
listed in [`codes.go`](codes.go), and explained by `bcl codes` /
`bcl explain BCL0100`.

## Limits

Parsing recurses once per nesting level, so documents nested deeper than
`bcl.MaxNestingDepth` (512) are refused with a diagnostic. Without that bound a
large enough file exhausts the goroutine stack and ends the process.

## Development

```sh
go test ./...                                                   # suite
go test -race ./...                                             # concurrency
go test -run XXX -fuzz FuzzParseFormatCompile -fuzztime 60s .    # fuzzing
go test . ./cmd/bcl-lsp -run XXX -bench . -benchtime 100x        # benchmarks
go run ./cmd/bcl fmt -w .                                        # format BCL sources
```

CI (`.github/workflows/ci.yml`) runs vet, tests, race tests (Linux/macOS), a
BCL format check and `bcl check examples/next` on Linux, macOS and Windows.
See [`CONTRIBUTING.md`](CONTRIBUTING.md) and [`CHANGELOG.md`](CHANGELOG.md);
BCL is MIT-licensed ([`LICENSE`](LICENSE)). Documents declare
`bcl { version "1.0" }`; see the [migration guide](docs/migration.md) for
versioning and edition 2. Runnable edition-2 examples are in `examples/edition2/`.
