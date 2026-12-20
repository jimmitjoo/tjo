- **Public API review inventory and compatibility diff tool (part of #178)**:
  Added `docs/api-review.md` cataloging all 56 public packages (3,938 exported
  symbols), all 8 `// Deprecated:` symbols, I/O methods missing
  `context.Context` first, `bool`-returning operations, structs with mutable
  runtime fields, and the RFC 9457 error-format decision (#149), backed by a
  stdlib-only `scripts/apireview` tool (`make api-inventory`, `-snapshot`, and
  `-diff`) ready to gate compatibility from v1.0 onward.
