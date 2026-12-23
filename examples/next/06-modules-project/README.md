# Imports, modules and projects

`main.bcl` imports `shared.bcl` under an alias and invokes the local
`modules/greeting` module with typed inputs. `bcl.project` makes the
directory a workspace with a default entrypoint and lockfile.

```sh
go run ./cmd/bcl validate examples/next/06-modules-project/main.bcl
go run ./cmd/bcl project validate examples/next/06-modules-project
go run ./cmd/bcl modules verify examples/next/06-modules-project/bcl.lock
```
