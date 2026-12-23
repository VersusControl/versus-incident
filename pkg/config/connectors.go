package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"gopkg.in/yaml.v3"
)

type ConnectorsConfig struct {
	Kubernetes KubernetesConnectorConfig `mapstructure:"kubernetes"`
}

type KubernetesConnectorConfig struct {
	Multiple             bool `mapstructure:"multiple"`
	KubernetesToolConfig `mapstructure:",squash"`
	Clusters             []KubernetesClusterConfig `mapstructure:"clusters"`
	// AnomalyDetection is an opaque settings block for an anomaly-detection
	// extension. It applies to every cluster; a cluster's own block refines
	// it. Versus stores and copies it and reads nothing inside it.
	AnomalyDetection map[string]any `mapstructure:"anomaly_detection"`
	// AnomalyDetectionInvalid holds a connector-level block that is not a
	// text-keyed mapping. The load keeps going; AnomalyDetection stays nil
	// and the extension decides what an unreadable block means.
	AnomalyDetectionInvalid *InvalidSettingsBlock `mapstructure:"-"`
}

type KubernetesClusterConfig struct {
	DisplayName          string `mapstructure:"display_name"`
	KubernetesToolConfig `mapstructure:",squash"`
	// AnomalyDetection is this cluster's opaque anomaly-detection block,
	// layered over the connector-level one by the extension that reads it.
	AnomalyDetection map[string]any `mapstructure:"anomaly_detection"`
	// AnomalyDetectionInvalid holds this cluster's block when it is not a
	// text-keyed mapping; AnomalyDetection is then nil.
	AnomalyDetectionInvalid *InvalidSettingsBlock `mapstructure:"-"`
}

// InvalidSettingsBlock is an opaque settings block that is not a mapping
// with text keys at every level: a scalar, a list, an empty value, or a
// mapping with a number or boolean key. Such a block never stops the
// configuration from loading, because only the extension that owns it can
// say what it means; the extension refuses what the block applies to and
// shows Reason.
type InvalidSettingsBlock struct {
	// Value is the block as written in the YAML, after ${VAR} expansion.
	Value any
	// Reason names where the block is unreadable and why, without its
	// content, for example "connectors.kubernetes.anomaly_detection: invalid
	// value".
	Reason string
}

// DefaultKubernetesClusterID is the cluster ID of a single-cluster connector
// configured without cluster_id.
const DefaultKubernetesClusterID = "default"

func (connector KubernetesConnectorConfig) Resolved() []KubernetesClusterConfig {
	if connector.Multiple {
		return append([]KubernetesClusterConfig(nil), connector.Clusters...)
	}
	return []KubernetesClusterConfig{{KubernetesToolConfig: connector.KubernetesToolConfig}}
}

// KubernetesAnomalyDetectionBlocks is the anomaly_detection settings that
// apply to one cluster, as two separate layers.
type KubernetesAnomalyDetectionBlocks struct {
	// ClusterID is the cluster's ID; DefaultKubernetesClusterID for a
	// single-cluster connector without cluster_id.
	ClusterID string
	// Connector is the connector-level block, nil when absent.
	Connector map[string]any
	// Cluster is the cluster's own block, nil when absent. Always nil for a
	// single-cluster connector, whose only block is the connector-level one.
	Cluster map[string]any
	// ConnectorInvalid and ClusterInvalid are set, with the matching map
	// left nil, when that layer's block could not be read as a mapping.
	ConnectorInvalid *InvalidSettingsBlock
	ClusterInvalid   *InvalidSettingsBlock
}

// AnomalyDetectionBlocks returns, for each resolved cluster in order, the
// connector-level and cluster-level anomaly_detection blocks, unmerged. The
// maps are deep copies, so a caller may change them freely.
func (connector KubernetesConnectorConfig) AnomalyDetectionBlocks() []KubernetesAnomalyDetectionBlocks {
	resolved := connector.Resolved()
	out := make([]KubernetesAnomalyDetectionBlocks, len(resolved))
	for index, entry := range resolved {
		id := entry.ClusterID
		if id == "" {
			id = DefaultKubernetesClusterID
		}
		out[index] = KubernetesAnomalyDetectionBlocks{
			ClusterID:        id,
			Connector:        cloneAnyMap(connector.AnomalyDetection),
			Cluster:          cloneAnyMap(entry.AnomalyDetection),
			ConnectorInvalid: cloneInvalidSettingsBlock(connector.AnomalyDetectionInvalid),
			ClusterInvalid:   cloneInvalidSettingsBlock(entry.AnomalyDetectionInvalid),
		}
	}
	return out
}

