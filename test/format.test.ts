import assert from "node:assert/strict";
import test from "node:test";

import {
  BAR_CELLS,
  formatBar,
  formatCount,
  formatEta,
  formatRate,
  generationLine,
  parseBarType,
  prefillLine,
  summaryGenerationLine,
  summaryPrefillLine,
} from "../src/format.ts";

test("bar: 20 filled/empty cells, rounded, clamped", () => {
  assert.equal(formatBar(0), "─".repeat(20));
  assert.equal(formatBar(100), "▬".repeat(20));
  assert.equal(formatBar(40), "▬".repeat(8) + "─".repeat(12));
  assert.equal(formatBar(50), "▬".repeat(10) + "─".repeat(10));
  assert.equal(formatBar(150).length, 20); // clamped
  assert.equal(formatBar(Number.NaN), "─".repeat(20));
  assert.equal(BAR_CELLS, 20);
});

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

test("counts: <1k integers, <10k one-decimal k, larger rounded k", () => {
  assert.equal(formatCount(0), "0");
  assert.equal(formatCount(999), "999");
  assert.equal(formatCount(1000), "1k");
  assert.equal(formatCount(1200), "1.2k");
  assert.equal(formatCount(9999), "10k");
  assert.equal(formatCount(12345), "12k");
  assert.equal(formatCount(Number.NaN), "0");
  assert.equal(formatCount(-3), "0");
});

test("rates: one decimal with tok/s; zero, negative, and non-finite are unavailable", () => {
  assert.equal(formatRate(82.4), "82.4 tok/s");
  assert.equal(formatRate(20), "20.0 tok/s");
  assert.equal(formatRate(0), null);
  assert.equal(formatRate(-1), null);
  assert.equal(formatRate(Number.POSITIVE_INFINITY), null);
  assert.equal(formatRate(Number.NaN), null);
  assert.equal(formatRate(null), null);
  assert.equal(formatRate(undefined), null);
});

test("ETA: seconds below a minute, minutes+seconds with carry above", () => {
  assert.equal(formatEta(30_000), "30s");
  assert.equal(formatEta(59_400), "59s");
  assert.equal(formatEta(60_000), "1m 0s");
  assert.equal(formatEta(90_000), "1m 30s");
  assert.equal(formatEta(125_000), "2m 5s");
  assert.equal(formatEta(null), null);
  assert.equal(formatEta(Number.NaN), null);
  assert.equal(formatEta(-1), null);
});

test("prefill line: segments drop with separators; phase alone when incomplete", () => {
  const full = prefillLine({ percent: 40, rate: 1234.5, etaMs: 30_000 });
  assert.equal(full, "Prefilling... " + "▬▬▬▬▬▬▬▬────────────" + "  40% · 30s · 1234.5 tok/s");
  assert.equal(prefillLine({ percent: 40, rate: null, etaMs: null }), "Prefilling... " + "▬▬▬▬▬▬▬▬────────────" + "  40%");
  assert.equal(prefillLine({ percent: null, rate: 12.3, etaMs: null }), "Prefilling... · 12.3 tok/s");
  assert.equal(prefillLine(null), "Prefilling...");
  for (const line of [full, prefillLine({ percent: 0, rate: null, etaMs: null })]) {
    assert.ok(!line.includes("NaN") && !line.includes("Infinity"));
  }
});

test("prefill line: narrow width drops ETA first, then shortens the bar", () => {
  const display = { percent: 40, rate: 1234.5, etaMs: 30_000 };
  const wide = prefillLine(display);
  assert.ok(wide.includes("30s"));
  // Width that fits without ETA but not with it.
  const noEta = prefillLine(display, wide.length - 4);
  assert.ok(!noEta.includes("30s"));
  assert.ok(noEta.includes("40%"));
  // Narrower: bar shortens, phase and percentage survive.
  const narrow = prefillLine(display, 28);
  assert.equal(narrow, "Prefilling... " + "▬▬────" + "  40%");
  assert.ok(narrow.length <= 28);
  assert.ok(narrow.startsWith("Prefilling..."));
  assert.ok(narrow.includes("40%"));
  assert.ok(!narrow.includes("30s"));
  // Below the minimum (phase + tiny bar + percent), the minimum line is kept.
  const tiny = prefillLine(display, 13);
  assert.equal(tiny, "Prefilling... " + "▬▬────" + "  40%");
  assert.ok(tiny.length <= 30);
});

test("prefillLine renders ribbon by default and classic on request", () => {
  const bar40 = (f: string, e: string) => f.repeat(8) + e.repeat(12);
  assert.equal(prefillLine({ percent: 40, rate: null, etaMs: null }),
    "Prefilling... " + bar40("▬", "─") + "  40%");
  assert.equal(prefillLine({ percent: 40, rate: null, etaMs: null }, Number.MAX_SAFE_INTEGER, "classic"),
    "Prefilling... " + bar40("█", "░") + "  40%");
});

