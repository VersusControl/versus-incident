export type UsualRateId = "default" | "average" | "time_of_day";

/**
 * The rates the agent learns for a log pattern, in the order they are shown.
 * Settings > Spikes picks the one a surge is compared with.
 */
export const usualRates: readonly { id: UsualRateId; label: string; meaning: string }[] = [
  { id: "default", label: "Usual rate", meaning: "The rate lately. The newest checks count most." },
  { id: "average", label: "All-time average", meaning: "The average since the agent first saw this pattern. Every check counts the same." },
  { id: "time_of_day", label: "Time of day", meaning: "The usual rate for each hour, in UTC. An hour with fewer than 5 checks uses the usual rate above." },
];

/** The rate a server setting stands for. The server treats any other value as the usual rate. */
export function usualRateOf(mode: string | undefined): UsualRateId {
  return usualRates.find((rate) => rate.id === mode)?.id ?? "default";
}

/** A learned rate. One too small for the one decimal shown never reads as zero. */
export function rateLabel(rate: number): string {
  return rate > 0 && rate < 0.05 ? "<0.1/s" : `≈ ${rate.toFixed(1)}/s`;
}
