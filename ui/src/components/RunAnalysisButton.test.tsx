// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { AnalysisCard } from "@/components/AnalysisCard";
import { RunAnalysisButton } from "@/components/RunAnalysisButton";
import { api, type AnalysisRecord } from "@/lib/api";

const role = vi.hoisted(() => ({ enterprise: false, isAdmin: false }));
vi.mock("@/lib/useEffectiveRole", () => ({ useEffectiveRole: () => ({ ...role, loading: false, session: {} }) }));

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it.each([
  [{ enterprise: false, isAdmin: false }, "AI is off. Set it in config.yaml."],
  [{ enterprise: true, isAdmin: false }, "AI is off, or it has no usable API key. Ask an admin to check Admin > AI provider."],
])("says how to turn on AI next to the button it holds back (%o)", async (who, text) => {
  Object.assign(role, who);
  vi.spyOn(api, "getAgentConfig").mockResolvedValue({ enable: true, ai: { enable: false, how_to_turn_on: "AI is off. Set it in config.yaml." } } as never);
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><ToastProvider><MemoryRouter><RunAnalysisButton incidentID="i-1" /></MemoryRouter></ToastProvider></QueryClientProvider>);
  fireEvent.click(await screen.findByRole("button", { name: "How to turn on AI" }));
  expect(screen.getByText(text)).toBeTruthy();
  expect((screen.getByRole("button", { name: "Run AI analysis: AI is off or has no key" }) as HTMLButtonElement).disabled).toBe(true);
});

it("names a tool call as the Evidence list does, and marks its data as technical", () => {
  const rec = { id: "a", incident_id: "i", status: "ok", created_at: "2026-12-24T09:00:00Z", tool_calls: [{ name: "get_related_logs", args: { limit: 20 }, output: { lines: 3 } }], finding: { Category: "third_party", title: "Errors rose", evidence: [{ source: "get_related_logs", summary: "3 lines" }, { source: "snapshot", summary: "Opened at 09:00" }] } };
  render(<MemoryRouter><AnalysisCard rec={rec as unknown as AnalysisRecord} title="Analysis" /></MemoryRouter>);
  expect(screen.getAllByText("Get related logs")).toHaveLength(2);
  expect(screen.getByText("This incident")).toBeTruthy();
  expect(screen.getByText("Third party")).toBeTruthy();
  expect(screen.getByText("Technical details")).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/get_related_logs|snapshot|third_party|[\u00b7\u2022]/);
});
