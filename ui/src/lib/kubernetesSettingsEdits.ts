import type { KubernetesAgentSettingsInput, KubernetesLogFields, KubernetesLogSourceType } from "./api";

// What a user changed in the Kubernetes agent settings, field by field. The
// unsaved state holds these edits, never a copy of the section, so a save can
// apply them to settings another admin changed meanwhile.

type Learning = KubernetesAgentSettingsInput["learning"];
type BreakLogs = KubernetesAgentSettingsInput["break_logs"];

const lanes = ["logs", "events", "metrics", "traces"] as const;

/** The names a user added to and removed from a list; the order of a list means nothing. */
export interface NameEdits {
  added: string[];
  removed: string[];
}

/**
 * Edits of the include list, where an empty list means all namespaces.
 * `mode` is set only when the user switched: "all" by clearing the list,
 * "list" by naming namespaces when all were included.
 */
export interface IncludeEdits extends NameEdits {
  mode?: "all" | "list";
}

export interface LearningEdits {
  logs?: boolean;
  events?: boolean;
  metrics?: boolean;
  traces?: boolean;
  include?: IncludeEdits;
  exclude?: NameEdits;
}

const without = (names: string[], drop: string[]) => names.filter((name) => !drop.includes(name));

/** What the user changed in the exclude list they were shown. */
export function excludeEdits(shown: string[], typed: string[]): NameEdits {
  return { added: without([...new Set(typed)], shown), removed: without(shown, typed) };
}

/** What the user changed in the include list they were shown. */
export function includeEdits(shown: string[], typed: string[]): IncludeEdits {
  if (!typed.length) return shown.length ? { mode: "all", added: [], removed: [] } : { added: [], removed: [] };
  return { ...(!shown.length && { mode: "list" as const }), ...excludeEdits(shown, typed) };
}

function pendingNames(base: string[], edits: NameEdits): NameEdits | undefined {
  const added = without(edits.added, base), removed = edits.removed.filter((name) => base.includes(name));
  return added.length || removed.length ? { added, removed } : undefined;
}

function pendingInclude(base: string[], edits: IncludeEdits): IncludeEdits | undefined {
  if (edits.mode === "all") return base.length ? edits : undefined;
  if (base.length) return pendingNames(base, edits);
  // All namespaces are included, which covers every added name; only a user
  // who saw all of them and named some narrows them.
  return edits.mode === "list" ? edits : undefined;
}

const applyNames = (base: string[], edits: NameEdits) => [...without(base, edits.removed), ...without(edits.added, base)];

/** The edits that still differ from `base`. */
export function pendingLearningEdits(base: Learning, edits: LearningEdits): LearningEdits {
  const pending: LearningEdits = {};
  for (const lane of lanes) if (edits[lane] !== undefined && edits[lane] !== (base[lane] === true)) pending[lane] = edits[lane];
  const include = edits.include && pendingInclude(base.scope.include, edits.include);
  const exclude = edits.exclude && pendingNames(base.scope.exclude, edits.exclude);
  if (include) pending.include = include;
  if (exclude) pending.exclude = exclude;
  return pending;
}

/** `base` with its pending edits applied; every value the user did not change stays as in `base`. */
export function applyLearningEdits(base: Learning, { include, exclude, ...switches }: LearningEdits): Learning {
  return { ...base, ...switches, scope: {
    include: !include ? base.scope.include : include.mode === "all" ? [] : applyNames(base.scope.include, include),
    exclude: !exclude ? base.scope.exclude : applyNames(base.scope.exclude, exclude),
  } };
}

/**
 * Whether the removals of two users together empty the include list, which
 * would include all namespaces although neither asked for that.
 */
export function emptiesInclude(base: Learning, pending: LearningEdits): boolean {
  return pending.include !== undefined && pending.include.mode !== "all" && applyLearningEdits(base, pending).scope.include.length === 0;
}

/** How many learning settings the edits change; each lane and the scope count once. */
export function learningEditCount({ include, exclude, ...switches }: LearningEdits): number {
  return Object.keys(switches).length + (include || exclude ? 1 : 0);
}

export interface BreakLogsEdits {
  linked_source?: string;
  /** Only the mapping fields changed, per source type. */
  fields?: Partial<Record<KubernetesLogSourceType, Partial<KubernetesLogFields>>>;
  /** Null clears the override. */
  ingest_delay?: number | null;
}

/** The edits that still differ from `base`. */
export function pendingBreakLogsEdits(base: BreakLogs, edits: BreakLogsEdits): BreakLogsEdits {
  const pending: BreakLogsEdits = {};
  if (edits.linked_source !== undefined && edits.linked_source !== base.linked_source) pending.linked_source = edits.linked_source;
  if (edits.ingest_delay !== undefined && edits.ingest_delay !== (base.ingest_delay ?? null)) pending.ingest_delay = edits.ingest_delay;
  for (const [type, changed] of Object.entries(edits.fields ?? {}) as Array<[KubernetesLogSourceType, Partial<KubernetesLogFields>]>) {
    const stored = base.fields[type];
    const differing = Object.entries(changed).filter(([name, value]) => value !== (stored?.[name as keyof KubernetesLogFields] ?? ""));
    if (differing.length) pending.fields = { ...pending.fields, [type]: Object.fromEntries(differing) };
  }
  return pending;
}

/** `base` with the edits applied; every field the user did not change keeps the value in `base`. */
export function applyBreakLogsEdits(base: BreakLogs, edits: BreakLogsEdits): BreakLogs {
  const next: BreakLogs = { ...base, fields: { ...base.fields } };
  if (edits.linked_source !== undefined) next.linked_source = edits.linked_source;
  if (edits.ingest_delay === null) delete next.ingest_delay;
  else if (edits.ingest_delay !== undefined) next.ingest_delay = edits.ingest_delay;
  for (const [type, changed] of Object.entries(edits.fields ?? {}) as Array<[KubernetesLogSourceType, Partial<KubernetesLogFields>]>) next.fields[type] = { ...next.fields[type], ...changed };
  return next;
}

export const hasEdits = (edits: LearningEdits | BreakLogsEdits): boolean => Object.keys(edits).length > 0;
