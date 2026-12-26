import { Link } from "react-router-dom";
import { useEffectiveRole } from "@/lib/useEffectiveRole";

const AI_SETTINGS_DOCS_URL = "https://docs.versusincident.com/#/agent/configuration?id=ai";
const place = "Admin > AI provider";

/** The sentence that says how to turn AI on, with a link to the place it names. */
export function AIOffText({ text }: { text: string }) {
  const access = useEffectiveRole();
  // Someone who isn't an admin finds nothing to change there.
  const at = access.enterprise && !access.isAdmin ? -1 : text.indexOf(place);
  if (at >= 0) {
    return <>{text.slice(0, at)}<Link to="/admin?section=ai" className="text-link hover:underline">{place}</Link>{text.slice(at + place.length)}</>;
  }
  if (!text.includes("config.yaml")) return <>{text}</>;
  return <>{text} <a href={AI_SETTINGS_DOCS_URL} target="_blank" rel="noreferrer" className="text-link hover:underline">How to turn on AI</a></>;
}
