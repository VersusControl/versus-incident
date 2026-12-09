/** The tallest a map gets: three quarters of the window (`windowHeight`, the current window when left out), at most 720 px. */
export function mapHeight(windowHeight = typeof window !== "undefined" ? window.innerHeight : 0): number {
  return Math.min(720, Math.round((windowHeight || 960) * 0.75));
}
