import { describe, expect, it } from "vitest";
import {
  deliveryErrorLabel,
  deliveryNotes,
  deliveryStatusLabel,
  onCallReason,
  onCallView,
  hasDeliveryError,
  notifiedCardView,
  notifyStatusDisplay,
  incidentSourceLabel,
  isKubernetesIssueIncident,
  isLearningFinding,
  isMadeByVersus,
  isSloIncident,
  kubernetesIssueLinks,
  deliveryErrorText } from "./incidentPresentation";

describe("delivery error wording", () => {
  it("says what a channel's code or HTTP status means and what to do, and keeps other text", () => {
    expect(deliveryErrorText("slack: failed to post standard message: invalid_auth")).toBe("Slack: The channel refused the token. Check the token in Alert channels.");
    expect(deliveryErrorText("msteams: API returned 500")).toBe("Microsoft Teams: The channel's service had a problem. Try again later.");
    expect(deliveryErrorText("telegram: status code: 403")).toBe("Telegram: The channel refused the message. Check its settings in Alert channels.");
    expect(deliveryErrorText("lark: no answer within 10s; check that Versus can reach it, or raise alert.send_timeout")).toBe("Lark: The channel did not answer in time, so the alert may or may not have arrived. Check the channel, and that Versus can reach it.");
    expect(deliveryErrorText("telegram: chat not found\nno route")).toBe("Telegram: Chat not found\nNo route");
  });
});

describe("incident delivery presentation", () => {
  it.each(["partial", "failed"])("discloses %s delivery even without a recorded reason", (notify_status) => {
    expect(hasDeliveryError({ notify_status })).toBe(true);
  });

  it("keeps a recorded reason visible regardless of overall status", () => {
    expect(hasDeliveryError({ notify_status: "sent", notify_error: "channel unavailable" })).toBe(true);
    expect(hasDeliveryError({ notify_status: "sent" })).toBe(false);
    expect(hasDeliveryError({ notify_status: "pending" })).toBe(false);
    expect(deliveryErrorLabel("partial")).toBe("Partial delivery");
    expect(deliveryErrorLabel("failed")).toBe("Notify failed");
  });
});

describe("who made an incident", () => {
  it.each([
    [{ source: "loki-prod", origin: "ai_detect" }, true],
    [{ source: "intel:slo", origin: "ai_detect" }, true],
    [{ source: "anomaly:kubernetes:prod", origin: "ai_detect" }, true],
    [{ source: "agent:loki-prod" }, true],
    [{ source: "kubernetes:east", origin: "ai_detect", detection_episode_id: "episode-1" }, true],
    // A Kubernetes issue always has an episode.
    [{ source: "kubernetes:east", origin: "ai_detect" }, false],
    [{ source: "webhook", origin: "webhook" }, false],
    [{ source: "agent:x", origin: "webhook" }, false],
    [{ source: "\ufeffagent:x" }, false],
    [{ source: "" }, false],
    [undefined, false],
  ])("reads it off the record: %j", (incident, made) => expect(isMadeByVersus(incident)).toBe(made));

  it.each(["\ufeffintel:slo", " intel:slo", "\ufeffanomaly:kubernetes:prod", "\u00a0agent:anomaly:kubernetes:prod"])("takes a source as it is: %j", (source) => {
    expect(isSloIncident(source) || isLearningFinding(source)).toBe(false);
    expect(incidentSourceLabel(source)).toBe(source);
  });
});

describe("Kubernetes issue incidents", () => {
  const record = { source: "kubernetes:east", detection_episode_id: "episode-1" };
  const kind = "kubernetes_issue";

  it("trusts only what the server records, not what the alert says", () => {
    expect(isKubernetesIssueIncident(record, kind)).toBe(true);
    // An alert from outside can name itself, and so its source, but never has an episode.
    expect(isKubernetesIssueIncident({ source: "kubernetes:east" }, kind)).toBe(false);
    expect(isKubernetesIssueIncident({ source: "webhook", detection_episode_id: "episode-1" }, kind)).toBe(false);
    expect(isKubernetesIssueIncident(record, "other")).toBe(false);
    expect(isKubernetesIssueIncident(undefined, kind)).toBe(false);
  });

  it("builds links to our own pages from the known ids, whatever host the stored address has", () => {
    expect(kubernetesIssueLinks("kubernetes:east", "https://old.example.com/agent/kubernetes?cluster=east&view=timeline&root_uid=u1&namespace=shop&center=2026-01-01T00%3A00%3A00Z&occurrence_id=o1&next=https%3A%2F%2Fevil.example", "/agent/chat?provider=kubernetes&resource_id=apps~v1~deployments&name=checkout&uid=u1&session=s1&logs_from=x"))
      .toEqual([
        { label: "Timeline", to: "/agent/kubernetes?center=2026-01-01T00%3A00%3A00Z&cluster=east&namespace=shop&occurrence_id=o1&root_uid=u1&view=timeline" },
        { label: "Agent", to: "/agent/chat?cluster=east&name=checkout&provider=kubernetes&resource_id=apps%7Ev1%7Edeployments&uid=u1" },
      ]);
  });

  it.each(["", "not a URL", "//evil.example", "/\\evil.example", "javascript:alert(1)", "JavaScript:/agent/kubernetes", "data:text/html,bad", "https://evil.example/login", "/agent/kubernetes/../../login", "//evil.example/agent/kubernetes/x", "/agent/tools"])("makes no link from %s", (href) => {
    expect(kubernetesIssueLinks("kubernetes:east", href, href)).toEqual([]);
  });

  it.each(["https://user:password@evil.example/agent/kubernetes?view=timeline", "//evil.example/agent/kubernetes?view=timeline"])("never leads to the host in %s", (href) => {
    expect(kubernetesIssueLinks("kubernetes:east", href, "").map((link) => link.to)).toEqual(["/agent/kubernetes?cluster=east&view=timeline"]);
  });
});

