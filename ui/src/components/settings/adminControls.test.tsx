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
  ["Agent mode", AgentModeControl, () => [api.getAgentMode]],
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
    Promise.resolve({
      correlation_enabled: true,
      correlation_window_seconds: 300,
      effective_window_seconds: body.correlation_window_seconds ?? 300,
      ...body,
    }),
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

it("the AI provider card says Detect does not depend on AI", async () => {
  vi.mocked(api.getAISettings).mockResolvedValue({ enabled: false, provider: "openai", base_url: "", base_url_inherited: false, key_set: false, last4: "", source: "yaml" } as never);
  wrap(AgentAISettingsControl);
  expect(await screen.findByText("Detect works with or without AI")).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/requires AI|needs AI/i);
});

it.each([true, false])("the API key hint mentions a current key only when one is saved (saved: %s)", async (saved) => {
  vi.mocked(api.getAISettings).mockResolvedValue({ enabled: true, provider: "openai", base_url: "", base_url_inherited: false, key_set: saved, last4: saved ? "ab12" : "", source: "override" } as never);
  wrap(AgentAISettingsControl);
  const key = await screen.findByLabelText("API key");
  const hint = "Leave blank to keep the current key";
  expect(screen.queryByText(hint) !== null).toBe(saved);
  expect(screen.getByLabelText("Enable AI")).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/\borg\b/i);
  // A new provider needs its own key, so the saved one can't be kept.
  fireEvent.change(screen.getByRole("combobox", { name: "Provider" }), { target: { value: "gemini" } });
  expect(screen.getByText("Required for gemini")).toBeTruthy();
  fireEvent.change(key, { target: { value: "new-key" } });
  expect(screen.queryByText(hint)).toBeNull();
});

const configFileAI = { enabled: true, provider: "", base_url: "", base_url_inherited: true, yaml_base_url: "", key_set: false, last4: "", yaml_enabled: true, yaml_provider: "openai", yaml_usable: false, source: "yaml" as const };

it("turns AI off when the key is only in the config file, without asking for a key", async () => {
  vi.mocked(api.getAISettings).mockResolvedValue(configFileAI);
  const save = vi.spyOn(api, "setAISettings").mockResolvedValue({ ...configFileAI, enabled: false, source: "override" });
  wrap(AgentAISettingsControl);
  fireEvent.click(await screen.findByLabelText("Enable AI"));
  expect(screen.getByText("When off, Versus sends nothing to the AI provider, including for chat and runbook search.")).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/required|enter a|new API key/i);
  expect(screen.queryByText("With AI off, saving keeps the current provider and key.")).toBeNull();
  const button = screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
  expect(button.disabled).toBe(false);
  fireEvent.click(button);
  await waitFor(() => expect(save).toHaveBeenCalledWith(false, "", "", undefined));
});

it("with AI off, says a new provider without a key is not saved, and shows the one in use after saving", async () => {
  const off = { ...configFileAI, enabled: false, provider: "openai", key_set: true, last4: "ab12", source: "override" as const };
  vi.mocked(api.getAISettings).mockResolvedValue(off);
  vi.spyOn(api, "setAISettings").mockResolvedValue(off);
  wrap(AgentAISettingsControl);
  const provider = await screen.findByRole("combobox", { name: "Provider" }) as HTMLSelectElement;
  fireEvent.change(provider, { target: { value: "gemini" } });
  expect(screen.getByText("With AI off, saving keeps the current provider and key.")).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/required|enter a/i);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(provider.value).toBe("openai"));
});

it("shows the error, not the form, when the saved AI settings can't be read", async () => {
  vi.mocked(api.getAISettings).mockRejectedValue(new ApiError(503, "The AI settings could not be read from the storage, so nothing was changed. AI stays off until they can be read. Try again in a moment.", { code: "settings_unreadable" }));
  wrap(AgentAISettingsControl);
  expect(await screen.findByText("The AI settings could not be read from the storage, so nothing was changed. AI stays off until they can be read. Try again in a moment.")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  expect(screen.queryByLabelText("Enable AI")).toBeNull();
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
});

const fileAI = { ...configFileAI, yaml_provider: "deepseek", yaml_usable: true };

it("turns AI on again with the config file's AI, without asking for a key", async () => {
  vi.mocked(api.getAISettings).mockResolvedValue({ ...fileAI, enabled: false, source: "override" });
  const save = vi.spyOn(api, "setAISettings").mockResolvedValue({ ...fileAI, source: "override" });
  wrap(AgentAISettingsControl);
  fireEvent.click(await screen.findByLabelText("Enable AI"));
  expect((screen.getByRole("combobox", { name: "Provider" }) as HTMLSelectElement).value).toBe("deepseek");
  expect(screen.getByText("From the config file")).toBeTruthy();
  expect(screen.getByText("Leave blank to use the AI in the config file")).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/required|enter a|new API key/i);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(save).toHaveBeenCalledWith(true, "", "", undefined));
});

