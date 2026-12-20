- **Render: template functions bound to the request (#174)**:
  `Render.RequestFuncs` maps a name to a factory that is called once per
  render with the request, and returns the function the views call, as the
  built-in `t`, `n` and `can` are bound. A function can now read the
  request's context: `{{if flag "new-checkout"}}` in a layout or a partial,
  without every handler putting it in the page data. A name there replaces
  the same name in `Funcs` and never `t`, `n` or `can`, and a factory that
  returns something a template cannot call is an error of the render.
