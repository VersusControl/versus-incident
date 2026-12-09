import { useQuery } from "@tanstack/react-query";
import { BellRing, Cloud, Inbox, Server, SlidersHorizontal, Siren, Ticket, Zap } from "lucide-react";
import { ChannelIcon } from "@/components/ChannelIcon";
import { RetryableError } from "@/components/RetryableError";
import { CardPad, SettingsCard, SettingsSkeleton } from "@/components/settings/SettingsCard";
import {
  ChipList,
  EmptyValue,
  EnablePill,
  SecretValue,
  ValueList,
  ValueRow,
} from "@/components/settings/ReadOnlyValues";
import { api, type ConfigField, type QueueProviderConfig } from "@/lib/api";
import { monoValue, onOff, sentenceLabel, yesNo } from "@/lib/settingsValues";

export type IncidentsConfigPart = "server" | "channels" | "queues" | "oncall";

const PART_LABELS: Record<IncidentsConfigPart, string> = {
  server: "Loading server",
  channels: "Loading alert channels",
  queues: "Loading queue listeners",
  oncall: "Loading on-call",
};

// Read-only view of the live server / alert / queue / on-call configuration,
// one part per Settings section. Secret-bearing fields (tokens, webhook URLs,
// SMTP password, etc.) render only as configured / not set — their values are
// never sent to the browser.
export function IncidentsConfigSection({ part }: { part: IncidentsConfigPart }) {
  const cfg = useQuery({
    queryKey: ["config-incidents"],
    queryFn: api.getIncidentsConfig,
  });

  if (cfg.isError) {
    return (
      <RetryableError
        error={cfg.error}
        onRetry={() => cfg.refetch()}
        retrying={cfg.isRefetching}
        context="Couldn't load incidents configuration"
      />
    );
  }

  if (cfg.isLoading || !cfg.data) {
    return <SettingsSkeleton label={PART_LABELS[part]} rows={part === "server" ? 5 : 3} />;
  }
  const data = cfg.data;

  if (part === "server") {
    return (
      <SettingsCard
        icon={<Server size={15} />}
        title="Server"
        description="Where Versus listens and how it stores incidents"
      >
        <ValueList>
          <ValueRow k="Name" mono>{data.name || <EmptyValue />}</ValueRow>
          <ValueRow k="Listen" mono>{`${data.host}:${data.port}`}</ValueRow>
          <ValueRow k="Public host" mono>{data.public_host || <EmptyValue />}</ValueRow>
          <ValueRow k="Storage type">{data.storage.type || "file"}</ValueRow>
          <ValueRow k="Max incidents">{String(data.storage.file.max_incidents || 0)}</ValueRow>
        </ValueList>
      </SettingsCard>
    );
  }

  if (part === "channels") {
    return (
      <>
        <SettingsCard
          icon={<SlidersHorizontal size={15} />}
          title="Delivery"
          description="Applies to every channel"
        >
          <ValueList>
            <ValueRow k="Debug body">{onOff(data.alert.debug_body)}</ValueRow>
          </ValueList>
        </SettingsCard>
        {data.alert.channels.map((ch) => (
          <SettingsCard
            key={ch.id}
            icon={<ChannelIcon id={ch.id} />}
            title={ch.name}
            meta={<EnablePill enabled={ch.enable} />}
          >
            <FieldList fields={ch.fields.filter((f) => f.label !== "Template")} />
          </SettingsCard>
        ))}
      </>
    );
  }

  if (part === "queues") {
    const enabled = data.queue.providers.filter((p) => p.enable);
    const disabled = data.queue.providers.filter((p) => !p.enable);
    return (
      <>
        <SettingsCard
          icon={<SlidersHorizontal size={15} />}
          title="Delivery"
          description="Applies to every listener"
        >
          <ValueList>
            <ValueRow k="Queue listening">{onOff(data.queue.enable)}</ValueRow>
          </ValueList>
        </SettingsCard>
        {data.queue.providers.length === 0 ? (
          <div className="card">
            <p className="py-8 text-center text-xs text-ink-400">No queue listeners</p>
          </div>
        ) : (
          <>
            {enabled.map((p) => (
              <SettingsCard
                key={p.id}
                icon={<Inbox size={15} />}
                title={p.name}
                meta={<EnablePill enabled />}
              >
                <FieldList fields={p.fields.filter((f) => f.label !== "Status")} />
              </SettingsCard>
            ))}
            {disabled.length > 0 && (
              <SettingsCard
                icon={<Inbox size={15} />}
                title="Not enabled"
                meta={<span className="text-2xs tabular-nums text-ink-300">{disabled.length}</span>}
              >
                <ValueList>
                  {disabled.map((p) => (
                    <ValueRow key={p.id} k={p.name}>
                      {notImplemented(p) ? "Disabled, not implemented yet" : "Disabled"}
                    </ValueRow>
                  ))}
                </ValueList>
              </SettingsCard>
            )}
          </>
        )}
      </>
    );
  }

  const oncall = data.oncall;
  const inUse = (key: string) => letters(oncall.provider) === letters(key);
  const inUsePill = (key: string) =>
    oncall.enable && inUse(key) ? <span className="pill pill-accent">In use</span> : undefined;
  return (
    <>
      <SettingsCard
        icon={<Siren size={15} />}
        title="Escalation"
        description="Escalates unacknowledged incidents to the on-call provider"
        meta={<EnablePill enabled={oncall.enable} />}
      >
        <ValueList>
          <ValueRow k="Provider" mono>{oncall.provider || <EmptyValue />}</ValueRow>
          <ValueRow k="Wait minutes">{String(oncall.wait_minutes)}</ValueRow>
          <ValueRow k="Initialized only">{onOff(oncall.initialized_only)}</ValueRow>
        </ValueList>
      </SettingsCard>

      <SettingsCard icon={<Cloud size={15} />} title="AWS Incident Manager" meta={inUsePill("aws_incident_manager")}>
        <ValueList>
          <ValueRow k="Response plan ARN">
            <SecretValue configured={!!oncall.aws_incident_manager.response_plan_arn} />
          </ValueRow>
          <ValueRow k="Other plan keys">
            <ChipList values={oncall.aws_incident_manager.other_response_plan_keys} />
          </ValueRow>
        </ValueList>
      </SettingsCard>

      <SettingsCard icon={<BellRing size={15} />} title="PagerDuty" meta={inUsePill("pagerduty")}>
        <ValueList>
          <ValueRow k="Routing key">
            <SecretValue configured={!!oncall.pagerduty.routing_key} />
          </ValueRow>
          <ValueRow k="Other routing keys">
            <ChipList values={oncall.pagerduty.other_routing_keys} />
          </ValueRow>
        </ValueList>
      </SettingsCard>

      <SettingsCard icon={<Ticket size={15} />} title="ServiceNow" meta={inUsePill("servicenow")}>
        <ValueList>
          <ValueRow k="Instance URL">
            <SecretValue configured={!!oncall.servicenow.instance_url} />
          </ValueRow>
          <ValueRow k="Username">
            <SecretValue configured={!!oncall.servicenow.username} />
          </ValueRow>
          <ValueRow k="Table" mono>{oncall.servicenow.table || "incident"}</ValueRow>
          <ValueRow k="Other instance keys">
            <ChipList values={oncall.servicenow.other_instance_keys} />
          </ValueRow>
        </ValueList>
      </SettingsCard>

      <SettingsCard icon={<Zap size={15} />} title="incident.io" meta={inUsePill("incident_io")}>
        <ValueList>
          <ValueRow k="API key">
            <SecretValue configured={!!oncall.incident_io.api_key} />
          </ValueRow>
          <ValueRow k="Alert source config ID">
            <SecretValue configured={!!oncall.incident_io.alert_source_config_id} />
          </ValueRow>
          <ValueRow k="Other alert source keys">
            <ChipList values={oncall.incident_io.other_alert_source_config_keys} />
          </ValueRow>
        </ValueList>
      </SettingsCard>
    </>
  );
}

