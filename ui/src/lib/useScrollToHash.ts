import { useEffect } from "react";
import { useLocation } from "react-router-dom";

/** The attribute that marks the element a link landed on; `index.css` draws it. */
export const HASH_TARGET_ATTR = "data-hash-target";

/** How long the landed-on element stays marked. */
export const HASH_MARK_MS = 2000;

function prefersReducedMotion(): boolean {
  return typeof window.matchMedia === "function" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

function land(el: HTMLElement): void {
  // A row is centred; an element taller than a third of the screen starts at the top, so its head stays in view.
  const tall = el.getBoundingClientRect().height > window.innerHeight / 3;
  el.scrollIntoView?.({ behavior: prefersReducedMotion() ? "auto" : "smooth", block: tall ? "start" : "center" });
  el.setAttribute(HASH_TARGET_ATTR, "");
}

/**
 * Brings the element the URL's `#hash` names into view and marks it briefly.
 * A client-side link lands before the page has drawn its data, so the
 * browser's own hash scroll finds nothing: this waits until `ready` and
 * until the element exists, then scrolls once per navigation.
 */
export function useScrollToHash(ready = true): void {
  const { hash, key } = useLocation();
  useEffect(() => {
    if (!ready || hash.length < 2) return;
    let id: string;
    try {
      id = decodeURIComponent(hash.slice(1));
    } catch {
      return;
    }
    let marked: HTMLElement | null = null;
    let timer: number | undefined;
    const go = (el: HTMLElement) => {
      marked = el;
      land(el);
      timer = window.setTimeout(() => {
        el.removeAttribute(HASH_TARGET_ATTR);
        marked = null;
      }, HASH_MARK_MS);
    };
    const now = document.getElementById(id);
    let observer: MutationObserver | null = null;
    if (now) go(now);
    else {
      observer = new MutationObserver(() => {
        const el = document.getElementById(id);
        if (!el) return;
        observer?.disconnect();
        observer = null;
        go(el);
      });
      observer.observe(document.body, { childList: true, subtree: true });
    }
    return () => {
      observer?.disconnect();
      window.clearTimeout(timer);
      (marked as HTMLElement | null)?.removeAttribute(HASH_TARGET_ATTR);
    };
  }, [ready, hash, key]);
}
