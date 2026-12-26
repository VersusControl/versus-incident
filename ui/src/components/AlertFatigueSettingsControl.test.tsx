// @vitest-environment jsdom
import { describe, it, expect, afterEach, beforeEach, vi } from "vitest";
import {
  act,
  render,
  screen,
  cleanup,
  fireEvent,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ToastProvider } from "@/components/Toast";
import { AlertFatigueSettingsControl } from "./AlertFatigueSettingsControl";
import {
  ApiError,
  api,
  getSsoSession,
  type AlertFatigueConfig,
  type AlertFatigueCustomChannel,
} from "@/lib/api";

// AlertFatigueSettingsControl is the Admin-page home for all alert-fatigue
// CONFIG. It gates on the caller's effective RBAC role (SSO deployment probe +
// session whoami), then reads/writes the config, custom channel, correlation,
// and dependency endpoints. Defaults fail closed (no session, community).
vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    getSsoSession: vi
      .fn()
      .mockRejectedValue(new actual.ApiError(401, "no session")),
    api: {
      ...actual.api,
      getSSODeployment: vi
        .fn()
        .mockRejectedValue(new actual.ApiError(403, "community")),
      getAlertFatigueConfig: vi.fn(),
      setAlertFatigueConfig: vi.fn(),
      getAlertFatigueCustomChannel: vi
        .fn()
        .mockResolvedValue({ configured: false }),
      setAlertFatigueCustomChannel: vi.fn(),
      deleteAlertFatigueCustomChannel: vi.fn(),
      getAlertFatigueCorrelation: vi.fn().mockResolvedValue({
        correlation_enabled: false,
        correlation_window_seconds: 0,
        effective_window_seconds: 300,
      }),
      setAlertFatigueCorrelation: vi.fn(),
      listAlertFatigueCorrelationGroups: vi
        .fn()
        .mockResolvedValue({ groups: [], total: 0, page: 1, page_size: 50 }),
      listAlertFatigueCorrelationMembers: vi
        .fn()
        .mockResolvedValue({ group_id: 0, members: [] }),
      getAlertFatigueDependency: vi.fn().mockResolvedValue({
        dependency_suppress_enabled: false,
        dependency_lookback_seconds: 0,
        effective_lookback_seconds: 3600,
      }),
      setAlertFatigueDependency: vi.fn(),
      listAlertFatigueDependencyEdges: vi
        .fn()
        .mockResolvedValue({ edges: [], total: 0, page: 1, page_size: 50 }),
      addAlertFatigueDependencyEdge: vi.fn(),
      removeAlertFatigueDependencyEdge: vi.fn(),
    },
  };
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const NOW = new Date().toISOString();

function cfg(over: Partial<AlertFatigueConfig> = {}): AlertFatigueConfig {
  return { enabled: false, pending_review: false, ...over };
}

function signInAs(role: string) {
  vi.mocked(api.getSSODeployment).mockResolvedValue({ org: "acme" });
  vi.mocked(getSsoSession).mockResolvedValue({
    org: "acme",
    email: "a@acme.test",
    subject: "sub-1",
    mfa: false,
    role,
    issued_at: NOW,
    expires_at: NOW,
  });
}

function renderControl() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <AlertFatigueSettingsControl />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

describe("AlertFatigueSettingsControl — role gating (fail closed)", () => {
  it("shows the Enterprise upsell and reads no config on a community binary", async () => {
    renderControl();
    expect(await screen.findByTestId("enterprise-locked")).toBeTruthy();
    expect(api.getAlertFatigueConfig).not.toHaveBeenCalled();
  });

  it("shows the read-only admin notice for a signed-in viewer and reads no config", async () => {
    signInAs("viewer");
    renderControl();
    const notice = await screen.findByTestId("admin-access-notice");
    expect(notice.getAttribute("data-reason")).toBe("role");
    expect(api.getAlertFatigueConfig).not.toHaveBeenCalled();
  });
});

