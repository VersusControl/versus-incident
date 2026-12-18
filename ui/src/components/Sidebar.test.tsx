// @vitest-environment jsdom
import { describe, it, expect, afterEach, beforeEach, vi } from "vitest";
import {
  render,
  screen,
  cleanup,
  fireEvent,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { ApiError } from "@/lib/api";
import { Sidebar, SidebarContent, SideLink } from "./Sidebar";
import { Boxes } from "lucide-react";

// This runner exposes node's experimental global localStorage, whose methods
// aren't callable without a backing file. Install a tiny in-memory Storage so
// the rail's persistence (window.localStorage) is exercised deterministically.
class MemoryStorage {
  private m = new Map<string, string>();
  get length() {
    return this.m.size;
  }
  clear() {
    this.m.clear();
  }
  getItem(key: string) {
    return this.m.has(key) ? (this.m.get(key) as string) : null;
  }
  setItem(key: string, value: string) {
    this.m.set(key, String(value));
  }
  removeItem(key: string) {
    this.m.delete(key);
  }
  key(i: number) {
    return Array.from(this.m.keys())[i] ?? null;
  }
}
const memStore = new MemoryStorage();
Object.defineProperty(window, "localStorage", {
  value: memStore,
  configurable: true,
});
Object.defineProperty(globalThis, "localStorage", {
  value: memStore,
  configurable: true,
});

const apiMocks = vi.hoisted(() => ({
  getAgentConfig: vi.fn().mockResolvedValue({ enable: true }),
  getSSODeployment: vi.fn(),
  listBaselines: vi.fn(),
  getSsoSession: vi.fn(),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      getAgentConfig: apiMocks.getAgentConfig,
      getSSODeployment: apiMocks.getSSODeployment,
      listBaselines: apiMocks.listBaselines,
    },
    getSsoSession: apiMocks.getSsoSession,
  };
});

beforeEach(() => {
  apiMocks.getAgentConfig.mockReset().mockResolvedValue({ enable: true });
  apiMocks.getSSODeployment
    .mockReset()
    .mockRejectedValue(new ApiError(403, "forbidden"));
  apiMocks.listBaselines
    .mockReset()
    .mockRejectedValue(new ApiError(403, "forbidden"));
  apiMocks.getSsoSession.mockReset().mockRejectedValue(new ApiError(401, "no session"));
});

afterEach(cleanup);

afterEach(() => {
  try {
    window.localStorage.clear();
  } catch {
    // no-op — jsdom always has localStorage, this guards non-DOM runs.
  }
});

function renderSidebar(onNavigate?: () => void) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter
        future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
      >
        <SidebarContent onNavigate={onNavigate} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

// Render and wait until the baselines probe has resolved to "unlicensed" — the
// enterprise locks (aria-label 'Enterprise') only render once it does, so this
// guarantees the gated state is settled before we assert on it.
async function renderSettled() {
  renderSidebar();
  await screen.findAllByLabelText("Enterprise");
  await screen.findByText("Enterprise");
}

// The primary nav is a list of zone headers (marked data-nav-zone) followed by
// their links, with nested destinations inside a disclosure group. Walk it in
// document order so we can assert grouping by what actually renders,
// independent of the source arrays.
function navSections(): Record<string, string[]> {
  const nav = screen.getByRole("navigation", { name: "Primary" });
  const sections: Record<string, string[]> = {};
  let current = "";
  for (const node of Array.from(
    nav.querySelectorAll<HTMLElement>("[data-nav-zone], a"),
  )) {
    if (node.hasAttribute("data-nav-zone")) {
      current = node.getAttribute("data-nav-zone") ?? "";
      sections[current] ??= [];
    } else {
      (sections[current] ??= []).push(node.getAttribute("href") ?? "");
    }
  }
  return sections;
}

