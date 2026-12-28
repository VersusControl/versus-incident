// agentAI — pure, DOM-free decision logic for the Enterprise AI-settings
// control.
//
// Everything here is intentionally side-effect-free so it can be unit-tested in
// the node vitest env (the UI has no jsdom/testing-library). The component is
// a thin shell over these helpers.

import { ApiError, type AISettingsView } from "@/lib/api";

// extractCode pulls the structured `code` discriminator out of an ApiError
// body (the server returns { error, code, remedy } on a guarded 422). Returns
// "" when the error is not an ApiError or carries no string code.
export function extractCode(err: unknown): string {
  if (
    err instanceof ApiError &&
    err.body &&
    typeof err.body === "object" &&
    "code" in err.body
  ) {
    const code = (err.body as { code: unknown }).code;
    return typeof code === "string" ? code : "";
  }
  return "";
}

// extractRemedy pulls the server-authored `remedy` string out of an ApiError
// body. Returns "" when absent — callers fall back to their own copy.
export function extractRemedy(err: unknown): string {
  if (
    err instanceof ApiError &&
    err.body &&
    typeof err.body === "object" &&
    "remedy" in err.body
  ) {
    const remedy = (err.body as { remedy: unknown }).remedy;
    return typeof remedy === "string" ? remedy : "";
  }
  return "";
}

// NO_ENCRYPTION_KEY_FALLBACK is shown when the server omits a remedy on the
// no_encryption_key denial.
export const NO_ENCRYPTION_KEY_FALLBACK =
  "Set VERSUS_ENTERPRISE_SECRET_KEY on the server so Versus can store the API key safely, then try again.";

// noEncryptionKeyMessage returns the actionable server-not-configured message
// when a key write was refused (422 with code "no_encryption_key"), else null.
export function noEncryptionKeyMessage(err: unknown): string | null {
  if (!(err instanceof ApiError) || err.status !== 422) return null;
  if (extractCode(err) !== "no_encryption_key") return null;
  return extractRemedy(err) || NO_ENCRYPTION_KEY_FALLBACK;
}

// keySetLabel renders the masked key status for display. It only ever shows the
// last four chars the server already masked — never a full key (which the UI
// never receives).
export function keySetLabel(keySet: boolean, last4: string): string {
  if (!keySet) return "No key set";
  const tail = last4.trim();
  return tail ? `Key set ····${tail}` : "Key set";
}

// ProviderKeyNotice is the pure verdict for the AI-settings provider `<select>`.
// It tells the control whether a provider change is staged and whether the
// operator must supply the selected provider's key before Save can proceed.
export interface ProviderKeyNotice {
  // show — a provider change is staged (the selection differs from the saved
  // provider); render the inline notice.
  show: boolean;
  // requireKey — a keyed provider changed but no new key was entered. The
  // control must block Save; the server independently enforces the invariant.
  requireKey: boolean;
  // tone — "warn" when a key is owed or a stored key will be cleared.
  tone: "warn" | "info";
  message: string;
}

// providerKeyNotice computes the staged-provider-change verdict from the saved
// provider, the currently-selected provider, and whether a new key was entered.
// It is the single source of truth for the inline notice and Save disabled
// state, kept DOM-free so it can be unit-tested in the node vitest env.
export function providerKeyNotice(
  savedProvider: string,
  selectedProvider: string,
  keyEntered: boolean,
  onOverride = false,
): ProviderKeyNotice {
  const sel = selectedProvider.trim();
  if (sel === "" && onOverride && savedProvider.trim() !== "") {
    return {
      show: true,
      requireKey: false,
      tone: "info",
      message:
        "To use the provider from the config file, choose Use config file below. Saving here keeps the current provider.",
    };
  }
  // A blank provider remains an explicit preserve operation at the API
  // boundary for enable-only writes and legacy clients.
  const changed = sel !== "" && sel !== savedProvider.trim();
  if (!changed) {
    return { show: false, requireKey: false, tone: "info", message: "" };
  }
  if (sel === "ollama") {
    return {
      show: true,
      requireKey: false,
      tone: "warn",
      message:
        "Saving will switch the model provider to Ollama and delete the saved API key.",
    };
  }
  if (keyEntered) {
    return {
      show: true,
      requireKey: false,
      tone: "info",
      message: `Saving will switch the model provider to ${sel} with the key you entered.`,
    };
  }
  return {
    show: true,
    requireKey: true,
    tone: "warn",
    message: `Enter a new API key to switch providers.`,
  };
}

export interface EndpointKeyNotice {
  show: boolean;
  requireKey: boolean;
  message: string;
}

export function endpointKeyNotice(
  savedBaseURL: string,
  selectedBaseURL: string,
  selectedProvider: string,
  keyEntered: boolean,
): EndpointKeyNotice {
  const saved = savedBaseURL.trim();
  const selected = selectedBaseURL.trim();
  if (saved === selected) {
    return { show: false, requireKey: false, message: "" };
  }

  const keyRequired = selected !== "" || selectedProvider.trim() !== "ollama";
  if (!keyRequired) {
    return {
      show: true,
      requireKey: false,
      message: "Saving will use the Ollama address and delete the saved API key.",
    };
  }
  if (keyEntered) {
    return {
      show: true,
      requireKey: false,
      message: selected
        ? "Saving will change the endpoint using the new API key you entered."
        : "Saving will switch to the native endpoint using the new API key you entered.",
    };
  }
  return {
    show: true,
    requireKey: true,
    message: "Enter a new API key when changing endpoint destinations.",
  };
}

