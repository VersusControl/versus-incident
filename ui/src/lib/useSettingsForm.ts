import { useCallback, useEffect, useState } from "react";

// sameValues compares two flat settings objects field by field.
export function sameValues<T extends object>(a: T, b: T): boolean {
  const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
  for (const key of keys) {
    if ((a as Record<string, unknown>)[key] !== (b as Record<string, unknown>)[key]) return false;
  }
  return true;
}

// useSettingsForm holds a settings card's edit state and the baseline the
// "Unsaved changes" cue compares against. The baseline is the last loaded or
// saved value: a load fills both, and reset(saved) after a save or a reload
// moves the baseline so the cue clears.
export function useSettingsForm<T extends object>(data: T | undefined) {
  const [form, setForm] = useState<T | null>(null);
  const [baseline, setBaseline] = useState<T | null>(null);
  useEffect(() => {
    if (data) {
      setForm(data);
      setBaseline(data);
    }
  }, [data]);
  const reset = useCallback((value: T) => {
    setForm(value);
    setBaseline(value);
  }, []);
  const dirty = form !== null && baseline !== null && !sameValues(form, baseline);
  return { form, setForm, dirty, reset };
}
