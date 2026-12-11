import assert from "node:assert/strict";
import test from "node:test";

import { COALESCE_MS, SUMMARY_ALIGN_COLS, UiController, WIDGET_KEY } from "../src/ui.ts";

function makeUi() {
  const calls: { method: string; args: unknown[] }[] = [];
  const ui = {
    calls,
    adapter: {
      setWorkingMessage(message?: string) {
        calls.push({ method: "working", args: [message] });
      },
      setWidget(key: string, content: string[] | undefined) {
        calls.push({ method: "widget", args: [key, content] });
      },
    },
  };
  return ui;
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

interface FakeTheme {
  fg(token: string, text: string): string;
}
type WidgetFactory = (tui?: unknown, theme?: FakeTheme) => { render(width: number): string[]; invalidate(): void };

/** Render widget content the way a host would: factories receive theme at render time. */
function widgetText(content: unknown, width = 120, theme?: FakeTheme): string[] | undefined {
  return typeof content === "function" ? (content as WidgetFactory)(undefined, theme).render(width) : content as string[] | undefined;
}

/** Summary widget lines align under Pi's status-line chrome ("── <spinner> "). */
const aligned = (line: string): string => " ".repeat(SUMMARY_ALIGN_COLS) + line;

/** Framed summary geometry (Option A): box edges span the underlying Pi
 *  message; left edge at the message column, inner text padded to fill. */
const framed = (line: string, innerMin = 0): string[] => {
  const pad = " ".repeat(SUMMARY_ALIGN_COLS);
  const inner = Math.max(line.length + 2, innerMin);
  const trail = " ".repeat(inner - 1 - line.length);
  return [pad + "┌" + "─".repeat(inner) + "┐", pad + "│ " + line + trail + "│"];
};

test("identical lines are rendered once (dedupe)", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showGeneration("Generating... ≈6 tok");
  controller.showGeneration("Generating... ≈6 tok");
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, "widget");
  assert.equal(calls[0].args[0], WIDGET_KEY);
  assert.deepEqual(widgetText(calls[0].args[1]), framed("Generating... ≈6 tok"));
  controller.dispose();
});

test("same-phase updates coalesce to at most one render per 100ms window", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showPrefill("Prefilling... 10%");
  controller.showPrefill("Prefilling... 20%");
  controller.showPrefill("Prefilling... 30%");
  assert.equal(calls.length, 0); // nothing rendered before the coalesce window
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 1);
  assert.deepEqual(calls[0], { method: "working", args: ["Prefilling... 30%"] });
  controller.dispose();
});

test("generation phase coalesces same-phase updates after the immediate transition render", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  for (let i = 0; i < 5; i++) controller.showGeneration(`Generating... ≈${i} tok`);
  // Only the immediate prefill->generation transition render happened; the
  // remaining four same-phase lines are still coalesced (SPEC 10.3).
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, "widget");
  assert.deepEqual(widgetText(calls[0].args[1]), framed("Generating... ≈0 tok"));
  await sleep(COALESCE_MS + 30);
  // Exactly one further coalesced render of the last line within the window.
  assert.equal(calls.length, 2);
  assert.equal(calls[1].method, "widget");
  assert.deepEqual(widgetText(calls[1].args[1]), framed("Generating... ≈4 tok"));
  controller.dispose();
});

test("chat generation takes over the working message in place (no restore, no widget)", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showPrefill("Prefilling... 50%");
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, "working");
  // Prefill->generation transition renders immediately and keeps ownership.
  controller.showGeneration("Working... 0s · ≈2 tok", undefined, "working");
  assert.deepEqual(calls[1], { method: "working", args: ["Working... 0s · ≈2 tok"] });
  assert.equal(calls.filter((c) => c.method === "widget").length, 0, "no widget owned for chat");
  // Same-phase updates coalesce into the working message.
  controller.showGeneration("Working... 1s · ≈2 tok", undefined, "working");
  controller.showGeneration("Working... 2s · ≈3 tok", undefined, "working");
  assert.equal(calls.length, 2);
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 3);
  assert.deepEqual(calls[2], { method: "working", args: ["Working... 2s · ≈3 tok"] });
  // Identical lines are deduplicated.
  controller.showGeneration("Working... 2s · ≈3 tok", undefined, "working");
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 3);
  // Cleanup restores the static working message.
  controller.clearAll();
  assert.deepEqual(calls[calls.length - 1], { method: "working", args: [undefined] });
  controller.dispose();
});

test("chat generation from the idle phase renders immediately through the working message", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showGeneration("Working... 0s · ≈2 tok", undefined, "working");
  assert.deepEqual(calls, [{ method: "working", args: ["Working... 0s · ≈2 tok"] }]);
  controller.dispose();
});

test("phase change restores the working message immediately and renders the widget immediately", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showPrefill("Prefilling... 50%");
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, "working");
  controller.showGeneration("Generating... ≈2 tok");
  // Both the restore and the widget render synchronously.
  assert.equal(calls.length, 3);
  assert.deepEqual(calls[1], { method: "working", args: [undefined] });
  assert.equal(calls[2].method, "widget");
  assert.deepEqual(widgetText(calls[2].args[1]), framed("Generating... ≈2 tok"));
  controller.dispose();
});

