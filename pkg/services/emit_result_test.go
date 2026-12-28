package services

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// useResults registers an interceptor that lets everything through and wants
// the results.
func useResults(t *testing.T) chan EmitResult {
	t.Helper()
	results := make(chan EmitResult, 1000)
	SetEmitInterceptor(func(map[string]interface{}, string) EmitDecision {
		return EmitDecision{OnResult: func(r EmitResult) { results <- r }}
	})
	t.Cleanup(func() { SetEmitInterceptor(nil) })
	return results
}

func nextResult(t *testing.T, results chan EmitResult) EmitResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(hangGuard):
		t.Fatal("no result was reported")
		return EmitResult{}
	}
}

// The interceptor learns once whether an alert was delivered, for the alerts of
// others and for what Versus found itself.
func TestOnResult_SaysWhetherAnAlertWasDelivered(t *testing.T) {
	answers := func(status int) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(server.Close)
		return server.URL
	}
	works, fails := answers(http.StatusOK), answers(http.StatusBadRequest)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	t.Cleanup(server.Close)
	silent := server.URL // takes the request and gives no answer
	closed := httptest.NewServer(nil)
	closed.Close()
	untrusted := httptest.NewUnstartedServer(nil)
	untrusted.Config.ErrorLog = log.New(io.Discard, "", 0)
	untrusted.StartTLS()
	t.Cleanup(untrusted.Close)
	for name, c := range map[string]struct {
		lark, teams string
		template    string
		busy        bool
		want        EmitResult
	}{
		"every channel took it":             {works, works, "{{.title}}", false, EmitResult{Delivered: true}},
		"a short version was taken":         {works, "", "{{.title.name.first}}", false, EmitResult{Delivered: true}},
		"only the second took it":           {fails, works, "{{.title}}", false, EmitResult{Partly: true}},
		"only the first took it":            {works, fails, "{{.title}}", false, EmitResult{Partly: true}},
		"all channels failed":               {fails, fails, "{{.title}}", false, EmitResult{}},
		"one failed, one gave no answer":    {fails, silent, "{{.title}}", false, EmitResult{Partly: true}},
		"the only one gave no answer":       {silent, "", "{{.title}}", false, EmitResult{Partly: true}},
		"one took it, one gave no answer":   {works, silent, "{{.title}}", false, EmitResult{Partly: true}},
		"a server error may hide a success": {fails, answers(http.StatusBadGateway), "{{.title}}", false, EmitResult{Partly: true}},
		"no connection was made":            {closed.URL, untrusted.URL, "{{.title}}", false, EmitResult{}},
		"no channel is set up":              {"", "", "{{.title}}", false, EmitResult{}},
		"the storage takes no more alerts":  {works, works, "{{.title}}", true, EmitResult{}},
	} {
		for _, own := range []bool{false, true} {
			if own && c.busy {
				continue // a finding is sent all the same
			}
			t.Run(name+map[bool]string{false: ", of a sender", true: ", found by Versus"}[own], func(t *testing.T) {
				useChats(t, nil, nil)
				template := filepath.Join(t.TempDir(), "alert.tmpl")
				if err := os.WriteFile(template, []byte(c.template), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg := config.GetConfig()
				cfg.Alert.Lark = config.LarkConfig{Enable: c.lark != "", WebhookURL: c.lark, TemplatePath: template}
				cfg.Alert.MSTeams = config.MSTeamsConfig{Enable: c.teams != "", PowerAutomateURL: c.teams, TemplatePath: template}
				saved := useHookStore(t)
				saved.on(func(call string) error {
					if c.busy && call == "save" {
						return errStoreBusy
					}
					return nil
				})
				results := useResults(t)
				content := map[string]interface{}{"title": "watched"}
				id := ""
				if own {
					id = createIncident("", &content, incidentCreateOptions{SkipOnCall: true}).IncidentID
				} else {
					id = IngestIncident("", &content).IncidentID
				}
				got := nextResult(t, results)
				if got.Delivered != c.want.Delivered || got.Partly != c.want.Partly || got.IncidentID == "" || id != "" && got.IncidentID != id {
					t.Fatalf("the result is %+v, want %+v for %s", got, c.want, id)
				}
				eventually(t, "the alert is finished", func() bool { return activeAlerts() == 0 })
				if len(results) != 0 {
					t.Fatalf("a second result: %+v", <-results)
				}
			})
		}
	}
}