describe("AlertFatigueSettingsControl — moved config renders + saves (manager)", () => {
  beforeEach(() => {
    signInAs("admin");
    vi.mocked(api.getAlertFatigueConfig).mockResolvedValue(cfg());
    vi.mocked(api.setAlertFatigueConfig).mockImplementation((c) =>
      Promise.resolve(cfg(c)),
    );
    vi.mocked(api.setAlertFatigueCorrelation).mockImplementation((b) =>
      Promise.resolve({ correlation_enabled: false, correlation_window_seconds: 0, effective_window_seconds: 300, ...b }),
    );
    vi.mocked(api.setAlertFatigueDependency).mockImplementation((b) =>
      Promise.resolve({ dependency_suppress_enabled: false, dependency_lookback_seconds: 0, effective_lookback_seconds: 3600, ...b }),
    );
  });

  it("renders the fatigue-channel form, correlation, and dependency config", async () => {
    renderControl();
    expect(await screen.findByTestId("alert-fatigue-custom-channel")).toBeTruthy();
    expect(await screen.findByTestId("alert-fatigue-send-toggle")).toBeTruthy();
    expect(await screen.findByTestId("alert-fatigue-correlation")).toBeTruthy();
    expect(await screen.findByTestId("alert-fatigue-dependency")).toBeTruthy();
    // The two config cards use the plain-language headings.
    expect(await screen.findByRole("heading", { name: "Alert groups" })).toBeTruthy();
    expect(await screen.findByRole("heading", { name: "Dependencies" })).toBeTruthy();
    // The old named-default picker is gone.
    expect(screen.queryByTestId("alert-fatigue-channel-select")).toBeNull();
  });

  it("PUTs correlation_enabled=true when the correlation toggle is turned on", async () => {
    renderControl();
    const toggle = await screen.findByTestId("alert-fatigue-correlation-toggle");
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(api.setAlertFatigueCorrelation).toHaveBeenCalledWith(
        { correlation_enabled: true },
      ),
    );
  });

  it("PUTs dependency_suppress_enabled=true when the dependency toggle is turned on", async () => {
    renderControl();
    const toggle = await screen.findByTestId("alert-fatigue-dependency-toggle");
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(api.setAlertFatigueDependency).toHaveBeenCalledWith(
        { dependency_suppress_enabled: true },
      ),
    );
  });

});

