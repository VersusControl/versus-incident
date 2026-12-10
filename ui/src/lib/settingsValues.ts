// Display helpers for the read-only Settings values. The API sends labels in
// Title Case and yes/no values as booleans; Settings shows sentence case and
// "On"/"Off".

// onOff renders a yes/no value as words.
export function onOff(value: boolean): string {
  return value ? "On" : "Off";
}

// yesNo reads a config value as a yes/no when it is one: a boolean, or the
// "true"/"false" strings some config endpoints send. Anything else is null.
export function yesNo(value: unknown): boolean | null {
  if (typeof value === "boolean") return value;
  if (value === "true") return true;
  if (value === "false") return false;
  return null;
}

// Names that keep their capitals inside a label.
const PROPER_NAMES = ["Power Automate"];

// sentenceLabel turns "Bot Token" into "Bot token", keeping acronyms ("SMTP
// Host" → "SMTP host", "Channel ID") and product names as they are.
export function sentenceLabel(label: string): string {
  let out = label
    .split(" ")
    .map((word, index) => {
      if (index === 0) return word;
      if (word.length > 1 && word === word.toUpperCase()) return word;
      return word.toLowerCase();
    })
    .join(" ");
  for (const name of PROPER_NAMES) {
    const at = out.toLowerCase().indexOf(name.toLowerCase());
    if (at >= 0) out = out.slice(0, at) + name + out.slice(at + name.length);
  }
  return out;
}

// monoValue says whether a value reads as an identifier (a host, path, key,
// id or enum word) and so is set in the mono font. Numbers, sentences and
// capitalised words stay in the body font.
export function monoValue(value: string): boolean {
  if (value === "" || /\s/.test(value)) return false;
  if (/^-?\d+(\.\d+)?$/.test(value)) return false;
  return !/^[A-Z]/.test(value);
}
