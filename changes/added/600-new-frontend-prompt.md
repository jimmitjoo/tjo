- **CLI: `tjo new` asks which frontend to use when run interactively (#600)**:
  when `tjo new <name>` runs in an interactive terminal without `-t` or
  `--template`, it now prompts to choose between server-rendered templates +
  htmx (option 1, default on Enter, no Node) and Inertia + React + Vite
  (option 2, needs Node). Non-TTY stdin (CI, scripts, AI agents) and explicit
  `-t`/`--template` flags never prompt and behave identically to before.
