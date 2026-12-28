import { useQuery } from "@tanstack/react-query";
import { kubernetesLearningStatusPollMs } from "./kubernetesLearning";
import { useKubernetesCluster } from "./useKubernetesCluster";

/**
 * The learning status for this cluster, read again about every 30 s while
 * the Agent tab is on screen. TanStack pauses the interval while the browser
 * tab is hidden; every reader shares the one query.
 */
export function useLearningStatus(enabled = true) {
  const { client, key } = useKubernetesCluster();
  return useQuery({ queryKey: key("kubernetes-learning-status"), queryFn: ({ signal }) => client.kubernetesLearningStatus(signal), refetchInterval: kubernetesLearningStatusPollMs, retry: false, enabled });
}
