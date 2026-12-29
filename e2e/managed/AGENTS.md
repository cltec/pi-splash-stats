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

- Pins are verified before anything runs; a missing or incompatible prerequisite
  is BLOCKED (exit 2), never PASS. `PI_BIN`/`LLAMA_SWAP_BIN` overrides must be
  absolute paths.
- Dedicated temporary HOME, Pi agent dir, workdir, and evidence dir per run;
  explicit environment allowlist; never spread `process.env`/`os.environ` into
  children. No provider credentials; loopback traffic only; no live Splash
  service, model store, or registry access.
- Owned-process hygiene: every spawned pid is tracked and reaped/killed in
  `finally`; the journey never signals anything it does not own and never uses a
  descriptor PID as signal authority.
- Assertions observe actual behavior: stats text in the PTY capture, fixture
  request records (paths, model, credential/header PRESENCE only), descriptor
  instance stability across reopen, stopped phase and removed descriptor after
  explicit stop. No secrets, tokens, or environment dumps in evidence.
- Evidence: sanitized schema-1 JSON under `.superpowers/sdd/.../journey-evidence/`
  (gitignored). Never commit artifacts.

## Commands

| Task | Command |
| --- | --- |
| Launch journey | `python3 -B e2e/managed/journey.py --backend fixture --scenario launch` |

Later slices grow scenarios (`switch`, `idle`, `reload`) in this same driver;
do not fork a second driver.