function letters(s: string): string {
  return s.toLowerCase().replace(/[^a-z]/g, "");
}

function notImplemented(p: QueueProviderConfig): boolean {
  return p.fields.some((f) => typeof f.value === "string" && f.value.includes("not implemented"));
}

function FieldList({ fields }: { fields: ConfigField[] }) {
  if (fields.length === 0) {
    return <CardPad className="text-2xs text-ink-400">No details</CardPad>;
  }
  return (
    <ValueList>
      {fields.map((f) => (
        <FieldRow key={f.label} field={f} />
      ))}
    </ValueList>
  );
}

function FieldRow({ field }: { field: ConfigField }) {
  const label = sentenceLabel(field.label);
  if (field.secret) {
    return (
      <ValueRow k={label}>
        <SecretValue configured={field.value === "set"} />
      </ValueRow>
    );
  }
  if (Array.isArray(field.value)) {
    return (
      <ValueRow k={label}>
        <ChipList values={field.value.map(String)} />
      </ValueRow>
    );
  }
  const flag = yesNo(field.value);
  if (flag !== null) {
    return <ValueRow k={label}>{onOff(flag)}</ValueRow>;
  }
  if (field.value === "" || field.value == null) {
    return (
      <ValueRow k={label}>
        <EmptyValue />
      </ValueRow>
    );
  }
  const text = String(field.value);
  return (
    <ValueRow k={label} mono={monoValue(text)}>
      {text}
    </ValueRow>
  );
}
