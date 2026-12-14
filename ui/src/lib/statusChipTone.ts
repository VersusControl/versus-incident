import type { AgentMode } from "@/lib/api";

// Tinted status chips with 11px words. Each word uses the *-text tone that
// holds 4.5:1 on its own tint in both themes; the plain severity tone is kept
// for the border, the tint and the dot.
export const statusChipTone = {
  ok: "border-sev-ok/40 bg-sev-ok/15 text-sev-ok-text",
  warn: "border-sev-warn/40 bg-sev-warn/15 text-sev-warning-text",
  critical: "border-sev-critical/40 bg-sev-critical/15 text-sev-critical-text",
  info: "border-sev-info/40 bg-sev-info/15 text-sev-info",
} as const;

export const agentModeTone: Record<AgentMode, string> = {
  detect: statusChipTone.ok,
  shadow: statusChipTone.warn,
  training: statusChipTone.info,
};
