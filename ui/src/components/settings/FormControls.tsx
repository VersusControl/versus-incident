import type { InputHTMLAttributes, ReactNode } from "react";
import clsx from "clsx";

// Settings controls are 12px and 32px tall on a desktop; on a phone they grow
// to 16px text and 40px height so iOS does not zoom on focus.
export const SETTINGS_INPUT = "input max-lg:h-10 max-lg:text-base";

// A label inside a disabled <fieldset> keeps readable text-ink-400 rather
// than fading the whole group.
const LABEL =
  "text-xs font-medium text-ink-100 [fieldset:disabled_&]:text-ink-400";
const HELP = "text-2xs text-ink-400";

// FormRow is one setting: label and help on the left, the control on the
// right at desktop width; label, control, then help on a phone. A switch row
// (align="center") keeps the switch beside the label on a phone too.
export function FormRow({
  label,
  htmlFor,
  labelId,
  info,
  help,
  error,
  errorId,
  align = "start",
  children,
  testId,
}: {
  label: ReactNode;
  htmlFor?: string;
  // labelId names a group control (radios) through aria-labelledby.
  labelId?: string;
  info?: ReactNode;
  help?: ReactNode;
  error?: string;
  errorId?: string;
  align?: "start" | "center";
  children: ReactNode;
  testId?: string;
}) {
  const center = align === "center";
  return (
    <div
      data-testid={testId}
      className={clsx(
        "grid gap-x-6 gap-y-1 px-4 py-3.5",
        center
          ? "grid-cols-[minmax(0,1fr)_auto] items-center lg:grid-cols-[minmax(0,15rem)_minmax(0,1fr)]"
          : "lg:grid-cols-[minmax(0,15rem)_minmax(0,1fr)]",
      )}
    >
      <div className="col-start-1 row-start-1 flex min-w-0 items-center gap-1">
        {htmlFor ? (
          <label htmlFor={htmlFor} id={labelId} className={LABEL}>
            {label}
          </label>
        ) : (
          <span id={labelId} className={LABEL}>
            {label}
          </span>
        )}
        {info}
      </div>
      {help && (
        <div
          className={clsx(
            HELP,
            center ? "col-start-1 row-start-2" : "max-lg:order-2 lg:col-start-1 lg:row-start-2",
          )}
        >
          {help}
        </div>
      )}
      <div
        className={clsx(
          "min-w-0",
          center
            ? "col-start-2 row-span-2 row-start-1 lg:justify-self-start"
            : "max-lg:order-1 lg:col-start-2 lg:row-span-2 lg:row-start-1",
        )}
      >
        {children}
        {error && (
          <p id={errorId} className="mt-1 text-2xs text-sev-critical">
            {error}
          </p>
        )}
      </div>
    </div>
  );
}

const TRACK = "h-5 w-9 rounded-full ring-1 ring-inset transition-colors";
// The off and on fills are separate class sets: two plain utilities for the
// same property on one element resolve by stylesheet order, not class order.
const TRACK_OFF = "bg-surface-sunken ring-ink-400";
const TRACK_ON = "bg-accent-bright ring-accent-bright";
const THUMB =
  "pointer-events-none absolute left-0.5 top-0.5 size-4 rounded-full bg-white shadow-card transition-transform";
// A disabled switch keeps its fill and dims: on stays the accent colour, off
// stays grey, so the two can be told apart in both themes. Both variants dim
// by the same amounts. The peer forms are written out in full because Tailwind
// only emits class names it finds as literal text.
const TRACK_DISABLED = "opacity-50";
const THUMB_DISABLED = "opacity-70";
const PEER_TRACK_DISABLED = "peer-disabled:opacity-50";
const PEER_THUMB_DISABLED = "peer-disabled:opacity-70";

