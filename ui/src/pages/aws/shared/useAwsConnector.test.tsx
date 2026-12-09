// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api, ApiError } from "@/lib/api";
import { coverageView } from "./estateFixtures";
import { useAwsConnector } from "./useAwsConnector";

// The connector check every AWS page without its own "enabled" flag uses:
// the last coverage answer decides, and a failed read hands over to the
// page's own read.

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsCoverage: vi.fn() } };
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function setup() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>;
  return { client, ...renderHook(() => useAwsConnector(), { wrapper }) };
}

describe("useAwsConnector", () => {
  it("keeps a cached connector-off answer when a later read fails", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ enabled: false }));
    const { client, result, rerender } = setup();
    await waitFor(() => expect(result.current).toBe("off"));
    vi.mocked(api.awsCoverage).mockRejectedValue(new ApiError(500, "coverage"));
    await act(async () => {
      await client.refetchQueries({ queryKey: ["aws-coverage"] });
    });
    expect(client.getQueryState(["aws-coverage", "", ""])?.status).toBe("error");
    // Render again so the hook reads the failed state, not a stale result.
    rerender();
    expect(result.current).toBe("off");
  });

  it("hands over to the page's own read when there is no answer", async () => {
    vi.mocked(api.awsCoverage).mockRejectedValue(new ApiError(403, "forbidden"));
    const { result } = setup();
    await waitFor(() => expect(result.current).toBe("on"));
    expect(api.awsCoverage).toHaveBeenCalledTimes(1);
  });

  it("does not ask again on window focus after a refusal", async () => {
    vi.mocked(api.awsCoverage).mockRejectedValue(new ApiError(403, "forbidden"));
    const { client, result } = setup();
    await waitFor(() => expect(result.current).toBe("on"));
    const query = client.getQueryCache().find({ queryKey: ["aws-coverage", "", ""] });
    expect(query?.observers.length).toBeGreaterThan(0);
    expect(query?.observers.some((o) => o.shouldFetchOnWindowFocus())).toBe(false);
    expect(api.awsCoverage).toHaveBeenCalledTimes(1);
  });

  it("asks again on window focus after a failure that is not a refusal", async () => {
    vi.mocked(api.awsCoverage).mockRejectedValue(new ApiError(500, "coverage"));
    const { result } = setup();
    await waitFor(() => expect(result.current).toBe("on"));
    act(() => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
    });
    focusManager.setFocused(undefined);
    await waitFor(() => expect(api.awsCoverage).toHaveBeenCalledTimes(2));
  });
});
