import { readableLabel } from "@/lib/plainText";

const activityOf: Record<string, string> = {
  read: "reading", list: "listing", discover: "discovering", query: "querying", diagnose: "diagnosing", describe: "describing",
  search: "searching", find: "finding", get: "getting", propose: "proposing",
};

/**
 * What a tool does, to follow "I'm" or "I finished". The server's labels are of three kinds:
 * "Searching incident history", "Read log records" and "Kubernetes events".
 */
export function toolActivity(display: string | undefined, tool: string | undefined): string {
  const label = (display || readableLabel((tool ?? "").replaceAll("-", "_"))).trim();
  if (!label) return "checking another signal";
  const [first, ...rest] = label.split(/\s+/);
  const word = first.toLowerCase();
  if (word.length > 4 && word.endsWith("ing")) return [word, ...rest].join(" ");
  if (Object.hasOwn(activityOf, word)) return [activityOf[word], ...rest].join(" ");
  // A name such as Kubernetes, GitOps or CPU keeps its capital.
  const isName = /^(Kubernetes|Helm|SigNoz)$/.test(first) || /[A-Z]/.test(first.slice(1));
  return ["checking", isName ? first : word, ...rest].join(" ");
}