test("summary widget lines shed the frame progressively on narrow widths", () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showGeneration("≈5 tok");
  const wide = widgetText(calls[calls.length - 1].args[1], 120);
  assert.deepEqual(wide, framed("≈5 tok"), "full frame when it fits");
  const medium = widgetText(calls[calls.length - 1].args[1], 11);
  assert.deepEqual(medium, ["     │ ≈5 tok │"], "pipe sides without the top border");
  const tight = widgetText(calls[calls.length - 1].args[1], 8);
  assert.deepEqual(tight, [aligned("≈5 tok")], "indented line only");
  const cramped = widgetText(calls[calls.length - 1].args[1], 4);
  assert.deepEqual(cramped, ["≈5 tok"], "raw line below the alignment floor");
  controller.dispose();
});

test("summary box edges span the underlying Pi message width when supplied", () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter, { innerWidth: () => 37 });
  controller.showGeneration("≈5 tok");
  const lines = widgetText(calls[calls.length - 1].args[1], 120);
  assert.deepEqual(lines, framed("≈5 tok", 37), "box spans the message label width");
  assert.ok((lines[0] as string[]).length === SUMMARY_ALIGN_COLS + 39, "outer width equals the label length");
  controller.dispose();
});

test("widget lines use the host thinking color when the theme exposes it", () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter, { thinkingLevel: () => "medium" });
  controller.showGeneration("≈5 tok");
  const theme: FakeTheme & { getThinkingBorderColor(level: string): (text: string) => string } = {
    fg: (token, text) => `<${token}>${text}</${token}>`,
    getThinkingBorderColor: (level) => (text) => `[${level}:${text}]`,
  };
  const raw = framed("≈5 tok");
  assert.deepEqual(
    widgetText(calls[calls.length - 1].args[1], 120, theme),
    [`[medium:${raw[0]}]`, `[medium:${raw[1]}]`],
    "every box line, borders included, carries the thinking color",
  );
  controller.dispose();
});

test("widget lines fall back to muted when the theme lacks thinking colors", () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter, { thinkingLevel: () => "medium" });
  controller.showGeneration("≈5 tok");
  const theme: FakeTheme = { fg: (token, text) => `<${token}>${text}</${token}>` };
  assert.deepEqual(widgetText(calls[calls.length - 1].args[1], 120, theme), framed("≈5 tok").map((l) => `<muted>${l}</muted>`));
  controller.dispose();
});

test("widget lines carry the muted theme token; the working message stays unstyled", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showGeneration("63.7 tok/s · ≈456 tok");
  assert.equal(calls.length, 1);
  const content = calls[0].args[1];
  assert.equal(typeof content, "function", "widget content is a themed factory");
  const themed: FakeTheme = { fg: (token, text) => `<${token}>${text}</${token}>` };
  const themedLines = framed("63.7 tok/s · ≈456 tok").map((l) => `<muted>${l}</muted>`);
  assert.deepEqual(widgetText(content, 120, themed), themedLines);
  // Without a theme (fakes, degraded host) the raw lines survive.
  assert.deepEqual(widgetText(content), framed("63.7 tok/s · ≈456 tok"));
  // The chat working-message surface is never themed by this extension.
  controller.showPrefill("Prefilling... 50%");
  await sleep(COALESCE_MS + 30);
  assert.deepEqual(calls[calls.length - 1], { method: "working", args: ["Prefilling... 50%"] });
  controller.dispose();
});

test("clearAll restores the working message only when this extension overrode it", async () => {
  const untouched = makeUi();
  const untouchedController = new UiController(untouched.adapter);
  untouchedController.clearAll();
  assert.equal(untouched.calls.length, 0);
  untouchedController.dispose();

  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showPrefill("Prefilling... 10%");
  await sleep(COALESCE_MS + 30);
  controller.clearAll();
  const methods = calls.map((c) => c.method);
  assert.deepEqual(methods, ["working", "working"]);
  assert.deepEqual(calls[1], { method: "working", args: [undefined] });
  controller.dispose();
});

test("clearAll clears only the namespaced widget", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showGeneration("Generating... ≈6 tok");
  controller.clearAll();
  const widgets = calls.filter((c) => c.method === "widget");
  assert.equal(widgets.length, 2);
  assert.deepEqual(widgets[1], { method: "widget", args: [WIDGET_KEY, undefined] });
  controller.dispose();
});

test("dispose cancels pending timers; no render survives shutdown", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showPrefill("Prefilling... 10%");
  controller.dispose();
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 0);
});

test("cleanup renders immediately even with a pending coalesced update", async () => {
  const { adapter, calls } = makeUi();
  const controller = new UiController(adapter);
  controller.showPrefill("Prefilling... 10%");
  controller.clearAll(); // the pending line flushes, then the working message is restored
  const methods = calls.map((c) => c.method);
  assert.deepEqual(methods, ["working", "working"]);
  assert.deepEqual(calls[1], { method: "working", args: [undefined] });
  await sleep(COALESCE_MS + 30);
  assert.equal(calls.length, 2); // nothing further
  controller.dispose();
});

test("a throwing UI API disables the affected display without throwing", async () => {
  const calls: string[] = [];
  const controller = new UiController({
    setWorkingMessage(message?: string) {
      calls.push("working:" + message);
      throw new Error("terminal gone");
    },
    setWidget() {
      calls.push("widget");
    },
  });
  controller.showPrefill("Prefilling... 10%");
  await new Promise((resolve) => setTimeout(resolve, COALESCE_MS + 30));
  // No throw escaped; further prefill updates are disabled, widget still works.
  controller.showGeneration("Generating... ≈1 tok");
  assert.equal(calls.filter((c) => c.startsWith("working")).length, 1);
  assert.equal(calls.includes("widget"), true);
  controller.clearAll();
  controller.dispose();
});