describe("AlertFatigueSettingsControl — cards that hold nothing back during review", () => {
  const review = '"Review alerts before they are marked as spam" is on. Every alert is sent until you mark it as spam.';
  const groupsPaused = `No alerts are grouped while ${review} To group alerts, turn that off on the Alert fatigue page.`;
  const dependenciesPaused = `No alerts are held back here while ${review} To hold alerts back, turn that off on the Alert fatigue page.`;

  let client: QueryClient;
  const renderCards = async (config: AlertFatigueConfig, groups: boolean, dependencies: boolean) => {
    signInAs("admin");
    vi.mocked(api.getAlertFatigueConfig).mockResolvedValue(config);
    vi.mocked(api.getAlertFatigueCorrelation).mockResolvedValue({
      correlation_enabled: groups, correlation_window_seconds: 0, effective_window_seconds: 300,
    });
    vi.mocked(api.getAlertFatigueDependency).mockResolvedValue({
      dependency_suppress_enabled: dependencies, dependency_lookback_seconds: 0, effective_lookback_seconds: 3600,
    });
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client = qc;
    render(
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <AlertFatigueSettingsControl />
        </ToastProvider>
      </QueryClientProvider>,
    );
    await screen.findByTestId("alert-fatigue-correlation-toggle");
    await screen.findByTestId("alert-fatigue-dependency-toggle");
    await waitFor(() => expect(qc.getQueryData(["alert-fatigue-config"])).toEqual(config));
    return {
      groups: screen.getByTestId("alert-fatigue-correlation").textContent,
      dependencies: screen.getByTestId("alert-fatigue-dependency").textContent,
    };
  };

  afterEach(() => {
    vi.mocked(api.getAlertFatigueCorrelation).mockResolvedValue({
      correlation_enabled: false, correlation_window_seconds: 0, effective_window_seconds: 300,
    });
    vi.mocked(api.getAlertFatigueDependency).mockResolvedValue({
      dependency_suppress_enabled: false, dependency_lookback_seconds: 0, effective_lookback_seconds: 3600,
    });
  });

  it.each([
    ["both cards on", true, true],
    ["only groups on", true, false],
    ["only dependencies on", false, true],
    ["both cards off", false, false],
  ])("says so on each card that is on: %s", async (_name, groups, dependencies) => {
    const shown = await renderCards(cfg({ enabled: true, pending_review: true }), groups, dependencies);
    expect(shown.groups?.includes(groupsPaused)).toBe(groups);
    expect(shown.dependencies?.includes(dependenciesPaused)).toBe(dependencies);
    expect(groupsPaused + dependenciesPaused).not.toMatch(/[·•∙]|[a-z]_[a-z]/);
  });

  it.each([
    ["review is off", cfg({ enabled: true, pending_review: false })],
    ["alert fatigue is off", cfg({ enabled: false, pending_review: true })],
  ])("says nothing of it while %s", async (_name, config) => {
    const shown = await renderCards(config, true, true);
    expect(shown.groups).toContain("Alerts that name different AWS accounts, Regions, clusters, or Alertmanager or Grafana servers never group. Critical and high alerts never group either.");
    expect(shown.dependencies).toContain("Never holds back the cause, anything more severe, or alerts that name a different AWS account, Region, cluster, or Alertmanager or Grafana server.");
    expect(`${shown.groups}${shown.dependencies}`).not.toContain("Review alerts before");
  });

  it("sends only a changed time, and shows what somebody else changed", async () => {
    vi.mocked(api.setAlertFatigueCorrelation).mockResolvedValue({ correlation_enabled: false, correlation_window_seconds: 600, effective_window_seconds: 600 });
    vi.mocked(api.setAlertFatigueDependency).mockResolvedValue({ dependency_suppress_enabled: false, dependency_lookback_seconds: 900, effective_lookback_seconds: 900 });
    await renderCards(cfg({ enabled: true }), true, true);
    fireEvent.change(screen.getByTestId("alert-fatigue-correlation-window"), { target: { value: "600" } });
    fireEvent.click(screen.getByTestId("alert-fatigue-correlation-window-apply"));
    fireEvent.change(screen.getByTestId("alert-fatigue-dependency-lookback"), { target: { value: "900" } });
    fireEvent.click(screen.getByTestId("alert-fatigue-dependency-lookback-apply"));
    for (const id of ["alert-fatigue-correlation-toggle", "alert-fatigue-dependency-toggle"])
      await waitFor(() => expect(screen.getByTestId(id).getAttribute("aria-checked")).toBe("false"));
    expect(api.setAlertFatigueCorrelation).toHaveBeenCalledWith({ correlation_window_seconds: 600 });
    expect(api.setAlertFatigueDependency).toHaveBeenCalledWith({ dependency_lookback_seconds: 900 });
  });

  it("asks to reload when others changed a card's settings at the same time", async () => {
    vi.mocked(api.setAlertFatigueCorrelation).mockRejectedValue(new ApiError(409, "conflict"));
    vi.mocked(api.setAlertFatigueDependency).mockRejectedValue(new ApiError(409, "conflict"));
    await renderCards(cfg({ enabled: true }), false, false);
    fireEvent.click(screen.getByTestId("alert-fatigue-correlation-toggle"));
    fireEvent.click(screen.getByTestId("alert-fatigue-dependency-toggle"));
    expect(await screen.findAllByText(
      "Your change wasn't saved, because someone else changed these settings at the same time. Reload the page, then try again.",
    )).toHaveLength(2);
  });

  it("shows an error and no switch on a card whose settings can't be read, also after they were read before", async () => {
    await renderCards(cfg({ enabled: true }), true, true);
    const failed = new ApiError(503, "Versus can't read these settings.");
    vi.mocked(api.getAlertFatigueCorrelation).mockRejectedValue(failed);
    vi.mocked(api.getAlertFatigueDependency).mockRejectedValue(failed);
    await act(() => client.refetchQueries());
    for (const id of ["alert-fatigue-correlation", "alert-fatigue-dependency"]) {
      const card = within(screen.getByTestId(id));
      expect(await card.findByText("Versus can't read these settings.")).toBeTruthy();
      expect(card.getByRole("button", { name: "Retry" })).toBeTruthy();
      expect(card.queryByRole("switch")).toBeNull();
      expect(card.queryByRole("button", { name: "Apply" })).toBeNull();
    }
  });

  const again = "Ongoing alerts may be sent again, even if marked as spam.";
  it.each([
    ["groups", "alert-fatigue-correlation-toggle", "Alert groups saved", true],
    ["dependencies", "alert-fatigue-dependency-toggle", "Dependencies saved", true],
    ["groups while alert fatigue is off", "alert-fatigue-correlation-toggle", "Alert groups saved", false],
    ["dependencies while alert fatigue is off", "alert-fatigue-dependency-toggle", "Dependencies saved", false],
  ])("says what a save does to ongoing alerts: %s", async (_name, testId, title, enabled) => {
    vi.mocked(api.setAlertFatigueCorrelation).mockImplementation((b) => Promise.resolve({ correlation_enabled: false, correlation_window_seconds: 0, effective_window_seconds: 300, ...b }));
    vi.mocked(api.setAlertFatigueDependency).mockImplementation((b) => Promise.resolve({ dependency_suppress_enabled: false, dependency_lookback_seconds: 0, effective_lookback_seconds: 3600, ...b }));
    await renderCards(cfg({ enabled }), false, false);
    expect(screen.queryByText(again)).toBeNull();
    fireEvent.click(screen.getByTestId(testId));
    expect(await screen.findByText(title)).toBeTruthy();
    expect(screen.queryByText(again) !== null).toBe(enabled);
  });
});

