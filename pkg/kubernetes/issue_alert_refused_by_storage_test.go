package kubernetes_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// refusingStore keeps detection episodes and takes no incident.
type refusingStore struct {
	storage.Provider
	storage.DetectionEpisodeStore
	storage.PendingDeliveryStore
	err error
}

func (s refusingStore) SaveIncident(*storage.IncidentRecord) error { return s.err }

func (s refusingStore) AddIncidents(context.Context, []*storage.IncidentRecord, []*storage.PendingDelivery, storage.DeliveryHold) error {
	return s.err
}

// An issue alert whose incident the storage does not take was never sent to a
// channel, so the warning must not send people to the channel settings.
func TestIssueAlertRefusedByStorageDoesNotBlameTheChannel(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("name: test\nhost: 127.0.0.1\nport: 3000\nalert:\n  debug_body: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.LoadConfig(file); err != nil {
		t.Fatal(err)
	}
	for name, refusal := range map[string]error{
		"no connection": errors.New("storage: add incidents: connection refused"),
		"no answer":     fmt.Errorf("storage: add incidents: %w", context.DeadlineExceeded),
	} {
		t.Run(name, func(t *testing.T) {
			memory := storage.NewMemory()
			previous := services.Storage()
			t.Cleanup(func() { services.SetStorage(previous) })
			services.SetStorage(refusingStore{memory, memory.(storage.DetectionEpisodeStore), memory.(storage.PendingDeliveryStore), refusal})

			_, err := services.CreateIncidentFromKubernetesIssue("default", kubernetes.IssueAlert{OrgID: "default", Cluster: "shop", Namespace: "shop",
				WorkloadKind: "Deployment", Workload: "checkout", RootUID: "uid", Rule: "pod.crash_loop", RuleLabel: "crash looping", Severity: "warning", BrokeAt: time.Now()})
			if !errors.Is(err, refusal) {
				t.Fatalf("the alert ended with %v, want what the storage said: %v", err, refusal)
			}

			var logged bytes.Buffer
			writer := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(writer) })
			kubernetes.NewService(nil, kubernetes.Scope{OrgID: "default", ClusterID: "refused by storage: " + name}, 0).LogIssueAlertDelivery(err)
			if line := logged.String(); line == "" || strings.Contains(line, "channel") {
				t.Errorf("logged %q, want a warning that names the storage and not the channel", line)
			}
		})
	}
}
