package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/jackc/pgx/v5/pgconn"
)

// savedSettings are channel settings from the UI: MS Teams, once they can be
// read.
type savedSettings struct {
	known atomic.Bool
	teams config.MSTeamsConfig
}

func (s *savedSettings) AlertSettingsKnown() bool { return s.known.Load() }

func (s *savedSettings) ResolveAlert(_ context.Context, base *config.AlertConfig) bool {
	if s.known.Load() {
		base.MSTeams = s.teams
	}
	return s.known.Load()
}

// useSavedSettings moves MS Teams from the config file to settings that can't
// be read yet.
func useSavedSettings(t *testing.T) *savedSettings {
	t.Helper()
	alert := &config.GetConfig().Alert
	saved := &savedSettings{teams: alert.MSTeams}
	alert.MSTeams = config.MSTeamsConfig{}
	config.SetAlertConfigResolver(saved)
	t.Cleanup(func() { config.SetAlertConfigResolver(nil) })
	return saved
}

func incidentNow(t *testing.T, saved storage.Provider, id string) *storage.IncidentRecord {
	t.Helper()
	rec, err := saved.GetIncident(id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// While the channel settings can't be read, an alert goes to the channels of
// the config file, the incident says that others may be missing, and those get
// it once the settings can be read, also from the next process.
func TestUnreadChannelSettings_MissingChannelsGetTheAlertLater(t *testing.T) {
	for name, restart := range map[string]bool{"same process": false, "next process": true} {
		t.Run(name, func(t *testing.T) {
			lark, teams := newFakeChat(t, false), newFakeChat(t, false)
			useChats(t, lark, teams)
			mem := useMemoryStore(t)
			settings := useSavedSettings(t)
			alertSends.tendEvery = time.Millisecond
			outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
			if !outcome.Stored || outcome.NotifyStatus != "pending" || !strings.Contains(outcome.NotifyError, "Some channels may be missing") {
				t.Fatalf("outcome = %+v, want stored and a warning", outcome)
			}
			if rec := incidentNow(t, mem, outcome.IncidentID); rec.NotifyStatus != "pending" || rec.NotifyError != outcome.NotifyError || !slices.Equal(rec.ChannelsNotified, []string{"lark"}) {
				t.Fatalf("incident = %+v, want it sent to Lark and the warning", rec)
			}
			if restart {
				DrainSends(time.Second)
				restartSends(t, mem)
			}
			settings.known.Store(true)
			eventually(t, "the incident is sent", func() bool { return incidentNow(t, mem, outcome.IncidentID).NotifyStatus == "sent" })
			rec := incidentNow(t, mem, outcome.IncidentID)
			if rec.NotifyError != "" || !slices.Equal(rec.ChannelsNotified, []string{"lark", "msteams"}) || lark.got("alert") != 1 || teams.got("alert") != 1 {
				t.Fatalf("incident = %+v, Lark got %d and Teams %d", rec, lark.got("alert"), teams.got("alert"))
			}
		})
	}
}

// Without any known channel the alert is stored and waits for them. When the
// settings stay unreadable for an hour, the incident is marked as failed.
func TestUnreadChannelSettings_NoChannelIsKnown(t *testing.T) {
	for name, tooLate := range map[string]bool{"read later": false, "never read": true} {
		t.Run(name, func(t *testing.T) {
			teams := newFakeChat(t, false)
			useChats(t, nil, teams)
			mem := useMemoryStore(t)
			settings := useSavedSettings(t)
			answerWithin = hangGuard
			outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
			if !outcome.Stored || outcome.NotifyStatus != "pending" || outcome.NotifyError == "" {
				t.Fatalf("outcome = %+v, want stored and a warning", outcome)
			}
			want := "sent"
			if tooLate {
				want = "failed"
				d := alertSends.activeOf(outcome.IncidentID)
				d.mu.Lock()
				d.missingSince = d.missingSince.Add(-resumeWithin)
				d.mu.Unlock()
			} else {
				settings.known.Store(true)
			}
			alertSends.addMissing()
			eventually(t, "the incident is "+want, func() bool { return incidentNow(t, mem, outcome.IncidentID).NotifyStatus == want })
			if rec := incidentNow(t, mem, outcome.IncidentID); tooLate != strings.Contains(rec.NotifyError, "more than an hour") || teams.got("alert") != len(rec.ChannelsNotified) {
				t.Fatalf("incident = %+v, Teams got %d", rec, teams.got("alert"))
			}
		})
	}
}

// A channel whose saved settings stop being readable after the alert was stored
// keeps no place in its lane. It gets the alert when they can be read again,
// and after an hour the incident says that it did not.
func TestUnreadChannelSettings_StoredAlertDoesNotWaitForever(t *testing.T) {
	for name, tooLate := range map[string]bool{"read later": false, "never read": true} {
		t.Run(name, func(t *testing.T) {
			lark, teams := newFakeChat(t, true), newFakeChat(t, false)
			useChats(t, lark, teams)
			mem := useMemoryStore(t)
			settings := useSavedSettings(t)
			settings.known.Store(true)
			answerWithin = time.Millisecond
			teamsLane := alertSends.lane("msteams")
			teamsLane.mu.Lock()
			teamsLane.paused[settings.teams.PowerAutomateURL] = time.Now().Add(time.Hour)
			teamsLane.mu.Unlock()
			id := IngestIncident("", &map[string]interface{}{"title": "alert"}).IncidentID
			eventually(t, "Lark is asked", func() bool { return lark.now.Load() == 1 })
			lark.release()
			eventually(t, "Lark is stored", func() bool { return len(incidentNow(t, mem, id).ChannelsNotified) == 1 })
			DrainSends(100 * time.Millisecond)
			settings.known.Store(false)
			sender := restartSends(t, mem)
			parked := func() bool {
				lane := sender.lane("msteams")
				lane.mu.Lock()
				defer lane.mu.Unlock()
				d := sender.activeOf(id)
				return d != nil && d.onlyMissesChannels() && lane.waiting+lane.reserved+lane.loading == 0
			}
			eventually(t, "the alert waits outside of the lane", parked)
			eventually(t, "the incident says so", func() bool { return strings.Contains(incidentNow(t, mem, id).NotifyError, "can't be decrypted") })
			if tooLate {
				d := sender.activeOf(id)
				d.mu.Lock()
				d.missingSince = d.missingSince.Add(-resumeWithin)
				d.mu.Unlock()
				eventually(t, "it is over", func() bool { return incidentNow(t, mem, id).NotifyStatus == "partial" })
				if rec := incidentNow(t, mem, id); !strings.HasPrefix(rec.NotifyError, "msteams: Not sent, because Versus could not read") || teams.got("alert") != 0 {
					t.Fatalf("incident = %+v, Teams got %d", rec, teams.got("alert"))
				}
				return
			}
			settings.known.Store(true)
			eventually(t, "it is sent", func() bool { return incidentNow(t, mem, id).NotifyStatus == "sent" })
			if lark.got("alert") != 1 || teams.got("alert") != 1 {
				t.Fatalf("Lark got %d and Teams %d", lark.got("alert"), teams.got("alert"))
			}
		})
	}
}

// A channel is in the config file and, with another address, in the UI. While
// the saved one can't be read the alert goes to the one of the file, and the
// incident says that the other did not get it.
func TestUnreadChannelSettings_ChannelOfTheFileIsNamed(t *testing.T) {
	for name, same := range map[string]bool{"another address": false, "the same address": true} {
		t.Run(name, func(t *testing.T) {
			file, saved := newFakeChat(t, false), newFakeChat(t, false)
			useChats(t, nil, file)
			mem := useMemoryStore(t)
			settings := useSavedSettings(t)
			config.GetConfig().Alert.MSTeams = settings.teams
			if !same {
				settings.teams.PowerAutomateURL = saved.url
			}
			outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
			if !outcome.Stored || file.got("alert") != 1 {
				t.Fatalf("outcome = %+v, the channel of the file got %d", outcome, file.got("alert"))
			}
			DrainSends(time.Second)
			restartSends(t, mem)
			settings.known.Store(true)
			want := "partial"
			if same {
				want = "sent"
			}
			eventually(t, "the incident is "+want, func() bool { return incidentNow(t, mem, outcome.IncidentID).NotifyStatus == want })
			rec := incidentNow(t, mem, outcome.IncidentID)
			if strings.Contains(rec.NotifyError, "Microsoft Teams as set up in the config file") == same || saved.got("alert") != 0 || file.got("alert") != 1 {
				t.Fatalf("incident = %+v, sent %d and %d times", rec, file.got("alert"), saved.got("alert"))
			}
		})
	}
}

// strictStore refuses results as a database does. It takes those that pass.
type strictStore struct {
	storage.Provider
	storage.PendingDeliveryStore
	passes  func(storage.IncidentDelivery) bool
	refused atomic.Int32
}

func (s *strictStore) RecordDelivery(ctx context.Context, ref storage.DeliveryRef, result storage.IncidentDelivery, left *storage.PendingDelivery, hold storage.DeliveryHold) error {
	if !s.passes(result) {
		s.refused.Add(1)
		return &pgconn.PgError{Code: "22021", Message: "invalid byte sequence"}
	}
	return s.PendingDeliveryStore.RecordDelivery(ctx, ref, result, left, hold)
}

// A result that the database refuses ends the delivery all the same, or the
// alert would be sent again after each hold.
func TestRefusedResultEndsTheDelivery(t *testing.T) {
	for name, passes := range map[string]func(storage.IncidentDelivery) bool{
		"without its texts": func(result storage.IncidentDelivery) bool {
			return result.Channels == nil || !strings.Contains(result.Channels.Error, "odd")
		},
		"nothing of it": func(result storage.IncidentDelivery) bool { return result.Channels == nil },
	} {
		t.Run(name, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
				http.Error(w, "odd answer", http.StatusBadRequest)
			}))
			t.Cleanup(server.Close)
			chat := newFakeChat(t, false)
			chat.url = server.URL
			useChats(t, chat, nil)
			mem := useMemoryStore(t)
			strict := &strictStore{Provider: mem, PendingDeliveryStore: mem.(storage.PendingDeliveryStore), passes: passes}
			SetStorage(strict)
			outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
			if !outcome.Stored || outcome.NotifyStatus != "failed" {
				t.Fatalf("outcome = %+v", outcome)
			}
			eventually(t, "the delivery is over here", func() bool { return activeAlerts() == 0 })
			holders, err := strict.HoldDeliveries(t.Context(), storage.DeliveryHold{Owner: "another", For: time.Minute}, []string{outcome.IncidentID}, nil)
			if err != nil || len(holders) != 0 || strict.refused.Load() == 0 || sends.Load() != 1 {
				t.Fatalf("the storage still has %v (%v) after %d refusals, sent %d times", holders, err, strict.refused.Load(), sends.Load())
			}
			if rec := incidentNow(t, mem, outcome.IncidentID); name == "without its texts" && (rec.NotifyStatus != "failed" || rec.NotifyError != refusedText) {
				t.Fatalf("incident = %+v, want it failed with a text", rec)
			}
		})
	}
}

