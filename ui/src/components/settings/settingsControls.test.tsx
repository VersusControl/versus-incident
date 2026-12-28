// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import type { ReactNode } from "react";
import { ToastProvider } from "@/components/Toast";
import { CountSettingsControl } from "@/components/CountSettingsControl";
import { SpikeSettingsControl } from "@/components/SpikeSettingsControl";
import { ReportSettingsControl } from "@/components/ReportSettingsControl";
import { ServiceHealthSettingsControl } from "@/components/ServiceHealthSettingsControl";
import { SettingsPage } from "@/pages/SettingsPage";
import { AdminPage } from "@/pages/AdminPage";
import { api, ApiError, type IncidentsConfig, type ReportSettings } from "@/lib/api";

// The Settings cards: the "Unsaved changes" cue follows the last loaded or
// saved values, only a 409 shows the conflict strip, switches stay real
// checkboxes, a failed load offers Retry, and the read-only and community
// views keep their gating.

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      getCountSettings: vi.fn(),
      updateCountSettings: vi.fn(),
      getSpikeSettings: vi.fn(),
      updateSpikeSettings: vi.fn(),
      getReportSettings: vi.fn(),
      updateReportSettings: vi.fn(),
      capabilities: vi.fn(),
      getServiceHealthSettings: vi.fn(),
      updateServiceHealthSettings: vi.fn(),
      getIncidentsConfig: vi.fn(),
    },
  };
});

// The top bar reads the incident count and session; these tests are about
// the section body, so it renders nothing here.
vi.mock("@/components/TopBar", () => ({ TopBar: () => null }));

const role = vi.hoisted(() => ({ enterprise: false, isAdmin: false, hasSession: false, loading: false }));
vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({ ...role, org: null, role: null, session: {} }),
}));

afterEach(cleanup);

