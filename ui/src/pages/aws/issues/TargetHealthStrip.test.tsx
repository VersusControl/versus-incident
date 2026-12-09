// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { AwsIssueEvidence } from "@/lib/api";
import { TargetHealthStrip } from "./TargetHealthStrip";
import { targetHealthOf } from "./targetHealth";

afterEach(cleanup);

const summary: AwsIssueEvidence = { text: "2 of 2 targets unhealthy", status: "proven", source: "target_health", as_of: "2026-11-29T10:00:00Z" };
const lb: AwsIssueEvidence = { text: "Behind load balancer k8s-ingest-ingestnl-5f6a7b8c9d (internal)", status: "proven", source: "elbv2" };
const target = (address: string, state: string, reason?: string): AwsIssueEvidence => ({
  text: address,
  status: "proven",
  source: `target_health:${state}`,
  reason,
});

const cells = () => [...document.querySelectorAll("[data-target]")];

describe("target-health strip", () => {
  it("draws nothing when no evidence names a target", () => {
    const { container } = render(<TargetHealthStrip evidence={[summary, lb]} />);
    expect(container.innerHTML).toBe("");
    expect(targetHealthOf(undefined)).toBeNull();
  });

  it("shows a few targets with the state as a word, the address and reason as text, problems first", () => {
    render(
      <TargetHealthStrip
        evidence={[summary, lb, target("10.4.42.18:9000", "healthy"), target("10.4.42.17:9000", "unhealthy", "Target.FailedHealthChecks"), target("<b>10.0.0.9</b>:80", "unhealthy", "<i>Elb.InternalError</i>")]}
      />,
    );
    expect(document.querySelector("[data-target-summary]")?.textContent).toBe("2 of 2 targets unhealthy");
    expect(cells().map((c) => c.querySelector("[data-target-word]")?.textContent)).toEqual(["Unhealthy", "Unhealthy", "Healthy"]);
    expect(cells()[0].querySelector("[data-target-address]")?.textContent).toBe("10.4.42.17:9000");
    expect(cells()[0].querySelector("[data-target-reason]")?.textContent).toBe("Target.FailedHealthChecks");
    // Addresses and reasons are text: markup in them is shown, never rendered.
    expect(cells()[1].querySelector("[data-target-address]")?.textContent).toBe("<b>10.0.0.9</b>:80");
    expect(document.querySelector("b, i")).toBeNull();
    expect(cells()[2].querySelector("[data-target-reason]")).toBeNull();
    expect(screen.queryByRole("button", { name: /more/ })).toBeNull();
  });

  it("folds many targets after 20 into +N more, and shows them all on request", () => {
    const many = Array.from({ length: 57 }, (_, i) => target(`10.1.0.${i}:443`, i % 3 === 0 ? "healthy" : "unhealthy", "Target.Timeout"));
    render(<TargetHealthStrip evidence={many} />);
    expect(cells()).toHaveLength(20);
    // Problems come first, so the fold never hides an unhealthy target behind healthy ones.
    expect(cells().every((c) => c.getAttribute("data-target") === "unhealthy")).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "+37 more" }));
    expect(cells()).toHaveLength(57);
    expect(screen.queryByRole("button", { name: /more/ })).toBeNull();
  });

  it("names a state it does not know, and never draws it as healthy", () => {
    render(<TargetHealthStrip evidence={[target("10.2.0.1:80", "rebooting_now"), target("10.2.0.2:80", "")]} />);
    const words = cells().map((c) => c.querySelector("[data-target-word]")?.textContent);
    expect(words).toEqual(["Rebooting now", "Unknown"]);
    for (const c of cells()) {
      expect(c.className).toContain("border-dashed");
      expect(c.querySelector(".bg-sev-ok")).toBeNull();
    }
  });
});
