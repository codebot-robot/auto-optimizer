---
eternal: true
verify: 'test -z "$(gofmt -l .)" && go vet ./...'
---
# Improve Go doc comments

Every Go package under `pkg/` and `cmd/` has accurate, clear Go doc comments on
its package declaration and on exported types, functions, methods, and fields.

Doc comments follow [Go doc comments](https://go.dev/doc/comment) and the
writing rules in `AGENTS.md`. Each comment uses active voice and full sentences
with one idea per sentence. Comments explain what the code does and why.

Each pull request stays small and focused, such as one package at a time and at
most about 100 lines changed. Pull requests preserve existing behavior and do
not edit generated files such as `zz_generated.*.go` or `*.pb.go`.
