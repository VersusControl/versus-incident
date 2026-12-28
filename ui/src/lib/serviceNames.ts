import { displayService, fmtAbs, fmtRel } from "@/lib/format";

/** The name the server keeps log lines under when it finds no service in them. Links and requests use it as it is. */
export const unnamedService = "_unknown";

/** The name the server keeps the traces of an admin's own search query under. */
export const traceQueryService = "_custom_";

/** Whether the name is one the server made up, shown in words and not as a service's own name. */
export function isServerName(name: string): boolean {
  return name === unnamedService || name === traceQueryService;
}

/** The service as it reads inside a sentence or a control's name. */
export function serviceInWords(name: string): string {
  if (name === unnamedService) return "log lines without a service";
  return name === traceQueryService ? "your trace query" : name;
}

/** Whether a search finds the service, by the name shown or the one the server uses. */
export function serviceMatches(name: string, needle: string): boolean {
  return [name, displayService(name)].some((text) => text.toLowerCase().includes(needle));
}

/** When the agent first saw a service. Ending grace early clears that time on the server. */
export function firstSeen(at: string): { when: string; ago?: string; title?: string } {
  if (!at || at.startsWith("0001-")) return { when: "Not known", title: "Ending grace early clears this time." };
  return { when: fmtAbs(at), ago: fmtRel(at) };
}
