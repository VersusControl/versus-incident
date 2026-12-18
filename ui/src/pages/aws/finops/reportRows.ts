import type { FinOpsBridgeRow } from "@/lib/api";

// Text helpers for the monthly report's "What moved the cost" rows. They
// read the row label and sentence the backend writes, so each rule below
// mirrors how that text is put together there.

/**
 * The row label without the resource it names. The backend writes a driver
 * label as "<cause>: <subject>", adds " through <resource>" (" / <resource>"
 * at the detailed depth) when the row is one resource, and may end with the
 * first-cost date (" (from Dec 3)"). Only that exact suffix, built from the
 * row's own resource_id, is dropped; any other label is returned whole.
 */
export function shortRowLabel(row: Pick<FinOpsBridgeRow, "label" | "resource_id">): string {
  const id = row.resource_id;
  if (!id) return row.label;
  for (const joiner of [" through ", " / "]) {
    const suffix = joiner + id;
    const at = row.label.lastIndexOf(suffix);
    if (at <= 0) continue;
    const rest = row.label.slice(at + suffix.length);
    if (rest === "" || rest.startsWith(" (")) return row.label.slice(0, at) + rest;
  }
  return row.label;
}

/** The fixed start of the note the backend appends when a row's figure differs from its increase's. */
export const ROW_NOTE_START = "This row: ";

/**
 * Splits a report row's sentence into the increase's own sentence and the
 * row note the backend appends after it ("… this month. This row: $90
 * against the same days of November, from a higher unit price."). The note
 * always starts with ROW_NOTE_START and is always last.
 */
export function splitRowNote(sentence: string): { text: string; note?: string } {
  if (sentence.startsWith(ROW_NOTE_START)) return { text: "", note: sentence };
  const at = sentence.lastIndexOf(" " + ROW_NOTE_START);
  if (at < 0) return { text: sentence };
  return { text: sentence.slice(0, at), note: sentence.slice(at + 1) };
}

/**
 * How many list entries fit, in order, when entry i ends `bottoms[i]` below
 * the top of the page's content and the content may run `limit` down. The
 * first entry that does not fit ends the count, so the list never skips.
 */
export function entriesThatFit(bottoms: number[], limit: number): number {
  const over = bottoms.findIndex((b) => b > limit);
  return over < 0 ? bottoms.length : over;
}

/**
 * The sheet each block goes on when blocks, measured one under the other on
 * a single sheet (tops and bottoms from the sheet's content top), flow over
 * sheets that hold `limit` each. A block that would run past its sheet
 * starts the next one, at the same top as the first block; a block taller
 * than a sheet gets a sheet of its own. Blocks are never split or dropped.
 */
export function packBlocks(tops: number[], bottoms: number[], limit: number): number[] {
  const out: number[] = [];
  const first = tops[0] ?? 0;
  let sheet = 0;
  let shift = 0;
  for (let i = 0; i < bottoms.length; i++) {
    if (i > 0 && bottoms[i] - shift > limit) {
      sheet += 1;
      shift = tops[i] - first;
    }
    out.push(sheet);
  }
  return out;
}
