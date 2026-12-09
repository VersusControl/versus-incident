/** The tallest a map gets: three quarters of the window, at most 720 px. */
export function mapHeight(): number {
  const h = typeof window !== "undefined" ? window.innerHeight : 0;
  return Math.min(720, Math.round((h || 960) * 0.75));
}
