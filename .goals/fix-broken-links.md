---
schedule: weekly
budget:
  maxDuration: 15m
---
# Fix broken links in documentation

Documentation files across the repository, including `README.md`, `AGENTS.md`,
`llms.txt`, and Markdown files under `docs/`, use valid relative file links and
valid `#anchor` fragments.

Each fix updates a broken link only when existing files and headings make the
intended target clear. Fixes preserve surrounding prose and never fabricate new
files, sections, or content to satisfy a broken link. Link checks stay local to
the repository and make no external network requests to `http://` or `https://`
URLs.

Each pull request stays small and focused on broken documentation links. Pull
requests leave `.goals/`, test fixtures under `testdata/`, and non-documentation
source files untouched.
