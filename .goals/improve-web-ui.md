---
schedule: weekly
budget:
  maxDuration: 45m
verify: 'test -z "$(gofmt -l .)" && go vet ./pkg/web/... && go test ./pkg/web/...'
---
# Improve web UI accessibility and usability

The web UI under `pkg/web/` renders clear, accessible, and responsive
server-rendered HTML pages for repositories, goals, runs, and sessions. Every
page follows the architecture in `AGENTS.md` and `docs/design.md`.

Templates use semantic HTML landmarks, heading hierarchies, table headers, and
explicit form labels. Interactive elements such as links, buttons, form inputs,
and disclosure controls support keyboard navigation with visible focus
indicators. External links that open in a new tab set `rel="noopener noreferrer"`.
Empty states, error banners, and status indicators give operators clear feedback
without relying on color alone.

Pages remain server-rendered with `html/template` and carry no JavaScript
framework or frontend build pipeline. Each page keeps one `RenderXPage` function
and its data type paired with its embedded HTML template. Page data reuses
domain types directly, and HTTP handlers stay thin. Lightweight vanilla
JavaScript in `pkg/web/static/ui.js` patches live run and session pages in place
without disrupting open disclosure elements, active form inputs, or page focus.

Each change addresses a concrete usability, accessibility, semantic HTML, or
live-refresh defect confirmed in `pkg/web/`. Updates keep golden HTML snapshots
under `pkg/web/testdata/` aligned with intentional template changes. Go tests
verify real rendering or handler behavior and follow `AGENTS.md` by avoiding
static copy checks, embedded CSS string assertions, or thin wrapper tests.
Changes avoid speculative visual redesigns, external frontend assets, and edits
to authentication or anti-forgery logic.

Each pull request fixes one focused issue under `pkg/web/` and changes at most
about 200 lines of source code and tests excluding golden snapshot updates. Pull
requests leave `.goals/`, `pkg/web/auth/`, generated files, and packages outside
`pkg/web/` untouched.
