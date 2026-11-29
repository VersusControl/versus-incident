package config

import "crypto/x509"

// -----------------------------------------------------------------------------
// Agent mode (AI incident detection)
// -----------------------------------------------------------------------------

// DefaultAutoPromoteAfter is the sighting count at which a learned pattern is
// auto-promoted to "known" when the operator omits, blanks, or sets a
// non-positive auto_promote_after. It is the single source of truth for that
// default: the config loader normalizes any value <= 0 up to this, and the
// learning engine and readiness view fall back to it as well, so there is no
// "disabled / manual-only" promotion state.
const DefaultAutoPromoteAfter = 100

type AgentConfig struct {
	Enable         bool   `mapstructure:"enable"`
	Mode           string `mapstructure:"mode"`          // training | shadow | detect
	PollInterval   string `mapstructure:"poll_interval"` // e.g. "30s"
	Lookback       string `mapstructure:"lookback"`      // e.g. "5m"
	BatchMax       int    `mapstructure:"batch_max"`
	SignalMaxBytes int    `mapstructure:"signal_max_bytes"`

	// NewServiceGrace is the duration a newly discovered service stays in
	// implicit training mode before detect-mode AI analysis begins. Signals
	// from a service still in its grace period flow through the full pipeline
	// (redact → regex → miner → catalog) but are not forwarded to the AI
	// analyzer. Set to "0" to disable (all services analysed immediately).
	NewServiceGrace string `mapstructure:"new_service_grace"` // e.g. "30m"
	// ServicePatterns is an ordered list of regexes applied to each
	// (post-redaction) log message to discover the service name.
	ServicePatterns []string `mapstructure:"service_patterns"`

	Redaction AgentRedactionConfig `mapstructure:"redaction"`
	Catalog   AgentCatalogConfig   `mapstructure:"catalog"`
	Miner     AgentMinerConfig     `mapstructure:"miner"`
	Regex     AgentRegexConfig     `mapstructure:"regex"`
	AI        AgentAIConfig        `mapstructure:"ai"`

	// Sources is the list of enabled signal sources. Versus loads it from
	// the file `agent_sources.yaml` sitting next to the main config file
	// (path is hardcoded; missing file is OK — the agent simply has no
	// sources). The file's top-level key is `sources`. ${VAR} references
	// in the file are expanded against the process environment.
	Sources []AgentSourceConfig `mapstructure:"sources"`

	// Tools holds per-tool configuration for agent tools that need external
	// data (e.g. `recent_changes` git repositories and the `describe_dependencies`
	// service-dependency graph).
	// Versus loads it from the file `tools.yaml` sitting next to the main
	// config file (path is hardcoded; missing file is OK — tools needing
	// config then simply degrade to a clean "nothing found"). The file's
	// top-level key is `tools`. This is per-tool DATA config, not a
	// registration allow-list: tools are still registered in code via
	// `analyzetools.Default`.
	Tools ToolsConfig `mapstructure:"tools"`
}

type AgentRedactionConfig struct {
	Enable        bool     `mapstructure:"enable"`
	RedactIPs     bool     `mapstructure:"redact_ips"`
	ExtraPatterns []string `mapstructure:"extra_patterns"`
}

