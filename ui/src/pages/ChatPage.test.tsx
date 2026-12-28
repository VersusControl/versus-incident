// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type ChatEvent, type ChatSession, type SSOSession } from "@/lib/api";
import * as apiModule from "@/lib/api";
import { DEVOPS_AGENT_DOCS_URL } from "@/components/chat/ActionCliHint";
import { ChatPage } from "./ChatPage";

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title, actions }: { title: string; actions?: React.ReactNode }) => (
    <header><span>{title}</span>{actions}</header>
  ),
}));

// The signed-in session; none by default, as on an OSS binary. The AI-off
// cases set the deployment kind and admin flag directly.
const role = vi.hoisted(() => ({ enterprise: false, isAdmin: false, session: undefined as SSOSession | undefined }));
vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({
    org: role.session ? "acme" : null,
    enterprise: role.enterprise || Boolean(role.session),
    role: role.session?.role ?? null,
    isAdmin: role.isAdmin,
    hasSession: role.enterprise || Boolean(role.session),
    loading: false,
    session: { data: role.session },
  }),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      listChatSessions: vi.fn(),
      getChatSession: vi.fn(),
      createChatSession: vi.fn(),
      deleteChatSession: vi.fn(),
      cancelChatRun: vi.fn(),
      streamChatMessage: vi.fn(),
      kubernetesOverview: vi.fn(),
      kubernetesSearch: vi.fn(),
    },
  };
});

const baseSession: ChatSession = {
  id: "session-1",
  status: "idle",
  seeded: true,
  created_at: "2026-08-28T10:00:00Z",
  updated_at: "2026-08-28T10:05:00Z",
  turns: [],
};

const hintLabel = "Actions run from the Versus DevOps Agent CLI";

const approvalEvent: ChatEvent = { seq: 1, at: "", kind: "approval_required", approval: { id: "approval-1", proposal_id: "proposal-1", run_id: "run-1", type: "restart", target: "Deployment/shop/checkout", effect: "Restart checkout", risk: "medium", state: "pending", expires_at: "2026-10-05T13:00:00Z" }, approval_nonce: "nonce-value" };

function expectNoApprovalControls() {
  expect(screen.queryByRole("region", { name: "Action approval" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Approve action" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Reject action" })).toBeNull();
  expect(screen.queryByRole("textbox", { name: "Reason for rejection" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Open action approvals" })).toBeNull();
}

function renderPage(url = "/agent/chat") {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const rendered = render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]} future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
        <ChatPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { ...rendered, client };
}

beforeEach(() => {
  Object.assign(role, { enterprise: false, isAdmin: false });
  vi.spyOn(api, "getAgentConfig").mockResolvedValue({ enable: true, ai: { enable: true } } as never);
  vi.spyOn(api, "kubernetesClusters").mockResolvedValue({ multiple: false, clusters: [] });
  document.documentElement.removeAttribute("data-theme");
  Object.defineProperty(window, "matchMedia", {
    value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })),
    configurable: true,
  });
  vi.mocked(api.listChatSessions).mockResolvedValue([]);
  vi.mocked(api.getChatSession).mockResolvedValue(baseSession);
  vi.mocked(api.createChatSession).mockResolvedValue(baseSession);
  vi.mocked(api.deleteChatSession).mockResolvedValue(undefined);
  vi.mocked(api.cancelChatRun).mockResolvedValue(undefined);
  vi.mocked(api.streamChatMessage).mockResolvedValue({
    seq: 2,
    at: "2026-08-28T10:06:00Z",
    kind: "run_finished",
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  role.session = undefined;
});

