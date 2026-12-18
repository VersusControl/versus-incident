import { useState } from "react";
import clsx from "clsx";
import { ChevronDown, ChevronRight, Search, X } from "lucide-react";
import { fmtNumber } from "@/lib/awsEstate";
import {
  FACET_TOP,
  tagFilter,
  tagKeyOf,
  tagValueOf,
  type FacetValue,
  type FilterGroup,
  type ResourceFacets,
  type TagKeyCount,
} from "@/lib/awsResources";

// The filter card: Account, Region, Type and VPC, each its top five values
// with counts and the rest behind "+ N more"; then Tags, whose keys open to
// their values. A value whose account or Region is not read yet says so,
// never a zero.

const GROUP_TITLE: Record<FilterGroup, string> = { account: "Account", region: "Region", type: "Type", vpc: "VPC" };
const GROUP_NOUN: Record<FilterGroup, [string, string]> = {
  account: ["account", "accounts"],
  region: ["region", "regions"],
  type: ["type", "types"],
  vpc: ["VPC", "VPCs"],
};

const plural = (n: number, [one, many]: [string, string]) => (n === 1 ? one : many);

/** A value the facets do not list (ticked from a link, or past the ones counted): no count to show. */
type ShownValue = FacetValue & { unlisted?: boolean };

function CountCell({ count, unlisted }: { count: number | null; unlisted?: boolean }) {
  if (unlisted) return <span className="shrink-0 text-2xs text-ink-400" data-unlisted-value>not listed</span>;
  if (count === null) return <span className="shrink-0 text-2xs text-ink-400" data-not-read>not read yet</span>;
  return <span className="shrink-0 font-mono text-xs tabular-nums text-ink-200">{fmtNumber(count)}</span>;
}

function ValueRow({ v, checked, onToggle, mono }: { v: ShownValue; checked: boolean; onToggle: () => void; mono?: boolean }) {
  const notRead = v.count === null;
  return (
    <li>
      <label className={clsx("flex min-w-0 cursor-pointer items-center gap-2 py-0.5 text-sm", notRead ? "text-ink-400" : "text-ink-100")} data-facet-value={v.value}>
        <input type="checkbox" className="shrink-0 accent-accent" checked={checked} onChange={onToggle} />
        {v.value === "" ? (
          // A tag set with no value: named, so the box has a label.
          <span className="min-w-0 flex-1 truncate italic text-ink-300" title="Empty value">
            empty
          </span>
        ) : (
          <span className={clsx("min-w-0 flex-1 truncate", mono && "font-mono text-xs")} title={v.label}>
            {v.label}
          </span>
        )}
        <CountCell count={v.count} unlisted={v.unlisted} />
      </label>
    </li>
  );
}

/**
 * The first five (or every value when expanded), plus every ticked value
 * they leave out, so a ticked box is never hidden. The server lists each
 * ticked value with its label (`selected`); only before its first answer is
 * a ticked value missing, and then it reads as itself, "not listed".
 */
function shownValues(values: FacetValue[], selected: string[], expanded: boolean): ShownValue[] {
  const top: ShownValue[] = expanded ? values : values.slice(0, FACET_TOP);
  const ticked = new Set([...selected, ...values.filter((v) => v.selected).map((v) => v.value)]);
  const extra = [...ticked]
    .filter((s) => !top.some((v) => v.value === s))
    .map((s): ShownValue => values.find((v) => v.value === s) ?? { value: s, label: s, count: null, unlisted: true });
  return [...top, ...extra];
}

/** Listed values not on screen, with the ones the server did not list. */
function hiddenCount(values: FacetValue[], shown: ShownValue[], more: Record<string, number> | null | undefined, group: string): number {
  const onScreen = shown.filter((v) => !v.unlisted).length;
  return Math.max(0, values.length - onScreen) + (more?.[group] ?? 0);
}

function MoreButton({ n, noun, onClick }: { n: number; noun: [string, string]; onClick: () => void }) {
  return (
    <button type="button" className="ml-6 mt-1 text-xs text-link hover:underline" onClick={onClick} data-more>
      + {fmtNumber(n)} more {plural(n, noun)}
    </button>
  );
}