type AgentCatalogConfig struct {
	PersistInterval  string `mapstructure:"persist_interval"`   // e.g. "30s"
	AutoPromoteAfter int    `mapstructure:"auto_promote_after"` // sightings to "known"; <=0 is normalized to DefaultAutoPromoteAfter
	// SpikeZ is the z-score threshold: a known pattern is re-flagged as a spike
	// when its per-second rate sits this many standard deviations above the
	// learned baseline (self-scaling, so a burst on a high-volume pattern trips
	// even though its mean is large). Default 3.0.
	SpikeZ float64 `mapstructure:"spike_z"`
	// SpikeAbsCeiling is a deterministic safety net: a tick with at least this
	// many matches always surfaces, regardless of the z-score or warmup. 0
	// disables it (opt-in). Default 0.
	SpikeAbsCeiling int `mapstructure:"spike_abs_ceiling"`
	// SpikeSustainTicks is how many CONSECUTIVE spiking ticks are required
	// before firing — a debounce against single noisy ticks. 1 (the default)
	// fires on the first tick (no debounce).
	SpikeSustainTicks int `mapstructure:"spike_sustain_ticks"`
	// SpikeMinFrequency is the minimum tick count required before a spike can
	// fire — an absolute noise floor so a low-count pattern can't page on a
	// couple of matches. Default 5.
	SpikeMinFrequency int `mapstructure:"spike_min_frequency"`
	// SpikeMinBaselineCount is the warmup/confidence gate: the pattern must
	// have been seen this many times overall before the z-score is trusted
	// (until then only the absolute ceiling can fire). Default 20.
	SpikeMinBaselineCount int `mapstructure:"spike_min_baseline_count"`
	// SpikeMultiplier is DEPRECATED and no longer drives detection (the
	// threshold moved from a volume-blind ratio to the z-score above). It is
	// still parsed so an existing config loads without error; a one-time
	// deprecation notice is logged when it is set. Remove it from your config.
	SpikeMultiplier float64 `mapstructure:"spike_multiplier"`
}

// Spike-detection defaults, applied when the corresponding config key is unset
// (zero). They mirror the founder-approved locked defaults.
const (
	DefaultSpikeZ                = 3.0
	DefaultSpikeMinFrequency     = 5
	DefaultSpikeMinBaselineCount = 20
	DefaultSpikeSustainTicks     = 1
)

// CatalogBlobName is the storage blob key used by the agent catalog.
// Backends translate this into a path / redis key / row.
const CatalogBlobName = "patterns"

// ShadowBlobName is the storage blob key used by the shadow log.
const ShadowBlobName = "shadow"

// AICacheBlobName is the storage blob key used by the AI SRE result
// cache (per-pattern findings, ttl-bounded).
const AICacheBlobName = "ai_cache"

type AgentMinerConfig struct {
	SimilarityThreshold float64 `mapstructure:"similarity_threshold"`
	TreeDepth           int     `mapstructure:"tree_depth"`
	MaxChildren         int     `mapstructure:"max_children"`
}

type AgentRegexRule struct {
	Name    string `mapstructure:"name"`
	Pattern string `mapstructure:"pattern"`
}

type AgentRegexConfig struct {
	DefaultPattern string           `mapstructure:"default_pattern"`
	Rules          []AgentRegexRule `mapstructure:"rules"`

	// Metrics and Traces are OPTIONAL top-level per-KIND regex overrides,
	// siblings of DefaultPattern (which is the logs default). They apply to
	// every source of that kind. Both default to empty, which means "learn
	// all" — metrics/traces are not text-filtered by default. They are not
	// shipped in the sample config.yaml; an operator opts in only to narrow a
	// kind. Logs are unaffected (they always use DefaultPattern + Rules).
	Metrics string `mapstructure:"metrics"`
	Traces  string `mapstructure:"traces"`
}

type AgentSourceConfig struct {
	Name              string                          `mapstructure:"name"`
	Type              string                          `mapstructure:"type"` // "elasticsearch" | "file" | "loki" | "cloudwatchlogs" | "graylog" | "splunk" | "signoz" | <registered type, e.g. "prometheus"/"traces" via Versus Enterprise>
	Enable            bool                            `mapstructure:"enable"`
	KubernetesCluster string                          `mapstructure:"kubernetes_cluster"`
	Elasticsearch     AgentElasticsearchSourceConfig  `mapstructure:"elasticsearch"`
	File              AgentFileSourceConfig           `mapstructure:"file"`
	Loki              AgentLokiSourceConfig           `mapstructure:"loki"`
	CloudWatchLogs    AgentCloudWatchLogsSourceConfig `mapstructure:"cloudwatchlogs"`
	Graylog           AgentGraylogSourceConfig        `mapstructure:"graylog"`
	Splunk            AgentSplunkSourceConfig         `mapstructure:"splunk"`
	Signoz            AgentSignozSourceConfig         `mapstructure:"signoz"`
	// Options is a generic per-source settings block consumed by source
	// types resolved through the runtime registration hook
	// (signalsources.Register) rather than built into OSS — e.g. the
	// enterprise metric (`prometheus`) and trace (`traces`) data sources.
	// Built-in OSS log sources use their dedicated typed blocks above and
	// ignore this field. The registered Factory decodes this map into its
	// own concrete config struct.
	Options map[string]interface{} `mapstructure:"options"`
}

