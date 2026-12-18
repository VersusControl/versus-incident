import { useEffect, useMemo, useState } from "react";
import { Link, useLocation, useSearchParams } from "react-router-dom";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { Download, Loader2, X } from "lucide-react";
import { SearchInput } from "@/components/SearchInput";
import { SkCard } from "@/components/Skeleton";
import type { PageWarning } from "@/components/PageWarnings";
import { useRetryUnlessForbidden } from "@/lib/access";
import { api, ApiError } from "@/lib/api";
import { accountListText, fmtNumber, pickerRegions } from "@/lib/awsEstate";
import {
  activeFilterCount,
  FILTER_GROUPS,
  defaultDir,
  resourcesApiQuery,
  resourcesCsvUrl,
  resourcesStateFromParams,
  resourcesStateToParams,
  searchText,
  tagKeyOf,
  tagKeySearchText,
  tagText,
  MAX_OPEN_TAG_KEYS,
  resourcesRetry,
  type FilterGroup,
  type ResourceListView,
  type ResourceSort,
  type ResourcesState,
} from "@/lib/awsResources";
import { AwsOff, AwsPage, NoAccounts, PageError, ScopeBar } from "../shared/AwsPage";
import { pageWarnings } from "../shared/coverageWarning";
import { useAwsAccounts } from "../shared/useAwsAccounts";
import { useAwsConnector } from "../shared/useAwsConnector";
import { FilterCard } from "./FilterCard";
import { ResourceTable } from "./ResourceTable";

// AWS / Resources: every resource the estate read, filtered by account,
// Region, type, VPC and tags, searched by name or ID, and sorted on the
// server. The filters, search, sort and page all live in the URL.

const SEARCH_DEBOUNCE_MS = 300;

/** The cursors of the pages before this one, kept with the history entry so Previous and Back agree. */
interface PageHistory {
  cursors?: string[];
}

function plural(n: number, one: string, many: string) {
  return n === 1 ? one : many;
}

/** "data and eu-south-2 not read in full", from the coverage the list carries. */
function partialText(view: ResourceListView): string {
  const accounts = (view.coverage?.accounts ?? []).filter((a) => a.read !== "read").map((a) => a.name || a.account || "");
  const regions = (view.coverage?.regions ?? []).filter((r) => r.read !== "read").map((r) => r.region || "");
  const names = [...accounts, ...regions].filter(Boolean);
  if (names.length === 0) return "Not every account read in full";
  return `${accountListText(names)} not read in full`;
}

/** What the list could not read in full, said behind the warnings icon in the top bar. */
function resourceWarnings(view: ResourceListView, state: ResourcesState, accountName: (id: string) => string): PageWarning[] {
  const pastScope = state.type.length + state.vpc.length + state.tag.length > 0 || searchText(state.q) !== "";
  const partial = view.total_capped || (pastScope && view.total_all != null && view.total_all_capped);
  const issuesPartial = cappedIssueAccounts(view, accountName);
  return pageWarnings(
    partial && {
      key: "partial",
      text: partialText(view),
      actions: (
        <Link to="/aws/coverage" className="text-link hover:underline" data-details>
          Details ›
        </Link>
      ),
      attrs: { "data-partial": "" },
    },
    issuesPartial.length > 0 && {
      key: "issues-partial",
      text: `Partial issue counts: ${accountListText(issuesPartial)}`,
      attrs: { "data-issues-partial": "" },
    },
  );
}

/** The accounts on this page whose open issues were read only in part, by name. */
function cappedIssueAccounts(view: ResourceListView, accountName: (id: string) => string): string[] {
  const names = (view.items ?? []).filter((i) => i.issues?.capped).map((i) => i.account_name || accountName(i.account));
  return [...new Set(names)];
}