// lateStore saves alerts, and its answer gets lost.
type lateStore struct {
	*hookStore
	saves atomic.Int32
}

func (s *lateStore) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	if err := s.hookStore.AddIncidents(ctx, recs, pending, hold); err != nil {
		return err
	}
	s.saves.Add(1)
	return errStoreSlow
}

func nothingStored(saved storage.Provider) func() bool {
	return func() bool {
		// It reads one after the other, and one can be removed meanwhile.
		recs, err := storedIncidents(saved)
		return err == nil && len(recs) == 0
	}
}

// Whatever the reason, an alert that its sender has to send again does not
// stay in the storage when its save arrived without an answer.
func TestRefusedAlert_IsRemovedFromTheStorage(t *testing.T) {
	for name, setUp := range map[string]func(t *testing.T, chat *fakeChat) (want error){
		"not sent in time": func(t *testing.T, _ *fakeChat) error {
			answerWithin = time.Millisecond
			return errNotAccepted
		},
		"no memory for it": func(t *testing.T, chat *fakeChat) error {
			alertSends.kept = newMemoryGate(1)
			taken, ok := alertSends.kept.tryTake(1)
			if !ok {
				t.Fatal("the memory is taken already")
			}
			t.Cleanup(taken)
			chat.release()
			return ErrNoRoom
		},
	} {
		t.Run(name, func(t *testing.T) {
			chat := newFakeChat(t, true)
			useChats(t, chat, nil)
			want := setUp(t, chat)
			late := &lateStore{hookStore: useHookStore(t)}
			SetStorage(late)
			outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
			if !errors.Is(outcome.Err, want) || late.saves.Load() == 0 {
				t.Fatalf("outcome = %+v after %d saves, want %v", outcome, late.saves.Load(), want)
			}
			eventually(t, "the alert is removed", nothingStored(late.Provider))
		})
	}
}

