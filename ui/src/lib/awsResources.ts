// The AWS Resources list: the server's JSON, the page's state as it lives in
// the URL, and the query the page sends. Every filter is a repeated URL
// parameter, so a link or the back button brings the same list back.

import type { AccountRead, IssueSeverity } from "./awsEstate";

export const RESOURCES_PATH = "/api/admin/aws/resources";
export const RESOURCES_PAGE_SIZE = 50;
/** How many values a filter group shows before "+ N more". */
export const FACET_TOP = 5;
const SEARCH_MIN = 2;
const SEARCH_MAX = 200;
const TAG_KEY_SEARCH_MAX = 100;

// ---------- Server JSON ----------

/** A resource's open issues. `capped`: its account holds more than one read takes, so the counts are lower bounds. */
export interface ResourceIssues {
  top?: IssueSeverity;
  count: number;
  by_severity: Partial<Record<IssueSeverity, number>> | null;
  capped: boolean;
}

export interface ResourceItem {
  arn: string;
  id: string;
  /** Empty when the resource has no name of its own to show. */
  name: string;
  type: string;
  type_label: string;
  account: string;
  account_name?: string;
  region: string;
  vpc: string;
  /** Null when the issues were not read. */
  issues: ResourceIssues | null;
}

/**
 * A filter value. A null count is not read yet, never zero. A ticked value
 * is always listed, `selected`, with its label, even past the 200 the group
 * lists or with no rows (count 0).
 */
export interface FacetValue {
  value: string;
  label: string;
  count: number | null;
  selected?: boolean;
}

export interface TagKeyCount {
  key: string;
  count: number;
}

export interface ResourceFacets {
  account: FacetValue[];
  region: FacetValue[];
  type: FacetValue[];
  vpc: FacetValue[];
  /** The keys matching `tag_key_q` (every key without one), the most first, at most 200. */
  tag_keys: TagKeyCount[];
  /** How many keys match `tag_key_q`, or every key without one. */
  tag_keys_matching?: number;
  /** Every key, searched or not. */
  tag_keys_total?: number;
  /** Values of the keys asked for in `tag_key_values`, only for keys whose values may be shown. */
  tag_values?: Record<string, FacetValue[]> | null;
  /** Per group ("account", "tag_keys", "tag:team"), the values not listed (ticked ones are always listed). */
  more?: Record<string, number> | null;
}

export interface ResourceCoverageState {
  account?: string;
  name?: string;
  region?: string;
  read: AccountRead;
  reason?: string;
}

export interface ResourceListView {
  enabled: boolean;
  items: ResourceItem[];
  total: number;
  /** An account or Region in the list was not read in full: the total is a lower bound. */
  total_capped: boolean;
  /** Resources in the scope's accounts and Regions, before type, VPC, tag and search filters: the "of 353". */
  total_all?: number;
  total_all_capped?: boolean;
  next_cursor: string | null;
  facets: ResourceFacets;
  coverage: { accounts: ResourceCoverageState[]; regions: ResourceCoverageState[] };
  /** Regions holding at least one resource in the readable accounts, whatever the filters; may hold "global" and "unknown". */
  regions?: string[];
}

/** One row of the Overview's Resources card. */
export interface ResourceTypeCount {
  type: string;
  label: string;
  count: number;
}

// ---------- Page state ----------

export type ResourceSort = "name" | "type" | "account" | "region" | "issues";
export type SortDirection = "asc" | "desc";
export const FILTER_GROUPS = ["account", "region", "type", "vpc"] as const;
export type FilterGroup = (typeof FILTER_GROUPS)[number];

const SORTS: readonly ResourceSort[] = ["name", "type", "account", "region", "issues"];

export interface ResourcesState {
  account: string[];
  region: string[];
  type: string[];
  vpc: string[];
  /** A tag filter: the key alone (has the tag), or `tagFilter(key, value)`. */
  tag: string[];
  q: string;
  sort: ResourceSort;
  dir: SortDirection;
  cursor: string;
  /** The page the cursor opens, from 1; it numbers the rows shown. */
  page: number;
}