describe("on-call", () => {
  it.each([
    ["PagerDuty API returned non-success status: 400", "Nobody was paged, because PagerDuty refused the request. Check its routing key in config.yaml, then restart Versus."],
    ["ServiceNow API returned non-success status: 401", "Nobody was paged, because ServiceNow refused the request. Check its address, user name, password and table in config.yaml, then restart Versus."],
    ["incident.io API returned non-success status: 503", "Nobody was paged, because incident.io had a problem. Check its status page, and tell the person on call yourself."],
    ["Not sent, because the channel kept asking for a pause. It gets more messages than it takes. Its last answer: PagerDuty API returned non-success status: 429", "Nobody was paged, because PagerDuty is limiting requests. Send fewer alerts to on-call."],
    ["failed to start AWS incident: operation error SSM Incidents: StartIncident, https response error StatusCode: 403, RequestID: x, AccessDeniedException: no", "Nobody was paged, because AWS Incident Manager refused the request. Check the response plan in config.yaml, and that the AWS role of Versus may start incidents."],
    ['failed to send PagerDuty request: Post "https://events.pagerduty.com": dial tcp: lookup events.pagerduty.com: no such host', "Nobody was paged, because Versus could not connect to PagerDuty. Check the network and the on-call settings in config.yaml."],
    ["no answer within 10s; check that Versus can reach it, or raise alert.send_timeout", "On-call may or may not have been paged, because the on-call service did not answer in time. Check there whether the page arrived."],
    ["Versus could not set up the on-call provider when it started. Check the on-call settings and restart it", "Nobody was paged, because the on-call service could not be set up when Versus started. Check the on-call settings in config.yaml, then restart Versus."],
    ["It failed, but the database did not take the reason. The log of Versus has the details", "Nobody was paged. Check the Versus server log for the reason."],
    ["Nobody was paged, because on-call was turned off in the meantime", "Nobody was paged, because on-call was turned off in the meantime."],
    ["The rota is empty", "The rota is empty"],
    ["some_new_code", "Nobody was paged. Check the Versus server log for the reason."],
  ])("explains %s", (error, text) => {
    expect(onCallReason(error)).toBe(text);
    expect(text).not.toMatch(/[·•∙_]/);
  });

  it("tells a page that failed from one that may have arrived, and never claims that a started one arrived", () => {
    expect(onCallView({ oncall_error: "PagerDuty API returned non-success status: 400" }).outcome).toBe("failed");
    expect(onCallView({ oncall_error: "On-call may or may not have been paged: Versus was stopped while it was paging. Check with your on-call service" })).toEqual({
      outcome: "unsure", label: "Maybe not paged", text: "On-call may or may not have been paged: Versus was stopped while it was paging. Check with your on-call service.",
    });
    const started = onCallView({ oncall_triggered: true });
    const acked = onCallView({ oncall_triggered: true, acked_at: "2026-01-01T00:00:00Z" });
    expect([started.outcome, acked.outcome]).toEqual(["started", "started"]);
    expect(started.text).toMatch(/paged when it ends/);
    expect(acked.text).toMatch(/was acknowledged/);
    expect(onCallView({}).text).toBe("On-call was not started for this incident.");
    expect(onCallView({ notify_status: "pending" }).text).toMatch(/after the alert is sent/);
  });
});