// Removing refused alerts does not wait for results that a slow storage takes
// long to store.
func TestRefusedAlert_IsRemovedWhileResultsHang(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Millisecond
	shortenLimit(t, storeLimit, hangGuard)
	held, hanging := make(chan struct{}), atomic.Int32{}
	defer func() {
		saved.on(func(string) error { return nil })
		close(held)
	}()
	saved.on(func(call string) error {
		if call != "result" {
			return nil
		}
		if hanging.Add(1) > 1 {
			<-held
		}
		return errors.New("busy")
	})
	if outcome := IngestIncident("", &map[string]interface{}{"title": "alert"}); !outcome.Stored {
		t.Fatalf("outcome = %+v", outcome)
	}
	eventually(t, "a result hangs", func() bool { return hanging.Load() > 1 })
	pending := saved.PendingDeliveryStore
	if err := pending.AddIncidents(t.Context(), []*storage.IncidentRecord{{ID: "refused", CreatedAt: time.Now()}},
		[]*storage.PendingDelivery{{DeliveryRef: storage.DeliveryRef{ID: "refused", IncidentID: "refused"}, Step: storage.StepSending}}, alertSends.hold()); err != nil {
		t.Fatal(err)
	}
	alertSends.withdraw(pending, "refused")
	eventually(t, "the alert is removed", func() bool {
		_, err := saved.Provider.GetIncident("refused")
		return errors.Is(err, storage.ErrNotFound)
	})
}

