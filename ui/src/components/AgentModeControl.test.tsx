// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { AgentModeControl } from "./AgentModeControl";
import { AdminPage } from "@/pages/AdminPage";
import { ToastProvider } from "@/components/Toast";
import { ApiError, api, type AgentModeView } from "@/lib/api";

vi.mock("@/lib/useEffectiveRole", () => ({ useEffectiveRole: () => ({ loading: false, enterprise: true, hasSession: true, isAdmin: true, session: { data: undefined, error: null } }) }));

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

async function openDialog() {
  vi.spyOn(api, "getAgentMode").mockResolvedValue({ effective: "shadow" } as AgentModeView);
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter><ToastProvider><AgentModeControl /></ToastProvider></MemoryRouter></QueryClientProvider>);
  fireEvent.click(await screen.findByRole("button", { name: "Detect" }));
  return screen.getByRole("dialog");
}

describe("turning on Detect", () => {
  it("names the mode the same way in the badge, the title and the button, and confirms the change", async () => {
    const set = vi.spyOn(api, "setAgentMode").mockResolvedValue({ effective: "detect" } as AgentModeView);
    const dialog = await openDialog();
    expect(within(dialog).getByText("Turn on Detect mode?")).toBeTruthy();
    expect(document.body.textContent).not.toMatch(/\barm|\b(training|shadow|detect)\b/);
    fireEvent.click(within(dialog).getByRole("button", { name: "Turn on Detect" }));
    expect(await screen.findByText("Mode set to Detect")).toBeTruthy();
    expect(set).toHaveBeenCalledWith("detect", true);
  });

  it("says what Detect does with and without AI, and never asks for a key", async () => {
    const dialog = await openDialog();
    expect(dialog.textContent).toContain("Detect opens real incidents and sends them to your channels. High and critical ones also page your on-call, if on-call is turned on.");
    expect(dialog.textContent).toContain("With an AI key, the AI writes the summary, severity and next steps. Without one, alerts use a standard text.");
    expect(screen.getByRole("button", { name: "Detect", hidden: true }).title).toBe("Opens real incidents and alerts your team, with or without AI.");
    const shown = `${document.body.textContent} ${[...document.querySelectorAll("[title]")].map((el) => el.getAttribute("title")).join(" ")}`;
    expect(shown).not.toMatch(/needs? (an? )?AI|requires? (an? )?AI|set (an|the) (AI )?API key|AI SRE|drill|operators/i);
    expect(screen.getByText("Current mode")).toBeTruthy();
    expect(shown).not.toMatch(/\beffective\b/i);
    expect(shown).not.toMatch(/[·•∙]|\w_\w/);
  });

  it("keeps the dialog open with the error when the change fails", async () => {
    vi.spyOn(api, "setAgentMode").mockRejectedValue(new ApiError(500, "The mode was not saved."));
    const dialog = await openDialog();
    fireEvent.click(within(dialog).getByRole("button", { name: "Turn on Detect" }));
    expect(await screen.findByText("Couldn't change mode")).toBeTruthy();
    expect(dialog.querySelector(".text-bad")?.textContent).toBeTruthy();
    expect(within(dialog).getByText(/Detect opens real incidents/)).toBeTruthy();
  });
});

describe("a saved mode that can't be read", () => {
  const text = "The saved mode can't be read right now, so the agent stays in the mode shown here. Check that the storage is reachable. If it is, choose the mode again.";

  async function openAdmin(view: Partial<AgentModeView>, section = "mode") {
    vi.spyOn(api, "getAgentConfig").mockRejectedValue(new ApiError(403, "no"));
    vi.spyOn(api, "getAgentMode").mockResolvedValue({ effective: "shadow", ...view } as AgentModeView);
    render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={[`/admin?section=${section}`]}><ToastProvider><AdminPage /></ToastProvider></MemoryRouter></QueryClientProvider>);
    await screen.findByText("Current mode");
  }

  it("is explained behind the one warning icon in the top bar", async () => {
    await openAdmin({ unreadable: true });
    const icons = await screen.findAllByRole("button", { name: "Agent mode warning" });
    expect(icons).toHaveLength(1);
    const [icon] = icons;
    expect(icon.closest("header")?.querySelector("h1")?.textContent).toBe("Admin");
    expect(screen.queryByText(text)).toBeNull();
    fireEvent.focus(icon);
    expect(await screen.findByText(text)).toBeTruthy();
    expect(text).not.toMatch(/[·•∙_]/);
  });

  it.each([false, undefined])("shows no icon when it is read (%s)", async (unreadable) => {
    await openAdmin({ unreadable });
    expect(screen.queryByRole("button", { name: "Agent mode warning" })).toBeNull();
  });
});
