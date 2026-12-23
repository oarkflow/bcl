# BCL for Visual Studio Code

Language support for BCL configuration and decision files (`.bcl`, `.schema`,
`bcl.project`, `.bclfmt`).

## Features

- Syntax highlighting, bracket matching, snippets and comment toggling.
- Language-server features from `bcl-lsp`: diagnostics, completion, hover,
  go-to-definition, references, rename, document/workspace symbols, semantic
  tokens, formatting (document and selection), folding ranges, document links,
  code actions and signature help.
- Commands: **BCL: Check Current File**, **BCL: Format Check Current File**,
  **BCL: Restart Language Server**.

## Install from a checkout

```sh
make install-extension   # from the repository root: builds bcl + bcl-lsp,
                         # compiles the extension, links it into VS Code
```

The Makefile bundles `bcl` and `bcl-lsp` under `bin/<os>-<arch>/` inside the
extension so it works in any window, not only in this repository. If no
bundled binary exists for your platform, set `bcl.serverPath` / `bcl.cliPath`
or put `bcl-lsp` and `bcl` on your `PATH`
(`go install github.com/oarkflow/bcl/cmd/bcl-lsp@latest`).
