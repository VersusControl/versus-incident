import { Fragment, useEffect, useId, useRef, useState } from "react";
import clsx from "clsx";
import { ChevronDown } from "lucide-react";
import type { AwsIssueState } from "@/lib/api";
import type { IssueSeverity } from "@/lib/awsEstate";
import { STATE_LABEL, SEVERITY_WORD } from "./issueWords";

// Small pieces the queue, the issue page and the report share.

const SEVERITY_PILL: Record<IssueSeverity, string> = {
  critical: "border-sev-critical-solid bg-sev-critical-solid text-white",
  high: "border-sev-high/60 bg-sev-high/10 text-sev-high",
  medium: "border-ink-500 bg-ink-600/60 text-ink-200",
  low: "border-ink-500 bg-transparent text-ink-300",
};

/** Severity as a coloured pill that also says the word. */
export function SeverityPill({ severity }: { severity: IssueSeverity }) {
  return (
    <span
      className={clsx("inline-flex w-16 shrink-0 justify-center rounded-full border px-2 py-0.5 text-2xs font-medium", SEVERITY_PILL[severity] ?? SEVERITY_PILL.low)}
      data-severity={severity}
    >
      {SEVERITY_WORD[severity] ?? severity}
    </span>
  );
}

export function StateBadge({ state }: { state: AwsIssueState }) {
  return (
    <span
      className={clsx(
        "inline-flex shrink-0 items-center rounded-full border px-2 py-0.5 text-2xs",
        state === "regressed" ? "border-sev-warn/60 text-sev-warn" : "border-ink-500 text-ink-200",
      )}
      data-state={state}
    >
      {STATE_LABEL[state] ?? state}
    </span>
  );
}

/** Export ▾ with PDF: opens the print route in a new tab. */
export function IssuesExportMenu({ pdfHref, disabled }: { pdfHref: string; disabled?: boolean }) {
  const [open, setOpen] = useState(false);
  const menuId = useId();
  const buttonRef = useRef<HTMLButtonElement>(null);
  const listRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;
    listRef.current?.querySelector<HTMLButtonElement>("[role=menuitem]")?.focus();
    const onDown = (e: MouseEvent) => {
      if (!listRef.current?.contains(e.target as Node) && !buttonRef.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", onDown);
    return () => document.removeEventListener("mousedown", onDown);
  }, [open]);

  const close = () => {
    setOpen(false);
    buttonRef.current?.focus();
  };

  return (
    <div className="relative">
      <button
        ref={buttonRef}
        type="button"
        className="btn"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? menuId : undefined}
        disabled={disabled}
        onClick={() => setOpen((v) => !v)}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown") {
            e.preventDefault();
            setOpen(true);
          }
        }}
        data-export
      >
        Export
        <ChevronDown size={12} aria-hidden="true" />
      </button>
      {open && (
        <div
          ref={listRef}
          id={menuId}
          role="menu"
          aria-label="Export"
          onKeyDown={(e) => {
            if (e.key === "Escape") {
              e.preventDefault();
              close();
            } else if (e.key === "Tab") setOpen(false);
          }}
          className="absolute right-0 top-full z-dropdown mt-1 w-40 rounded-control border border-ink-500 bg-surface-raised p-1 shadow-overlay"
        >
          <button
            type="button"
            role="menuitem"
            className="flex w-full items-center rounded px-2.5 py-1.5 text-left text-xs text-ink-100 hover:bg-ink-600 focus:bg-ink-600 focus:outline-none"
            onClick={() => {
              window.open(pdfHref, "_blank", "noopener");
              close();
            }}
          >
            PDF
          </button>
        </div>
      )}
    </div>
  );
}

/**
 * Region names as a comma list that wraps only between names: each name is
 * one unbreakable unit, so "us-east-2" never splits at its hyphen.
 */
export function RegionList({ regions }: { regions: string[] }) {
  return (
    <>
      {regions.map((r, i) => (
        <Fragment key={r}>
          {i > 0 && ", "}
          <span className="whitespace-nowrap" data-region>
            {r}
          </span>
        </Fragment>
      ))}
    </>
  );
}

// An AWS Region code such as "eu-south-2" or "us-gov-west-1".
const REGION_IN_TEXT = /\b([a-z]{2}(?:-gov|-iso[a-z]?)?-(?:north|south|east|west|central)(?:east|west)?-\d+)\b/;

/**
 * A sentence from the server with each Region code in it kept whole, so a
 * narrow screen never breaks "eu-south-2" at its hyphen.
 */
export function RegionWords({ text }: { text: string }) {
  const parts = text.split(REGION_IN_TEXT);
  if (parts.length === 1) return <>{text}</>;
  return (
    <>
      {parts.map((p, i) =>
        i % 2 === 1 ? (
          <span key={i} className="whitespace-nowrap" data-region>
            {p}
          </span>
        ) : (
          <Fragment key={i}>{p}</Fragment>
        ),
      )}
    </>
  );
}

/**
 * An IAM action or a sentence holding some, with break points after ":" and
 * before each capital of a camel-case word ("iam:<wbr>Generate<wbr>Credential<wbr>Report"),
 * so a narrow screen wraps it there and never inside a word.
 */
export function Breakable({ text }: { text: string }) {
  const parts = text.split(/(?<=:)|(?<=[a-z0-9])(?=[A-Z])/);
  return (
    <>
      {parts.map((p, i) => (
        <Fragment key={i}>
          {i > 0 && <wbr />}
          {p}
        </Fragment>
      ))}
    </>
  );
}