// AgentFileSourceConfig drives the file-tailing SignalSource.
//
// The file source is the cheapest way to exercise the agent end-to-end: drop a
// log file on disk, point the agent at it, restart, and watch the catalog
// fill up. It tracks its position in a sidecar cursor file so it survives
// restarts and handles log rotation (file shrinks → start over from offset 0).
type AgentFileSourceConfig struct {
	// Path to the log file. Globs are NOT supported (one source = one file).
	Path string `mapstructure:"path"`
	// Format: "text" (default) or "json" (one JSON object per line).
	Format string `mapstructure:"format"`
	// CursorPath overrides the default sidecar cursor file location
	// (default: a ".versus-cursor-<source_name>" file next to the watched log file).
	CursorPath string `mapstructure:"cursor_path"`
	// FromBeginning controls behavior when there is no cursor yet.
	// false (default) starts at the current end of the file (tail-like).
	// true reads the whole file from the start (replay-like — useful for tests).
	FromBeginning bool `mapstructure:"from_beginning"`
	// MaxLineBytes caps a single line's length to protect memory; longer
	// lines are truncated. Default 64 KiB.
	MaxLineBytes int `mapstructure:"max_line_bytes"`
	// MaxLinesPerPull caps the number of lines returned by a single Pull.
	// When the file has a large backlog (e.g. from_beginning=true on a 100k-
	// line file), this paginates the backfill across ticks so the worker's
	// batch_max truncation never silently drops unread tail content. The
	// byte offset only advances over what was actually consumed in this
	// Pull, so the next tick resumes exactly where this one stopped.
	// Default 1000.
	MaxLinesPerPull int `mapstructure:"max_lines_per_pull"`

	// Text-mode options ------------------------------------------------------

	// TimestampLayout is a Go time layout (e.g. "2006-01-02T15:04:05Z07:00")
	// used to parse a leading timestamp from each line. When empty the
	// source uses time.Now() at read time. Default tries RFC3339Nano then
	// RFC3339, then "2006-01-02 15:04:05".
	TimestampLayout string `mapstructure:"timestamp_layout"`

	// JSON-mode options ------------------------------------------------------

	MessageField   string `mapstructure:"message_field"`   // default: "message"
	TimestampField string `mapstructure:"timestamp_field"` // default: "@timestamp"
	SeverityField  string `mapstructure:"severity_field"`  // default: "level"
}

type AgentElasticsearchSourceConfig struct {
	Addresses          []string `mapstructure:"addresses"`
	Username           string   `mapstructure:"username"`
	Password           string   `mapstructure:"password"`
	APIKey             string   `mapstructure:"api_key"`
	InsecureSkipVerify bool     `mapstructure:"insecure_skip_verify"`
	AllowLoopback      bool     `mapstructure:"allow_loopback"`
	Index              string   `mapstructure:"index"`
	TimeField          string   `mapstructure:"time_field"`
	TieBreakerField    string   `mapstructure:"tie_breaker_field"`
	Query              string   `mapstructure:"query"` // Lucene-style query string
	MessageField       string   `mapstructure:"message_field"`
	SeverityField      string   `mapstructure:"severity_field"`
	ExtraFields        []string `mapstructure:"extra_fields"`
	PageSize           int      `mapstructure:"page_size"`
	// ReorderWindow is how far back (a Go duration, e.g. "1m") each tick
	// re-scans below the cursor to catch documents that were indexed with a
	// timestamp behind the newest one already seen — refresh lag, clock skew,
	// or bursty/late ingestion. Docs indexed more than ReorderWindow behind the
	// cursor are NOT recovered; this is the bounded trade-off that keeps the
	// per-tick dedup set memory-bounded. Empty/invalid → 1m default.
	ReorderWindow string `mapstructure:"reorder_window"`
}

