package config

import (
	"context"
	"sync"

	"github.com/VersusControl/versus-incident/pkg/safego"
)

// alertresolver.go — the single-slot runtime notification-channel config
// resolver seam.
//
// It lets a consumer (the enterprise hooks.Register) override the effective
// notification-channel configuration (`alert.*`: credentials + enable, per
// channel) at RUNTIME, so the incident emission path re-resolves the effective
// channel config on every incident instead of being pinned to the static YAML
// `alert.*` config for the life of the process.
//
// It is the direct sibling of the pkg/agent AISettingsResolver /
// SetAISettingsResolver seam: one process-wide slot, registered once at
// boot, mutex-guarded. OSS registers nothing, so alertConfigResolver() returns
// nil and the emission path uses the static YAML `alert.*` config unchanged —
// community behaviour is byte-for-byte unchanged (one nil-check, no clone, no
// allocations, no goroutines).
//
// ============================================================================
// CONTROL-API CONTRACT for the Enterprise consumer
// ============================================================================
//
// The enterprise module (versus-enterprise/pkg/runtimechannels) fills this
// seam with a store-backed, license-gated, per-org Resolver that seals channel
// secrets at rest (reusing runtimeai.Crypto). It exposes a control API that the
// admin UI calls. Enterprise MUST implement EXACTLY the following contract so
// the OSS seam, the store, and the UI compose:
//
//	:channel ∈ {slack, telegram, viber, email, msteams, lark}  (unknown ⇒ 400)
//
//	GET  /enterprise/api/agent/channel-settings
//	  → 200 masked view of ALL SIX channels. NEVER returns a raw secret.
//	    {
//	      "channels": {
//	        "slack": {
//	          "enabled":      true,          // effective enable (override or yaml)
//	          "configured":   true,          // a runtime override exists for this channel
//	          "source":       "override",    // "override" | "yaml"
//	          "yaml_enabled": false,         // the YAML floor's enable, for provenance
//	          "fields": {
//	            "token":      { "set": true,  "hint": "…x9f2" },   // last-4 for token-like
//	            "channel_id": { "set": true,  "hint": "C0123…" }   // non-secret echoed/masked
//	          }
//	        },
//	        "telegram": { … }, "viber": { … }, "email": { … },
//	        "msteams":  { … }, "lark":  { … }
//	      }
//	    }
//	    Masking rule (write-only): token-like secrets (Slack token, Telegram /
//	    Viber bot tokens, SMTP password/username) → last-4 hint only; URL-like
//	    secrets (Teams / Lark webhooks) → scheme+host only, path/query masked.
//	    No read path EVER returns the plaintext secret.
//
//	PUT  /enterprise/api/agent/channel-settings/:channel
//	  ← per-channel config body. A PRESENT secret field is sealed; a BLANK or
//	    OMITTED secret field PRESERVES the existing sealed value (so enable can
//	    be toggled or a channel id changed without resubmitting the token).
//	    Shape-validated against the factory's required-field rules; malformed ⇒
//	    400 (audited denial, never persisted). If no master key is configured a
//	    secret write is refused ⇒ 422 no_encryption_key (plaintext never
//	    persisted). Write-through updates the resolver's per-org cache
//	    synchronously so the NEXT incident uses it (no restart).
//	  → 200 masked response (same shape as one GET channel entry).
//
//	DELETE /enterprise/api/agent/channel-settings/:channel
//	  → clears that channel's override (writes a cleared marker) ⇒ resolver
//	    returns "no opinion" for it ⇒ reverts to the YAML floor on next send.
//
//	POST /enterprise/api/agent/channel-settings/:channel/test   (optional)
//	  → test-send with the candidate/effective config (optional pre-save
//	    validate) without persisting; rate-limited per org; audited.
//
//	Gating (all routes): licenseGate (403 community) → rbac.Require
//	(runtime:manage) (401 no session, 403 wrong role, 503 nil guard). Org is
//	taken from middleware.OrgFromContext, NEVER a caller-supplied body/header.
//	Every PUT/DELETE/test is audited (success AND denial) with a real subject
//	and a NON-SECRET target summary.
//
// The single ResolveAlert method below is the ONE seam Enterprise implements to
// feed the send path; the masked Get / per-channel Set / Clear used by the
// control API live entirely inside the enterprise resolver and never touch OSS.