it("says that damaged settings can't be used and saves them again", async () => {
  const damaged = { ...fileAI, yaml_usable: false, yaml_provider: "openai", enabled: false, source: "override" as const, problem: "damaged" as const };
  vi.mocked(api.getAISettings).mockResolvedValue(damaged);
  const save = vi.spyOn(api, "setAISettings").mockResolvedValue({ ...damaged, problem: undefined, provider: "gemini" });
  wrap(AgentAISettingsControl);
  expect(await screen.findByText("The saved AI settings can't be used, so AI is off. Enter them again and save to repair them.")).toBeTruthy();
  expect(document.body.textContent).not.toContain("damaged");
  fireEvent.change(screen.getByRole("combobox", { name: "Provider" }), { target: { value: "gemini" } });
  expect(screen.queryByText("With AI off, saving keeps the current provider and key.")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(save).toHaveBeenCalledWith(false, "gemini", "", ""));
});

it("asks for the key at its field when the server can't use the saved one", async () => {
  const saved = { ...fileAI, yaml_usable: false, provider: "openai", key_set: true, last4: "ab12", source: "override" as const };
  vi.mocked(api.getAISettings).mockResolvedValue(saved);
  vi.spyOn(api, "setAISettings").mockRejectedValue(new ApiError(422, "a new API key is required", { code: "provider_key_required" }));
  wrap(AgentAISettingsControl);
  fireEvent.click(await screen.findByRole("button", { name: "Save" }));
  expect(await screen.findByText("The saved key can't be used here. Enter the API key for this provider, then save.")).toBeTruthy();
  const key = screen.getByLabelText("API key");
  expect(key.getAttribute("aria-invalid")).toBe("true");
  fireEvent.change(key, { target: { value: "sk-test" } });
  expect(key.getAttribute("aria-invalid")).toBeNull();
});

