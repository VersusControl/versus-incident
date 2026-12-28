// @vitest-environment jsdom
import { readdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { cleanup, render } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it } from "vitest";
import type { KubernetesClusterSummary, KubernetesSyncHealthReport } from "@/lib/api";
import { filterFieldClass } from "@/components/KubernetesFilterField";
import { KubernetesFleet } from "@/pages/KubernetesFleet";
import { agentModeTone, statusChipTone } from "@/lib/statusChipTone";
import { AgentChip } from "@/components/TopBar";
import { ModeBadge } from "@/components/AgentModeControl";
import { SeverityBadge } from "@/components/SeverityBadge";

// Small text (11-12 px) must clear WCAG AA, 4.5:1, in both themes. The token
// values come from the theme file and the classes from the rendered markup or
// the pill rules, so a class or token that slips back below AA fails here.

afterEach(cleanup);

type Rgb = readonly [number, number, number];
const css = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "../index.css"), "utf8");
const block = (selector: string) => {
  const start = css.indexOf(selector);
  return css.slice(start, css.indexOf("}", start));
};
const tokens = (text: string) => Object.fromEntries([...text.matchAll(/--([a-z0-9-]+):\s*(\d+) (\d+) (\d+);/g)]
  .map((match) => [match[1], [Number(match[2]), Number(match[3]), Number(match[4])] as Rgb]));
const timelineCss = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "../pages/KubernetesResourceTimeline.css"), "utf8");
const dark = tokens(block(":root,"));
const light = { ...dark, ...tokens(block('[data-theme="light"] {')) };
const themes = [["dark", dark], ["light", light]] as const;

const luminance = (rgb: Rgb) => {
  const [r, g, b] = rgb.map((value) => { const channel = value / 255; return channel <= 0.03928 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4; });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
};
const ratio = (a: Rgb, b: Rgb) => { const [high, low] = [luminance(a), luminance(b)].sort((x, y) => y - x); return (high + 0.05) / (low + 0.05); };
const tint = (fill: Rgb, under: Rgb, alpha: number): Rgb => [0, 1, 2].map((index) => fill[index] * alpha + under[index] * (1 - alpha)) as unknown as Rgb;

// Tailwind text class to theme token, for the colours these surfaces use.
const textToken: Record<string, string> = {
  "text-ink-100": "ink-100", "text-ink-200": "ink-200", "text-ink-300": "ink-300", "text-ink-400": "ink-400",
  "text-sev-ok": "sev-ok", "text-sev-ok-text": "sev-ok-text",
  "text-sev-warn": "sev-warn", "text-sev-warning": "sev-warn", "text-sev-warning-text": "sev-warn-text",
  "text-sev-critical": "sev-critical", "text-sev-critical-text": "sev-critical-text",
  "text-sev-info": "sev-info", "text-sev-high": "sev-high",
};
const colourOf = (classes: string) => {
  const found = classes.split(/\s+/).filter((name) => name in textToken);
  expect(found, classes).toHaveLength(1);
  return textToken[found[0]];
};
const surfaces = ["surface", "surface-raised", "surface-sunken"] as const;