type KubernetesToolConfig struct {
	Endpoint             string               `mapstructure:"endpoint"`
	TokenFile            string               `mapstructure:"token_file"`
	CAFile               string               `mapstructure:"ca_file"`
	CAData               string               `mapstructure:"ca_data"`
	ServerName           string               `mapstructure:"server_name"`
	Auth                 KubernetesAuthConfig `mapstructure:"auth"`
	ClusterID            string               `mapstructure:"cluster_id"`
	CredentialID         string               `mapstructure:"credential_id"`
	Timeout              string               `mapstructure:"timeout"`
	DiscoveryTTL         string               `mapstructure:"discovery_ttl"`
	ChangeCapture        string               `mapstructure:"change_capture"`
	AllowLoopback        bool                 `mapstructure:"allow_loopback"`
	AllowPrivateNetworks bool                 `mapstructure:"allow_private_networks"`
	EndpointCIDRs        []string             `mapstructure:"endpoint_cidrs"`
	// ExcludeResources names resources, by their plural API name such as
	// "secrets", that Versus never lists. A resource left out on purpose is
	// reported as not collected, never as a permission gap.
	ExcludeResources []string `mapstructure:"exclude_resources"`
	// Namespaces names the namespaces the connector reads when its identity
	// may read only inside some namespaces. They are read from the first sync
	// on, after every restart.
	Namespaces []string                    `mapstructure:"namespaces"`
	Actions    KubernetesActionsToolConfig `mapstructure:"actions"`
}

type KubernetesActionsToolConfig struct {
	Enable      bool                 `mapstructure:"enable"`
	Auth        KubernetesAuthConfig `mapstructure:"auth"`
	MaxReplicas int                  `mapstructure:"max_replicas"`
	Timeout     string               `mapstructure:"timeout"`
}

type KubernetesAuthConfig struct {
	Mode              string                            `mapstructure:"mode"`
	Token             string                            `mapstructure:"token"`
	TokenFile         string                            `mapstructure:"token_file"`
	ClientCertificate KubernetesClientCertificateConfig `mapstructure:"client_certificate"`
	Kubeconfig        KubernetesKubeconfigConfig        `mapstructure:"kubeconfig"`
	EKS               KubernetesEKSConfig               `mapstructure:"eks"`
	AKS               KubernetesAKSConfig               `mapstructure:"aks"`
	GKE               KubernetesGKEConfig               `mapstructure:"gke"`
}

type KubernetesClientCertificateConfig struct {
	CertificateFile string `mapstructure:"certificate_file"`
	KeyFile         string `mapstructure:"key_file"`
	CertificateData string `mapstructure:"certificate_data"`
	KeyData         string `mapstructure:"key_data"`
}

type KubernetesKubeconfigConfig struct {
	Path    string `mapstructure:"path"`
	Context string `mapstructure:"context"`
}

type KubernetesEKSConfig struct {
	ClusterName string `mapstructure:"cluster_name"`
	Region      string `mapstructure:"region"`
	RoleARN     string `mapstructure:"role_arn"`
	Profile     string `mapstructure:"profile"`
}

type KubernetesAKSConfig struct {
	CredentialMode     string `mapstructure:"credential_mode"`
	ServerID           string `mapstructure:"server_id"`
	TenantID           string `mapstructure:"tenant_id"`
	ClientID           string `mapstructure:"client_id"`
	ClientSecret       string `mapstructure:"client_secret"`
	FederatedTokenFile string `mapstructure:"federated_token_file"`
	Environment        string `mapstructure:"environment"`
}

type KubernetesGKEConfig struct {
	CredentialsFile string `mapstructure:"credentials_file"`
}

