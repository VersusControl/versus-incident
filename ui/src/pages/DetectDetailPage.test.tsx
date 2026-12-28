// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { api } from "@/lib/api";
import { DetectDetailPage } from "./DetectDetailPage";

vi.mock("@/components/TopBar", () => ({ TopBar: () => null }));

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it.each([[0, null], [undefined, null], [0.004, "<1%"], [0.82, "82%"]])("shows the confidence %s only when there is one", async (Confidence, shown) => {
  vi.spyOn(api, "getDetect").mockResolvedValue({
    id: "d-1", timestamp: "2026-12-24T09:12:00Z", outcome: "emitted_basic", verdict: "spike", source: "loki", service: "checkout",
    frequency: 40, baseline: 2, pattern_id: "p-1", template: "timeout <*>", finding: { Title: "Errors rose", Severity: "high", Confidence },
  } as never);
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={["/agent/detect/d-1"]}><Routes><Route path="/agent/detect/:id" element={<DetectDetailPage />} /></Routes></MemoryRouter></QueryClientProvider>);
  await screen.findByText("Usual rate");
  expect(screen.getByText("40 times")).toBeTruthy();
  expect(screen.getByText("Alert sent, AI off or not set up")).toBeTruthy();
  expect(screen.getByText("Versus wrote this alert without AI, because AI is off or not set up.")).toBeTruthy();
  expect(screen.queryByText("Confidence") !== null).toBe(shown !== null);
  if (shown) expect(screen.getByText(shown)).toBeTruthy();
});
