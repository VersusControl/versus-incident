import { useState } from "react";
import { isRegionBucket, pickerRegions } from "@/lib/awsEstate";

/**
 * The Regions a page's picker lists: the Regions the latest answer has data
 * in, plus the selected Region so it can be cleared. While another scope
 * loads, the last answer's list stays rather than emptying the picker.
 * `known` is false until an answer has listed its Regions, so the picker says
 * "All" rather than "0 regions". Pages whose reads take a real Region only
 * pass `buckets: false`, and "global" and "unknown" are never offered.
 */
export function useHeldRegions(
  regions: readonly string[] | undefined,
  selected: string,
  { buckets = true }: { buckets?: boolean } = {},
): { regions: string[]; known: boolean } {
  const [held, setHeld] = useState<readonly string[] | null>(null);
  if (regions && regions.join("\n") !== held?.join("\n")) setHeld(regions);
  const list = regions ?? held ?? [];
  return {
    regions: pickerRegions(buckets ? list : list.filter((r) => !isRegionBucket(r)), [selected]),
    known: Boolean(regions ?? held),
  };
}