func decodeConnectors(value any) (ConnectorsConfig, error) {
	connectors := ConnectorsConfig{Kubernetes: KubernetesConnectorConfig{KubernetesToolConfig: KubernetesToolConfig{ChangeCapture: "continuous"}}}
	if value == nil {
		return connectors, nil
	}
	value = expandEnvironmentScalars(value)
	invalid := takeInvalidAnomalyDetectionBlocks(value)
	if err := validateMultipleShape(value); err != nil {
		return connectors, err
	}
	if err := normalizeConnectorCIDRs(value); err != nil {
		return connectors, err
	}
	if root, ok := value.(map[string]any); ok {
		for key, raw := range root {
			if !strings.EqualFold(key, "kubernetes") {
				continue
			}
			fields, _ := raw.(map[string]any)
			for name, rawEntries := range fields {
				if !strings.EqualFold(name, "clusters") {
					continue
				}
				entries, _ := rawEntries.([]any)
				for index, entry := range entries {
					if err := connectorShapeError(entry, reflect.TypeOf(KubernetesClusterConfig{}), fmt.Sprintf("connectors.kubernetes.clusters[%d]", index)); err != nil {
						return connectors, err
					}
				}
			}
		}
	}
	if err := connectorShapeError(value, reflect.TypeOf(connectors), "connectors"); err != nil {
		return connectors, err
	}
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result: &connectors, TagName: "mapstructure", ErrorUnused: true,
		DecodeHook: mapstructure.DecodeHookFuncType(connectorScalar),
	})
	if err != nil {
		return connectors, errors.New("invalid connectors configuration")
	}
	if err := decoder.Decode(value); err != nil {
		return ConnectorsConfig{}, errors.New("invalid connectors configuration")
	}
	if !connectors.Kubernetes.Multiple && connectors.Kubernetes.ChangeCapture == "" {
		connectors.Kubernetes.ChangeCapture = "continuous"
	}
	connectors.Kubernetes.AnomalyDetectionInvalid = invalid.connector
	for position, block := range invalid.clusters {
		if position < len(connectors.Kubernetes.Clusters) {
			connectors.Kubernetes.Clusters[position].AnomalyDetectionInvalid = block
		}
	}
	for position := range connectors.Kubernetes.Clusters {
		if connectors.Kubernetes.Clusters[position].ChangeCapture == "" {
			connectors.Kubernetes.Clusters[position].ChangeCapture = "continuous"
		}
	}
	if err := validateKubernetesClusters(connectors.Kubernetes); err != nil {
		return ConnectorsConfig{}, err
	}
	return connectors, nil
}

// invalidAnomalyDetectionBlocks are the unreadable anomaly_detection blocks
// taken out of a connectors value: the connector-level one and, by position
// in clusters, each cluster's.
type invalidAnomalyDetectionBlocks struct {
	connector *InvalidSettingsBlock
	clusters  map[int]*InvalidSettingsBlock
}

// takeInvalidAnomalyDetectionBlocks removes every anomaly_detection block
// that is not a text-keyed mapping from value, so the strict decode of the
// rest of the connector never sees it, and returns those blocks with their
// reasons. A readable block stays in place and decodes as before.
func takeInvalidAnomalyDetectionBlocks(value any) invalidAnomalyDetectionBlocks {
	var out invalidAnomalyDetectionBlocks
	root, _ := value.(map[string]any)
	for key, nested := range root {
		if !strings.EqualFold(key, "kubernetes") {
			continue
		}
		fields, _ := nested.(map[string]any)
		out.connector = takeInvalidSettingsBlock(fields, "anomaly_detection", "connectors.kubernetes")
		for name, rawEntries := range fields {
			if !strings.EqualFold(name, "clusters") {
				continue
			}
			entries, _ := rawEntries.([]any)
			for index, entry := range entries {
				entryFields, _ := entry.(map[string]any)
				path := fmt.Sprintf("connectors.kubernetes.clusters[%d]", index)
				if block := takeInvalidSettingsBlock(entryFields, "anomaly_detection", path); block != nil {
					if out.clusters == nil {
						out.clusters = map[int]*InvalidSettingsBlock{}
					}
					out.clusters[index] = block
				}
			}
		}
	}
	return out
}

// takeInvalidSettingsBlock removes the opaque block stored under name in
// fields when it is not a text-keyed mapping, and returns it.
func takeInvalidSettingsBlock(fields map[string]any, name, parent string) *InvalidSettingsBlock {
	for key, block := range fields {
		if !strings.EqualFold(key, name) {
			continue
		}
		path := parent + "." + connectorKeyForError(key)
		var reason error
		if block == nil {
			reason = fmt.Errorf("%s: invalid value", path)
		} else {
			reason = opaqueBlockKeyError(block, path)
		}
		if reason == nil {
			return nil
		}
		delete(fields, key)
		return &InvalidSettingsBlock{Value: block, Reason: reason.Error()}
	}
	return nil
}

