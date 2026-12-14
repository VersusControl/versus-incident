import { plainLine, type LineStyle, type MapEdge, type MapLayout } from "./viewport";

// Download the map as a picture: one stand-alone SVG drawn from the layout
// (frames, lines, cards with their name and one line under it) in the
// current theme's colours, or that SVG rendered to a PNG at up to twice its
// size, as large as the browser's canvas limits allow.
// Built from the layout, not copied from the page, so it needs no extra
// library and holds the whole map, not only the part in view.

export interface CardInfo {
  title: string;
  subtitle?: string;
  /** Not connected, or not read: a dashed border. */
  dashed?: boolean;
  /** The resource the map is about, or the one selected. */
  accent?: boolean;
}

export interface Palette {
  background: string;
  card: string;
  border: string;
  text: string;
  muted: string;
  accent: string;
  warn: string;
}

const PAD = 16;

/** Characters XML 1.0 does not allow anywhere, even escaped: control characters, lone surrogates, U+FFFE/U+FFFF. */
const NOT_XML = /[^\t\n\r\u0020-\uD7FF\uE000-\uFFFD\u{10000}-\u{10FFFF}]/gu;

export function esc(s: string): string {
  return s.replace(NOT_XML, "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
}

/** Cut text to what fits `width` pixels at `px` font size, with an ellipsis. */
export function fitText(text: string, width: number, px: number): string {
  const max = Math.max(1, Math.floor(width / (px * 0.56)));
  return text.length <= max ? text : `${text.slice(0, Math.max(1, max - 1)).trimEnd()}…`;
}

/** The whole map as one SVG document; `lineStyle` draws each line as the map on screen does. */
export function mapSvg(layout: MapLayout, info: (id: string) => CardInfo | undefined, p: Palette, lineStyle: (edge: MapEdge) => LineStyle = plainLine): string {
  const w = Math.ceil(layout.width);
  const h = Math.ceil(layout.height);
  const out: string[] = [
    `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}" font-family="Inter, ui-sans-serif, system-ui, sans-serif">`,
    `<rect width="${w}" height="${h}" fill="${p.background}"/>`,
  ];
  for (const f of layout.frames) {
    out.push(`<rect x="${f.x}" y="${f.y}" width="${f.w}" height="${f.h}" rx="12" fill="none" stroke="${p.border}"/>`);
    out.push(`<text x="${f.x + PAD + 4}" y="${f.y + 24}" font-size="10" letter-spacing="1.5" fill="${p.muted}">${esc(f.title.toUpperCase())}</text>`);
  }
  for (const e of layout.edges) {
    const s = lineStyle(e);
    const dash = s.dash ? ` stroke-dasharray="${s.dash}"` : "";
    const faint = s.tone === "muted" ? ` stroke-opacity="0.5"` : "";
    out.push(`<path d="${e.path}" fill="none" stroke="${s.tone === "warn" ? p.warn : p.muted}" stroke-width="${s.thin ? 1 : 1.5}"${dash}${faint}/>`);
  }
  for (const [id, b] of layout.boxes) {
    const c = info(id);
    if (!c) continue;
    const dash = c.dashed ? ` stroke-dasharray="5 4"` : "";
    out.push(`<rect x="${b.x}" y="${b.y}" width="${b.w}" height="${b.h}" rx="8" fill="${c.dashed ? p.background : p.card}" stroke="${c.accent ? p.accent : p.border}"${dash}/>`);
    const textW = b.w - PAD * 2;
    const titleY = c.subtitle ? b.y + b.h / 2 - 3 : b.y + b.h / 2 + 5;
    out.push(`<text x="${b.x + PAD}" y="${titleY}" font-size="13" font-weight="600" fill="${p.text}">${esc(fitText(c.title, textW, 13))}</text>`);
    if (c.subtitle) out.push(`<text x="${b.x + PAD}" y="${b.y + b.h / 2 + 15}" font-size="11" fill="${p.muted}">${esc(fitText(c.subtitle, textW, 11))}</text>`);
  }
  out.push("</svg>");
  return out.join("");
}

/** The theme's colours, read from the CSS variables the tokens resolve through. */
export function readPalette(el: Element = document.documentElement): Palette {
  const css = getComputedStyle(el);
  const v = (name: string, fallback: string) => {
    const raw = css.getPropertyValue(`--${name}`).trim();
    return raw ? `rgb(${raw.split(/\s+/).join(", ")})` : fallback;
  };
  return {
    background: v("surface", "#ffffff"),
    card: v("surface-raised", "#f4f6fa"),
    border: v("ink-500", "#c3c9d6"),
    text: v("ink-50", "#0b0d12"),
    muted: v("ink-300", "#5b657f"),
    accent: v("accent", "#2563eb"),
    warn: v("sev-warn", "#d97706"),
  };
}

/** How long a download's object URL is kept: the browser reads it after the click returns. */
const REVOKE_AFTER_MS = 60_000;

function save(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), REVOKE_AFTER_MS);
}