describe("Notified card view", () => {
  it("names each failed channel with its own reason from the joined error", () => {
    const view = notifiedCardView({
      notify_status: "partial",
      channels_notified: ["email"],
      notify_error: "slack: invalid_auth\ntelegram: chat not found",
    });
    expect(view.rows).toEqual([
      { channel: "email", outcome: "sent" },
      { channel: "slack", outcome: "failed", reason: "invalid_auth" },
      { channel: "telegram", outcome: "failed", reason: "chat not found" },
    ]);
    expect(view.empty).toBeUndefined();
    expect(view.unattributedError).toBeUndefined();
  });

  it("marks enabled channels that did not succeed as failed", () => {
    const view = notifiedCardView({ notify_status: "failed", channels_enabled: ["slack", "email"], notify_error: "slack: invalid_auth" });
    expect(view.rows).toEqual([
      { channel: "slack", outcome: "failed", reason: "invalid_auth" },
      { channel: "email", outcome: "failed", reason: "The reason was not recorded. Check the Versus server log." },
    ]);
  });

  it("keeps an error with no channel name visible and says the channel was not recorded", () => {
    const view = notifiedCardView({ notify_status: "failed", notify_error: "context deadline exceeded" });
    expect(view.rows).toEqual([]);
    expect(view.empty).toBe("The alert could not be sent.");
    expect(view.unattributedError).toBe("context deadline exceeded");
  });

  it("treats enabled minus notified as the failed channels", () => {
    const view = notifiedCardView({
      notify_status: "partial",
      channels_enabled: ["slack", "email"],
      channels_notified: ["email"],
      notify_error: "slack: invalid_auth",
    });
    expect(view.rows).toEqual([
      { channel: "email", outcome: "sent" },
      { channel: "slack", outcome: "failed", reason: "invalid_auth" },
    ]);
  });

  it("reads none as nothing sent", () => {
    expect(notifyStatusDisplay({ notify_status: "none" })).toBe("nothing sent");
    expect(notifiedCardView({ notify_status: "none" }).empty).toBe("No alert channel was on at the time, so nothing was sent. Turn one on to get the next alerts.");
    expect(notifiedCardView({ notify_status: "suppressed" }).empty).toBe("Alert fatigue held this alert back, so your alert channels did not get it. Review it on the Alert fatigue page.");
  });

  it("gives a channel's note to its row, also when the record doesn't name the channel, and drops anything but text", () => {
    const note = "Sent as a short version.";
    expect(notifiedCardView({ notify_status: "sent", channels_notified: ["lark"], notify_notes: { lark: note } }).rows).toEqual([{ channel: "lark", outcome: "sent", note }]);
    expect(notifiedCardView({ notify_status: "partial", channels_notified: ["email"], notify_error: "slack: invalid_auth", notify_notes: { lark: note } }).rows.at(-1)).toEqual({ channel: "lark", outcome: "sent", note });
    for (const notes of [null, "x", ["x"], { lark: 5, email: " ", slack: null }]) expect(deliveryNotes(notes)).toEqual([]);
    expect(hasDeliveryError({ notify_status: "sent" })).toBe(false);
  });

  it("names every delivery result in words", () => {
    const labels = ["pending", "sent", "partial", "failed", "none", "suppressed", "grouped", "diverted"].map(deliveryStatusLabel);
    expect(labels).toEqual(["Waiting", "Sent", "Partly sent", "Failed", "Nothing sent", "Held back", "Grouped", "Fatigue channel"]);
    expect(labels.join(" ")).not.toMatch(/[·•∙_]/);
  });

  it("shows why channels still wait as information, not as a failure", () => {
    const why = "Some channels may be missing, because Versus could not read the channel settings that were saved in the UI. They get this alert once the settings can be read.";
    const incident = { notify_status: "pending", channels_enabled: ["slack", "email"], channels_notified: ["email"], notify_error: why };
    expect(hasDeliveryError(incident)).toBe(false);
    expect(notifiedCardView(incident)).toEqual({ rows: [{ channel: "email", outcome: "sent" }, { channel: "slack", outcome: "pending" }], unattributedError: undefined, waiting: why });
    expect(deliveryErrorText(why)).toBe(why);
  });

  it.each([
    "Not sent, because Versus was stopped before its turn",
    "This alert may or may not have arrived: Versus was stopped while it was being sent. Check the channel",
    "Not sent, because Versus could not prepare the alert for this channel. The log of Versus has the details",
    "Not sent, because the settings of this channel are incomplete. Add what is missing, or turn the channel off",
    "Not sent, because Versus could not read the settings of this channel for more than an hour. Check in the log of Versus whether the database can't be reached or the saved secret of a channel can't be decrypted. For a secret, enter it in the UI again",
  ])("keeps the server's own sentence: %s", (reason) => {
    expect(deliveryErrorText(`slack: ${reason}`)).toBe(`Slack: ${reason}.`);
  });

  it("never pairs a sent status with an empty channel list", () => {
    expect(notifiedCardView({ notify_status: "sent" }).empty).toBe("No alert channel was on at the time, so nothing was sent. Turn one on to get the next alerts.");
    expect(notifyStatusDisplay({ notify_status: "sent" })).toBe("nothing sent");
    expect(notifyStatusDisplay({ notify_status: "sent", channels_notified: ["slack"] })).toBe("sent");
    expect(notifiedCardView({ notify_status: "pending" }).empty).toBe("The alert is being sent.");
    expect(notifiedCardView({}).empty).toBe("No delivery was recorded.");
  });
});
