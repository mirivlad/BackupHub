# BackupHub engineering conventions

- Preserve safe defaults, source IDs, schedules, credentials and existing backup/restore behavior. Check current code and tests before changes.
- Every release must have a consistent project name, graphical logo and favicon, visible GitHub link and runtime version/build identifier. Do not hardcode a commit in HTML. Show frontend and backend builds separately when possible.
- Major editing or browsing workflows use dedicated pages, addressable routes, working breadcrumbs and browser Back/Forward. Preserve list state, ask before discarding changes, and use accessible labels and keyboard controls.
- No destructive operations without explicit confirmation. No secrets in URLs, logs or saved view state.
- Run Go tests, Svelte diagnostics, production build and relevant browser/regression tests; update docs before marking work complete. Publish release only after acceptance CI.

- One page title and working breadcrumbs only; avoid redundant eyebrow text and duplicate container headings. Use compact row actions and icon status hints with accessible names and keyboard/touch access.
