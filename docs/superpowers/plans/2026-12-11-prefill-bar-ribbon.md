# Prefill Bar Ribbon Style Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The prefill progress bar renders in a cleaner ribbon style (`▬`/`─`) by default, with `PI_SPLASHSTATS_BAR_TYPE=0` restoring the classic block style (`█`/`░`), position and length unchanged.

**Architecture:** A pure `BarType` string union, `parseBarType()`, and a `barType` parameter threaded through `formatBar`/`prefillLine` in `src/format.ts`. The thin adapter (`src/index.ts`) reads the environment variable once at extension load and passes the parsed value to the formatters for both UI surfaces. Spec, README, changelog, and the verify-skill feature map are updated in the same change set.

**Tech Stack:** Node 22.18+ TypeScript (stripped, not typechecked), `node:test`, no dependencies.

**Spec:** `docs/superpowers/specs/2026-12-11-prefill-bar-ribbon-design.md`

## Global Constraints

- No new runtime dependencies; no build, lint, or typecheck step. No enums, parameter properties, or namespaces (Node strips types only).
- The extension stays completely silent in print/JSON/RPC modes (SPEC §8.4): the env var must never cause discovery, enrichment, or UI outside TUI.
- Bar cell counts are invariant: 20 full / 10 narrow / 6 tiny (SPEC §8.2); rendered line length must be identical between both styles in single-width (East Asian Ambiguous = narrow) terminal settings — ambiguous glyphs (`─`, `█`) may render double-width in terminals configured that way.
- Tests are offline and deterministic: no Pi process, no network, no `npm pack`; `process.env` changes are saved and restored (finally).
- `SPECIFICATION.md` is the behavior contract — §8.2 is updated in the same change as the code.
- Conventional commits: `type(scope): subject`.
- The verify-skill feature map lives at `.cursor/skills/verify-pi-splash-stats/` (`.agents/skills/verify-pi-splash-stats` is a symlink to it); edit the real path.

## Review Focus

- Invalid env values (`"2"`, `"abc"`, `""`, `" 0"`, `"classic"`) → ribbon default renders, no crash (Task 1 pins each).
- Env var set in a non-TUI mode (`print`) → zero discovery calls, no working message, no widget (Task 2).
- Value is read once at extension load; `/reload` re-invokes `extension()` and re-reads the same immutable value — no per-request re-read (Task 2; existing reload-safe test at `test/extension.test.ts:477` must stay green).
- Chat working-message surface and summary above-editor widget surface render the same selected style (Task 2 covers chat; the summary assertion extends `test/summary-observer.test.ts`).
- Ribbon glyphs render correctly in a real terminal (Block Elements U+25AC / Box Drawing U+2500) — PTY evidence, not just unit strings (Task 4).

---

### Task 1: Pure bar style in `src/format.ts`

**Files:**
- Modify: `src/format.ts` (doc comment lines 1-8, add `BarType`/`parseBarType`, `formatBar` lines 46-50, `prefillLine` lines 64-89)
- Test: `test/format.test.ts`

**Interfaces:**
- Produces (consumed by Task 2):
  - `export type BarType = "classic" | "ribbon"`
  - `export function parseBarType(raw: string | undefined): BarType`
  - `export function formatBar(percent: number, cells: number = BAR_CELLS, barType: BarType = "ribbon"): string`
  - `export function prefillLine(display: PrefillDisplay | null, width: number = Number.MAX_SAFE_INTEGER, barType: BarType = "ribbon"): string`

- [ ] **Step 1: Write the failing tests**

In `test/format.test.ts`, add imports of `parseBarType` and the new cases; update the existing glyph assertions (lines 15-20, 59-60, 78, 85) from `█`/`░` to the ribbon default `▬`/`─`:

