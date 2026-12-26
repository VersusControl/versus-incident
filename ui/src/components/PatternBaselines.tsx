import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api, type SeasonalBucket } from "@/lib/api";
import { rateLabel, usualRateOf, usualRates, type UsualRateId } from "@/lib/usualRates";
import { usePermission } from "@/lib/usePermission";

// PatternBaselines shows the three rates the agent learns for a log pattern and
// marks the one it compares a surge with. Every rate is optional, so the same
// block renders from a full pattern and from the leaner service detail; a
// missing one reads "—" rather than a made-up zero.
export function PatternBaselines({
  frequency,
  variance,
  avg,
  seasonal,
  ownMode,
}: {
  frequency?: number;
  variance?: number;
  avg?: number;
  seasonal?: SeasonalBucket[];
  /** The pattern's own choice of rate. It wins over the one in Settings. */
  ownMode?: string;
}) {
  const canChange = usePermission("runtime:manage");
  const settings = useQuery({
    queryKey: ["spike-settings"],
    queryFn: api.getSpikeSettings,
    staleTime: 30_000,
    enabled: !ownMode,
  });
  const mode = ownMode || settings.data?.baseline_mode;
  const used = mode ? usualRateOf(mode) : undefined;
  const spread = variance !== undefined && variance >= 0 ? Math.sqrt(variance) : 0;
  const missing = <span className="text-ink-400">—</span>;

  const values: Record<UsualRateId, React.ReactNode> = {
    default: frequency === undefined ? missing : (
      <>
        {rateLabel(frequency)}
        {spread >= 0.05 && <span className="text-ink-300">, usually ± {spread.toFixed(1)}/s</span>}
      </>
    ),
    average: avg === undefined ? missing : rateLabel(avg),
    time_of_day: <SeasonalGrid seasonal={seasonal} />,
  };

  return (
    <div className="space-y-3">
      {used && (
        <p className="max-w-2xl text-2xs text-ink-300">
          To find a surge, the agent compares the current rate with the one marked In use.{" "}
          {!ownMode && canChange && (
            <Link to="/settings?section=spike" className="text-link hover:underline">
              Change it in Settings
            </Link>
          )}
        </p>
      )}
      <dl className="grid grid-cols-1 gap-3">
        {usualRates.map((rate) => (
          <div key={rate.id} className="min-w-0" data-rate={rate.id}>
            <dt className="flex items-center gap-2 text-2xs uppercase tracking-wider text-ink-300">
              {rate.label}
              {used === rate.id && <span className="pill pill-accent normal-case tracking-normal">In use</span>}
            </dt>
            <dd className="mt-0.5 text-2xs text-ink-400">{rate.meaning}</dd>
            <dd className="mt-1 min-w-0 font-mono text-xs tabular-nums text-ink-100 [overflow-wrap:anywhere]">
              {values[rate.id]}
            </dd>
          </div>
        ))}
      </dl>
    </div>
  );
}

// SeasonalGrid renders one cell per hour of the day. An hour the agent has no
// data for reads "—"; the others hold their rate, with the detail on hover.
function SeasonalGrid({ seasonal }: { seasonal?: SeasonalBucket[] }) {
  const hours = Array.from({ length: 24 }, (_, h) => {
    const b = seasonal?.[h];
    const warmed = !!b && b.count > 0;
    const hourLabel = `${h.toString().padStart(2, "0")}h`;
    const std = b && b.variance >= 0 ? Math.sqrt(b.variance) : 0;
    const spread = std >= 0.05 ? `, usually ± ${std.toFixed(1)}/s` : "";
    const title = warmed
      ? `${rateLabel(b.mean)}${spread}, from ${b.count.toLocaleString("en-US")} ${b.count === 1 ? "check" : "checks"}`
      : "No data for this hour";
    const value = !warmed ? "—" : b.mean > 0 && b.mean < 0.05 ? "<0.1" : b.mean.toFixed(1);
    return { h, hourLabel, value, title };
  });

  return (
    <ul
      aria-label="Learned rate per second by hour of day"
      className="grid grid-cols-4 gap-1 sm:grid-cols-6"
    >
      {hours.map((cell) => (
        <li
          key={cell.h}
          title={cell.title}
          className="rounded-control border border-ink-600 bg-surface-sunken px-1.5 py-1 text-center"
        >
          <div className="text-2xs tabular-nums text-ink-400">
            {cell.hourLabel}
          </div>
          <div className="font-mono text-2xs tabular-nums text-ink-100">
            {cell.value}
          </div>
        </li>
      ))}
    </ul>
  );
}