// AgentLokiSourceConfig drives the Grafana Loki SignalSource.
//
// The source uses Loki's HTTP `query_range` endpoint with `direction=forward`
// so the stream is read oldest-first and pagination is cursor-friendly. The
// cursor is the maximum log timestamp seen on the previous tick.
type AgentLokiSourceConfig struct {
	// Address is the Loki base URL, e.g. "http://loki:3100".
	Address string `mapstructure:"address"`
	// TenantID, when set, is sent as the `X-Scope-OrgID` header (multi-tenant
	// Loki / Grafana Cloud).
	TenantID string `mapstructure:"tenant_id"`
	// Username/Password enable HTTP Basic auth (Grafana Cloud uses
	// instance ID / API token).
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
	// BearerToken is sent as `Authorization: Bearer <token>` when set.
	// Mutually exclusive with Username/Password (Bearer wins).
	BearerToken        string `mapstructure:"bearer_token"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
	// Query is a LogQL selector, e.g. `{app="api",env="prod"} |= "error"`.
	// Required.
	Query string `mapstructure:"query"`
	// ServiceLabel maps native tool service filters to a stream label. Empty defaults to "service".
	ServiceLabel string `mapstructure:"service_label"`
	// SeverityField, when set, is read from each entry's stream labels
	// (e.g. "level") to populate Signal.Severity.
	SeverityField string `mapstructure:"severity_field"`
	// ExtraLabels are additional stream labels copied into Signal.Fields.
	ExtraLabels []string `mapstructure:"extra_labels"`
	// PageSize is the per-query limit (Loki caps this around 5000 by
	// default). Default 500.
	PageSize int `mapstructure:"page_size"`
}

// AgentCloudWatchLogsSourceConfig drives the AWS CloudWatch Logs SignalSource.
//
// The source uses the `FilterLogEvents` API (cheap, real-time, no async
// query lifecycle). Authentication is the standard AWS SDK chain
// (env vars, shared credentials file, IAM role).
type AgentCloudWatchLogsSourceConfig struct {
	// Region, e.g. "us-east-1". Required.
	Region string `mapstructure:"region"`
	// LogGroupName is the CloudWatch log group, e.g. "/aws/lambda/my-fn".
	// Required.
	LogGroupName string `mapstructure:"log_group_name"`
	// LogStreamPrefix optionally restricts events to streams whose name
	// starts with this prefix (cheaper than scanning the whole group).
	LogStreamPrefix string `mapstructure:"log_stream_prefix"`
	// FilterPattern is a CloudWatch Logs filter pattern (NOT a regex).
	// See AWS docs. Empty matches every event.
	FilterPattern string `mapstructure:"filter_pattern"`
	// PageSize is the per-call limit (max 10000). Default 500.
	PageSize int `mapstructure:"page_size"`
	// ReorderWindow opts this source into the shared tailing convention: each
	// tick re-reads an INCLUSIVE window this far below the poll cursor and
	// suppresses what it already delivered with a persisted event-id set.
	//
	// Unset (the default) keeps the strict `startTime = cursor + 1ms` scan,
	// which never re-reads anything and so never duplicates, but drops an event
	// that shares the cursor's millisecond — CloudWatch timestamps are
	// millisecond-precision and bursty, so that is a real, if rare, loss. Set a
	// window (e.g. "1m") to trade the re-read for exactly-once delivery at the
	// boundary. Events arriving more than ReorderWindow late are still not
	// recovered.
	ReorderWindow string `mapstructure:"reorder_window"`
}

// AgentGraylogSourceConfig drives the Graylog SignalSource.
//
// The source uses Graylog's `search/universal/absolute` REST endpoint —
// synchronous, sorted by timestamp ascending, and cursor-friendly.
type AgentGraylogSourceConfig struct {
	// Address is the Graylog base URL, e.g. "https://graylog:9000".
	Address string `mapstructure:"address"`
	// Username + Password for HTTP Basic auth. Standard Graylog login.
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
	// APIToken is an alternative to Username/Password. When set the
	// source sends Basic auth with the token as the username and the
	// literal string "token" as the password (Graylog convention).
	APIToken           string `mapstructure:"api_token"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
	// Query is a Graylog search string, e.g. `level:ERROR AND service:api`.
	// Defaults to "*" (match all) when empty.
	Query string `mapstructure:"query"`
	// StreamID optionally restricts the search to a single stream
	// (Graylog stream ids look like "000000000000000000000001").
	StreamID string `mapstructure:"stream_id"`
	// MessageField is the field copied into Signal.Message.
	// Default "message".
	MessageField string `mapstructure:"message_field"`
	// SeverityField is the field copied into Signal.Severity.
	// Default "level".
	SeverityField string `mapstructure:"severity_field"`
	// Fields, when non-empty, restricts the server-side projection to
	// these fields (faster + smaller responses).
	Fields []string `mapstructure:"fields"`
	// ExtraFields are additional fields copied into Signal.Fields. They
	// must also appear in Fields (or Fields must be empty so the server
	// returns the whole document).
	ExtraFields []string `mapstructure:"extra_fields"`
	// PageSize caps results per tick (Graylog default cap is 150).
	// Default 500.
	PageSize int `mapstructure:"page_size"`
}