```ts
test("formatBar ribbon style (default)", () => {
  assert.equal(formatBar(50, 20, "ribbon"), "▬".repeat(10) + "─".repeat(10));
  assert.equal(formatBar(40, 20, "ribbon"), "▬".repeat(8) + "─".repeat(12));
  assert.equal(formatBar(0, 20, "ribbon"), "─".repeat(20));
  assert.equal(formatBar(100, 20, "ribbon"), "▬".repeat(20));
  assert.equal(formatBar(Number.NaN, 20, "ribbon"), "─".repeat(20));
  assert.equal(formatBar(50), "▬".repeat(10) + "─".repeat(10)); // default style
});

test("formatBar classic style is unchanged", () => {
  assert.equal(formatBar(50, 20, "classic"), "█".repeat(10) + "░".repeat(10));
  assert.equal(formatBar(40, 20, "classic"), "█".repeat(8) + "░".repeat(12));
  assert.equal(formatBar(Number.NaN, 20, "classic"), "░".repeat(20));
});

test("parseBarType maps env values with ribbon default", () => {
  assert.equal(parseBarType("0"), "classic");
  assert.equal(parseBarType("1"), "ribbon");
  assert.equal(parseBarType(undefined), "ribbon");
  assert.equal(parseBarType(""), "ribbon");
  assert.equal(parseBarType("2"), "ribbon");
  assert.equal(parseBarType(" 0"), "ribbon");
  assert.equal(parseBarType("classic"), "ribbon");
});

test("prefillLine renders ribbon by default and classic on request", () => {
  const bar40 = (f: string, e: string) => f.repeat(8) + e.repeat(12);
  assert.equal(prefillLine({ percent: 40, rate: null, etaMs: null }),
    "Prefilling... " + bar40("▬", "─") + "  40%");
  assert.equal(prefillLine({ percent: 40, rate: null, etaMs: null }, Number.MAX_SAFE_INTEGER, "classic"),
    "Prefilling... " + bar40("█", "░") + "  40%");
});
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `node --test test/format.test.ts`
Expected: FAIL — `parseBarType` is not exported; ribbon assertions fail against classic glyphs.

- [ ] **Step 3: Implement in `src/format.ts`**

Add `BarType`, per-style glyph pairs (classic `█`/`░`, ribbon `▬`/`─`), and `parseBarType` (exact match: `"0"` → `"classic"`, `"1"` → `"ribbon"`, else `"ribbon"`). Thread `barType` through `formatBar` and the `build()` closure in `prefillLine`. Update the module doc comment (lines 1-8) to name the two styles and `PI_SPLASHSTATS_BAR_TYPE`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `node --test test/format.test.ts`
Expected: PASS (all subtests).

- [ ] **Step 5: Commit**

```bash
git add src/format.ts test/format.test.ts
git commit -m "feat(format): ribbon prefill bar style with classic override"
```

### Task 2: Adapter reads `PI_SPLASHSTATS_BAR_TYPE`

**Files:**
- Modify: `src/index.ts` (inside `extension()`, near top: read + parse; `renderProgressFrame` line 158: pass `barType`)
- Test: `test/extension.test.ts`, `test/summary-observer.test.ts`

**Interfaces:**
- Consumes: `parseBarType`, `prefillLine(display, width, barType)` from Task 1.
- Produces: no new exports; behavior is the rendered working-message/widget line.

- [ ] **Step 1: Write the failing wiring tests**

In `test/extension.test.ts`, add a test following the existing TUI-journey pattern (fixtures `makePi()` line 31, `makeCtx()` line 64, frame driving as in the test at line 176). Save/restore the env var in `finally`:

```ts
test("PI_SPLASHSTATS_BAR_TYPE selects the prefill bar style (ribbon default)", async () => {
  const saved = process.env.PI_SPLASHSTATS_BAR_TYPE;
  try {
    for (const [value, filled, empty] of [
      [undefined, "▬", "─"],
      ["1", "▬", "─"],
      ["0", "█", "░"],
      ["bogus", "▬", "─"],
    ] as const) {
      if (value === undefined) delete process.env.PI_SPLASHSTATS_BAR_TYPE;
      else process.env.PI_SPLASHSTATS_BAR_TYPE = value;
      // drive one 50% prompt_progress frame through the TUI journey pattern
      // assert the captured setWorkingMessage line contains
      //   filled.repeat(10) + empty.repeat(10)
    }
  } finally {
    if (saved === undefined) delete process.env.PI_SPLASHSTATS_BAR_TYPE;
    else process.env.PI_SPLASHSTATS_BAR_TYPE = saved;
  }
});

test("non-TUI mode with PI_SPLASHSTATS_BAR_TYPE set stays silent (SPEC 8.4)", async () => {
  // set env to "0"; ctx.mode = "print"; drive the same journey
  // assert: zero discovery calls, setWorkingMessage never called, setWidget never called
});
```

In `test/summary-observer.test.ts`, extend the existing prefill-line assertion (it currently asserts the `Prefilling` summary line) so it runs once with `PI_SPLASHSTATS_BAR_TYPE=0` and asserts the classic bar in the widget line, saving/restoring the env var the same way.

- [ ] **Step 2: Run tests to verify they fail**

Run: `node --test test/extension.test.ts test/summary-observer.test.ts`
Expected: FAIL — env var has no effect; lines render ribbon for the `"0"` case.

- [ ] **Step 3: Implement in `src/index.ts`**

Inside `extension()`, near the top: `const barType = parseBarType(process.env.PI_SPLASHSTATS_BAR_TYPE);` (import `parseBarType` from `./format.ts`). In `renderProgressFrame`, change `showPrefill(prefillLine(snap))` to `showPrefill(prefillLine(snap, undefined, barType))` — the closure already captures `barType`, so both surfaces (chat working message and summary widget) get the same style.

- [ ] **Step 4: Run tests to verify they pass**

Run: `node --test test/extension.test.ts test/summary-observer.test.ts test/format.test.ts`
Expected: PASS (all files, including the existing reload-safe test at line 477).

- [ ] **Step 5: Commit**

```bash
git add src/index.ts test/extension.test.ts test/summary-observer.test.ts
git commit -m "feat(adapter): select prefill bar style via PI_SPLASHSTATS_BAR_TYPE"
```

### Task 3: Spec, README, changelog, feature map

**Files:**
- Modify: `SPECIFICATION.md` (§8.2, lines 279-296)
- Modify: `README.md` (under `## Usage`, line 65)
- Modify: `CHANGELOG.md` (`## [Unreleased]`)
- Modify: `.cursor/skills/verify-pi-splash-stats/features/summaries.md` (line 30 example)

