import { useRef, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Modal } from "@/components/Modal";
import { useToast } from "@/components/toastContext";
import { ListTable, type ListColumn } from "@/components/list/ListTable";
import { api, finopsErrorFrom, type FinOpsSaving, type FinOpsSavingsView } from "@/lib/api";
import { EFFORT_WORDS, RISK_WORDS, alternativeLines, commitmentOnlyLine, fmtMoney, fmtSaving } from "@/lib/finops";
import { CardHead } from "./parts";

// "Savings found": the only place the savings total appears, as a table of
// one row per saving. Each item is a guide the user follows; Versus never
// applies a saving. Checks that did not run sit behind the page's warning icon.

const KIND_WORDS: Record<string, string> = {
  idle: "Idle",
  rightsize: "Right size",
  network_path: "Network path",
  commitment: "Commitment",
  storage_class: "Storage class",
};

const SOURCE_WORDS: Record<string, string> = {
  billed: "Bill",
  provider: "AWS estimate",
  list_price: "List price",
};

/** The muted line under a saving's title: what kind it is and what it covers. */
function reasonParts(s: FinOpsSaving, currency?: string): string[] {
  return [
    KIND_WORDS[s.kind] ?? s.kind.replace(/_/g, " "),
    s.count && s.count > 1 && !s.title.includes(String(s.count)) ? `${s.count} resources` : "",
    s.before_other_savings ? "before other savings" : "",
    ...alternativeLines(s, currency),
  ].filter(Boolean);
}

export function SavingsList({ savings, canDismiss = false }: { savings: FinOpsSavingsView; canDismiss?: boolean }) {
  const [dismissing, setDismissing] = useState<FinOpsSaving | null>(null);
  // After a dismissal the item's own button is gone, so focus lands on the card title.
  const bodyRef = useRef<HTMLDivElement>(null);
  const items = (savings.items ?? []).filter((s) => s.status !== "dismissed");
  const currency = savings.currency;
  const gaps = savings.gaps ?? [];
  // Only commitments found and none listed here: the commitment line alone.
  const commitmentOnly = commitmentOnlyLine(savings.total, currency);
  const columns: ListColumn<FinOpsSaving>[] = [
    {
      key: "saving",
      header: "Saving",
      width: "w-auto",
      cell: (s) => (
        <span className="block min-w-0">
          <span className="block truncate" title={s.title}>
            {s.title}
          </span>
          <span className="flex min-w-0 gap-x-3 overflow-hidden text-2xs text-ink-300" data-saving-meta>
            {reasonParts(s, currency).map((part) => (
              <span key={part} className="shrink-0 last:min-w-0 last:shrink last:truncate">
                {part}
              </span>
            ))}
          </span>
        </span>
      ),
      tip: (s) => [s.title, reasonParts(s, currency).join(", ")].join("\n"),
    },
    {
      key: "amount",
      header: "Up to $/mo",
      width: "w-[6.5rem]",
      align: "right",
      kind: "number",
      cell: (s) => <span className="text-ink-100">{fmtMoney(s.monthly_micros, { currency })}</span>,
      tip: (s) => fmtSaving(s, currency),
    },
    { key: "effort", header: "Effort", width: "w-[5.5rem]", cell: (s) => EFFORT_WORDS[s.effort] ?? s.effort },
    { key: "risk", header: "Risk", width: "w-[7rem]", cell: (s) => RISK_WORDS[s.risk] ?? s.risk },
    { key: "source", header: "Source", width: "w-[7rem]", hideBelow: "md", cell: (s) => SOURCE_WORDS[s.basis ?? ""] ?? null, emptyLabel: "Not given" },
    {
      key: "action",
      header: <span className="sr-only">Actions</span>,
      width: "w-[9.5rem]",
      align: "right",
      kind: "action",
      emptyLabel: "No action",
      cell: (s) =>
        s.guide?.doc_url || canDismiss ? (
          <span className="inline-flex items-center justify-end gap-1 whitespace-nowrap text-xs">
            {s.guide?.doc_url && (
              <a
                href={s.guide.doc_url}
                target="_blank"
                rel="noreferrer"
                className="inline-flex min-h-6 items-center rounded-control px-1.5 text-link hover:underline"
                aria-label={`Guide: ${s.title}`}
              >
                Guide ›
              </a>
            )}
            {canDismiss && (
              <button
                type="button"
                className="inline-flex min-h-6 items-center rounded-control px-1.5 text-ink-300 hover:text-ink-100 hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
                aria-label={`Dismiss ${s.title}`}
                onClick={() => setDismissing(s)}
              >
                Dismiss
              </button>
            )}
          </span>
        ) : null,
    },
  ];
  const emptyTitle = commitmentOnly || (gaps.length > 0 ? "None found in the checks run" : "None found");
  return (
    <div ref={bodyRef} className="h-full min-w-0">
      <ListTable
        label="Savings found"
        toolbar={
          <CardHead
            title="Savings found"
            aside={
              // The total counts only items it can add up; with none (a commitment
              // priced before other savings is outside it) there is no total, never $0.
              items.length > 0 && savings.total.count > 0 ? (
                <span className="font-mono text-sm font-semibold tabular-nums text-sev-ok">
                  {fmtMoney(savings.total.monthly_micros, { currency })}/mo
                </span>
              ) : undefined
            }
          />
        }
        columns={columns}
        rows={items}
        rowKey={(s) => s.id}
        rowData={(s) => ({ "data-saving": s.id })}
        status="ready"
        empty={{ title: emptyTitle }}
        fit="content"
        minWidth="min-w-[36rem]"
        className="h-full"
        data={{ "data-savings": "" }}
      />
      {dismissing && (
        <DismissSavingDialog
          saving={dismissing}
          onClose={() => setDismissing(null)}
          onDismissed={() => {
            setDismissing(null);
            window.setTimeout(() => bodyRef.current?.querySelector<HTMLElement>("h2")?.focus(), 0);
          }}
        />
      )}
    </div>
  );
}

// Dismissing only hides the saving in Versus; nothing is asked of AWS.
function DismissSavingDialog({
  saving,
  onClose,
  onDismissed,
}: {
  saving: FinOpsSaving;
  onClose: () => void;
  onDismissed: () => void;
}) {
  const qc = useQueryClient();
  const toast = useToast();
  const [reason, setReason] = useState("");
  const dismiss = useMutation({
    mutationFn: () => api.finopsDismissSaving(saving.id, reason.trim()),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["finops"] });
      toast.push({ tone: "ok", title: "Saving dismissed" });
      onDismissed();
    },
    onError: (e) => {
      const info = finopsErrorFrom(e, "local");
      toast.push({ tone: "error", title: info.title, description: info.detail });
    },
  });
  const valid = reason.trim() !== "";
  const formId = `dismiss-saving-${saving.id}`;
  return (
    <Modal
      title="Dismiss saving"
      onClose={onClose}
      closeDisabled={dismiss.isPending}
      footer={
        <>
          <button type="button" className="btn" onClick={onClose} disabled={dismiss.isPending}>
            Cancel
          </button>
          <button type="submit" form={formId} className="btn btn-primary" disabled={!valid || dismiss.isPending}>
            Dismiss
          </button>
        </>
      }
    >
      <form
        id={formId}
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (valid && !dismiss.isPending) dismiss.mutate();
        }}
      >
        <p className="truncate text-xs text-ink-100" title={saving.title}>
          {saving.title}
        </p>
        <label className="block">
          <span className="field-label">Reason</span>
          <input
            className="input w-full"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            maxLength={200}
            required
            aria-required="true"
          />
        </label>
      </form>
    </Modal>
  );
}