/** Issues sort most first; every other column from A. */
export function defaultDir(sort: ResourceSort): SortDirection {
  return sort === "issues" ? "desc" : "asc";
}

export function resourcesStateFromParams(params: URLSearchParams): ResourcesState {
  const list = (k: FilterGroup) => params.getAll(k).filter((v) => v !== "");
  const sortRaw = params.get("sort") as ResourceSort | null;
  const sort: ResourceSort = sortRaw && SORTS.includes(sortRaw) ? sortRaw : "issues";
  const dirRaw = params.get("dir");
  const dir: SortDirection = dirRaw === "asc" || dirRaw === "desc" ? dirRaw : defaultDir(sort);
  const cursor = params.get("cursor") ?? "";
  const pageRaw = Number(params.get("page"));
  const page = cursor && Number.isInteger(pageRaw) && pageRaw > 1 ? pageRaw : 1;
  return {
    account: list("account"),
    region: list("region"),
    type: list("type"),
    vpc: list("vpc"),
    tag: tagsFromParams(params),
    q: (params.get("q") ?? "").slice(0, SEARCH_MAX),
    sort,
    dir,
    cursor,
    page,
  };
}

export function resourcesStateToParams(s: ResourcesState): URLSearchParams {
  const p = new URLSearchParams();
  appendFilters(p, s);
  if (s.q) p.set("q", s.q);
  if (s.sort !== "issues" || s.dir !== "desc") {
    p.set("sort", s.sort);
    p.set("dir", s.dir);
  }
  if (s.cursor) {
    p.set("cursor", s.cursor);
    if (s.page > 1) p.set("page", String(s.page));
  }
  return p;
}

/** Filters, not the search: what the count line's chips and Clear all cover. */
export function activeFilterCount(s: ResourcesState): number {
  return s.account.length + s.region.length + s.type.length + s.vpc.length + s.tag.length;
}

/** The search as the server takes it: trimmed, 2 to 200 characters, else none. */
export function searchText(q: string): string {
  const t = q.trim().slice(0, SEARCH_MAX);
  return t.length >= SEARCH_MIN ? t : "";
}

// A tag filter is the key alone, or the key and value with a tab between:
// a key or value may hold "=", a tab never shows in either. The URL, the
// request and the CSV link all carry it as `tag_key=<key>` and
// `tag_value=<key><TAB><value>`, untrimmed.
const TAG_SEP = "\t";

export function tagFilter(key: string, value: string): string {
  return `${key}${TAG_SEP}${value}`;
}

export function tagKeyOf(tag: string): string {
  const i = tag.indexOf(TAG_SEP);
  return i < 0 ? tag : tag.slice(0, i);
}

/** The value a filter asks for, or null for a key-only filter. */
export function tagValueOf(tag: string): string | null {
  const i = tag.indexOf(TAG_SEP);
  return i < 0 ? null : tag.slice(i + 1);
}

/** "team=payments", "env", 'team=""' for an empty value: how a chip reads a filter. */
export function tagText(tag: string): string {
  const value = tagValueOf(tag);
  if (value === null) return tag;
  return `${tagKeyOf(tag)}=${value === "" ? '""' : value}`;
}

/** Tag filters from the URL; an older link's `tag=key` or `tag=key=value` (split at the first "=") still reads. */
function tagsFromParams(params: URLSearchParams): string[] {
  const out = [
    ...params.getAll("tag_key").filter((k) => k !== ""),
    ...params.getAll("tag_value").filter((t) => t.indexOf(TAG_SEP) > 0),
  ];
  for (const old of params.getAll("tag")) {
    const i = old.indexOf("=");
    if (old === "" || i === 0) continue;
    out.push(i < 0 ? old : tagFilter(old.slice(0, i), old.slice(i + 1)));
  }
  return [...new Set(out)];
}