describe("Sidebar — deployment-aware navigation groups", () => {
  it("moves only enterprise-only items into an OSS Enterprise group", async () => {
    await renderSettled();

    expect(navSections()["Agent Learning"]).toEqual([
      "/agent",
      "/agent/services",
      "/agent/logs",
    ]);
    expect(navSections()["AI"]).toEqual([
      "/agent/decisions",
      "/analyses",
      "/agent/tools",
    ]);
    expect(navSections()["Enterprise"]).toEqual([
      "/agent/metrics",
      "/agent/traces",
      "/agent/alert-fatigue",
      "/agent/slo",
    ]);
    expect(Object.keys(navSections())).toEqual([
      "Respond",
      "Connectors",
      "Agent Learning",
      "AI",
      "Enterprise",
      "Manage",
    ]);
  });

  it("does not probe the Enterprise baselines route on a community binary", async () => {
    apiMocks.getSSODeployment.mockRejectedValue(new ApiError(404, "not found"));
    await renderSettled();
    expect(apiMocks.listBaselines).not.toHaveBeenCalled();
  });

  it("partitions every navigation route exactly once without empty entries", async () => {
    await renderSettled();

    const routes = Object.values(navSections()).flat();
    expect(routes).toEqual([
      "/now",
      "/incidents",
      "/agent/chat",
      "/agent/kubernetes",
      "/agent",
      "/agent/services",
      "/agent/logs",
      "/agent/decisions",
      "/analyses",
      "/agent/tools",
      "/agent/metrics",
      "/agent/traces",
      "/agent/alert-fatigue",
      "/agent/slo",
      "/people",
      "/admin",
      "/settings",
    ]);
    expect(routes).not.toContain("");
    expect(new Set(routes).size).toBe(routes.length);
  });

  it("keeps the existing grouping and order for Enterprise deployments", async () => {
    apiMocks.getSSODeployment.mockResolvedValue({ org: "acme" });
    renderSidebar();
    await screen.findAllByLabelText("Enterprise");
    await waitFor(() => expect(apiMocks.getSSODeployment).toHaveBeenCalledOnce());

    expect(navSections()).toEqual({
      Respond: ["/now", "/incidents", "/agent/chat"],
      Connectors: ["/agent/kubernetes"],
      "Agent Learning": [
        "/agent",
        "/agent/services",
        "/agent/logs",
        "/agent/metrics",
        "/agent/traces",
      ],
      AI: [
        "/agent/decisions",
        "/analyses",
        "/agent/alert-fatigue",
        "/agent/slo",
        "/agent/tools",
      ],
      Manage: ["/people", "/admin", "/settings"],
    });
    const links = within(screen.getByRole("navigation", { name: "Primary" })).getAllByRole("link");
    const sloIndex = links.findIndex((link) => link.getAttribute("href") === "/agent/slo");
    expect(links[sloIndex + 1].getAttribute("href")).toBe("/agent/tools");
    expect(links[sloIndex + 1].textContent).toBe("Connectors & Tools");
  });

  it("preserves Enterprise-safe grouping after a transient deployment error", async () => {
    apiMocks.getSSODeployment.mockRejectedValue(new Error("network unavailable"));
    renderSidebar();

    await waitFor(() => expect(apiMocks.getSSODeployment).toHaveBeenCalledOnce());
    expect(navSections()["Enterprise"]).toBeUndefined();
    expect(navSections()["Agent Learning"]).toContain("/agent/metrics");
    expect(navSections()["AI"]).toContain("/agent/alert-fatigue");
  });

  it("keeps Chat in Respond and Connectors & Tools in AI while omitting Runbooks", async () => {
    await renderSettled();

    for (const [name, href] of [
      ["Chat", "/agent/chat"],
      ["Connectors & Tools", "/agent/tools"],
    ] as const) {
      const link = screen.getByRole("link", { name });
      expect(link.getAttribute("href")).toBe(href);
      expect(link.getAttribute("title")).toBeNull();
      expect(within(link).queryByLabelText("Enterprise")).toBeNull();
    }
    expect(screen.queryByRole("link", { name: "Runbooks" })).toBeNull();
    expect(navSections().Respond).toContain("/agent/chat");
    expect(navSections().AI).not.toContain("/agent/chat");
  });

  it("locks execution pages but keeps connectors and tools readable when the agent is disabled", async () => {
    apiMocks.getAgentConfig.mockResolvedValue({ enable: false });
    await renderSettled();

    for (const name of ["Chat", "Overview", "Services", "Logs", "Metrics", "Traces", "Decisions", "Analyses", "Alert fatigue", "SLIs/SLOs"]) {
      const link = screen.getByRole("link", {
        name: `${name} Enterprise`,
      });
      expect(link.getAttribute("title")).toContain("AI agent is disabled");
      expect(within(link).getByLabelText("Enterprise")).toBeTruthy();
    }

    const tools = screen.getByRole("link", { name: "Connectors & Tools" });
    expect(tools.getAttribute("href")).toBe("/agent/tools");
    expect(tools.getAttribute("title")).toBeNull();
    expect(within(tools).queryByLabelText("Enterprise")).toBeNull();
    const kubernetes = screen.getByRole("link", { name: "Kubernetes" });
    expect(kubernetes.getAttribute("href")).toBe("/agent/kubernetes");
    expect(kubernetes.getAttribute("title")).toBeNull();
    expect(within(kubernetes).queryByLabelText("Enterprise")).toBeNull();
    expect(navSections().Connectors).toEqual(["/agent/kubernetes"]);
  });

  it("closes the mobile drawer when navigating to Kubernetes", async () => {
    const onNavigate = vi.fn();
    renderSidebar(onNavigate);
    fireEvent.click(await screen.findByRole("link", { name: "Kubernetes" }));
    expect(onNavigate).toHaveBeenCalledOnce();
  });
});

