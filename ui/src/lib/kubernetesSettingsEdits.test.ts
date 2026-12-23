import { describe, expect, it } from "vitest";
import type { KubernetesAgentSettingsInput } from "./api";
import { applyBreakLogsEdits, applyLearningEdits, emptiesInclude, excludeEdits, hasEdits, includeEdits, learningEditCount, pendingBreakLogsEdits, pendingLearningEdits } from "./kubernetesSettingsEdits";

const learning: KubernetesAgentSettingsInput["learning"] = { logs: true, events: false, metrics: true, traces: false, scope: { include: ["shop"], exclude: ["sandbox"] } };
const mapping = { namespace: "namespace", pod: "pod", container: "container" };
const breakLogs: KubernetesAgentSettingsInput["break_logs"] = { linked_source: "loki-prod", ingest_delay: 30, fields: { loki: mapping, elasticsearch: mapping, cloudwatchlogs: mapping, graylog: mapping, splunk: mapping, signoz: mapping } };

describe("learning edits", () => {
  it("applies only the edited fields and keeps every other value of the base", () => {
    expect(applyLearningEdits(learning, { metrics: false })).toEqual({ ...learning, metrics: false });
    expect(applyLearningEdits(learning, { include: { added: ["payments"], removed: [] } })).toEqual({ ...learning, scope: { include: ["shop", "payments"], exclude: ["sandbox"] } });
  });
  it("drops an edit the base already holds", () => {
    expect(pendingLearningEdits(learning, { metrics: true, events: false, include: { added: ["shop"], removed: ["gone"] }, exclude: { added: ["hr", "sandbox"], removed: [] } })).toEqual({ exclude: { added: ["hr"], removed: [] } });
    expect(hasEdits(pendingLearningEdits(learning, { metrics: true }))).toBe(false);
  });
  it("counts each lane and the scope once", () => {
    expect(learningEditCount({ logs: false, traces: true, include: { added: ["a"], removed: [] }, exclude: { added: ["a"], removed: [] } })).toBe(3);
    expect(learningEditCount({})).toBe(0);
  });
});

describe("namespace list edits on a list another admin changed", () => {
  const scoped = (include: string[], exclude: string[] = []) => ({ ...learning, scope: { include, exclude } });
  const merge = (theirs: ReturnType<typeof scoped>, edits: Parameters<typeof pendingLearningEdits>[1]) => applyLearningEdits(theirs, pendingLearningEdits(theirs, edits)).scope;

  it.each([
    ["adds a name beside theirs", ["sandbox"], ["sandbox", "dev"], ["sandbox", "hr"], ["sandbox", "hr", "dev"]],
    ["keeps their removal", ["sandbox", "hr"], ["sandbox", "hr", "dev"], ["sandbox"], ["sandbox", "dev"]],
    ["keeps this user's removal", ["sandbox", "hr"], ["hr"], ["sandbox", "hr", "dev"], ["hr", "dev"]],
    ["adds a name both added once", ["sandbox"], ["sandbox", "dev"], ["sandbox", "dev"], ["sandbox", "dev"]],
    ["clears only the names this user saw", ["sandbox"], [], ["sandbox", "hr"], ["hr"]],
    ["takes a new order for no change", ["sandbox", "hr"], ["hr", "sandbox", "hr"], ["sandbox", "hr"], ["sandbox", "hr"]],
  ])("exclude: %s", (_, shown, typed, theirs, merged) => {
    expect(merge(scoped([], theirs), { exclude: excludeEdits(shown, typed) }).exclude).toEqual(merged);
  });

  it.each([
    ["adds a name beside theirs", ["shop"], ["shop", "dev"], ["shop", "hr"], ["shop", "hr", "dev"]],
    ["clearing the list includes all, whatever they added", ["shop"], [], ["shop", "hr"], []],
    ["their switch to all covers an added name", ["shop"], ["shop", "dev"], [], []],
    ["naming one when all were included narrows to it", [], ["dev"], [], ["dev"]],
    ["naming one joins the list they switched to", [], ["dev"], ["shop"], ["shop", "dev"]],
  ])("include: %s", (_, shown, typed, theirs, merged) => {
    expect(merge(scoped(theirs), { include: includeEdits(shown, typed) }).include).toEqual(merged);
  });

  it("tells removals that together include all namespaces from a user clearing the list", () => {
    const theirs = scoped(["shop"]);
    expect(emptiesInclude(theirs, pendingLearningEdits(theirs, { include: includeEdits(["shop", "pay"], ["pay"]) }))).toBe(true);
    expect(emptiesInclude(theirs, pendingLearningEdits(theirs, { include: includeEdits(["shop"], []) }))).toBe(false);
    expect(emptiesInclude(scoped([]), {})).toBe(false);
  });
});

describe("log capture edits", () => {
  it("applies only the edited mapping fields, source and delay", () => {
    const next = applyBreakLogsEdits(breakLogs, { fields: { loki: { pod: "pod_name" } }, ingest_delay: 0 });
    expect(next).toEqual({ ...breakLogs, ingest_delay: 0, fields: { ...breakLogs.fields, loki: { ...mapping, pod: "pod_name" } } });
    expect(breakLogs.fields.loki).toEqual(mapping);
  });
  it("clears the delay override with null, and drops the clear when there is none", () => {
    expect(applyBreakLogsEdits(breakLogs, { ingest_delay: null })).not.toHaveProperty("ingest_delay");
    expect(pendingBreakLogsEdits({ linked_source: breakLogs.linked_source, fields: breakLogs.fields }, { ingest_delay: null })).toEqual({});
  });
  it("keeps only the mapping fields that differ, and treats an absent optional field as empty", () => {
    expect(pendingBreakLogsEdits(breakLogs, { linked_source: "loki-prod", fields: { loki: { ...mapping, pod: "pod_name", time: "" }, splunk: mapping } })).toEqual({ fields: { loki: { pod: "pod_name" } } });
  });
});
