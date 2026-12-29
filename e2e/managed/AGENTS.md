# AGENTS.md — e2e/managed

Scoped rules for the managed (splash-man) journey lane. The root and `e2e/AGENTS.md`
isolation rules still apply; this file adds the managed-lane specifics.

## What this lane proves

`journey.py --backend fixture --scenario launch` drives the real user path with
exact pinned tools: real Pi (baseline from `scripts/quality.json`, selected through an explicit
absolute `PI_BIN` when set), the packed extension loaded through temporary settings, a freshly built
Go `splash-man`, actual llama-swap v286, and a synthetic Splash HTTP child at the server boundary.
Fixture mode replaces ONLY the Splash server child; it is bounded local-fixture evidence, not GPU or
real-Splash qualification. This slice covers the launch scenario only: one verified model per
conversation, no model switching, idle unload, or reload — do not document or assert switching
behavior here until its slice lands.

## Invariants

- Linux only: run it through CI or `act -j managed`. Elsewhere the journey FAILs
  with that instruction; there is no fallback.
- Pins are verified before anything runs; a missing or incompatible prerequisite
  is FAIL (exit 1), never PASS or a skip. `PI_BIN` and `LLAMA_SWAP_BIN` are
  required; `SPLASH_MAN_BIN` and `PACKAGE_ARCHIVE` select prebuilt artifacts.
  All are absolute paths.
- Dedicated temporary HOME, Pi agent dir, workdir, and evidence dir per run;
  explicit environment allowlist; never spread `process.env`/`os.environ` into
  children. No provider credentials; loopback traffic only; no live Splash
  service, model store, or registry access.
- A process counts as gone only once the harness has reaped it; a process
  listing is diagnostic, never proof. The harness is a child subreaper
  (`reaper.py`), so detached descendants reparent to it, and cleanup passes only
  when `waitpid(-1)` answers ECHILD within a bound. A survivor, a timeout or an
  exception is FAIL.
- Forced recovery (after a failed natural Stop) signals only PIDs in the
  harness's own kernel child list, never a descriptor PID, and never turns the
  failure into a pass.
- Pi is typed at only after its footer is drawn (`wait_pi_ready`); quiet output
  is not readiness.
- `splash-man pi` drops the harness's offline variables from Pi's environment, so
  `pi` on the journey's PATH is a shim that restores them.
- Assertions observe actual behavior: stats text in the PTY capture, fixture
  request records (paths, model, credential/header PRESENCE only), descriptor
  instance stability across reopen, stopped phase and removed descriptor after
  explicit stop. No secrets, tokens, or environment dumps in evidence.
- Evidence: sanitized schema-1 JSON under `.superpowers/sdd/.../journey-evidence/`
  (gitignored). Never commit artifacts.

## Commands

| Task | Command |
| --- | --- |
| Whole lane, locally | `act -j managed` (see `docs/TESTING.md`) |
| Launch journey (Linux, as in the CI job) | `python3 -B e2e/managed/journey.py --backend fixture --scenario launch` |
| Harness tests (Linux) | `python3 -B -m unittest discover -s e2e/managed -p '*_test.py'` |

Later slices grow scenarios (`switch`, `idle`, `reload`) in this same driver;
do not fork a second driver.