/** The largest canvas side and area browsers draw: Chrome and Firefox cap a side at 32,767 px, Safari the area at 16,777,216 px. */
export const CANVAS_MAX_SIDE = 32_767;
export const CANVAS_MAX_AREA = 16_777_216;
/** Below this scale a PNG is too small to read; the SVG is the way to get the map. */
export const PNG_MIN_SCALE = 0.5;

/** A picture the browser cannot draw: too large, or failed to render. */
export class MapExportError extends Error {
  constructor(
    message: string,
    /** Whether the SVG would work where the PNG did not. */
    readonly trySvg: boolean,
  ) {
    super(message);
    this.name = "MapExportError";
  }
}

/**
 * The scale a PNG of a `width` x `height` map is drawn at: twice its size
 * when the browser allows, else as large as its canvas limits allow, never
 * above 2. Null when even that is below a readable scale.
 */
export function pngScale(width: number, height: number): number | null {
  const w = Math.max(1, width);
  const h = Math.max(1, height);
  const s = Math.min(2, CANVAS_MAX_SIDE / w, CANVAS_MAX_SIDE / h, Math.sqrt(CANVAS_MAX_AREA / (w * h)));
  const floored = Math.floor(s * 100) / 100;
  return floored >= PNG_MIN_SCALE ? floored : null;
}

/** Save the SVG, or render it as large as the browser allows (at most twice its size) and save that as a PNG. */
export async function downloadMap(svg: string, size: { width: number; height: number }, name: string, format: "svg" | "png"): Promise<void> {
  const blob = new Blob([svg], { type: "image/svg+xml;charset=utf-8" });
  if (format === "svg") {
    save(blob, `${name}.svg`);
    return;
  }
  const scale = pngScale(size.width, size.height);
  if (scale === null) throw new MapExportError("The map is too large for a PNG.", true);
  // The picture is drawn from a data: URL, which the server's Content Security
  // Policy allows for images; a blob: URL is refused there.
  const img = new Image();
  await new Promise<void>((resolve, reject) => {
    img.onload = () => resolve();
    img.onerror = () => reject(new MapExportError("The map could not be drawn as a PNG.", true));
    img.src = svgDataUrl(svg);
  });
  const canvas = document.createElement("canvas");
  canvas.width = Math.ceil(size.width * scale);
  canvas.height = Math.ceil(size.height * scale);
  const ctx = canvas.getContext("2d");
  if (!ctx) throw new MapExportError("The map could not be drawn as a PNG.", true);
  ctx.scale(scale, scale);
  ctx.drawImage(img, 0, 0);
  const png = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, "image/png"));
  if (!png) throw new MapExportError("The map could not be drawn as a PNG.", true);
  save(png, `${name}.png`);
}

/** The SVG as a data: URL, UTF-8 and percent-encoded. */
export function svgDataUrl(svg: string): string {
  return `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg)}`;
}