func cloneInvalidSettingsBlock(src *InvalidSettingsBlock) *InvalidSettingsBlock {
	if src == nil {
		return nil
	}
	return &InvalidSettingsBlock{Value: cloneAnyValue(src.Value), Reason: src.Reason}
}

func validateMultipleShape(value any) error {
	root, _ := value.(map[string]any)
	for key, nested := range root {
		if !strings.EqualFold(key, "kubernetes") {
			continue
		}
		fields, _ := nested.(map[string]any)
		multiple := false
		for name, raw := range fields {
			if strings.EqualFold(name, "multiple") {
				switch typed := raw.(type) {
				case bool:
					multiple = typed
				case string:
					multiple, _ = strconv.ParseBool(typed)
				}
			}
		}
		for name := range fields {
			if strings.EqualFold(name, "clusters") && !multiple {
				return errors.New("connectors.kubernetes.clusters requires multiple: true")
			}
			if multiple && !strings.EqualFold(name, "multiple") && !strings.EqualFold(name, "clusters") && !strings.EqualFold(name, "anomaly_detection") {
				return errors.New("connectors.kubernetes: configure each cluster under clusters")
			}
		}
	}
	return nil
}

// kubernetesResourceName is the shape of a plural API resource name.
var kubernetesResourceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// kubernetesNamespaceName is a DNS-1123 label, the only shape a namespace has.
var kubernetesNamespaceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// validateNameList checks a bounded list of distinct names of one shape.
func validateNameList(key string, values []string, shape *regexp.Regexp) error {
	if len(values) > 32 {
		return fmt.Errorf("connectors.kubernetes.%s lists more than 32 entries", key)
	}
	seen := map[string]bool{}
	for _, value := range values {
		if !shape.MatchString(value) {
			return fmt.Errorf("connectors.kubernetes.%s: %q is not a valid name", key, value)
		}
		if seen[value] {
			return fmt.Errorf("connectors.kubernetes.%s lists %q twice", key, value)
		}
		seen[value] = true
	}
	return nil
}

func validateKubernetesClusters(connector KubernetesConnectorConfig) error {
	for _, entry := range connector.Resolved() {
		if entry.ChangeCapture != "" && entry.ChangeCapture != "continuous" && entry.ChangeCapture != "demand" {
			return errors.New("connectors.kubernetes.change_capture must be continuous or demand")
		}
		if err := validateNameList("exclude_resources", entry.ExcludeResources, kubernetesResourceName); err != nil {
			return err
		}
		for _, resource := range entry.ExcludeResources {
			if resource == "pods" || resource == "namespaces" {
				return fmt.Errorf("connectors.kubernetes.exclude_resources cannot exclude %q: every Kubernetes view is built from it", resource)
			}
		}
		if err := validateNameList("namespaces", entry.Namespaces, kubernetesNamespaceName); err != nil {
			return err
		}
	}
	if !connector.Multiple {
		return nil
	}
	if len(connector.Clusters) == 0 || len(connector.Clusters) > 16 {
		return errors.New("connectors.kubernetes.clusters must contain 1 to 16 entries")
	}
	ids, endpoints := map[string]bool{}, map[string]bool{}
	inCluster := false
	label := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	for index, entry := range connector.Clusters {
		fail := func() error {
			return fmt.Errorf("connectors.kubernetes.clusters[%d]: invalid or duplicate cluster identity or endpoint", index)
		}
		if !label.MatchString(entry.ClusterID) || ids[entry.ClusterID] {
			return fail()
		}
		ids[entry.ClusterID] = true
		endpoint := strings.TrimRight(strings.TrimSpace(entry.Endpoint), "/")
		if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
			parsed.Scheme = strings.ToLower(parsed.Scheme)
			parsed.Host = strings.ToLower(parsed.Host)
			if parsed.Scheme == "https" {
				parsed.Host = strings.TrimSuffix(parsed.Host, ":443")
			}
			endpoint = parsed.String()
		}
		if endpoint != "" {
			if endpoints[endpoint] {
				return fail()
			}
			endpoints[endpoint] = true
		}
		if entry.Auth.Mode == "in_cluster" {
			if inCluster {
				return fail()
			}
			inCluster = true
		}
		if len(entry.DisplayName) > 128 {
			return fmt.Errorf("connectors.kubernetes.clusters[%d]: display_name exceeds 128 bytes", index)
		}
	}
	return nil
}