describe("ChatPage", () => {
  it("works for a role refused the session list (finance): no error panel, no retry, a new session is started and used", async () => {
    vi.mocked(api.listChatSessions).mockRejectedValue(new ApiError(403, "insufficient permissions", { error: "insufficient permissions", code: "finops_only" }));
    renderPage();
    await waitFor(() => expect(api.listChatSessions).toHaveBeenCalledTimes(1));
    expect(screen.queryByText("Couldn't load chat history")).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "use cost_accounts to list cost by account" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "use cost_accounts to list cost by account", undefined, expect.any(Function), expect.any(AbortSignal)));
    expect(api.createChatSession).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(api.getChatSession).toHaveBeenCalled());
    // The refused list is not asked again after the turn.
    expect(api.listChatSessions).toHaveBeenCalledTimes(1);
    expect(screen.queryByText("Couldn't load chat history")).toBeNull();
  });

  it("a finance-only session never asks for the shared session list, shows no error, and still chats", async () => {
    role.session = {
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
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "cost by account" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalled());
    await waitFor(() => expect(api.getChatSession).toHaveBeenCalled());
    expect(api.listChatSessions).not.toHaveBeenCalled();
    expect(screen.queryByText("Couldn't load chat history")).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  describe("who sees the composer", () => {
    const signedIn = (roles: string[], permissions: string[]): SSOSession => ({
      org: "acme",
      email: "user@example.com",
      subject: "user",
      mfa: false,
      role: roles[0] ?? "",
      roles,
      permissions,
      issued_at: "2026-11-20T00:00:00Z",
      expires_at: "2026-11-21T00:00:00Z",
    });

    it.each([
      ["a role with no permissions", signedIn(["guest"], [])],
      ["a role that reads incidents but cannot act", signedIn(["viewer"], ["incidents:view"])],
    ])("%s gets no composer, since the server refuses its messages", async (_name, session) => {
      role.session = session;
      renderPage();
      await screen.findByText("Versus DevOps Chat");
      expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Send" })).toBeNull();
    });

    it.each([
      ["a finance role that reads cost", signedIn(["finance"], ["finops:view"])],
      ["a role that acts on incidents", signedIn(["responder"], ["incidents:view", "incidents:act"])],
    ])("%s gets the composer", async (_name, session) => {
      role.session = session;
      renderPage();
      expect(await screen.findByRole("textbox", { name: "Message" })).toBeTruthy();
    });
  });

  it("prefills an issue investigation without creating a session or sending until requested", async () => {
    renderPage("/agent/chat?provider=kubernetes&cluster=east&resource_id=apps~v1~deployments&namespace=shop&name=checkout&uid=root-uid&include_changes=true&issue=pod.crash_loop");
    const composer = screen.getByRole("textbox", { name: "Message" }) as HTMLTextAreaElement;
    expect(composer.value).toBe("Why is Deployment checkout crash looping?");
    await waitFor(() => expect(api.listChatSessions).toHaveBeenCalled());
    expect(api.createChatSession).not.toHaveBeenCalled();
    expect(api.streamChatMessage).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "Why is Deployment checkout crash looping?", {
      resource: { provider: "kubernetes", cluster: "east", resource_id: "apps~v1~deployments", namespace: "shop", name: "checkout", uid: "root-uid", include_changes: true },
    }, expect.any(Function), expect.any(AbortSignal)));
  });
  it.each([true, false])("attaches only a valid bounded break-log time window, valid=%s", async (valid) => {
    const from = "2026-10-17T12:00:00Z", to = valid ? "2026-10-17T12:07:00Z" : "2026-10-17T15:00:00Z";
    renderPage(`/agent/chat?provider=kubernetes&cluster=east&resource_id=apps~v1~deployments&namespace=shop&name=checkout&logs_from=${from}&logs_to=${to}`);
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Explain the break" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalled());
    const attachment = vi.mocked(api.streamChatMessage).mock.calls.at(-1)?.[2];
    expect(attachment?.resource).toMatchObject({ cluster: "east", namespace: "shop", name: "checkout" });
    expect(attachment?.time_range).toEqual(valid ? { start: from, end: to } : undefined);
  });

  it("sends investigation identity and asks the server for bounded changes", async () => {
    renderPage("/agent/chat?provider=kubernetes&cluster=east&resource_id=apps~v1~deployments&namespace=shop&name=checkout&uid=checkout-uid&include_changes=true");
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "What changed?" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "What changed?", { resource: { provider: "kubernetes", cluster: "east", resource_id: "apps~v1~deployments", namespace: "shop", name: "checkout", uid: "checkout-uid", include_changes: true } }, expect.any(Function), expect.any(AbortSignal)));
  });

  it("shows a CLI hint instead of an approval card for a live action proposal", async () => {
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      onEvent(approvalEvent);
      return { seq: 2, at: "", kind: "run_finished" };
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    const hint = await screen.findByRole("button", { name: hintLabel });
    expect(hint.getAttribute("aria-expanded")).toBe("false");
    expectNoApprovalControls();
  });

  it("shows the CLI hint for an action proposal saved in session history", async () => {
    const saved: ChatSession = { ...baseSession, turns: [
      { id: "u1", role: "user", content: "Restart checkout", created_at: baseSession.created_at },
      { id: "a1", role: "assistant", content: "I proposed a restart.", created_at: baseSession.updated_at, events: [approvalEvent, { ...approvalEvent, seq: 2 }] },
    ] };
    vi.mocked(api.listChatSessions).mockResolvedValue([saved]);
    vi.mocked(api.getChatSession).mockResolvedValue(saved);
    renderPage("/agent/chat?session=session-1");
    await screen.findByText("I proposed a restart.");
    expect(screen.getAllByRole("button", { name: hintLabel })).toHaveLength(1);
    expectNoApprovalControls();
  });

  it("keeps a single CLI hint once the finished run is reloaded from history", async () => {
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [
        { id: "u1", role: "user", content: "Restart checkout", created_at: new Date().toISOString() },
        { id: "a1", role: "assistant", content: "I proposed a restart.", created_at: new Date().toISOString(), events: [approvalEvent] },
      ] });
      onEvent(approvalEvent);
      onEvent({ seq: 2, at: "", kind: "model_delta", delta: "I proposed a restart." });
      return { seq: 3, at: "", kind: "run_finished" };
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(screen.getAllByText("I proposed a restart.")).toHaveLength(1));
    expect(screen.getAllByRole("button", { name: hintLabel })).toHaveLength(1);
  });

  it("shows one CLI hint after a retained live run's approval later appears in the saved session", async () => {
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      onEvent(approvalEvent);
      return { seq: 2, at: "", kind: "run_finished" };
    });
    const { client } = renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await screen.findByRole("button", { name: hintLabel });
    await waitFor(() => expect(api.getChatSession).toHaveBeenCalled());
    vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [
      { id: "u1", role: "user", content: "Restart checkout", created_at: new Date().toISOString() },
      { id: "a1", role: "assistant", content: "Saved answer.", created_at: new Date().toISOString(), events: [approvalEvent] },
    ] });
    await act(async () => { await client.refetchQueries({ queryKey: ["chat-session", "session-1"] }); });
    await screen.findByText("Saved answer.");
    expect(screen.getAllByRole("button", { name: hintLabel })).toHaveLength(1);
  });

  it("shows one CLI hint when the stream drops after an approval the saved session already holds", async () => {
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [
        { id: "u1", role: "user", content: "Restart checkout", created_at: new Date().toISOString() },
        { id: "a1", role: "assistant", content: "Saved answer.", created_at: new Date().toISOString(), events: [approvalEvent] },
      ] });
      onEvent(approvalEvent);
      throw new Error("stream disconnected");
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await screen.findByText("Saved answer.");
    await screen.findByText("Stream disconnected");
    expect(screen.getAllByRole("button", { name: hintLabel })).toHaveLength(1);
  });

  it("shows one CLI hint per approval id when the saved session holds only some live approvals", async () => {
    const secondApproval: ChatEvent = { ...approvalEvent, seq: 2, approval: { ...approvalEvent.approval!, id: "approval-2" } };
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [
        { id: "u1", role: "user", content: "Restart checkout", created_at: new Date().toISOString() },
        { id: "a1", role: "assistant", content: "Saved answer.", created_at: new Date().toISOString(), events: [approvalEvent] },
      ] });
      onEvent(approvalEvent);
      onEvent(secondApproval);
      return { seq: 3, at: "", kind: "run_finished" };
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await screen.findByText("Saved answer.");
    expect(screen.getAllByRole("button", { name: hintLabel })).toHaveLength(2);
  });

  it("opens the CLI hint popover with the approval command and docs link, and closes on Escape", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      onEvent(approvalEvent);
      return { seq: 2, at: "", kind: "run_finished" };
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    const hint = await screen.findByRole("button", { name: hintLabel });

    fireEvent.focus(hint);
    const popover = screen.getByRole("dialog", { name: "Actions aren't available in the web UI" });
    expect(hint.getAttribute("aria-expanded")).toBe("true");
    expect(within(popover).getByText("To run this action, use the Versus DevOps Agent CLI.")).toBeTruthy();
    expect(within(popover).getByText("versus-devops approvals approve approval-1")).toBeTruthy();
    const docs = within(popover).getByRole("link", { name: /Read the docs/ });
    expect(docs.getAttribute("href")).toBe(DEVOPS_AGENT_DOCS_URL);
    expect(DEVOPS_AGENT_DOCS_URL).toBe("https://devops-agent.versusincident.com");
    expect(docs.getAttribute("target")).toBe("_blank");
    expect(docs.getAttribute("rel")).toContain("noopener");

    fireEvent.click(within(popover).getByRole("button", { name: "Copy command" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("versus-devops approvals approve approval-1"));
    expect(await within(popover).findByRole("button", { name: "Command copied" })).toBeTruthy();

    fireEvent.keyDown(popover, { key: "Escape" });
    expect(screen.queryByRole("dialog", { name: "Actions aren't available in the web UI" })).toBeNull();
    expect(document.activeElement).toBe(hint);
  });

  it("opens the CLI hint by tap or hover, stays open over the popover, and closes on an outside press or pointer exit", async () => {
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      onEvent(approvalEvent);
      return { seq: 2, at: "", kind: "run_finished" };
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Restart checkout" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    const hint = await screen.findByRole("button", { name: hintLabel });
    const dialogName = { name: "Actions aren't available in the web UI" };

    fireEvent.click(hint);
    const popover = screen.getByRole("dialog", dialogName);
    fireEvent.pointerDown(popover);
    expect(screen.getByRole("dialog", dialogName)).toBeTruthy();
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole("dialog", dialogName)).toBeNull();

    fireEvent.click(hint);
    fireEvent.click(hint);
    expect(screen.queryByRole("dialog", dialogName)).toBeNull();

    vi.useFakeTimers();
    try {
      const widget = hint.parentElement as HTMLElement;
      fireEvent.pointerEnter(widget, { pointerType: "mouse" });
      expect(screen.getByRole("dialog", dialogName)).toBeTruthy();
      fireEvent.pointerOver(screen.getByRole("dialog", dialogName), { pointerType: "mouse" });
      vi.advanceTimersByTime(500);
      expect(screen.getByRole("dialog", dialogName)).toBeTruthy();
      fireEvent.pointerLeave(widget, { pointerType: "mouse" });
      act(() => { vi.advanceTimersByTime(500); });
      expect(screen.queryByRole("dialog", dialogName)).toBeNull();
      fireEvent.pointerEnter(widget, { pointerType: "mouse" });
      expect(screen.getByRole("dialog", dialogName)).toBeTruthy();
      fireEvent.keyDown(document, { key: "Escape" });
      expect(screen.queryByRole("dialog", dialogName)).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("continues existing full history without resetting the thread and deletes it normally", async () => {
    const archived: ChatSession = { ...baseSession, turns: [
      { id: "old-user", role: "user", content: "Before upgrading", created_at: baseSession.created_at },
      { id: "old-answer", role: "assistant", content: "Retained answer", created_at: baseSession.updated_at },
    ] };
    vi.mocked(api.listChatSessions).mockResolvedValue([archived]);
    vi.mocked(api.getChatSession).mockResolvedValue(archived);
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      expect(screen.getByText("Retained answer")).toBeTruthy();
      vi.mocked(api.getChatSession).mockResolvedValue({ ...archived, turns: [...archived.turns,
        { id: "new-user", role: "user", content: "Continue investigation", created_at: new Date().toISOString() },
        { id: "new-answer", role: "assistant", content: "Continuation answer", created_at: new Date().toISOString() },
      ] });
      onEvent({ seq: 1, at: "", kind: "model_delta", delta: "Continuation answer" });
      return { seq: 2, at: "", kind: "run_finished" };
    });
    renderPage("/agent/chat?session=session-1");
    await screen.findByText("Retained answer");
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Continue investigation" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(screen.getAllByText("Continuation answer")).toHaveLength(1));
    expect(screen.getAllByText("Retained answer")).toHaveLength(1);
    expect(api.createChatSession).not.toHaveBeenCalled();
    expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "Continue investigation", undefined, expect.any(Function), expect.any(AbortSignal));
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    vi.mocked(api.listChatSessions).mockResolvedValue([]);
    fireEvent.click(screen.getByRole("button", { name: "Delete thread" }));
    await waitFor(() => expect(api.deleteChatSession).toHaveBeenCalledWith("session-1"));
    await waitFor(() => expect(screen.queryByText("Retained answer")).toBeNull());
  });

  it("waits for a cluster selection before resource reads and keeps the attachment cluster", async () => {
    const entry = { health: "healthy" as const, provider: "generic", nodes: 1, ready_nodes: 1, pods: 1, running_pods: 1, warnings: 0, sync: { state: "live", age_s: 0, partial: false }, observed_at: "2026-10-09T12:00:00Z" };
    vi.mocked(api.kubernetesClusters).mockResolvedValue({ multiple: true, clusters: [{ ...entry, id: "one" }, { ...entry, id: "two" }] });
    const client = { ...api, kubernetesOverview: vi.fn().mockResolvedValue({ cluster_id: "two" }), kubernetesSearch: vi.fn().mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "shop", name: "api" }], truncated: false }) };
    const factory = vi.spyOn(apiModule, "createKubernetesApi").mockReturnValue(client);
    renderPage();
    fireEvent.click(screen.getByRole("button", { name: "Attach Kubernetes resource" }));
    const selector = await screen.findByRole("combobox", { name: "Attachment cluster" });
    expect(client.kubernetesOverview).not.toHaveBeenCalled();
    expect(api.kubernetesOverview).not.toHaveBeenCalled();
    fireEvent.change(selector, { target: { value: "two" } });
    fireEvent.change(screen.getByRole("combobox", { name: "Search Kubernetes resources" }), { target: { value: "api" } });
    fireEvent.click(await screen.findByRole("option", { name: /api/ }));
    expect(factory).toHaveBeenCalledWith("two");
    expect((await screen.findByRole("link", { name: /Open in topology/ })).getAttribute("href")).toContain("cluster=two");
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Investigate" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "Investigate", { resource: { provider: "kubernetes", cluster: "two", resource_id: "core~v1~pods", namespace: "shop", name: "api" } }, expect.any(Function), expect.any(AbortSignal)));
    factory.mockRestore();
  });

  it("hides scroll-to-bottom after starting a new empty thread", async () => {
    const populated = {
      ...baseSession,
      turns: [{ id: "u1", role: "user" as const, content: "Investigate latency", created_at: baseSession.created_at }],
    };
    vi.mocked(api.listChatSessions).mockResolvedValue([populated]);
    vi.mocked(api.getChatSession).mockResolvedValue(populated);
    renderPage("/agent/chat?session=session-1");
    await screen.findByText("Investigate latency");

    const conversation = screen.getByRole("log", { name: "Conversation" });
    Object.defineProperties(conversation, {
      scrollHeight: { value: 1000, configurable: true },
      clientHeight: { value: 300, configurable: true },
      scrollTop: { value: 100, writable: true, configurable: true },
    });
    fireEvent.scroll(conversation);
    expect(screen.getByRole("button", { name: "Scroll to bottom" })).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    fireEvent.click(screen.getByRole("button", { name: "New thread" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Scroll to bottom" })).toBeNull());
  });

  it("loads a deep-linked session and derives its history title", async () => {
    const full = {
      ...baseSession,
      turns: [{ id: "u1", role: "user" as const, content: "Investigate checkout latency", created_at: baseSession.created_at }],
    };
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue(full);
    renderPage("/agent/chat?session=session-1");
    expect(await screen.findAllByText("Investigate checkout latency")).toHaveLength(1);
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    expect(await screen.findAllByText("Investigate checkout latency")).toHaveLength(2);
    expect(api.getChatSession).toHaveBeenCalledWith("session-1");
  });

  it("shows history and Tool catalog controls with the theme-aware Versus logo", async () => {
    renderPage();
    expect(screen.getByRole("button", { name: "Open chat history" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open Tool catalog" }).getAttribute("href")).toBe("/agent/tools");
    expect(screen.queryByRole("button", { name: "Open action approvals" })).toBeNull();
    const logo = screen.getByRole("img", { name: "Versus" }) as HTMLImageElement;
    expect(logo.src).toContain("/versus-logo-light.svg");
    document.documentElement.setAttribute("data-theme", "light");
    await waitFor(() => expect(logo.src).toContain("/versus-logo-dark.svg"));
  });

  it("creates, streams, refetches, and renders the final assistant once", async () => {
    const finalSession: ChatSession = {
      ...baseSession,
      turns: [
        { id: "u1", role: "user", content: "What changed?", created_at: baseSession.created_at },
        { id: "a1", role: "assistant", content: "Deployment v42 changed checkout.", created_at: baseSession.updated_at },
      ],
    };
    vi.mocked(api.getChatSession).mockResolvedValue(finalSession);
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      onEvent({ seq: 1, at: "", kind: "model_delta", delta: "Deployment v42 changed checkout." });
      return { seq: 2, at: "", kind: "run_finished" };
    });
    renderPage();
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "What changed?" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    await waitFor(() => expect(api.createChatSession).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.getAllByText("Deployment v42 changed checkout.")).toHaveLength(1));
    expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "What changed?", undefined, expect.any(Function), expect.any(AbortSignal));
  });

  it("searches with the Kubernetes resource API and sends the selected attachment", async () => {
    vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "cluster-a", observed_at: "2026-10-05T12:00:00Z", nodes: 1, ready_nodes: 1, pods: 1, running_pods: 1, namespaces: 1, active_namespaces: 1, workloads: 1, warnings: 0, metrics_fresh: false, truncated: false });
    vi.mocked(api.kubernetesSearch).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "checkout" }], truncated: false });
    renderPage();
    fireEvent.click(screen.getByRole("button", { name: "Attach Kubernetes resource" }));
    const picker = await screen.findByRole("dialog", { name: "Attach Kubernetes resource" });
    fireEvent.change(within(picker).getByRole("combobox", { name: "Search Kubernetes resources" }), { target: { value: "checkout" } });
    const result = await within(picker).findByRole("option", { name: /checkout/ });
    await waitFor(() => expect(api.kubernetesSearch).toHaveBeenCalledWith("", "checkout", 20));
    fireEvent.click(result);
    fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "Investigate this workload" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "Investigate this workload", { resource: { provider: "kubernetes", cluster: "cluster-a", resource_id: "apps~v1~deployments", namespace: "shop", name: "checkout" } }, expect.any(Function), expect.any(AbortSignal)));
  });

  it("renders an attachment backlink on persisted user turns", async () => {
    vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [{ id: "u1", role: "user", content: "Investigate this", created_at: baseSession.created_at, attachment: { resource: { provider: "kubernetes", cluster: "cluster-a", resource_id: "apps~v1~deployments", namespace: "shop", name: "checkout" } } }] });
    renderPage("/agent/chat?session=session-1");
    const link = await screen.findByRole("link", { name: /shop\/checkout Open in topology/ });
    expect(link.getAttribute("href")).toContain("/agent/kubernetes?");
    expect(link.getAttribute("href")).toContain("view=topology");
    expect(link.getAttribute("href")).toContain("r=apps%7Ev1%7Edeployments%2Fshop%2Fcheckout");
  });

  it("shows safe model provider details when a chat run fails", async () => {
    const detail = 'Claude model "claude-sonnet-5" was not found or is unavailable to this account';
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      const terminal = { seq: 2, at: "", kind: "run_failed" as const, error: detail };
      onEvent(terminal);
      return terminal;
    });
    renderPage("/agent/chat?session=session-1");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "What changed?" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    expect(await screen.findByText(detail)).toBeTruthy();
  });

  it("uses a minimal icon-only composer without attachment or budget controls", async () => {
    renderPage("/agent/chat?session=session-1");
    const message = await screen.findByLabelText("Message");
    expect(message.closest("form")?.className).not.toContain("focus-within:border");
    expect(message.className).toContain("focus-visible:outline-none");
    expect((message as HTMLTextAreaElement).style.outline).toBe("none");
    const send = screen.getByRole("button", { name: "Send" });
    expect(send.textContent).toBe("");
    expect(screen.queryByRole("button", { name: "Attach context" })).toBeNull();
    expect(screen.queryByText(/letters left/)).toBeNull();
    fireEvent.change(message, { target: { value: "Explain this" } });
    fireEvent.keyDown(message, { key: "Enter" });
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledWith("session-1", "Explain this", undefined, expect.any(Function), expect.any(AbortSignal)));
  });

  it("requests cancellation and keeps reading through run_cancelled", async () => {
    const order: string[] = [];
    let finish: (() => void) | undefined;
    vi.mocked(api.cancelChatRun).mockImplementation(async () => { order.push("cancel"); finish?.(); });
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent, signal) => {
      await new Promise<void>((resolve) => { finish = resolve; });
      expect(signal?.aborted).toBe(false);
      const terminal = { seq: 2, at: "", kind: "run_cancelled" as const };
      onEvent(terminal);
      order.push("terminal");
      return terminal;
    });
    renderPage("/agent/chat?session=session-1");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Keep looking" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    fireEvent.click(await screen.findByRole("button", { name: "Stop" }));
    await waitFor(() => expect(order).toEqual(["cancel", "terminal"]));
  });

  it("prevents duplicate sends while a new session is being created", async () => {
    let finishCreate: ((session: ChatSession) => void) | undefined;
    vi.mocked(api.createChatSession).mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    renderPage();
    const message = screen.getByLabelText("Message");
    fireEvent.change(message, { target: { value: "Only once" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    fireEvent.submit(message.closest("form") as HTMLFormElement);
    expect(api.createChatSession).toHaveBeenCalledTimes(1);
    finishCreate?.(baseSession);
    await waitFor(() => expect(api.streamChatMessage).toHaveBeenCalledTimes(1));
  });

  it("retains a fully streamed answer when detail refetch fails", async () => {
    vi.mocked(api.getChatSession)
      .mockResolvedValueOnce(baseSession)
      .mockRejectedValueOnce(new Error("refetch failed"))
      .mockRejectedValueOnce(new Error("refetch failed"))
      .mockResolvedValue({
        ...baseSession,
        turns: [
          { id: "u1", role: "user", content: "Question", created_at: baseSession.created_at },
          { id: "a1", role: "assistant", content: "Retained answer", created_at: baseSession.updated_at },
        ],
      });
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      onEvent({ seq: 1, at: "", kind: "model_delta", delta: "Retained answer" });
      return { seq: 2, at: "", kind: "run_finished" };
    });
    renderPage("/agent/chat?session=session-1");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Question" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(await screen.findByText("Retained answer")).toBeTruthy();
    expect((await screen.findAllByText("Refetch failed")).length).toBeGreaterThan(0);
    fireEvent.click(screen.getAllByRole("button", { name: "Retry" }).at(-1) as HTMLButtonElement);
    await waitFor(() => expect(screen.getAllByText("Retained answer")).toHaveLength(1));
    expect(api.streamChatMessage).toHaveBeenCalledTimes(1);
  });

  it("hides the optimistic turn after a mid-run refetch persists it", async () => {
    let finish: (() => void) | undefined;
    vi.mocked(api.streamChatMessage).mockImplementation(async () => {
      await new Promise<void>((resolve) => { finish = resolve; });
      return { seq: 2, at: "", kind: "run_finished" };
    });
    const { client } = renderPage("/agent/chat?session=session-1");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Persist me once" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(screen.getAllByText("Persist me once")).toHaveLength(1));
    client.setQueryData(["chat-session", "session-1"], {
      ...baseSession,
      status: "running",
      turns: [{ id: "server-user", role: "user", content: "Persist me once", created_at: new Date().toISOString() }],
    });
    await waitFor(() => expect(screen.getAllByText("Persist me once")).toHaveLength(1));
    finish?.();
  });

  it("does not show a stream failure in another thread", async () => {
    const sessionA = { ...baseSession, id: "session-a" };
    const sessionB = { ...baseSession, id: "session-b", turns: [{ id: "b-user", role: "user" as const, content: "Thread B", created_at: baseSession.created_at }] };
    vi.mocked(api.listChatSessions).mockResolvedValue([sessionA, sessionB]);
    vi.mocked(api.getChatSession).mockImplementation(async (id) => {
      if (id === "session-a" && vi.mocked(api.streamChatMessage).mock.calls.length > 0) throw new Error("resync failed");
      return id === "session-a" ? sessionA : sessionB;
    });
    vi.mocked(api.streamChatMessage).mockRejectedValue(new Error("stream failed in A"));
    renderPage("/agent/chat?session=session-a");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Question A" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(await screen.findByText("Stream failed in A")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    fireEvent.click(screen.getAllByRole("button", { name: /^Chat \d|^Chat .*ago/ }).at(-1) as HTMLButtonElement);
    expect((await screen.findAllByText("Thread B")).length).toBeGreaterThan(0);
    expect(screen.queryByText("stream failed in A")).toBeNull();
  });

  it("keeps the failed optimistic turn and error after a successful idle resync", async () => {
    vi.mocked(api.streamChatMessage).mockRejectedValue(new ApiError(409, "stream conflict"));
    renderPage("/agent/chat?session=session-1");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Keep this question" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    await waitFor(() => expect(api.getChatSession).toHaveBeenCalledTimes(2));
    expect(screen.getByText("Keep this question")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toContain("Stream conflict");
  });

  it("dedupes a persisted failed-send turn while retaining its error", async () => {
    const persisted = {
      ...baseSession,
      turns: [{ id: "persisted-user", role: "user" as const, content: "Persisted question", created_at: new Date().toISOString() }],
    };
    vi.mocked(api.getChatSession).mockResolvedValueOnce(baseSession).mockResolvedValue(persisted);
    vi.mocked(api.streamChatMessage).mockRejectedValue(new ApiError(409, "stream conflict"));
    renderPage("/agent/chat?session=session-1");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Persisted question" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    await waitFor(() => expect(api.getChatSession).toHaveBeenCalledTimes(2));
    expect(screen.getAllByText("Persisted question")).toHaveLength(1);
    expect(screen.getByRole("alert").textContent).toContain("Stream conflict");
  });

  it("caps composer input without displaying an implementation budget", async () => {
    renderPage("/agent/chat?session=session-1");
    const input = await screen.findByLabelText("Message");
    fireEvent.change(input, { target: { value: "😀".repeat(3000) } });
    const value = (input as HTMLTextAreaElement).value;
    expect(new TextEncoder().encode(value).byteLength).toBe(8192);
    expect(screen.queryByText(/letters left/)).toBeNull();
  });

  it("does not render internal session discovery evidence", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      turns: [
        { id: "seed", role: "compaction", content: '{"kind":"session_discovery","tools":[{"Name":"get_system_overview"}]}', created_at: baseSession.created_at },
        { id: "user", role: "user", content: "What changed?", created_at: baseSession.created_at },
      ],
    });
    renderPage("/agent/chat?session=session-1");
    expect(await screen.findByText("What changed?")).toBeTruthy();
    expect(screen.queryByText(/session_discovery/)).toBeNull();
    expect(screen.queryByText(/get_system_overview/)).toBeNull();
  });

  it("turns legacy no-answer records into actionable model guidance", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      status: "failed",
      turns: [
        { id: "user", role: "user", content: "What changed?", created_at: baseSession.created_at },
        { id: "failure", role: "compaction", content: "Chat run ended without an assistant answer.", created_at: baseSession.updated_at },
      ],
    });
    renderPage("/agent/chat?session=session-1");
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("The model could not produce a response.");
    expect(alert.textContent).toContain("Check the API key");
    expect(screen.queryByText("Chat run ended without an assistant answer.")).toBeNull();
  });

  it("renders live output only in its session and restores it when switching back", async () => {
    const sessionA = { ...baseSession, id: "session-a", turns: [{ id: "a-user", role: "user" as const, content: "Thread A", created_at: baseSession.created_at }] };
    const sessionB = { ...baseSession, id: "session-b", turns: [{ id: "b-user", role: "user" as const, content: "Thread B", created_at: baseSession.created_at }] };
    vi.mocked(api.listChatSessions).mockResolvedValue([sessionA, sessionB]);
    vi.mocked(api.getChatSession).mockImplementation(async (id) => id === "session-a" ? sessionA : sessionB);
    let emit: ((event: Parameters<Parameters<typeof api.streamChatMessage>[3]>[0]) => void) | undefined;
    let finish: (() => void) | undefined;
    vi.mocked(api.streamChatMessage).mockImplementation(async (_id, _message, _attachment, onEvent) => {
      emit = onEvent;
      await new Promise<void>((resolve) => { finish = resolve; });
      return { seq: 3, at: "", kind: "run_finished" };
    });
    renderPage("/agent/chat?session=session-a");
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Question A" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(emit).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    fireEvent.click(screen.getAllByRole("button", { name: /^Chat \d|^Chat .*ago/ })[0]);
    emit?.({ seq: 2, at: "", kind: "model_delta", delta: "Only for A" });
    expect((await screen.findAllByText("Thread B")).length).toBeGreaterThan(0);
    expect(screen.queryByText("Only for A")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    fireEvent.click(screen.getAllByRole("button", { name: /^Chat \d|^Chat .*ago/ })[0]);
    expect(await screen.findByText("Only for A")).toBeTruthy();
    finish?.();
  });

  it("traps history modal focus and restores the trigger", async () => {
    renderPage();
    const trigger = screen.getByRole("button", { name: "Open chat history" });
    trigger.focus();
    fireEvent.click(trigger);
    const dialog = await screen.findByRole("dialog", { name: "Thread history" });
    expect(dialog.contains(document.activeElement)).toBe(true);
    fireEvent.keyDown(dialog, { key: "Tab" });
    expect(dialog.contains(document.activeElement)).toBe(true);
    fireEvent.keyDown(dialog, { key: "Escape" });
    await waitFor(() => expect(document.activeElement).toBe(trigger));
  });

  it("opens citation evidence with matching tool output", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      turns: [{
        id: "a1",
        role: "assistant",
        content: "Latency is elevated [1].",
        created_at: baseSession.updated_at,
        citations: [{ tool: "query_metrics", label: "Latency series", locator: "checkout/p99" }],
        tool_calls: [{ Name: "query_metrics", Args: "{}", Output: '{"p99":820}', DurationMs: 12, Error: "" }],
      }],
    });
    renderPage("/agent/chat?session=session-1");
    fireEvent.click(await screen.findByRole("button", { name: /Latency series/ }));
    const panel = screen.getByRole("complementary", { name: "Evidence details" });
    expect(within(panel).getByText("checkout/p99")).toBeTruthy();
    expect(within(panel).getByText(/"p99": 820/)).toBeTruthy();
  });

  it("reports a saved tool call in the server's words, and marks its data as technical", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    const call = { Args: '{"limit":20}', Output: "{}", DurationMs: 5, Error: "" };
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      turns: [{
        id: "a1", role: "assistant", content: "Two are open.", created_at: baseSession.updated_at,
        citations: [{ tool: "search_incidents", label: "Searching incident history", locator: "tool-call-1" }],
        events: [{ seq: 1, at: "", kind: "tool_finished", tool: "list_k8s_events", tool_display: "Kubernetes events" }],
        tool_calls: [{ ...call, Name: "search_incidents" }, { ...call, Name: "list_k8s_events" }, { ...call, Name: "get_related_logs" }],
      }],
    });
    renderPage("/agent/chat?session=session-1");
    const line = await screen.findByRole("button", { name: /I finished searching incident history and added the result\./ });
    expect(screen.getByText("I finished checking Kubernetes events and added the result.")).toBeTruthy();
    expect(screen.getByText("I finished getting related logs and added the result.")).toBeTruthy();
    fireEvent.click(line);
    expect(screen.getByText("Technical details")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /\[1\] Searching incident history/ }));
    expect(document.body.textContent).not.toMatch(/search_incidents|list_k8s|tool-call|[\u00b7\u2022]/);
  });

  it("matches reloaded repeated-tool citations by persisted call ID", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      turns: [{
        id: "a1",
        role: "assistant",
        content: "The second query found the spike [1].",
        created_at: baseSession.updated_at,
        citations: [{ tool: "query_metrics", label: "Second query", locator: "tool-call-second" }],
        tool_calls: [
          { call_id: "first", Name: "query_metrics", Args: "{}", Output: '{"value":"first"}', DurationMs: 20, Error: "" },
          { call_id: "second", Name: "query_metrics", Args: "{}", Output: '{"value":"second"}', DurationMs: 10, Error: "" },
        ],
      }],
    });
    renderPage("/agent/chat?session=session-1");
    fireEvent.click(await screen.findByRole("button", { name: /Second query/ }));
    const panel = screen.getByRole("complementary", { name: "Evidence details" });
    expect(within(panel).getByText(/"value": "second"/)).toBeTruthy();
    expect(within(panel).queryByText(/"value": "first"/)).toBeNull();
  });

  it("matches ID-less repeated-tool citations by one-based ordinal", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      turns: [{
        id: "a1",
        role: "assistant",
        content: "The second query found the spike [1].",
        created_at: baseSession.updated_at,
        citations: [{ tool: "query_metrics", label: "Second ordinal query", locator: "tool-call-2" }],
        tool_calls: [
          { Name: "query_metrics", Args: "{}", Output: '{"value":"first"}', DurationMs: 20, Error: "" },
          { Name: "query_metrics", Args: "{}", Output: '{"value":"second"}', DurationMs: 10, Error: "" },
        ],
      }],
    });
    renderPage("/agent/chat?session=session-1");
    fireEvent.click(await screen.findByRole("button", { name: /Second ordinal query/ }));
    const panel = screen.getByRole("complementary", { name: "Evidence details" });
    expect(within(panel).getByText(/"value": "second"/)).toBeTruthy();
    expect(within(panel).queryByText(/"value": "first"/)).toBeNull();
  });

  it("does not render absent or zero persisted tool durations", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({
      ...baseSession,
      turns: [{
        id: "a1",
        role: "assistant",
        content: "Tool results",
        created_at: baseSession.updated_at,
        tool_calls: [
          { Name: "query_metrics", Args: "{}", Output: "{}", DurationMs: 0, Error: "" },
          { Name: "query_logs", Args: "{}", Output: "{}", DurationMs: undefined as unknown as number, Error: "" },
        ],
      }],
    });
    renderPage("/agent/chat?session=session-1");
    await screen.findByRole("button", { name: /finished querying metrics/ });
    expect(screen.queryByText("0ms")).toBeNull();
  });

  it("deletes a thread and returns the selected view to empty state", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    renderPage("/agent/chat?session=session-1");
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    fireEvent.click(await screen.findByRole("button", { name: "Delete thread" }));
    await waitFor(() => expect(api.deleteChatSession).toHaveBeenCalledWith("session-1"));
    expect(await screen.findByText("Versus DevOps Chat")).toBeTruthy();
  });

  it("shows a delete failure without a live run and clears it after retry", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.deleteChatSession)
      .mockRejectedValueOnce(new ApiError(500, "delete failed"))
      .mockResolvedValueOnce(undefined);
    renderPage("/agent/chat?session=session-1");
    fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
    fireEvent.click(await screen.findByRole("button", { name: "Delete thread" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Delete failed");
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(api.deleteChatSession).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText("delete failed")).toBeNull());
  });

  it("shows the server's own reason when it names one", async () => {
    const text = "Versus has no storage to keep this in. Check the storage settings in the Versus configuration, then restart Versus.";
    vi.mocked(api.listChatSessions).mockRejectedValue(new ApiError(503, text, { error: text, code: "storage_not_configured" }));
    renderPage();
    expect(await screen.findByText(text)).toBeTruthy();
    expect(document.body.textContent).not.toContain("AGENT_ENABLE");
  });

  it("shows an actionable disabled state for 503", async () => {
    vi.mocked(api.listChatSessions).mockRejectedValue(new ApiError(503, "chat not enabled"));
    renderPage();
    expect(await screen.findByRole("heading", { name: "Turn on chat" })).toBeTruthy();
    expect(screen.getByText("Turn on the agent and its AI in the Versus configuration, then restart Versus.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});

describe("chat with AI off", () => {
  const aiOff = () => vi.mocked(api.getAgentConfig).mockResolvedValue({ enable: true, ai: { enable: false } } as never);

  it.each([
    [{ enterprise: false, isAdmin: false }, "AI is off, or it has no API key. Set it in config.yaml, then restart Versus.", "AI is off, or it has no API key. Set it in config.yaml, then restart Versus. How to turn on AI", undefined],
    [{ enterprise: true, isAdmin: true }, "AI is off. Turn AI on in Admin > AI provider.", "AI is off. Turn AI on in Admin > AI provider.", "/admin?section=ai"],
    [{ enterprise: true, isAdmin: false }, "AI is off. Turn AI on in Admin > AI provider.", "AI is off, or it has no usable API key. Ask an admin to check Admin > AI provider.", undefined],
    [{ enterprise: true, isAdmin: true }, undefined, "AI is off, or it has no usable API key. Check the AI settings.", undefined],
  ])("says where to turn AI on instead of taking a message (%o)", async (who, help, text, href) => {
    Object.assign(role, who);
    vi.mocked(api.getAgentConfig).mockResolvedValue({ enable: true, ai: { enable: false, how_to_turn_on: help } } as never);
    vi.mocked(api.listChatSessions).mockResolvedValue([]);
    renderPage();
    const heading = await screen.findByRole("heading", { name: "Chat needs AI" });
    await waitFor(() => expect(heading.nextElementSibling?.textContent).toBe(text));
    expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull();
    expect(screen.queryByText("Summarize unresolved incidents from the last 24 hours.")).toBeNull();
    expect(screen.queryByRole("link", { name: "Admin > AI provider" })?.getAttribute("href")).toBe(href);
  });

  it("shows why a saved reply failed, in full", async () => {
    const reason = "AI is off, or its saved settings can't be used, so Versus sent nothing to a model. Check the AI settings on the Admin page: turn AI on, or enter the API key again.";
    aiOff();
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [
      { id: "u", role: "user", content: "What changed?", created_at: baseSession.created_at },
      { id: "f", role: "compaction", content: reason, created_at: baseSession.created_at, events: [{ seq: 1, at: baseSession.created_at, kind: "run_failed", error: reason }] },
      { id: "c", role: "compaction", content: "3 older turns were compacted from model context", created_at: baseSession.created_at },
    ] });
    renderPage("/agent/chat?session=session-1");
    expect((await screen.findByText(reason)).getAttribute("role")).toBe("alert");
    expect(screen.getByText("3 older turns were compacted from model context").getAttribute("role")).toBeNull();
  });

  it("keeps an earlier conversation readable", async () => {
    aiOff();
    vi.mocked(api.listChatSessions).mockResolvedValue([baseSession]);
    vi.mocked(api.getChatSession).mockResolvedValue({ ...baseSession, turns: [{ id: "u", role: "user", content: "What changed?", created_at: baseSession.created_at }] });
    renderPage("/agent/chat?session=session-1");
    expect(await screen.findByText("What changed?")).toBeTruthy();
    expect(await screen.findByText("Chat needs AI")).toBeTruthy();
  });

  it("shows the same notice when the server has no chat to offer", async () => {
    aiOff();
    vi.mocked(api.listChatSessions).mockRejectedValue(new ApiError(503, "chat not enabled"));
    renderPage();
    expect(await screen.findByText("Chat needs AI")).toBeTruthy();
    await waitFor(() => expect(screen.queryByText("Turn on chat")).toBeNull());
  });

  it("changes to the notice and keeps the message when AI was turned off while the page was open", async () => {
    vi.mocked(api.listChatSessions).mockResolvedValue([]);
    vi.mocked(api.createChatSession).mockImplementation(async () => { aiOff(); throw new ApiError(409, "AI is off.", { code: "ai_off" }); });
    const { client } = renderPage();
    const box = await screen.findByRole("textbox", { name: "Message" });
    fireEvent.change(box, { target: { value: "What changed?" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(await screen.findByText("Chat needs AI")).toBeTruthy();
    vi.mocked(api.getAgentConfig).mockResolvedValue({ enable: true, ai: { enable: true } } as never);
    await act(async () => { await client.invalidateQueries({ queryKey: ["agent-config"] }); });
    expect((await screen.findByRole("textbox", { name: "Message" }) as HTMLTextAreaElement).value).toBe("What changed?");
  });
});
