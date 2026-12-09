import { useQuery } from "@tanstack/react-query";
import { Bot, Database, EyeOff, GitFork, Layers, Regex, Sparkles } from "lucide-react";
import { RetryableError } from "@/components/RetryableError";
import { CardPad, SettingsCard, SettingsSkeleton } from "@/components/settings/SettingsCard";
import {
  EmptyValue,
  EnablePill,
  SecretValue,
  ValueList,
  ValueRow,
} from "@/components/settings/ReadOnlyValues";
import { ServicePatternsCard } from "@/components/settings/ServicePatternsCard";
import { useSectionMeta } from "@/components/settings/sectionMeta";
import { api } from "@/lib/api";
import { monoValue, onOff, yesNo } from "@/lib/settingsValues";

export type AgentConfigPart = "runtime" | "sources" | "ai" | "patterns";

const PART_LABELS: Record<AgentConfigPart, string> = {
  runtime: "Loading runtime",
  sources: "Loading data sources",
  ai: "Loading AI",
  patterns: "Loading pattern learning",
};

// Read-only view of the AI agent configuration, one part per Settings section.
// Secrets (AI API key, source credentials) render only as configured / not set.
export function AgentConfigSection({ part }: { part: AgentConfigPart }) {
  const cfg = useQuery({
    queryKey: ["config-agent"],
    queryFn: api.getAgentConfig,
  });
  const sources = cfg.data?.sources.length;
  useSectionMeta(part === "sources" && sources ? `${sources} configured` : null);

  if (cfg.isError) {
    return (
      <RetryableError
        error={cfg.error}
        onRetry={() => cfg.refetch()}
        retrying={cfg.isRefetching}
        context="Couldn't load agent configuration"
      />
    );
  }

  if (cfg.isLoading || !cfg.data) {
    return <SettingsSkeleton label={PART_LABELS[part]} rows={4} />;
  }
  const data = cfg.data;

  if (part === "runtime") {
    return (
      <>
        <SettingsCard
          icon={<Bot size={15} />}
          title="Agent"
          description="How the agent reads its sources"
          meta={<EnablePill enabled={data.enable} />}
        >
          <ValueList>
            <ValueRow k="Mode">{data.mode || <EmptyValue />}</ValueRow>
            <ValueRow k="Poll interval">{data.poll_interval || <EmptyValue />}</ValueRow>
            <ValueRow k="Lookback">{data.lookback || <EmptyValue />}</ValueRow>
            <ValueRow k="Batch max">{String(data.batch_max)}</ValueRow>
            <ValueRow k="Signal max bytes">{String(data.signal_max_bytes)}</ValueRow>
            <ValueRow k="New service grace">{data.new_service_grace || "0 (disabled)"}</ValueRow>
            <ValueRow k="Sources file" mono={!!data.sources_path}>{data.sources_path || "(inline)"}</ValueRow>
          </ValueList>
        </SettingsCard>
        <SettingsCard
          icon={<EyeOff size={15} />}
          title="Redaction"
          description="Masks matching text in log lines"
          meta={<EnablePill enabled={data.redaction.enable} />}
        >
          <ValueList>
            <ValueRow k="Redact IPs">{onOff(data.redaction.redact_ips)}</ValueRow>
            <ValueRow k="Extra patterns">{String(data.redaction.extra_pattern_count)}</ValueRow>
          </ValueList>
        </SettingsCard>
      </>
    );
  }

  if (part === "sources") {
    if (data.sources.length === 0) {
      return (
        <div className="card">
          <p className="py-8 text-center text-xs text-ink-400">No data sources</p>
        </div>
      );
    }
    return (
      <>
        {data.sources.map((s) => (
          <SettingsCard
            key={s.name}
            icon={<Database size={15} />}
            title={
              <span className="flex flex-wrap items-center gap-2">
                <span className="font-mono">{s.name}</span>
                <span className="pill font-normal">{s.type}</span>
              </span>
            }
            meta={<EnablePill enabled={s.enable} />}
          >
            <DetailRows details={s.details} />
          </SettingsCard>
        ))}
      </>
    );
  }

  if (part === "ai") {
    return (
      <SettingsCard
        icon={<Sparkles size={15} />}
        title="Model"
        description="Provider model and call limits"
        meta={<EnablePill enabled={data.ai.enable} />}
      >
        <ValueList>
          <ValueRow k="Model" mono={!!data.ai.model}>{data.ai.model || <EmptyValue />}</ValueRow>
          <ValueRow k="API key">
            <SecretValue configured={data.ai.api_key === "set"} />
          </ValueRow>
          <ValueRow k="Temperature">{String(data.ai.temperature)}</ValueRow>
          <ValueRow k="Max tokens">{String(data.ai.max_tokens)}</ValueRow>
          <ValueRow k="Max calls/hour">{String(data.ai.max_calls_per_hour)}</ValueRow>
          <ValueRow k="Cache TTL">{data.ai.cache_ttl || <EmptyValue />}</ValueRow>
        </ValueList>
      </SettingsCard>
    );
  }

  const rules = data.regex.rules;
  return (
    <>
      <SettingsCard
        icon={<Layers size={15} />}
        title="Catalog"
        description="When a learned pattern counts as known or spiking"
      >
        <ValueList>
          <ValueRow k="Persist interval">{data.catalog.persist_interval || <EmptyValue />}</ValueRow>
          <ValueRow k="Auto promote after">{String(data.catalog.auto_promote_after)}</ValueRow>
          <ValueRow k="Spike multiplier">{String(data.catalog.spike_multiplier)}</ValueRow>
          <ValueRow k="Spike min frequency">{String(data.catalog.spike_min_frequency)}</ValueRow>
          <ValueRow k="Spike min baseline">{String(data.catalog.spike_min_baseline_count)}</ValueRow>
        </ValueList>
      </SettingsCard>

      <SettingsCard
        icon={<GitFork size={15} />}
        title="Miner"
        description="How log lines are grouped into patterns"
      >
        <ValueList>
          <ValueRow k="Similarity threshold">{String(data.miner.similarity_threshold)}</ValueRow>
          <ValueRow k="Tree depth">{String(data.miner.tree_depth)}</ValueRow>
          <ValueRow k="Max children">{String(data.miner.max_children)}</ValueRow>
        </ValueList>
      </SettingsCard>

      <SettingsCard
        icon={<Regex size={15} />}
        title="Regex pre-filter"
        description="Which log lines the agent learns from"
        meta={
          <span className="text-2xs tabular-nums text-ink-300">
            {rules.length} {rules.length === 1 ? "rule" : "rules"}
          </span>
        }
      >
        <ValueList>
          <ValueRow k="Default pattern" mono={!!data.regex.default_pattern}>
            {data.regex.default_pattern || "(none — strict mode)"}
          </ValueRow>
        </ValueList>
        {rules.length > 0 && (
          <table className="ddt">
            <thead>
              <tr>
                <th className="!px-4">Name</th>
                <th>Pattern</th>
              </tr>
            </thead>
            <tbody>
              {rules.map((r) => (
                <tr key={r.name}>
                  <td className="!px-4 font-mono text-xs">{r.name}</td>
                  <td className="font-mono text-xs text-ink-300">{r.pattern}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </SettingsCard>

      <ServicePatternsCard patterns={data.service_patterns} />
    </>
  );
}

function DetailRows({ details }: { details?: Record<string, unknown> }) {
  const entries = Object.entries(details ?? {}).filter(
    ([, v]) => v !== "" && v !== 0 && v != null && v !== false,
  );
  if (entries.length === 0) {
    return <CardPad className="text-2xs text-ink-400">No details</CardPad>;
  }
  return (
    <ValueList>
      {entries.map(([k, v]) => {
        const text = formatDetailValue(v);
        return (
          <ValueRow key={k} k={prettyKey(k)} mono={monoValue(text)}>
            {text}
          </ValueRow>
        );
      })}
    </ValueList>
  );
}

function prettyKey(k: string): string {
  const words = k.replace(/_/g, " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
}

function formatDetailValue(v: unknown): string {
  const flag = yesNo(v);
  if (flag !== null) return onOff(flag);
  if (Array.isArray(v)) return v.map(String).join(", ");
  if (typeof v === "object" && v !== null) return JSON.stringify(v);
  return String(v);
}
