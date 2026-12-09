import clsx from "clsx";

/** Map or List, as one two-button switch. */
export function MapListSwitch({ list, onChange }: { list: boolean; onChange: (list: boolean) => void }) {
  return (
    <div role="group" aria-label="View" className="inline-flex rounded-control border border-ink-500 bg-surface-raised p-0.5">
      {(["Map", "List"] as const).map((v) => {
        const on = (v === "List") === list;
        return (
          <button
            key={v}
            type="button"
            aria-pressed={on}
            onClick={() => onChange(v === "List")}
            className={clsx(
              "min-h-6 rounded px-2.5 text-xs font-medium focus:outline-none focus-visible:ring-2 focus-visible:ring-accent",
              on ? "bg-accent-subtle text-ink-50" : "text-ink-200 hover:text-ink-100",
            )}
          >
            {v}
          </button>
        );
      })}
    </div>
  );
}
