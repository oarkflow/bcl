# BCL grammar

The machine-readable grammar is [`grammar.ebnf`](../grammar.ebnf) at the
repository root. It describes the **edition-2 core grammar**: the target
syntax for the typed foundation work. Constructs that exist today (blocks,
assignments, schemas, decision tables, profiles, modules, tests) keep their
current spelling; edition-2 additions such as `let`, `fn`, comprehensions,
annotations and overlays are marked in
[migration.md](migration.md) and must not be used in documents until the
release that implements them.

Grammar rules that already hold for current documents:

- Statements are separated by newlines; blocks nest with `{ ... }`.
- A block is an identifier, an optional label, and a body:
  `server { ... }`, `rule "id" { ... }`.
- An assignment is a dotted path and a value: `server.workers 4`
  (also `=` and `:` separators).
- Expressions include arithmetic, comparison, boolean and word operators
  (`IN`, `HAS_ANY`, `BETWEEN ... AND ...`, `LIKE`, `MATCHES`, ...), calls,
  indexing, ternary and `match` pattern expressions.
- Nesting is capped at `bcl.MaxNestingDepth` (512); deeper documents are
  refused with diagnostic `BCL0010`.

When the grammar and the parser disagree, the parser plus its test suite is
the current truth and the grammar file is the bug — please file it as one.
