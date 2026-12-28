import { Link } from "react-router-dom";
import clsx from "clsx";
import { patternPlace } from "@/lib/decisionLabels";
import { truncate } from "@/lib/format";

/** Links a pattern to the page that has it: Logs, or Metrics or Traces for a learned signal. */
export function PatternLink({ id, max, className, onClick }: { id: string; max?: number; className?: string; onClick?: () => void }) {
  const { name, to, isLog } = patternPlace(id);
  return (
    <Link to={to} onClick={onClick} title={isLog ? `Open pattern ${id}` : name} className={clsx("text-link hover:underline", isLog && "font-mono", className)}>
      {max && isLog ? truncate(name, max) : name}
    </Link>
  );
}
