import type { FinOpsBreakdownRow } from "@/lib/api";
import { fmtMoney, fmtShare, isZeroAmount } from "@/lib/finops";
import { ListTable, type ListColumn } from "@/components/list/ListTable";
import { CardHead, Estimated } from "./parts";

// "Spend by service": a ranked table of service, cost and share, top six
// plus Other. When no "Spend by" option splits the cost the card widens and
// names what is inside each service (the top usage groups) under its name.

/**
 * The groups inside a service, without groups that round to nothing. A
 * service whose only group left is "Other" gets no line: it would say
 * nothing the row does not.
 */
function insideLine(row: FinOpsBreakdownRow, currency?: string): string {
  const groups = (row.inside ?? []).filter((i) => !isZeroAmount(i.amount_micros));
  const onlyOther = groups.length === 1 && (groups[0].key === "" || groups[0].key === "other" || groups[0].label === "Other");
  if (groups.length === 0 || onlyOther) return "";
  return groups.map((i) => `${i.label} ${fmtMoney(i.amount_micros, { currency })}`).join(", ");
}

/** Highest cost first; the Other bucket stays last. */
function byCost(rows: FinOpsBreakdownRow[]): FinOpsBreakdownRow[] {
  return [...rows].sort((a, b) => {
    const ao = a.key === "other" ? 1 : 0;
    const bo = b.key === "other" ? 1 : 0;
    return ao - bo || b.amount_micros - a.amount_micros;
  });
}

export function SpendByService({
  rows,
  currency,
  showInside,
}: {
  rows: FinOpsBreakdownRow[];
  currency?: string;
  showInside: boolean;
}) {
  const inside = (r: FinOpsBreakdownRow) => (showInside ? insideLine(r, currency) : "");
  const columns: ListColumn<FinOpsBreakdownRow>[] = [
    {
      key: "service",
      header: "Service",
      width: "w-auto",
      cell: (r) => {
        const sub = inside(r);
        return (
          <span className="block min-w-0">
            <span className={r.key === "other" ? "block truncate text-ink-300" : "block truncate"}>{r.label}</span>
            {sub && (
              <span className="block truncate text-2xs text-ink-300" data-service-inside>
                {sub}
              </span>
            )}
          </span>
        );
      },
      tip: (r) => (inside(r) ? `${r.label}\n${inside(r)}` : r.label),
    },
    {
      key: "cost",
      header: "Cost",
      width: "w-[7rem]",
      align: "right",
      kind: "number",
      cell: (r) => (
        <span className={r.amount_micros < 0 ? "inline-flex items-center justify-end text-sev-ok" : "inline-flex items-center justify-end text-ink-100"}>
          {r.estimated && <Estimated />}
          {fmtMoney(r.amount_micros, { currency })}
        </span>
      ),
      tip: (r) => fmtMoney(r.amount_micros, { currency }),
    },
    {
      key: "share",
      header: "Share",
      width: "w-[4.5rem]",
      align: "right",
      kind: "number",
      cell: (r) => <span className="text-ink-300">{fmtShare(r.share_bp)}</span>,
      tip: (r) => fmtShare(r.share_bp),
    },
  ];
  return (
    <ListTable
      label="Spend by service"
      toolbar={<CardHead title="Spend by service" />}
      columns={columns}
      rows={byCost(rows)}
      rowKey={(r) => r.key}
      rowData={(r) => ({ "data-service-row": r.key })}
      status="ready"
      empty={{ title: "No spend" }}
      fit="content"
      minWidth="min-w-[18rem]"
      className="h-full"
      data={{ "data-spend-by-service": "" }}
    />
  );
}
