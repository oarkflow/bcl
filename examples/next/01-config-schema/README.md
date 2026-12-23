# Configuration and schema

Blocks and assignments describe the configuration; the `schema server` block
validates it (required fields, types, defaults, ranges).

```sh
go run ./cmd/bcl validate examples/next/01-config-schema/app.bcl
go run ./cmd/bcl get server.workers examples/next/01-config-schema/app.bcl
go run ./cmd/bcl check examples/next/01-config-schema
```
