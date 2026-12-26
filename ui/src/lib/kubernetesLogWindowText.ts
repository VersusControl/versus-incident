/** A length of time in words an operator reads at a glance: "4 min 30 s", "1 h 5 min". */
function span(seconds: number): string {
  if (seconds < 60) return `${seconds} s`;
  const hours = Math.floor(seconds / 3600), minutes = Math.floor(seconds % 3600 / 60), rest = seconds % 60;
  return [hours ? `${hours} h` : "", minutes ? `${minutes} min` : "", rest ? `${rest} s` : ""].filter(Boolean).join(" ");
}

/** Which logs are shown, told from the break: "Logs from 4 min 30 s before to 6 min after the break". Times are in milliseconds. */
export function logWindowText(from: number, to: number, broke: number): string {
  const start = Math.round((from - broke) / 1000), end = Math.round((to - broke) / 1000);
  if (end < 0) return `Logs from ${span(-start)} to ${span(-end)} before the break`;
  if (end === 0) return `Logs from the ${span(-start)} before the break`;
  if (start > 0) return `Logs from ${span(start)} to ${span(end)} after the break`;
  if (start === 0) return `Logs from the ${span(end)} after the break`;
  return `Logs from ${span(-start)} before to ${span(end)} after the break`;
}

// Room for one character of the 12px caption, and its padding and border.
const characterWidth = 6.2;
const captionPadding = 14;
const captionLine = 16;

/** The caption's box: one line on a wide chart; on a phone it wraps inside the visible part of the chart. */
export function logWindowCaptionSize(text: string, visibleWidth?: number): { width: number; height: number } {
  const full = Math.ceil(text.length * characterWidth) + captionPadding;
  if (visibleWidth === undefined) return { width: full, height: captionLine + 6 };
  const width = Math.min(220, Math.max(0, visibleWidth));
  // Whole words wrap, so a line is rarely full: count one more than the text needs.
  const lines = Math.ceil((full - captionPadding) / Math.max(characterWidth, width - captionPadding)) + 1;
  return { width, height: lines * captionLine + 6 };
}