// AgentSplunkSourceConfig drives the Splunk SignalSource.
//
// The source uses Splunk's `search/v2/jobs/export` REST endpoint for
// streaming JSON results. Auth uses a bearer token by default (HEC /
// auth tokens); HTTP Basic is the fallback for username/password setups.
type AgentSplunkSourceConfig struct {
	// Address is the Splunk REST base URL, e.g. "https://splunk:8089".
	Address string `mapstructure:"address"`
	Owner   string `mapstructure:"owner"`
	App     string `mapstructure:"app"`
	// Token is sent as `Authorization: Bearer <token>` and takes
	// priority over Username/Password when set.
	Token string `mapstructure:"token"`
	// Username + Password fall back to HTTP Basic auth.
	Username           string `mapstructure:"username"`
	Password           string `mapstructure:"password"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
	// Search is the SPL query. May start with the `search` command
	// (added automatically when missing). Example:
	// `index=main sourcetype=api level=error`.
	Search string `mapstructure:"search"`
	// TimeField is the timestamp field on each result. Default "_time".
	TimeField string `mapstructure:"time_field"`
	// MessageField is the field copied into Signal.Message.
	// Default "_raw".
	MessageField string `mapstructure:"message_field"`
	// SeverityField is the field copied into Signal.Severity. Empty by
	// default — Splunk events do not have a canonical severity field.
	SeverityField string `mapstructure:"severity_field"`
	// ExtraFields are copied into Signal.Fields.
	ExtraFields []string `mapstructure:"extra_fields"`
	// PageSize caps results per tick. Default 500.
	PageSize int `mapstructure:"page_size"`
}

// AgentSignozSourceConfig drives the SigNoz logs SignalSource.
//
// The source reads SigNoz's v5 query API — `POST /api/v5/query_range` with
// `requestType: raw` and `signal: logs` — which is the same endpoint and the
// same `SIGNOZ-API-KEY` header on SigNoz Cloud and on self-hosted. The endpoint
// first ships in SigNoz v0.87.0 (verified against the tagged sources: absent in
// v0.86.0, registered in v0.87.0), so that is the compatibility floor.
//
// SigNoz paginates with offset+limit rather than a server cursor, and its
// request bounds are MILLISECOND precision, so a bare-timestamp cursor would
// drop rows that share the boundary millisecond. This source therefore uses the
// Elasticsearch tailing model instead: each tick re-scans a bounded
// ReorderWindow below the poll cursor with `order: [timestamp asc, id asc]` and
// de-duplicates on the log row `id`.
type AgentSignozSourceConfig struct {
	// Address is the SigNoz base URL, e.g. "https://signoz.example.internal" (self-hosted,
	// the UI/API port) or "https://<region>.signoz.cloud" (Cloud). Required.
	Address string `mapstructure:"address"`
	// APIKey is sent as the `SIGNOZ-API-KEY` header. Required. This is the
	// QUERY api key issued from Settings → API Keys — not the
	// `signoz-ingestion-key` that shippers use to write telemetry.
	//
	// It is delivered as a header, never as a query parameter, so a SigNoz URL
	// appearing in a log line or an error string cannot leak it.
	APIKey string `mapstructure:"api_key"`
	// InsecureSkipVerify disables certificate verification for HTTPS. It has no
	// effect when Address uses HTTP.
	InsecureSkipVerify bool `mapstructure:"insecure_skip_verify"`
	// AllowLoopback permits a loopback destination for local testing.
	AllowLoopback bool `mapstructure:"allow_loopback"`
	// RootCAs optionally supplies additional trust roots for programmatic source
	// construction. It is not loaded from or exposed through operator config.
	RootCAs *x509.CertPool `mapstructure:"-" json:"-" yaml:"-"`
	// AllowPrivateNetworks permits RFC1918 and unique-local destinations for
	// explicitly trusted self-hosted SigNoz deployments.
	AllowPrivateNetworks bool `mapstructure:"allow_private_networks"`
	// Query is a SigNoz v5 filter EXPRESSION (the same syntax the Logs
	// Explorer filter bar takes), e.g.
	// `severity_text = 'ERROR' AND service.name = 'api'`.
	// Empty matches every log in the window.
	Query string `mapstructure:"query"`
	// MessageField is the row attribute copied into Signal.Message.
	// Default "body".
	MessageField string `mapstructure:"message_field"`
	// SeverityField is the row attribute copied into Signal.Severity.
	// Default "severity_text".
	SeverityField string `mapstructure:"severity_field"`
	// ExtraFields are additional row attributes copied into Signal.Fields.
	//
	// SigNoz nests OTLP attributes in per-type maps whose KEYS carry the dots
	// (`resources_string: {"service.name": "checkout"}`), so a name is resolved
	// against a top-level column first ("body", "severity_text"), then as a
	// container-qualified path ("resources_string.service.name"), then as a
	// bare attribute searched across the attribute containers in a fixed order
	// — resource attributes first, then log-record, then scope — and finally as
	// a nested JSON path.
	//
	// "service.name" and "resources_string.service.name" therefore both work
	// and both land in Signal.Fields under "service.name": the container names
	// SigNoz's storage column, not the attribute, so it is stripped from the
	// emitted key.
	ExtraFields []string `mapstructure:"extra_fields"`
	// PageSize is the per-request `limit`; the source walks `offset` within a
	// tick until a short page arrives. Default 500, clamped to 1000 so one
	// misconfigured source cannot ask SigNoz for an unbounded result set.
	PageSize int `mapstructure:"page_size"`
	// ReorderWindow is how far back (a Go duration, e.g. "2m") each tick
	// re-scans below the cursor to catch rows that became queryable after the
	// cursor passed their timestamp — collector batching, ClickHouse insert
	// lag, clock skew. Rows arriving more than ReorderWindow late are NOT
	// recovered; that bound is what keeps the per-tick dedup set small.
	// Empty/invalid → 2m default.
	//
	// The 2m default is an INFERENCE from the collector-plus-ClickHouse ingest
	// path, not a measured ingest-to-queryable delay — SigNoz documents no
	// ordering or visibility guarantee. Lower it if you have measured your own
	// pipeline.
	ReorderWindow string `mapstructure:"reorder_window"`
}

// The struct and env overrides are wired today; the concrete HTTP client
// and prompt builder land alongside detect-mode emission.
type AgentAIConfig struct {
	// Enable gates whether the AI SRE is called at all. When false
	// (the default) detect mode still classifies patterns but never calls
	// the LLM — it only logs what it would have sent. This allows operators
	// to run detect mode in a "dry-run" fashion without an API key.
	Enable bool `mapstructure:"enable"`
	// Provider selects the model backend the eino layer constructs
	// (e.g. "openai", "deepseek", "qwen", "ollama", "claude"). Empty
	// defaults to "openai". The single APIKey below is the credential for
	// the SELECTED provider — operators change the key to match when they
	// switch provider. An unsupported value fails fast at model construction.
	Provider string `mapstructure:"provider"`
	BaseURL  string `mapstructure:"base_url"`
	// APIKey is the bearer token sent in the Authorization header.
	APIKey string `mapstructure:"api_key"`
	// Model is the model identifier, e.g. "gpt-4o-mini".
	Model string `mapstructure:"model"`
	// Temperature controls randomness (0.0–2.0). Default 0.2.
	Temperature float64 `mapstructure:"temperature"`
	// ReasoningEffort is sent to OpenAI as reasoning_effort ("none", "low",
	// "medium", "high", ...). Empty sends nothing, so the model uses its own
	// default. gpt-6 models take an explicit temperature, and gpt-6-luna takes
	// tools in Chat Completions, only with "none"; at any other effort the
	// OpenAI builder leaves temperature out. Other providers ignore it.
	ReasoningEffort string `mapstructure:"reasoning_effort"`
	// MaxTokens caps the response length. Default 512.
	MaxTokens int `mapstructure:"max_tokens"`
	// MaxCallsPerHour is a sliding-window rate limit. 0 = unlimited.
	MaxCallsPerHour int `mapstructure:"max_calls_per_hour"`
	// CacheTTL is how long an AI result for a pattern_id is cached to
	// avoid re-asking about the same pattern. Default "1h".
	CacheTTL string `mapstructure:"cache_ttl"`

	// Detect, Analyze, and Chat are per-task overrides. Empty fields fall back
	// to the top-level defaults above, so a single shared block keeps
	// working unchanged. Detect is used by the worker for unknown /
	// spiking pattern classification; Analyze is used by the on-demand
	// analyzer.
	//
	// There is no `framework` knob: Eino is the only LLM path.
	Detect  AgentAITaskConfig    `mapstructure:"detect"`
	Analyze AgentAIAnalyzeConfig `mapstructure:"analyze"`
	Chat    AgentAITaskConfig    `mapstructure:"chat"`
}

// AgentAIAnalyzeConfig is the analyze-agent override block. The model
// knob lets analyze deep dives point at a stronger model than the
// shared ai.model. All other LLM settings (temperature, max_tokens,
// rate limit, cache) are inherited from the top-level ai block, and the
// tool-loop knobs (tool_timeout, parallel_tools) live on the shared
// tools block (tools.yaml). The analyze agent is constructed whenever
// AI.Enable is true — there is no separate opt-in gate.
//
// The Model knob is read directly from cfg.AI.Analyze (NOT via Resolve,
// which zeroes the Analyze overlay), so it must be deep-cloned in
// clone_config.go.
type AgentAIAnalyzeConfig struct {
	// Model overrides the shared ai.model for analyze deep dives.
	// Empty inherits ai.model.
	Model string `mapstructure:"model"`
}

// AgentAITaskConfig is the per-task override block. Zero values mean
// "inherit the top-level AgentAIConfig field".
type AgentAITaskConfig struct {
	Model           string  `mapstructure:"model"`
	Temperature     float64 `mapstructure:"temperature"`
	MaxTokens       int     `mapstructure:"max_tokens"`
	MaxCallsPerHour int     `mapstructure:"max_calls_per_hour"`
	CacheTTL        string  `mapstructure:"cache_ttl"`
}

// Resolve returns a fully-defaulted AgentAIConfig for the given task by
// overlaying the task's sub-config onto the top-level defaults. Empty
// sub-config fields preserve the top-level value (and Temperature == 0
// is treated as "inherit" — operators wanting deterministic detect
// must set it on the top-level block).
func (c AgentAIConfig) Resolve(task AgentAITaskConfig) AgentAIConfig {
	out := c
	// Per-task block must NOT leak into Resolve's output — callers
	// receive a flat AgentAIConfig.
	out.Detect = AgentAITaskConfig{}
	out.Analyze = AgentAIAnalyzeConfig{}
	out.Chat = AgentAITaskConfig{}

	if task.Model != "" {
		out.Model = task.Model
	}
	if task.Temperature != 0 {
		out.Temperature = task.Temperature
	}
	if task.MaxTokens != 0 {
		out.MaxTokens = task.MaxTokens
	}
	if task.MaxCallsPerHour != 0 {
		out.MaxCallsPerHour = task.MaxCallsPerHour
	}
	if task.CacheTTL != "" {
		out.CacheTTL = task.CacheTTL
	}
	return out
}
