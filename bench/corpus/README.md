# Synthetic benchmark corpus

This directory records the deterministic fixture coverage used by benchmark
and acceptance work. Measurements are intentionally not included here.

- **B01** — stable issue identity: `id`, `key`, and count boundaries.
- **B02** — complete analysis fields: status, assignee, description, type,
  priority, labels, components, fix versions, links, and custom fields.
- **B03** — null preservation: periodic `assignee: null`.
- **B04** — Unicode and oversized values: long multibyte description and
  `json.Number` custom field.
- **B05** — collection metadata: issue links, attachment metadata, comments.
- **B06** — deterministic pagination inputs: `Comments(issue, count)` supports
  zero, finite, and caller-selected page-sized collections.

The source is `tests/fixtures`; no live Jira payloads are used.