describe("Sidebar — expanded row icons", () => {
  const GROUPS = ["Respond", "Connectors", "Agent Learning", "AI", "Enterprise", "Manage"];
  const ITEMS = [
    "Now",
    "Incidents",
    "Kubernetes",
    "Overview",
    "Services",
    "Logs",
    "Metrics",
    "Traces",
    "Chat",
    "Connectors & Tools",
    "Decisions",
    "Analyses",
    "Alert fatigue",
    "SLIs/SLOs",
    "People",
    "Admin",
    "Settings",
  ];

  it("renders expanded group headers as text only", async () => {
    await renderSettled();
    for (const title of GROUPS) {
      const header = screen.getByText(title).closest("div");
      expect(header).not.toBeNull();
      expect(header?.querySelector("svg")).toBeNull();
    }
  });

  it("renders an aria-hidden leading icon on every item without changing names", async () => {
    await renderSettled();
    for (const label of ITEMS) {
      const link = screen.getByText(label).closest("a");
      expect(link).not.toBeNull();
      expect(link?.querySelector('svg[aria-hidden="true"]')).not.toBeNull();
      expect(link?.getAttribute("aria-label")).toBeNull();
    }
    expect(screen.getByRole("link", { name: "Now" })).toBeTruthy();
  });

  it("keeps both the item icon and Enterprise lock SVG on a locked item", async () => {
    await renderSettled();
    const metrics = screen.getByRole("link", { name: /Metrics/ });
    expect(metrics.querySelectorAll("svg")).toHaveLength(2);
    expect(metrics.querySelector('svg[aria-hidden="true"]')).not.toBeNull();
    within(metrics).getByLabelText("Enterprise");
  });
});