export function effectiveAITransportLabel(baseURL: string, provider: string): string {
  if (baseURL.trim()) return "OpenAI-compatible (custom endpoint)";
  return provider.trim() || "the provider in the config file";
}

export function projectAISettingsProvider(
  view: Pick<AISettingsView, "provider" | "base_url"> & Partial<Pick<AISettingsView, "yaml_provider">>,
): string {
  return view.base_url.trim() ? "custom" : view.provider.trim() || view.yaml_provider?.trim() || "openai";
}

type ConfigFileAI = Partial<Pick<AISettingsView, "yaml_provider" | "yaml_base_url" | "yaml_usable">>;

/** Whether requests go where the config file sends them and need no key entered here. */
export function usesConfigFileAI(view: Pick<AISettingsView, "provider" | "base_url" | "key_set"> & ConfigFileAI): boolean {
  return Boolean(view.yaml_usable) && !view.key_set && sameAsConfigFile(view, view.base_url.trim() ? "openai" : view.provider.trim() || (view.yaml_provider ?? ""), view.base_url);
}

function sameAsConfigFile(file: ConfigFileAI, provider: string, baseURL: string): boolean {
  const address = (file.yaml_base_url ?? "").trim();
  return baseURL.trim() === address && provider === (address ? "openai" : (file.yaml_provider ?? "").trim());
}

/** Shown at the key field when the server refuses a save without a key. */
export function keyRequiredMessage(err: unknown): string | null {
  return extractCode(err) === "provider_key_required" ? "The saved key can't be used here. Enter the API key for this provider, then save." : null;
}

/**
 * What a save sends. With AI off a save always goes through: when the edits
 * need a key that was not entered, only the switch is sent, and the provider,
 * address and key in use stay as they are (`keepsRest`). Settings that repeat
 * a usable config file need no key either, and only the switch is sent.
 */
export function buildAISettingsSave(
  view: Pick<AISettingsView, "provider" | "base_url" | "source" | "key_set"> & ConfigFileAI & Partial<Pick<AISettingsView, "problem">>,
  enabled: boolean,
  selectedProvider: string,
  keyInput: string,
  baseURL: string,
) {
  const custom = selectedProvider === "custom";
  const provider = custom ? "openai" : selectedProvider;
  const selectedBaseURL = custom ? baseURL.trim() : "";
  const apiKey = keyInput.trim();
  const none = { show: false, requireKey: false, message: "" };
  const switchOnly = {
    input: { enabled, provider: "", apiKey: "", baseURL: undefined },
    providerNotice: { ...none, tone: "info" as const },
    endpointNotice: none,
    requireKey: false,
    customEndpointMissing: false,
  };
  const fileChosen = Boolean(view.yaml_usable) && sameAsConfigFile(view, provider, selectedBaseURL);
  if (!apiKey && fileChosen && usesConfigFileAI(view)) return { ...switchOnly, keepsRest: false };
  const providerNotice = providerKeyNotice(
    view.base_url.trim() ? "openai" : view.source === "override" ? view.provider : "",
    provider,
    apiKey.length > 0,
    view.source === "override",
  );
  const endpointNotice: EndpointKeyNotice = custom && !view.key_set && !apiKey
    ? {
        show: true,
        requireKey: true,
        message: "Enter a new API key to save a custom endpoint.",
      }
    : endpointKeyNotice(
        view.base_url,
        selectedBaseURL,
        provider,
        apiKey.length > 0,
      );
  const customEndpointMissing = custom && !selectedBaseURL;
  if (!enabled && (providerNotice.requireKey || endpointNotice.requireKey || customEndpointMissing)) {
    // Damaged settings hold nothing to keep, so the choice made here is saved.
    if (view.problem === "damaged" && !customEndpointMissing) return { ...switchOnly, input: { enabled, provider, apiKey, baseURL: selectedBaseURL }, keepsRest: false };
    return { ...switchOnly, keepsRest: view.problem !== "damaged" };
  }
  if (enabled && fileChosen && view.source === "override" && (providerNotice.requireKey || endpointNotice.requireKey)) {
    return {
      ...switchOnly,
      input: { enabled, provider, apiKey, baseURL: selectedBaseURL },
      providerNotice: {
        show: true,
        requireKey: true,
        tone: "warn" as const,
        message: "To go back to the AI in the config file, choose Use config file below. To use another key, enter it here.",
      },
      requireKey: true,
      keepsRest: false,
    };
  }
  return {
    input: { enabled, provider, apiKey, baseURL: selectedBaseURL as string | undefined },
    providerNotice,
    endpointNotice,
    requireKey: providerNotice.requireKey || endpointNotice.requireKey,
    customEndpointMissing,
    keepsRest: false,
  };
}
