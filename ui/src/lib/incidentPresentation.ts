import type { IncidentSummary } from "./api";
import { codeText, readableLabel, serverError } from "@/lib/plainText";

export function hasDeliveryError(incident: Pick<IncidentSummary, "notify_status" | "notify_error">): boolean {
  if (incident.notify_status === "pending") return false;
  return incident.notify_status === "failed" || incident.notify_status === "partial" || !!incident.notify_error;
}

export function deliveryErrorLabel(status?: string): string {
  return status === "partial" ? "Partial delivery" : "Notify failed";
}

const learningFindingSource = /^(?:agent:)?anomaly:/;

/** Whether an incident came from a Kubernetes learning finding. Such an incident has no log pattern, verdict or baseline. */
export function isLearningFinding(source?: string): boolean {
  return learningFindingSource.test(source ?? "");
}

/** Whether an incident says that a service misses its target (SLO). It is about a metric, so it has no log pattern or log line. */
export function isSloIncident(source?: string): boolean {
  return /^(?:agent:)?intel:slo(?::|$)/.test(source ?? "");
}

/** The Agent tab that lists the finding, for the cluster its source names ("anomaly:kubernetes:prod"). */
export function learningFindingHref(source: string): string {
  const cluster = /^(?:agent:)?anomaly:kubernetes:(.+)$/.exec(source)?.[1];
  const query = new URLSearchParams({ view: "agent", ...(cluster ? { cluster } : {}) });
  return `/agent/kubernetes?${query}`;
}

/** Where an incident came from, in words for a learning finding or a missed target, and as recorded for the rest. */
export function incidentSourceLabel(source: string): string {
  if (isSloIncident(source)) return "SLO alert";
  return isLearningFinding(source) ? "Kubernetes learning" : source;
}

/** A learning finding's key: what was found and when it began, or its hash. No log pattern has such an ID. */
export function isLearningFindingKey(id: string): boolean {
  return /\|\d{4}-\d{2}-\d{2}T|^sha256:/.test(id);
}

/**
 * Whether Versus made the incident, by its record. The source is compared as it
 * is: one with an extra invisible character is not ours. An older record can lack the origin.
 */
export function isMadeByVersus(incident: Pick<IncidentSummary, "source" | "origin" | "detection_episode_id"> | undefined): boolean {
  const source = incident?.source ?? "";
  if (source.startsWith("kubernetes:")) return !!incident?.detection_episode_id;
  return incident?.origin ? incident.origin === "ai_detect" : source === "agent" || source.startsWith("agent:");
}

/**
 * Whether Versus made this incident from a Kubernetes issue. The content alone
 * proves nothing, and a sender's pattern could also set the source of an older
 * record. Only the server sets the episode, and it does so for every such incident.
 */
export function isKubernetesIssueIncident(incident: Pick<IncidentSummary, "source" | "detection_episode_id"> | undefined, alertKind: string): boolean {
  return alertKind === "kubernetes_issue" && !!incident?.detection_episode_id && (incident.source ?? "").startsWith("kubernetes:");
}

// Our two pages, and the parameters each one takes.
const issuePages = [
  { label: "Timeline", path: "/agent/kubernetes", params: ["cluster", "view", "root_uid", "namespace", "center", "occurrence_id"] },
  { label: "Agent", path: "/agent/chat", params: ["cluster", "provider", "resource_id", "name", "namespace", "uid", "include_changes", "issue"] },
] as const;

/**
 * The links of a Kubernetes issue. The stored addresses only give the ids: the
 * page is always one of ours, on this origin, so no host or path is taken from them.
 */
export function kubernetesIssueLinks(source: string, timelineURL: string, agentURL: string): Array<{ label: string; to: string }> {
  return issuePages.flatMap(({ label, path, params }, index) => {
    const query = storedQuery([timelineURL, agentURL][index], path);
    if (!query) return [];
    const own = new URLSearchParams({ cluster: source.replace(/^kubernetes:/, "") });
    for (const name of params) {
      const value = query.get(name);
      if (value) own.set(name, value);
    }
    own.sort();
    return [{ label, to: `${path}?${own}` }];
  });
}

