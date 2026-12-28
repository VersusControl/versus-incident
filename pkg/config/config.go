package config

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/weborigin"
	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// defaultConfigYAML is the best-practice configuration baseline embedded into
// the binary. It is loaded first; the user's config file is then deep-merged
// on top so any key the user omits keeps its default value instead of falling
// back to an empty zero value.
//
//go:embed default_config.yaml
var defaultConfigYAML []byte

type Config struct {
	Name       string
	Host       string
	Port       int
	PublicHost string `mapstructure:"public_host"`

	// GatewaySecret is the shared secret required by every admin endpoint
	// (`/api/admin/*` and `/api/agent/*`). Clients send the same value in
	// the `X-Gateway-Secret` header. When empty, every admin request is
	// rejected as unauthorized and the agent refuses to start; with
	// GATEWAY_SECRET_REQUIRED set, the process refuses to start instead.
	GatewaySecret string `mapstructure:"gateway_secret"`

	Alert  AlertConfig
	Queue  QueueConfig
	OnCall OnCallConfig
	Proxy  ProxyConfig

	Redis RedisConfig `mapstructure:"redis"`

	Storage    StorageConfig           `mapstructure:"storage"`
	Kubernetes KubernetesHistoryConfig `mapstructure:"kubernetes"`

	Agent AgentConfig `mapstructure:"agent"`
	// Connectors is decoded from the raw YAML by decodeConnectors, with its
	// own strict rules, never by the generic unmarshal.
	Connectors ConnectorsConfig `mapstructure:"-"`
}

type KubernetesHistoryConfig struct {
	Evidence KubernetesEvidenceConfig `mapstructure:"evidence"`
}
type KubernetesEvidenceConfig struct {
	ObservationHeartbeat string `mapstructure:"observation_heartbeat"`
	Retention            string `mapstructure:"retention"`
	// SaveChunk is the most history records one save writes at a time.
	// Values outside 1..1024 fall back to 500.
	SaveChunk int `mapstructure:"save_chunk"`
}

// StorageConfig is the durable-storage block. It is the single source of
// truth for where the agent persists its catalog/shadow log AND where
// the incident service writes incident history. Type-specific sub-blocks
// are only consulted when `type` matches.
type StorageConfig struct {
	Type     string                `mapstructure:"type"` // file | redis | database | postgres (default: file)
	File     StorageFileConfig     `mapstructure:"file"`
	Redis    StorageRedisConfig    `mapstructure:"redis"`
	Database StorageDatabaseConfig `mapstructure:"database"`
	Postgres StoragePostgresConfig `mapstructure:"postgres"`
}

// StoragePostgresConfig is the Postgres backend options.
// Activated when storage.type == "postgres". A single Postgres backend
// stores incidents, analyses, and blobs — no separate object store needed.
type StoragePostgresConfig struct {
	DSN                    string `mapstructure:"dsn"` // env: POSTGRES_DSN
	MaxOpenConns           int    `mapstructure:"max_open_conns"`
	HistoryReadConcurrency int    `mapstructure:"history_read_concurrency"`
}

// StorageFileConfig is the file backend's options. Only consulted when
// storage.type == "file".
type StorageFileConfig struct {
	MaxIncidents int `mapstructure:"max_incidents"` // rolling cap; default 1000
	// MaxHistoryBytes is the memory the kept incidents may use together. The
	// oldest are dropped on save. Zero or less means the storage default.
	MaxHistoryBytes int64 `mapstructure:"max_history_bytes"`
}