// Nothing is reported while a channel is still to answer, whichever is the last
// and whatever the first one said. That also holds for one that asked for a
// pause and gets the alert again.
func TestOnResult_WaitsForEveryChannel(t *testing.T) {
	const pause = http.StatusTooManyRequests
	for name, c := range map[string]struct {
		first, last int // the answers of the two
		want        EmitResult
	}{
		"the last fails":                {http.StatusOK, http.StatusBadRequest, EmitResult{Partly: true}},
		"the first fails":               {http.StatusBadRequest, http.StatusOK, EmitResult{Partly: true}},
		"both take it":                  {http.StatusOK, http.StatusOK, EmitResult{Delivered: true}},
		"the last asks for a pause":     {http.StatusOK, pause, EmitResult{Delivered: true}},
		"it does, and the first failed": {http.StatusBadRequest, pause, EmitResult{Partly: true}},
	} {
		for _, larkIsLast := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, lark is last %t", name, larkIsLast), func(t *testing.T) {
				useChats(t, nil, nil)
				useHookStore(t)
				results := useResults(t)
				answerWithin = time.Millisecond
				goOn := make(chan struct{})
				release := sync.OnceFunc(func() { close(goOn) })
				first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(c.first) }))
				var asked atomic.Int32
				last := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if c.last == pause && asked.Add(1) == 1 {
						w.WriteHeader(pause)
						return
					}
					<-goOn
					if c.last != pause {
						w.WriteHeader(c.last)
					}
				}))
				t.Cleanup(func() {
					release()
					eventually(t, "the alert is finished", func() bool { return activeAlerts() == 0 })
					first.Close()
					last.Close()
				})
				lark, teams, firstIs := first.URL, last.URL, "lark"
				if larkIsLast {
					lark, teams, firstIs = last.URL, first.URL, "msteams"
				}
				template := filepath.Join(t.TempDir(), "alert.tmpl")
				if err := os.WriteFile(template, []byte("{{.title}}"), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg := config.GetConfig()
				cfg.Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: lark, TemplatePath: template}
				cfg.Alert.MSTeams = config.MSTeamsConfig{Enable: true, PowerAutomateURL: teams, TemplatePath: template}

				IngestIncident("", &map[string]interface{}{"title": "watched"})
				d := alertSends.activeList()[0]
				eventually(t, "one channel is done and the other is not", func() bool {
					d.mu.Lock()
					defer d.mu.Unlock()
					i := slices.Index(d.channels, firstIs)
					other := d.states[1-i]
					return d.states[i].done && other.tries > 0 && (other.running || c.last == pause && asked.Load() > 0)
				})
				d.mu.Lock()
				waits := d.onResult != nil
				d.mu.Unlock()
				if !waits || len(results) != 0 {
					t.Fatal("a result is reported while a channel is still to answer")
				}
				release()
				if got := nextResult(t, results); got.Delivered != c.want.Delivered || got.Partly != c.want.Partly {
					t.Fatalf("the result is %+v, want %+v", got, c.want)
				}
			})
		}
	}
}

// When the process ends, an alert the next one goes on with is not reported. One
// that nobody goes on with is, and a send in progress may have arrived.
func TestOnResult_WhenTheProcessStops(t *testing.T) {
	took, waits, running := sendState{done: true}, sendState{}, sendState{running: true}
	for name, c := range map[string]struct {
		states []sendState
		stored bool
		want   *EmitResult
	}{
		"stored, one took it":              {[]sendState{took, waits}, true, nil},
		"stored, one is being sent":        {[]sendState{took, running}, true, nil},
		"not stored, one took it":          {[]sendState{took, waits}, false, &EmitResult{Partly: true}},
		"not stored, one is being sent":    {[]sendState{waits, running}, false, &EmitResult{Partly: true}},
		"not stored, nothing was sent":     {[]sendState{waits, waits}, false, &EmitResult{}},
		"not stored, everything was taken": {[]sendState{took, took}, false, &EmitResult{Delivered: true}},
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			alertSends.tendEvery = time.Hour
			d := missingAlerts(t, saved, 1)[0]
			results := make(chan EmitResult, 2)
			d.channels, d.states, d.stored = []string{"lark", "msteams"}, c.states, c.stored
			d.onResult = func(r EmitResult) { results <- r }
			if c.stored {
				d.pending = saved
			}
			d.stop(storeLimit.get())
			if c.want == nil {
				d.lost() // another process goes on
				d.mu.Lock()
				defer d.mu.Unlock()
				if d.onResult != nil || resultsToGive() != 0 || len(results) != 0 {
					t.Fatal("a result is reported, or still can be")
				}
				return
			}
			if got := nextResult(t, results); got.Delivered != c.want.Delivered || got.Partly != c.want.Partly {
				t.Fatalf("the result is %+v, want %+v", got, *c.want)
			}
		})
	}
}

