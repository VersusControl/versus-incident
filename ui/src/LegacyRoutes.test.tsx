// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter, Outlet, useLocation } from "react-router-dom";
import App from "./App";

// The real route table with the shell and the page stubbed, so a test sees
// where an old URL lands.

vi.mock("./lib/auth", () => ({ AuthGate: ({ children }: { children: React.ReactNode }) => <>{children}</> }));

function Probe() {
  const l = useLocation();
  return <output data-testid="at">{`${l.pathname}${l.search}`}</output>;
}

vi.mock("./components/AppShell", () => ({
  AppShell: () => (
    <>
      <Outlet />
      <Probe />
    </>
  ),
}));

vi.mock("./pages/KubernetesPage", () => ({ KubernetesPage: () => <p>KubernetesPage</p>, default: () => <p>KubernetesPage</p> }));

afterEach(cleanup);

describe("legacy routes", () => {
  it("sends /kubernetes to the Kubernetes page under the agent", async () => {
    render(
      <MemoryRouter initialEntries={["/kubernetes"]}>
        <App />
      </MemoryRouter>,
    );
    expect(await screen.findByText("KubernetesPage")).toBeTruthy();
    expect(screen.getByTestId("at").textContent).toBe("/agent/kubernetes");
  });
});