describe("small text contrast", () => {
  it.each(themes)("keeps ok, warning and critical pills at 4.5:1 on every surface in the %s theme", (name, theme) => {
    for (const [pill, fill] of [["good", "sev-ok"], ["warn", "sev-warn"], ["bad", "sev-critical"], ["accent", "sev-info"]] as const) {
      const rule = block(`.pill-${pill} `);
      const override = name === "light" && css.includes(`[data-theme="light"] .pill-${pill} `) ? block(`[data-theme="light"] .pill-${pill} `) : undefined;
      const text = colourOf((override ?? rule).replace(/[{};]/g, " "));
      for (const surface of surfaces) {
        const value = ratio(theme[text], tint(theme[fill], theme[surface], 0.15));
        expect({ pill, surface, clears: value >= 4.5 }).toEqual({ pill, surface, clears: true });
      }
    }
  });

  it.each(themes)("keeps filter labels and secondary card text at 4.5:1 on the card in the %s theme", (_name, theme) => {
    expect(ratio(theme[colourOf(filterFieldClass)], theme.surface)).toBeGreaterThanOrEqual(4.5);
    expect(ratio(theme["ink-300"], theme.surface)).toBeGreaterThanOrEqual(4.5);
  });

  it.each(themes)("keeps faint and secondary grey text at 4.5:1 where it is used in the %s theme", (_name, theme) => {
    // Faint text (section labels, timestamps) sits on the page and on cards;
    // secondary text also labels chips and filters on the raised fill.
    const placements = [["ink-400", "surface-sunken"], ["ink-400", "surface"], ["ink-300", "surface-sunken"], ["ink-300", "surface"], ["ink-300", "surface-raised"]] as const;
    for (const [text, surface] of placements) {
      const value = ratio(theme[text], theme[surface]);
      expect({ text, surface, clears: value >= 4.5 }).toEqual({ text, surface, clears: true });
    }
  });

  it.each(themes)("keeps status chip words at 4.5:1 on their tint on the top bar and on cards in the %s theme", (_name, theme) => {
    // Every chip shows on the top bar (the page fill); the agent mode chips
    // also show on the settings card.
    const placements = [
      ...Object.entries(statusChipTone).map(([tone, classes]) => [tone, classes, "surface-sunken"] as const),
      ...Object.entries(agentModeTone).map(([mode, classes]) => [mode, classes, "surface"] as const),
    ];
    for (const [tone, classes, surface] of placements) {
      const fill = /\bbg-(sev-[a-z]+)\/15\b/.exec(classes)?.[1];
      expect(fill, classes).toBeTruthy();
      {
        const value = ratio(theme[colourOf(classes)], tint(theme[fill!], theme[surface], 0.15));
        expect({ tone, surface, clears: value >= 4.5 }).toEqual({ tone, surface, clears: true });
      }
    }
  });

  it.each(themes)("renders the top bar agent chip and the mode badge words at 4.5:1 on their tint in the %s theme", (_name, theme) => {
    const fillOf = (classes: string) => /\bbg-(sev-[a-z]+)\/15\b/.exec(classes)?.[1];
    const chips = [
      { name: "detect", mode: "detect", failures: 0, error: false },
      { name: "shadow", mode: "shadow", failures: 0, error: false },
      { name: "training", mode: "training", failures: 0, error: false },
      { name: "reconnecting", mode: "detect", failures: 1, error: true },
      { name: "unreachable", mode: "detect", failures: 3, error: true },
    ] as const;
    for (const chip of chips) {
      const { container, unmount } = render(<MemoryRouter><AgentChip configLoading={false} agentEnabled mode={chip.mode} livenessLoading={false} livenessError={chip.error} failures={chip.failures} /></MemoryRouter>);
      const classes = container.querySelector("a")!.className;
      unmount();
      const value = ratio(theme[colourOf(classes)], tint(theme[fillOf(classes)!], theme["surface-sunken"], 0.15));
      expect({ chip: chip.name, clears: value >= 4.5 }).toEqual({ chip: chip.name, clears: true });
    }
    for (const mode of ["detect", "shadow", "training"] as const) {
      const { container, unmount } = render(<ModeBadge mode={mode} />);
      const classes = container.querySelector("span")!.className;
      unmount();
      const value = ratio(theme[colourOf(classes)], tint(theme[fillOf(classes)!], theme.surface, 0.15));
      expect({ mode, clears: value >= 4.5 }).toEqual({ mode, clears: true });
    }
  });

  it.each(themes)("renders every severity chip word at 4.5:1 on its tint on cards and on the page in the %s theme", (_name, theme) => {
    for (const severity of ["critical", "high", "warn", "info", "ok"]) {
      const { container, unmount } = render(<SeverityBadge severity={severity} />);
      const classes = container.querySelector("span")!.className;
      unmount();
      const fill = /\bbg-(sev-[a-z]+)\/15\b/.exec(classes)?.[1];
      expect(fill, classes).toBeTruthy();
      for (const surface of ["surface", "surface-sunken"] as const) {
        const value = ratio(theme[colourOf(classes)], tint(theme[fill!], theme[surface], 0.15));
        expect({ severity, surface, clears: value >= 4.5 }).toEqual({ severity, surface, clears: true });
      }
    }
  });

  it.each(themes)("keeps the Now decision tiles' small words at 4.5:1 on their raised wash and on hover in the %s theme", (_name, theme) => {
    // Decision tiles lay surface-raised at 40% over the card; hover is raised.
    for (const [state, fill] of [["rest", tint(theme["surface-raised"], theme.surface, 0.4)], ["hover", theme["surface-raised"]]] as const) {
      expect({ state, clears: ratio(theme["ink-300"], fill) >= 4.5 }).toEqual({ state, clears: true });
    }
  });

  it.each(themes)("keeps the Timeline break pill and red log markers at 4.5:1 in the %s theme", (_name, theme) => {
    const start = timelineCss.indexOf(".resource-timeline-break-pill {");
    const rule = timelineCss.slice(start, timelineCss.indexOf("}", start));
    const text = /[^-]color: rgb\(var\(--([a-z-]+)\)\)/.exec(rule)?.[1];
    const fill = /background: rgb\(var\(--([a-z-]+)\) \/ (\.\d+)\)/.exec(rule);
    expect(text && fill, rule).toBeTruthy();
    for (const surface of ["surface", "surface-sunken"] as const) {
      const pill = ratio(theme[text!], tint(theme[fill![1]], theme[surface], Number(fill![2])));
      expect({ surface, pill: pill >= 4.5 }).toEqual({ surface, pill: true });
      expect({ surface, marker: ratio(theme["sev-critical"], theme[surface]) >= 4.5 }).toEqual({ surface, marker: true });
    }
  });

  it.each(themes)("keeps the fleet count chips at 4.5:1 on the page in the %s theme", (_name, theme) => {
    const cluster = (id: string, health: KubernetesClusterSummary["health"], state: string): KubernetesClusterSummary => ({
      id, health, provider: "generic", nodes: 2, ready_nodes: 2, pods: 4, running_pods: 4, warnings: 0,
      sync: { state, age_s: 0, partial: false }, observed_at: "2026-10-09T12:00:00Z",
    });
    const report = (state: string): KubernetesSyncHealthReport => ({
      state, partial: false, age_s: 0, kinds: { Pod: { state: "ready", observed_at: "2026-10-09T12:00:00Z", records: 4, partial: false } },
      total_kinds: 1, ready_kinds: 1, failing_kinds: 0, pending_kinds: 0, truncated: false,
    });
    const { container } = render(<QueryClientProvider client={new QueryClient()}><MemoryRouter><KubernetesFleet clusters={[cluster("one", "healthy", "ready")]} reports={{ one: report("ready") }} retry={() => undefined} retrying={false} /></MemoryRouter></QueryClientProvider>);
    const chips = [...container.querySelectorAll<HTMLElement>("[data-bucket]")];
    expect(chips.map((chip) => chip.dataset.bucket)).toEqual(expect.arrayContaining(["failed", "degraded", "ready"]));
    for (const chip of chips) {
      const value = ratio(theme[colourOf(chip.className)], theme["surface-sunken"]);
      expect({ bucket: chip.dataset.bucket, clears: value >= 4.5 }).toEqual({ bucket: chip.dataset.bucket, clears: true });
    }
  });
});

// ink-500 and darker are for borders and fills: as text they stay under 2.5:1.
describe("text in a border colour", () => {
  const src = join(dirname(fileURLToPath(import.meta.url)), "..");
  // An icon on its own light tile, a separator, a chart legend square, chevrons their stylesheet colours, and a disabled button.
  const allowed = ["components/ChannelIcon.tsx", "components/settings/ReadOnlyValues.tsx", "pages/kubernetes-resource-detail/Events.tsx", "pages/KubernetesPage.tsx", "pages/ChatPage.tsx"];

  it("is used by no other component", () => {
    const found = readdirSync(src, { recursive: true, encoding: "utf8" })
      .map((file) => file.replaceAll("\\", "/"))
      .filter((file) => file.endsWith(".tsx") && !file.includes(".test.") && /\btext-ink-(?:[5-9]00|950)\b/.test(readFileSync(join(src, file), "utf8")));
    expect(found.filter((file) => !allowed.includes(file))).toEqual([]);
  });
});
