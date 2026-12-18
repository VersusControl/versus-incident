import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { Sparkles } from "lucide-react";
import { TopBar } from "@/components/TopBar";
import { Breadcrumb } from "@/components/Breadcrumb";
import { Dropdown } from "@/components/Dropdown";
import { dropdownValueText } from "@/components/dropdownValueText";
import { AccessNotice } from "@/components/AccessDenied";
import { RetryableError } from "@/components/RetryableError";
import { PageWarnings, type PageWarning } from "@/components/PageWarnings";
import { isForbidden } from "@/lib/access";
import { ApiError } from "@/lib/api";
import { pickerRegions, regionOption, regionsLabel } from "@/lib/awsEstate";

// The frame every AWS estate page shares: the top bar with Ask AI and the
// page's warnings icon, the breadcrumb, a scope bar of labelled pickers, and
// the page's error states.

export function AwsPage({
  title,
  crumbs,
  children,
  wide = true,
  fill = false,
  warnings = [],
}: {
  title: string;
  crumbs: Array<{ label: string; to?: string }>;
  children: ReactNode;
  wide?: boolean;
  /** A list page: on a wide screen the content is a flex column down to the window's bottom, so a list card fills the rest and scrolls inside. */
  fill?: boolean;
  /** Partial data and other warnings, behind one icon beside the title. */
  warnings?: readonly PageWarning[];
}) {
  const headerRight = (
    <div className="flex flex-wrap items-center gap-2">
      <Link to="/agent/chat" className="btn border-accent text-ink-50">
        <Sparkles size={12} aria-hidden="true" />
        Ask AI
      </Link>
    </div>
  );
  return (
    <main className="flex min-h-0 flex-1 flex-col overflow-auto">
      <TopBar title={title} subtitle="AWS" actions={headerRight} titleAside={warnings.length > 0 ? <PageWarnings warnings={warnings} /> : undefined} />
      <div className={`mx-auto w-full ${wide ? "max-w-7xl" : "max-w-5xl"} space-y-4 p-4 lg:p-6 ${fill ? "lg:flex lg:min-h-0 lg:flex-1 lg:flex-col" : ""}`}>
        <Breadcrumb items={[{ label: "AWS", to: "/aws/overview" }, ...crumbs]} />
        {children}
      </div>
    </main>
  );
}

/**
 * One toolbar row: labelled pickers ("Accounts [All 4 ▾]", "Regions [3
 * regions ▾]"), then the page's own controls. Every control wraps on its
 * own, so a narrow window breaks the row between controls, never inside
 * one; the page's controls sit on the right while the row has room (a
 * control that grows, like Topology's search, fills the row instead).
 * Groups are set apart by space, not by dividers, so no divider is left at
 * the start of a wrapped line.
 */
export function ScopeBar({
  accounts,
  regions,
  regionsKnown = true,
  account,
  region,
  onAccount,
  onRegion,
  showRegions = true,
  accountPlaceholder,
  regionPlaceholder,
  children,
}: {
  accounts: Array<{ id: string; name: string }>;
  regions: string[];
  /** False until an answer has listed its Regions: the "all" choice reads "All", never "0 regions". */
  regionsKnown?: boolean;
  account: string;
  region: string;
  onAccount: (v: string) => void;
  onRegion?: (v: string) => void;
  showRegions?: boolean;
  /** Shown when `account` matches no option: several accounts picked elsewhere, "2 accounts". */
  accountPlaceholder?: string;
  regionPlaceholder?: string;
  children?: ReactNode;
}) {
  const accountOptions = [
    { value: "", label: accounts.length > 0 ? `All ${accounts.length}` : "All" },
    // The name, then the ID as a muted second part; an account with no name of its own shows the ID alone.
    ...accounts.map((a) => (a.name && a.name !== a.id ? { value: a.id, label: a.name, detail: a.id } : { value: a.id, label: a.id })),
  ];
  const regionOptions = [
    { value: "", label: regionsKnown ? regionsLabel(regions) : "All" },
    ...pickerRegions(regions).map(regionOption),
  ];
  // The button's name holds the visible text ("Accounts: All 4", "Regions: ap-southeast-1 Singapore"), so a voice command naming either works;
  // the open list is named "Accounts" or "Regions" alone, so the value is not read twice.
  return (
    <div className="flex flex-wrap items-center gap-x-5 gap-y-2 text-xs text-ink-300" data-scope-bar>
      <span className="flex min-w-0 max-w-full items-center gap-1.5" data-accounts-filter>
        <span aria-hidden="true">Accounts</span>
        <Dropdown
          value={account}
          options={accountOptions}
          onChange={onAccount}
          placeholder={accountPlaceholder}
          aria-label={`Accounts: ${dropdownValueText(accountOptions, account, accountPlaceholder)}`}
          listLabel="Accounts"
          wrapOptions
          keepDetailWhole
          // The button grows with the picked account; on a narrow bar only the name shortens, the ID shows whole.
          className="min-w-[8rem] max-w-full"
          listClassName="w-max min-w-full max-w-[min(22rem,calc(100vw-2rem))]"
        />
      </span>
      {showRegions && onRegion && (
        <span className="inline-flex min-w-0 max-w-full items-center gap-1.5" data-regions-filter>
          <span aria-hidden="true">Regions</span>
          <Dropdown
            value={region}
            options={regionOptions}
            onChange={onRegion}
            placeholder={regionPlaceholder}
            aria-label={`Regions: ${dropdownValueText(regionOptions, region, regionPlaceholder)}`}
            listLabel="Regions"
            // The open list may grow wider than the button so each Region's place reads in full; it wraps rather than leave the screen.
            wrapOptions
            className="min-w-[8rem] max-w-full"
            listClassName="w-max min-w-full max-w-[min(20rem,calc(100vw-2rem))]"
          />
        </span>
      )}
      {/* The page's controls are items of the row too; the first starts the right-hand side. */}
      {children && <div className="contents [&>:first-child]:ml-auto">{children}</div>}
    </div>
  );
}

/** A refused read names the missing access; anything else offers a retry. */
export function PageError({ error, onRetry, retrying, what }: { error: unknown; onRetry: () => void; retrying: boolean; what: string }) {
  if (isForbidden(error)) {
    return (
      <AccessNotice title={`You don't have access to AWS ${what}`}>
        Your role can't view AWS infrastructure. Ask an owner or admin for access.
      </AccessNotice>
    );
  }
  if (error instanceof ApiError && error.status === 404) {
    return (
      <section className="card p-4 text-sm text-ink-200" data-not-available>
        This server does not serve AWS {what} yet. Update Versus to the latest release.
      </section>
    );
  }
  return <RetryableError error={error} onRetry={onRetry} retrying={retrying} context={`Couldn't load AWS ${what}`} />;
}

/** The AWS connector is off: one line and the way to turn it on. */
export function AwsOff() {
  return (
    <section className="card p-4 text-sm text-ink-200" data-aws-off>
      The AWS connector is off.{" "}
      <Link to="/aws/settings" className="text-link hover:underline">
        Settings ›
      </Link>
    </section>
  );
}

/** No account connected yet. */
export function NoAccounts() {
  return (
    <section className="card p-4 text-sm text-ink-200" data-empty>
      No AWS account is connected.{" "}
      <Link to="/aws/settings" className="text-link hover:underline">
        Connect an account ›
      </Link>
    </section>
  );
}
