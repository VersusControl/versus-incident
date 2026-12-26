// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, getSsoSession, type SSOSession } from "@/lib/api";
import { useEffectiveRole } from "./useEffectiveRole";
import { permissionAllows, usePermission } from "./usePermission";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, getSsoSession: vi.fn(), api: { ...actual.api, getSSODeployment: vi.fn() } };
});

afterEach(cleanup);

describe("permissionAllows", () => {
  it("refuses only a list that lacks the permission", () => {
    expect(permissionAllows(["incidents:view"], "incidents:act")).toBe(false);
    expect(permissionAllows([], "incidents:act")).toBe(false);
    expect(permissionAllows(["incidents:act"], "incidents:act")).toBe(true);
    expect(permissionAllows(["incidents:act"], "runtime:manage")).toBe(false);
  });

  it("allows when there is no list", () => {
    expect(permissionAllows(undefined, "runtime:manage")).toBe(true);
    expect(permissionAllows(null, "runtime:manage")).toBe(true);
  });
});

describe("usePermission after a failed refresh", () => {
  async function refreshWith(error: Error) {
    vi.mocked(api.getSSODeployment).mockResolvedValue({ org: "acme" } as Awaited<ReturnType<typeof api.getSSODeployment>>);
    vi.mocked(getSsoSession).mockResolvedValue({ permissions: ["incidents:view"] } as SSOSession);
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0 } } });
    const { result } = renderHook(() => ({ allowed: usePermission("incidents:act"), failed: useEffectiveRole().session.isError }), {
      wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
    });
    await waitFor(() => expect(result.current.allowed).toBe(false));
    vi.mocked(getSsoSession).mockRejectedValue(error);
    await act(async () => { await client.refetchQueries({ queryKey: ["sso-session-role", "acme"] }); });
    await waitFor(() => expect(result.current.failed).toBe(true));
    return result.current.allowed;
  }

  it("keeps refusing when the server can't be reached", async () => {
    expect(await refreshWith(new TypeError("network down"))).toBe(false);
    expect(await refreshWith(new ApiError(503, "unavailable"))).toBe(false);
  });

  it("drops the old list once that session has ended", async () => {
    expect(await refreshWith(new ApiError(401, "no session"))).toBe(true);
  });
});