func normalizeConnectorCIDRs(value any) error {
	root, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for key, nested := range root {
		if !strings.EqualFold(key, "kubernetes") {
			continue
		}
		fields, ok := nested.(map[string]any)
		if !ok {
			continue
		}
		if err := normalizeKubernetesCIDRs(fields); err != nil {
			return err
		}
	}
	return nil
}

func normalizeKubernetesCIDRs(fields map[string]any) error {
	for name, raw := range fields {
		if strings.EqualFold(name, "clusters") {
			entries, _ := raw.([]any)
			for index, entry := range entries {
				if child, ok := entry.(map[string]any); ok {
					if err := normalizeKubernetesCIDRs(child); err != nil {
						return fmt.Errorf("connectors.kubernetes.clusters[%d]: invalid endpoint CIDRs", index)
					}
				}
			}
		}
		if !strings.EqualFold(name, "endpoint_cidrs") {
			continue
		}
		var items []any
		switch typed := raw.(type) {
		case string:
			if strings.TrimSpace(typed) != "" {
				for _, item := range strings.Split(typed, ",") {
					items = append(items, item)
				}
			}
		case []string:
			for _, item := range typed {
				items = append(items, item)
			}
		case []any:
			items = typed
		default:
			return errors.New("invalid connectors endpoint CIDRs")
		}
		cidrs := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := item.(string)
			if !ok {
				return errors.New("invalid connectors endpoint CIDRs")
			}
			text = strings.TrimSpace(text)
			if _, err := netip.ParsePrefix(text); err != nil {
				return errors.New("invalid connectors endpoint CIDRs")
			}
			cidrs = append(cidrs, text)
		}
		fields[name] = cidrs
	}
	return nil
}

func connectorScalar(source, target reflect.Type, value any) (any, error) {
	if source.Kind() != reflect.String {
		return value, nil
	}
	switch target.Kind() {
	case reflect.Bool:
		return strconv.ParseBool(value.(string))
	case reflect.Int:
		return strconv.Atoi(value.(string))
	default:
		return value, nil
	}
}

// connectorShapeError checks a decoded connector block against its Go type
// and names the first problem by YAML path: an unknown key by its name, a
// wrong type as an invalid value. Values are never included, because a
// connector value may be a credential.
func connectorShapeError(value any, target reflect.Type, path string) error {
	if value == nil {
		return fmt.Errorf("%s: invalid value", path)
	}
	if target == reflect.TypeOf(map[string]any(nil)) {
		return opaqueBlockKeyError(value, path)
	}
	if target.Kind() != reflect.Struct {
		if reflect.TypeOf(value).AssignableTo(target) {
			return nil
		}
		if reflect.TypeOf(value).Kind() == reflect.String && (target.Kind() == reflect.Bool || target.Kind() == reflect.Int) {
			if _, err := connectorScalar(reflect.TypeOf(value), target, value); err == nil {
				return nil
			}
			return fmt.Errorf("%s: invalid value", path)
		}
		if target.Kind() == reflect.Slice {
			return connectorSliceError(value, target, path)
		}
		return fmt.Errorf("%s: invalid value", path)
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: invalid value", path)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fieldType, found := connectorFieldType(target, key)
		if !found {
			return fmt.Errorf("%s: unknown key %q", path, connectorKeyForError(key))
		}
		if err := connectorShapeError(fields[key], fieldType, path+"."+connectorKeyForError(key)); err != nil {
			return err
		}
	}
	return nil
}

// opaqueBlockKeyError checks a free-form settings block: it must be a
// mapping, and every mapping inside it, at any depth, must have text keys, so
// the block decodes the same way wherever it is read. The first offending key
// is named by path; values are never echoed.
func opaqueBlockKeyError(value any, path string) error {
	if _, ok := value.(map[string]any); !ok {
		if _, mixed := value.(map[any]any); !mixed {
			return fmt.Errorf("%s: invalid value", path)
		}
	}
	return opaqueValueKeyError(value, path)
}

