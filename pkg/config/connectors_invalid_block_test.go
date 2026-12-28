package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// An anomaly_detection block that is not a mapping never stops the load. Each
// one is kept as written with a reason, on the layer it was written on, and
// every other setting, including a readable block next to it, loads as if
// the unreadable block were absent.
func TestUnreadableAnomalyDetectionBlockDoesNotStopTheLoad(t *testing.T) {
	for _, test := range []struct {
		name  string
		block string
		want  any
	}{
		{"number", "5", 5},
		{"text", "on", "on"},
		{"list", "[enabled, metrics]", []any{"enabled", "metrics"}},
		{"empty", "", nil},
	} {
		t.Run(test.name+" on a single-cluster connector", func(t *testing.T) {
			content := "connectors:\n  kubernetes:\n    endpoint: https://single.example\n    anomaly_detection: " + test.block + "\n"
			loaded, err := loadConfigFromPath(writeConfig(t, content, ""))
			if err != nil {
				t.Fatalf("load stopped: %v", err)
			}
			kubernetes := loaded.Connectors.Kubernetes
			wantInvalid := &InvalidSettingsBlock{Value: test.want, Reason: "connectors.kubernetes.anomaly_detection: invalid value"}
			if kubernetes.AnomalyDetection != nil || !reflect.DeepEqual(kubernetes.AnomalyDetectionInvalid, wantInvalid) {
				t.Fatalf("block = %#v, invalid = %#v; want %#v", kubernetes.AnomalyDetection, kubernetes.AnomalyDetectionInvalid, wantInvalid)
			}
			if kubernetes.Endpoint != "https://single.example" {
				t.Fatalf("endpoint = %q; the rest of the connector did not load", kubernetes.Endpoint)
			}
			blocks := kubernetes.AnomalyDetectionBlocks()
			if len(blocks) != 1 || !reflect.DeepEqual(blocks[0].ConnectorInvalid, wantInvalid) || blocks[0].ClusterInvalid != nil || blocks[0].Connector != nil {
				t.Fatalf("blocks = %#v", blocks)
			}

			without, err := loadConfigFromPath(writeConfig(t, "connectors:\n  kubernetes:\n    endpoint: https://single.example\n", ""))
			if err != nil {
				t.Fatal(err)
			}
			loaded.Connectors.Kubernetes.AnomalyDetectionInvalid = nil
			if !reflect.DeepEqual(loaded, without) {
				t.Fatal("the unreadable block changed another setting")
			}
		})

		t.Run(test.name+" on one cluster of several", func(t *testing.T) {
			content := strings.Replace(multiClusterWithBlock, "      - cluster_id: staging\n",
				"      - cluster_id: staging\n        anomaly_detection: "+test.block+"\n", 1)
			loaded, err := loadConfigFromPath(writeConfig(t, content, ""))
			if err != nil {
				t.Fatalf("load stopped: %v", err)
			}
			connectorBlock := map[string]any{"enabled": true, "lanes": map[string]any{"metrics": map[string]any{"enabled": true}}}
			prodBlock := map[string]any{"lanes": map[string]any{"metrics": map[string]any{"enabled": false}}}
			want := []KubernetesAnomalyDetectionBlocks{
				{ClusterID: "prod", Connector: connectorBlock, Cluster: prodBlock},
				{ClusterID: "staging", Connector: connectorBlock, ClusterInvalid: &InvalidSettingsBlock{
					Value: test.want, Reason: "connectors.kubernetes.clusters[1].anomaly_detection: invalid value"}},
			}
			if got := loaded.Connectors.Kubernetes.AnomalyDetectionBlocks(); !reflect.DeepEqual(got, want) {
				t.Fatalf("blocks = %#v\nwant %#v", got, want)
			}
		})

		t.Run(test.name+" on the connector of several clusters", func(t *testing.T) {
			content := strings.Replace(multiClusterWithBlock, "    anomaly_detection:\n      enabled: true\n      lanes: {metrics: {enabled: true}}\n",
				"    anomaly_detection: "+test.block+"\n", 1)
			loaded, err := loadConfigFromPath(writeConfig(t, content, ""))
			if err != nil {
				t.Fatalf("load stopped: %v", err)
			}
			invalid := &InvalidSettingsBlock{Value: test.want, Reason: "connectors.kubernetes.anomaly_detection: invalid value"}
			prodBlock := map[string]any{"lanes": map[string]any{"metrics": map[string]any{"enabled": false}}}
			want := []KubernetesAnomalyDetectionBlocks{
				{ClusterID: "prod", Cluster: prodBlock, ConnectorInvalid: invalid},
				{ClusterID: "staging", ConnectorInvalid: invalid},
			}
			if got := loaded.Connectors.Kubernetes.AnomalyDetectionBlocks(); !reflect.DeepEqual(got, want) {
				t.Fatalf("blocks = %#v\nwant %#v", got, want)
			}
		})
	}
}

// The unreadable block is copied by the per-request clone, so changing the
// clone's copy leaves the loaded config alone.
func TestUnreadableAnomalyDetectionBlockSurvivesClone(t *testing.T) {
	content := strings.Replace(multiClusterWithBlock, "      - cluster_id: staging\n",
		"      - cluster_id: staging\n        anomaly_detection: [a, b]\n", 1)
	source, err := loadConfigFromPath(writeConfig(t, content, ""))
	if err != nil {
		t.Fatal(err)
	}
	before := source.Connectors.Kubernetes.AnomalyDetectionBlocks()
	cloned := cloneConfig(source)
	if !reflect.DeepEqual(cloned.Connectors, source.Connectors) {
		t.Fatal("clone lost the unreadable block")
	}
	cloned.Connectors.Kubernetes.Clusters[1].AnomalyDetectionInvalid.Value.([]any)[0] = "changed"
	cloned.Connectors.Kubernetes.Clusters[1].AnomalyDetectionInvalid.Reason = "changed"
	blocks := source.Connectors.Kubernetes.AnomalyDetectionBlocks()
	if !reflect.DeepEqual(blocks, before) {
		t.Fatal("changing the clone changed the source config")
	}
	blocks[1].ClusterInvalid.Value.([]any)[0] = "changed"
	if !reflect.DeepEqual(source.Connectors.Kubernetes.AnomalyDetectionBlocks(), before) {
		t.Fatal("changing the returned blocks changed the loaded config")
	}
}

// A sibling connectors.yaml with an unreadable block loads the same way.
func TestUnreadableAnomalyDetectionBlockInConnectorsFile(t *testing.T) {
	path := writeConfig(t, "alert: {}\n", "")
	sibling := "connectors:\n  kubernetes:\n    endpoint: https://single.example\n    anomaly_detection: 5\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "connectors.yaml"), []byte(sibling), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadConfigFromPath(path)
	if err != nil {
		t.Fatalf("load stopped: %v", err)
	}
	if invalid := loaded.Connectors.Kubernetes.AnomalyDetectionInvalid; invalid == nil || invalid.Value != 5 {
		t.Fatalf("unreadable block = %#v", invalid)
	}
}