// An alert that is refused is not told as unsent when a channel has it, or may.
func TestOnResult_ARefusedAlertThatWentOut(t *testing.T) {
	for name, c := range map[string]struct {
		state  sendState
		partly bool
	}{
		"nothing was sent": {sendState{}, false},
		"it asked a pause": {sendState{tries: 1}, false},
		"it is being sent": {sendState{running: true}, true},
		"it arrived":       {sendState{done: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			d := missingAlerts(t, useHookStore(t), 1)[0]
			results := make(chan EmitResult, 2)
			d.channels, d.states = []string{"lark", "msteams"}, []sendState{c.state, {}}
			d.onResult = func(r EmitResult) { results <- r }
			d.refuse(errNotAccepted)
			if got := nextResult(t, results); got.Delivered || got.Partly != c.partly {
				t.Fatalf("the result is %+v, want partly %t", got, c.partly)
			}
		})
	}
}

// Channels that nobody could look up did not get the alert.
func TestOnResult_CountsChannelsThatStayMissing(t *testing.T) {
	for name, c := range map[string]struct {
		states []sendState
		partly bool
	}{
		"the known one took it": {[]sendState{{done: true}}, true},
		"none is known":         {nil, false},
	} {
		d := &alertDelivery{states: c.states, missed: errChannelsMissed}
		if got := d.emitResultLocked(); got.Delivered || got.Partly != c.partly {
			t.Errorf("%s: the result is %+v, want partly %t", name, got, c.partly)
		}
	}
}