// An alert that is not stored is accepted only when nothing is left to do for
// it: nobody would do that, or see that it is missing. On-call is paged at once.
func TestAlertThatIsNotStored_IsAcceptedOnlyWhenFinished(t *testing.T) {
	for name, test := range map[string]struct {
		silent, onCall, onCallFails, accepted bool
	}{
		"sent":               {accepted: true},
		"still being sent":   {silent: true},
		"sent and paged":     {onCall: true, accepted: true},
		"sent and not paged": {onCall: true, onCallFails: true},
		"paged but not sent": {silent: true, onCall: true},
	} {
		t.Run(name, func(t *testing.T) {
			var pager *modeOnCallProvider
			if test.onCall {
				pager = useWaitingOnCall(t, time.Hour)
			}
			lark, teams := newFakeChat(t, false), newFakeChat(t, test.silent)
			useChats(t, lark, teams)
			config.GetConfig().OnCall.Enable = test.onCall
			if test.onCallFails {
				alertSends.page = func(context.Context, string, config.OnCallConfig) error { return errSim }
			}
			if test.silent {
				answerWithin = 200 * time.Millisecond
			} else {
				answerWithin = hangGuard
			}
			saved := useHookStore(t)
			alertSends.tendEvery = time.Millisecond
			saved.on(func(call string) error {
				if call == "save" {
					return errSim
				}
				return nil
			})
			t.Cleanup(func() { saved.on(func(string) error { return nil }) })
			outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
			if outcome.Stored || (outcome.Err == nil) != test.accepted {
				t.Fatalf("outcome = %+v, want accepted %v", outcome, test.accepted)
			}
			if test.accepted && test.onCall && pager.calls.Load() != 1 {
				t.Fatalf("on-call was paged %d times", pager.calls.Load())
			}
		})
	}
}
