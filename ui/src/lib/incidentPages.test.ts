import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "./api";

const answer = (body: unknown) =>
  new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });

afterEach(() => vi.unstubAllGlobals());

// serve answers like the server: pages of `size` rows of a history of `count`.
function serve(count: number, size: number, moved = 0) {
  const asked: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    asked.push(url.pathname + url.search);
    const offset = Number(url.searchParams.get("offset") ?? 0);
    const from = Math.max(offset - (offset ? moved : 0), 0);
    const rows = Array.from({ length: Math.max(Math.min(size, count - from), 0) }, (_, i) => ({ id: `inc-${from + i}` }));
    return answer({ incidents: rows, next_offset: rows.length === size ? offset + size : null });
  }));
  return asked;
}

describe("listIncidents", () => {
  it("follows the pages of the server to the end", async () => {
    const asked = serve(450, 200);
    const rows = await api.listIncidents();
    expect(rows).toHaveLength(450);
    expect(rows[449].id).toBe("inc-449");
    expect(asked).toEqual(["/api/admin/incidents", "/api/admin/incidents?offset=200", "/api/admin/incidents?offset=400"]);
  });

  it("stops at its limit in a long history", async () => {
    const asked = serve(100_000, 200);
    expect(await api.listIncidents()).toHaveLength(1000);
    expect(asked).toHaveLength(5);
  });

  it("shows an incident once when a new one moved the pages", async () => {
    serve(300, 200, 1);
    const ids = (await api.listIncidents()).map((row) => row.id);
    expect(new Set(ids).size).toBe(ids.length);
  });
});

describe("listAnalyses", () => {
  it("says when the server left older ones out", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => answer({ analyses: [{ id: "a" }], more: true })));
    expect(await api.listAnalyses("inc-1")).toEqual({ analyses: [{ id: "a" }], more: true });
    vi.stubGlobal("fetch", vi.fn(async () => answer({ analyses: [] })));
    expect(await api.listAnalyses("inc-1")).toEqual({ analyses: [], more: false });
  });
});