/** The query of a stored address, when it is a web address of the given page. */
function storedQuery(address: string, path: string): URLSearchParams | undefined {
  try {
    const url = new URL(address, "https://versus.invalid");
    return (url.protocol === "https:" || url.protocol === "http:") && url.pathname === path ? url.searchParams : undefined;
  } catch {
    return undefined;
  }
}

// Channel ids the alert fan-out names in its joined error ("slack: reason").
const KNOWN_CHANNELS = new Set(["slack", "telegram", "viber", "email", "msteams", "lark"]);

export interface NotifiedChannelRow {
  channel: string;
  outcome: "sent" | "failed" | "pending";
  reason?: string;
  /** How the message that arrived differs from the usual one. */
  note?: string;
}

export interface NotifiedCardView {
  rows: NotifiedChannelRow[];
  // empty is the sentence shown when no channel row can be drawn. It always
  // agrees with notify_status: a "sent" incident with no channel says nothing
  // was sent, a failed one says the channel was not recorded.
  empty?: string;
  // unattributedError holds the delivery error lines no channel could be
  // read from, shown verbatim so the reason is never lost.
  unattributedError?: string;
  // waiting says why channels are still to get the alert. Not a failure.
  waiting?: string;
}

type NotifyFields = Pick<IncidentSummary, "notify_status" | "notify_error" | "notify_notes" | "channels_notified" | "channels_enabled">;

// parseChannelErrors splits the fan-out's joined error (one "<channel>: <reason>"
// line per failed channel) into per-channel reasons. Lines that do not start
// with a known channel id are returned as leftovers.
export function parseChannelErrors(error?: string): { byChannel: Map<string, string>; rest: string[] } {
  const byChannel = new Map<string, string>();
  const rest: string[] = [];
  for (const line of (error ?? "").split("\n")) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const match = /^([a-z]+):\s*(.*)$/.exec(trimmed);
    if (match && KNOWN_CHANNELS.has(match[1]) && !byChannel.has(match[1])) {
      byChannel.set(match[1], match[2] || "failed");
    } else {
      rest.push(trimmed);
    }
  }
  return { byChannel, rest };
}

const channelNames: Record<string, string> = { slack: "Slack", telegram: "Telegram", viber: "Viber", email: "Email", msteams: "Microsoft Teams", lark: "Lark" };

/** A channel's name as people know it; any other id as it is. */
export function channelName(channel: string): string {
  return Object.hasOwn(channelNames, channel) ? channelNames[channel] : channel;
}

/** The delivery notes, channel by channel. Anything that is not a text is left out. */
export function deliveryNotes(notes: unknown): Array<{ channel: string; note: string }> {
  if (!notes || typeof notes !== "object" || Array.isArray(notes)) return [];
  return Object.entries(notes)
    .flatMap(([channel, note]) => typeof note === "string" && note.trim() ? [{ channel, note: note.trim() }] : [])
    .sort((a, b) => a.channel.localeCompare(b.channel));
}

const deliveryStatusLabels: Record<string, string> = {
  pending: "Waiting", sent: "Sent", partial: "Partly sent", failed: "Failed", none: "Nothing sent",
  suppressed: "Held back", grouped: "Grouped", diverted: "Fatigue channel",
};

/** The delivery result as a label. */
export function deliveryStatusLabel(status: string): string {
  return Object.hasOwn(deliveryStatusLabels, status) ? deliveryStatusLabels[status] : readableLabel(status);
}

// deliveryReason says why one channel did not get the alert. The reason comes
// from the channel's own API: a code or an HTTP status becomes what to do, and
// any other text is kept.
export function deliveryReason(reason: string): string {
  const code = /(?:^|: )([a-z][a-z_]*)$/.exec(reason.trim())?.[1] ?? "";
  if (Object.hasOwn(codeText.request, code)) return serverError(code);
  const status = Number(/\b(?:returned|status(?: code)?:?|HTTP) ([45]\d\d)\b/i.exec(reason)?.[1]);
  if (status >= 500) return "The channel's service had a problem. Try again later.";
  if (status === 429) return "The channel is limiting messages. Send fewer alerts to it.";
  if (status >= 400) return "The channel refused the message. Check its settings in Alert channels.";
  if (/\bno answer within\b/.test(reason)) return "The channel did not answer in time, so the alert may or may not have arrived. Check the channel, and that Versus can reach it.";
  return withPeriod(serverError(reason, "The alert could not be sent. Check the Versus server log."));
}