// A send that ended without an answer may have arrived. Only one that made no
// connection, or was answered or stopped by Versus itself, did not.
func TestMayHaveArrived(t *testing.T) {
	request := func(err error) error {
		return fmt.Errorf("failed to send message: %w", &url.Error{Op: "Post", URL: "https://chat", Err: err})
	}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"no answer in time":        {fmt.Errorf("lark: %w", &core.SendTimeoutError{Limit: time.Second}), true},
		"canceled":                 {fmt.Errorf("stopped before an answer arrived: %w", context.Canceled), true},
		"connection reset":         {request(&net.OpError{Op: "read", Err: syscall.ECONNRESET}), true},
		"connection closed":        {fmt.Errorf("failed to close data connection: %w", io.EOF), true},
		"closed within the answer": {fmt.Errorf("lark: %w", io.ErrUnexpectedEOF), true},
		"garbled answer":           {fmt.Errorf("mail: %w", textproto.ProtocolError("short response")), true},
		"stopped while sending":    {errMaybeSent, true},
		"internal error":           {safego.ErrPanic, true},
		"refused connection":       {request(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), false},
		"unknown name":             {request(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host"}}), false},
		"proxy not reached":        {request(&net.OpError{Op: "proxyconnect", Err: syscall.ECONNREFUSED}), false},
		"untrusted certificate":    {request(&tls.CertificateVerificationError{Err: errors.New("unknown authority")}), false},
		"the service failed":       {fmt.Errorf("lark: %w", &core.UnclearError{Err: errors.New("status code 502")}), true},
		"answered with a refusal":  {errors.New("lark API returned status code 400"), false},
		"kept asking for a pause":  {fmt.Errorf("%w. Its last answer: %w", errStillLimited, &core.RateLimitError{}), false},
		"no place in the queue":    {errLaneFull, false},
		"stopped before its turn":  {errSendStopped, false},
		"it arrived":               {nil, false},
	} {
		if got := mayHaveArrived(utils.SafeError(c.err)); got != c.want {
			t.Errorf("%s: %t, want %t", name, got, c.want)
		}
	}
	// What the incident says of a panic hides that it was one.
	state := sendState{running: true}
	if state.ended(safego.ErrPanic); !state.unclear || !errors.Is(state.err, errNotReadable) {
		t.Errorf("a send that panicked is kept as %+v", state)
	}
	if left := channelState(storage.DeliveryChannel{Name: "lark", Done: true, Error: "text"}); !left.unclear {
		t.Error("a failure of another process, of which only the text is known, counts as clear")
	}
}

// While the channel settings can't be read, other channels may be missing, so
// nothing is reported before they are known or an hour is over.
func TestOnResult_WaitsForUnreadSettings(t *testing.T) {
	for name, c := range map[string]struct {
		inFile, tooLate bool
		want            EmitResult
	}{
		"read later":                    {want: EmitResult{Delivered: true}},
		"never read":                    {tooLate: true, want: EmitResult{Partly: true}},
		"sent to the place in the file": {inFile: true, want: EmitResult{Partly: true}},
	} {
		t.Run(name, func(t *testing.T) {
			lark, teams, ofFile := newFakeChat(t, false), newFakeChat(t, false), newFakeChat(t, false)
			useChats(t, lark, teams)
			useHookStore(t)
			settings := useSavedSettings(t)
			if c.inFile {
				config.GetConfig().Alert.MSTeams = settings.teams
				config.GetConfig().Alert.MSTeams.PowerAutomateURL = ofFile.url
			}
			alertSends.tendEvery = time.Hour // the test does it
			t.Cleanup(func() {               // nothing is left waiting when the test fails
				settings.known.Store(true)
				alertSends.addMissing()
			})
			results := useResults(t)
			answerWithin = hangGuard
			d := alertSends.activeOf(IngestIncident("", &map[string]interface{}{"title": "alert"}).IncidentID)
			eventually(t, "the known channels are done", func() bool {
				d.mu.Lock()
				defer d.mu.Unlock()
				return d.onlyMissesChannelsLocked()
			})
			alertSends.addMissing()
			d.mu.Lock()
			waits := d.onResult != nil
			d.mu.Unlock()
			if !waits || resultsToGive() != 0 || len(results) != 0 {
				t.Fatal("a result is reported while channels may be missing")
			}
			if c.tooLate {
				d.mu.Lock()
				d.missingSince = d.missingSince.Add(-resumeWithin)
				d.mu.Unlock()
			} else {
				settings.known.Store(true)
			}
			alertSends.addMissing()
			if got := nextResult(t, results); got.Delivered != c.want.Delivered || got.Partly != c.want.Partly {
				t.Fatalf("the result is %+v, want %+v", got, c.want)
			}
			wantTeams, wantFile := 0, 0
			if c.inFile {
				wantFile = 1
			} else if !c.tooLate {
				wantTeams = 1
			}
			if lark.got("alert") != 1 || teams.got("alert") != wantTeams || ofFile.got("alert") != wantFile {
				t.Errorf("Lark got %d, Teams %d and the place in the file %d", lark.got("alert"), teams.got("alert"), ofFile.got("alert"))
			}
		})
	}
}

// A channel reads a whole alert, ends the connection without an answer and can't
// be reached any more. The alert may have arrived, so no repeat of the request
// may hide that. Go makes one by itself on a connection that was used before,
// when the request has a key, as those of a detection have.
func TestOnResult_NoAnswerOnAUsedConnection(t *testing.T) {
	for _, channel := range []string{"lark", "msteams"} {
		t.Run(channel, func(t *testing.T) {
			useChats(t, nil, nil)
			useHookStore(t)
			results := useResults(t)
			var asked, withKey atomic.Int32
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Header.Get("Idempotency-Key") != "" {
					withKey.Add(1)
				}
				if asked.Add(1) > 1 {
					_ = listener.Close()
					panic(http.ErrAbortHandler)
				}
			})}}
			server.Start()
			t.Cleanup(server.Close)
			template := filepath.Join(t.TempDir(), "alert.tmpl")
			if err := os.WriteFile(template, []byte("{{.title}}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if channel == "lark" {
				config.GetConfig().Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: server.URL, TemplatePath: template}
			} else {
				config.GetConfig().Alert.MSTeams = config.MSTeamsConfig{Enable: true, PowerAutomateURL: server.URL, TemplatePath: template}
			}
			find := func(sequence int64) EmitResult {
				episode := &storage.DetectionEpisodeDecision{EpisodeID: "episode", NotificationClaimed: true, NotificationSequence: sequence}
				createIncident("", &map[string]interface{}{"title": "watched"}, incidentCreateOptions{SkipOnCall: true, Detection: episode})
				return nextResult(t, results)
			}
			if got := find(1); !got.Delivered {
				t.Fatalf("the first result is %+v", got)
			}
			if got := find(2); got.Delivered || !got.Partly || asked.Load() != 2 || withKey.Load() != 2 {
				t.Fatalf("the result is %+v after %d requests, %d with a key, want partly after 2", got, asked.Load(), withKey.Load())
			}
		})
	}
}

