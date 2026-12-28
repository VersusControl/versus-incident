import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { useEffectiveRole } from "@/lib/useEffectiveRole";

const offOrNoKey = "AI is off, or it has no usable API key.";

/**
 * Why AI is off and how this reader gets it on again, or undefined until that
 * is known. The server's sentence fits the edition and the state in force, and
 * is for whoever runs the server; everyone else asks an admin.
 */
export function useAIOffHelp(off: boolean): string | undefined {
  const access = useEffectiveRole();
  const config = useQuery({ queryKey: ["agent-config"], queryFn: () => api.getAgentConfig(), retry: false, enabled: off });
  if (!off || access.loading || config.isPending) return undefined;
  if (access.enterprise && !access.isAdmin) return `${offOrNoKey} Ask an admin to check Admin > AI provider.`;
  return config.data?.ai?.how_to_turn_on || `${offOrNoKey} Check the AI settings.`;
}
