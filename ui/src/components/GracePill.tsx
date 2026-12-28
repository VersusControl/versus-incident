import { Pill } from "@/components/Pill";

/** Whether a new service is still in its quiet time, with what that means on hover. */
export function GracePill({ inGrace }: { inGrace: boolean }) {
  return inGrace
    ? <Pill tone="warn" title="The agent is learning this service and sends no alerts about it.">In grace</Pill>
    : <Pill tone="good" title="This service can raise alerts when the agent is in Detect mode.">Tracked</Pill>;
}
