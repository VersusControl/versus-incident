import { Sparkles } from "lucide-react";
import { AIOffText } from "@/components/AIOffText";
import { useAIOffHelp } from "@/lib/useAIOffHelp";

/** Says why chat can't answer, and what this reader can do. */
export function AIOffNotice() {
  const help = useAIOffHelp(true);
  return (
    <div role="status" className="flex items-start gap-3 rounded-card border border-ink-500/70 bg-surface p-4 text-sm shadow-card">
      <Sparkles size={16} className="mt-0.5 shrink-0 text-ink-300" aria-hidden />
      <div className="min-w-0">
        <h2 className="font-semibold text-ink-50">Chat needs AI</h2>
        {help && <p className="mt-1 text-ink-300 [overflow-wrap:anywhere]"><AIOffText text={help} /></p>}
      </div>
    </div>
  );
}
