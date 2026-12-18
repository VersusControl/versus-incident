import { describe, expect, it } from "vitest";
import {
  activeFilterCount,
  middleCut,
  moreCount,
  resourcesApiQuery,
  resourcesCsvUrl,
  resourcesStateFromParams,
  resourcesStateToParams,
  searchText,
  tagFilter,
  tagKeyOf,
  tagText,
} from "./awsResources";

describe("resource list state in the URL", () => {
  it("reads every filter, the search, sort and page back from the URL it wrote", () => {
    const params = new URLSearchParams(
      "account=111&account=222&region=eu-west-1&type=ec2:instance&vpc=none&tag_value=team%09payments&tag_key=env&q=pay&sort=name&dir=asc&cursor=abc&page=3",
    );
    const state = resourcesStateFromParams(params);
    expect(state).toEqual({
      account: ["111", "222"],
      region: ["eu-west-1"],
      type: ["ec2:instance"],
      vpc: ["none"],
      tag: ["env", "team\tpayments"],
      q: "pay",
      sort: "name",
      dir: "asc",
      cursor: "abc",
      page: 3,
    });
    expect(resourcesStateFromParams(resourcesStateToParams(state))).toEqual(state);
  });

  it("leaves the defaults out of the URL: issues first, page one", () => {
    const state = resourcesStateFromParams(new URLSearchParams(""));
    expect(state.sort).toBe("issues");
    expect(state.dir).toBe("desc");
    expect(state.page).toBe(1);
    expect(resourcesStateToParams(state).toString()).toBe("");
  });

  it("drops a sort it does not know and a page without a cursor", () => {
    const state = resourcesStateFromParams(new URLSearchParams("sort=cost&dir=up&page=4"));
    expect(state.sort).toBe("issues");
    expect(state.dir).toBe("desc");
    expect(state.page).toBe(1);
  });

  it("counts the active filters, the search not among them", () => {
    expect(activeFilterCount(resourcesStateFromParams(new URLSearchParams("q=pay")))).toBe(0);
    expect(activeFilterCount(resourcesStateFromParams(new URLSearchParams("account=1&tag=team%3Dx&tag=env")))).toBe(3);
  });
});

describe("the server query", () => {
  it("sends each filter as its own repeated parameter, a page of 50 and the opened tag keys", () => {
    const state = resourcesStateFromParams(new URLSearchParams("account=111&tag_value=team%09pay%2Cments&q=pa&cursor=c1&sort=name&dir=asc"));
    const p = new URLSearchParams(resourcesApiQuery(state, ["team", "env"]));
    expect(p.getAll("account")).toEqual(["111"]);
    expect(p.getAll("tag_value")).toEqual(["team\tpay,ments"]);
    expect(p.has("tag")).toBe(false);
    expect(p.getAll("tag_key_values")).toEqual(["team", "env"]);
    expect(p.get("q")).toBe("pa");
    expect(p.get("limit")).toBe("50");
    expect(p.get("cursor")).toBe("c1");
    expect(p.get("sort")).toBe("name");
    expect(p.get("dir")).toBe("asc");
  });

  it("sends the tag key search, trimmed and cut at 100, and none when empty", () => {
    const state = resourcesStateFromParams(new URLSearchParams(""));
    expect(new URLSearchParams(resourcesApiQuery(state, [], "  cost ")).get("tag_key_q")).toBe("cost");
    expect(new URLSearchParams(resourcesApiQuery(state, [], "k".repeat(150))).get("tag_key_q")).toHaveLength(100);
    expect(new URLSearchParams(resourcesApiQuery(state, [], "  ")).has("tag_key_q")).toBe(false);
  });

  it("sends no search under two characters and cuts it at 200", () => {
    expect(searchText("a")).toBe("");
    expect(searchText("  ab ")).toBe("ab");
    expect(searchText("x".repeat(250))).toHaveLength(200);
    const p = new URLSearchParams(resourcesApiQuery(resourcesStateFromParams(new URLSearchParams("q=a")), []));
    expect(p.has("q")).toBe(false);
  });

  it("exports the current filters as CSV, every page, from the start", () => {
    const state = resourcesStateFromParams(new URLSearchParams("region=eu-west-1&tag_value=team%09payments&tag_key=a%3Db&q=pay&cursor=c9&page=2&sort=type&dir=asc"));
    const url = resourcesCsvUrl(state);
    expect(url.startsWith("/api/admin/aws/resources?")).toBe(true);
    const p = new URLSearchParams(url.split("?")[1]);
    expect(p.get("format")).toBe("csv");
    expect(p.getAll("region")).toEqual(["eu-west-1"]);
    expect(p.getAll("tag_value")).toEqual(["team\tpayments"]);
    expect(p.getAll("tag_key")).toEqual(["a=b"]);
    expect(p.has("tag")).toBe(false);
    expect(p.get("q")).toBe("pay");
    expect(p.get("sort")).toBe("type");
    expect(p.has("cursor")).toBe(false);
    expect(p.has("limit")).toBe(false);
    expect(p.has("page")).toBe(false);
  });
});