// StorageRedisConfig is the redis backend's options. Stub today.
type StorageRedisConfig struct {
	Host               string `mapstructure:"host"`
	Port               int    `mapstructure:"port"`
	Password           string `mapstructure:"password"`
	DB                 int    `mapstructure:"db"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
	KeyPrefix          string `mapstructure:"key_prefix"`
	MaxIncidents       int    `mapstructure:"max_incidents"`
}

// StorageDatabaseConfig is the database backend's options. Stub today.
type StorageDatabaseConfig struct {
	Driver string `mapstructure:"driver"` // postgres | mysql | sqlite
	DSN    string `mapstructure:"dsn"`
}

type ProxyConfig struct {
	URL      string `mapstructure:"url"`      // HTTP/HTTPS/SOCKS5 proxy URL
	Username string `mapstructure:"username"` // Optional proxy username
	Password string `mapstructure:"password"` // Optional proxy password
}

type AlertConfig struct {
	DebugBody bool `mapstructure:"debug_body"`
	// SendTimeout is the longest one send to a channel, on-call provider or
	// the on-call Redis may take. Read it through SendLimit.
	SendTimeout time.Duration `mapstructure:"send_timeout"`
	// MaxRequestBytes is the largest alert request, after unpacking gzip.
	MaxRequestBytes int `mapstructure:"max_request_bytes"`
	// MaxAlertsPerRequest is the most alerts one request may hold as an array.
	MaxAlertsPerRequest int `mapstructure:"max_alerts_per_request"`
	// MaxWaitingAlerts is how many stored alerts may wait to be sent, and
	// MaxWaitingAlertsPerSource how many of one sender. More are refused with a
	// 503 answer. Read them through WaitingAlertLimits.
	MaxWaitingAlerts          int `mapstructure:"max_waiting_alerts"`
	MaxWaitingAlertsPerSource int `mapstructure:"max_waiting_alerts_per_source"`
	// Tokens are the values senders may use to post alerts. Empty means no
	// token is needed. Two at once let a token be changed without losing
	// alerts.
	Tokens   []string `mapstructure:"tokens"`
	Slack    SlackConfig
	Telegram TelegramConfig
	Viber    ViberConfig
	Email    EmailConfig
	MSTeams  MSTeamsConfig
	Lark     LarkConfig
}

const (
	// DefaultSendTimeout is alert.send_timeout when it is not set.
	DefaultSendTimeout = 10 * time.Second
	minSendTimeout     = time.Second
	// MaxSendTimeout is the largest alert.send_timeout. A large alert can take
	// longer than its timeout, because it is rendered in turns before it is
	// sent; see core.LongestSend.
	MaxSendTimeout = 14 * time.Second
	// MaxOnCallWaitMinutes is the longest acknowledgement wait one alert may
	// ask for: one day.
	MaxOnCallWaitMinutes = 1440
)

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// OneLine replaces line breaks with spaces, for values that become an email
// header: a line break would start another header.
func OneLine(s string) string { return lineBreaks.Replace(s) }

// SendLimit is the effective send timeout. A config built in code without one
// gets the default, so no send is ever unlimited.
func (c AlertConfig) SendLimit() time.Duration {
	if c.SendTimeout <= 0 {
		return DefaultSendTimeout
	}
	return c.SendTimeout
}

type SlackConfig struct {
	KubernetesIssueTemplatePath string `mapstructure:"kubernetes_issue_template_path"`
	Enable                      bool
	Token                       string
	ChannelID                   string `mapstructure:"channel_id"`
	// OtherChannelIDs are the channels a request may pick besides ChannelID. Empty
	// allows any.
	OtherChannelIDs   []string               `mapstructure:"other_channel_ids"`
	TemplatePath      string                 `mapstructure:"template_path"`
	MessageProperties SlackMessageProperties `mapstructure:"message_properties"`
}

type SlackMessageProperties struct {
	DisableButton bool   `mapstructure:"disable_button"`
	ButtonText    string `mapstructure:"button_text"`
	ButtonStyle   string `mapstructure:"button_style"`
}

type TelegramConfig struct {
	KubernetesIssueTemplatePath string `mapstructure:"kubernetes_issue_template_path"`
	Enable                      bool
	BotToken                    string `mapstructure:"bot_token"`
	ChatID                      string `mapstructure:"chat_id"`
	// OtherChatIDs are the chats a request may pick besides ChatID. Empty
	// allows any.
	OtherChatIDs []string `mapstructure:"other_chat_ids"`
	TemplatePath string   `mapstructure:"template_path"`
	UseProxy     bool     `mapstructure:"use_proxy"`
}

type ViberConfig struct {
	KubernetesIssueTemplatePath string `mapstructure:"kubernetes_issue_template_path"`
	Enable                      bool
	APIType                     string `mapstructure:"api_type"` // "bot" or "channel" - defaults to "channel"
	// Bot API configuration
	BotToken string `mapstructure:"bot_token"`
	UserID   string `mapstructure:"user_id"`
	// OtherUserIDs are the users a request may pick besides UserID. Empty
	// allows any.
	OtherUserIDs []string `mapstructure:"other_user_ids"`
	TemplatePath string   `mapstructure:"template_path"`
	// Channel configuration for Channels Post API
	ChannelID string `mapstructure:"channel_id"`
	// OtherChannelIDs are the channels a request may pick besides ChannelID. Empty
	// allows any.
	OtherChannelIDs []string `mapstructure:"other_channel_ids"`
	UseProxy        bool     `mapstructure:"use_proxy"`
}

// SendsToUser reports whether alerts go to UserID and not to ChannelID. The
// Viber provider takes any API type but "channel" as the bot.
func (c ViberConfig) SendsToUser() bool {
	return c.APIType != "" && c.APIType != "channel"
}

type EmailConfig struct {
	KubernetesIssueTemplatePath string `mapstructure:"kubernetes_issue_template_path"`
	Enable                      bool
	SMTPHost                    string `mapstructure:"smtp_host"`
	SMTPPort                    string `mapstructure:"smtp_port"`
	Username                    string
	Password                    string
	To                          string
	// OtherRecipients are the addresses a request may pick besides To. Empty
	// allows any.
	OtherRecipients []string `mapstructure:"other_recipients"`
	Subject         string
	TemplatePath    string `mapstructure:"template_path"`
}

type MSTeamsConfig struct {
	KubernetesIssueTemplatePath string `mapstructure:"kubernetes_issue_template_path"`
	Enable                      bool
	TemplatePath                string            `mapstructure:"template_path"`
	OtherPowerURLs              map[string]string `mapstructure:"other_power_urls"` // Optional alternative Power Automate URLs
	// Power Automate Workflow URL for Teams integration
	PowerAutomateURL string `mapstructure:"power_automate_url"`
}

type LarkConfig struct {
	KubernetesIssueTemplatePath string `mapstructure:"kubernetes_issue_template_path"`
	Enable                      bool
	WebhookURL                  string            `mapstructure:"webhook_url"`
	TemplatePath                string            `mapstructure:"template_path"`
	OtherWebhookURLs            map[string]string `mapstructure:"other_webhook_urls"`
	UseProxy                    bool              `mapstructure:"use_proxy"`
}

type QueueConfig struct {
	Enable    bool         `mapstructure:"enable"`
	DebugBody bool         `mapstructure:"debug_body"`
	SNS       SNSConfig    `mapstructure:"sns"`
	SQS       SQSConfig    `mapstructure:"sqs"`
	PubSub    PubSubConfig `mapstructure:"pubsub"`
	AzBus     AzBusConfig  `mapstructure:"azbus"`
}

type SNSConfig struct {
	Enable       bool   `mapstructure:"enable"`
	TopicARN     string `mapstructure:"topic_arn"`
	Endpoint     string `mapstructure:"https_endpoint_subscription"`
	EndpointPath string `mapstructure:"https_endpoint_subscription_path"`
}

type SQSConfig struct {
	Enable   bool   `mapstructure:"enable"`
	QueueURL string `mapstructure:"queue_url"`
}

type PubSubConfig struct {
	Enable bool `mapstructure:"enable"`
}

type AzBusConfig struct {
	Enable bool `mapstructure:"enable"`
}

type OnCallConfig struct {
	Enable             bool
	InitializedOnly    bool                     `mapstructure:"initialized_only"` // Initialize infrastructure but don't enable by default
	WaitMinutes        int                      `mapstructure:"wait_minutes"`
	Provider           string                   `mapstructure:"provider"` // "aws_incident_manager", "pagerduty", "servicenow" or "incident_io"
	AwsIncidentManager AwsIncidentManagerConfig `mapstructure:"aws_incident_manager"`
	PagerDuty          PagerDutyConfig          `mapstructure:"pagerduty"`
	ServiceNow         ServiceNowConfig         `mapstructure:"servicenow"`
	Incidentio         IncidentioConfig         `mapstructure:"incident_io"`
}

type AwsIncidentManagerConfig struct {
	ResponsePlanArn       string            `mapstructure:"response_plan_arn"`
	OtherResponsePlanArns map[string]string `mapstructure:"other_response_plan_arns"`
}

type PagerDutyConfig struct {
	RoutingKey       string            `mapstructure:"routing_key"`
	OtherRoutingKeys map[string]string `mapstructure:"other_routing_keys"`
}

type ServiceNowConfig struct {
	InstanceURL       string            `mapstructure:"instance_url"`
	Username          string            `mapstructure:"username"`
	Password          string            `mapstructure:"password"`
	Table             string            `mapstructure:"table"` // ServiceNow table to create records in; defaults to "incident"
	OtherInstanceURLs map[string]string `mapstructure:"other_instance_urls"`
}

type IncidentioConfig struct {
	APIKey                    string            `mapstructure:"api_key"`
	AlertSourceConfigID       string            `mapstructure:"alert_source_config_id"`
	OtherAlertSourceConfigIDs map[string]string `mapstructure:"other_alert_source_config_ids"`
}

type RedisConfig struct {
	Host               string `mapstructure:"host"`
	Port               int    `mapstructure:"port"`
	Password           string `mapstructure:"password"`
	DB                 int    `mapstructure:"db"`
	TLS                *bool  `mapstructure:"tls"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
	Cluster            *bool  `mapstructure:"cluster"`
}

