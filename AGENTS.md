<!-- FOR AI AGENTS - Human readability is a side effect, not a goal -->
<!-- Managed by agent: keep sections and order; edit content, not structure -->

# AGENTS.md

**Precedence:** the closest `AGENTS.md` to the files you are changing wins. This file holds global defaults. Explicit user prompts override these files.

## Commands

Source: `package.json` and the repository scripts. No lint, typecheck, or build is configured; do not invent one.

| Task | Command | Notes |
| --- | --- | --- |
| Unit, wiring, and tooling tests | `npm test` | Offline, no install, no Pi process |
| Package allowlist check | `npm run check:package` | Asserts `npm pack` contents |
| Full local check | `npm run check` | `npm test && npm run check:package` |
| End-to-end (real Pi) | `npm run test:e2e` | Separate; checkout RPC, headless JSON, and packed archive |
| Managed lane in CI (Linux) | CI job `managed`, locally `act -j managed` | Go race tests, harness tests, and the managed journey with pinned Pi and llama-swap; see `docs/TESTING.md` |
| Single test file | `node --test test/extension.test.ts` | Replace with the file you are changing |

- `npm test` and `npm run check:package` need no dependency installation.
- Node.js 22.18+ is required. CI runs the same checks on Node 22 and 24 on Linux; local runs in this repository use Node 22.
- Pi 1.6.0 is the baseline in `scripts/quality.json`. E2E uses `pi` from `PATH`, or `PI_BIN` as an absolute path. The selected binary's version must equal the baseline unless `PI_VERSION` sets the exact stable version. Both variables are for temporary compatibility experiments; adopting a version means updating `scripts/quality.json` and the docs.
- CI's initial pinned Pi install requires network. Test execution itself stays offline.
- `npm run check` is `npm test && npm run check:package`; it does not run e2e.

## Workflow

1. Read this file and the nearest scoped `AGENTS.md`.
2. Read [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) and the relevant part of [`docs/TESTING.md`](docs/TESTING.md).
3. Make the smallest change that solves the problem.
4. Run the smallest relevant check while iterating; run `npm run check` before claiming done.
5. Run `npm run test:e2e` when changing wiring, the command contract, package contents, or the Pi baseline.
6. Paste command output as evidence. Never say "tested" or "all green" without it.
7. For release requests, read [`docs/RELEASING.md`](docs/RELEASING.md). Version and changelog changes need a reviewed pull request; merging a stable bump into `main` is release intent for automation. Agents must not tag or publish locally without explicit user authorization, or as part of an unrelated task.

## File map

| Path | Purpose |
| --- | --- |
| `src/` | Extension source. Wiring and pure logic: [`src/AGENTS.md`](src/AGENTS.md). |
| `test/` | Offline `node:test` suites: [`test/AGENTS.md`](test/AGENTS.md). |
| `e2e/` | Real-Pi smoke harness (RPC and headless JSON) and its isolation rules: [`e2e/AGENTS.md`](e2e/AGENTS.md). |
| `scripts/` | Package allowlist, release checks, e2e summary, and isolation helpers. `scripts/quality.json` pins the Pi baseline. |
| `docs/` | Setup, architecture, testing, troubleshooting, ADRs, and release guide. |
| `README.md`, `CHANGELOG.md`, `SECURITY.md`, `CONTRIBUTING.md`, `.github/` | User and contributor documentation, CI, and the pull request template. |
| `package.json` | Package metadata, scripts, Pi manifest, and package allowlist. |

## Invariants

