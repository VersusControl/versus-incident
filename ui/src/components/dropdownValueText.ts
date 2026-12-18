import type { DropdownOption } from "./Dropdown";

/** The chosen option as plain text ("ap-southeast-1 Singapore"), or the placeholder, for a button's accessible name. */
export function dropdownValueText(options: readonly DropdownOption[], value: string, placeholder = "Select…"): string {
  const o = options.find((x) => x.value === value);
  return o ? [o.label, o.detail].filter(Boolean).join(" ") : placeholder;
}