// ClusterEnabled reports whether the Redis client should be built in
// cluster mode (redis.NewClusterClient) so it follows MOVED/ASK redirects
// across shards — required for AWS ElastiCache Valkey/Redis in cluster mode.
// Single-node is the default: a nil flag (key omitted) preserves today's
// behaviour. Set redis.cluster: true (or REDIS_CLUSTER=true) to opt in.
func (r RedisConfig) ClusterEnabled() bool {
	return r.Cluster != nil && *r.Cluster
}

// TLSEnabled reports whether the Redis client should dial over TLS. TLS is
// the default: a nil flag (key omitted from config) preserves the historical
// always-TLS behaviour. Set redis.tls: false (or REDIS_TLS=false) to dial a
// plaintext Redis such as a local/dev redis:7-alpine.
func (r RedisConfig) TLSEnabled() bool {
	return r.TLS == nil || *r.TLS
}

// redisTLSFromEnv resolves a non-empty REDIS_TLS value to a TLS flag,
// fail-closed: only an explicit off-value (false/0/no/off, any case) disables
// TLS; every other value (1, yes, on, a typo, ...) keeps the secure default
// (TLS on) so an operator never silently downgrades Redis to plaintext.
func redisTLSFromEnv(v string) *bool {
	off := map[string]bool{"false": true, "0": true, "no": true, "off": true}
	enabled := !off[strings.ToLower(strings.TrimSpace(v))]
	return &enabled
}