- **Direct Splash** (unchanged): no network beyond the detected Splash endpoint, no persistent state, and silence outside the TUI.
- **Managed Splash** (a session started by `splash-man pi`): the extension also sends authenticated loopback-only traffic to the Splash Manager and reads its runtime descriptor. The extension itself still creates no persistent resources; the separately installed Splash Manager owns those. Widening either mode is a design change, not a casual edit.
- `src/index.ts` is thin Pi wiring. Pure logic lives elsewhere and is tested directly.
- The starter imports host types with `import type`. A runtime import from a Pi host peer is legitimate because Pi supplies it; the type-only starter import keeps unit tests fake-friendly. Host packages stay peer dependencies, and adding any npm dependency is a reviewed decision.
- The extension registers no commands or tools. Statistics render in the TUI only; do not add user-visible behavior before its slice lands.
- When later slices render stats in the TUI, use `ctx.mode === "tui"` (not `ctx.hasUI` alone) and keep RPC, print, and JSON modes completely silent per SPECIFICATION.md section 8.4.
- Tests are offline and deterministic. `npm test` may use temporary filesystem fixtures and isolated local Node child processes for the release CLI; it must not launch Pi, run `npm pack`, or use the network. E2E is the only layer that launches Pi.
- E2E uses a temporary home, config directory, and working directory; passes an explicit environment allowlist; makes no provider calls; bounds shutdown; cleans up; and writes only a sanitized schema-1 result (default `artifacts/e2e-result.json`, or `E2E_RESULT_PATH`).
- The packed e2e scenario inspects and extracts the tarball with a system GNU-compatible `tar` (regular files and directories only), then loads the extracted directory through a temporary Pi `settings.json` `packages` entry. It does not run `pi install` or contact a registry; those paths are a known coverage limit. `PACKAGE_ARCHIVE` may point at an exact checked release tarball instead of repacking.
- Node.js 22.18+ and the `scripts/quality.json` Pi baseline are the compatibility floor. Do not claim Windows, macOS, or other OS coverage without evidence.
- Packaging is an allowlist: `package.json`, `README.md`, `LICENSE`, `CHANGELOG.md`, plus non-hidden `src/**/*.ts` excluding `*.test.ts`, `*.spec.ts`, and `AGENTS.md`/`CLAUDE.md`/`GEMINI.md`. Agent docs, tests, e2e files, docs, secrets, and tarballs are not packed.
- `LICENSE` is Apache-2.0 and must not be modified.

## Boundaries

### Always

- Run and paste the relevant command output.
- Add a regression test for a bug fix and behavior tests for new wiring.
- Preserve files, messages, and configuration outside the intended change. Do not rewrite user data as a side effect.
- Update `README.md`, the relevant `docs/` page, and `CHANGELOG.md` for user-visible changes.
- Update package contents and `npm run check:package` together when adding a publishable resource.
- Use conventional commits: `type(scope): subject`.

### Ask first

- Add any dependency, optional dependency, or install script.
- Change the command name, output contract, `customType`, or UI/headless behavior.
- Add resources, configuration, network access, tools, or persistent state.
- Change the Pi baseline, Node requirement, CI matrix, or release configuration.
- Enable publishing, change package privacy, or change automatic release/tagging policy.

### Never

- Commit `node_modules`, tarballs, e2e artifacts, secrets, or generated logs.
- Edit `LICENSE`.
- Add a Pi host package to `dependencies`; it stays a peer dependency.
- Weaken cancellation, cleanup, environment isolation, or package allowlisting.
- Inherit provider credentials into an e2e Pi process or write tests against a real home directory.
- Tag or publish without explicit authorization.
- Claim test or platform coverage that the evidence does not show.

## Codebase state

- The package is `@cltec/pi-splash-stats` (npm, scoped to the `cltec` org; repository `cltec/pi-splash-stats`), a Pi extension with no runtime dependencies. It renders prefill/generation statistics for Splash backends in the TUI and stays silent in print/JSON/RPC modes. The SPECIFICATION.md acceptance criteria are the contract for the behavior.
- There is no build, lint, or typecheck. CI runs the checks on Node 22 and 24 on Linux and installs the pinned Pi version from `scripts/quality.json` into a temporary prefix outside the checkout; that install needs network, while the checks themselves are offline.
- TypeScript is stripped, not typechecked. Avoid parameter properties, enums, and namespaces.
- The checkout is loaded with `-e`; the packed archive is extracted and loaded as a local directory through the Pi manifest in `package.json`. E2E does not exercise the `pi install` command or registry installation.
- The manifest sets `"private": false`; publication still requires `ENABLE_NPM_PUBLISH` to equal `true`. Disabled means no npm publication or GitHub Release. A reviewed stable version increase with matching changelog merged into `main` requests release: automation verifies the exact commit with Node 22/24 offline checks and pinned-Pi e2e, creates/verifies its matching tag without moving conflicts, then explicitly dispatches `Release`. Unchanged versions do nothing; invalid/decreased versions fail. Retry dispatch against the same verified tag/commit. Serialize release intents without cancelling active runs, but do not claim GitHub concurrency is a durable FIFO queue. The release workflow packs final `release/package.tgz`, tests those exact bytes with `PACKAGE_ARCHIVE`, and publishes them through trusted publishing with integrity-matching retry checks. See `docs/RELEASING.md`. Agents must not tag or publish locally without explicit authorization.

## Scoped AGENTS.md

- [`src/AGENTS.md`](src/AGENTS.md) — source layout, API contract, and extension conventions.
- [`test/AGENTS.md`](test/AGENTS.md) — offline unit, wiring, and tooling test rules.
- [`e2e/AGENTS.md`](e2e/AGENTS.md) — real-Pi isolation, cleanup, and artifact rules.
