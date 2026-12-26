package services

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/common"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
)

// brokenTemplate is a template that can't show an ordinary alert.
func brokenTemplate(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "broken.tmpl")
	if err := os.WriteFile(path, []byte(`{{.title.name}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// An alert that arrives as a short version is sent, not failed, and its
// incident says so for that channel. The others have no note.
func TestAlertInAnotherForm_IsSentWithANote(t *testing.T) {
	lark, teams := newFakeChat(t, false), newFakeChat(t, false)
	useChats(t, lark, teams)
	config.GetConfig().Alert.Lark.TemplatePath = brokenTemplate(t)
	mem := useMemoryStore(t)
	answerWithin = hangGuard
	outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
	if outcome.Err != nil || outcome.NotifyStatus != "sent" || outcome.NotifyError != "" {
		t.Fatalf("outcome = %+v, want it sent without an error", outcome)
	}
	rec := incidentNow(t, mem, outcome.IncidentID)
	if want := map[string]string{"lark": common.NoteShortVersion}; rec.NotifyStatus != "sent" || !maps.Equal(rec.NotifyNotes, want) {
		t.Fatalf("incident is %q with the notes %v, want sent with %v", rec.NotifyStatus, rec.NotifyNotes, want)
	}
	if lark.got("alert") != 1 || teams.got("alert") != 1 {
		t.Fatalf("Lark got %d and Teams %d, want one each", lark.got("alert"), teams.got("alert"))
	}
}

// The note of a channel that has the alert is still there when another process
// sends it to the rest, and that process adds its own.
func TestNotes_SurviveARestart(t *testing.T) {
	lark, teams := newFakeChat(t, false), newFakeChat(t, true)
	useChats(t, lark, teams)
	config.GetConfig().Alert.Lark.TemplatePath = brokenTemplate(t)
	config.GetConfig().Alert.MSTeams.TemplatePath = brokenTemplate(t)
	mem := useMemoryStore(t)
	settings := useSavedSettings(t)
	alertSends.tendEvery = time.Millisecond
	outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
	want := map[string]string{"lark": common.NoteShortVersion}
	if rec := incidentNow(t, mem, outcome.IncidentID); rec.NotifyStatus != "pending" || !maps.Equal(rec.NotifyNotes, want) {
		t.Fatalf("incident is %q with the notes %v, want pending with %v", rec.NotifyStatus, rec.NotifyNotes, want)
	}
	DrainSends(time.Second)
	restartSends(t, mem)
	teams.release()
	settings.known.Store(true)
	eventually(t, "the incident is sent", func() bool { return incidentNow(t, mem, outcome.IncidentID).NotifyStatus == "sent" })
	want["msteams"] = common.NoteShortVersion
	if rec := incidentNow(t, mem, outcome.IncidentID); !maps.Equal(rec.NotifyNotes, want) {
		t.Fatalf("the notes are %v, want %v", rec.NotifyNotes, want)
	}
	if lark.got("alert") != 1 {
		t.Fatalf("Lark got the alert %d times", lark.got("alert"))
	}
}

// Every provider the intake uses can give a note and send without its template.
func TestChannels_CanGiveANote(t *testing.T) {
	useChats(t, newFakeChat(t, false), newFakeChat(t, false))
	for _, provider := range channelsOf(t.Context(), config.GetConfig()) {
		if _, ok := provider.(core.NoteSender); !ok {
			t.Errorf("%s can't give a note", provider.Name())
		}
		if _, ok := provider.(core.ShortSender); !ok {
			t.Errorf("%s has no short version for an alert that ended Versus", provider.Name())
		}
	}
}

var _ core.AlertProvider = plainSender{}

type plainSender struct{}

func (plainSender) Name() string                { return "plain" }
func (plainSender) SendAlert(*m.Incident) error { return nil }

func TestSendAllAlerts_ProviderWithoutNotes(t *testing.T) {
	if result := core.NewAlert(plainSender{}).SendAllAlerts(&m.Incident{}); len(result.Succeeded) != 1 || len(result.Notes) != 0 {
		t.Fatalf("result = %+v", result)
	}
}