// redisClusterFromEnv resolves a non-empty REDIS_CLUSTER value to a cluster
// flag, fail-safe OFF: only an explicit on-value (true/1/yes/on, any case)
// enables cluster mode; every other value (a typo, empty, off, ...) keeps the
// single-node default so an operator never accidentally switches topology.
func redisClusterFromEnv(v string) *bool {
	on := map[string]bool{"true": true, "1": true, "yes": true, "on": true}
	enabled := on[strings.ToLower(strings.TrimSpace(v))]
	return &enabled
}

// defaultEvidenceSaveChunk is the history save part size used when none is
// configured or the configured value is outside 1..1024.
const defaultEvidenceSaveChunk = 500

func evidenceSaveChunk(value int) int {
	if value < 1 || value > 1024 {
		return defaultEvidenceSaveChunk
	}
	return value
}

var (
	cfg     *Config
	cfgOnce sync.Once
)

func LoadConfig(path string) error {
	var err error

	cfgOnce.Do(func() {
		cfg, err = loadConfigFromPath(path)
	})

	return err
}

// loadConfigFromPath performs the full config load+merge+unmarshal pipeline for
// a single config file and returns the resulting *Config. It is the unguarded
// core that LoadConfig wraps in a sync.Once; factoring it out lets tests
// exercise the exact same pipeline multiple times in-process without consuming
// the package's one-shot global load.
func loadConfigFromPath(path string) (*Config, error) {
	v := viper.New()
	v.SetConfigType("yaml")

	// Replace ${VAR} with environment variables
	v.SetTypeByDefaultValue(true)

	// 1. Load the embedded best-practice defaults as the baseline.
	if err := v.ReadConfig(bytes.NewReader(defaultConfigYAML)); err != nil {
		return nil, fmt.Errorf("failed to read embedded default config: %w", err)
	}

	// 2. Deep-merge the user's config file on top. Keys the user sets win;
	//    keys the user omits keep the default value from step 1. This is
	//    what prevents a partial user config from blanking out everything
	//    it does not explicitly mention.
	userRaw, rerr := os.ReadFile(path)
	if rerr != nil {
		return nil, fmt.Errorf("failed to read config: %w", rerr)
	}
	if err := rejectToolConnectors(userRaw); err != nil {
		return nil, err
	}
	if err := v.MergeConfig(bytes.NewReader(userRaw)); err != nil {
		return nil, fmt.Errorf("failed to merge config: %w", err)
	}

	writtenTokens := v.Get(tokenSetting)
	for _, k := range v.AllKeys() {
		if value, ok := v.Get(k).(string); ok {
			v.Set(k, os.ExpandEnv(value))
		}
	}

	if err := readLists(v, writtenTokens); err != nil {
		return nil, err
	}

	// The history save part size is resolved before environment binding: a
	// non-empty KUBERNETES_EVIDENCE_SAVE_CHUNK overrides the file, an empty
	// one leaves the file value, and an unreadable or out-of-range value
	// falls back to the default instead of failing the load.
	saveChunk := v.GetInt("kubernetes.evidence.save_chunk")
	if val := os.Getenv("KUBERNETES_EVIDENCE_SAVE_CHUNK"); val != "" {
		saveChunk, _ = strconv.Atoi(strings.TrimSpace(val))
	}
	v.Set("kubernetes.evidence.save_chunk", evidenceSaveChunk(saveChunk))

	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AllowEmptyEnv(true)
	v.SetTypeByDefaultValue(true)

	loaded := &Config{}
	connectors, err := inlineConnectors(userRaw)
	if err != nil {
		return nil, err
	}
	if err := v.Unmarshal(loaded); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}
	loaded.Connectors = connectors

	if timeout := loaded.Alert.SendTimeout; timeout < minSendTimeout || timeout > MaxSendTimeout {
		return nil, fmt.Errorf("alert.send_timeout must be between %s and %s, for example 10s", minSendTimeout, MaxSendTimeout)
	}
	if err := loaded.Alert.checkIntakeLimits(); err != nil {
		return nil, err
	}
	if tokens := os.Getenv("ALERT_TOKENS"); tokens != "" {
		if loaded.Alert.Tokens = splitList(tokens); len(loaded.Alert.Tokens) == 0 {
			return nil, errBlankTokens
		}
	}
	if err := checkAlertTokens(loaded.Alert.Tokens); err != nil {
		return nil, err
	}

	// Normalize the auto-promotion threshold at the single load chokepoint so
	// every downstream consumer (worker brain, controller readiness, the
	// /api/agent/config admin read) sees a positive gate. A present-but-empty
	// key, a ${VAR} that expands to empty, or an explicit 0/negative all arrive
	// here as <= 0; they are folded up to the default rather than becoming a
	// silent "promotion disabled" state that leaves patterns learning forever.
	if loaded.Agent.Catalog.AutoPromoteAfter <= 0 {
		loaded.Agent.Catalog.AutoPromoteAfter = DefaultAutoPromoteAfter
	}

	setEnableFromEnv := func(envVar string, config *bool) {
		if value := os.Getenv(envVar); value != "" {
			*config = strings.ToLower(value) == "true"
		}
	}

	setEnableFromEnv("DEBUG_BODY", &loaded.Alert.DebugBody)
	setEnableFromEnv("DEBUG_BODY", &loaded.Queue.DebugBody)

	setEnableFromEnv("SLACK_ENABLE", &loaded.Alert.Slack.Enable)
	setEnableFromEnv("TELEGRAM_ENABLE", &loaded.Alert.Telegram.Enable)
	setEnableFromEnv("TELEGRAM_USE_PROXY", &loaded.Alert.Telegram.UseProxy)
	setEnableFromEnv("VIBER_ENABLE", &loaded.Alert.Viber.Enable)
	setEnableFromEnv("VIBER_USE_PROXY", &loaded.Alert.Viber.UseProxy)
	setEnableFromEnv("EMAIL_ENABLE", &loaded.Alert.Email.Enable)
	setEnableFromEnv("MSTEAMS_ENABLE", &loaded.Alert.MSTeams.Enable)
	setEnableFromEnv("LARK_ENABLE", &loaded.Alert.Lark.Enable)
	setEnableFromEnv("LARK_USE_PROXY", &loaded.Alert.Lark.UseProxy)
	setEnableFromEnv("SNS_ENABLE", &loaded.Queue.SNS.Enable)

	setEnableFromEnv("ONCALL_ENABLE", &loaded.OnCall.Enable)

	// Set provider from environment variable if provided
	if provider := os.Getenv("ONCALL_PROVIDER"); provider != "" {
		loaded.OnCall.Provider = provider
	}

	// Redis env override: REDIS_TLS toggles the TLS escape hatch.
	// Fail-closed: only an explicit off-value (false/0/no/off, any case)
	// disables TLS; unset or any other value keeps the secure default
	// (TLS on), so a typo or an enable-intent value like "1"/"yes" never
	// silently downgrades the connection to plaintext.
	if val := os.Getenv("REDIS_TLS"); val != "" {
		loaded.Redis.TLS = redisTLSFromEnv(val)
	}

	// Redis env override: REDIS_CLUSTER toggles cluster-mode client
	// construction. Fail-safe OFF: only an explicit on-value (true/1/yes/on,
	// any case) enables cluster mode; unset or any other value keeps the
	// single-node default so topology is never switched by accident.
	if val := os.Getenv("REDIS_CLUSTER"); val != "" {
		loaded.Redis.Cluster = redisClusterFromEnv(val)
	}

	// Storage env overrides
	if t := os.Getenv("STORAGE_TYPE"); t != "" {
		loaded.Storage.Type = t
	}
	if val := os.Getenv("POSTGRES_DSN"); val != "" {
		loaded.Storage.Postgres.DSN = val
	}
	if val := os.Getenv("KUBERNETES_EVIDENCE_OBSERVATION_HEARTBEAT"); val != "" {
		loaded.Kubernetes.Evidence.ObservationHeartbeat = val
	}

	// Agent mode env overrides
	setEnableFromEnv("AGENT_ENABLE", &loaded.Agent.Enable)
	if mode := os.Getenv("AGENT_MODE"); mode != "" {
		loaded.Agent.Mode = mode
	}
	if secret := os.Getenv("GATEWAY_SECRET"); secret != "" {
		loaded.GatewaySecret = secret
	}
	if err := requireGatewaySecret(loaded.GatewaySecret); err != nil {
		return nil, err
	}
	if grace := os.Getenv("AGENT_NEW_SERVICE_GRACE"); grace != "" {
		loaded.Agent.NewServiceGrace = grace
	}
	if sp := os.Getenv("AGENT_SERVICE_PATTERNS"); sp != "" {
		// comma-separated list; empty entries are ignored
		var list []string
		for _, p := range strings.Split(sp, ",") {
			if s := strings.TrimSpace(p); s != "" {
				list = append(list, s)
			}
		}
		loaded.Agent.ServicePatterns = list
	}
	setEnableFromEnv("AGENT_AI_ENABLE", &loaded.Agent.AI.Enable)
	if p := os.Getenv("AGENT_AI_PROVIDER"); p != "" {
		loaded.Agent.AI.Provider = p
	}
	if baseURL, ok := os.LookupEnv("AGENT_AI_BASE_URL"); ok {
		loaded.Agent.AI.BaseURL = baseURL
	}
	if k := os.Getenv("AGENT_AI_API_KEY"); k != "" {
		loaded.Agent.AI.APIKey = k
	}
	if m := os.Getenv("AGENT_AI_MODEL"); m != "" {
		loaded.Agent.AI.Model = m
	}

	// Always load the sibling `agent_sources.yaml` file (same directory
	// as the main config). The file is optional — a missing file means
	// the agent simply has no sources. When present it REPLACES any
	// inline `agent.sources` from the main config.
	sourcesPath := filepath.Join(filepath.Dir(path), "agent_sources.yaml")
	if _, statErr := os.Stat(sourcesPath); statErr == nil {
		sources, lerr := loadAgentSourcesFile(sourcesPath)
		if lerr != nil {
			return nil, fmt.Errorf("failed to load agent sources file %s: %w", sourcesPath, lerr)
		}
		loaded.Agent.Sources = sources
	}

	// Always load the sibling `tools.yaml` file (same directory as the
	// main config). The file is optional — a missing file means tools
	// needing external data config (e.g. `recent_changes`,
	// `describe_dependencies`) degrade to a clean "nothing found".
	// When present it REPLACES any inline `agent.tools`. The file's
	// top-level key is `tools`.
	toolsPath := filepath.Join(filepath.Dir(path), "tools.yaml")
	if _, statErr := os.Stat(toolsPath); statErr == nil {
		tools, lerr := loadToolsFile(toolsPath)
		if lerr != nil {
			return nil, fmt.Errorf("failed to load tools file %s: %w", toolsPath, lerr)
		}
		loaded.Agent.Tools = tools
	}

	if loaded.Connectors, err = siblingConnectors(path, loaded.Connectors); err != nil {
		return nil, err
	}
	setEnableFromEnv("VERSUS_CONNECTORS_AWS_ENABLE", &loaded.Connectors.AWS.Enable)
	// The FinOps switch: Cost Explorer reads are opt-in.
	setEnableFromEnv("VERSUS_CONNECTORS_AWS_OPTIONAL_DATA_COST_EXPLORER", &loaded.Connectors.AWS.OptionalData.CostExplorer)
	// Generating the IAM credential report is opt-in too.
	setEnableFromEnv("VERSUS_CONNECTORS_AWS_OPTIONAL_DATA_CREDENTIAL_REPORT", &loaded.Connectors.AWS.OptionalData.CredentialReport)
	if err := applyAWSCollectEnvironment(&loaded.Connectors.AWS); err != nil {
		return nil, err
	}
	if err := applyAWSFinOpsEnvironment(&loaded.Connectors.AWS.FinOps); err != nil {
		return nil, err
	}
	if err := applyAWSIssuesEnvironment(&loaded.Connectors.AWS); err != nil {
		return nil, err
	}

	if strings.TrimSpace(loaded.PublicHost) != "" {
		normalized, err := weborigin.Normalize(loaded.PublicHost)
		if err != nil {
			return nil, fmt.Errorf("public_host: %w", err)
		}
		loaded.PublicHost = normalized
	}

	return loaded, nil
}

