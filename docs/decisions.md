# BCL decision guide

The decision engine runs policy that belongs in a reviewable file: decision
tables, rule sets, rankings, datasets, gates and bundles, all in the same
language as the configuration around them.

## Decision tables

```bcl
module "credit" {
  decision_schema "credit_access" {
    effects [allow, deny]
    default deny
    strategy first_match
  }

  decision_table "credit_access" {
    default deny
    hit_policy first

    row "deny-low-score" {
      priority 20
      when { applicant.score < 700 }
      then { decision deny }
      reason "credit score is below the minimum"
      reason_code "LOW_SCORE"
    }
  }
}
```

- `decision_schema` declares allowed effects, the default and the strategy
  (`first_match`, `highest_priority`, `deny_overrides`, `allow_overrides`,
  `collect_all`, `all_must_pass`).
- Rows carry `priority`, `phase` (`validate`, `guard`, `score`, `decide`,
  `notify`), lifecycle metadata (`status`, `effective_from`,
  `effective_until`, `owner`, `rationale`), `reason`, `reason_code` and
  `tags`.
- Outcomes can include score changes (`score += 20`), `action`, `event`,
  `obligation` and `advice` entries, plus attributes/metadata.
- Decisions compose with `decision("other_id")`; parameterized decisions
  declare `param` inputs; `rule_template` blocks are reused with
  `use rule_template "id"`.

Evaluate from the CLI:

```sh
bcl decision eval -decision credit_access -input input.json decision.bcl
bcl decision batch -decision credit_access -cases cases.json decision.bcl
bcl decision counterfactual -decision credit_access -input denied.json decision.bcl
```

A valid `deny` is a successful decision and exits zero; failed batch
expectations and rejected gates exit nonzero for CI.

## Ranking

```bcl
ranking "ticket-routing" {
  dataset "support-queues"
  selection best
  priority_path "provider.priority"
  cost_path "provider.load"

  rule "queue-open" {
    when { provider.open == true }
  }

  score "queue-priority" {
    metric "provider.priority"
    weight 0.7
    normalize 1 10
  }
}
```

Candidates come from a dataset; eligibility rules filter them and weighted
metrics score the rest. See
[`examples/next/04-ranking`](../examples/next/04-ranking/README.md).

## Datasets, gates and bundles

Datasets are inline records or file/HTTP adapters (host access is allowlisted;
see [SECURITY.md](../SECURITY.md)). A `gate` checks a bundle against a dataset
before release — pass rate, required rules, no default-only outcomes — and a
`decision_bundle`/`decision_release` groups decisions, datasets and approval
metadata:

```sh
bcl decision gates -bundle credit_access_bundle decision.bcl
bcl decision compare -decision credit_access -cases cases.json main.bcl candidate.bcl
```

See [`examples/next/05-datasets-gates`](../examples/next/05-datasets-gates/README.md)
and the full walkthrough in
[`examples/decision_workflows`](../examples/decision_workflows/README.md).

## Testing decisions

`test` and `test_matrix` blocks live beside the policy and run with
`bcl test file.bcl` (add `-json` for machine output). Expectations cover
effect, allowed, score, reason code, obligations, matched/selected rules and
rank. See [`examples/next/07-testing`](../examples/next/07-testing/README.md).

## Serving and governance

`bcl serve` exposes bounded HTTP decision/batch/explain endpoints;
`bcl studio` is the local authoring workspace; `bcl release` signs and
verifies portable source bundles. The optional `controlplane` package adds
candidate submission, approvals, shadow comparison, canary routing, promotion
and rollback.