function Chip({ text, onRemove }: { text: string; onRemove: () => void }) {
  return (
    <span className="inline-flex max-w-full items-center gap-1 rounded-full border border-accent/60 bg-accent/10 py-0.5 pl-2.5 pr-1 font-mono text-xs text-link" data-filter-chip>
      <span className="truncate" title={text}>
        {text}
      </span>
      <button type="button" className="rounded-full p-0.5 hover:bg-accent/20" aria-label={`Remove filter ${text}`} onClick={onRemove}>
        <X size={11} aria-hidden="true" />
      </button>
    </span>
  );
}

function CountLine({
  view,
  state,
  fetching,
  labelOf,
  onRemove,
}: {
  view: ResourceListView;
  state: ResourcesState;
  fetching: boolean;
  labelOf: (group: FilterGroup, value: string) => string;
  onRemove: (group: FilterGroup | "tag", value: string) => void;
}) {
  const plus = view.total_capped ? "+" : "";
  // total_all already holds the account and Region scope: only the other filters make an "of".
  const pastScope = state.type.length + state.vpc.length + state.tag.length > 0 || searchText(state.q) !== "";
  const of = pastScope && view.total_all != null ? view.total_all : null;
  const ofPlus = view.total_all_capped ? "+" : "";
  const chips = [
    ...FILTER_GROUPS.flatMap((g) => state[g].map((v) => ({ group: g as FilterGroup | "tag", value: v, text: labelOf(g, v) }))),
    ...state.tag.map((t) => ({ group: "tag" as const, value: t, text: tagText(t) })),
  ];
  return (
    <div data-count-line>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
        <p className="flex items-center gap-2 text-base font-semibold text-ink-50" aria-live="polite" data-count>
          {fetching && <Loader2 size={14} aria-label="Loading" className="animate-spin text-ink-300" />}
          <span>
            {fmtNumber(view.total)}
            {plus}
            {of !== null ? ` of ${fmtNumber(of)}${ofPlus}` : ""} {plural(of ?? view.total, "resource", "resources")}
          </span>
        </p>
        {chips.length > 0 && (
          <ul className="flex flex-wrap gap-2" aria-label="Active filters">
            {chips.map((c) => (
              <li key={`${c.group}:${c.value}`} className="max-w-full">
                <Chip text={c.text} onRemove={() => onRemove(c.group, c.value)} />
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

function BadQuery({ onClear }: { onClear: () => void }) {
  return (
    <section className="card flex flex-wrap items-center gap-3 p-4 text-sm text-ink-200" data-bad-query>
      These filters don't work together.
      <button type="button" className="btn" onClick={onClear}>
        Clear filters
      </button>
    </section>
  );
}

export function AwsResourcesPage() {
  const [params, setParams] = useSearchParams();
  const location = useLocation();
  const state = useMemo(() => resourcesStateFromParams(params), [params]);
  const history = ((location.state as PageHistory | null)?.cursors ?? []).filter((c) => typeof c === "string");
  const connector = useAwsConnector();
  const known = useAwsAccounts();
  const retry = useRetryUnlessForbidden();
  // Tag keys opened in the card; a key the URL filters on starts open, so its ticked value shows.
  const [openKeys, setOpenKeys] = useState<string[]>(() => [...new Set(state.tag.map(tagKeyOf))]);
  const [text, setText] = useState(state.q);
  // The card's tag key search: searched on the server once typing pauses.
  const [keyText, setKeyText] = useState("");
  const [keyQ, setKeyQ] = useState("");
  useEffect(() => {
    const t = setTimeout(() => setKeyQ(tagKeySearchText(keyText)), SEARCH_DEBOUNCE_MS);
    return () => clearTimeout(t);
  }, [keyText]);

  // An older link's tag=key=value filters are written back in the current form, so the URL shared next is unambiguous.
  useEffect(() => {
    if (params.has("tag")) setParams(resourcesStateToParams(state), { replace: true, state: location.state });
    // eslint-disable-next-line react-hooks/exhaustive-deps -- runs when the URL carries the old form
  }, [params]);

  // A change of filters, search or sort starts again from the first page.
  const go = (next: ResourcesState, replace = false) => setParams(resourcesStateToParams({ ...next, cursor: "", page: 1 }), { replace });

  // The search box writes the URL once typing pauses. A URL change from
  // elsewhere (Clear all, Back) writes the box; the box's own write does
  // not, so a short or space-ended entry stays as typed.
  useEffect(() => {
    if (searchText(text) !== state.q) setText(state.q);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- only a URL change copies into the box
  }, [state.q]);
  useEffect(() => {
    const q = searchText(text);
    if (q === searchText(state.q)) return;
    const t = setTimeout(
      () =>
        setParams((prev) => resourcesStateToParams({ ...resourcesStateFromParams(prev), q, cursor: "", page: 1 }), { replace: true }),
      SEARCH_DEBOUNCE_MS,
    );
    return () => clearTimeout(t);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- only the typed text starts a write
  }, [text]);

  const query = resourcesApiQuery(state, openKeys, keyQ);
  const on = connector === "on";
  const list = useQuery({
    queryKey: ["aws-resources", query],
    queryFn: () => api.awsResources(query),
    enabled: on,
    retry: resourcesRetry(retry),
    placeholderData: keepPreviousData,
  });
  const narrowed = activeFilterCount(state) > 0 || searchText(state.q) !== "";
  const badQuery = list.error instanceof ApiError && list.error.status === 400;

  // A cursor from before a sort or a new read is refused: start the list again.
  useEffect(() => {
    if (!badQuery || !state.cursor) return;
    setOpenKeys([]);
    go(state, true);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- reacts to the refusal only
  }, [badQuery, state.cursor]);

  const view = list.data;
  const facetLabel = (group: FilterGroup, value: string) => {
    const hit = view?.facets?.[group]?.find((v) => v.value === value);
    if (hit) return hit.label;
    return value;
  };
  const accountName = (id: string) => view?.facets?.account?.find((v) => v.value === id)?.label || known.name(id);

  const toggle = (group: FilterGroup | "tag", value: string) => {
    const cur = state[group];
    go({ ...state, [group]: cur.includes(value) ? cur.filter((v) => v !== value) : [...cur, value] });
  };
  const closeTagSearch = () => {
    setOpenKeys([]);
    setKeyText("");
    setKeyQ("");
  };
  const clearAll = () => {
    setText("");
    closeTagSearch();
    go({ ...state, account: [], region: [], type: [], vpc: [], tag: [], q: "" });
  };
  const sortBy = (key: ResourceSort) =>
    go({ ...state, sort: key, dir: state.sort === key ? (state.dir === "asc" ? "desc" : "asc") : defaultDir(key) });
  const next = () => {
    if (!view?.next_cursor) return;
    setParams(resourcesStateToParams({ ...state, cursor: view.next_cursor, page: state.page + 1 }), {
      state: { cursors: [...history, state.cursor] } satisfies PageHistory,
    });
  };
  const firstPage = () => setParams(resourcesStateToParams({ ...state, cursor: "", page: 1 }), { state: { cursors: [] } satisfies PageHistory });
  const prev = () => {
    // Without the earlier cursors (a shared link), Previous goes back to the first page.
    const before = history.length > 0 && state.page > 1 ? history[history.length - 1] : "";
    const page = before ? state.page - 1 : 1;
    setParams(resourcesStateToParams({ ...state, cursor: before, page }), {
      state: { cursors: before ? history.slice(0, -1) : [] } satisfies PageHistory,
    });
  };

  // The top bar and the card's Account and Region groups are one state.
  const scopeValue = (list: string[]) => (list.length === 0 ? "" : list.length === 1 ? list[0] : "\u0000several");
  // The selector lists the Regions that hold resources, not every Region read; a Region
  // in the URL stays listed so it can be cleared. The previous answer stays while a new one loads.
  const regions = pickerRegions(
    view?.regions ?? (view?.facets?.region ?? []).filter((r) => r.count !== 0).map((r) => r.value),
    state.region,
  );
  const regionsKnown = view !== undefined;

  let body: React.ReactNode;
  let showsList = false;
  if (connector === "off") body = <AwsOff />;
  else if (connector === "no-accounts") body = <NoAccounts />;
  else if (badQuery && !state.cursor) body = <BadQuery onClear={clearAll} />;
  else if (connector === "loading" || list.isPending || (badQuery && state.cursor)) {
    body = (
      <div className="grid gap-4 lg:grid-cols-[17rem_minmax(0,1fr)]" data-loading>
        <SkCard lines={8} />
        <SkCard lines={10} />
      </div>
    );
  } else if (list.isError && !view) {
    body = <PageError error={list.error} onRetry={() => void list.refetch()} retrying={list.isFetching} what="Resources" />;
  } else if (!view?.enabled) {
    body = <AwsOff />;
  } else {
    showsList = true;
    body = (
      <>
        <CountLine
          view={view}
          state={state}
          fetching={list.isFetching}
          labelOf={facetLabel}
          onRemove={toggle}
        />
        {/* On a wide screen the grid takes the rest of the window and both cards fill its row, so they end level; the filters scroll inside theirs. */}
        <div className="grid min-w-0 items-start gap-4 lg:min-h-[18rem] lg:flex-1 lg:grid-cols-[17rem_minmax(0,1fr)] lg:grid-rows-[minmax(0,1fr)]" data-resources-grid>
          <FilterCard
            facets={view.facets}
            selected={{ account: state.account, region: state.region, type: state.type, vpc: state.vpc }}
            tags={state.tag}
            openKeys={openKeys}
            loading={list.isFetching}
            keySearch={keyText}
            keySearchApplied={keyQ}
            onKeySearch={setKeyText}
            onToggle={toggle}
            onToggleTag={(t) => toggle("tag", t)}
            onOpenKey={(key, open) =>
              setOpenKeys((keys) => {
                const rest = keys.filter((k) => k !== key);
                return open ? [...rest, key].slice(-MAX_OPEN_TAG_KEYS) : rest;
              })
            }
            onClear={clearAll}
            canClear={activeFilterCount(state) > 0 || state.q !== ""}
          />
          <ResourceTable
            items={view.items ?? []}
            total={view.total}
            totalCapped={view.total_capped}
            page={state.page}
            hasNext={Boolean(view.next_cursor)}
            sort={state.sort}
            dir={state.dir}
            loading={list.isFetching}
            filtered={narrowed}
            accountName={accountName}
            onSort={sortBy}
            onPrev={prev}
            onNext={next}
            onFirst={firstPage}
            onClear={clearAll}
          />
        </div>
      </>
    );
  }

  // Shown when the pick is not one of the dropdown's options: several, or one the account list does not know.
  const pickedWords = (picked: string[], name: (v: string) => string, one: string, many: string) =>
    picked.length === 1 ? name(picked[0]) : `${picked.length} ${plural(picked.length, one, many)}`;
  return (
    <AwsPage title="Resources" crumbs={[{ label: "Resources" }]} fill warnings={showsList && view ? resourceWarnings(view, state, accountName) : []}>
      <ScopeBar
        accounts={known.accounts.map((a) => ({ id: a.account_id, name: a.display_name || a.account_id }))}
        regions={regions}
        regionsKnown={regionsKnown}
        account={scopeValue(state.account)}
        region={scopeValue(state.region)}
        accountPlaceholder={pickedWords(state.account, (v) => facetLabel("account", v), "account", "accounts")}
        regionPlaceholder={pickedWords(state.region, (v) => v, "region", "regions")}
        onAccount={(v) => go({ ...state, account: v ? [v] : [] })}
        onRegion={(v) => go({ ...state, region: v ? [v] : [] })}
      >
        <SearchInput value={text} onChange={setText} placeholder="Search name or ID" className="w-full max-w-xs flex-1 sm:w-64" />
        <a href={resourcesCsvUrl(state)} download className="btn" data-export-csv>
          <Download size={12} aria-hidden="true" />
          Export CSV
        </a>
      </ScopeBar>
      {body}
    </AwsPage>
  );
}