/** The server leaves the last period off its sentences. */
function withPeriod(text: string): string {
  return /(?:\s\S+){4,}$/.test(text) && /\s[A-Za-z']+$/.test(text) ? `${text}.` : text;
}

const onCallServices: Array<[RegExp, string, string]> = [
  [/\bPagerDuty\b/, "PagerDuty", "Check its routing key in config.yaml, then restart Versus."],
  [/\bServiceNow\b/, "ServiceNow", "Check its address, user name, password and table in config.yaml, then restart Versus."],
  [/\bincident\.io\b/, "incident.io", "Check its API key and alert source in config.yaml, then restart Versus."],
  [/\bAWS incident\b/, "AWS Incident Manager", "Check the response plan in config.yaml, and that the AWS role of Versus may start incidents."],
];

const onCallUnknown = "Nobody was paged. Check the Versus server log for the reason.";

const noAnswer = /did not answer|no answer within|before an answer arrived|context deadline exceeded|Client\.Timeout|i\/o timeout|connection reset|\bEOF\b/;
const notReached = /no such host|connection refused|no route to host|network is unreachable|\bdial (?:tcp|udp)\b/;

// onCallReason says who was not paged, why, and what to do. The answer of an
// on-call service becomes such a sentence, and the server's own sentences are kept.
export function onCallReason(error: string): string {
  const [, name, advice] = onCallServices.find(([sign]) => sign.test(error)) ?? [undefined, "The on-call service", "Check the on-call settings in config.yaml, then restart Versus."];
  const status = Number(/\bstatus(?: ?code)?:? ([45]\d\d)\b/i.exec(error)?.[1]);
  if (/^Versus could not set up the on-call provider/.test(error)) return "Nobody was paged, because the on-call service could not be set up when Versus started. Check the on-call settings in config.yaml, then restart Versus.";
  // The server had to leave the reason out.
  if (/^It failed, but the database/.test(error)) return onCallUnknown;
  if (status === 429 || /Throttling/.test(error)) return `Nobody was paged, because ${midSentence(name)} is limiting requests. Send fewer alerts to on-call.`;
  if (status >= 500) return `Nobody was paged, because ${midSentence(name)} had a problem. Check its status page, and tell the person on call yourself.`;
  if (status >= 400) return `Nobody was paged, because ${midSentence(name)} refused the request. ${advice}`;
  if (notReached.test(error)) return `Nobody was paged, because Versus could not connect to ${midSentence(name)}. Check the network and the on-call settings in config.yaml.`;
  if (noAnswer.test(error)) return `On-call may or may not have been paged, because ${midSentence(name)} did not answer in time. Check there whether the page arrived.`;
  return withPeriod(serverError(error, onCallUnknown));
}

function midSentence(name: string): string {
  return name.replace(/^The /, "the ");
}

export interface OnCallView {
  outcome: "failed" | "unsure" | "started" | "none";
  label?: string;
  text: string;
}

// onCallView is what the record tells about on-call. "Triggered" is set when the
// wait for an acknowledgement begins, so by itself it doesn't mean that someone was paged.
export function onCallView(incident: Pick<IncidentSummary, "oncall_error" | "oncall_triggered" | "acked_at" | "notify_status">): OnCallView {
  if (incident.oncall_error?.trim()) {
    const text = onCallReason(incident.oncall_error);
    return /may or may not/.test(text) ? { outcome: "unsure", label: "Maybe not paged", text } : { outcome: "failed", label: "Not paged", text };
  }
  if (incident.oncall_triggered) {
    return {
      outcome: "started", label: "Started",
      text: incident.acked_at
        ? "The incident was acknowledged. If that was before the waiting time ended, nobody was paged."
        : "If a waiting time is set, on-call is paged when it ends. Acknowledge the incident before that to stop the page.",
    };
  }
  return { outcome: "none", text: incident.notify_status === "pending" ? "On-call starts after the alert is sent, if it is on for this alert." : "On-call was not started for this incident." };
}

// deliveryErrorText is the joined delivery error, one channel per line.
export function deliveryErrorText(error?: string): string {
  const { byChannel, rest } = parseChannelErrors(error);
  return [...[...byChannel].map(([channel, reason]) => `${channelName(channel)}: ${deliveryReason(reason)}`), ...rest.map(deliveryReason)].join("\n");
}

const reasonNotRecorded = "The reason was not recorded. Check the Versus server log.";
const noChannel = "No alert channel was on at the time, so nothing was sent. Turn one on to get the next alerts.";

// notifiedCardView derives the incident's Notified card from the delivery
// fields. Channels that succeeded come from channels_notified; the channels
// tried and failed are channels_enabled minus channels_notified, with each
// reason read from notify_error. Records from servers that omit
// channels_enabled fall back to the channel names in notify_error.
export function notifiedCardView(incident: NotifyFields): NotifiedCardView {
  const status = incident.notify_status ?? "";
  const succeeded = incident.channels_notified ?? [];
  const { byChannel, rest } = parseChannelErrors(incident.notify_error);
  const rows: NotifiedChannelRow[] = [];
  const seen = new Set<string>();
  const add = (row: NotifiedChannelRow) => {
    if (seen.has(row.channel)) return;
    seen.add(row.channel);
    rows.push(row);
  };
  for (const channel of succeeded) add({ channel, outcome: "sent" });
  for (const [channel, reason] of byChannel) add({ channel, outcome: "failed", reason });
  if (status === "failed" || status === "partial" || status === "pending") {
    for (const channel of incident.channels_enabled ?? []) {
      add({ channel, outcome: status === "pending" ? "pending" : "failed" });
    }
  }
  // Only a channel that got the alert has a note, also when the record doesn't name it elsewhere.
  for (const { channel, note } of deliveryNotes(incident.notify_notes)) {
    add({ channel, outcome: "sent" });
    const row = rows.find((item) => item.channel === channel);
    if (row) row.note = note;
  }

  const general = rest.length > 0 ? rest.join("\n") : undefined;
  const unattributedError = status === "pending" ? undefined : general;
  const waiting = status === "pending" ? general : undefined;
  if (!unattributedError) {
    for (const row of rows) if (row.outcome === "failed" && !row.reason) row.reason = reasonNotRecorded;
  }
  if (rows.length > 0) return { rows, unattributedError, waiting };

  let empty: string;
  switch (status) {
    case "none":
    case "sent":
      empty = noChannel;
      break;
    case "suppressed":
      empty = "Alert fatigue held this alert back, so your alert channels did not get it. Review it on the Alert fatigue page.";
      break;
    case "grouped":
      empty = "Grouped with an earlier alert, so no separate notification was sent.";
      break;
    case "failed":
    case "partial":
      empty = unattributedError ? "The alert could not be sent." : "The alert could not be sent, and the reason was not recorded. Check the Versus server log.";
      break;
    case "pending":
      empty = waiting ? "The alert is waiting to be sent." : "The alert is being sent.";
      break;
    case "diverted":
      empty = "Sent to the alert fatigue channel instead.";
      break;
    case "":
      empty = "No delivery was recorded.";
      break;
    default:
      empty = `${readableLabel(status)}.`;
  }
  return { rows, empty, unattributedError, waiting };
}

// notifyStatusDisplay is the overall Notified state. "none" (no channel was
// enabled) reads "nothing sent", as does a "sent" status from an older server
// with no channel that received the alert, so no surface claims a delivery the
// card cannot name.
export function notifyStatusDisplay(incident: NotifyFields): string {
  const status = incident.notify_status ?? "";
  if (status === "none") return "nothing sent";
  if (status === "sent" && (incident.channels_notified ?? []).length === 0) return "nothing sent";
  return status;
}