describe("tag filters on the wire", () => {
  it("sends presence as tag_key and a value as tag_value with a tab, never trimmed", () => {
    const state = resourcesStateFromParams(new URLSearchParams(""));
    state.tag = ["a=b", tagFilter("a=b", "c "), tagFilter("team", " pay")];
    const p = new URLSearchParams(resourcesApiQuery(state, ["a=b"]));
    expect(p.getAll("tag_key")).toEqual(["a=b"]);
    expect(p.getAll("tag_value")).toEqual(["a=b\tc ", "team\t pay"]);
    expect(p.getAll("tag_key_values")).toEqual(["a=b"]);
    expect(p.has("tag")).toBe(false);
    // The page URL round-trips the same filters.
    expect(resourcesStateFromParams(resourcesStateToParams(state)).tag.sort()).toEqual([...state.tag].sort());
  });

  it("reads an old tag= URL: key, or key=value split at the first =", () => {
    const state = resourcesStateFromParams(new URLSearchParams("tag=env&tag=team%3Dpay%3Dments"));
    expect(state.tag).toEqual(["env", tagFilter("team", "pay=ments")]);
    const p = resourcesStateToParams(state);
    expect(p.has("tag")).toBe(false);
    expect(p.getAll("tag_key")).toEqual(["env"]);
    expect(p.getAll("tag_value")).toEqual(["team\tpay=ments"]);
  });
});

describe("display helpers", () => {
  it("cuts a long ID in the middle, keeping its start and end", () => {
    const arn = "arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill";
    const cut = middleCut(arn, 32);
    expect(cut).toHaveLength(32);
    expect(cut.startsWith("arn:aws:lambda")).toBe(true);
    expect(cut.endsWith("nightly-backfill")).toBe(true);
    expect(cut).toContain("…");
    expect(middleCut("i-0f3c9a1b7e2d45c68", 32)).toBe("i-0f3c9a1b7e2d45c68");
  });

  it("counts the values past the shown five, including the ones the server left out", () => {
    const values = Array.from({ length: 9 }, (_, i) => ({ value: `v${i}`, label: `v${i}`, count: 1 }));
    expect(moreCount(values, { type: 14 }, "type")).toBe(4 + 14);
    expect(moreCount(values.slice(0, 3), null, "type")).toBe(0);
  });

  it("reads the key of a tag filter, a key holding = included", () => {
    expect(tagKeyOf(tagFilter("team", "payments"))).toBe("team");
    expect(tagKeyOf("env")).toBe("env");
    expect(tagKeyOf(tagFilter("a=b", "c"))).toBe("a=b");
    expect(tagText(tagFilter("a=b", "c "))).toBe("a=b=c ");
  });
});
