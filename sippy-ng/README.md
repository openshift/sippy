# Sippy React Frontend

Sippy's frontend is written in React and [Material-UI v6](https://mui.com/). The
dev server and production build are powered by [Vite](https://vite.dev/).

Styling uses MUI's native `styled()` API for reusable or non-trivial styles,
the `sx` prop for trivial, one-off styles, and the plain `style` prop for
simple dynamic values (e.g., width or color computed from props).

In development, you can start Sippy as usual, and then run `npm start`
in the sippy-ng directory. You can also just run `make build`, and use
the UI as embedded in the Sippy binary. This is how it's run in
production.

When developing on the UI, it's better to run the API and UI separately
for quicker feedback (Sippy will listen on `:8080`, and the Vite dev
server defaults to `:3000`)

You can browse to your local UI at http://localhost:3000/sippy-ng.

If you are just working on the UI, you can have the UI connect to the production Sippy API server.
To do this, change the [sippy-ng/.env.development](.env.development) file to contain:

```
VITE_API_URL="https://sippy.dptools.openshift.org"
```

This also works as a runtime setting:

```
sippy/sippy-ng: $ VITE_API_URL="https://sippy.dptools.openshift.org" npm start
```

If you are running tests and want to use the production Sippy API server, modify this line in [`setupTests.jsx`](src/setupTests.jsx):

```
import.meta.env.VITE_API_URL = 'http://localhost:8080'
```

to be:

```
import.meta.env.VITE_API_URL = 'https://sippy.dptools.openshift.org'
```

## Formatting requirements

Formatting requirements are enforced on the order of imports (alphabetically) and [prettier](https://prettier.io/docs/en/options.html). The [prettier config](prettier.config.js) can be modified to change the formatting standards. From the command line prettier formatting can be applied via

```
sippy/sippy-ng: $ npx prettier -w src/
```

For VScode, users install the [Prettier - Code formatter](https://marketplace.visualstudio.com/items?itemName=esbenp.prettier-vscode) plugin; when the you see errors tagged with `prettier/prettier`, use the CMD/CTRL + Shift + P keys
followed by "Format Document" to quickly fix them.

Imports must be sorted alphabetically. If using a multi-line import (also sorted alphabetically) then the first entry in that import determines the sort order relative to the other import statements.

```javascript
import { Link } from 'react-router'
import { relativeTime, safeEncodeURIComponent } from '../helpers'
```

vs.

```javascript
import {
  getReportStartDate,
  relativeTime,
  safeEncodeURIComponent,
} from '../helpers'
import { Link } from 'react-router'
```

Helpers for each of these can be configured for on save actions or 'sort-imports'

## Installing dependencies

We recommend disabling scripts globally for npm as this is a common
attack vector, and not needed for any sippy dependencies:

To install the deps in the node_modules directory:

```bash
cd sippy-ng
npm install --ignore-scripts
```

## Dependency vulnerabilities

To see if any of our NPM dependencies have an active CVE, run:

```
npm audit --production
```

This command is also run by `lint`, to make sure we don't ignore CVE's.

All audit commands should be given the flags `--production` or
`--omit=dev`. We only audit production, as that's what we deploy.

In the ideal case, the only thing you'll need to run is

```
npm audit fix --production
```

Unfortunately it's somewhat common that you'll end up with challenges in
dependency management. `npm` will tell you the problematic packages,
like in the example below:

```
 cookie  <0.7.0
cookie accepts cookie name, path, and domain with out of bounds characters - https://github.com/advisories/GHSA-pxg6-pf52-xh8x
fix available via `npm audit fix --force`
Will install react-cookie@1.0.5, which is a breaking change
node_modules/cookie
  universal-cookie  *
  Depends on vulnerable versions of cookie
  node_modules/react-cookie/node_modules/universal-cookie
    react-cookie  >=2.0.1
    Depends on vulnerable versions of universal-cookie
    node_modules/react-cookie
3 low severity vulnerabilities
To address all issues (including breaking changes), run:
  npm audit fix --force
```

This output is telling us:

- cookie less than 0.70 is vulernable to the linked CVE

- we have at least one package that won't let us upgrade to 0.7.x

- we can't fix it cleanly, but `--force` could by rolling back to react-cookie 1.0.5

You could try to force the fix with `npm audit fix --force --production`, and
review the results but it's usually not successful. In this case it
wasn't, downgrading from react-cookie 6.x to 1.0.5 is not the appropriate
way to go. It's a red herring that it's trying to suggest such a path,
most likely because 1.0.5 has loose depenedencies. You should avoid
`--force`.

You can ask npm for more details about how we are requiring cookie:

```
$ npm why cookie
cookie@0.6.0
node_modules/cookie
  cookie@"^0.6.0" from universal-cookie@7.2.0
  node_modules/universal-cookie
    universal-cookie@"^7.0.0" from react-cookie@7.2.0
    node_modules/react-cookie
      react-cookie@"^7.2.0" from the root project
```

universal-cookie requires `^0.6.0`, but the fix for our CVE is in 0.7.0.
You can look at their source repo to see if they have an issue open for
the CVE. Likely, it's just a matter of waiting a few days for a fixed
release. If you figure out which package needs to get updated, you can
file an issue if there isn't one already to try to expedite the process.

If the particular problematic package isn't going to be fixed -- most
commonly because we're on an older version and changes won't be
backported, we need to update and deal with the breaking changes. In
this case universal-cookie 7.2.0 is the latest major release, so it
was just a matter of having them allow cookie 0.7.x.

## Testing

Frontend behavior is tested with the Playwright BDD suite in `bdd/`.
Scenarios are Gherkin feature files. API calls are intercepted, so the
suite does not need the Go server or a database.

Add or update a feature under `bdd/features/` for new or changed pages,
components, and user flows. Step definitions live in `bdd/steps/`, page
objects in `bdd/pages/`, and shared fixtures in `bdd/fixtures/`.

The mocked API in `bdd/fixtures/api.js` treats `localhost` and `127.0.0.1`
as local hostnames. It intercepts local `/api/` requests and blocks HTTP(S)
requests to other hosts. A scenario fails if it makes a blocked request or
calls a local API path the mock does not handle.
Mutations (triages, labels, symptoms, re-evaluation) only change the mock's
in-memory state, so scenarios never write to real Jira, triage records,
job runs, or artifacts. For Component Readiness scenarios, add new endpoint
responses to `bdd/fixtures/api.js` with data from `bdd/fixtures/data.js`.
For `@workflows` scenarios, extend `bdd/fixtures/workflowApi.js` and
`bdd/fixtures/workflowData.js`. The shared router in `api.js` delegates to
`workflowApi.js` when workflow fixtures are enabled.

The `@workflows` scenarios cover Jobs, Tests, release health, Install, Upgrades,
feature gates, the label editor, run intervals/events, build clusters,
repositories, and pull requests. They use synthetic near
matches and a fixed browser clock. The isolated `workflowData.js` and
`workflowApi.js` fixtures apply the requested filters, sorting, and pagination,
so assertions compare the request contract with the visible evidence. The fixtures
enable `local_db` and control `write_endpoints` per scenario. Label PUT
and DELETE requests update only scenario-local fixture state. Prow, GitHub,
and GCS destinations are checked without contacting those services.
Shared workflow API and link assertions live in
`bdd/fixtures/workflowExpectations.js`; `bdd/pages/workflowPage.js` contains
browser interactions and row locators. The interval scenarios hold and release
responses to verify that an older file cannot replace the current empty result.
The Tests scenarios exercise `StringParam` through navigation and page reloads,
checking that URL-sensitive test names (including literal percent escapes) reach
the rendered heading and every analysis request unchanged.

Run only this coverage while developing:

```bash
cd sippy-ng
npm run test:bdd -- --grep @workflows
```

Run the suite from the repo root:

```
make test-bdd
```

That installs Playwright's Chromium and runs `npm run test:bdd` in this
directory. Each run builds the UI into `bdd/.build/` and serves it with
Vite preview on port 4173. Port 4173 must be free, and a dev server on
port 3000 can keep running. `make test` depends on `test-bdd`, so the
browser suite runs before the Go tests, the helper unit tests, and mcp
pytest.

### Helper unit tests

Vitest is only for helper functions: pure utilities such as those in
`src/helpers.js`. Do not add Vitest or React Testing Library tests for
components, pages, or other UI behavior.

Run the helper unit tests from this directory:

```
npm test
```

Tests use [Vitest](https://vitest.dev/).

#### Managing time

When a helper depends on the current time, mock `Date.now()` so results
stay stable:

```javascript
vi.spyOn(Date, 'now').mockImplementation(() => 1628691480000)
```

## Available Scripts

In the project directory, you can run:

### `npm start`

Starts the Vite dev server on [http://localhost:3000](http://localhost:3000).
The page will reload if you make edits via hot module replacement (HMR).

### `npm run build`

Builds the app for production into the `build/` folder.

### `npm test`

Runs the Vitest suite for helper functions. See [Testing](#testing).

### `npm run test:bdd`

Runs the Playwright BDD suite in `bdd/`. This is how frontend behavior is
tested. From the repo root, `make test-bdd` installs Playwright's Chromium
and runs only this suite. `make test` depends on `test-bdd`, so the
browser suite runs before the Go tests, the helper unit tests, and mcp
pytest.
