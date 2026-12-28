import { describe, expect, it } from "vitest";
import { ApiError } from "@/lib/api";
import { machineWords } from "@/lib/machineWords";
import { categoryLabel, codeText, connectorAction, errorSentence, readableLabel, sentenceFor, serverError, serverText, statusSentence } from "@/lib/plainText";
import { SERVICE_HEALTH_REASON_COPY, SERVICE_HEALTH_STATE_COPY, healthReasonLabel } from "@/lib/serviceHealthPresentation";

describe("the shared code map", () => {
  it.each(Object.entries(codeText))("explains every %s code in full sentences with no code in them", (_, sentences) => {
    for (const [code, text] of Object.entries(sentences)) {
      expect.soft(text, code).toMatch(/^[A-Z].*\.$/);
      expect.soft(machineWords(text), code).toEqual([]);
    }
  });

  it("never shows a code it does not know", () => {
    for (const code of ["brand_new_code", "constructor", "__proto__", "", undefined, null]) {
      expect.soft(sentenceFor("clusterRead", code, "Could not be read.")).toBe("Could not be read.");
      expect.soft(sentenceFor("request", code)).toMatch(/^Something went wrong\./);
    }
  });

  it("explains every service health reason and state, and falls back to the state for an unknown reason", () => {
    for (const text of [...Object.values(SERVICE_HEALTH_REASON_COPY), ...Object.values(SERVICE_HEALTH_STATE_COPY).flatMap((copy) => [copy.label, copy.detail])]) {
      expect.soft(text).toMatch(/^[A-Z]/);
      expect.soft(machineWords(text)).toEqual([]);
    }
    expect(healthReasonLabel("join_truncated", "partial")).toBe("Partly read");
    expect(healthReasonLabel("a_newer_reason", "stale")).toBe("Stale");
  });
});

describe("server text", () => {
  it("keeps a sentence and gives it a capital, but leaves a name or a path as it is", () => {
    expect(serverText("the bot is not in this channel")).toBe("The bot is not in this channel");
    expect(serverText("Already plain.")).toBe("Already plain.");
    expect(serverText("metrics-server did not answer")).toBe("metrics-server did not answer");
    expect(serverText("shop/api restarted")).toBe("shop/api restarted");
  });

  it("replaces a code, a raw network error and missing text", () => {
    expect(serverText("rate_limited")).toBe("Too many requests. Wait a moment, then try again.");
    expect(serverText("some_new_code", "Try again.")).toBe("Try again.");
    expect(serverText('Get "http://loki:3100": context deadline exceeded')).toBe("This took too long to answer. Try again.");
    expect(serverText("dial tcp 10.0.0.1:443: connect: connection refused")).toMatch(/^Could not connect\./);
    for (const nothing of [undefined, null, "", "  ", {}, 4]) expect(serverText(nothing, "Try again.")).toBe("Try again.");
  });

  it("replaces what a developer would read in an error, and keeps a sentence, a quoted name and a file name", () => {
    for (const raw of ["strconv.ParseInt: parsing \"x\": invalid syntax", "json: cannot unmarshal string into Go value of type int", "pq: relation \"vs_blobs\" does not exist (SQLSTATE 42P01)", "unknown field shadow_reason", "set connectors.kubernetes.timeout", "invalid window (want today|24h|7d)", "upstream returned HTTP 502", "open /data/x.json: no such file or directory"]) {
      expect.soft(serverError(raw, "Try again."), raw).toBe("Try again.");
    }
    for (const kept of ["The incident is already resolved.", "No service is named 'order_api'.", "Check the cluster in connectors.yaml.", "Page the team through incident.io."]) expect.soft(serverError(kept, "Try again.")).toBe(kept);
  });

  it("says what to do for the short phrases the server answers with", () => {
    expect(serverText("storage not configured")).toBe("Set up storage for Versus to use this.");
    expect(serverText("report: rate limited")).toBe("Too many requests. Wait a moment, then try again.");
    expect(serverText("service has override rules that target it; remove them first")).toBe("Remove the rules that send logs to this service, then delete it.");
    expect(new ApiError(503, serverError("detect log not enabled")).message).toBe("Turn on the agent to use this.");
  });

  it("says the hourly limit on AI requests is Versus's own", () => {
    expect(sentenceFor("request", "run_throttled")).toBe("Versus reached its limit of AI requests for this hour. Try again in the next hour.");
  });

  it("writes tool names as their makers do", () => {
    expect(["argocd", "flux"].map(readableLabel)).toEqual(["Argo CD", "Flux"]);
  });

  it("gives connector advice with no setting key", () => {
    expect(connectorAction("tls_verification_failed", "Verify connectors.kubernetes.ca_data or ca_file.")).toBe("Check the cluster's certificate settings in connectors.yaml.");
    expect(connectorAction("a_new_code", "Set connectors.kubernetes.x_y.")).toBe("Check the cluster's settings in connectors.yaml, then restart Versus.");
    expect(connectorAction("cluster_throttled", "Try again in a minute.")).toBe("Try again in a minute.");
    expect(connectorAction("cluster_throttled", undefined)).toBe("");
  });

  it("says what each failed status means", () => {
    for (const status of [400, 401, 402, 403, 404, 408, 409, 413, 418, 429, 500, 502, 503, 504]) {
      expect.soft(statusSentence(status), String(status)).toMatch(/^[A-Z].*\.$/);
      expect.soft(machineWords(statusSentence(status))).toEqual([]);
    }
  });

  it("words an error for the reader", () => {
    expect(errorSentence(new ApiError(409, "source_busy"), "Try again.")).toBe("Try again.");
    expect(errorSentence(new TypeError("Failed to fetch"))).toBe("Could not reach Versus. Check your connection, then try again.");
    expect(errorSentence(new TypeError("x is not a function"))).toMatch(/^Something went wrong\./);
    expect(errorSentence({ code: "x" }, "Try again.")).toBe("Try again.");
  });
});

it("writes a code as a label", () => {
  expect(["pending_review", "cpu", "new_pods_ready", "OutOfSync", "elasticsearch", "opentelemetry"].map(readableLabel))
    .toEqual(["Pending review", "CPU", "New pods ready", "OutOfSync", "Elasticsearch", "OpenTelemetry"]);
});

it("finds the machine words people should not see", () => {
  expect(machineWords("stream budget 32 (logs.streams)")).toEqual(["logs.streams"]);
  expect(machineWords("HTTP 500 from join_truncated · 3")).toEqual(["join_truncated", "HTTP 500", "·"]);
  expect(machineWords("CrashLoopBackOff in shop/api at 217.1m. See connectors.yaml or incident.io.")).toEqual([]);
});

it("says a cluster read stopped on an internal error, apart from a request that did", () => {
  expect(sentenceFor("clusterRead", "internal_error")).toBe("Reading this cluster stopped on an internal error. Versus tries again on its own. If this repeats, report it with the server log.");
  expect(sentenceFor("request", "internal_error")).not.toContain("cluster");
});

it.each([["dependency", "Dependency"], ["third_party", "Third party"], ["unknown", "Unknown"], ["api", "API"], ["Slow_database calls", "Slow database calls"], ["", ""]])("shows the category %j as %j", (category, label) => {
  expect(categoryLabel(category)).toBe(label);
});