func opaqueValueKeyError(value any, path string) error {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if err := opaqueValueKeyError(typed[key], path+"."+connectorKeyForError(key)); err != nil {
				return err
			}
		}
	case map[any]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			if _, text := key.(string); !text {
				keys = append(keys, connectorKeyForError(fmt.Sprint(key)))
			}
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			return fmt.Errorf("%s: key %s must be text; quote it", path, keys[0])
		}
	case []any:
		for index, item := range typed {
			if err := opaqueValueKeyError(item, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
	}
	return nil
}

// connectorKeyForError bounds a key before it is echoed in an error, so a
// value pasted where a key belongs cannot be reproduced in full.
func connectorKeyForError(key string) string {
	if runes := []rune(key); len(runes) > 64 {
		return string(runes[:64]) + "..."
	}
	return key
}

func connectorFieldType(target reflect.Type, key string) (reflect.Type, bool) {
	for index := 0; index < target.NumField(); index++ {
		field := target.Field(index)
		if field.Tag.Get("mapstructure") == "-" {
			continue
		}
		if field.Tag.Get("mapstructure") == ",squash" {
			if nested, found := connectorFieldType(field.Type, key); found {
				return nested, true
			}
		} else if strings.EqualFold(key, field.Tag.Get("mapstructure")) {
			return field.Type, true
		}
	}
	return nil, false
}

func connectorSliceError(value any, target reflect.Type, path string) error {
	items, ok := value.([]any)
	if !ok {
		return fmt.Errorf("%s: invalid value", path)
	}
	for index, item := range items {
		if err := connectorShapeError(item, target.Elem(), fmt.Sprintf("%s[%d]", path, index)); err != nil {
			return err
		}
	}
	return nil
}

func rawConfigSettings(raw []byte) (map[string]any, error) {
	var settings map[string]any
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	err := decoder.Decode(&settings)
	if errors.Is(err, io.EOF) {
		return map[string]any{}, nil
	}
	if err != nil || settings == nil {
		return nil, errors.New("invalid configuration YAML")
	}
	var extra any
	if !errors.Is(decoder.Decode(&extra), io.EOF) {
		return nil, errors.New("invalid configuration YAML")
	}
	return settings, nil
}

func configValue(settings map[string]any, path ...string) (any, bool) {
	for key, value := range settings {
		segments := strings.Split(key, ".")
		if len(segments) <= len(path) && strings.EqualFold(key, strings.Join(path[:len(segments)], ".")) {
			if len(segments) == len(path) {
				return value, true
			}
			if nested, ok := value.(map[string]any); ok {
				if found, present := configValue(nested, path[len(segments):]...); present {
					return found, true
				}
			}
		}
	}
	return nil, false
}

func rejectToolConnectors(raw []byte) error {
	settings, err := rawConfigSettings(raw)
	if err != nil {
		return err
	}
	for _, path := range [][]string{{"tools", "kubernetes"}, {"agent", "tools", "kubernetes"}} {
		if _, present := configValue(settings, path...); present {
			return errors.New("Kubernetes configuration must use connectors.kubernetes")
		}
	}
	return nil
}

// loadSiblingConnectorsFile reads the connectors.yaml next to the main
// config. present is false when the file holds no YAML document at all
// (empty or comments only), so the caller keeps the inline connectors.
func loadSiblingConnectorsFile(path string) (config ConnectorsConfig, present bool, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ConnectorsConfig{}, false, errors.New("cannot read connectors file")
	}
	settings, err := rawConfigSettings(raw)
	if err != nil {
		return ConnectorsConfig{}, false, errors.New("invalid connectors YAML")
	}
	if len(settings) == 0 {
		return ConnectorsConfig{}, false, nil
	}
	config, err = loadConnectorsFile(path)
	return config, err == nil, err
}

func loadConnectorsFile(path string) (ConnectorsConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ConnectorsConfig{}, errors.New("cannot read connectors file")
	}
	settings, err := rawConfigSettings(raw)
	if err != nil {
		return ConnectorsConfig{}, errors.New("invalid connectors YAML")
	}
	for key := range settings {
		if !strings.EqualFold(key, "connectors") {
			return ConnectorsConfig{}, errors.New("invalid connectors file key")
		}
	}
	value, present := configValue(settings, "connectors")
	if !present || value == nil {
		return ConnectorsConfig{}, errors.New("invalid connectors configuration")
	}
	return decodeConnectors(value)
}