describe("AlertFatigueSettingsControl — custom fatigue channel form", () => {
  beforeEach(() => {
    signInAs("admin");
    vi.mocked(api.getAlertFatigueConfig).mockResolvedValue(cfg());
    // Default to an UNCONFIGURED custom channel; the configured cases override
    // this explicitly (mock implementations persist across clearAllMocks).
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue({
      configured: false,
    });
    vi.mocked(api.setAlertFatigueCustomChannel).mockResolvedValue({
      configured: true,
      channel_type: "slack",
      enabled: true,
      fields: {
        token: { set: true, hint: "••ab" },
        channel_id: { set: true, hint: "C123" },
      },
    });
    vi.mocked(api.deleteAlertFatigueCustomChannel).mockResolvedValue({
      cleared: true,
    });
  });

  it("suppresses by default: shows the toggle OFF with the suppression note and no form", async () => {
    // Unconfigured channel → the toggle is OFF, the form is hidden, and the
    // suppression note explains that fatigued alerts are dropped.
    renderControl();
    const toggle = await screen.findByTestId("alert-fatigue-send-toggle");
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(screen.getByTestId("alert-fatigue-suppress-note").textContent).toContain(
      "When off, alerts marked as spam are not sent",
    );
    expect(screen.queryByTestId("alert-fatigue-custom-save")).toBeNull();
    expect(screen.queryByTestId("alert-fatigue-custom-type")).toBeNull();
  });

  it("reveals the channel form when the send toggle is turned on", async () => {
    renderControl();
    const toggle = await screen.findByTestId("alert-fatigue-send-toggle");
    expect(screen.queryByTestId("alert-fatigue-custom-type")).toBeNull();
    fireEvent.click(toggle);
    expect(await screen.findByTestId("alert-fatigue-custom-type")).toBeTruthy();
    expect(screen.getByTestId("alert-fatigue-custom-save")).toBeTruthy();
  });

  it("selects the channel type from tabs, switching the visible fields", async () => {
    renderControl();
    fireEvent.click(await screen.findByTestId("alert-fatigue-send-toggle"));

    // The type selector is a tablist of role=tab buttons (was a <select>).
    const tablist = await screen.findByTestId("alert-fatigue-custom-type");
    const tabs = tablist.querySelectorAll('[role="tab"]');
    expect(tabs.length).toBeGreaterThan(1);

    // Slack is the default active tab; its fields are shown.
    expect(screen.getByTestId("alert-fatigue-custom-field-token")).toBeTruthy();

    // Switching to Telegram swaps the fields to that type's schema.
    fireEvent.click(screen.getByRole("tab", { name: /Telegram/i }));
    expect(
      await screen.findByTestId("alert-fatigue-custom-field-bot_token"),
    ).toBeTruthy();
    expect(screen.getByTestId("alert-fatigue-custom-field-chat_id")).toBeTruthy();
    expect(
      screen.queryByTestId("alert-fatigue-custom-field-channel_id"),
    ).toBeNull();
  });

  it("renders 'Use proxy' on its own line (not in the grid) and reveals the proxy reference when checked", async () => {
    renderControl();
    fireEvent.click(await screen.findByTestId("alert-fatigue-send-toggle"));

    // Slack has no use_proxy field → no proxy toggle at all.
    await screen.findByTestId("alert-fatigue-custom-field-token");
    expect(
      screen.queryByTestId("alert-fatigue-custom-field-use_proxy"),
    ).toBeNull();

    // Telegram is proxy-capable → the toggle renders, pulled OUT of the grid.
    fireEvent.click(screen.getByRole("tab", { name: /Telegram/i }));
    const proxy = (await screen.findByTestId(
      "alert-fatigue-custom-field-use_proxy",
    )) as HTMLInputElement;
    expect(proxy.type).toBe("checkbox");

    // It lives on its own row after the field rows, not among them.
    const grid = screen.getByTestId("alert-fatigue-custom-fields");
    expect(grid.contains(screen.getByTestId("alert-fatigue-custom-field-bot_token"))).toBe(true);
    expect(grid.contains(proxy)).toBe(false);

    // Off by default → no proxy reference. Turning it on reveals the read-only
    // shared-proxy reference.
    expect(document.body.textContent).not.toContain(
      "sends through the server's shared proxy",
    );
    fireEvent.click(proxy);
    expect(proxy.checked).toBe(true);
    await waitFor(() =>
      expect(document.body.textContent).toContain(
        "sends through the server's shared proxy",
      ),
    );
  });

  it("sets a fresh custom channel with the typed fields (secret included on write)", async () => {
    renderControl();

    // Suppressed by default → open the form first.
    fireEvent.click(await screen.findByTestId("alert-fatigue-send-toggle"));

    // Slack is the default type; fill its fields.
    const token = (await screen.findByTestId(
      "alert-fatigue-custom-field-token",
    )) as HTMLInputElement;
    const channelId = screen.getByTestId(
      "alert-fatigue-custom-field-channel_id",
    ) as HTMLInputElement;
    // The secret field is masked (password), never a text input.
    expect(token.type).toBe("password");

    fireEvent.change(token, { target: { value: "xoxb-secret" } });
    fireEvent.change(channelId, { target: { value: "C999" } });
    fireEvent.click(screen.getByTestId("alert-fatigue-custom-save"));

    await waitFor(() =>
      expect(api.setAlertFatigueCustomChannel).toHaveBeenCalledWith(
        expect.objectContaining({
          channel_type: "slack",
          enabled: true,
          config: expect.objectContaining({
            token: "xoxb-secret",
            channel_id: "C999",
          }),
        }),
      ),
    );
  });

  it("masks a stored secret and does NOT wipe it when saved without a new value", async () => {
    const stored: AlertFatigueCustomChannel = {
      configured: true,
      channel_type: "slack",
      enabled: true,
      fields: {
        token: { set: true, hint: "••ab" },
        channel_id: { set: true, hint: "C123" },
      },
    };
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue(stored);
    renderControl();

    const token = (await screen.findByTestId(
      "alert-fatigue-custom-field-token",
    )) as HTMLInputElement;
    // The masked secret is NEVER rendered as a value — the input starts blank
    // and only the server hint is shown.
    expect(token.value).toBe("");
    expect(screen.getByText(/Set \(••ab\)/)).toBeTruthy();
    // The raw secret is never in the DOM.
    expect(document.body.textContent).not.toContain("xoxb");

    // Save without touching the token: the write OMITS token so the server
    // preserves the stored secret, but still sends the non-secret channel_id.
    fireEvent.click(screen.getByTestId("alert-fatigue-custom-save"));
    await waitFor(() =>
      expect(api.setAlertFatigueCustomChannel).toHaveBeenCalled(),
    );
    const body = vi.mocked(api.setAlertFatigueCustomChannel).mock.calls[0][0];
    expect(body.config.token).toBeUndefined();
    expect(body.config.channel_id).toBe("C123");
  });

  it("clears the fatigue channel when Remove is clicked", async () => {
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue({
      configured: true,
      channel_type: "slack",
      enabled: true,
      fields: {
        token: { set: true, hint: "••ab" },
        channel_id: { set: true, hint: "C123" },
      },
    });
    renderControl();

    fireEvent.click(await screen.findByTestId("alert-fatigue-custom-clear"));
    await waitFor(() =>
      expect(api.deleteAlertFatigueCustomChannel).toHaveBeenCalled(),
    );
  });

  it("stops sending (PUT enabled:false) when the send toggle is turned off on a configured channel", async () => {
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue({
      configured: true,
      channel_type: "slack",
      enabled: true,
      fields: {
        token: { set: true, hint: "••ab" },
        channel_id: { set: true, hint: "C123" },
      },
    });
    renderControl();

    const toggle = await screen.findByTestId("alert-fatigue-send-toggle");
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(api.setAlertFatigueCustomChannel).toHaveBeenCalledWith(
        expect.objectContaining({ channel_type: "slack", enabled: false }),
      ),
    );
    // Turning off preserves secrets — the disable PUT sends an empty config.
    const body = vi.mocked(api.setAlertFatigueCustomChannel).mock.calls[0][0];
    expect(body.config).toEqual({});
  });

  it("disables Save until required fields are satisfiable on a fresh channel", async () => {
    renderControl();
    // Open the form first (suppressed by default).
    fireEvent.click(await screen.findByTestId("alert-fatigue-send-toggle"));
    const save = (await screen.findByTestId(
      "alert-fatigue-custom-save",
    )) as HTMLButtonElement;
    // Fresh slack: token + channel_id required, both blank → Save disabled.
    expect(save.disabled).toBe(true);

    fireEvent.change(screen.getByTestId("alert-fatigue-custom-field-token"), {
      target: { value: "xoxb" },
    });
    fireEvent.change(
      screen.getByTestId("alert-fatigue-custom-field-channel_id"),
      { target: { value: "C1" } },
    );
    expect(save.disabled).toBe(false);
  });

  it("preserves in-progress edits across a background refetch (no re-seed)", async () => {
    const view: AlertFatigueCustomChannel = {
      configured: true,
      channel_type: "slack",
      enabled: true,
      fields: {
        token: { set: true, hint: "••ab" },
        channel_id: { set: true, hint: "C123" },
      },
    };
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue(view);

    // Own QueryClient so the test can drive a background refetch directly.
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <AlertFatigueSettingsControl />
        </ToastProvider>
      </QueryClientProvider>,
    );

    const channelId = (await screen.findByTestId(
      "alert-fatigue-custom-field-channel_id",
    )) as HTMLInputElement;
    // The form seeds channel_id from the stored hint on first load.
    expect(channelId.value).toBe("C123");

    // The operator starts typing a new channel id.
    fireEvent.change(channelId, { target: { value: "C-EDITED" } });
    expect(channelId.value).toBe("C-EDITED");

    // A background refetch (window refocus / invalidation) returns an equivalent
    // view with the SAME stored type but a fresh object identity.
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue({
      ...view,
      fields: { ...view.fields },
    });
    await qc.refetchQueries({ queryKey: ["alert-fatigue-custom-channel"] });

    // The in-progress edit survives — the form no longer re-seeds on every view.
    await waitFor(() =>
      expect(
        (
          screen.getByTestId(
            "alert-fatigue-custom-field-channel_id",
          ) as HTMLInputElement
        ).value,
      ).toBe("C-EDITED"),
    );
    // The masked-secret "Set" hint still tracks the stored view (render-driven).
    expect(screen.getByText(/Set \(••ab\)/)).toBeTruthy();
  });
});