**Interfaces:**
- Consumes: the final behavior from Tasks 1-2. No code.

- [ ] **Step 1: Update `SPECIFICATION.md` §8.2**

Replace the prefill illustrative line with the ribbon default:
`Prefilling... ▬▬▬▬▬▬▬▬────────────  40% · 30s · 1234.5 tok/s`
Keep the "20-cell filled/empty bar" bullet (style-neutral) and add one bullet:
"The bar style is selected by the `PI_SPLASHSTATS_BAR_TYPE` environment variable: `0` renders the classic block style (`█`/`░`), `1` renders the ribbon style (`▬`/`─`); unset or invalid values render the ribbon style. The value is read once when the extension loads."

- [ ] **Step 2: Update `README.md`**

Add a short `### Bar style` subsection under `## Usage`:
"The prefill progress bar renders in ribbon style (`▬`/`─`) by default. Set `PI_SPLASHSTATS_BAR_TYPE=0` in the environment Pi is launched from to restore the classic block style (`█`/`░`); `1` or any other value keeps the ribbon style. The value is read when the extension loads."

- [ ] **Step 3: Update `CHANGELOG.md`**

Under `## [Unreleased]`, add a `### Changed` entry:
"The prefill progress bar now renders in a cleaner ribbon style (`▬`/`─`) by default. Set `PI_SPLASHSTATS_BAR_TYPE=0` to restore the classic block style (`█`/`░`); `1` or an unset/invalid value keeps the ribbon style."

- [ ] **Step 4: Update the verify-skill feature map**

`.cursor/skills/verify-pi-splash-stats/features/summaries.md` line 30: update the example line to the ribbon glyphs (`Prefilling... ▬▬▬▬▬▬▬▬▬▬──────────  50% · 2s · 20.0 tok/s`).

- [ ] **Step 5: Verify no stale glyph references remain**

Run: `rg -n "█|░" --glob '!node_modules' --glob '!.verification-evidence' . && rg -ln "█|░" .cursor/skills/verify-pi-splash-stats/features/` (expecting EMPTY output)
Expected: the only remaining `█`/`░` hits are the deliberate classic-style references in `SPECIFICATION.md`, `README.md`, `CHANGELOG.md`, `src/format.ts`, and `test/format.test.ts`; zero hits in the feature map.

- [ ] **Step 6: Commit**

```bash
git add SPECIFICATION.md README.md CHANGELOG.md .cursor/skills/verify-pi-splash-stats/features/summaries.md
git commit -m "docs: document ribbon prefill bar and PI_SPLASHSTATS_BAR_TYPE"
```

### Task 4: Full check, e2e, and real-Pi PTY evidence

**Files:**
- Modify: `.cursor/skills/verify-pi-splash-stats/scripts/verify.py` (`clean_env`, lines 60-70)

**Interfaces:**
- Consumes: everything from Tasks 1-3.

- [ ] **Step 1: Run the full offline check**

Run: `npm run check`
Expected: PASS (unit/wiring/tooling tests + package allowlist). Paste output as evidence.

- [ ] **Step 2: Run the repo e2e suite (wiring changed)**

Run: `npm run test:e2e`
Expected: PASS. Paste output as evidence.

- [ ] **Step 3: Add env pass-through to the verify harness**

In `verify.py` `clean_env`, after the fixed allowlist dict is built, forward the one known cosmetic variable when the parent process set it:

```python
bar = os.environ.get("PI_SPLASHSTATS_BAR_TYPE")
if bar is not None:
    env["PI_SPLASHSTATS_BAR_TYPE"] = bar
```

(Keep it a plain pass-through; no defaulting, so an unset parent stays unset in the child.)

- [ ] **Step 4: Preflight the verification harness**

Run: `V=.cursor/skills/verify-pi-splash-stats/scripts/verify.py; "$V" doctor`
Expected: `READY_TO_LAUNCH`.

- [ ] **Step 5: Capture default (ribbon) PTY evidence**

Run: `"$V" run chat`
Expected: PASS. In the printed `.verification-evidence/<id>/` directory, confirm a `*.screen.txt` snapshot from the gated prefill contains `▬` (ribbon bar).

- [ ] **Step 6: Capture classic PTY evidence**

Run: `PI_SPLASHSTATS_BAR_TYPE=0 "$V" run chat`
Expected: PASS. Confirm a gated-prefill `*.screen.txt` snapshot contains `█` (classic bar).

- [ ] **Step 7: Commit the harness change**

```bash
git add .cursor/skills/verify-pi-splash-stats/scripts/verify.py
git commit -m "test(verify): forward PI_SPLASHSTATS_BAR_TYPE to isolated Pi"
```
