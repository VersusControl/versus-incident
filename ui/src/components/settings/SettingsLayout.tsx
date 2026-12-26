import { useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate, useSearchParams } from "react-router-dom";
import {
  Activity,
  BellOff,
  Bot,
  Database,
  FileBarChart,
  Hash,
  Inbox,
  KeyRound,
  Lock,
  Send,
  Server,
  Shapes,
  Siren,
  Sparkles,
  ToggleRight,
  TrendingUp,
  Users,
  type LucideIcon,
} from "lucide-react";
import clsx from "clsx";
import { TopBar } from "@/components/TopBar";
import { IconChip } from "@/components/IconChip";
import { YamlHint } from "@/components/settings/ReadOnlyValues";
import { SectionMetaContext } from "@/components/settings/sectionMeta";
import {
  groupSections,
  resolveSection,
  type LegacyMaps,
  type SettingsSectionDef,
} from "@/components/settings/sections";

// SECTION_ICONS gives each section id its nav icon, for /settings and /admin.
// It lives here so sections.ts stays free of React.
const SECTION_ICONS: Readonly<Record<string, LucideIcon>> = {
  server: Server,
  "count-window": Hash,
  "service-health": Activity,
  channels: Send,
  queues: Inbox,
  oncall: Siren,
  "agent-runtime": Bot,
  "agent-sources": Database,
  "agent-ai": Sparkles,
  "agent-patterns": Shapes,
  spike: TrendingUp,
  reports: FileBarChart,
  mode: ToggleRight,
  ai: Sparkles,
  "alert-fatigue": BellOff,
  sso: KeyRound,
  members: Users,
};

function sectionIcon(id: string): LucideIcon {
  return SECTION_ICONS[id] ?? Hash;
}

interface SettingsLayoutProps {
  title: string;
  subtitle?: string;
  navLabel: string;
  sections: readonly SettingsSectionDef[];
  legacy?: LegacyMaps;
  // headerActions renders in the top bar (license / role chips).
  headerActions?: React.ReactNode;
  // lockedEnterprise marks Enterprise sections with a lock in the nav.
  lockedEnterprise?: boolean;
  renderSection: (id: string) => React.ReactNode;
  // sectionWarning is the warning icon of a section, for the top bar.
  sectionWarning?: (id: string) => React.ReactNode;
}

// SettingsLayout shows one section at a time, selected from a grouped section
// nav and synced to ?section= so every section is deep-linkable.
export function SettingsLayout({
  title,
  subtitle,
  navLabel,
  sections,
  legacy,
  headerActions,
  lockedEnterprise = false,
  renderSection,
  sectionWarning,
}: SettingsLayoutProps) {
  const [params] = useSearchParams();
  const location = useLocation();
  const navigate = useNavigate();
  const resolved = resolveSection(
    sections,
    { section: params.get("section"), tab: params.get("tab"), hash: location.hash },
    legacy,
  );
  const active = sections.find((s) => s.id === resolved.id) ?? sections[0];
  const headingRef = useRef<HTMLHeadingElement>(null);
  const previous = useRef(active.id);
  const [meta, setMeta] = useState<string | null>(null);

  useEffect(() => {
    if (resolved.fromLegacy) {
      navigate({ search: `?section=${resolved.id}`, hash: "" }, { replace: true });
    }
  }, [navigate, resolved.fromLegacy, resolved.id]);

  useEffect(() => {
    if (previous.current !== active.id) {
      previous.current = active.id;
      headingRef.current?.focus();
    }
  }, [active.id]);

  const groups = groupSections(sections);
  const ActiveIcon = sectionIcon(active.id);

  return (
    <>
      <TopBar title={title} subtitle={subtitle} actions={headerActions} warning={sectionWarning?.(active.id)} />
      <main className="flex-1 overflow-auto">
        <div className="mx-auto grid w-full max-w-6xl gap-5 p-4 sm:p-6 lg:grid-cols-[13rem_minmax(0,1fr)] lg:gap-10">
          <div className="lg:hidden">
            <label className="field-label" htmlFor="settings-section-picker">
              Section
            </label>
            <div className="relative">
              <span className="pointer-events-none absolute inset-y-0 left-1.5 flex items-center">
                <IconChip icon={<ActiveIcon size={16} />} />
              </span>
              <select
                id="settings-section-picker"
                className="input h-11 pl-12 text-base"
                value={active.id}
                onChange={(e) => navigate({ search: `?section=${e.target.value}` })}
              >
                {groups.map((g) => (
                  <optgroup key={g.group} label={g.group}>
                    {g.sections.map((s) => (
                      <option key={s.id} value={s.id}>
                        {s.label}
                      </option>
                    ))}
                  </optgroup>
                ))}
              </select>
            </div>
          </div>

          <nav aria-label={navLabel} className="hidden lg:sticky lg:top-6 lg:block lg:self-start">
            {groups.map((g) => (
              <div key={g.group} className="mb-5">
                <p className="mb-1.5 px-2.5 text-2xs font-medium uppercase tracking-wider text-ink-400">
                  {g.group}
                </p>
                <ul className="space-y-0.5">
                  {g.sections.map((s) => {
                    const current = s.id === active.id;
                    const Icon = sectionIcon(s.id);
                    return (
                      <li key={s.id}>
                        <Link
                          to={{ search: `?section=${s.id}` }}
                          aria-current={current ? "page" : undefined}
                          className={clsx(
                            "relative flex items-center gap-2 rounded-control px-2.5 py-1.5 text-xs transition-colors",
                            current
                              ? "bg-accent-subtle font-medium text-ink-50 before:absolute before:inset-y-1 before:left-0 before:w-0.5 before:rounded-full before:bg-accent-bright"
                              : "text-ink-300 hover:bg-ink-600/50 hover:text-ink-100",
                          )}
                        >
                          <Icon
                            size={14}
                            aria-hidden
                            className={clsx("shrink-0", current ? "text-link" : "text-ink-400")}
                          />
                          <span className="min-w-0 flex-1 truncate">{s.label}</span>
                          {lockedEnterprise && s.enterprise && (
                            <Lock size={11} aria-label="Enterprise" className="shrink-0 text-ink-400" />
                          )}
                        </Link>
                      </li>
                    );
                  })}
                </ul>
              </div>
            ))}
          </nav>

          <section aria-labelledby="settings-section-title" className="min-w-0">
            <header className="mb-5 flex flex-wrap items-start justify-between gap-3 border-b border-ink-500/40 pb-4">
              <div className="min-w-0">
                <p className="text-2xs font-medium uppercase tracking-wider text-ink-400">
                  {active.group}
                </p>
                <h2
                  id="settings-section-title"
                  ref={headingRef}
                  tabIndex={-1}
                  className="mt-1 text-xl font-semibold tracking-tight text-ink-50 focus:outline-none"
                >
                  {active.label}
                </h2>
                <p className="mt-1 max-w-prose text-xs text-ink-300">{active.description}</p>
              </div>
              {(meta || active.readOnly) && (
                <div className="flex shrink-0 items-center gap-3">
                  {meta && <span className="text-2xs tabular-nums text-ink-300">{meta}</span>}
                  {active.readOnly && (
                    <span className="pill">
                      <Lock size={10} aria-hidden />
                      Set in the config file
                    </span>
                  )}
                </div>
              )}
            </header>
            <SectionMetaContext.Provider value={setMeta}>
              <div key={active.id} className="space-y-4">
                {renderSection(active.id)}
              </div>
            </SectionMetaContext.Provider>
            {active.readOnly && <YamlHint docsUrl={active.docsUrl} />}
          </section>
        </div>
      </main>
    </>
  );
}
