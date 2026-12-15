---
description: "Run the Component Readiness Playwright BDD suite"
---

# Sippy dev: Component Readiness BDD

Run the browser suite from the repo root:

```bash
make test-bdd
```

That installs Playwright's Chromium and runs `npm run test:bdd` in `sippy-ng`. Each run builds the UI into `sippy-ng/bdd/.build/` and serves it with Vite preview on port 4173. Port 4173 must be free, and a dev server on port 3000 can keep running.

Report the pass/fail summary. If the run fails, include the failing scenario names and the error text. Do not rerun unless asked.
