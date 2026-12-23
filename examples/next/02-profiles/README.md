# Profiles and overrides

`profile` blocks layer environment-specific overrides over the base document.
`active_profile` selects one; `-profile` on the CLI overrides the selection.

```sh
go run ./cmd/bcl compile examples/next/02-profiles/app.bcl
go run ./cmd/bcl compile -profile dev examples/next/02-profiles/app.bcl
go run ./cmd/bcl get engine.workers examples/next/02-profiles/app.bcl
```
