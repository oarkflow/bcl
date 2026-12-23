# Ranking

Candidates come from an inline dataset. Eligibility `rule`s filter them;
`score` entries weight metrics; the best candidate is reported as `rank.id`
in the test expectation.

```sh
go run ./cmd/bcl validate examples/next/04-ranking/ranking.bcl
go run ./cmd/bcl test examples/next/04-ranking/ranking.bcl
```
