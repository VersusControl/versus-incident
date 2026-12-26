package services

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// A channel that accepts the alert and never answers is a failed delivery on a
// stored incident, not an error to the sender and not an endless request.
func TestIngestIncident_SilentChannelIsRecordedAsFailed(t *testing.T) {
	loadAgentTestConfig(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	template := filepath.Join(t.TempDir(), "alert.tmpl")
	if err := os.WriteFile(template, []byte(`{{.title}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.GetConfig()
	previous := cfg.Alert
	t.Cleanup(func() { cfg.Alert = previous })
	cfg.Alert.SendTimeout = 50 * time.Millisecond
	cfg.Alert.MSTeams = config.MSTeamsConfig{Enable: true, PowerAutomateURL: "http://" + listener.Addr().String() + "/hook?sig=SECRETTOKEN", TemplatePath: template}
	mem := useMemoryStore(t)

	content := map[string]interface{}{"title": "HighErrorRate"}
	done := make(chan IntakeOutcome, 1)
	go func() { done <- IngestIncident("", &content) }()
	var outcome IntakeOutcome
	select {
	case outcome = <-done:
	case <-time.After(time.Minute):
		t.Fatal("the alert never finished")
	}
	if outcome.Err != nil || !outcome.Stored {
		t.Fatalf("outcome = %+v, want stored without an error", outcome)
	}
	rec := onlyStoredIncident(t, mem)
	if rec.NotifyStatus != "failed" || !strings.Contains(rec.NotifyError, "msteams: ") || !strings.Contains(rec.NotifyError, "no answer within 50ms") {
		t.Fatalf("record notify = %q / %q, want failed at the send limit", rec.NotifyStatus, rec.NotifyError)
	}
	if strings.Contains(rec.NotifyError, "SECRETTOKEN") || strings.Contains(rec.NotifyError, "http://") {
		t.Fatalf("NotifyError holds the webhook address: %q", rec.NotifyError)
	}
}

// A panic while a digest is prepared ends that tick only.
func TestReportSchedulerSurvivesAPanic(t *testing.T) {
	var lastSent time.Time
	sendDueReport(context.Background(), struct{ storage.Provider }{}, time.Now(), &lastSent)
	if !lastSent.IsZero() {
		t.Fatal("a digest that stopped on a panic counts as sent")
	}
}
