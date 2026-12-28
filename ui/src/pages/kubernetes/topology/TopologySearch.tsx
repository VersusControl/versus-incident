import { forwardRef, useEffect, useId, useMemo, useState } from "react";
import { Search } from "lucide-react";
import clsx from "clsx";
import { createKubernetesTopologyApi, type KubernetesTopologySearch } from "@/lib/kubernetesTopologyApi";
import { useKubernetesCluster, useKubernetesQuery } from "@/lib/useKubernetesCluster";

/** How long typing must pause before the search is sent. */
const SEARCH_PAUSE_MS = 250;
/** Shorter text is never sent. */
const SEARCH_MIN_CHARS = 2;

/** The text once typing has paused, so a burst of keys sends one search. */
function usePaused(text: string): string {
  const [paused, setPaused] = useState(text);
  useEffect(() => {
    const wait = setTimeout(() => setPaused(text), SEARCH_PAUSE_MS);
    return () => clearTimeout(wait);
  }, [text]);
  return paused;
}

/** Find one resource by name and open the map on it. Arrows move through the matches, Enter opens one, Escape closes them. */
export const TopologySearch = forwardRef<HTMLInputElement, { onOpen: (ref: string) => void }>(function TopologySearch({ onOpen }, input) {
  const { cluster } = useKubernetesCluster();
  const client = useMemo(() => createKubernetesTopologyApi(cluster), [cluster]);
  const [text, setText] = useState("");
  const [open, setOpen] = useState(false);
  const [at, setAt] = useState(0);
  const asked = usePaused(text.trim());
  const listId = useId();
  const search = useKubernetesQuery<KubernetesTopologySearch>(
    {
      queryKey: ["kubernetes-topology-search", asked],
      queryFn: ({ signal }) => client.search(asked, signal),
      enabled: asked.length >= SEARCH_MIN_CHARS,
      retry: false,
      staleTime: 30_000,
    },
    undefined,
    () => true,
  );
  const items = asked.length >= SEARCH_MIN_CHARS ? (search.data?.items ?? []) : [];
  const shown = open && text.trim().length >= SEARCH_MIN_CHARS;
  const choose = (ref: string) => {
    setOpen(false);
    setText("");
    onOpen(ref);
  };
  return (
    <div className="relative w-full sm:w-64" onBlur={(e) => !e.currentTarget.contains(e.relatedTarget as Element | null) && setOpen(false)}>
      <Search size={14} aria-hidden="true" className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-ink-200" />
      <input
        ref={input}
        type="search"
        className="input w-full pl-8"
        placeholder="Find a resource"
        aria-label="Find a resource"
        role="combobox"
        aria-autocomplete="list"
        aria-expanded={shown}
        aria-controls={listId}
        aria-activedescendant={shown && items[at] ? `${listId}-${at}` : undefined}
        value={text}
        onChange={(e) => {
          setText(e.target.value);
          setOpen(true);
          setAt(0);
        }}
        onFocus={() => setOpen(true)}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown" || e.key === "ArrowUp") {
            e.preventDefault();
            setOpen(true);
            if (items.length) setAt((i) => (i + (e.key === "ArrowDown" ? 1 : items.length - 1)) % items.length);
          } else if (e.key === "Enter" && shown && items[at]) {
            e.preventDefault();
            choose(items[at].ref);
          } else if (e.key === "Escape" && shown) {
            e.preventDefault();
            setOpen(false);
          }
        }}
      />
      {shown && (
        <ul id={listId} role="listbox" aria-label="Resources found" className="absolute left-0 right-0 top-full z-modal mt-1 max-h-72 overflow-y-auto rounded-card border border-ink-500/60 bg-surface-raised py-1 shadow-overlay">
          {items.map((hit, i) => (
            <li
              key={hit.ref}
              id={`${listId}-${i}`}
              role="option"
              aria-selected={i === at}
              className={clsx("cursor-pointer px-3 py-1.5 text-xs", i === at ? "bg-ink-600/50 text-ink-50" : "text-ink-100")}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => choose(hit.ref)}
            >
              <span className="block truncate font-medium">{hit.name}</span>
              <span className="block truncate text-2xs text-ink-200">
                <span className="mr-1">{hit.kind}</span>{" "}{hit.namespace}
              </span>
            </li>
          ))}
          {items.length === 0 && (
            <li role="option" aria-selected={false} aria-disabled="true" className="px-3 py-1.5 text-xs text-ink-200">
              {search.isFetching || asked !== text.trim() ? "…" : search.isError ? "Couldn't search" : "No match"}
            </li>
          )}
          {search.data?.truncated && items.length > 0 && <li aria-hidden="true" className="px-3 py-1 text-2xs text-ink-200">{items.length}+</li>}
        </ul>
      )}
    </div>
  );
});