describe("a key that can't be used", () => {
  const text = "AI is off, because the saved API key can't be read. Enter the API key again and save.";
  const broken = { ...fileAI, yaml_usable: false, enabled: false, provider: "openai", key_set: true, last4: "ab12", source: "override" as const };

  it.each(["key_other_provider", "key_other_address", "key_unreadable", "key_missing", "key_from_a_newer_server"])("%s shows the server's sentence at the key field, and a new key turns AI on", async (problem) => {
    vi.mocked(api.getAISettings).mockResolvedValue({ ...broken, problem, problem_text: text });
    const save = vi.spyOn(api, "setAISettings").mockResolvedValue({ ...broken, enabled: true });
    wrap(AgentAISettingsControl);
    const sentence = await screen.findByText(text);
    const key = screen.getByLabelText("API key");
    expect(key.getAttribute("aria-describedby")).toBe(sentence.id);
    expect(document.body.textContent).not.toContain(problem);
    expect(screen.queryByText("Leave blank to keep the current key")).toBeNull();
    expect(screen.queryByText(/Enter them again/)).toBeNull();
    fireEvent.change(key, { target: { value: "sk-new" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(true, "openai", "sk-new", ""));
    expect(await screen.findByText("AI settings saved")).toBeTruthy();
  });

  it("shows a general sentence for an unknown problem without a text", async () => {
    vi.mocked(api.getAISettings).mockResolvedValue({ ...broken, problem: "key_expired" });
    wrap(AgentAISettingsControl);
    expect(await screen.findByText("The saved AI settings can't be used, so AI is off. Enter them again and save to repair them.")).toBeTruthy();
    expect(document.body.textContent).not.toContain("key_expired");
  });

  it("does not report success when AI stays off after a save", async () => {
    const saved = { ...broken, problem: "key_unreadable", problem_text: text };
    vi.mocked(api.getAISettings).mockResolvedValue(saved);
    vi.spyOn(api, "setAISettings").mockResolvedValue(saved);
    wrap(AgentAISettingsControl);
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    expect(await screen.findByText("Settings saved, but AI is still off")).toBeTruthy();
    expect(screen.queryByText("AI settings saved")).toBeNull();
  });
});

describe("a secret the server asks for again", () => {
  it.each(["client_secret_required", "password_required"])("Identity providers: %s shows at the secret field and keeps the form", async (code) => {
    const refusal = "You changed the issuer. Enter the client secret again, so the saved one is not sent to another provider.";
    vi.mocked(api.setSSOConnection).mockRejectedValue(new ApiError(422, refusal, { code }));
    wrap(AgentSSOConnectionsControl);
    fireEvent.click(await screen.findByRole("button", { name: "Edit Google Workspace" }));
    fireEvent.change(screen.getByLabelText("Client ID"), { target: { value: "new-client" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const sentence = await screen.findByText(refusal);
    const secret = screen.getByLabelText("Client secret");
    expect(secret.getAttribute("aria-describedby")).toBe(sentence.id);
    expect((screen.getByLabelText("Client ID") as HTMLInputElement).value).toBe("new-client");
    expect(screen.queryByText("Couldn't save identity provider")).toBeNull();
    fireEvent.change(secret, { target: { value: "s" } });
    expect(screen.queryByText(refusal)).toBeNull();
  });

  it("Alert fatigue: the refusal shows at the password field and keeps the form", async () => {
    const refusal = "You changed the SMTP server or port. Enter the password again, so the saved one is not sent to another server.";
    const field = (hint: string) => ({ set: true, hint });
    vi.mocked(api.getAlertFatigueCustomChannel).mockResolvedValue({ configured: true, enabled: true, channel_type: "email", fields: { smtp_host: field("old.example.com"), smtp_port: field("587"), username: field("••••"), password: field("••••"), to: field("ops@example.com") } } as never);
    vi.spyOn(api, "setAlertFatigueCustomChannel").mockRejectedValue(new ApiError(422, refusal, { code: "password_required", missing: ["password"] }));
    wrap(AlertFatigueSettingsControl);
    const host = await screen.findByTestId("alert-fatigue-custom-field-smtp_host") as HTMLInputElement;
    fireEvent.change(host, { target: { value: "new.example.com" } });
    fireEvent.click(screen.getByTestId("alert-fatigue-custom-save"));
    const sentence = await screen.findByText(refusal);
    const password = screen.getByTestId("alert-fatigue-custom-field-password");
    expect(password.getAttribute("aria-describedby")).toBe(sentence.id);
    expect(host.value).toBe("new.example.com");
    expect(screen.queryByText("Couldn't update fatigue channel")).toBeNull();
    fireEvent.change(password, { target: { value: "s" } });
    expect(screen.queryByText(refusal)).toBeNull();
  });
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

  it("Login enforcement: names the identity provider in full", async () => {
    wrap(AgentSSOConnectionsControl);
    await screen.findByText("Enforce single sign-on (SSO)");
    expect(document.body.textContent).toContain("People must sign in through your identity provider");
    expect(document.body.textContent).not.toMatch(/\bIdP\b/);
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
      expect(api.setAlertFatigueCorrelation).toHaveBeenCalledWith({ correlation_window_seconds: 600 }),
    );
    await waitFor(() => expect(within(card).queryByText("Unsaved changes")).toBeNull());
  });

  it("Alert fatigue: the correlation toggle is a switch named by its row, with its state in aria-checked", async () => {
    wrap(AlertFatigueSettingsControl);
    const toggle = await screen.findByRole("switch", { name: "Group alerts by service" });
    expect(toggle).toBe(screen.getByTestId("alert-fatigue-correlation-toggle"));
    expect(toggle.tagName).toBe("BUTTON");
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(toggle);
    await waitFor(() =>
      expect(api.setAlertFatigueCorrelation).toHaveBeenCalledWith({ correlation_enabled: false }),
    );
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Group alerts by service" }).getAttribute("aria-checked")).toBe("false"),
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
    expect(api.setAlertFatigueCorrelation).toHaveBeenLastCalledWith({ correlation_enabled: true });
  });

  it("Alert fatigue: an error loading the cards stays in its card", async () => {
    vi.mocked(api.getAlertFatigueCorrelation).mockRejectedValue(new ApiError(500, "correlation down"));
    wrap(AlertFatigueSettingsControl);
    const card = await screen.findByTestId("alert-fatigue-correlation");
    expect(await within(card).findByText("Correlation down")).toBeTruthy();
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

describe("AI provider without a license", () => {
  const config = (ai: object) => vi.spyOn(api, "getAgentConfig").mockResolvedValue({ enable: true, ai } as never);
  beforeEach(() => { Object.assign(role, { enterprise: false, isAdmin: false, hasSession: false }); });

  it("turns on AI that an admin had turned off", async () => {
    const read = config({ enable: false, can_turn_on: true, how_to_turn_on: "AI is off, because an admin turned it off. Turn it on in Admin > AI provider." });
    const save = vi.spyOn(api, "setAISettings").mockImplementation(async () => { config({ enable: true }); return { enabled: true } as never; });
    wrap(AgentAISettingsControl);
    const button = await screen.findByRole("button", { name: "Turn on AI" });
    expect(screen.getByText("AI is off, because an admin turned it off. Turning it on uses the provider and key in the config file.")).toBeTruthy();
    fireEvent.click(button);
    expect(await screen.findByText("AI is on")).toBeTruthy();
    expect(save).toHaveBeenCalledWith(true);
    await waitFor(() => expect(screen.queryByRole("button", { name: "Turn on AI" })).toBeNull());
    expect(read).toHaveBeenCalled();
    expect(api.getAISettings).not.toHaveBeenCalled();
  });

  it("says so when the config file's AI doesn't work either, or the server refuses", async () => {
    config({ enable: false, can_turn_on: true, how_to_turn_on: "AI is off, because its saved settings are damaged. Turn it on in Admin > AI provider." });
    const save = vi.spyOn(api, "setAISettings").mockResolvedValueOnce({ enabled: false } as never).mockRejectedValueOnce(new ApiError(503, "The saved AI settings could not be read."));
    wrap(AgentAISettingsControl);
    fireEvent.click(await screen.findByRole("button", { name: "Turn on AI" }));
    expect((await screen.findByRole("alert")).textContent).toBe("AI is still off. AI is off, because its saved settings are damaged. Turning it on uses the provider and key in the config file.");
    expect(screen.queryByText("AI is on")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Turn on AI" }));
    expect(await screen.findByText("Couldn't turn on AI")).toBeTruthy();
    expect(save).toHaveBeenCalledTimes(2);
  });

  it("shows the new reason when AI stays off and nothing is left to turn on here", async () => {
    config({ enable: false, can_turn_on: true });
    vi.spyOn(api, "setAISettings").mockImplementation(async () => { config({ enable: false, can_turn_on: false, how_to_turn_on: "AI is off, because the config file has no API key." }); return { enabled: false } as never; });
    wrap(AgentAISettingsControl);
    fireEvent.click(await screen.findByRole("button", { name: "Turn on AI" }));
    expect(await screen.findByText("AI is still off. AI is off, because the config file has no API key.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Turn on AI" })).toBeNull();
  });

  it("says why AI is off and what to set when it can't be turned on here", async () => {
    const why = "AI is off, because an admin turned it off. The config file has no API key either. Set agent.ai.api_key in config.yaml, then restart Versus.";
    config({ enable: false, can_turn_on: false, how_to_turn_on: why });
    wrap(AgentAISettingsControl);
    expect(await screen.findByText(why)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Turn on AI" })).toBeNull();
    expect(screen.getByText("AI settings are an Enterprise capability")).toBeTruthy();
  });

  it.each([[{ enable: false }], [{ enable: true, can_turn_on: true }]])("offers no button for %o", async (ai) => {
    config(ai);
    wrap(AgentAISettingsControl);
    expect(await screen.findByText("AI settings are an Enterprise capability")).toBeTruthy();
    await waitFor(() => expect(api.getAgentConfig).toHaveBeenCalled());
    expect(screen.queryByRole("button", { name: "Turn on AI" })).toBeNull();
  });
});