// LoadConnectors reads the connectors configuration the way LoadConfig does
// for the same file: the inline `connectors:` of the config file at path,
// replaced by a sibling connectors.yaml when that file holds settings. It
// reads only the connectors and never touches the loaded global config, so a
// caller may run it again whenever the files may have changed.
func LoadConnectors(path string) (ConnectorsConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ConnectorsConfig{}, fmt.Errorf("failed to read config: %w", err)
	}
	if err := rejectToolConnectors(raw); err != nil {
		return ConnectorsConfig{}, err
	}
	connectors, err := inlineConnectors(raw)
	if err != nil {
		return ConnectorsConfig{}, err
	}
	return siblingConnectors(path, connectors)
}

// inlineConnectors decodes the `connectors:` section of a main config file.
func inlineConnectors(raw []byte) (ConnectorsConfig, error) {
	settings, err := rawConfigSettings(raw)
	if err != nil {
		return ConnectorsConfig{}, err
	}
	connectorValue, present := configValue(settings, "connectors")
	if present && connectorValue == nil {
		return ConnectorsConfig{}, fmt.Errorf("invalid connectors configuration")
	}
	return decodeConnectors(connectorValue)
}

// siblingConnectors returns the connectors from the connectors.yaml next to
// the config at path, or inline when there is none. A sibling file replaces
// the inline connectors only when it holds settings; an empty or
// comment-only file is ignored, so a placeholder file never switches off
// connectors configured inline.
func siblingConnectors(path string, inline ConnectorsConfig) (ConnectorsConfig, error) {
	connectorsPath := filepath.Join(filepath.Dir(path), "connectors.yaml")
	if _, statErr := os.Stat(connectorsPath); statErr == nil {
		connectors, present, err := loadSiblingConnectorsFile(connectorsPath)
		if err != nil {
			return ConnectorsConfig{}, err
		}
		if present {
			return connectors, nil
		}
	} else if !os.IsNotExist(statErr) {
		return ConnectorsConfig{}, fmt.Errorf("cannot access connectors file")
	}
	return inline, nil
}

