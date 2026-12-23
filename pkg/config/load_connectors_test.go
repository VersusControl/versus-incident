package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// LoadConnectors returns the connectors the full config load produces for
// the same files, fails where it fails with the same error, and never
// touches the loaded global config.
func TestLoadConnectorsMatchesTheFullLoad(t *testing.T) {
	prev := cfg
	t.Cleanup(func() { cfg = prev })
	global := &Config{Name: "global", Connectors: ConnectorsConfig{Kubernetes: KubernetesConnectorConfig{
		KubernetesToolConfig: KubernetesToolConfig{Endpoint: "https://global.example"}}}}
	cfg = global
	globalBefore := cloneConfig(global)

	for _, test := range []struct {
		name, main, sibling string
		writeSibling        bool
		wantEndpoint        string
		wantError           bool
	}{
		{name: "inline single cluster", main: singleClusterWithBlock, wantEndpoint: "https://single.example"},
		{name: "inline several clusters", main: multiClusterWithBlock},
		{name: "unreadable cluster block", main: multiClusterWithBlock[:len(multiClusterWithBlock)-1] + "\n        anomaly_detection: 5\n"},
		{name: "no connectors", main: "alert: {}\n"},
		{name: "sibling replaces inline", main: singleClusterWithBlock, writeSibling: true,
			sibling: "connectors:\n  kubernetes:\n    endpoint: https://sibling.example\n", wantEndpoint: "https://sibling.example"},
		{name: "comment-only sibling keeps inline", main: singleClusterWithBlock, writeSibling: true,
			sibling: "# placeholder\n", wantEndpoint: "https://single.example"},
		{name: "invalid sibling", main: singleClusterWithBlock, writeSibling: true,
			sibling: "connectors:\n  kubernetes:\n    clusters: []\n", wantError: true},
		{name: "invalid inline", main: "connectors:\n  kubernetes:\n    change_capture: sometimes\n", wantError: true},
		{name: "null connectors", main: "connectors:\n", wantError: true},
		{name: "kubernetes under tools", main: "tools:\n  kubernetes:\n    endpoint: https://x.example\n", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeConfig(t, test.main, "")
			if test.writeSibling {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), "connectors.yaml"), []byte(test.sibling), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			full, fullErr := loadConfigFromPath(path)
			got, err := LoadConnectors(path)
			if test.wantError {
				if fullErr == nil || err == nil || err.Error() != fullErr.Error() {
					t.Fatalf("LoadConnectors error = %v, full load error = %v; want the same error", err, fullErr)
				}
			} else {
				if fullErr != nil || err != nil {
					t.Fatalf("LoadConnectors error = %v, full load error = %v", err, fullErr)
				}
				if !reflect.DeepEqual(got, full.Connectors) {
					t.Fatalf("LoadConnectors = %#v\nfull load = %#v", got, full.Connectors)
				}
				if test.wantEndpoint != "" && got.Kubernetes.Endpoint != test.wantEndpoint {
					t.Fatalf("endpoint = %q, want %q", got.Kubernetes.Endpoint, test.wantEndpoint)
				}
			}
			if cfg != global || !reflect.DeepEqual(cfg, globalBefore) {
				t.Fatal("LoadConnectors changed the global config")
			}
		})
	}
}

// Each call reads the files again, so a caller that polls sees an edit.
func TestLoadConnectorsSeesEditsBetweenCalls(t *testing.T) {
	path := writeConfig(t, "connectors:\n  kubernetes:\n    endpoint: https://before.example\n", "")
	first, err := LoadConnectors(path)
	if err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(filepath.Dir(path), "connectors.yaml")
	if err := os.WriteFile(sibling, []byte("connectors:\n  kubernetes:\n    endpoint: https://after.example\n    anomaly_detection: {enabled: true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := LoadConnectors(path)
	if err != nil {
		t.Fatal(err)
	}
	if first.Kubernetes.Endpoint != "https://before.example" || second.Kubernetes.Endpoint != "https://after.example" ||
		second.Kubernetes.AnomalyDetection["enabled"] != true {
		t.Fatalf("first = %#v, second = %#v", first.Kubernetes, second.Kubernetes)
	}
	if _, err := LoadConnectors(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("missing config file loaded")
	}
}
