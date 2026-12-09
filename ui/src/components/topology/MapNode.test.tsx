// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render } from "@testing-library/react";
import { Network } from "lucide-react";
import { NodeShell, Tag } from "./MapNode";

afterEach(cleanup);

describe("card text", () => {
  it("separates the name, tag, line under it and the badge with spaces, so they read as words", () => {
    const { container } = render(
      <NodeShell as="button" icon={Network} title="qa-web" titleText="qa-web" tag={<Tag>Outside</Tag>} subtitle="Ingress" subtitleText="Ingress" aside={<span>2</span>} />,
    );
    const words = (container.textContent ?? "").split(/\s+/).filter(Boolean);
    expect(words).toEqual(["qa-web", "Outside", "Ingress", "2"]);
  });

  it("adds no stray space to a card with a name only", () => {
    const { container } = render(<NodeShell icon={Network} title="shop" titleText="shop" />);
    expect(container.textContent).toBe("shop");
  });
});
