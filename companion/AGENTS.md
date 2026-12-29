# AGENTS.md — companion (Go manager)

Scoped rules for `companion/`, the separately installed `splash-man` Go
companion. The closest AGENTS.md wins; this file governs Go source under
`companion/`.

## Commands

| Task | Command | Notes |
| --- | --- | --- |
| Unit tests (race) | `go -C companion test -race ./...` | Offline; stdlib testing only |
| Vet | `go -C companion vet ./...` | No lint/typecheck tooling beyond the compiler |
| Format | `gofmt -w companion/...` | Mechanical only; never reformat by hand |

Go 1.25 language level per the plan; the repo pins Pi 1.6.0 in
`scripts/quality.json` (unrelated to this module). Do not add dependencies:
standard library only, no YAML library, no HTTP framework.

## Conventions

- One responsibility per file: `config.go` (strict YAML-subset parsing and
  validation), `runtime.go` (runtime descriptor ownership/permissions), `backend.go`
  (owned llama-swap supervisor and readiness verification), `service.go`
  (authenticated manager HTTP surface and admission), `cli.go` +
  `cmd/splash-man/main.go` (`start`/`status`/`stop`/`pi`).
- Config parsing is strict-by-rejection: unsupported YAML constructs are
  actionable errors with line numbers, never silent misreads.
- Secrets never appear in argv, logs, error messages, or fixtures; credentials
  travel through environment macros (`${env.NAME}`) or private files (0600).
- The runtime descriptor PID is diagnostic only; nothing signals a PID from a
  descriptor. Ownership is established by instance identity plus authenticated
  loopback HTTP.
- Origins must be loopback-only plain HTTP with an explicit port
  (`ValidateOrigin`); redirects are never followed; client credentials are
  separate from upstream llama-swap credentials.
- Tests are colocated (`*_test.go`), behavior-named, offline, and use
  `t.TempDir()`/`t.Setenv` for isolation. No wall-clock timing assertions.

## Boundaries

- Never write the user's source config or Pi `models.json`; snapshots are
  private copies made by the supervisor slice.
- Never install binaries, download models, or touch a live Splash service from
  tests; fixtures are synthetic loopback children.
- Keep `npm test`/`npm run check` green: nothing here runs during them; the Go
  suite is invoked explicitly (`go -C companion test -race ./...`).
