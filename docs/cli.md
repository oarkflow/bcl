# BCL CLI reference

```sh
bcl <command> [flags] [args]
bcl --version
bcl help
```

Exit status: `0` success, `1` the command ran and failed (validation errors,
failed tests/gates, formatting differences under `--check`), `2` usage error.
A decision that evaluates to `deny` is a success. `bcl <command> --help`
prints usage and exits `0` without side effects. `check`, `validate`,
`lint` and `fmt` all fail (exit `1`) on source whose statements would be
silently dropped or truncated — garbage is never a green gate.

## Capability flags

Commands that compile or evaluate accept `-allow-env` and `-allow-time`.
Defaults preserve each command's historical behaviour and are listed per
command below; pass `-allow-env=false` or `-allow-time=false` to deny. The Go
library itself denies both unless `Options` grants them — see
[SECURITY.md](../SECURITY.md). Never compile untrusted documents with env,
time, filesystem or network access granted.

## Commands

| Command | Purpose | Capability defaults |
| --- | --- | --- |
| `bcl version [-json]` | Print CLI version (also `bcl --version`) | — |
| `bcl init [dir]` | Scaffold a project: `bcl.project`, starter `main.bcl`, README | — |
| `bcl check [-strict] [path...]` | CI gate: format check + validate + in-language tests for every `.bcl`/`.schema` file (default: `.`) | env+time allowed |
| `bcl fmt [-w] [-l] [--check] [-indent n] [-tabs] [-canonical] [path...]` | Format files/directories; `-l` lists differing files, `--check` also exits nonzero; `-` formats stdin | — |
| `bcl lint [--json] <file\|->` | Diagnostics only | denied |
| `bcl validate [-strict] [--json] <file\|dir\|->` | Schema and cross-reference validation; JSON diagnostics with `--json` | file/stdin denied, directory env allowed |
| `bcl compile [-out f] [-profile p] [-strict] [-lockfile f] [-env-file f] <file\|dir\|->` | Compile to normalized JSON | file/stdin denied, directory env+time allowed |
| `bcl get [-profile p] [-json] <path> <file\|->` | Print the compiled value at a dotted path, e.g. `server.workers` | denied |
| `bcl eval ...` | Alias of `get` | denied |
| `bcl convert -to <bcl\|json\|yaml\|toml> [-from <bcl\|json\|yaml>] [-out f] [-profile p] <file\|->` | Convert between formats; BCL input is compiled first, TOML is output-only, YAML input is a configuration subset (maps/lists/scalars) | denied |
| `bcl codes [-json] [BCL0100]` | List diagnostic codes, or explain one | — |
| `bcl explain-code BCL0100` | Explain one diagnostic code (also `bcl explain BCL0100`) | — |
| `bcl explain [-input in.json] <file>` | Explain how a document resolves | env allowed |
| `bcl simulate -input in.json <file>` | Evaluate against sample input | env allowed |
| `bcl test [-json] <file>` | Run `test`/`test_matrix` blocks | env+time allowed |
| `bcl decision eval\|batch\|compare\|gates\|counterfactual` | Decision workflows with readable or versioned JSON output | see `bcl decision` usage |
| `bcl project init\|validate\|test` | Workspace (`bcl.project`) lifecycle | project defaults |
| `bcl serve [-addr 127.0.0.1:8080] <file\|project>` | Bounded HTTP decision service | project defaults |
| `bcl studio [-root .]` | Local browser authoring workspace (loopback) | project defaults |
| `bcl release keygen\|pack\|verify\|unpack` | Signed portable source bundles | — |
| `bcl export [-format json\|yaml] [-fields ...] [-redact ...] <file>` | Export with field selection and redaction | env allowed |
| `bcl codegen [-package p] <file\|->` | Generate Go types from schemas | — |
| `bcl docs <file\|->` | Generate Markdown documentation from schemas | — |
| `bcl domain <dir>` | Compile a directory as one domain | env+time allowed |
| `bcl migrate [-version 1.0] <file\|->` | Rewrite a document for a target BCL version | — |
| `bcl modules lock\|fetch\|verify` | Module lockfile operations | fetch is allowlist/timeout bounded |

## Examples

```sh
bcl init my-config
bcl check my-config
bcl get server.workers my-config/main.bcl
cat app.bcl | bcl validate --json -
cat app.bcl | bcl compile - > app.json
bcl convert -to yaml app.bcl
bcl convert -to bcl config.json
bcl convert -to toml app.bcl
bcl explain BCL0100
bcl validate -allow-env=false app.bcl   # deny env() explicitly
```
