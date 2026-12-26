# BCL language guide

BCL reads like a configuration file and behaves like a small typed language.
This guide covers the syntax that exists today, including edition 2
(`let`/`fn`/comprehensions/overlays); see [migration.md](migration.md) and
[`examples/edition2`](../examples/edition2/README.md).

## Documents, blocks and assignments

```bcl
bcl {
  version "1.0"
  strict true
}

server {
  address ":8080"
  workers 4
  read_timeout 5s
}

name "billing"
tags ["api", "internal"]
limits { requests_per_minute 6000 }
```

- A block is `type { ... }` or `type "id" { ... }`. Named blocks nest:
  `protocol amqp { message frame { ... } }` is a `message` block inside a
  `protocol` block, never raw text.
- An assignment is `name value` (also `name = value` and `name: value`).
- An unnamed `name { ... }` is an object assignment; a `schema name`
  validates it exactly like a named block (required fields, types, and —
  in strict mode — unknown fields). A schema never silently validates
  nothing.
- Every statement must parse as a declaration. Text the parser cannot
  read as a declaration (top-level garbage, a swallowed block) is an
  error (`BCL0001`/`BCL0300`) with a position, never silently dropped
  into a `$expr` marker.
- Dotted assignments build nested structure: `applicant.score 780`.
- Comments start with `#` or `//`; block comments use `/* ... */`. The
  formatter preserves comments and declaration order.
- Strings use double quotes; raw strings use backticks; heredocs and
  triple-quoted strings cover multiline text. `${expr}` interpolates.
- Numbers, booleans, `null`, lists, objects, durations (`5s`), byte sizes and
  dates are literals.

## Schemas

A schema validates blocks of the same name:

```bcl
schema server {
  required address string
  optional workers int default 1 min 1 max 64
}
```

Fields support required/optional, types, enums, defaults, numeric and length
bounds, patterns, formats (email, uuid, date-time, IP, ...), nested objects,
cross-field comparisons and composition clauses. Validate with:

```sh
bcl validate app.bcl
bcl validate -strict app.bcl
bcl lint --json app.bcl
```

## Expressions and conditions

Expressions appear in assignments, conditions and interpolation. In
edition 2 an assignment value may be a full expression and is evaluated:
`workers 4 * 2` assigns 8. An expression is never truncated to its first
operand — a bare operator where a field name belongs (`* 2` left over
from a truncated assignment) is an error. Compute shared values with
`let` (`let total = reduce(prices, (acc, p) => acc + p, 0)`).

```bcl
rule "large-invoice-review" {
  when {
    invoice.amount > 10000
    invoice.status IN ["open", "overdue"]
    customer.email MATCHES "^[^@]+@example\\.com$"
  }
  then {
    emit "billing.invoice.review"
  }
}
```

Word operators include `IN`, `NOT IN`, `CONTAINS`, `HAS`, `HAS_ANY`,
`HAS_ALL`, `BETWEEN ... AND ...`, `LIKE`/`ILIKE`, `MATCHES`,
`STARTS_WITH`/`ENDS_WITH`, `IS NULL`, `IS EMPTY` and `EXISTS`, alongside the
usual arithmetic, comparison and boolean operators and a ternary form.
Condition trees group with `all`, `any`, `not` and `none` blocks. Builtin
functions cover strings, collections, maps, math, conversion and typed
wrappers such as `regex(...)`, `cidr(...)` and `duration(...)`; capability
gated functions (`env`, `now`, hashing, encoding) need host permission — see
[SECURITY.md](../SECURITY.md).

Pattern matching uses `match` with `case pattern if guard => result` arms,
object/list patterns, `...rest` bindings, `NULL`/`MISSING` sentinels and
`ANY`/`ALL`/`EXISTS` collection patterns.

## Constants, params, predicates and sets

```bcl
const MAX_WORKERS = 64

param tenant string {
  required true
  description "Tenant that owns this configuration"
}

predicate "admin_mfa_request" {
  all {
    context.request.path starts_with "/admin"
    session.attrs.mfa == true
  }
}

set "trusted_networks" {
  "10.0.0.0/8"
  "192.168.0.0/16"
}
```

## Profiles and overrides

```bcl
engine { workers 8 debug false }

profile "prod" {
  override engine { workers 16 }
}

active_profile "prod"
```

`bcl compile -profile dev app.bcl` selects a profile explicitly. See
[`examples/next/02-profiles`](../examples/next/02-profiles/README.md).

## Imports and modules

```bcl
import "./shared.bcl" as shared

module "greeting" {
  source "./modules/greeting"
  inputs {
    tenant "org1"
    region "NP"
  }
}
```

Imports merge or namespace another file; modules invoke a directory of BCL
with declared `param` inputs. `bcl modules lock|fetch|verify` manages the
lockfile; a `bcl.project` manifest makes a directory a workspace
(`bcl project validate|test`). See
[`examples/next/06-modules-project`](../examples/next/06-modules-project/README.md).

## Formatting

`bcl fmt -w .` formats a tree; `bcl fmt --check .` is the CI form and exits
nonzero listing files that differ. A `.bclfmt` file (itself BCL) fixes project
style:

```bcl
indent 2
tabs false
keep_blank_lines false
```

## Diagnostics

Diagnostics carry stable codes (`error[BCL0100]: duplicate ...`). Look any
code up with `bcl codes` or `bcl explain BCL0100`; emit machine-readable
diagnostics with `bcl validate --json`.

Strict mode (`bcl { strict true }` or `-strict` / `Options.Strict`)
additionally rejects duplicate assignments in one scope (the repeatable
command assignments `action`/`emit`/`ref` are a collection idiom and stay
legal), unknown schema fields, and unknown function calls. Duplicate
named blocks are always an error. The formatter refuses unbalanced
input instead of formatting it green, and `bcl fmt` fails on statements
that would be silently dropped or truncated.
