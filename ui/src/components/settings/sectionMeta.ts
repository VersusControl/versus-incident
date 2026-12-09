import { createContext, useContext, useEffect } from "react";

// A section can put a short count in its section header ("4 configured").
// SettingsLayout provides the setter; the section calls useSectionMeta.
export const SectionMetaContext = createContext<(meta: string | null) => void>(() => {});

export function useSectionMeta(meta: string | null) {
  const set = useContext(SectionMetaContext);
  useEffect(() => {
    set(meta);
    return () => set(null);
  }, [meta, set]);
}
