# Go codec

Decode BCL into a struct with `bcl.Unmarshal`, encode it back with
`bcl.Marshal`. Struct tags name the BCL fields; nested blocks map to nested
structs.

```sh
go run ./examples/next/08-codec
```
