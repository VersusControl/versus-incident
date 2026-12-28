import { useQueryClient } from "@tanstack/react-query";
import type { KubernetesAgentSettings } from "./api";
import { useKubernetesCluster } from "./useKubernetesCluster";

/**
 * Puts the server's answer to an agent settings save into the cache whole.
 * The answer holds both sections, so a section another admin changed
 * meanwhile is the one the next save starts from. An answer without both
 * sections is not cached; the settings are read again instead.
 */
export function useStoreAgentSettings(): (result: Partial<KubernetesAgentSettings>) => Promise<void> {
  const { key } = useKubernetesCluster();
  const queryClient = useQueryClient();
  return async (result) => {
    const filter = { queryKey: key("kubernetes-agent-settings"), exact: true };
    // A read that began before the save would put the older settings back.
    await queryClient.cancelQueries(filter);
    if (result?.learning && result.break_logs) queryClient.setQueryData(filter.queryKey, result);
    else await queryClient.invalidateQueries(filter);
  };
}