function appendFilters(p: URLSearchParams, s: ResourcesState) {
  for (const k of FILTER_GROUPS) for (const v of s[k]) p.append(k, v);
  for (const t of s.tag) if (tagValueOf(t) === null) p.append("tag_key", t);
  for (const t of s.tag) if (tagValueOf(t) !== null) p.append("tag_value", t);
}

function filterParams(s: ResourcesState): URLSearchParams {
  const p = new URLSearchParams();
  appendFilters(p, s);
  const q = searchText(s.q);
  if (q) p.set("q", q);
  p.set("sort", s.sort);
  p.set("dir", s.dir);
  return p;
}

/** The tag key search as the server takes it: trimmed, at most 100 characters. */
export function tagKeySearchText(q: string): string {
  return q.trim().slice(0, TAG_KEY_SEARCH_MAX);
}

/** The list request: filters, sort, one page of 50, the tag keys whose values to count and the tag key search. */
export function resourcesApiQuery(s: ResourcesState, tagKeyValues: readonly string[], tagKeyQ = ""): string {
  const p = filterParams(s);
  for (const k of tagKeyValues) p.append("tag_key_values", k);
  const keyQ = tagKeySearchText(tagKeyQ);
  if (keyQ) p.set("tag_key_q", keyQ);
  p.set("limit", String(RESOURCES_PAGE_SIZE));
  if (s.cursor) p.set("cursor", s.cursor);
  return p.toString();
}

/** The CSV download of the current filters: every page from the first. */
export function resourcesCsvUrl(s: ResourcesState): string {
  const p = filterParams(s);
  p.set("format", "csv");
  return `${RESOURCES_PATH}?${p.toString()}`;
}

// ---------- Display ----------

/** "arn:aws:lambda:eu…:nightly-backfill": the start and end kept, the middle cut. */
export function middleCut(text: string, max: number): string {
  if (text.length <= max) return text;
  const keep = max - 1;
  const head = Math.ceil(keep * 0.45);
  return `${text.slice(0, head)}…${text.slice(text.length - (keep - head))}`;
}

/** Fewest characters a cut ID keeps, however narrow its column. */
export const ID_MIN = 8;

/**
 * How many characters of a fixed-width ID fit the room its cell gives: the
 * cell's width less the copy button and the gap before it, divided by one
 * character's width, between ID_MIN and `max`.
 */
export function idCharsThatFit({ cell, char, button, gap, max }: { cell: number; char: number; button: number; gap: number; max: number }): number {
  if (!(cell > 0) || !(char > 0)) return max;
  const room = cell - (button > 0 ? button + gap : 0);
  return Math.max(ID_MIN, Math.min(max, Math.floor(room / char)));
}

/** Values past the first five, with those the server did not list. */
export function moreCount(values: readonly unknown[], more: Record<string, number> | null | undefined, group: string): number {
  return Math.max(0, values.length - FACET_TOP) + (more?.[group] ?? 0);
}

/** The most severe severity with a count, when the server named none. */
export function topSeverity(issues: ResourceIssues): IssueSeverity | null {
  if (issues.top) return issues.top;
  for (const s of ["critical", "high", "medium", "low"] as const) if ((issues.by_severity?.[s] ?? 0) > 0) return s;
  return null;
}

/**
 * A retry rule for the list: a refused query (400) is never asked again, it
 * would be refused again; anything else follows `base`.
 */
export function resourcesRetry(base: (failureCount: number, error: unknown) => boolean) {
  return (failureCount: number, error: unknown): boolean => {
    if ((error as { status?: unknown } | null)?.status === 400) return false;
    return base(failureCount, error);
  };
}

/** How many tag keys may be open at once: the server counts the values of at most 20. */
export const MAX_OPEN_TAG_KEYS = 20;
