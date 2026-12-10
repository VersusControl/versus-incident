// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import type { ComponentType } from "react";
import { ToastProvider } from "@/components/Toast";
import { AgentModeControl } from "@/components/AgentModeControl";
import { AgentAISettingsControl } from "@/components/AgentAISettingsControl";
import { AgentChannelsSettingsControl } from "@/components/AgentChannelsSettingsControl";
import { AlertFatigueSettingsControl } from "@/components/AlertFatigueSettingsControl";
import { AgentSSOConnectionsControl } from "@/components/AgentSSOConnectionsControl";
import { AdminMembersControl } from "@/components/AdminMembersControl";
import { api, ApiError, type SSOConnectionView } from "@/lib/api";
import { fmtWindowEnd } from "@/lib/format";

// The /admin controls on the shared Settings cards: the community build and a
// non-admin keep their gating inside the card, and the controls that act on
// their own keep doing so (Members role autosave, the SSO editor's Cancel,
// Alert fatigue's Apply).

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      getAgentMode: vi.fn(),
      getAISettings: vi.fn(),
      getChannelSettings: vi.fn(),
      getAlertFatigueCustomChannel: vi.fn(),
      getAlertFatigueCorrelation: vi.fn(),
      setAlertFatigueCorrelation: vi.fn(),
      listAlertFatigueCorrelationGroups: vi.fn(),
      getAlertFatigueDependency: vi.fn(),
      getSSODeployment: vi.fn(),
      listSSOConnections: vi.fn(),
      setSSOConnection: vi.fn(),
      getSSOPolicy: vi.fn(),
      listRbacMembers: vi.fn(),
      getBootstrapAdmin: vi.fn(),
      setMemberRole: vi.fn(),
    },
  };
});

const role = vi.hoisted(() => ({ enterprise: true, isAdmin: true, hasSession: true, loading: false }));
vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({ ...role, org: "acme", role: null, session: { data: { subject: "me" } } }),
}));

afterEach(cleanup);

function wrap(Control: ComponentType) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <MemoryRouter>
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <Control />
        </ToastProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

const CONTROLS: Array<[string, ComponentType, () => unknown[]]> = [
  ["Runtime mode", AgentModeControl, () => [api.getAgentMode]],
  ["AI provider", AgentAISettingsControl, () => [api.getAISettings]],
  ["Channels", AgentChannelsSettingsControl, () => [api.getChannelSettings]],
  ["Alert fatigue", AlertFatigueSettingsControl, () => [api.getAlertFatigueCustomChannel, api.getAlertFatigueCorrelation, api.getAlertFatigueDependency]],
  ["Identity providers", AgentSSOConnectionsControl, () => [api.listSSOConnections]],
  ["Members", AdminMembersControl, () => [api.listRbacMembers, api.getBootstrapAdmin]],
];

const google: SSOConnectionView = {
  id: "google",
  type: "google",
  display_name: "Google Workspace",
  enabled: true,
  issuer: "https://accounts.google.com",
  client_id: "123.apps.googleusercontent.com",
  client_secret_set: true,
  redirect_url: "https://versus.example.com/callback",
  scopes: ["email", "profile"],
  allowed_domains: ["example.com"],
} as SSOConnectionView;

beforeEach(() => {
  vi.clearAllMocks();
  Object.assign(role, { enterprise: true, isAdmin: true, hasSession: true, loading: false });
  vi.mocked(api.getSSODeployment).mockResolvedValue({ org: "acme" });
  vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue({ configured: false });
  vi.mocked(api.getAlertFatigueDependency).mockResolvedValue({
    dependency_suppress_enabled: false,
    dependency_lookback_seconds: 0,
    effective_lookback_seconds: 3600,
  });
  vi.mocked(api.getAlertFatigueCorrelation).mockResolvedValue({
    correlation_enabled: true,
    correlation_window_seconds: 300,
    effective_window_seconds: 300,
  });
  vi.mocked(api.setAlertFatigueCorrelation).mockImplementation((body) =>
    Promise.resolve({ ...body, effective_window_seconds: body.correlation_window_seconds }),
  );
  vi.mocked(api.listAlertFatigueCorrelationGroups).mockResolvedValue({ groups: [], total: 0, page: 1, page_size: 50 });
  vi.mocked(api.listSSOConnections).mockResolvedValue({ org: "acme", connections: [google] } as never);
  vi.mocked(api.getSSOPolicy).mockResolvedValue({ org: "acme", policy: { require_sso: false, require_mfa: false } } as never);
  vi.mocked(api.listRbacMembers).mockResolvedValue({
    org: "acme",
    members: [
      { subject: "me", email: "me@example.com", role: "owner" },
      { subject: "li", email: "li@example.com", name: "Li Chen", connection: "google", role: "responder" },
    ],
  } as never);
  vi.mocked(api.getBootstrapAdmin).mockResolvedValue({ configured: true, enabled: true, can_disable: true, username: "admin" } as never);
  vi.mocked(api.setMemberRole).mockResolvedValue({ org: "acme", subject: "li", role: "admin" } as never);
});

