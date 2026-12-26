import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { detectOutcomes, matchesOutcome, outcomeFilters, outcomeLabel, outcomeReason, patternPlace, sentOrAddedCount, verdictLabel } from "./decisionLabels";
import { toolActivity } from "./toolWords";

const server = (file: string) => readFileSync(resolve(process.cwd(), "../pkg", file), "utf8");

describe("decision results", () => {
  it("knows every result the server writes", () => {
    const source = server("agent/detectemit/emitter.go");
    const body = source.slice(source.indexOf("func (e *DetectEmitter) Emit("));
    const written = [
      ...[...body.matchAll(/e\.send\([^\n]*,\s*"([a-z_]+)"\)/g)].map((match) => match[1]),
      ...[...body.matchAll(/\breturn "([a-z_]+)"/g)].map((match) => match[1]),
    ];
    expect([...new Set(written)].sort()).toEqual([...detectOutcomes].sort());
  });

  it("puts every result under Alert sent or Alert not sent", () => {
    for (const outcome of detectOutcomes) expect([matchesOutcome("sent", { outcome }), matchesOutcome("not_sent", { outcome })].filter(Boolean)).toHaveLength(1);
  });

  it("says why an alert has no AI text", () => {
    for (const outcome of ["emitted_basic", "emitted_basic_quota", "emitted_basic_error"]) expect(outcomeReason({ outcome })).toMatch(/^Versus wrote this alert without AI, because .*\.$/);
  });

  it("never shows the code of a result it does not know", () => {
    expect(outcomeLabel({ outcome: "emitted_by_magic" })).toBe("Other result");
    expect(outcomeLabel({ outcome: "constructor" })).toBe("Other result");
    expect(outcomeLabel({ outcome: "" })).toBe("No new alert");
  });

  it("tells a repeat of an open incident from a new alert", () => {
    for (const outcome of ["", "emitted", "cached", "emitted_basic"]) {
      const repeat = { outcome, notification_outcome: "not_applicable" };
      expect(outcomeLabel(repeat)).toBe("Added to an open incident");
      expect(outcomeFilters.filter(({ id }) => matchesOutcome(id, repeat)).map(({ id }) => id)).toEqual(["all", "added"]);
    }
    expect(outcomeLabel({ outcome: "send_error", notification_outcome: "not_applicable" })).toBe("Alert not sent");
    expect(outcomeLabel({ outcome: "", notification_outcome: "not_applicable", episode_error: "timeout" })).toBe("No new alert");
  });

  it("adds up the server's counters for alerts", () => {
    const stats = { events: 9, outcome_emitted: 1, outcome_cached: 1, outcome_emitted_basic: 2, outcome_emitted_basic_quota: 1, outcome_emitted_basic_error: 1, outcome_send_error: 3 };
    expect(sentOrAddedCount(stats)).toBe(6);
  });
});

describe("patterns", () => {
  it.each([
    ["a1b2", { name: "a1b2", to: "/agent/logs/a1b2", isLog: true }],
    ["checkout api\u001flatency_p99", { name: "p99 latency", to: "/agent/metrics?f.service=checkout+api", isLog: false }],
    ["checkout\u001fGET /cart\u001ferror_rate", { name: "GET /cart error rate", to: "/agent/traces?f.service=checkout", isLog: false }],
  ])("finds the page that has %j", (id, place) => expect(patternPlace(id)).toEqual(place));
});

describe("verdicts", () => {
  it("has a word for every verdict the server writes", () => {
    const source = server("core/agent_signal.go");
    const body = source.slice(source.indexOf("func (v AgentVerdict) String()"));
    const written = [...body.slice(0, body.indexOf("\n}")).matchAll(/return "([a-z_]+)"/g)].map((match) => match[1]).filter((value) => value !== "invalid");
    expect(written.map(verdictLabel).sort()).toEqual(["Known", "New", "Spike"]);
    expect(verdictLabel("")).toBe("Still learning");
    expect(verdictLabel("on_purpose")).toBe("On purpose");
  });
});

describe("tool words", () => {
  it.each([
    ["Searching incident history", "search_incidents", "searching incident history"],
    ["Read log records", "read_log_records", "reading log records"],
    ["Kubernetes events", "list_k8s_events", "checking Kubernetes events"],
    ["Pod logs", "get_pod_logs", "checking pod logs"],
    [undefined, "get_related_logs", "getting related logs"],
    [undefined, undefined, "checking another signal"],
  ])("reads %s as an activity", (display, tool, activity) => {
    expect(toolActivity(display, tool)).toBe(activity);
  });
});
