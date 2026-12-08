// @vitest-environment jsdom
import "@/components/topology/flowTestEnv";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { ToastCtx } from "@/components/toastContext";
import { ApiError } from "@/lib/api";
import type { KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { KubernetesTopologyPage } from "./KubernetesTopologyPage";

// The page's own rule, apart from how the shared read hook treats a 404: a
// current "gone" answer shows the gone state even while an earlier map is
// still held, and that map is not drawn.

const held = vi.hoisted(() => ({ answer: null as unknown }));
vi.mock("@/lib/useKubernetesCluster", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/useKubernetesCluster")>();
  return { ...actual, useKubernetesQuery: () => held.answer };
});

afterEach(cleanup);

const REF = "Deployment/shop/web";
const map: KubernetesTopologyView = {
  level: "focus",
  namespace: "shop",
  ref: REF,
  cards: [{ id: `res:${REF}`, type: "resource", kind: "Deployment", name: "web", namespace: "shop", ref: REF, health: "ok", broken: 0, hop: 0 }],
  edges: [],
  not_read: [],
};

describe("a focused resource deleted while open", () => {
  it("shows the gone state instead of the map still held", () => {
    const error = new ApiError(404, "gone", { error: "gone", code: "topology_resource_gone", retryable: false });
    held.answer = { data: map, error, isError: true, isPending: false, isFetching: false, isPlaceholderData: false, dataUpdatedAt: 1, refetch: vi.fn() };
    render(
      <QueryClientProvider client={new QueryClient()}>
        <ToastCtx.Provider value={{ push: vi.fn() }}>
          <MemoryRouter initialEntries={[`/agent/kubernetes?view=topology&level=focus&namespace=shop&ref=${encodeURIComponent(REF)}`]}>
            <KubernetesTopologyPage />
          </MemoryRouter>
        </ToastCtx.Provider>
      </QueryClientProvider>,
    );
    expect(screen.getByText("No longer in this cluster")).toBeTruthy();
    expect(document.querySelector("[data-canvas]")).toBeNull();
    expect(document.querySelector("[data-refresh-failed]")).toBeNull();
  });
});
