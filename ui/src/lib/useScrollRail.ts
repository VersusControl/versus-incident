import { useCallback, useLayoutEffect, useRef, useState } from "react";

/** Which ends of a horizontal rail have more tabs scrolled out of view. */
export type ScrollRailEdges = { start: boolean; end: boolean };

/**
 * Width of the edge fade. The active tab is kept at least this far from an
 * edge, so the fade never covers it.
 */
const EDGE_FADE = 32;

/**
 * Tracks which ends of a horizontal scroller still hide content, so the
 * scroller can fade those edges as a cue that it scrolls sideways. It
 * re-measures on scroll, on resize, and when the scroller or its content
 * changes size (rows loading into a table).
 */
export function useScrollEdges<T extends HTMLElement>() {
  const ref = useRef<T | null>(null);
  // setRef is for a scroller that mounts later than its component (after a
  // loading or error state); the effect re-runs when the node changes.
  const [node, setNode] = useState<T | null>(null);
  const setRef = useCallback((next: T | null) => {
    ref.current = next;
    setNode(next);
  }, []);
  const [edges, setEdges] = useState<ScrollRailEdges>({ start: false, end: false });

  const measure = useCallback(() => {
    const rail = ref.current;
    if (!rail) return;
    const max = rail.scrollWidth - rail.clientWidth;
    const next = { start: max > 1 && rail.scrollLeft > 1, end: max > 1 && rail.scrollLeft < max - 1 };
    setEdges((previous) => previous.start === next.start && previous.end === next.end ? previous : next);
  }, []);

  useLayoutEffect(() => {
    const rail = node ?? ref.current;
    if (!rail) return;
    measure();
    rail.addEventListener("scroll", measure, { passive: true });
    window.addEventListener("resize", measure);
    const observer = typeof ResizeObserver === "function" ? new ResizeObserver(measure) : undefined;
    observer?.observe(rail);
    if (rail.firstElementChild) observer?.observe(rail.firstElementChild);
    return () => {
      rail.removeEventListener("scroll", measure);
      window.removeEventListener("resize", measure);
      observer?.disconnect();
    };
  }, [measure, node]);

  return { ref, setRef, edges, measure };
}

/**
 * Keeps a horizontally scrolling tab rail readable on a narrow screen: the
 * active tab is scrolled into view whenever `active` changes, and the rail
 * reports which ends still hide tabs so it can fade those edges as a hint.
 * Only the rail scrolls; the page itself never moves.
 */
export function useScrollRail<T extends HTMLElement>(active: string) {
  const { ref, edges, measure } = useScrollEdges<T>();

  useLayoutEffect(() => {
    const rail = ref.current;
    const tab = rail?.querySelector<HTMLElement>('[aria-selected="true"]');
    if (!rail || !tab) return;
    const railBox = rail.getBoundingClientRect();
    const tabBox = tab.getBoundingClientRect();
    let delta = 0;
    if (tabBox.left < railBox.left + EDGE_FADE) delta = tabBox.left - railBox.left - EDGE_FADE;
    else if (tabBox.right > railBox.right - EDGE_FADE) delta = tabBox.right - railBox.right + EDGE_FADE;
    if (delta !== 0) {
      const left = Math.max(0, rail.scrollLeft + delta);
      const still = typeof window.matchMedia === "function" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      if (typeof rail.scrollTo === "function") rail.scrollTo({ left, behavior: still ? "auto" : "smooth" });
      else rail.scrollLeft = left;
    }
    measure();
  }, [active, measure, ref]);

  return { ref, edges };
}

/**
 * The mask for a rail with hidden tabs at either end. It fades the content
 * itself, not a painted overlay, so it reads the same on light and dark themes.
 */
export function scrollRailMask({ start, end }: ScrollRailEdges): string | undefined {
  if (!start && !end) return undefined;
  return `linear-gradient(to right, ${start ? `transparent 0, #000 ${EDGE_FADE}px` : "#000 0"}, ${end ? `#000 calc(100% - ${EDGE_FADE}px), transparent 100%` : "#000 100%"})`;
}