test("generation line: approximate with ≈, exact without, rate segment optional", () => {
  assert.equal(generationLine({ count: 2, exact: false, rate: null, elapsedMs: 1000 }), "Working... 1s · ≈2 tok");
  assert.equal(generationLine({ count: 1200, exact: false, rate: null, elapsedMs: 1000 }), "Working... 1s · ≈1.2k tok");
  assert.equal(generationLine({ count: 7, exact: true, rate: 82.4, elapsedMs: 3000 }), "Working... 3s · 82.4 tok/s · 7 tok");
  assert.equal(generationLine({ count: 7, exact: true, rate: 0, elapsedMs: 3000 }), "Working... 3s · 7 tok");
  assert.equal(generationLine({ count: 123, exact: false, rate: 20, elapsedMs: 2000 }), "Working... 2s · 20.0 tok/s · ≈123 tok");
  assert.equal(generationLine({ count: 123, exact: false, rate: 20, elapsedMs: null }), "Working... 20.0 tok/s · ≈123 tok");
  assert.equal(generationLine({ count: 123, exact: false, rate: 20, elapsedMs: 2000 }, 25), "Working... 2s · ≈123 tok");
  const narrow = generationLine({ count: 12345, exact: true, rate: 82.4, elapsedMs: null }, 21);
  assert.ok(narrow.length <= 21);
  assert.ok(narrow.includes("12k"));
});

test("summary prefill line: bar and percentage only, no prefix, eta, or rate", () => {
  const bar = "▬▬▬▬▬▬▬▬────────────";
  // Rate and ETA are deliberately absent even when available (issue #10):
  // Pi's own compaction status line already labels and times the phase.
  assert.equal(summaryPrefillLine({ percent: 40, rate: 1234.5, etaMs: 30_000 }), bar + "  40%");
  assert.equal(summaryPrefillLine({ percent: 40, rate: null, etaMs: null }), bar + "  40%");
  // An incomplete report hides the line instead of showing a bogus bar.
  assert.equal(summaryPrefillLine({ percent: null, rate: 12.3, etaMs: null }), "");
  assert.equal(summaryPrefillLine(null), "");
});

test("summary prefill line: narrow widths shorten the bar, keeping the percentage", () => {
  const display = { percent: 40, rate: null, etaMs: null };
  assert.equal(summaryPrefillLine(display, 16), "▬▬▬▬──────  40%");
  assert.equal(summaryPrefillLine(display, 12), "▬▬────  40%");
  // Below any bar width the percentage alone survives.
  assert.equal(summaryPrefillLine(display, 3), "40%");
  // Bar style still applies.
  assert.equal(summaryPrefillLine({ percent: 40, rate: null, etaMs: null }, Number.MAX_SAFE_INTEGER, "classic"),
    "████████░░░░░░░░░░░░  40%");
});

test("summary generation line: rate and count only, no elapsed time or prefix", () => {
  assert.equal(summaryGenerationLine({ count: 456, exact: false, rate: 63.7, elapsedMs: 7_000 }), "63.7 tok/s · ≈456 tok");
  assert.equal(summaryGenerationLine({ count: 7, exact: true, rate: null, elapsedMs: 3_000 }), "7 tok");
  assert.equal(summaryGenerationLine({ count: 7, exact: false, rate: 0, elapsedMs: null }), "≈7 tok");
  // Narrow widths drop the rate first; the count always survives.
  assert.equal(summaryGenerationLine({ count: 123, exact: false, rate: 20, elapsedMs: null }, 8), "≈123 tok");
  assert.equal(summaryGenerationLine({ count: 12345, exact: true, rate: 82.4, elapsedMs: null }, 6), "12k tok");
});

test("no line ever contains NaN, Infinity, or a bare placeholder", () => {
  const lines = [
    prefillLine({ percent: 50, rate: Number.NaN, etaMs: Number.POSITIVE_INFINITY }),
    prefillLine({ percent: Number.NaN, rate: null, etaMs: null }),
    generationLine({ count: Number.NaN, exact: false, rate: Number.NaN, elapsedMs: null }),
    generationLine({ count: 5, exact: true, rate: null, elapsedMs: null }),
    summaryPrefillLine({ percent: Number.NaN, rate: Number.NaN, etaMs: Number.POSITIVE_INFINITY }),
    summaryGenerationLine({ count: Number.NaN, exact: false, rate: Number.NaN, elapsedMs: null }),
  ];
  for (const line of lines) {
    assert.ok(!/NaN|Infinity|undefined/.test(line), line);
  }
});
