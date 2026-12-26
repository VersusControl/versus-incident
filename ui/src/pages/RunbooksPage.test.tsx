// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { api, ApiError } from "@/lib/api";
import { RunbooksPage } from "./RunbooksPage";

vi.mock("@/components/TopBar", () => ({ TopBar: ({ title, actions }: { title: string; actions?: React.ReactNode }) => <header><h1>{title}</h1>{actions}</header> }));
vi.mock("@/lib/usePermission", () => ({ usePermission: () => true }));
vi.mock("@/lib/useEffectiveRole", () => ({ useEffectiveRole: () => ({ enterprise: false, isAdmin: false, loading: false, session: {} }) }));

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

const runbook = (id: string, has_vector: boolean) => ({ id, title: id, updated_at: "2026-12-24T09:00:00Z", has_vector });

function open({ embeddings = true, ai = true, runbooks = [runbook("ready.md", true), runbook("new.md", false)] } = {}) {
  vi.spyOn(api, "listRunbooks").mockResolvedValue({ runbooks, embeddings });
  vi.spyOn(api, "getAgentConfig").mockResolvedValue({ enable: true, ai: { enable: ai, how_to_turn_on: ai ? "" : "AI is off. Set it in config.yaml." } } as never);
  show();
}
function show() {
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><ToastProvider><MemoryRouter><RunbooksPage /></MemoryRouter></ToastProvider></QueryClientProvider>);
}
const cell = async (title: string) => within((await screen.findByRole("button", { name: `View runbook "${title}"` })).closest("tr") as HTMLElement).getAllByRole("cell").at(-1)?.textContent;

describe("RunbooksPage", () => {
  it.each([
    ["no embedding model", { embeddings: false }, "Not yet", "Runbook search needs an embedding model. Set embedding_model under tools.find_runbook in tools.yaml, then restart Versus. If it is set, check the server log. How to set it up"],
    ["AI off", { ai: false }, "Not yet", "The agent needs AI to search runbooks. AI is off. Set it in config.yaml. How to turn on AI"],
    ["a runbook that waits", {}, "Yes", "Some runbooks are waiting for the agent's next runbook search. To make one searchable now, upload it again."],
  ])("says what is searchable and why not, with %s", async (_, setup, ready, reason) => {
    open(setup);
    fireEvent.click(await screen.findByRole("button", { name: "Not searchable" }));
    const why = await screen.findByRole("region", { name: "Why runbooks are not searchable" });
    await waitFor(() => expect(why.textContent).toBe(reason));
    expect(await cell("ready.md")).toBe(ready);
    expect(await cell("new.md")).toBe("Not yet");
    expect(document.body.textContent).not.toMatch(/indexed|vector/);
  });

  it("shows no warning when the agent can search every runbook", async () => {
    open({ runbooks: [runbook("ready.md", true)] });
    expect(await cell("ready.md")).toBe("Yes");
    expect(screen.queryByRole("button", { name: "Not searchable" })).toBeNull();
  });

  it.each([
    [new ApiError(503, "Runbooks need the agent and its AI. Turn them on in the Versus configuration, then restart Versus. If they are on, check the server log.", { code: "runbooks_unavailable" }), "Runbooks need the agent and its AI. Turn them on in the Versus configuration, then restart Versus. If they are on, check the server log."],
    [new ApiError(503, "unavailable"), "Turn on the agent and its AI in the Versus configuration, then restart Versus. If they are on, check the server log."],
  ])("says what runbooks need, not a database (%#)", async (error, text) => {
    vi.spyOn(api, "listRunbooks").mockRejectedValue(error);
    vi.spyOn(api, "getAgentConfig").mockResolvedValue({ enable: true, ai: { enable: false } } as never);
    show();
    expect(await screen.findByText(text)).toBeTruthy();
    expect(document.body.textContent).not.toContain("Postgres");
  });
});
