// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { ServicePatternsCard } from "./ServicePatternsCard";
import { MAX_TEST_LINE } from "@/lib/serviceMatcher";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const PATTERNS = [
  String.raw`(?i)\bservice[._-]?name["\s:=]+"?([A-Za-z0-9._-]+)`,
  String.raw`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
  String.raw`(?i)"(?:service|svc|app|component)"\s*:\s*"([A-Za-z0-9._-]+)"`,
  String.raw`\[[^\]]+\]\s+\[([A-Za-z0-9._-]+)\]`,
  String.raw`([A-Za-z0-9._-]+)\[\d+\]:`,
  String.raw`\[([A-Za-z0-9._-]+)\]`,
];
const LINE = `2026-12-08T09:14:03Z node-7 checkout[4127]: level=error svc=checkout msg="payment timeout"`;

const rows = () => screen.getAllByTestId("service-pattern-row");
const input = () => screen.getByLabelText("Try a log line") as HTMLInputElement;
const press = () => fireEvent.click(screen.getByRole("button", { name: "Test patterns" }));

describe("ServicePatternsCard", () => {
  it("shows one numbered row per pattern and no help text", () => {
    render(<ServicePatternsCard patterns={PATTERNS} />);
    expect(rows()).toHaveLength(6);
    expect(rows()[1].textContent).toContain("2");
    expect(rows()[1].textContent).toContain(PATTERNS[1]);
    expect(screen.getByText("6 patterns")).toBeTruthy();
    // Before a test the rows carry no outcome.
    expect(screen.queryByText("No match")).toBeNull();
  });

  it("names the service and what each pattern found after Test patterns", () => {
    render(<ServicePatternsCard patterns={PATTERNS} />);
    fireEvent.change(input(), { target: { value: LINE } });
    press();
    expect(screen.getByRole("status").textContent).toBe("Service: checkoutfound by pattern 2");
    expect(within(rows()[1]).getByText("Used")).toBeTruthy();
    expect(within(rows()[4]).getByText("also matches")).toBeTruthy();
    expect(within(rows()[5]).getByText("skipped, a number")).toBeTruthy();
    expect(within(rows()[5]).getByText("4127")).toBeTruthy();
    expect(within(rows()[0]).getByText("No match")).toBeTruthy();
  });

  it("says that no service was found when no pattern names a service", () => {
    render(<ServicePatternsCard patterns={PATTERNS} />);
    fireEvent.change(input(), { target: { value: "WARN [1210] nothing here" } });
    press();
    expect(screen.getByText("No service found")).toBeTruthy();
    expect(within(rows()[5]).getByText("skipped, a number")).toBeTruthy();
  });

  it("runs only on the button, never while typing", () => {
    render(<ServicePatternsCard patterns={PATTERNS} />);
    fireEvent.change(input(), { target: { value: "svc=api" } });
    fireEvent.change(input(), { target: { value: "svc=api2" } });
    expect(screen.queryByRole("status")).toBeNull();
    expect(screen.queryByText("Used")).toBeNull();
    press();
    expect(screen.getByText("Service: api2")).toBeTruthy();
    // Editing the line clears the old result until the next press.
    fireEvent.change(input(), { target: { value: "svc=web" } });
    expect(screen.queryByRole("status")).toBeNull();
  });

  it("caps the line at 4 KB and finishes a pathological line", () => {
    render(<ServicePatternsCard patterns={PATTERNS} />);
    expect(input().maxLength).toBe(MAX_TEST_LINE);
    // Bracket-heavy text makes the bracket rules backtrack on every position.
    fireEvent.change(input(), { target: { value: "[".repeat(3000) + "a ]".repeat(2000) } });
    expect(input().value).toHaveLength(MAX_TEST_LINE);
    press();
    expect(screen.getByRole("status").textContent).toContain("No service found");
  });

  it("marks a pattern with no capture group and one the browser cannot run", () => {
    render(<ServicePatternsCard patterns={["service=\\w+", "svc=(\\w*+)", "svc=(\\w+)"]} />);
    expect(within(rows()[0]).getByText("Skipped by the agent: no capture group")).toBeTruthy();
    expect(within(rows()[1]).getByText("Can't test this pattern in the browser")).toBeTruthy();
    fireEvent.change(input(), { target: { value: "service=api svc=web" } });
    press();
    expect(within(rows()[0]).getByText("Skipped by the agent: no capture group")).toBeTruthy();
    // The agent may use pattern 2, which the browser cannot run, so pattern 3
    // is shown as a match but not as the service.
    expect(within(rows()[2]).getByText("also matches")).toBeTruthy();
    expect(screen.getByRole("status").textContent).toBe("Can't test this line in the browser");
    expect(screen.queryByText("Used")).toBeNull();
  });

  it("keeps the pasted line in the page: no request, storage or URL change", () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal("fetch", fetchSpy);
    const xhrOpen = vi.spyOn(XMLHttpRequest.prototype, "open");
    const beacon = vi.fn();
    Object.defineProperty(navigator, "sendBeacon", { value: beacon, configurable: true });
    const stored = () => JSON.stringify([{ ...localStorage }, { ...sessionStorage }, document.cookie]);
    const before = stored();
    const href = window.location.href;
    const pushState = vi.spyOn(window.history, "pushState");
    const replaceState = vi.spyOn(window.history, "replaceState");

    render(<ServicePatternsCard patterns={PATTERNS} />);
    fireEvent.change(input(), { target: { value: "token=s3cr3t svc=checkout" } });
    press();
    expect(screen.getByText("Service: checkout")).toBeTruthy();

    expect(fetchSpy).not.toHaveBeenCalled();
    expect(xhrOpen).not.toHaveBeenCalled();
    expect(beacon).not.toHaveBeenCalled();
    expect(stored()).toBe(before);
    expect(pushState).not.toHaveBeenCalled();
    expect(replaceState).not.toHaveBeenCalled();
    expect(window.location.href).toBe(href);
    vi.unstubAllGlobals();
  });

  it("refuses a line the browser cannot case-fold like the agent", () => {
    render(<ServicePatternsCard patterns={PATTERNS} />);
    fireEvent.change(input(), { target: { value: "svc=\u017Fhop" } });
    press();
    expect(screen.getByRole("status").textContent).toBe("Can't test this line in the browser");
    expect(screen.queryByText("Used")).toBeNull();
    // Only the case-insensitive rows say so; the others still report.
    expect(within(rows()[0]).getByText("Can't test this line in the browser")).toBeTruthy();
    expect(within(rows()[3]).getByText("No match")).toBeTruthy();
    expect(screen.queryByText("Can't test this pattern in the browser")).toBeNull();
  });

  it("says once that no patterns are set", () => {
    render(<ServicePatternsCard patterns={[]} />);
    expect(screen.getByText("0 patterns")).toBeTruthy();
    expect(screen.queryByLabelText("Try a log line")).toBeNull();
  });
});
