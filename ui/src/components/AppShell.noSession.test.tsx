// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { ApiError } from "@/lib/api";
import { useAccess } from "@/lib/access";
import { AppShell } from "./AppShell";

// A community binary (OSS) with a gateway-secret operator: the deployment
// probe answers 404 and there is no SSO session. The shell must render the
// page at once and keep it: a page whose parts read the access state too
// must never send the shell back to "loading".

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: { ...actual.api, getSSODeployment: vi.fn(() => Promise.reject(new ApiError(404, "HTTP 404", null))) },
    getSsoSession: vi.fn(() => Promise.reject(new ApiError(401, "HTTP 401", null))),
  };
});
vi.mock("./Sidebar", () => ({ Sidebar: () => <nav />, SidebarContent: () => <nav /> }));
vi.mock("@/lib/auth", () => ({ ReauthModal: () => null }));

afterEach(() => cleanup());

describe("AppShell with no SSO session", () => {
  it("renders the page once and keeps it, even when the page reads the access state itself", async () => {
    const mounts = vi.fn();
    function Part() {
      // A part of the page that asks for the role, as the top bar does.
      const access = useAccess();
      return <span data-ready={access.ready}>part</span>;
    }
    function Page() {
      mounts();
      return (
        <main>
          <h1>Now</h1>
          <Part />
        </main>
      );
    }
    const client = new QueryClient({ defaultOptions: { queries: { retry: 1 } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={["/now"]}>
          <Routes>
            <Route element={<AppShell />}>
              <Route path="/now" element={<Page />} />
            </Route>
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );
    expect(await screen.findByRole("heading", { name: "Now" })).toBeTruthy();
    // Give any refetch the page's own observers start a chance to flip the shell back.
    for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 20)); // testlint:allow lets queued query updates land; the check is on mounts, not time
    await waitFor(() => expect(document.querySelector("[data-shell-pending]")).toBeNull());
    expect(screen.getByRole("heading", { name: "Now" })).toBeTruthy();
    expect(mounts).toHaveBeenCalledTimes(1);
  });
});