// loadAgentSourcesFile reads an external YAML file containing a top-level
// `sources:` list and returns the parsed sources. ${VAR} references are
// expanded against the process environment, mirroring the main config loader.
func loadAgentSourcesFile(path string) ([]AgentSourceConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}

	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}

	var wrapper struct {
		Sources []AgentSourceConfig `mapstructure:"sources"`
	}
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:           &wrapper,
		TagName:          "mapstructure",
		ErrorUnused:      true,
		WeaklyTypedInput: true,
		DecodeHook:       mapstructure.StringToSliceHookFunc(","),
	})
	if err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	if err := decoder.Decode(expandEnvironmentScalars(v.AllSettings())); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	return wrapper.Sources, nil
}

// loadToolsFile reads an external YAML file containing a top-level
// `tools:` map of per-tool configuration and returns the parsed config.
// ${VAR} references are expanded against the process environment,
// mirroring the main config loader.
func loadToolsFile(path string) (ToolsConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ToolsConfig{}, fmt.Errorf("read: %w", err)
	}
	if err := rejectToolConnectors(raw); err != nil {
		return ToolsConfig{}, err
	}

	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(raw)); err != nil {
		return ToolsConfig{}, fmt.Errorf("read: %w", err)
	}

	var wrapper struct {
		Tools ToolsConfig `mapstructure:"tools"`
	}
	metadata := &mapstructure.Metadata{}
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:           &wrapper,
		TagName:          "mapstructure",
		Metadata:         metadata,
		WeaklyTypedInput: true,
		DecodeHook:       mapstructure.StringToSliceHookFunc(","),
	})
	if err != nil {
		return ToolsConfig{}, fmt.Errorf("unmarshal: %w", err)
	}
	if err := decoder.Decode(expandEnvironmentScalars(v.AllSettings())); err != nil {
		return ToolsConfig{}, fmt.Errorf("unmarshal: %w", err)
	}
	for _, unused := range metadata.Unused {
		if !strings.HasPrefix(unused, "tools.") || strings.Contains(strings.TrimPrefix(unused, "tools."), ".") {
			return ToolsConfig{}, fmt.Errorf("unmarshal: unused field %s", unused)
		}
	}
	return wrapper.Tools, nil
}

