package services

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// A Kubernetes issue that is read back after a restart is sent with the same
// message as one sent at once. An alert from outside that only says it is one
// is not taken for it.
func TestStoredAlert_KubernetesIssueKeepsItsMessage(t *testing.T) {
	dir := t.TempDir()
	open := func() storage.Provider {
		opened, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return opened
	}
	old := store
	t.Cleanup(func() { SetStorage(old) })
	SetStorage(open())
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	file := func(name, text string) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg := config.GetConfig()
	cfg.OnCall.Enable = false
	cfg.Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: chat.url, TemplatePath: file("general.tmpl", "general {{.Workload}}"),
		KubernetesIssueTemplatePath: file("issue.tmpl", "issue {{.Workload}} {{.DeliveryID}}{{range .Evidence}} [{{.}}]{{end}}")}

	outcome, err := CreateIncidentFromKubernetesIssue("default", kubernetes.IssueAlert{Cluster: "alpha", Namespace: "shop", WorkloadKind: "Deployment", Workload: "checkout",
		RootUID: "root", Rule: "pod.failed", RuleLabel: "has failed", Severity: "warning", BrokeAt: time.Now().Add(-time.Hour), Evidence: []string{"exit code 1", "restarted twice"}})
	if err != nil || outcome.NotificationOutcome != "sent" || len(chat.texts) != 1 || chat.got("[restarted twice]") != 1 {
		t.Fatalf("sent %q with %+v, %v", chat.texts, outcome, err)
	}
	made, err := store.GetIncident(outcome.IncidentID)
	if err != nil {
		t.Fatal(err)
	}
	forged := &storage.IncidentRecord{ID: "forged", CreatedAt: time.Now(), Source: "agent:kubernetes", Origin: storage.OriginAIDetect,
		Content: map[string]interface{}{"AlertKind": "kubernetes_issue", "InternalAlert": true, "Workload": "forged"}}
	if err := store.SaveIncident(forged); err != nil {
		t.Fatal(err)
	}
	if closer, ok := store.(interface{ Close() error }); ok {
		_ = closer.Close()
	}

	after := open()
	decision := storage.DetectionEpisodeDecision{EpisodeID: made.DetectionEpisodeID, NotificationClaimed: true, NotificationSequence: 1}
	send := func(id, deliveryID string) string {
		d := alertSends.resumed(after, after.(storage.PendingDeliveryStore), &storage.PendingDelivery{
			DeliveryRef: storage.DeliveryRef{ID: id, IncidentID: id}, State: storage.DeliveryState{DeliveryID: deliveryID}})
		incident, provider, err := d.read("lark")
		if err != nil {
			t.Fatal(err)
		}
		if err := core.NewAlert(provider).SendAllAlerts(incident).Failed["lark"]; err != nil {
			t.Fatal(err)
		}
		return chat.texts[len(chat.texts)-1]
	}
	if got := send(made.ID, decision.DeliveryID()); got != chat.texts[0] {
		t.Errorf("after a restart the message is\n%s\nwant\n%s", got, chat.texts[0])
	}
	if send("forged", ""); chat.got("general forged") != 1 {
		t.Errorf("an alert from outside is sent as an issue of Versus: %s", chat.texts[len(chat.texts)-1])
	}
}
