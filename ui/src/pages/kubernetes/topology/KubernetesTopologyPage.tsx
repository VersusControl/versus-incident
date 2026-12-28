import { Fragment, useCallback, useMemo, useRef, useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import { keepPreviousData } from "@tanstack/react-query";
import { busyButtonProps } from "@/lib/busyButton";
import clsx from "clsx";
import { ChevronRight } from "lucide-react";
import { SkCard } from "@/components/Skeleton";
import { DetailsDrawer } from "@/components/topology/DetailsDrawer";
import { ListTable, type ListRow } from "@/components/topology/ListTable";
import { MapListSwitch } from "@/components/topology/MapListSwitch";
import { MAP_TOOLBAR_HEIGHT } from "@/components/topology/viewport";
import { ApiError, type KubernetesResource } from "@/lib/api";
import { kubernetesFailureCode, kubernetesInventoryNotReady } from "@/lib/kubernetesContinuity";
import { kubernetesWarmingRetryInterval } from "@/lib/kubernetesFailureBackoff";
import { kubernetesHistoryStoreDown, refreshFailureLabel } from "@/lib/kubernetesLiveFailure";
import { createKubernetesTopologyApi, refNamespace, resourceCardId, type KubernetesTopologyCard, type KubernetesTopologyLevel, type KubernetesTopologyQuery, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { useKubernetesCluster, useKubernetesQuery } from "@/lib/useKubernetesCluster";
import { FocusMap } from "./FocusMap";
import { GroupsMap } from "./GroupsMap";
import { NamespacesMap } from "./NamespacesMap";
import { cardHealth, cardKind, cardName, cardResource, cardSubtitle, healthDot, healthText, replicaText } from "./cardText";
import { drawnResources, filterView, panelGroups, parseShown, resourceTotal, shownParam, unreadKinds, viewKindCounts, type ShownKinds } from "./kindFilter";
import { KindFilterPanel } from "./KindFilterPanel";
import { TopologySearch } from "./TopologySearch";

// Kubernetes / Topology: never the whole cluster. Namespaces first, then the
// apps inside one namespace (or one app's resources), then one resource, what
// it links to directly and the chain of what it owns. Every view is in the
// URL (level, namespace, group, ref as Kind/ns/name, kinds), so it can be
// shared; a `hops` left in an older link is ignored.
// An answer holds every card of its view, up to the server's bound; the map
// draws them all, fitted, and the Filters panel hides kinds on the answer
// already read.

/** The level the URL asks for, stepping back to one it has the parameters for. */
function parseLevel(v: string | null, namespace: string, ref: string): KubernetesTopologyLevel {
  if (v === "focus" && ref) return "focus";
  if ((v === "groups" || v === "focus") && namespace) return "groups";
  if (v === null && ref) return "focus";
  return "namespaces";
}

/** Phone width: the map is wider than the screen, so the page opens in the List view. */
function isPhoneWidth(): boolean {
  return typeof window !== "undefined" && typeof window.matchMedia === "function" && window.matchMedia("(max-width: 639px)").matches;
}

/** The parameters that say which level and place the map shows; changing one is a step Back can undo. */
const PLACE = ["level", "namespace", "group", "ref"] as const;

function useTopologyParams() {
  const [params, setParams] = useSearchParams();
  const namespace = params.get("namespace") ?? "";
  const ref = params.get("ref") ?? "";
  const show = params.get("show");
  // The kinds chosen, from the address alone; parsed once per value, so a re-render keeps the same choice.
  const kinds = params.get("kinds");
  const shown = useMemo(() => parseShown(kinds), [kinds]);
  const set = useCallback(
    (changes: Record<string, string | null>) => {
      // A move to another level or place is its own history entry; kinds, the selection and Map/List replace it.
      const moves = PLACE.some((k) => k in changes && (changes[k] || null) !== params.get(k));
      setParams(
        (current) => {
          const next = new URLSearchParams(current);
          for (const [k, v] of Object.entries(changes)) {
            if (v === null || v === "") next.delete(k);
            else next.set(k, v);
          }
          return next;
        },
        { replace: !moves },
      );
    },
    [params, setParams],
  );
  return {
    level: parseLevel(params.get("level"), namespace, ref),
    namespace,
    group: params.get("group") ?? "",
    ref,
    shown,
    // An explicit choice wins; with none, a phone opens the List view.
    list: show === "list" || (show === null && isPhoneWidth()),
    selected: params.get("sel"),
    set,
  };
}

function Notice({ children, tone = "plain", role = "status", attrs }: { children: ReactNode; tone?: "plain" | "warn" | "dashed"; role?: "status" | "alert"; attrs?: Record<string, string | boolean> }) {
  return (
    <section role={role} className={clsx("card p-4 text-sm", tone === "dashed" ? "border-dashed text-ink-200" : tone === "warn" ? "text-sev-warning-text" : "text-ink-200")} {...attrs}>
      {children}
    </section>
  );
}

/** A step of the path: its name, and the level it is (Namespace, App, the resource's kind), so steps that share a name read apart. */
interface Crumb {
  level?: string;
  label: string;
  go?: () => void;
}

function CrumbText({ c }: { c: Crumb }) {
  return (
    <>
      {c.level && <span className="text-xs font-normal text-ink-200" data-crumb-level>{c.level}</span>}
      {c.level && " "}
      {c.label}
    </>
  );
}

function Breadcrumbs({ crumbs }: { crumbs: Crumb[] }) {
  return (
    <nav aria-label="Topology path" className="min-w-0">
      <ol className="flex min-w-0 flex-wrap items-center gap-1 text-sm">
        {crumbs.map((c, i) => (
          <Fragment key={i}>
            {i > 0 && (
              <li aria-hidden="true" className="text-ink-400">
                <ChevronRight size={14} />
              </li>
            )}
            <li className="min-w-0 max-w-[16rem] truncate">
              {c.go ? (
                <button type="button" className="text-link hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-link" onClick={c.go}>
                  <CrumbText c={c} />
                </button>
              ) : (
                <span aria-current="page" className="font-medium text-ink-50">
                  <CrumbText c={c} />
                </span>
              )}
            </li>
          </Fragment>
        ))}
      </ol>
    </nav>
  );
}

function FocusDetails({ card, onFocus, onOpen }: { card: KubernetesTopologyCard; onFocus?: () => void; onOpen?: () => void }) {
  const health = cardHealth(card);
  const dot = healthDot(health);
  const folded = Object.entries(card.collapsed?.kinds ?? {}).filter(([, n]) => n > 0);
  const replicas = replicaText(card);
  return (
    <div className="card bg-surface-raised p-4 pr-10" data-focus-details={card.id}>
      <p className="break-words text-sm font-semibold text-ink-50 [overflow-wrap:anywhere]">{cardName(card)}</p>
      <dl className="mt-3 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1 text-xs">
        <dt className="text-ink-200">Kind</dt>
        <dd className="text-ink-100">{cardKind(card)}</dd>
        {card.namespace && (
          <>
            <dt className="text-ink-200">Namespace</dt>
            <dd className="break-words text-ink-100">{card.namespace}</dd>
          </>
        )}
        {health && (
          <>
            <dt className="text-ink-200">Health</dt>
            {/* The word stays in the body text colour, which reads in both themes; the dot carries the colour. */}
            <dd className="flex items-center gap-1.5 text-ink-100" data-health={health}>
              {dot && <span aria-hidden="true" className={clsx("h-2 w-2 shrink-0 rounded-full", dot === "critical" ? "bg-sev-critical" : "bg-sev-warn")} data-health-dot={dot} />}
              {healthText(health)}
            </dd>
          </>
        )}
        {replicas && (
          <>
            <dt className="text-ink-200">Replicas</dt>
            <dd className={clsx("tabular-nums", replicas.alert ? "text-sev-critical-text" : "text-ink-100")}>{replicas.text}</dd>
          </>
        )}
        {card.kind === "Pod" && card.type === "resource" && (
          <>
            {card.status && (
              <>
                <dt className="text-ink-200">Status</dt>
                <dd className="text-ink-100">{card.status}</dd>
              </>
            )}
            <dt className="text-ink-200">Restarts</dt>
            <dd className="tabular-nums text-ink-100">{(card.restarts ?? 0).toLocaleString()}</dd>
          </>
        )}
        {folded.map(([kind, n]) => (
          <Fragment key={kind}>
            <dt className="text-ink-200">{kind}</dt>
            <dd className="tabular-nums text-ink-100">{n.toLocaleString()}</dd>
          </Fragment>
        ))}
      </dl>
      {card.members && card.members.length > 0 && (
        <ul className="mt-3 space-y-1 text-xs text-ink-100" aria-label="Members" data-members>
          {card.members.map((m) => (
            <li key={m.ref} className="break-words [overflow-wrap:anywhere]">
              <span className="text-ink-200">{m.kind}</span> {m.name}
            </li>
          ))}
        </ul>
      )}
      {(onFocus || onOpen) && (
        <div className="mt-4 flex flex-wrap gap-2">
          {onFocus && (
            <button type="button" className="btn" onClick={onFocus}>
              Focus here
            </button>
          )}
          {onOpen && (
            <button type="button" className="btn" onClick={onOpen}>
              Details
            </button>
          )}
        </div>
      )}
    </div>
  );
}

/** The Workloads list the "+N more Pods" card opens: one kind in one namespace, run by one workload (`owner`, as `Kind/name`). */
export interface WorkloadsFilter {
  namespace?: string;
  kind: string;
  owner: string;
}

export function KubernetesTopologyPage({ onSelectResource, onOpenWorkloads }: { onSelectResource?: (resource: KubernetesResource) => void; onOpenWorkloads?: (filter: WorkloadsFilter) => void }) {
  const p = useTopologyParams();
  const { set } = p;
  const { cluster } = useKubernetesCluster();
  const client = useMemo(() => createKubernetesTopologyApi(cluster), [cluster]);
  const query: KubernetesTopologyQuery = useMemo(
    () => ({
      level: p.level,
      namespace: p.level === "namespaces" ? undefined : p.namespace || undefined,
      group: p.level === "groups" ? p.group || undefined : undefined,
      ref: p.level === "focus" ? p.ref : undefined,
    }),
    [p.level, p.namespace, p.group, p.ref],
  );
  const topology = useKubernetesQuery<KubernetesTopologyView>(
    {
      queryKey: ["kubernetes-topology", query],
      queryFn: ({ signal }) => client.topology(query, signal),
      retry: false,
      placeholderData: keepPreviousData,
      // While the inventory warms up after a restart, ask again on the server's cadence.
      refetchInterval: (q) => kubernetesWarmingRetryInterval(q.state.error) ?? false,
    },
    undefined,
    // A topology answer is drawn from the published inventory, so it is shown as it comes.
    () => true,
  );
  const view = topology.data;
  const placeholder = topology.isPlaceholderData;
  const searchBox = useRef<HTMLInputElement>(null);
  const openNamespace = useCallback((namespace: string) => set({ level: "groups", namespace, group: null, ref: null, sel: null }), [set]);
  const openGroup = useCallback((group: string) => set({ level: "groups", group, ref: null, sel: null }), [set]);
  // A resource in another namespace (an outside card, a search match) opens with its own namespace, out of any app.
  const focusOn = useCallback(
    (ref: string) => {
      const namespace = refNamespace(ref);
      set({ level: "focus", ref, namespace: namespace || null, sel: null, ...(namespace !== p.namespace ? { group: null } : {}) });
    },
    [set, p.namespace],
  );
  const select = useCallback((id: string) => set({ sel: id }), [set]);
  const setShown = useCallback(
    (shown: ShownKinds) => {
      set({ kinds: shownParam(shown) });
    },
    [set],
  );
  // The panel is open on a wide screen and folded on a phone until the reader says otherwise.
  const [filtersOpen, setFiltersOpen] = useState(() => !isPhoneWidth());
  const closeDrawer = useCallback(() => set({ sel: null }), [set]);

  const focusId = p.level === "focus" ? resourceCardId(p.ref) : "";
  // Every kind is counted on the whole answer; the map and the list draw only the kinds shown.
  const kindCounts = useMemo(() => (view ? viewKindCounts(view) : {}), [view]);
  const unread = useMemo(() => (view ? unreadKinds(view) : []), [view]);
  const filtered = useMemo(() => (view ? filterView(view, p.shown, focusId || undefined) : null), [view, p.shown, focusId]);
  const shownView = filtered?.view;
  // A refresh of the same place and kinds keeps the reader's view of the map; read from the answer drawn, so a held answer keeps its own.
  const fitKey = view ? [view.level, view.namespace ?? "", view.group ?? "", view.ref ?? "", shownParam(p.shown)].join("|") : "";
  // An answer read mid-sync is incomplete; the complete one that replaces it fits the map once more.
  const settled = !view?.sync || (!view.sync.partial && view.sync.state !== "syncing");
  // The "+N more" card opens the Workloads list of what the workload it hangs under runs: its kind, in its namespace.
  const openMore = useMemo(() => {
    if (!onOpenWorkloads || !view) return undefined;
    return (c: KubernetesTopologyCard) => {
      const parent = c.parent ? view.cards.find((x) => x.id === c.parent) : undefined;
      // `res:Kind/ns/name` (the parent card) or `more:Kind/ns/name/Pod` (the card itself) names the workload when the answer does not draw it.
      const [kind, , name] = (parent?.ref ?? (c.parent ?? c.id).replace(/^(res|more):/, "")).split("/");
      onOpenWorkloads({ namespace: c.namespace || parent?.namespace || undefined, kind: c.kind || "Pod", owner: `${parent?.kind ?? kind}/${parent?.name ?? name}` });
    };
  }, [onOpenWorkloads, view]);
  const focusCard = p.level === "focus" && view?.level === "focus" ? view.cards.find((c) => c.id === focusId) : undefined;
  const groupCard = view?.level === "groups" && p.group && view.group === p.group ? view.cards.find((c) => c.type === "group" && c.group === p.group) : undefined;
  const groupName = p.level !== "namespaces" && p.group ? (groupCard ? cardName(groupCard) : cardName({ id: "", type: "group", name: p.group, group: p.group, broken: 0 })) : "";
  const crumbs: Crumb[] = [{ label: "Cluster", go: p.level === "namespaces" ? undefined : () => set({ level: "namespaces", namespace: null, group: null, ref: null, sel: null }) }];
  if (p.level !== "namespaces" && p.namespace)
    crumbs.push({ level: "Namespace", label: p.namespace, go: p.level === "groups" && !p.group ? undefined : () => set({ level: "groups", group: null, ref: null, sel: null }) });
  if (groupName) crumbs.push({ level: "App", label: groupName, go: p.level === "groups" ? undefined : () => set({ level: "groups", ref: null, sel: null }) });
  if (p.level === "focus") crumbs.push({ level: focusCard ? cardKind(focusCard) : p.ref.split("/")[0] || "Resource", label: focusCard?.name ?? p.ref.split("/")[2] ?? "Resource" });

  const backUp = p.namespace ? () => set({ level: "groups", group: null, ref: null, sel: null }) : () => set({ level: "namespaces", ref: null, sel: null });
  const error = topology.error;
  const gone = error instanceof ApiError && error.status === 404 && kubernetesFailureCode(error) === "topology_resource_gone";
  // A current "gone" answer wins over any earlier map still held: the resource or app is no longer there to draw.
  const deleted = gone || (p.level === "focus" && view !== undefined && !placeholder && view.level === "focus" && !focusCard);
  const denied = !view && error instanceof ApiError && error.status === 403 && kubernetesFailureCode(error) === "cluster_permission_denied";

  // What the view draws: its cards in the level's unit, then the resources inside the drawn cards out of the whole view.
  const unit = view?.level === "namespaces" ? "namespaces" : view?.level === "groups" && !view.group ? "apps" : "resources";
  const containers = unit === "namespaces" ? (view?.cards.filter((c) => c.type === "namespace").length ?? 0) : unit === "apps" ? (view?.cards.filter((c) => c.type === "group").length ?? 0) : 0;
  const total = resourceTotal(kindCounts, unread);
  const drawn = shownView ? drawnResources(shownView) : 0;
  const summary = (
    <span className="tabular-nums" data-shown-count>
      {view?.truncated
        ? `Showing ${view.truncated.shown.toLocaleString()} of ${view.truncated.total.toLocaleString()} ${unit}`
        : `${containers > 0 ? `${containers.toLocaleString()} ${containers === 1 ? unit.slice(0, -1) : unit}, ` : ""}${drawn.toLocaleString()} of ${total.toLocaleString()} resources shown`}
    </span>
  );

  let body: ReactNode;
  // A map is drawn beside the Filters panel: only then does the panel scroll inside the map's height.
  let mapped = false;
  let drawer: { title: string; content: ReactNode } | null = null;
  if (deleted) {
    body = (
      <Notice tone="dashed" attrs={{ "data-deleted": true }}>
        <p>No longer in this cluster</p>
        <button type="button" className="btn mt-3" onClick={backUp}>
          Back to {p.namespace || "namespaces"}
        </button>
      </Notice>
    );
  } else if (denied) {
    body = (
      <Notice tone="dashed" attrs={{ "data-denied": true }}>
        <p>No access to {p.namespace || "this namespace"}</p>
        <button type="button" className="btn mt-3" onClick={() => set({ level: "namespaces", namespace: null, group: null, ref: null, sel: null })}>
          Back to namespaces
        </button>
      </Notice>
    );
  } else if (!view && error) {
    if (kubernetesInventoryNotReady(error)) body = <Notice attrs={{ "data-warming": true }}>Checking access to stored data…</Notice>;
    else
      body = (
        <Notice role="alert" tone="warn" attrs={kubernetesHistoryStoreDown(error) ? { "data-store-fault": true } : { "data-failed": true }}>
          <p>{kubernetesHistoryStoreDown(error) ? "The history database is not responding" : "Couldn't load the map"}</p>
          <button type="button" className="btn mt-3" {...busyButtonProps(topology.isFetching, () => void topology.refetch())}>
            Retry
          </button>
        </Notice>
      );
  } else if (!view) {
    body = <SkCard lines={8} />;
  } else if (view.cards.length === 0) {
    const readable = view.level === "namespaces" && view.cluster_wide === false ? (view.readable_namespaces ?? []) : [];
    body = (
      <Notice tone="dashed" attrs={{ "data-empty": true }}>
        <p>{view.level === "namespaces" ? "No namespaces to draw" : view.level === "groups" ? "No resources here" : "Nothing linked"}</p>
        {readable.length > 0 && (
          <div className="mt-3 flex flex-wrap gap-2">
            {readable.map((n) => (
              <button key={n} type="button" className="btn" onClick={() => openNamespace(n)}>
                {n}
              </button>
            ))}
          </div>
        )}
      </Notice>
    );
  } else if (!shownView || !filtered || shownView.cards.length === 0) {
    body = (
      <Notice tone="dashed" attrs={{ "data-none-shown": true }}>
        <p>No resources match these kind filters</p>
      </Notice>
    );
  } else if (shownView.level === "namespaces") {
    const view = shownView;
    mapped = !p.list;
    body = p.list ? (
      <ListTable
        head={["Namespace", "Resources", "Broken"]}
        rows={view.cards.map((c) => ({
          key: c.id,
          dashed: c.type !== "namespace",
          onClick: c.type === "namespace" ? () => openNamespace(c.namespace || c.name) : undefined,
          disabled: filtered.disabled.has(c.id),
          cells: [cardName(c), cardSubtitle(c, view.edges), c.broken ? c.broken.toLocaleString() : ""],
        }))}
      />
    ) : (
      <NamespacesMap view={view} onOpen={openNamespace} disabled={filtered.disabled} summary={summary} fitKey={fitKey} settled={settled} />
    );
  } else if (shownView.level === "groups") {
    const view = shownView;
    mapped = !p.list;
    body = p.list ? (
      <ListTable
        head={["Name", "Kind", "Health"]}
        rows={view.cards.map(
          (c): ListRow => ({
            key: c.id,
            dashed: c.type === "not_read" || c.external,
            onClick: c.type === "group" ? () => openGroup(c.group || c.name) : c.type === "resource" && c.ref ? () => focusOn(c.ref as string) : undefined,
            // The map's rule: a row whose next level draws nothing under these kinds is greyed and opens nothing.
            disabled: filtered.disabled.has(c.id),
            cells: [cardName(c), c.type === "group" ? cardKind(c) : cardSubtitle(c, view.edges), healthText(cardHealth(c))],
          }),
        )}
      />
    ) : (
      <GroupsMap view={view} onOpenGroup={openGroup} onFocus={focusOn} disabled={filtered.disabled} summary={summary} fitKey={fitKey} settled={settled} />
    );
  } else {
    const view = shownView;
    const selectedCard = p.selected ? view.cards.find((c) => c.id === p.selected && (c.type === "resource" || c.type === "shared_config")) : undefined;
    mapped = !p.list;
    body = p.list ? (
      <ListTable
        head={["Resource", "Kind", "Health"]}
        rows={view.cards.map((c) => ({
          key: c.id,
          dashed: c.type === "not_read" || c.external,
          onClick: c.type === "resource" || c.type === "shared_config" ? () => select(c.id) : c.type === "more" && openMore ? () => openMore(c) : undefined,
          cells: [cardName(c), cardSubtitle(c, view.edges), healthText(cardHealth(c))],
        }))}
      />
    ) : (
      <FocusMap view={view} refId={p.ref} selected={selectedCard?.id ?? null} onSelect={select} onMore={openMore} drawerOpen={Boolean(selectedCard)} summary={summary} fitKey={fitKey} settled={settled} />
    );
    if (selectedCard) {
      const resource = cardResource(selectedCard);
      const ref = selectedCard.ref;
      drawer = {
        title: selectedCard.type === "shared_config" ? cardName(selectedCard) : `${cardName(selectedCard)}, ${cardKind(selectedCard)}`,
        content: (
          <FocusDetails
            card={selectedCard}
            onFocus={ref && selectedCard.id !== focusId ? () => focusOn(ref) : undefined}
            onOpen={resource && onSelectResource ? () => onSelectResource(resource) : undefined}
          />
        ),
      };
    }
  }

  const listed = Boolean(view && view.cards.length > 0 && !deleted);
  const panel = Boolean(view && !deleted && !denied);
  return (
    <section className="min-w-0 space-y-3 py-3" aria-label="Kubernetes topology" data-topology-level={p.level}>
      <div className="flex flex-wrap items-center justify-between gap-2 px-1">
        <Breadcrumbs crumbs={crumbs} />
        <div className="flex w-full flex-wrap items-center gap-2 sm:w-auto">
          <TopologySearch ref={searchBox} onOpen={focusOn} />
          <MapListSwitch list={p.list} onChange={(l) => set({ show: l ? "list" : isPhoneWidth() ? "map" : null })} />
        </div>
      </div>
      {view && error && !deleted && (
        <p role="status" className="text-xs text-sev-warning-text" data-refresh-failed>
          {refreshFailureLabel(error, topology.dataUpdatedAt, 0)}
        </p>
      )}
      {/* The Filters panel sits left of the map; the details drawer lies over the map's right side. */}
      <div className={clsx("min-w-0", panel && "card grid overflow-hidden", panel && (filtersOpen ? "md:grid-cols-[13rem_minmax(0,1fr)]" : "md:grid-cols-[auto_minmax(0,1fr)]"))}>
        {panel && (
          <KindFilterPanel
            groups={panelGroups(kindCounts, unread)}
            counts={kindCounts}
            unread={unread}
            shown={p.shown}
            onShown={setShown}
            onRefresh={() => void topology.refetch()}
            refreshing={topology.isFetching}
            open={filtersOpen}
            besideMap={mapped}
            onOpen={setFiltersOpen}
          />
        )}
        <div className={clsx("relative flex min-w-0 flex-col", listed && !panel && "card overflow-hidden")} data-level={listed ? view?.level : undefined} aria-busy={placeholder || undefined}>
          {p.list && listed && <p className="border-b border-ink-500/40 px-4 py-2 text-xs text-ink-200">{summary}</p>}
          {body}
          {drawer && (
            <DetailsDrawer key={p.selected ?? ""} title={drawer.title} top={p.list ? 0 : MAP_TOOLBAR_HEIGHT} onClose={closeDrawer}>
              {drawer.content}
            </DetailsDrawer>
          )}
        </div>
      </div>
    </section>
  );
}
