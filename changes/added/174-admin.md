- **Feature flags in templates and the admin panel (#174)**:
  `flags.TemplateFunc` is the `flag` function for `render.RequestFuncs`, so
  `{{if flag "new-checkout"}}` answers in views and layouts as
  `flags.Enabled` does in the handler. `flags.Row` registers `tjo_flags` in
  the admin panel, and `set.Sync` gives every defined flag a row there that
  answers as its default, leaving rules that exist alone.