// The desktop rail can collapse to a narrow icon-only strip and expand back.
// The collapsed rail shows only the group icons (as links to each zone's
// primary route); the choice persists in localStorage across reloads. This is
// the desktop (lg) rail — the mobile drawer keeps rendering SidebarContent
// expanded, unaffected.
describe("Sidebar desktop rail — collapse / expand toggle", () => {
  beforeEach(() => {
    try {
      window.localStorage.clear();
    } catch {
      // no-op
    }
  });

  function renderRail() {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    return render(
      <QueryClientProvider client={qc}>
        <MemoryRouter
          future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
        >
          <Sidebar />
        </MemoryRouter>
      </QueryClientProvider>,
    );
  }

  it("collapses to a group-icon rail, updates aria-expanded, and persists", async () => {
    renderRail();
    // Expanded: full labeled item link + a collapse control.
    expect(await screen.findByRole("link", { name: "Now" })).toBeTruthy();
    const collapse = screen.getByRole("button", { name: "Collapse sidebar" });
    expect(collapse.getAttribute("aria-expanded")).toBe("true");

    fireEvent.click(collapse);

    // Collapsed: the labeled item is gone; the zone's group-icon link remains,
    // pointing at the zone's primary route.
    expect(screen.queryByRole("link", { name: "Now" })).toBeNull();
    const respondGroup = screen.getByRole("link", { name: "Respond" });
    expect(respondGroup.getAttribute("href")).toBe("/now");

    // The toggle flips to expand and the collapsed state is persisted.
    const expand = screen.getByRole("button", { name: "Expand sidebar" });
    expect(expand.getAttribute("aria-expanded")).toBe("false");
    expect(window.localStorage.getItem("versus.sidebar.collapsed")).toBe("1");
  });

  it("restores the collapsed rail from localStorage on mount", async () => {
    window.localStorage.setItem("versus.sidebar.collapsed", "1");
    renderRail();
    // Boots collapsed: expand control present, labeled item absent.
    expect(
      await screen.findByRole("button", { name: "Expand sidebar" }),
    ).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Now" })).toBeNull();
    expect(screen.getByRole("link", { name: "Respond" })).toBeTruthy();
  });

  // Without this, a collapsed rail can only reach each zone's FIRST item —
  // every other item in the group is unreachable until the rail is expanded.
  it("reveals a zone's other items on hover while collapsed", async () => {
    window.localStorage.setItem("versus.sidebar.collapsed", "1");
    renderRail();

    const respondGroup = await screen.findByRole("link", { name: "Respond" });
    // Closed by default: only the group icon is reachable.
    expect(screen.queryByRole("link", { name: "Incidents" })).toBeNull();

    fireEvent.mouseEnter(respondGroup.parentElement as HTMLElement);

    // The flyout lists the whole zone, not just its primary route.
    const flyout = screen.getByTestId("nav-flyout-respond");
    expect(within(flyout).getByRole("link", { name: "Now" })).toBeTruthy();
    expect(within(flyout).getByRole("link", { name: "Incidents" })).toBeTruthy();

    // Closing is deferred so a pointer crossing to the panel does not dismiss
    // it mid-travel, so this settles rather than flipping synchronously.
    fireEvent.mouseLeave(respondGroup.parentElement as HTMLElement);
    await waitFor(() =>
      expect(screen.queryByTestId("nav-flyout-respond")).toBeNull(),
    );
  });

  it("keeps the OSS Enterprise group and every gated route reachable", async () => {
    window.localStorage.setItem("versus.sidebar.collapsed", "1");
    renderRail();

    const enterpriseGroup = await screen.findByRole("link", {
      name: "Enterprise",
    });
    expect(enterpriseGroup.getAttribute("href")).toBe("/agent/metrics");
    fireEvent.mouseEnter(enterpriseGroup.parentElement as HTMLElement);

    const flyout = screen.getByTestId("nav-flyout-enterprise");
    for (const label of ["Metrics", "Traces", "Alert fatigue", "SLIs/SLOs"]) {
      expect(within(flyout).getByRole("link", { name: new RegExp(label) })).toBeTruthy();
    }
    expect(within(flyout).getByText("Enterprise").closest("div")?.querySelector("svg")).not.toBeNull();
  });

  it("opens connector and learning flyouts on keyboard focus with the agent disabled", async () => {
    apiMocks.getAgentConfig.mockResolvedValue({ enable: false });
    window.localStorage.setItem("versus.sidebar.collapsed", "1");
    renderRail();
    const connectors = await screen.findByRole("link", { name: "Connectors" });
    expect(connectors.getAttribute("href")).toBe("/agent/kubernetes");
    fireEvent.focus(connectors);
    const link = within(screen.getByTestId("nav-flyout-connectors")).getByRole("link", { name: "Kubernetes" });
    expect(link.getAttribute("href")).toBe("/agent/kubernetes");
    expect(link.getAttribute("title")).toBeNull();
    fireEvent.keyDown(connectors, { key: "Escape" });
    expect(screen.queryByTestId("nav-flyout-connectors")).toBeNull();
    const learning = screen.getByRole("link", { name: "Agent Learning" });
    expect(learning.getAttribute("href")).toBe("/agent");
    fireEvent.focus(learning);
    expect(within(screen.getByTestId("nav-flyout-agent learning")).getByRole("link", { name: /Overview/ })).toBeTruthy();
  });
});