function wrap(node: ReactNode, path = "/") {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <MemoryRouter initialEntries={[path]}>
      <QueryClientProvider client={qc}>
        <ToastProvider>{node}</ToastProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

const cue = () => screen.queryByText("Unsaved changes");

function report(over: Partial<ReportSettings> = {}): ReportSettings {
  return {
    enable: true,
    title: "Incident report",
    default_channel: "",
    include_chart: true,
    rate_per_minute: 0,
    default_window: "24h",
    schedule_enabled: false,
    send_time: "09:00",
    timezone: "UTC",
    ...over,
  };
}

beforeEach(() => {
  vi.clearAllMocks();
  Object.assign(role, { enterprise: false, isAdmin: false, hasSession: false, loading: false });
  vi.mocked(api.getCountSettings).mockResolvedValue({ window: "7d" });
  vi.mocked(api.updateCountSettings).mockImplementation((s) => Promise.resolve(s));
  vi.mocked(api.getSpikeSettings).mockResolvedValue({ baseline_mode: "default" });
  vi.mocked(api.updateSpikeSettings).mockImplementation((s) => Promise.resolve(s));
  vi.mocked(api.getReportSettings).mockResolvedValue(report());
  vi.mocked(api.updateReportSettings).mockImplementation((s) => Promise.resolve(s));
  vi.mocked(api.capabilities).mockResolvedValue({ search: false });
  vi.mocked(api.getServiceHealthSettings).mockResolvedValue({ interval_seconds: 60, window_seconds: 300, revision: 4 });
  vi.mocked(api.updateServiceHealthSettings).mockImplementation((s) =>
    Promise.resolve({ ...s, revision: (s.revision ?? 0) + 1 }),
  );
});

describe("Unsaved changes cue", () => {
  it("count window: shows after an edit, clears after a save, returns after another edit", async () => {
    wrap(<CountSettingsControl />);
    const select = (await screen.findByLabelText(/count incidents from/i)) as HTMLSelectElement;
    expect(cue()).toBeNull();
    fireEvent.change(select, { target: { value: "30d" } });
    expect(cue()).toBeTruthy();
    fireEvent.change(select, { target: { value: "7d" } });
    expect(cue()).toBeNull();
    fireEvent.change(select, { target: { value: "90d" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(cue()).toBeNull());
    expect(select.value).toBe("90d");
    fireEvent.change(select, { target: { value: "7d" } });
    expect(cue()).toBeTruthy();
  });

  it("count window: the cue stays when the save fails", async () => {
    vi.mocked(api.updateCountSettings).mockRejectedValue(new ApiError(500, "boom"));
    wrap(<CountSettingsControl />);
    fireEvent.change(await screen.findByLabelText(/count incidents from/i), { target: { value: "30d" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Couldn't save the count window")).toBeTruthy();
    expect(cue()).toBeTruthy();
  });

  it("spike baseline: clears after a save", async () => {
    wrap(<SpikeSettingsControl />);
    fireEvent.change(await screen.findByLabelText("Compare log volume with"), { target: { value: "average" } });
    expect(cue()).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateSpikeSettings).toHaveBeenCalledWith({ baseline_mode: "average" }));
    await waitFor(() => expect(cue()).toBeNull());
  });

  it("incident report: a switch edit shows the cue and a save clears it", async () => {
    wrap(<ReportSettingsControl />);
    const charts = (await screen.findByLabelText("Include charts")) as HTMLInputElement;
    fireEvent.click(charts);
    expect(cue()).toBeTruthy();
    fireEvent.click(screen.getByTestId("report-settings-save"));
    await waitFor(() =>
      expect(vi.mocked(api.updateReportSettings).mock.calls[0][0]).toMatchObject({ include_chart: false }),
    );
    await waitFor(() => expect(cue()).toBeNull());
  });

  it("service health: clears after a save, and after a 409 reload", async () => {
    wrap(<ServiceHealthSettingsControl />);
    const [interval] = await screen.findAllByRole("spinbutton");
    fireEvent.change(interval, { target: { value: "90" } });
    expect(cue()).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(cue()).toBeNull());
    // Save stays disabled until the next change, as before.
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);

    vi.mocked(api.updateServiceHealthSettings).mockRejectedValueOnce(new ApiError(409, "conflict"));
    vi.mocked(api.getServiceHealthSettings).mockResolvedValue({ interval_seconds: 120, window_seconds: 600, revision: 9 });
    fireEvent.change(screen.getAllByRole("spinbutton")[0], { target: { value: "100" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const strip = await screen.findByTestId("settings-conflict");
    expect(cue()).toBeTruthy();
    fireEvent.click(within(strip).getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(screen.queryByTestId("settings-conflict")).toBeNull());
    expect(cue()).toBeNull();
    expect((screen.getAllByRole("spinbutton")[0] as HTMLInputElement).value).toBe("120");
  });
});

describe("Save response is the new baseline", () => {
  // The server may store something other than what was sent (it normalizes,
  // or keeps the stored value). The cached query then stays equal to the old
  // value, so only the explicit reset from the save response puts the stored
  // value back in the field and clears the cue.
  it("count window: the field shows what the server kept and the cue clears", async () => {
    vi.mocked(api.updateCountSettings).mockResolvedValue({ window: "7d" });
    wrap(<CountSettingsControl />);
    const select = (await screen.findByLabelText(/count incidents from/i)) as HTMLSelectElement;
    fireEvent.change(select, { target: { value: "30d" } });
    expect(cue()).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateCountSettings).toHaveBeenCalledWith({ window: "30d" }));
    await waitFor(() => expect(select.value).toBe("7d"));
    expect(cue()).toBeNull();
  });

  it("spike baseline: the field shows what the server kept and the cue clears", async () => {
    vi.mocked(api.updateSpikeSettings).mockResolvedValue({ baseline_mode: "default" });
    wrap(<SpikeSettingsControl />);
    const select = (await screen.findByLabelText("Compare log volume with")) as HTMLSelectElement;
    fireEvent.change(select, { target: { value: "average" } });
    expect(cue()).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateSpikeSettings).toHaveBeenCalledWith({ baseline_mode: "average" }));
    await waitFor(() => expect(select.value).toBe("default"));
    expect(cue()).toBeNull();
  });

  it("incident report: the switch shows what the server kept and the cue clears", async () => {
    vi.mocked(api.updateReportSettings).mockResolvedValue(report());
    wrap(<ReportSettingsControl />);
    const charts = (await screen.findByLabelText("Include charts")) as HTMLInputElement;
    fireEvent.click(charts);
    expect(charts.checked).toBe(false);
    expect(cue()).toBeTruthy();
    fireEvent.click(screen.getByTestId("report-settings-save"));
    await waitFor(() =>
      expect(vi.mocked(api.updateReportSettings).mock.calls[0][0]).toMatchObject({ include_chart: false }),
    );
    await waitFor(() => expect(charts.checked).toBe(true));
    expect(cue()).toBeNull();
  });
});

describe("Reload after a 409", () => {
  // The reload returns the same values that are cached, so only the explicit
  // reset puts them back in the form and clears the cue.
  it("replaces the edit and clears the cue when the stored values did not change", async () => {
    vi.mocked(api.updateServiceHealthSettings).mockRejectedValueOnce(new ApiError(409, "conflict"));
    wrap(<ServiceHealthSettingsControl />);
    const [interval] = await screen.findAllByRole("spinbutton");
    fireEvent.change(interval, { target: { value: "100" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const strip = await screen.findByTestId("settings-conflict");
    fireEvent.click(within(strip).getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(screen.queryByTestId("settings-conflict")).toBeNull());
    expect(api.getServiceHealthSettings).toHaveBeenCalledTimes(2);
    expect((screen.getAllByRole("spinbutton")[0] as HTMLInputElement).value).toBe("60");
    expect(cue()).toBeNull();
  });
});

describe("Conflict strip", () => {
  it("shows for a 409 and not for a 500", async () => {
    vi.mocked(api.updateServiceHealthSettings).mockRejectedValueOnce(new ApiError(409, "conflict"));
    wrap(<ServiceHealthSettingsControl />);
    fireEvent.change((await screen.findAllByRole("spinbutton"))[0], { target: { value: "90" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByTestId("settings-conflict")).textContent).toContain("Changed in another session.");
    cleanup();

    vi.mocked(api.updateServiceHealthSettings).mockRejectedValueOnce(new ApiError(500, "storage down"));
    wrap(<ServiceHealthSettingsControl />);
    fireEvent.change((await screen.findAllByRole("spinbutton"))[0], { target: { value: "90" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByRole("alert")).textContent).toContain("Storage down");
    expect(screen.queryByTestId("settings-conflict")).toBeNull();
  });

  it("is not shown where the API has no 409; the error toast stays", async () => {
    vi.mocked(api.updateCountSettings).mockRejectedValue(new ApiError(409, "conflict"));
    wrap(<CountSettingsControl />);
    fireEvent.change(await screen.findByLabelText(/count incidents from/i), { target: { value: "30d" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Couldn't save the count window")).toBeTruthy();
    expect(screen.queryByTestId("settings-conflict")).toBeNull();
  });
});

describe("Switches", () => {
  it("are checkboxes with the switch role, so .checked and the state are read", async () => {
    wrap(<ReportSettingsControl />);
    const schedule = (await screen.findByTestId("report-schedule-enabled")) as HTMLInputElement;
    expect(schedule.type).toBe("checkbox");
    expect(schedule.getAttribute("role")).toBe("switch");
    expect(screen.getByRole("switch", { name: "Daily delivery" })).toBe(schedule);
    expect(schedule.checked).toBe(false);
    expect((screen.getByLabelText("Send time") as HTMLInputElement).disabled).toBe(true);
    fireEvent.click(schedule);
    expect(schedule.checked).toBe(true);
    expect((screen.getByLabelText("Send time") as HTMLInputElement).disabled).toBe(false);
    expect((screen.getByRole("group", { name: "Time zone" }) as HTMLFieldSetElement).disabled).toBe(false);
    expect(screen.getAllByRole("switch").map((s) => s.getAttribute("aria-checked") ?? String((s as HTMLInputElement).checked)))
      .toEqual(["true", "true", "true"]);
  });
});

describe("Incident report load", () => {
  it("shows Retry on a failed load and the form after a retry", async () => {
    vi.mocked(api.getReportSettings).mockRejectedValueOnce(new ApiError(503, "Request failed with status 503"));
    wrap(<ReportSettingsControl />);
    expect(await screen.findByText("Couldn't load report settings")).toBeTruthy();
    expect(screen.queryByRole("status", { name: "Loading incident report" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByTestId("report-title")).toBeTruthy();
  });

  it("shows the skeleton, then the loaded values", async () => {
    let resolve: (v: ReportSettings) => void = () => {};
    vi.mocked(api.getReportSettings).mockReturnValue(new Promise((r) => { resolve = r; }));
    wrap(<ReportSettingsControl />);
    expect(screen.getByRole("status", { name: "Loading incident report" })).toBeTruthy();
    resolve(report({ title: "Weekly" }));
    expect(((await screen.findByTestId("report-title")) as HTMLInputElement).value).toBe("Weekly");
    expect(screen.queryByRole("status", { name: "Loading incident report" })).toBeNull();
    expect((screen.getByTestId("report-settings-save") as HTMLButtonElement).disabled).toBe(false);
  });
});

describe("Gating", () => {
  it("a non-admin on Enterprise sees values, a Read only pill and the notice, no fields", async () => {
    Object.assign(role, { enterprise: true, hasSession: true, isAdmin: false });
    wrap(<ServiceHealthSettingsControl />);
    expect(await screen.findByText("60 seconds")).toBeTruthy();
    expect(screen.getByText("Read only")).toBeTruthy();
    expect(screen.getByTestId("admin-access-notice").getAttribute("data-reason")).toBe("role");
    expect(screen.queryByRole("spinbutton")).toBeNull();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("the community build shows the Enterprise lock on /admin, not an error", async () => {
    Object.assign(role, { enterprise: false, loading: false });
    wrap(<AdminPage />, "/admin");
    expect(await screen.findByTestId("enterprise-locked")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    const nav = screen.getByRole("navigation", { name: "Admin sections" });
    expect(within(nav).getAllByLabelText("Enterprise")).toHaveLength(6);
    // The top bar says Enterprise once; the section header carries no pill.
    expect(screen.getByRole("heading", { level: 2, name: "Agent mode" })).toBeTruthy();
    expect(screen.queryByText("Enterprise", { selector: ".pill" })).toBeNull();
  });
});

describe("Read-only section frame", () => {
  const incidents: IncidentsConfig = {
    name: "versus",
    host: "0.0.0.0",
    port: 3000,
    public_host: "",
    alert: { debug_body: false, channels: [] },
    queue: { enable: false, debug_body: false, providers: [] },
    oncall: {
      enable: false,
      initialized_only: false,
      wait_minutes: 3,
      provider: "",
      aws_incident_manager: { response_plan_arn: "", other_response_plan_keys: [] },
      pagerduty: { routing_key: "set", other_routing_keys: ["platform"] },
      servicenow: { instance_url: "", username: "", table: "incident", other_instance_keys: [] },
      incident_io: { api_key: "", alert_source_config_id: "", other_alert_source_config_keys: [] },
    },
    storage: { type: "file", file: { max_incidents: 100 } },
  };

  it("puts the YAML footnote after the last card and keeps the header pill", async () => {
    vi.mocked(api.getIncidentsConfig).mockResolvedValue(incidents);
    wrap(<SettingsPage />, "/settings?section=oncall");
    await screen.findByRole("region", { name: "PagerDuty" });
    const cards = screen.getAllByRole("region");
    const section = screen.getByRole("region", { name: "On-call" });
    expect(within(section).getByText("Set in the config file")).toBeTruthy();
    const footnote = within(section).getByText("config/config.yaml");
    const last = cards[cards.length - 1];
    expect(last.compareDocumentPosition(footnote) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByRole("link", { name: /Configuration reference/ })).toBeTruthy();
    // A secret shows only that it is set.
    const pagerduty = screen.getByRole("region", { name: "PagerDuty" });
    expect(within(pagerduty).getByText("Configured")).toBeTruthy();
    expect(within(pagerduty).queryByText("set")).toBeNull();
  });

  it("has no footnote on an editable section", async () => {
    wrap(<SettingsPage />, "/settings?section=count-window");
    await screen.findByLabelText(/count incidents from/i);
    expect(screen.queryByText("config/config.yaml")).toBeNull();
    expect(screen.queryByText("Set in the config file")).toBeNull();
  });
});
