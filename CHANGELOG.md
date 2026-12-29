# Changelog

Notable changes to this project. Entries are grouped by release; the latest is listed first.
This repository follows [Keep a Changelog](https://keepachangelog.com/) for entry style.

## [Unreleased]

### Added

- Managed launch lane (slice 1): the `splash-man` Go companion (`companion/`, built separately,
  standard library only, nothing auto-installed) supervises one verified Splash model behind an
  authenticated loopback manager. `splash-man pi` launches Pi on that model with managed TUI
  statistics; `splash-man status`/`stop` observe and drain the owned process. The extension attaches
  a managed attestation (instance identity checked before any credential use) when launched by the
  companion; direct launch, headless JSON, RPC, and print behavior are unchanged. This slice serves
  a single model: no model switching, idle unload, or reload yet.
- Managed fixture journey (`e2e/managed/journey.py`) driving real pinned Pi, the packed extension,
  a freshly built manager, and real llama-swap v286 with a synthetic Splash child at the server
  boundary (fixture mode replaces only the Splash server child; it is not GPU qualification).

### Fixed

- Managed chat and summaries send credentials only on the verified loopback connection.
  The manager rechecks the live model before forwarding and declines to stop when native
  idle status cannot be verified.

## [0.4.1]

### Fixed

- Compaction and branch-summary widgets now fit narrow terminals, shrinking or dropping the frame before clipping stats text.

## [0.4.0]

### Changed

- Compaction and branch-summary widget lines are now visually integrated with Pi's own framed status UI (issue #10): the stats box edges span exactly the underlying Pi status message (left edge at its start column, right edge at its end column), and the lines carry the same color Pi uses for its status message (`theme.getThinkingBorderColor` at the session's thinking level, falling back to muted), so they blend into the framed UI. They also drop segments Pi already shows — prefill keeps only the progress bar and percentage, generation only the rate and token count (no elapsed time, no phase prefix). Chat-phase lines are unchanged.
- The prefill progress bar now renders in a cleaner ribbon style (`▬`/`─`) by default. Set `PI_SPLASHSTATS_BAR_TYPE=0` to restore the classic block style (`█`/`░`); `1` or an unset/invalid value keeps the ribbon style.

## [0.3.1]

### Added

- Opt-in Docker runner for the E2E smoke suite, with an exact Pi version override and no host Pi or Node.js requirement.

### Changed

- Clarified the README's terminal examples, compatibility, and release guidance.
- Simplified generation rendering internals without changing the displayed output.

## [0.3.0]

### Changed

- The transient generation line now reads `Working... <elapsed> · <rate> · <count>` (e.g. `Working... 2s · 45.6 tok/s · ≈123 tok`), matching the prefill line's segment rhythm. Elapsed is request-local generation time running from the first output chunk to the current frame. The count is marked `≈` until an exact final count replaces it. The estimated rate is omitted when unavailable and is dropped first on narrow terminals, keeping the elapsed time and the count.
- Chat generation now renders in Pi's working message, replacing the static working line in the prompt bar (the same surface prefill uses), instead of a separate above-editor widget. Compaction and branch-summary phases still render in the above-editor widget so Pi's own spinner stays intact.

### Added

- README badges for CI pipeline status, npm version, and license.

## [0.2.1]

### Changed

- Automatic release workflow for reviewed version bumps merged into `main`: verifies the exact merged commit with Node 22/24 checks and pinned-Pi smoke tests before creating or verifying its immutable version tag and explicitly dispatching the gated Release workflow.

## [0.2.0]

### Added

- Approximate live generation speed alongside the token count in chat, tool follow-ups, compaction, and branch summaries. The cumulative estimate excludes first-output latency and the first batch, requires at least 500 ms, and falls back to count-only before sufficient observations or on narrow terminals. Final Splash throughput remains authoritative.

## [0.1.1]

### Changed

- README: credit `pi-llama-cpp-stats` as the inspiration for this extension.
- README: link the [Splash](https://github.com/incoai/splash) server repository where Splash is mentioned.

## [0.1.0]

Initial release of the `pi-splash-stats` Pi extension.

### Added

- **Cache-aware prefill progress.** A 20-cell progress bar with percentage, elapsed time, and
  uncached throughput (`Prefilling... ████░░ NN% · 2s · 20.0 tok/s`) while a verified Splash request
  is being processed. Cached tokens are not re-counted.
- **Live generation count.** An approximate token count that grows while the answer streams
  (`Generating... ≈123 tok`), marked with `≈` because it is an estimate.
- **Identity-verified Splash detection.** The extension verifies a provider through the bounded,
  deduplicated, cached Splash discovery protocol (2s deadline; 60s success / 5s failure cache) and
  only enriches and observes requests to a verified Splash backend. Any other provider passes through
  unchanged.
- **Two transports.** Chat is observed through Pi's provider request/stream hooks; compaction and
  branch summaries are observed through a scoped global `fetch` observer, because those requests do
  not fire the provider hooks (see ADR 0002).
- **TUI-only rendering.** Statistics appear only in the interactive terminal UI. RPC, print, and JSON
  modes produce no statistics messages, terminal output, notifications, transcript entries, or
  protocol additions.
- **Bounded, coalesced updates.** Display updates are coalesced to at most 10 per second; phase
  changes and cleanup render immediately.
- **Request ownership.** Per-request generation and model-selection tracking rejects late,
  out-of-order, or stale chunks so concurrent streams cannot mix counts; an armed-request guard
  prevents a stale boundary event from clearing a newer active request.
- **Graceful failure.** A throwing UI API disables the affected display without failing the request;
  an abrupt stream clears the display without an unhandled rejection; a failed discovery leaves the
  original request unchanged.
- **Lifecycle handling.** A fresh discovery cache on `session_start`, disposal on `session_shutdown`,
  and a `runtimeGeneration` bump on each new runtime.
- **Tests and verification.** Offline `node:test` unit and wiring suites, a package-content allowlist
  check, and real-Pi end-to-end checks (checkout RPC, headless JSON, packed archive). A separate
  real-Pi verification harness drives the terminal UI and non-TUI modes end to end, including a
  packed-package journey that installs the `npm pack` artifact through the Pi manifest.
- **Documentation.** Architecture, testing, troubleshooting (with a security section), ADRs
  (thin extension and layered tests; transport coverage), and release guidance.

### Packaging

- Ships `package.json`, `README.md`, `LICENSE`, `CHANGELOG.md`, and non-hidden `src/**/*.ts` files,
  excluding `*.test.ts`, `*.spec.ts`, and `AGENTS.md`/`CLAUDE.md`/`GEMINI.md`. Tests, e2e files, docs,
  agent instructions, and secrets are not packed.
- The packed e2e path lists the tarball with portable `tar -tf` (GNU- and BSD-tar compatible).

### Publishing

- Disabled by default with `"private": true` and the `ENABLE_NPM_PUBLISH` repository-variable gate.
  Releases require a reviewed version/changelog pull request and a manually authorized stable
  `vX.Y.Z` tag; there is no automatic tag on merge.