// Connectors owns more than one destination: the zone keeps a plain link for
// Kubernetes and a disclosure for the AWS connector, whose Settings page is
// the only child until the rest of that surface lands.
describe("Sidebar — AWS connector submenu", () => {
  function awsGroup() {
    return screen.getByRole("button", { name: /AWS/ }).closest("[data-nav-group]") as HTMLElement;
  }

  it("keeps AWS closed by default and reveals Settings when expanded", async () => {
    await renderSettled();
    const toggle = screen.getByRole("button", { name: /AWS/ });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(within(awsGroup()).queryByRole("link", { name: "Settings" })).toBeNull();

    fireEvent.click(toggle);

    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    const settings = within(awsGroup()).getByRole("link", { name: "Settings" });
    expect(settings.getAttribute("href")).toBe("/aws/settings");

    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(within(awsGroup()).queryByRole("link", { name: "Settings" })).toBeNull();
  });

  it("keeps the zone's other destinations unchanged", async () => {
    await renderSettled();
    expect(navSections().Connectors).toEqual(["/agent/kubernetes"]);
    fireEvent.click(screen.getByRole("button", { name: /AWS/ }));
    expect(navSections().Connectors).toEqual([
      "/agent/kubernetes",
      "/aws/overview",
      "/aws/issues",
      "/aws/topology",
      "/aws/resources",
      "/aws/changes",
      "/aws/finops",
      "/aws/settings",
    ]);
  });

  it("lists the AWS child in the collapsed rail's flyout", async () => {
    window.localStorage.setItem("versus.sidebar.collapsed", "1");
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
          <Sidebar />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const connectors = await screen.findByRole("link", { name: "Connectors" });
    fireEvent.mouseEnter(connectors.parentElement as HTMLElement);
    const flyout = screen.getByTestId("nav-flyout-connectors");
    expect(within(flyout).getByText("AWS")).toBeTruthy();
    expect(
      within(flyout).getByRole("link", { name: "Settings" }).getAttribute("href"),
    ).toBe("/aws/settings");
  });

  it("renders a badge at the end of a row when one is supplied", () => {
    render(
      <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
        <SideLink to="/agent/accounts" label="Accounts" icon={Boxes} badge="3" />
      </MemoryRouter>,
    );
    const link = screen.getByRole("link", { name: /Accounts/ });
    expect(link.textContent).toBe("Accounts3");
  });
});

// The Enterprise whoami for a finance-only user, as the server sends it.
const FINANCE_SESSION = {
  org: "acme",
  email: "fin@example.com",
  subject: "fin",
  mfa: false,
  role: "finance",
  roles: ["finance"],
  permissions: ["finops:view"],
  issued_at: "2026-11-20T00:00:00Z",
  expires_at: "2026-11-21T00:00:00Z",
};

describe("Sidebar — role-aware navigation", () => {
  it("shows a finance-only user FinOps and Chat, and sends no incident or agent read", async () => {
    apiMocks.getSSODeployment.mockResolvedValue({ org: "acme" });
    apiMocks.getSsoSession.mockResolvedValue(FINANCE_SESSION);
    renderSidebar();
    await waitFor(() => expect(navSections()).toEqual({ Respond: ["/agent/chat"], Connectors: [] }));
    fireEvent.click(screen.getByRole("button", { name: "AWS" }));
    expect(navSections()).toEqual({ Respond: ["/agent/chat"], Connectors: ["/aws/finops"] });
    expect(apiMocks.getAgentConfig).not.toHaveBeenCalled();
    expect(apiMocks.listBaselines).not.toHaveBeenCalled();
    // Licensed features are hidden for the role, never shown with the OSS lock.
    expect(screen.queryAllByLabelText("Enterprise")).toHaveLength(0);
  });

  it("hides the AWS pages from a viewer, whose role cannot read infrastructure", async () => {
    apiMocks.getSSODeployment.mockResolvedValue({ org: "acme" });
    apiMocks.listBaselines.mockResolvedValue({ baselines: [] });
    apiMocks.getSsoSession.mockResolvedValue({ ...FINANCE_SESSION, role: "viewer", roles: ["viewer"], permissions: ["incidents:view"] });
    renderSidebar();
    await waitFor(() => expect(navSections().Connectors).toBeUndefined());
    expect(navSections().Respond).toEqual(["/now", "/incidents", "/agent/chat"]);
    expect(screen.queryByRole("button", { name: "AWS" })).toBeNull();
  });

  it("hides nothing when the session lists no permissions (an older server)", async () => {
    apiMocks.getSSODeployment.mockResolvedValue({ org: "acme" });
    apiMocks.getSsoSession.mockResolvedValue({ ...FINANCE_SESSION, role: "viewer", roles: undefined, permissions: undefined });
    renderSidebar();
    await waitFor(() => expect(apiMocks.getAgentConfig).toHaveBeenCalled());
    expect(navSections().Respond).toEqual(["/now", "/incidents", "/agent/chat"]);
    expect(navSections().Manage).toEqual(["/people", "/admin", "/settings"]);
  });
});
