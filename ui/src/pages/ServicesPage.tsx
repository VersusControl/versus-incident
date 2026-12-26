import { useMemo, useState } from "react";
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { Link, useSearchParams } from "react-router-dom";
import { Loader2, Plus, Trash2, Eye } from "lucide-react";
import { api, type ServiceInfo } from "@/lib/api";
import { displayService } from "@/lib/format";
import { firstSeen, isServerName, serviceInWords, serviceMatches, traceQueryService, unnamedService } from "@/lib/serviceNames";
import { NoServiceHelp, TraceQueryHelp } from "@/components/NoServiceHelp";
import { GracePill } from "@/components/GracePill";
import { TopBar } from "@/components/TopBar";
import { Pill } from "@/components/Pill";
import { InfoHint } from "@/components/InfoHint";
import { SortHeader } from "@/components/SortHeader";
import { tsValue, useSortableRows } from "@/lib/sortRows";
import { SegmentedControl } from "@/components/SegmentedControl";
import { FilterBar } from "@/components/FilterBar";
import { SearchInput } from "@/components/SearchInput";
import { AutoRefreshControl } from "@/components/AutoRefreshControl";
import { useAutoRefresh } from "@/lib/useAutoRefresh";
import { EmptyState } from "@/components/feedback";
import { RetryableError } from "@/components/RetryableError";
import { SkRows } from "@/components/Skeleton";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { TextInputModal } from "@/components/TextInputModal";
import { Pagination } from "@/components/Pagination";
import { PeekPanel, PeekField } from "@/components/PeekPanel";
import { usePagination } from "@/lib/pagination";
import { usePermission } from "@/lib/usePermission";
import { useToast } from "@/components/toastContext";
import { useServiceIntelQuery } from "@/lib/useServiceIntelQuery";
import { countWindowLabel } from "@/lib/countWindow";
import {
  BulkActionBar,
  RowSelectCheckbox,
  SelectAllCheckbox,
  type ActionBarItem,
} from "@/components/BulkActionBar";
import { useBulkSelection } from "@/lib/useBulkSelection";
import {
  useIntelLicensed,
  useLearnExclusions,
} from "@/lib/useLearnExclusions";
import {
  countExcluded,
  filterByScope,
  isExclusionScope,
  SCOPE_PARAM,
} from "@/lib/rowActions";
import {
  GRACE_ACTION_LABEL,
  graceActionsForSelection,
  graceRemainingLabel,
  type GraceAction,
} from "@/lib/serviceGrace";
import { errorSentence } from "@/lib/plainText";