// AlertConfigResolver resolves the effective notification-channel config at
// runtime. Implementations overlay this org's runtime channel overrides onto
// base — a per-request CLONE the caller owns — IN PLACE, per channel, and
// report whether any override was applied.
//
// Contract:
//   - Only channels the resolver holds an override for are overlaid; every
//     other channel is left exactly as base (the YAML floor) — partial override.
//   - It MUST NOT mutate global config; base is always a caller-owned clone.
//   - It MUST be fail-closed per channel: if a persisted override for a channel
//     fails to decrypt or is malformed, the resolver leaves THAT channel at its
//     base (YAML) value rather than breaking it. A corrupt override reverts to
//     YAML, it never silently mutes a channel.
//   - ctx carries the effective org for a future multi-tenant build; the
//     single-org resolver uses its boot-pinned org and may ignore ctx.
//   - It returns applied=true if it changed base at all, false if it had no
//     opinion for any channel (base untouched).
type AlertConfigResolver interface {
	ResolveAlert(ctx context.Context, base *AlertConfig) (applied bool)
}

// AlertSettingsReader is an optional capability of an AlertConfigResolver whose
// overrides can be out of reach. AlertSettingsKnown reports false while a
// channel that is missing, or that has its value from the config file, may be
// set up differently: until the overrides were read once, and for as long as the
// secret of a channel that is on can't be decrypted. That can last until
// somebody corrects the key or the secret.
type AlertSettingsReader interface {
	AlertSettingsKnown() bool
}

// AlertSettingsKnown reports whether the channels of an alert are all there are.
func AlertSettingsKnown() bool {
	reader, ok := alertConfigResolver().(AlertSettingsReader)
	return !ok || reader.AlertSettingsKnown()
}

// Process-wide single slot. A consumer registers a resolver at boot; the
// emission path reads it once per incident. Mutex-guarded so a boot-time
// registration is safely visible to the HTTP handler and worker goroutines.
var (
	alertResolverMu   sync.Mutex
	alertResolverSlot AlertConfigResolver
)

// SetAlertConfigResolver registers the resolver used to override the effective
// notification-channel config at runtime. Last-wins: a second call replaces the
// first. Passing nil clears the slot (back to the YAML floor). OSS ships none,
// so the emission path uses the static `alert.*` config unchanged. This is the
// entry point the enterprise hooks.Register attaches to (mirror of
// SetAISettingsResolver). Call at boot.
func SetAlertConfigResolver(r AlertConfigResolver) {
	alertResolverMu.Lock()
	defer alertResolverMu.Unlock()
	alertResolverSlot = r
}

// alertConfigResolver returns the registered resolver, or nil when none is set
// (community mode).
func alertConfigResolver() AlertConfigResolver {
	alertResolverMu.Lock()
	defer alertResolverMu.Unlock()
	return alertResolverSlot
}

// EffectiveAlertConfig returns the runtime-effective notification-channel
// config for READ-ONLY display surfaces (the admin config endpoint), applying
// the same runtime-override → YAML precedence the emission path applies.
//
// Reporting the static `alert.*` config here would go stale the moment an
// operator hot-configured a channel: the endpoint would show a channel disabled
// (or its credential unset) while the very next incident was delivered through
// it. Callers still render secrets as set/unset markers — this returns the
// effective config, never a disclosure path.
//
// It is fail-safe in the same way as the emission path: a resolver that panics
// or has no opinion yields the YAML floor. OSS registers no resolver, so it
// returns the global Alert config with no clone and no allocation.
func EffectiveAlertConfig(ctx context.Context) AlertConfig {
	if cfg == nil {
		return AlertConfig{}
	}
	r := alertConfigResolver()
	if r == nil {
		return cfg.Alert
	}
	candidate := cloneAlertConfig(cfg.Alert)
	if safeResolveAlert(ctx, r, &candidate) {
		return candidate
	}
	return cfg.Alert
}

// applyAlertResolver overlays the registered runtime channel override onto the
// cloned config's Alert section. It is a no-op when no resolver is registered
// (community). It is FAIL-SAFE: the resolver is run against a scratch copy of
// the Alert config, and the result is swapped into the clone only if the
// resolver applied an override AND did not panic. So a resolver that panics or
// misbehaves mid-overlay can never leave the clone half-mutated — the clone
// keeps its YAML floor and alerting is never silently broken by a bad override.
// (Per-channel fail-closed — a single corrupt channel reverting to YAML — is
// the resolver's own responsibility per the AlertConfigResolver contract.)
func applyAlertResolver(ctx context.Context, cloned *Config) {
	r := alertConfigResolver()
	if r == nil || cloned == nil {
		return
	}
	candidate := cloneAlertConfig(cloned.Alert)
	if safeResolveAlert(ctx, r, &candidate) {
		cloned.Alert = candidate
	}
}

// safeResolveAlert calls the resolver under a recover so a panicking resolver
// falls back to the YAML floor (applied=false) instead of crashing the
// emission path. The value of the panic is not logged, because it can hold a
// secret.
func safeResolveAlert(ctx context.Context, r AlertConfigResolver, base *AlertConfig) (applied bool) {
	err := safego.Call("config: reading the channel settings", func() error {
		applied = r.ResolveAlert(ctx, base)
		return nil
	})
	return err == nil && applied
}