func expandEnvironmentScalars(value any) any {
	switch typed := value.(type) {
	case string:
		return os.ExpandEnv(typed)
	case map[string]any:
		for key, child := range typed {
			typed[key] = expandEnvironmentScalars(child)
		}
	case []any:
		for index, child := range typed {
			typed[index] = expandEnvironmentScalars(child)
		}
	}
	return value
}

func GetConfig() *Config {
	if cfg == nil {
		panic("config not initialized - call Load first")
	}
	return cfg
}

// GetConfigOrNil returns the global config, or nil when it has not been loaded
// yet. Unlike GetConfig it NEVER panics, so callers that only read optional
// config can run on paths that may execute before Load (or in tests that don't
// load config) and degrade safely by treating a nil return as "unconfigured".
// Handlers must never mutate the returned pointer (golden rule #4).
func GetConfigOrNil() *Config {
	return cfg
}

func GetConfigWitParamsOverwrite(paramsOverwrite *map[string]string) *Config {
	// Clone the global cfg
	clonedCfg := cloneConfig(cfg)
	applyParamsOverwrite(clonedCfg, paramsOverwrite)
	return clonedCfg
}

// GetConfigForAlert resolves the effective config for a single incident
// emission, applying the runtime-override → YAML → default precedence on a
// per-request CLONE (golden rule #4: global config is NEVER mutated).
//
// Precedence, highest wins, all on the clone:
//  1. clone the global cfg                       (cloneConfig — never touch the global pointer)
//  2. runtime channel override (creds + enable)  (applyAlertResolver — the runtime seam)
//  3. per-incident routing params on top         (applyParamsOverwrite — slack_channel_id, …)
//
// Step 2 supplies a channel's CREDENTIALS + ENABLE from the runtime override
// (nil-inert in OSS). Step 3 is the EXISTING per-incident routing overlay
// (slack_channel_id, telegram_chat_id, email_to, msteams_other_power_url, …)
// and still applies ON TOP of the resolved credentials — an operator who
// rotated a token at runtime AND set a per-incident channel id both take
// effect. Routing is a distinct axis from credential config, so layering them
// keeps the two from fighting.
//
// OSS fast path: when no resolver is registered AND there are no params, this
// returns the global cfg with NO clone — community behaviour is byte-for-byte
// unchanged (one nil-check, zero allocation).
//
// ctx carries the effective org for a future multi-tenant build; the single-org
// resolver uses its boot-pinned org (CreateIncident may pass context.Background).
func GetConfigForAlert(ctx context.Context, paramsOverwrite *map[string]string) *Config {
	resolved, _ := ResolveForAlert(ctx, paramsOverwrite)
	return resolved
}

// requireGatewaySecret fails the load when GATEWAY_SECRET_REQUIRED is on and
// no sign-in secret was supplied. Deployments that read the secret from a
// separately created Secret set it, so a missing Secret stops the process with
// one clear line instead of serving a UI nobody can sign in to.
// GATEWAY_SECRET_HINT, when set, is appended to say how to create it.
func requireGatewaySecret(secret string) error {
	required, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("GATEWAY_SECRET_REQUIRED")))
	if err != nil || !required || strings.TrimSpace(secret) != "" {
		return nil
	}
	message := "sign-in secret is missing: GATEWAY_SECRET is empty and GATEWAY_SECRET_REQUIRED is set"
	if hint := strings.TrimSpace(os.Getenv("GATEWAY_SECRET_HINT")); hint != "" {
		message += "; " + hint
	}
	return fmt.Errorf("%s", message)
}