function FacetGroup({
  group,
  values,
  more,
  selected,
  onToggle,
}: {
  group: FilterGroup;
  values: FacetValue[];
  more: Record<string, number> | null | undefined;
  selected: string[];
  onToggle: (value: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const unlisted = more?.[group] ?? 0;
  // A Region with no resources is left out unless ticked; one not read yet (no count) stays.
  const listed = group === "region" ? values.filter((v) => v.count !== 0 || v.selected || selected.includes(v.value)) : values;
  const shown = shownValues(listed, selected, expanded);
  const hidden = hiddenCount(listed, shown, more, group);
  const headingId = `facet-${group}`;
  return (
    <section className="border-t border-ink-500/40 px-4 py-3 first:border-t-0" aria-labelledby={headingId} data-facet={group}>
      <div className="mb-1 flex items-center justify-between">
        <h3 id={headingId} className="text-2xs font-medium uppercase tracking-wider text-ink-300">
          {GROUP_TITLE[group]}
        </h3>
        {expanded && (
          <button type="button" className="text-xs text-link hover:underline" onClick={() => setExpanded(false)}>
            Show less
          </button>
        )}
      </div>
      {shown.length === 0 ? (
        <p className="text-xs text-ink-400">—</p>
      ) : (
        <ul className={clsx(expanded && "max-h-64 overflow-auto pr-1")}>
          {shown.map((v) => (
            <ValueRow key={v.value} v={v} checked={selected.includes(v.value)} onToggle={() => onToggle(v.value)} mono={group === "vpc" && v.value !== "none"} />
          ))}
        </ul>
      )}
      {!expanded && hidden > 0 && <MoreButton n={hidden} noun={GROUP_NOUN[group]} onClick={() => setExpanded(true)} />}
      {expanded && unlisted > 0 && (
        <p className="ml-6 mt-1 text-xs text-ink-400" data-unlisted>
          + {fmtNumber(unlisted)} more
        </p>
      )}
    </section>
  );
}

function TagValues({
  tagKey,
  values,
  more,
  loading,
  selected,
  onToggle,
}: {
  tagKey: string;
  values: FacetValue[] | undefined;
  more: Record<string, number> | null | undefined;
  loading: boolean;
  selected: string[];
  onToggle: (tag: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  if (!values) {
    return (
      <p className="ml-6 py-1 text-xs text-ink-400" data-tag-values-state={loading ? "loading" : "hidden"}>
        {loading ? "Loading…" : "Values hidden"}
      </p>
    );
  }
  const ticked = selected.filter((t) => tagKeyOf(t) === tagKey).flatMap((t) => tagValueOf(t) ?? []);
  const shown = shownValues(values, ticked, expanded);
  const hidden = hiddenCount(values, shown, more, `tag:${tagKey}`);
  return (
    <div className="ml-6" data-tag-values={tagKey}>
      <ul className={clsx(expanded && "max-h-64 overflow-auto pr-1")}>
        {shown.map((v) => (
          <ValueRow key={v.value} v={v} checked={ticked.includes(v.value)} onToggle={() => onToggle(tagFilter(tagKey, v.value))} mono />
        ))}
      </ul>
      {!expanded && hidden > 0 && (
        <button type="button" className="mt-1 text-xs text-link hover:underline" onClick={() => setExpanded(true)} data-more>
          + {fmtNumber(hidden)} more {hidden === 1 ? "value" : "values"}
        </button>
      )}
      {expanded && (
        <button type="button" className="mt-1 text-xs text-link hover:underline" onClick={() => setExpanded(false)}>
          Show less
        </button>
      )}
    </div>
  );
}

/**
 * The Tags group. The key search runs on the server (`tag_key_q`), so it
 * finds keys past the 200 the list returns; the counts of matching and of
 * all keys come from the server too.
 */
function TagGroup({
  facets,
  selected,
  openKeys,
  loading,
  search,
  searchApplied,
  onSearch,
  onOpenKey,
  onToggle,
}: {
  facets: ResourceFacets;
  selected: string[];
  openKeys: string[];
  loading: boolean;
  search: string;
  /** The search the shown keys answer; the box may be ahead of it while typing. */
  searchApplied: string;
  onSearch: (text: string) => void;
  onOpenKey: (key: string, open: boolean) => void;
  onToggle: (tag: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const keys: TagKeyCount[] = facets.tag_keys ?? [];
  const searching = searchApplied !== "";
  const matching = facets.tag_keys_matching ?? keys.length + (facets.more?.tag_keys ?? 0);
  const allKeys = facets.tag_keys_total ?? matching;
  const listed = searching || expanded ? keys : keys.slice(0, FACET_TOP);
  const hidden = Math.max(0, matching - listed.length);
  // A key with a ticked value or opened stays in view, listed or not.
  const kept = [...new Set([...selected.map(tagKeyOf), ...openKeys])]
    .filter((k) => !listed.some((l) => l.key === k))
    .map((k): TagKeyCount & { unlisted?: boolean } => keys.find((l) => l.key === k) ?? { key: k, count: 0, unlisted: true });
  const shown: Array<TagKeyCount & { unlisted?: boolean }> = [...listed, ...kept];
  return (
    <section className="border-t border-ink-500/40 px-4 py-3" aria-labelledby="facet-tags" data-facet="tags">
      <div className="mb-2 flex items-center justify-between">
        <h3 id="facet-tags" className="text-2xs font-medium uppercase tracking-wider text-ink-300">
          Tags
        </h3>
        {expanded && !searching && (
          <button type="button" className="text-xs text-link hover:underline" onClick={() => setExpanded(false)}>
            Show less
          </button>
        )}
      </div>
      <div className="relative mb-2">
        <Search size={12} aria-hidden className="absolute left-2.5 top-1/2 -translate-y-1/2 text-ink-400" />
        <input className="input pl-7 pr-7" placeholder="Search tags" aria-label="Search tags" value={search} onChange={(e) => onSearch(e.target.value)} />
        {search && (
          <button type="button" aria-label="Clear tag search" className="absolute right-2 top-1/2 -translate-y-1/2 text-ink-400 hover:text-ink-100" onClick={() => onSearch("")}>
            <X size={12} aria-hidden />
          </button>
        )}
      </div>
      {shown.length === 0 ? (
        <p className="text-xs text-ink-400" data-tags-empty>
          No tags
        </p>
      ) : (
        <ul className={clsx((expanded || searching) && "max-h-80 overflow-auto pr-1")}>
          {shown.map((k) => {
            const open = openKeys.includes(k.key);
            return (
              <li key={k.key} data-tag-key={k.key}>
                <button
                  type="button"
                  className="flex w-full min-w-0 items-center gap-2 py-0.5 text-left text-sm text-ink-100"
                  aria-expanded={open}
                  onClick={() => onOpenKey(k.key, !open)}
                >
                  {open ? <ChevronDown size={14} aria-hidden className="shrink-0 text-ink-300" /> : <ChevronRight size={14} aria-hidden className="shrink-0 text-ink-300" />}
                  <span className="min-w-0 flex-1 truncate font-mono text-xs" title={k.key}>
                    {k.key}
                  </span>
                  {/* Named from its text, "team 68 resources": the space keeps key and count apart, and the name holds the visible text. */}
                  {" "}
                  {k.unlisted ? (
                    <span className="shrink-0 text-2xs text-ink-400">not listed</span>
                  ) : (
                    <span className="shrink-0 font-mono text-xs tabular-nums text-ink-300">
                      {fmtNumber(k.count)}
                      <span className="sr-only">{k.count === 1 ? " resource" : " resources"}</span>
                    </span>
                  )}
                </button>
                {open && (
                  <TagValues tagKey={k.key} values={facets.tag_values?.[k.key]} more={facets.more} loading={loading} selected={selected} onToggle={onToggle} />
                )}
              </li>
            );
          })}
        </ul>
      )}
      {hidden > 0 && (expanded || searching ? (
        <p className="ml-6 mt-1 text-xs text-ink-400" data-unlisted>
          + {fmtNumber(hidden)} more
        </p>
      ) : (
        <MoreButton n={hidden} noun={["key", "keys"]} onClick={() => setExpanded(true)} />
      ))}
      {searching && (
        <p className="mt-1 text-xs text-ink-400" data-tag-matches>
          {fmtNumber(matching)} of {fmtNumber(allKeys)} keys match
        </p>
      )}
    </section>
  );
}

export function FilterCard({
  facets,
  selected,
  tags,
  openKeys,
  loading,
  keySearch,
  keySearchApplied,
  onKeySearch,
  onToggle,
  onToggleTag,
  onOpenKey,
  onClear,
  canClear,
}: {
  facets: ResourceFacets;
  selected: Record<FilterGroup, string[]>;
  tags: string[];
  openKeys: string[];
  loading: boolean;
  keySearch: string;
  keySearchApplied: string;
  onKeySearch: (text: string) => void;
  onToggle: (group: FilterGroup, value: string) => void;
  onToggleTag: (tag: string) => void;
  onOpenKey: (key: string, open: boolean) => void;
  onClear: () => void;
  canClear: boolean;
}) {
  return (
    <aside className="card flex min-w-0 flex-col self-start overflow-hidden lg:self-stretch" aria-labelledby="resource-filters" data-filter-card>
      <div className="card-header shrink-0">
        <h2 id="resource-filters" className="card-title">
          Filters
        </h2>
        {canClear && (
          <button type="button" className="text-xs text-link hover:underline" onClick={onClear} data-clear-all>
            Clear all
          </button>
        )}
      </div>
      {/* The groups scroll on their own when they outgrow the card; the header stays. */}
      <div className="min-h-0 flex-1 overflow-y-auto" data-filter-scroll>
      {(["account", "region", "type", "vpc"] as const).map((g) => (
        <FacetGroup
          key={g}
          group={g}
          values={facets[g] ?? []}
          more={facets.more}
          selected={selected[g]}
          onToggle={(v) => onToggle(g, v)}
        />
      ))}
      <TagGroup
        facets={facets}
        selected={tags}
        openKeys={openKeys}
        loading={loading}
        search={keySearch}
        searchApplied={keySearchApplied}
        onSearch={onKeySearch}
        onOpenKey={onOpenKey}
        onToggle={onToggleTag}
      />
      </div>
    </aside>
  );
}