describe("Admin gating inside the card", () => {
  it.each(CONTROLS)("%s: the community build shows the Enterprise lock in its card and reads nothing", async (_name, Control, reads) => {
    Object.assign(role, { enterprise: false, isAdmin: false, hasSession: false });
    wrap(Control);
    const locked = await screen.findByTestId("enterprise-locked");
    const card = locked.closest("section.card");
    expect(card).toBeTruthy();
    // The card title is the h3 under the section's h2; the lock's title nests under it.
    expect(within(card as HTMLElement).getAllByRole("heading", { level: 3 })).toHaveLength(1);
    expect(within(card as HTMLElement).getByRole("heading", { level: 4 }).textContent).toMatch(/Enterprise|SSO/);
    expect(screen.queryByRole("alert")).toBeNull();
    for (const read of reads()) expect(read).not.toHaveBeenCalled();
  });

  it.each(CONTROLS)("%s: a non-admin on Enterprise sees the admin-role notice in its card and reads nothing", async (_name, Control, reads) => {
    Object.assign(role, { enterprise: true, isAdmin: false, hasSession: true });
    wrap(Control);
    const notices = await screen.findAllByTestId("admin-access-notice");
    for (const notice of notices) {
      expect(notice.getAttribute("data-reason")).toBe("role");
      expect(notice.closest("section.card")).toBeTruthy();
    }
    expect(screen.queryByTestId("enterprise-locked")).toBeNull();
    for (const read of reads()) expect(read).not.toHaveBeenCalled();
  });
});

