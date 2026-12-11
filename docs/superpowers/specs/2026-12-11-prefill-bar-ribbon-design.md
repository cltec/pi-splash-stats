# Prefill progress bar: ribbon style with environment override

**Status:** proposed (short design, 2026-12-11)

## Intent and why

The prefill progress bar currently renders as a full-block bar (`██████░░░░`), which reads heavy in the prompt bar. The requester wants the cleaner look seen in other TUI status bars: a thin ribbon for filled cells and a hairline for empty cells. Position and length stay exactly as they are; only the glyphs change. Because the old look is somebody's favorite, the style is selectable via one environment variable, with the new look as the default for all users.

## Goals

- New default bar style ("ribbon"): filled cell `▬` (U+25AC black rectangle), empty cell `─` (U+2500 light horizontal).
- Classic style ("classic") unchanged: `█` (U+2588) / `░` (U+2591).
- Environment variable `PI_SPLASHSTATS_BAR_TYPE`: `"0"` → classic, `"1"` → ribbon. Unset or any invalid value → ribbon (the new default).
- Bar cell counts (20 / 10 / 6), line layout, separators, drop order, and both surfaces (chat working message, summary above-editor widget) are unchanged.
- Documented in `README.md`, `SPECIFICATION.md` §8.2, `CHANGELOG.md`, and the verify-skill feature map.

## Non-goals

- No bar-length, position, or surface change; no generation-line change.
- No Pi settings-file configuration, no per-request or per-session runtime switching — the value is read once when the extension loads.
- No colors (SPEC §8.2 forbids fixed theme colors).
- No new files, so the package allowlist is untouched.

## Constraints

- Pure logic stays in `src/format.ts`; `src/index.ts` stays thin wiring. The adapter reads the environment variable (process input) and threads the parsed value into the pure formatters.
- Reading one environment variable is an intentional, user-approved exception to the "reads no configuration" invariant in the root `AGENTS.md`; it is process environment, not files or network. The spec and README document it.
- No new dependencies; no enums (string union); TypeScript is stripped, not typechecked.
- Both glyph pairs are single-cell wide under standard (East Asian Ambiguous = narrow) terminal settings, so line length and the narrow-width adaptation thresholds stay identical between styles. Caveat: `─` and `█` are East Asian Ambiguous while `▬` and `░` are not; a terminal configured to render ambiguous glyphs double-width displays the classic bar in more columns.
- Tests are offline and deterministic: `process.env` manipulation is saved and restored; no Pi process, no network.
- `SPECIFICATION.md` is the behavior contract: §8.2 is updated in the same change as the code.

## Approaches considered

1. **Environment variable + pure formatter parameter** (chosen): a pure `parseBarType()` plus a `barType` parameter on `formatBar`/`prefillLine`; the adapter reads the env var once at extension load. Minimal surface, fully unit-testable, zero new infrastructure.
2. Hardcode the new look, no override: simplest, but drops the opt-out to the classic look the requester explicitly asked for.
3. Pi settings-file configuration: idiomatic for Pi but adds file I/O, schema, and validation for a cosmetic flag; the requester asked to keep it simple. Rejected.

## Design

### Bar styles

| Style | Env value | Filled | Empty |
| --- | --- | --- | --- |
| ribbon (default) | `"1"`, unset, invalid | `▬` U+25AC | `─` U+2500 |
| classic | `"0"` | `█` U+2588 | `░` U+2591 |

- `type BarType = "classic" | "ribbon"` in `src/format.ts`.
- `parseBarType(raw: string | undefined): BarType` — exact-string match: `"0"` → classic, `"1"` → ribbon, everything else (unset, empty, padded, unknown) → ribbon.
- `formatBar(percent: number, cells: number = BAR_CELLS, barType: BarType = "ribbon")` and `prefillLine(display, width = Number.MAX_SAFE_INTEGER, barType = "ribbon")` thread the style through; the module doc comment notes the env var.
- `src/index.ts` reads `process.env.PI_SPLASHSTATS_BAR_TYPE` once inside `extension()` (a `/reload` re-invokes `extension()`, re-reading the same immutable value) and passes `barType` to `prefillLine` for both the chat and summary surfaces.
- 50% example: `Prefilling... ▬▬▬▬▬▬▬▬▬▬──────────  50% · 3s · 20.0 tok/s`

## Left to the builder

- Exact test coverage per the plan (parse edge cases, both styles, non-TUI silence with the env var set, both surfaces).
- The verify harness (`verify.py` `clean_env`) uses a fixed environment allowlist; a deterministic pass-through for `PI_SPLASHSTATS_BAR_TYPE` is needed to capture real-Pi PTY evidence of the classic style.
