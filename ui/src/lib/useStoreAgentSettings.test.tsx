// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it } from "vitest";
import type { KubernetesAgentSettings } from "./api";
import { kubernetesKey } from "./useKubernetesCluster";
import { useStoreAgentSettings } from "./useStoreAgentSettings";

afterEach(cleanup);

const settings = (logs: boolean) => ({ learning: { logs }, break_logs: { linked_source: "", fields: {} } }) as unknown as KubernetesAgentSettings;

describe("storing the answer to an agent settings save", () => {
  it("is not overwritten by a read that began before the save", async () => {
    const cache = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const queryKey = kubernetesKey(undefined, "kubernetes-agent-settings");
    let answer: (value: KubernetesAgentSettings) => void = () => undefined;
    const read = cache.fetchQuery({ queryKey, queryFn: () => new Promise<KubernetesAgentSettings>((resolve) => { answer = resolve; }) }).catch(() => undefined);
    const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={cache}>{children}</QueryClientProvider>;
    const { result } = renderHook(() => useStoreAgentSettings(), { wrapper });
    await act(() => result.current(settings(true)));
    answer(settings(false));
    await read;
    expect(cache.getQueryData(queryKey)).toEqual(settings(true));
  });
});