describe("Controls that act on their own", () => {
  it("Members: picking a role saves at once, with no Save button", async () => {
    wrap(AdminMembersControl);
    const select = (await screen.findByRole("combobox", { name: "Role for li@example.com" })) as HTMLSelectElement;
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    fireEvent.change(select, { target: { value: "admin" } });
    await waitFor(() => expect(api.setMemberRole).toHaveBeenCalledWith("acme", "li", "admin"));
    // The caller's own row cannot change its role.
    expect((screen.getByRole("combobox", { name: "Role for me@example.com" }) as HTMLSelectElement).disabled).toBe(true);
    expect(screen.getByText("2 members")).toBeTruthy();
  });

  it("Identity providers: Cancel closes the editor without saving", async () => {
    wrap(AgentSSOConnectionsControl);
    fireEvent.click(await screen.findByRole("button", { name: "Edit Google Workspace" }));
    const editor = await screen.findByTestId("sso-connection-editor");
    expect(within(editor).getByRole("heading", { name: "Edit Google Workspace" })).toBeTruthy();
    expect(screen.getByText("Editing")).toBeTruthy();
    fireEvent.change(within(editor).getByLabelText("Display name"), { target: { value: "Changed" } });
    fireEvent.click(within(editor).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByTestId("sso-connection-editor")).toBeNull());
    expect(api.setSSOConnection).not.toHaveBeenCalled();
    expect(screen.queryByText("Editing")).toBeNull();
    expect((screen.getByRole("button", { name: "Add identity provider" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("Alert fatigue: the window applies only on Apply, with the cue until then", async () => {
    wrap(AlertFatigueSettingsControl);
    const input = (await screen.findByTestId("alert-fatigue-correlation-window")) as HTMLInputElement;
    const apply = screen.getByTestId("alert-fatigue-correlation-window-apply") as HTMLButtonElement;
    const card = screen.getByTestId("alert-fatigue-correlation");
    expect(apply.disabled).toBe(true);
    expect(within(card).queryByText("Unsaved changes")).toBeNull();
    fireEvent.change(input, { target: { value: "600" } });
    expect(within(card).getByText("Unsaved changes")).toBeTruthy();
    expect(api.setAlertFatigueCorrelation).not.toHaveBeenCalled();
    fireEvent.click(apply);
    await waitFor(() =>
      expect(api.setAlertFatigueCorrelation).toHaveBeenCalledWith({
        correlation_enabled: true,
        correlation_window_seconds: 600,
      }),
    );
    await waitFor(() => expect(within(card).queryByText("Unsaved changes")).toBeNull());
  });

  it("Alert fatigue: the correlation toggle is a switch named by its row, with its state in aria-checked", async () => {
    wrap(AlertFatigueSettingsControl);
    const toggle = await screen.findByRole("switch", { name: "Same-service correlation" });
    expect(toggle).toBe(screen.getByTestId("alert-fatigue-correlation-toggle"));
    expect(toggle.tagName).toBe("BUTTON");
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(api.setAlertFatigueCorrelation).toHaveBeenCalledWith({
        correlation_enabled: false,
        correlation_window_seconds: 300,
      }),
    );
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Same-service correlation" }).getAttribute("aria-checked")).toBe("false"),
    );
  });

  it("Alert fatigue: the stored window shows from the first frame, with no cue", async () => {
    wrap(AlertFatigueSettingsControl);
    // waitFor re-checks on every DOM change, so the first frame the field
    // appears in is the first one recorded.
    const seen: string[] = [];
    await waitFor(() => {
      const input = screen.getByTestId("alert-fatigue-correlation-window") as HTMLInputElement;
      const cueShown = !!within(screen.getByTestId("alert-fatigue-correlation")).queryByText("Unsaved changes");
      seen.push(`${input.value}|${cueShown ? "cue" : ""}`);
    });
    expect(seen[0]).toBe("300|");
  });

  it("Alert fatigue: turning the switch off drops a typed window", async () => {
    wrap(AlertFatigueSettingsControl);
    const card = await screen.findByTestId("alert-fatigue-correlation");
    fireEvent.change(await screen.findByTestId("alert-fatigue-correlation-window"), { target: { value: "600" } });
    expect(within(card).getByText("Unsaved changes")).toBeTruthy();
    const toggle = screen.getByTestId("alert-fatigue-correlation-toggle");
    fireEvent.click(toggle);
    await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"));
    fireEvent.click(toggle);
    await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("true"));
    expect(((await screen.findByTestId("alert-fatigue-correlation-window")) as HTMLInputElement).value).toBe("300");
    expect(within(card).queryByText("Unsaved changes")).toBeNull();
    expect(api.setAlertFatigueCorrelation).toHaveBeenLastCalledWith({
      correlation_enabled: true,
      correlation_window_seconds: 300,
    });
  });

  it("Alert fatigue: an error loading the cards stays in its card", async () => {
    vi.mocked(api.getAlertFatigueCorrelation).mockRejectedValue(new ApiError(500, "correlation down"));
    wrap(AlertFatigueSettingsControl);
    const card = await screen.findByTestId("alert-fatigue-correlation");
    expect(await within(card).findByText("correlation down")).toBeTruthy();
    expect(within(card).getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});

describe("Correlation group window", () => {
  // A fixed clock: only Date is faked, so react-query and the test helpers
  // keep their real timers.
  const NOW = Date.parse("2026-12-09T12:00:00.000Z");
  const at = (offsetMs: number) => new Date(NOW + offsetMs).toISOString();
  const minute = 60_000;
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(NOW);
  });
  afterEach(() => vi.useRealTimers());

  it.each([
    ["an open window", at(3 * minute), "ends in 3 minutes"],
    ["a closed window", at(-2 * 60 * minute), "2 hours ago"],
    ["a window ending exactly now", at(0), "0 seconds ago"],
    ["a missing end", undefined, "—"],
    ["an empty end", "", "—"],
    ["an end that is not a time", "not-a-time", "not-a-time"],
  ])("reads %s", (_name, end, want) => {
    expect(fmtWindowEnd(end)).toBe(want);
  });

  it("shows the open window's end in the groups table", async () => {
    vi.mocked(api.listAlertFatigueCorrelationGroups).mockResolvedValue({
      groups: [
        {
          id: 7,
          group_key: "k",
          service: "checkout-api",
          parent_fingerprint: "fp",
          parent_severity: "warning",
          window_start: at(-minute),
          window_end: at(3 * minute),
          member_count: 7,
          reason: "",
          created_at: at(-minute),
        },
      ],
      total: 1,
      page: 1,
      page_size: 50,
    });
    wrap(AlertFatigueSettingsControl);
    expect((await screen.findByTestId("alert-fatigue-group-window-7")).textContent).toBe("ends in 3 minutes");
  });
});