// An address that sends Versus on to another one may lose the alert on the way,
// whatever the other one says. Only a redirect that repeats the alert is followed.
func TestOnResult_OfAnAddressThatRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, reachable := range []bool{true, false} {
			for _, channel := range []string{"lark", "msteams"} {
				repeats := status >= 307
				if repeats && !reachable {
					continue
				}
				t.Run(fmt.Sprintf("%s %d, the next answers %t", channel, status, reachable), func(t *testing.T) {
					useChats(t, nil, nil)
					useHookStore(t)
					results := useResults(t)
					var posts, others, arrived atomic.Int32
					count := func(r *http.Request) {
						if r.Method == http.MethodPost {
							posts.Add(1)
						} else {
							others.Add(1)
						}
					}
					next := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
						count(r)
						if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "watched") {
							arrived.Add(1)
						}
					}))
					t.Cleanup(next.Close)
					if !reachable {
						next.Close()
					}
					first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						count(r)
						_, _ = io.Copy(io.Discard, r.Body)
						http.Redirect(w, r, next.URL, status)
					}))
					t.Cleanup(first.Close)
					template := filepath.Join(t.TempDir(), "alert.tmpl")
					if err := os.WriteFile(template, []byte("{{.title}}"), 0o600); err != nil {
						t.Fatal(err)
					}
					if channel == "lark" {
						config.GetConfig().Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: first.URL, TemplatePath: template}
					} else {
						config.GetConfig().Alert.MSTeams = config.MSTeamsConfig{Enable: true, PowerAutomateURL: first.URL, TemplatePath: template}
					}
					IngestIncident("", &map[string]interface{}{"title": "watched"})
					wantPosts, wantArrived := int32(1), int32(0)
					if repeats {
						wantPosts, wantArrived = 2, 1
					}
					if got := nextResult(t, results); got.Delivered != repeats || got.Partly == repeats {
						t.Errorf("the result is %+v, want delivered %t", got, repeats)
					}
					if posts.Load() != wantPosts || others.Load() != 0 || arrived.Load() != wantArrived {
						t.Errorf("%d POST, %d others, %d alerts at the next address, want %d, 0 and %d", posts.Load(), others.Load(), arrived.Load(), wantPosts, wantArrived)
					}
				})
			}
		}
	}
}

// Callbacks that hang or panic hold up no alert and not the storing of its
// result.
func TestOnResult_CannotHurtDelivery(t *testing.T) {
	for name, callback := range map[string]func(hold chan struct{}){
		"hangs":  func(hold chan struct{}) { <-hold },
		"panics": func(chan struct{}) { panic("boom") },
	} {
		t.Run(name, func(t *testing.T) {
			chat := newFakeChat(t, false)
			useChats(t, chat, nil)
			saved := useHookStore(t)
			hold := make(chan struct{})
			t.Cleanup(func() { close(hold) })
			SetEmitInterceptor(func(map[string]interface{}, string) EmitDecision {
				return EmitDecision{OnResult: func(EmitResult) { callback(hold) }}
			})
			t.Cleanup(func() { SetEmitInterceptor(nil) })
			const count = 3 * maxResultCalls
			IngestIncidents("", alertsNamed("watched", count), nil, nil)
			eventually(t, "every result is stored", func() bool { return statusCounts(t, saved.Provider)["sent"] == count })
		})
	}
}

// Results that wait are bounded, and the next ones are given again once there
// is room.
func TestOnResult_WaitingOnesAreBounded(t *testing.T) {
	var results emitResults
	hold, began, done := make(chan struct{}), make(chan struct{}, maxResultCalls), make(chan struct{}, 2*maxResultsWaiting)
	for range maxResultCalls {
		results.add(func() { began <- struct{}{}; <-hold })
	}
	for range maxResultCalls {
		<-began
	}
	for range maxResultsWaiting + 5 {
		results.add(func() { done <- struct{}{} })
	}
	close(hold)
	idle := func() bool {
		results.mu.Lock()
		defer results.mu.Unlock()
		return results.calls == 0
	}
	eventually(t, "all have run", idle)
	if len(done) != maxResultsWaiting {
		t.Fatalf("%d results were given, want %d", len(done), maxResultsWaiting)
	}
	results.add(func() { done <- struct{}{} })
	eventually(t, "the next has run", func() bool { return len(done) == maxResultsWaiting+1 })
}

// An alert that another process has now is not reported here.
func TestOnResult_NotForAnAlertThatWasTakenOver(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	d := missingAlerts(t, saved, 1)[0]
	d.onResult = func(EmitResult) { t.Error("a result is reported") }
	d.lost()
	if d.onResult != nil {
		t.Error("the callback is kept")
	}
	if resultsToGive() != 0 {
		t.Error("a result waits to be reported")
	}
}

// resultsToGive counts the results that wait or are being given.
func resultsToGive() int {
	alertSends.results.mu.Lock()
	defer alertSends.results.mu.Unlock()
	return len(alertSends.results.waiting) + alertSends.results.calls
}
