// @vitest-environment jsdom
import { describe, it, expect, afterEach, vi } from "vitest";
import {
  render,
  screen,
  cleanup,
  fireEvent,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ToastProvider } from "@/components/Toast";
import { AgentChannelsSettingsControl } from "@/components/AgentChannelsSettingsControl";
import type { ChannelSettingsMap, ChannelSettingsView } from "@/lib/api";
import { CHANNELS } from "@/lib/agentChannels";

// Gate the control straight to the admin controls so the channel cards render.
vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({
    org: "acme",
    enterprise: true,
    role: "admin",
    isAdmin: true,
    hasSession: true,
    loading: false,
    session: {},
  }),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      getChannelSettings: vi.fn(),
      setChannelSettings: vi.fn(),
    },
  };
});

import { api, ApiError } from "@/lib/api";

const view = (enabled: boolean): ChannelSettingsView => ({
  enabled,
  configured: false,
  source: "yaml",
  yaml_enabled: enabled,
  fields: {},
});

const channelMap = (slackEnabled: boolean): ChannelSettingsMap =>
  Object.fromEntries(
    CHANNELS.map((c) => [c, view(c === "slack" ? slackEnabled : false)]),
  );

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function renderControl() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <AgentChannelsSettingsControl />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

describe("AgentChannelsSettingsControl — prominent enable toggle", () => {
  it("renders the enable switch and reflects the loaded OFF state", async () => {
    vi.mocked(api.getChannelSettings).mockResolvedValue(channelMap(false));
    renderControl();

    const toggle = await screen.findByTestId("channel-enable-toggle-slack");
    expect(toggle.getAttribute("role")).toBe("switch");
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(
      screen.getByTestId("channel-enable-state-slack").textContent,
    ).toBe("Disabled");
  });

  it("reflects the loaded ON state", async () => {
    vi.mocked(api.getChannelSettings).mockResolvedValue(channelMap(true));
    renderControl();

    const toggle = await screen.findByTestId("channel-enable-toggle-slack");
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    expect(
      screen.getByTestId("channel-enable-state-slack").textContent,
    ).toBe("Enabled");
  });

  it("toggles state on click and saves the new enable value", async () => {
    vi.mocked(api.getChannelSettings).mockResolvedValue(channelMap(false));
    vi.mocked(api.setChannelSettings).mockResolvedValue(channelMap(true));
    renderControl();

    const toggle = await screen.findByTestId("channel-enable-toggle-slack");
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    expect(
      screen.getByTestId("channel-enable-state-slack").textContent,
    ).toBe("Enabled");

    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(api.setChannelSettings).toHaveBeenCalledWith(
        "slack",
        expect.objectContaining({ enable: true }),
      ),
    );
  });

  it("names the channel card by the channel and holds its Save", async () => {
    vi.mocked(api.getChannelSettings).mockResolvedValue(channelMap(false));
    renderControl();
    const card = await screen.findByRole("region", { name: "Slack", exact: true });
    expect(card.tagName).toBe("SECTION");
    expect(card.getAttribute("data-testid")).toBe("channel-card-slack");
    expect(within(card).getByTestId("channel-enable-toggle-slack")).toBeTruthy();
    expect(within(card).getByRole("button", { name: "Save" })).toBeTruthy();
  });
});

describe("SMTP password after a mail server change", () => {
  const email = (passwordSet: boolean): ChannelSettingsMap => ({
    ...channelMap(false),
    email: {
      enabled: true, configured: true, source: "override", yaml_enabled: false,
      fields: { smtp_host: { set: true, hint: "smtp.example.com" }, smtp_port: { set: true, hint: "587" }, username: { set: true, hint: "" }, password: { set: passwordSet, hint: "" } },
    },
  });
  const openEmail = async (passwordSet = true) => {
    vi.mocked(api.getChannelSettings).mockResolvedValue(email(passwordSet));
    renderControl();
    fireEvent.click(await screen.findByRole("tab", { name: /Email/ }));
  };
  const why = "Enter the password again, because the mail server changed.";
  const save = () => screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;

  it.each([["SMTP host", "mail.example.org", "smtp.example.com"], ["SMTP port", "465", "587"]])("asks for it as soon as the %s changes", async (label, next, before) => {
    await openEmail();
    expect(screen.queryByText(why)).toBeNull();
    fireEvent.change(screen.getByLabelText(label), { target: { value: next } });
    expect(screen.getByText(why)).toBeTruthy();
    expect(screen.getByLabelText("SMTP password").getAttribute("aria-invalid")).toBe("true");
    expect(save().disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("SMTP password"), { target: { value: "secret" } });
    expect(screen.queryByText(why)).toBeNull();
    expect(save().disabled).toBe(false);
    fireEvent.change(screen.getByLabelText("SMTP password"), { target: { value: "" } });
    fireEvent.change(screen.getByLabelText(label), { target: { value: before } });
    expect(screen.queryByText(why)).toBeNull();
  });

  it("does not ask when no password is saved", async () => {
    await openEmail(false);
    fireEvent.change(screen.getByLabelText("SMTP host"), { target: { value: "mail.example.org" } });
    expect(screen.queryByText(why)).toBeNull();
    expect(save().disabled).toBe(false);
  });

  it("shows the server's refusal at the password field", async () => {
    const refusal = "You changed the SMTP server or port. Enter the password again, so the saved one is not sent to another server.";
    vi.mocked(api.setChannelSettings).mockRejectedValue(new ApiError(422, refusal, { code: "password_required" }));
    await openEmail();
    fireEvent.click(save());
    const shown = await screen.findAllByText(refusal);
    expect(shown).toHaveLength(1);
    expect(screen.getByLabelText("SMTP password").getAttribute("aria-describedby")).toBe(shown[0].closest("[id]")?.id);
  });
});