export function ServicesPage() {
  const canManage = usePermission("runtime:manage");
  const qc = useQueryClient();
  const toast = useToast();
  const refresh = useAutoRefresh();
  // The service list is served as bounded pages (a cheap total + one page of
  // services) instead of the whole estate, mirroring the analyses/patterns
  // lists. useInfiniteQuery accumulates loaded pages into one name→facts map;
  // the client-side sort/search/scope below operate over what is loaded and
  // "Load more" pulls the next page on demand.
  const servicesQ = useInfiniteQuery({
    queryKey: ["services-all"],
    queryFn: ({ pageParam }) => api.listServicesIndex({ offset: pageParam }),
    initialPageParam: 0,
    // next_offset is the resume cursor; null/undefined means no more rows.
    getNextPageParam: (last) => last.next_offset ?? undefined,
    refetchInterval: refresh.refetchInterval,
  });
  const {
    isLoading,
    isError,
    error,
    refetch,
    isRefetching,
    fetchNextPage,
    hasNextPage,
    isFetchingNextPage,
  } = servicesQ;

  // Merge the loaded pages into one name→facts map; total comes from the first
  // page (the true whole-set count, never the loaded size). The server ships
  // only one bounded page up front, so a large estate never loads whole. Every
  // downstream reader (peek lookup, Object.entries, grace flags) keeps working
  // on this merged Record unchanged.
  const data = useMemo<Record<string, ServiceInfo> | undefined>(() => {
    const pages = servicesQ.data?.pages;
    if (!pages || pages.length === 0) return undefined;
    const merged: Record<string, ServiceInfo> = {};
    for (const page of pages) {
      Object.assign(merged, page.services);
    }
    return merged;
  }, [servicesQ.data]);
  const total = servicesQ.data?.pages[0]?.total;

  const [q, setQ] = useState("");
  const [params] = useSearchParams();
  const scope = isExclusionScope(params.get(SCOPE_PARAM));

  // Eye → peek slide-out. Rows never navigate; the eye opens a read-only peek
  // of the key service facts and the peek footer links to the full detail
  // page. The list row carries origin/grace/first-seen; the pattern & incident
  // counts come from the service-detail read (fetched on open, same shape the
  // full page uses), so the peek shows a loading state until they arrive.
  const [peekName, setPeekName] = useState<string | null>(null);
  const peekInfo = peekName ? data?.[peekName] : undefined;
  const peekDetail = useQuery({
    queryKey: ["service-detail", peekName],
    queryFn: () => api.getServiceDetail(peekName as string),
    enabled: !!peekName,
  });
  const peekIntel = useServiceIntelQuery(peekName ?? "");

  // Enterprise Disable-Learn ("ignore") controls — gated to a licensed admin,
  // hidden on community / viewer. Drives the Ignore/Resume bulk actions and the
  // Active | Ignored scope toggle.
  const licensed = useIntelLicensed();
  const ignore = useLearnExclusions(licensed);

  const control = useMutation({
    mutationFn: ({ name, action }: { name: string; action: GraceAction }) =>
      api.controlGrace(name, action),
    onSuccess: (_data, { name, action }) => {
      qc.invalidateQueries({ queryKey: ["services-all"] });
      qc.invalidateQueries({ queryKey: ["services"] });
      toast.push({
        tone: "ok",
        title:
          action === "end"
            ? `Grace ended for ${serviceInWords(name)}`
            : `Grace restarted for ${serviceInWords(name)}`,
      });
    },
    onError: (err, vars) => {
      toast.push({
        tone: "error",
        title:
          vars.action === "end"
            ? `Couldn't end grace for ${serviceInWords(vars.name)}`
            : `Couldn't restart grace for ${serviceInWords(vars.name)}`,
        description: errorSentence(err),
        action: { label: "Retry", onClick: () => control.mutate(vars) },
      });
    },
  });

  // Manual service create / rename / delete.
  const [showAdd, setShowAdd] = useState(false);
  const [confirmClear, setConfirmClear] = useState(false);
  const [renameTarget, setRenameTarget] = useState<string | null>(null);
  const [confirmBulkDelete, setConfirmBulkDelete] = useState<string[] | null>(
    null,
  );

  const createService = useMutation({
    mutationFn: (name: string) => api.createService(name),
    onSuccess: (_d, name) => {
      setShowAdd(false);
      qc.invalidateQueries({ queryKey: ["services-all"] });
      qc.invalidateQueries({ queryKey: ["services"] });
      toast.push({ tone: "ok", title: `Service "${name}" created` });
    },
    onError: (err) =>
      toast.push({
        tone: "error",
        title: "Couldn't create service",
        description: errorSentence(err),
      }),
  });

  const renameService = useMutation({
    mutationFn: (v: { from: string; to: string }) =>
      api.renameService(v.from, v.to),
    onSuccess: (res, v) => {
      setRenameTarget(null);
      qc.invalidateQueries({ queryKey: ["services-all"] });
      qc.invalidateQueries({ queryKey: ["services"] });
      qc.invalidateQueries({ queryKey: ["service-overrides"] });
      toast.push({
        tone: "ok",
        title: `Renamed to "${v.to}"`,
        description:
          res.overrides_repointed > 0
            ? `${res.overrides_repointed} ${res.overrides_repointed === 1 ? "rule now points" : "rules now point"} to the new name`
            : undefined,
      });
    },
    onError: (err) =>
      toast.push({
        tone: "error",
        title: "Couldn't rename service",
        description: errorSentence(err),
      }),
  });

  const deleteService = useMutation({
    mutationFn: (name: string) => api.deleteService(name),
    onSuccess: (_d, name) => {
      qc.invalidateQueries({ queryKey: ["services-all"] });
      qc.invalidateQueries({ queryKey: ["services"] });
      toast.push({ tone: "ok", title: `Service "${name}" deleted` });
    },
    onError: (err) =>
      toast.push({
        tone: "error",
        title: "Couldn't delete service",
        // The 409 "override rules target it" message is surfaced verbatim so the
        // operator knows to clear the overrides first.
        description: errorSentence(err),
      }),
  });

  // Clear all services — destructive reset of every discovered/manual service.
  // Learned log patterns are left intact (that is a separate action on the Logs
  // page).
  const clearServices = useMutation({
    mutationFn: api.clearServices,
    onSuccess: (res) => {
      qc.invalidateQueries({ queryKey: ["services-all"] });
      qc.invalidateQueries({ queryKey: ["services"] });
      setConfirmClear(false);
      toast.push({
        tone: "ok",
        title: "Services cleared",
        description: `${res.services.toLocaleString("en-US")} ${res.services === 1 ? "service" : "services"} removed. The agent re-discovers services from scratch.`,
      });
    },
    onError: (err) =>
      toast.push({
        tone: "error",
        title: "Couldn't clear the services",
        description: errorSentence(err),
        action: { label: "Retry", onClick: () => clearServices.mutate() },
      }),
  });

  const entries = data ? Object.entries(data) : [];
  // Sort A→Z, then paginate at 100/page so a multi-thousand-service estate
  // never renders every row at once (the freeze the founder hit).
  const sorted = entries.sort(([a], [b]) => a.localeCompare(b));
  const needle = q.trim().toLowerCase();
  const filtered = needle
    ? sorted.filter(([name]) => serviceMatches(name, needle))
    : sorted;

  // ----- Active | Ignored scope --------------------------------------
  // A service is "ignored" when it is held out of learning (the whole-service
  // exclude). The scope control is gated on ignore.visible — absent for
  // community / viewers, so scope stays "active" and nothing is partitioned
  // out. The server stays authority: this only re-partitions what the loaded
  // policy already reports.
  const isRowExcluded = ([name]: [string, unknown]) =>
    ignore.isServiceExcluded(name);
  const scopeCounts = useMemo(
    () => ({
      active: filtered.length - countExcluded(filtered, isRowExcluded),
      ignored: countExcluded(filtered, isRowExcluded),
    }),
    // isRowExcluded closes over ignore; recompute when the policy or list
    // changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [filtered, ignore],
  );
  const scoped = useMemo(
    () =>
      ignore.visible ? filterByScope(filtered, scope, isRowExcluded) : filtered,
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [filtered, scope, ignore],
  );

  // Click-to-sort on First seen (by the real first_seen timestamp). No default
  // sort, so the list keeps its A→Z-by-name order until the operator clicks.
  const timeSort = useSortableRows(scoped, {
    first_seen: ([, info]) => tsValue(info.first_seen),
  });

  const pg = usePagination(timeSort.rows, {
    resetKey: `${scope}|${q}|${timeSort.signature}`,
  });

  // ----- selection + grace action bar -------------------------------------
  // The SAME checkbox action model the learned-signal pages use: a select-all
  // checkbox in the header, a checkbox per row, and an action bar that APPEARS
  // when services are selected. Grace control lives ONLY in the bar now (no
  // inline End/Restart per row). The offered action is contextual per the
  // selection's grace state — "End grace" for services in grace, "Restart grace"
  // for those not — never both at once for one service. Selection resets on
  // search / PAGE change.
  const pageNames = useMemo(
    () => pg.pageItems.map(([name]) => name),
    [pg.pageItems],
  );
  const bulk = useBulkSelection(pageNames, `${scope}|${q}|${timeSort.signature}|${pg.page}`);

  const selectedInGrace = bulk.selectedKeys.map(
    (name) => data?.[name]?.in_grace ?? false,
  );
  const selectedManual = bulk.selectedKeys.filter(
    (name) => data?.[name]?.manual,
  );
  const anyNotIgnored =
    ignore.visible &&
    bulk.selectedKeys.some((name) => !ignore.isServiceExcluded(name));
  const anyIgnored =
    ignore.visible &&
    bulk.selectedKeys.some((name) => ignore.isServiceExcluded(name));

  // The action bar offers every action applicable to the selection: grace
  // (end/restart, contextual per each service's grace state), Ignore/Resume
  // learning (Enterprise — hidden on community / viewer), and manual-service
  // CRUD (Rename for a single manual service, Delete for any manual ones).
  // Auto-discovered services carry no manual CRUD.
  const bulkActions: ActionBarItem[] = [
    ...graceActionsForSelection(selectedInGrace).map((a) => ({
      id: a,
      label: GRACE_ACTION_LABEL[a],
    })),
    ...(anyNotIgnored ? [{ id: "ignore", label: "Ignore learning" }] : []),
    ...(anyIgnored ? [{ id: "resume", label: "Resume learning" }] : []),
    ...(selectedManual.length === 1
      ? [{ id: "rename", label: "Rename" }]
      : []),
    ...(selectedManual.length > 0
      ? [{ id: "delete", label: "Delete", danger: true }]
      : []),
  ];

  // Route each bar action to its handler. Grace splits a mixed selection so
  // "end" only touches services IN grace and "restart" only those NOT in grace;
  // Ignore/Resume touch only the applicable subset; Delete confirms first.
  const onBulkAction = (spec: ActionBarItem) => {
    switch (spec.id) {
      case "end":
      case "restart": {
        const action = spec.id as GraceAction;
        bulk.selectedKeys
          .filter((name) => {
            const inGrace = data?.[name]?.in_grace ?? false;
            return action === "end" ? inGrace : !inGrace;
          })
          .forEach((name) => control.mutate({ name, action }));
        bulk.clear();
        break;
      }
      case "ignore": {
        // Sends only intent; the server merges it under a per-org lock, so
        // concurrent writers compose instead of clobbering each other.
        const toIgnore = bulk.selectedKeys.filter(
          (name) => !ignore.isServiceExcluded(name),
        );
        if (toIgnore.length > 0) ignore.toggleServices(toIgnore, true);
        bulk.clear();
        break;
      }
      case "resume": {
        const toResume = bulk.selectedKeys.filter((name) =>
          ignore.isServiceExcluded(name),
        );
        if (toResume.length > 0) ignore.toggleServices(toResume, false);
        bulk.clear();
        break;
      }
      case "rename":
        if (selectedManual.length === 1) setRenameTarget(selectedManual[0]);
        break;
      case "delete":
        if (selectedManual.length > 0) setConfirmBulkDelete(selectedManual);
        break;
    }
  };

  const bulkBusy =
    control.isPending ||
    ignore.busy ||
    renameService.isPending ||
    deleteService.isPending;

  // Columns: Action + Service + First seen + Origin + Status + Grace, and the
  // checkbox for a user who may act on the selection.
  const cols = canManage ? 7 : 6;

  return (
    <>
      <TopBar
        title="Services"
        subtitle={total != null ? `${total.toLocaleString()} ${total === 1 ? "service" : "services"}` : undefined}
        actions={
          canManage ? (
            <div className="flex flex-wrap items-center justify-end gap-2">
              <button
                className="btn btn-primary"
                onClick={() => setShowAdd(true)}
              >
                <Plus size={12} />
                Add service
              </button>
              <button
                className="btn btn-danger"
                disabled={clearServices.isPending || entries.length === 0}
                onClick={() => setConfirmClear(true)}
              >
                <Trash2 size={12} />
                Clear all services
              </button>
            </div>
          ) : undefined
        }
      />

      <main className="flex-1 overflow-auto p-6">
        <FilterBar
          tabs={
            ignore.visible ? (
              <SegmentedControl
                param={SCOPE_PARAM}
                defaultValue="active"
                aria-label="Learning scope"
                options={[
                  { value: "active", label: "Active", badge: scopeCounts.active },
                  {
                    value: "ignored",
                    label: "Ignored",
                    badge: scopeCounts.ignored,
                  },
                ]}
              />
            ) : undefined
          }
          search={
            <SearchInput
              value={q}
              onChange={setQ}
              className="w-full max-w-md sm:w-auto sm:flex-1"
              placeholder="Search by service name"
            />
          }
          actions={<AutoRefreshControl state={refresh} />}
        />

        {isError && (
          <div className="mb-3">
            <RetryableError
              error={error}
              onRetry={() => refetch()}
              retrying={isRefetching}
              context="Couldn't load services"
            />
          </div>
        )}

        {(!isError || data) && (
          <div className="card overflow-hidden">
            {canManage && bulk.count > 0 && (
              <BulkActionBar
                count={bulk.count}
                actions={bulkActions}
                onAction={onBulkAction}
                onClear={bulk.clear}
                busy={bulkBusy}
              />
            )}
            <div className="max-h-[calc(100vh-190px)] overflow-auto">
              <table className="ddt">
                <thead>
                  <tr>
                    {canManage && (
                      <th className="w-8">
                        <SelectAllCheckbox
                          state={bulk.headerState}
                          onChange={bulk.toggleAll}
                        />
                      </th>
                    )}
                    <th className="w-12 text-right">
                      <span className="sr-only">Action</span>
                    </th>
                    <th className="w-48">Service</th>
                    <SortHeader
                      className="w-48"
                      label="First seen"
                      {...timeSort.headerProps("first_seen")}
                    />
                    <th className="w-24">Origin</th>
                    <th className="w-32">
                      Status
                      <InfoHint
                        label="About the status"
                        text={`Grace is a quiet time for a new service: the agent learns what's normal for it and sends no alerts about it. In grace: the quiet time is still running. Tracked: it's over, so the service can raise alerts when the agent is in Detect mode. Settings > Agent > Runtime shows how long grace lasts.${canManage ? " To end or restart it, select the service and use the buttons above the table." : ""}`}
                      />
                    </th>
                    <th className="w-28 whitespace-nowrap">
                      Grace left
                      <InfoHint
                        label="About the grace left"
                        text="How long until the service can raise alerts. Empty once grace is over."
                      />
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {isLoading && <SkRows rows={6} cols={cols} />}
                  {!isLoading && !isError && scoped.length === 0 && (
                    <tr>
                      <td colSpan={cols}>
                        {entries.length === 0 ? (
                          <EmptyState
                            title="No services found yet"
                            hint="A service appears here once the agent finds its name in a log line."
                          />
                        ) : scope === "ignored" ? (
                          <EmptyState
                            title="No services are ignored"
                            hint="To stop the agent learning a service, select it and choose Ignore learning. It stays here until you choose Resume learning."
                          />
                        ) : (
                          <EmptyState
                            title="No services match your search"
                            hint="Try a different name or clear the search."
                          />
                        )}
                      </td>
                    </tr>
                  )}
                  {pg.pageItems.map(([name, info]) => {
                      const isUnnamed = isServerName(name);
                      const first = firstSeen(info.first_seen);
                      return (
                        <tr key={name}>
                          {canManage && (
                            <td className="w-8">
                              <RowSelectCheckbox
                                checked={bulk.isSelected(name)}
                                onChange={() => bulk.toggle(name)}
                                label={isUnnamed ? `Select ${serviceInWords(name)}` : `Select service ${name}`}
                              />
                            </td>
                          )}
                          <td>
                            <div className="flex items-center justify-end gap-1">
                              <button
                                type="button"
                                className="btn p-1"
                                aria-label={isUnnamed ? `View ${serviceInWords(name)}` : `View service ${name}`}
                                title="View details"
                                onClick={() => setPeekName(name)}
                              >
                                <Eye size={14} aria-hidden />
                              </button>
                            </div>
                          </td>
                          <td className={isUnnamed ? "text-ink-300" : "font-mono"}>
                            {displayService(name)}
                          </td>
                          <td
                            className="text-2xs text-ink-300"
                            title={first.title}
                          >
                            {first.when}{" "}
                            {first.ago && <span className="text-ink-400">({first.ago})</span>}
                          </td>
                          <td>
                            {/* Origin: whether this service was auto-discovered
                                from a signal or created by hand (X-service-crud).
                                info.manual carries this for every row. */}
                            {info.manual ? (
                              <Pill tone="accent">Manual</Pill>
                            ) : (
                              <Pill>Auto</Pill>
                            )}
                          </td>
                          <td>
                            {/* Status: the SAME server-computed grace status the
                                service detail page shows (in_grace), so the list
                                and detail never disagree. */}
                            <GracePill inGrace={info.in_grace} />
                          </td>
                          <td className="tabular-nums text-2xs text-ink-300">
                            {graceRemainingLabel(
                              info.in_grace,
                              info.grace_seconds_remaining,
                            )}
                          </td>
                        </tr>
                      );
                    })}
                </tbody>
              </table>
            </div>
            <Pagination state={pg} />
            {(isFetchingNextPage || hasNextPage) && (
              <div
                className="flex items-center justify-center gap-1.5 border-t border-ink-600 px-3 py-2 text-2xs text-ink-400"
                data-testid="service-load-more"
              >
                {isFetchingNextPage ? (
                  <>
                    <Loader2 size={12} className="animate-spin" />
                    Loading more…
                  </>
                ) : (
                  <button
                    type="button"
                    className="text-brand-300 hover:underline"
                    onClick={() => fetchNextPage()}
                  >
                    Load more ({total?.toLocaleString() ?? ""} total)
                  </button>
                )}
              </div>
            )}
          </div>
        )}
      </main>

      {renameTarget && (
        <TextInputModal
          title="Rename service"
          label="New name"
          initialValue={renameTarget}
          placeholder="New service name"
          confirmLabel="Rename"
          maxLength={256}
          busy={renameService.isPending}
          error={renameService.error}
          onSubmit={(to) => {
            if (to !== renameTarget)
              renameService.mutate({ from: renameTarget, to });
            else setRenameTarget(null);
          }}
          onClose={() => setRenameTarget(null)}
        />
      )}

      {confirmBulkDelete && (
        <ConfirmDialog
          title={`Delete ${confirmBulkDelete.length} ${confirmBulkDelete.length === 1 ? "service" : "services"}`}
          message="Services the agent found itself and learned patterns stay. A service that patterns were assigned to can't be deleted until those patterns are moved to another service."
          confirmLabel="Delete"
          tone="danger"
          busy={deleteService.isPending}
          error={deleteService.error}
          onConfirm={() => {
            confirmBulkDelete.forEach((name) => deleteService.mutate(name));
            setConfirmBulkDelete(null);
            bulk.clear();
          }}
          onClose={() => setConfirmBulkDelete(null)}
        />
      )}

      {showAdd && (
        <TextInputModal
          title="Add service"
          label="Service name"
          placeholder="New service name (e.g. checkout-api)"
          confirmLabel="Add service"
          maxLength={256}
          busy={createService.isPending}
          error={createService.error}
          onSubmit={(name) => createService.mutate(name)}
          onClose={() => setShowAdd(false)}
        />
      )}

      {confirmClear && (
        <ConfirmDialog
          title="Clear all services"
          message="This deletes every service, including the ones you added. The agent finds services again from the logs it reads next, and their grace starts over. Learned log patterns stay. You can't undo this."
          confirmLabel="Clear all services"
          tone="danger"
          busy={clearServices.isPending}
          error={clearServices.error}
          onConfirm={() => clearServices.mutate()}
          onClose={() => setConfirmClear(false)}
        />
      )}

      {peekName && peekInfo && (
        <PeekPanel
          open
          onClose={() => setPeekName(null)}
          title={<span className={isServerName(peekName) ? undefined : "font-mono"}>{displayService(peekName)}</span>}
          footer={
            <Link
              to={`/agent/services/${encodeURIComponent(peekName)}`}
              className="btn"
              onClick={() => setPeekName(null)}
            >
              Open full page ↗
            </Link>
          }
        >
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2">
              {peekInfo.manual ? (
                <Pill tone="accent">Manual</Pill>
              ) : (
                <Pill>Auto</Pill>
              )}
              <GracePill inGrace={peekInfo.in_grace} />
            </div>

            {peekName === unnamedService && <NoServiceHelp />}
            {peekName === traceQueryService && <TraceQueryHelp />}

            <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              <PeekField label="First seen">
                <span title={firstSeen(peekInfo.first_seen).title ?? firstSeen(peekInfo.first_seen).when}>
                  {firstSeen(peekInfo.first_seen).ago ?? firstSeen(peekInfo.first_seen).when}
                </span>
              </PeekField>
              {peekInfo.in_grace && (
                <PeekField label="Grace left">
                  {graceRemainingLabel(
                    peekInfo.in_grace,
                    peekInfo.grace_seconds_remaining,
                  )}
                </PeekField>
              )}
              <PeekField label="Log patterns">
                {peekDetail.isLoading ? (
                  <span className="text-ink-400">…</span>
                ) : (
                  <span className="tabular-nums">
                    {peekDetail.data?.counts.patterns.toLocaleString("en-US") ?? "—"}
                  </span>
                )}
              </PeekField>
              <PeekField
                label={`Incidents (${countWindowLabel(peekDetail.data?.incidents.count_window, "short")})`}
              >
                {peekDetail.isLoading ? (
                  <span className="text-ink-400">…</span>
                ) : (
                  <span className="tabular-nums">
                    {peekDetail.data?.counts.incidents.toLocaleString("en-US") ?? "—"}
                  </span>
                )}
              </PeekField>
              {peekIntel.isSuccess && (
                <>
                  <PeekField label="Metrics">
                    <span className="tabular-nums">
                      {peekIntel.data.metrics?.length ?? 0}
                    </span>
                  </PeekField>
                  <PeekField label="Traces">
                    <span className="tabular-nums">
                      {peekIntel.data.traces?.length ?? 0}
                    </span>
                  </PeekField>
                </>
              )}
            </dl>

            {peekDetail.isError && (
              <p className="text-2xs text-ink-400">
                Couldn't load the pattern and incident counts. Open the full page
                to try again.
              </p>
            )}
          </div>
        </PeekPanel>
      )}
    </>
  );
}
