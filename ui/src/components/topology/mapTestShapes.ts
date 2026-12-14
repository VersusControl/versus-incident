import type { Pt } from "./dagreLayout";
import type { Box, MapLayout } from "./viewport";

// Geometry checks shared by the map tests: no two cards overlap, and no
// line runs through a card it does not join.

function overlaps(a: Box, b: Box): boolean {
  return a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
}

/** The pairs of cards that overlap, as "a / b". */
export function overlapping(boxes: Map<string, Box>): string[] {
  const list = [...boxes.values()];
  const out: string[] = [];
  for (let i = 0; i < list.length; i++) for (let j = i + 1; j < list.length; j++) if (overlaps(list[i], list[j])) out.push(`${list[i].id} / ${list[j].id}`);
  return out;
}

/** Points along an SVG path made of M and C commands, 24 per curve. */
export function samples(d: string): Pt[] {
  const nums = d.match(/-?\d+(\.\d+)?/g)?.map(Number) ?? [];
  const out: Pt[] = [];
  let p: Pt = [nums[0], nums[1]];
  for (let i = 2; i + 5 < nums.length; i += 6) {
    const c1: Pt = [nums[i], nums[i + 1]];
    const c2: Pt = [nums[i + 2], nums[i + 3]];
    const q: Pt = [nums[i + 4], nums[i + 5]];
    for (let k = 0; k <= 24; k++) {
      const t = k / 24;
      const u = 1 - t;
      out.push([
        u * u * u * p[0] + 3 * u * u * t * c1[0] + 3 * u * t * t * c2[0] + t * t * t * q[0],
        u * u * u * p[1] + 3 * u * u * t * c1[1] + 3 * u * t * t * c2[1] + t * t * t * q[1],
      ]);
    }
    p = q;
  }
  return out;
}

/** Lines that pass through a card other than their own two ends (cards shrunk by 2 px for the curve's width). */
export function linesThroughCards(plan: MapLayout): string[] {
  const out: string[] = [];
  for (const e of plan.edges)
    for (const [x, y] of samples(e.path))
      for (const b of plan.boxes.values()) {
        if (b.id === e.from || b.id === e.to) continue;
        if (x > b.x + 2 && x < b.x + b.w - 2 && y > b.y + 2 && y < b.y + b.h - 2) out.push(`${e.key} through ${b.id}`);
      }
  return [...new Set(out)];
}