// Switch is an on/off control. By default it is a native checkbox with
// role="switch", so forms, tests and assistive tech read .checked and the
// switch state. `button` renders a button[role=switch][aria-checked] instead,
// for a switch that acts at once (it saves on change) rather than editing a
// form value.
export function Switch({
  id,
  checked,
  onChange,
  disabled,
  label,
  testId,
  button = false,
  describedBy,
}: {
  id?: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
  disabled?: boolean;
  // label is the accessible name when no <label htmlFor> points at it.
  label?: string;
  testId?: string;
  button?: boolean;
  // describedBy names the elements that say why the switch is locked.
  describedBy?: string;
}) {
  if (button) {
    return (
      <button
        id={id}
        type="button"
        role="switch"
        aria-checked={checked}
        aria-label={label}
        aria-describedby={describedBy}
        data-testid={testId}
        disabled={disabled}
        onClick={() => onChange(!checked)}
        className="relative inline-flex h-5 w-9 shrink-0 rounded-full align-middle disabled:cursor-not-allowed"
      >
        <span
          aria-hidden="true"
          data-switch-track={checked ? "on" : "off"}
          className={clsx(TRACK, checked ? TRACK_ON : TRACK_OFF, disabled && TRACK_DISABLED)}
        />
        <span aria-hidden="true" className={clsx(THUMB, checked && "translate-x-4", disabled && THUMB_DISABLED)} />
      </button>
    );
  }
  return (
    <span className="relative inline-flex h-5 w-9 shrink-0 align-middle has-[:disabled]:cursor-not-allowed">
      <input
        id={id}
        type="checkbox"
        role="switch"
        aria-label={label}
        aria-describedby={describedBy}
        data-testid={testId}
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.target.checked)}
        className="peer absolute inset-0 z-[1] m-0 size-full cursor-pointer appearance-none rounded-full opacity-0 disabled:cursor-not-allowed"
      />
      <span
        aria-hidden="true"
        className={`${TRACK} ${TRACK_OFF} peer-checked:bg-accent-bright peer-checked:ring-accent-bright peer-focus-visible:outline peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-link ${PEER_TRACK_DISABLED}`}
      />
      <span aria-hidden="true" className={`${THUMB} peer-checked:translate-x-4 ${PEER_THUMB_DISABLED}`} />
    </span>
  );
}

// NumberField is a number input with its unit ("s", "/min") inside the box.
export function NumberField({
  unit,
  className,
  ...input
}: Omit<InputHTMLAttributes<HTMLInputElement>, "type"> & { unit: string }) {
  return (
    <div className={clsx("relative max-w-[10rem]", className)}>
      <input type="number" {...input} className={clsx(SETTINGS_INPUT, "pr-10 tabular-nums", input["aria-invalid"] === true && "border-sev-critical")} />
      <span
        aria-hidden="true"
        className="pointer-events-none absolute inset-y-0 right-2.5 flex items-center text-2xs text-ink-400"
      >
        {unit}
      </span>
    </div>
  );
}

// SegmentedRadios is a small set of radio options drawn as one segmented
// control. Each option stays a real radio input.
export function SegmentedRadios<T extends string>({
  name,
  value,
  options,
  onChange,
  labelledBy,
  disabled,
}: {
  name: string;
  value: T | null;
  options: Array<{ value: T; label: ReactNode; testId?: string }>;
  onChange: (value: T) => void;
  labelledBy: string;
  disabled?: boolean;
}) {
  return (
    <fieldset
      aria-labelledby={labelledBy}
      disabled={disabled}
      className="m-0 inline-flex min-w-0 rounded-control border border-ink-500 p-0.5"
    >
      {options.map((o) => {
        const selected = value === o.value;
        return (
          <label
            key={o.value}
            className={clsx(
              "relative cursor-pointer rounded px-2.5 py-1 text-xs max-lg:py-2 max-lg:text-base has-[:focus-visible]:outline has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-link [fieldset:disabled_&]:cursor-not-allowed",
              selected ? "bg-surface-raised text-ink-50 shadow-card" : "text-ink-300 hover:text-ink-100",
            )}
          >
            <input
              type="radio"
              name={name}
              data-testid={o.testId}
              className="peer absolute inset-0 m-0 cursor-pointer appearance-none opacity-0 disabled:cursor-not-allowed"
              checked={selected}
              onChange={() => onChange(o.value)}
            />
            {o.label}
          </label>
        );
      })}
    </fieldset>
  );
}
