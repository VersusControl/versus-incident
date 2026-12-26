package common

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/aws/smithy-go"
)

// answering is a service that gives every request the same answer.
func answering(t *testing.T, status int, retryAfter, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// Every service that asks for a pause gets one, in whatever way it asks.
func TestEveryChannelReportsARateLimit(t *testing.T) {
	for _, test := range []struct {
		channel          string
		status           int
		retryAfter, body string
		want             time.Duration
	}{
		{"slack", 429, "7", ``, 7 * time.Second},
		{"telegram", 429, "", `{"ok":false,"parameters":{"retry_after":9}}`, 9 * time.Second},
		{"telegram", 429, "7", `{"ok":false}`, 7 * time.Second},
		{"viber", 429, "7", ``, 7 * time.Second},
		{"viber", 200, "", `{"status":12,"status_message":"tooManyRequests"}`, 0},
		{"msteams", 429, "7", ``, 7 * time.Second},
		{"lark", 429, "7", ``, 7 * time.Second},
		{"lark", 200, "", `{"code":11232,"msg":"frequency limited"}`, 0},
		{"lark", 200, "", `{"code":9499,"msg":"too many request"}`, 0},
	} {
		server := answering(t, test.status, test.retryAfter, test.body)
		err := channelsTo(t, t.Context(), server.URL, time.Minute)[test.channel].SendAlert(alertFor())
		var limited *core.RateLimitError
		if !errors.As(err, &limited) || limited.After != test.want {
			t.Errorf("%s with %d %q: %v, want a pause of %s", test.channel, test.status, test.body, err, test.want)
		}
	}
	for _, provider := range map[string]func(url string) core.OnCallProvider{
		"servicenow": func(url string) core.OnCallProvider { return NewServiceNowProvider(url, "u", "p", "") },
		"incident_io": func(url string) core.OnCallProvider {
			p := NewIncidentioProvider("key", "source")
			p.baseURL = url
			return p
		},
		"pagerduty": func(url string) core.OnCallProvider {
			p := NewPagerDutyProvider("key")
			redirectTo(p.httpClient, url)
			return p
		},
	} {
		p := provider(answering(t, 429, "7", ``).URL)
		var limited *core.RateLimitError
		if err := p.TriggerOnCall(t.Context(), "inc", nil); !errors.As(err, &limited) || limited.After != 7*time.Second {
			t.Errorf("%T: %v, want a pause of 7s", p, err)
		}
	}
	var limited *core.RateLimitError
	if err := awsError(fmt.Errorf("page: %w", &smithy.GenericAPIError{Code: "ThrottlingException"})); !errors.As(err, &limited) {
		t.Errorf("AWS throttling: %v", err)
	}
	if err := awsError(&smithy.GenericAPIError{Code: "ValidationException"}); errors.As(err, &limited) {
		t.Errorf("AWS refusal: %v", err)
	}
}

// Lark and Viber refuse a message with status 200.
func TestRefusalWithASuccessStatusIsAFailure(t *testing.T) {
	for channel, body := range map[string]string{"lark": `{"code":19001,"msg":"param invalid"}`, "viber": `{"status":6,"status_message":"notSubscribed"}`} {
		server := answering(t, 200, "", body)
		var limited *core.RateLimitError
		if err := channelsTo(t, t.Context(), server.URL, time.Minute)[channel].SendAlert(alertFor()); err == nil || errors.As(err, &limited) {
			t.Errorf("%s: %v, want a refusal", channel, err)
		}
	}
	for channel, body := range map[string]string{"lark": `{"code":0}`, "viber": `{"status":0}`, "msteams": `1`} {
		server := answering(t, 200, "", body)
		if err := channelsTo(t, t.Context(), server.URL, time.Minute)[channel].SendAlert(alertFor()); err != nil {
			t.Errorf("%s: %v, want a success", channel, err)
		}
	}
}

// A service that failed may have the message all the same. One that refused it
// does not.
func TestEveryChannelReportsAnUnclearFailure(t *testing.T) {
	for _, test := range []struct {
		channel string
		status  int
		body    string
		unclear bool
	}{
		{"slack", 502, "bad gateway", true},
		{"slack", 200, "<html>", true},
		{"slack", 200, `{"ok":false,"error":"internal_error"}`, true},
		{"slack", 200, `{"ok":false,"error":"channel_not_found"}`, false},
		{"slack", 403, "", false},
		{"telegram", 502, "", true},
		{"telegram", 403, "", false},
		{"viber", 502, "", true},
		{"viber", 200, `{"status":6}`, false},
		{"lark", 502, "", true},
		{"lark", 200, `{"code":19001}`, false},
		{"msteams", 502, "", true},
		{"msteams", 403, "", false},
	} {
		server := answering(t, test.status, "", test.body)
		err := channelsTo(t, t.Context(), server.URL, time.Minute)[test.channel].SendAlert(alertFor())
		var unclear *core.UnclearError
		if err == nil || errors.As(err, &unclear) != test.unclear {
			t.Errorf("%s with %d %s: %v, want unclear %t", test.channel, test.status, test.body, err, test.unclear)
		}
	}
	for text, want := range map[string]bool{"HTTP error 504": true, "HTTP error 403": false, "an unknown error": true} {
		resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("message delivery failed with " + text))}
		var unclear *core.UnclearError
		if err := msteamsError(resp, true); err == nil || errors.As(err, &unclear) != want {
			t.Errorf("a connector that answers %s: %v, want unclear %t", text, err, want)
		}
	}
}

// A success counts when the whole answer was read and is none that a proxy or a
// login page gives. Receivers that people write themselves answer with anything.
func TestSuccessStatusWithoutAnAnswerOfTheChannel(t *testing.T) {
	const cut, page = "ended too early", "A web page came back"
	long := `{"code":0,"status":0,"msg":"` + strings.Repeat("x", 2*maxReplyBytes) + `"}`
	for name, test := range map[string]struct {
		body    string
		missing int // bytes that are announced and never sent
		want    string
	}{
		"cut code":           {`{"code":19`, 0, cut},
		"cut status":         {`{"status":6,"status_mess`, 0, cut},
		"cut list":           {`["a",`, 0, cut},
		"connection ended":   {`{"code":0`, 10, cut},
		"nothing arrived":    {"", 10, cut},
		"text ended":         {"ok", 10, cut},
		"page":               {"<!DOCTYPE html>\n<html><body>Sign in</body></html>", 0, page},
		"page after a note":  {"\uFEFF <?xml version=\"1.0\"?><!-- login --><HTML lang=en></HTML>", 0, page},
		"no doctype":         {"<html><body>Sign in</body></html>", 0, page},
		"empty":              {"", 0, ""},
		"plain text":         {"ok", 0, ""},
		"text with a brace":  {"{taken}", 0, ""},
		"text with a tag":    {"<b>taken</b>", 0, ""},
		"JSON":               {`{"code":0,"status":0}`, 0, ""},
		"long JSON":          {long, 0, ""},
		"JSON we do not end": {`{"code":0,"status":0,"msg":"` + strings.Repeat("x", 2*maxAnswerBytes) + `"}`, 0, ""},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", strconv.Itoa(len(test.body)+test.missing))
			_, _ = io.WriteString(w, test.body)
		}))
		t.Cleanup(server.Close)
		channels := channelsTo(t, t.Context(), server.URL, time.Minute)
		for _, channel := range []string{"lark", "viber", "msteams"} {
			err := channels[channel].SendAlert(alertFor())
			var unclear *core.UnclearError
			if test.want == "" && err != nil || test.want != "" && (!errors.As(err, &unclear) || !strings.Contains(err.Error(), test.want)) {
				t.Errorf("%s, %s: %v, want %q", channel, name, err, test.want)
			}
		}
	}
	// A refusal in a long answer is found, and its error stays short.
	refusal := `{"msg":"` + strings.Repeat("x", 2*maxReplyBytes) + `","code":19001,"status":6}`
	server := answering(t, 200, "", refusal)
	for _, channel := range []string{"lark", "viber"} {
		err := channelsTo(t, t.Context(), server.URL, time.Minute)[channel].SendAlert(alertFor())
		var unclear *core.UnclearError
		if err == nil || errors.As(err, &unclear) || len(err.Error()) > maxReplyBytes+256 {
			t.Errorf("%s takes a long refusal for %v", channel, err)
		}
	}
}

// A redirect that drops the alert is not followed, and what the next page says
// counts for nothing. One that repeats the alert is followed, up to a limit.
func TestRedirectsOfAlerts(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		repeats := status >= 307
		for channel, advice := range map[string]string{"lark": "Set the new address", "msteams": "Set the new address", "viber": "Check whether a proxy", "telegram": "Check whether a proxy"} {
			var mu sync.Mutex
			var bodies []string
			endless := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				defer mu.Unlock()
				bodies = append(bodies, r.Method+" "+string(body))
				if endless || !strings.HasPrefix(r.URL.Path, "/next") {
					http.Redirect(w, r, "/next?token="+secret, status)
					return
				}
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			t.Cleanup(server.Close)
			provider := channelsTo(t, t.Context(), server.URL, time.Minute)[channel]
			err := provider.SendAlert(alertFor())
			if repeats {
				if err != nil || len(bodies) != 2 || bodies[0] != bodies[1] || !strings.HasPrefix(bodies[0], "POST ") || !strings.Contains(bodies[0], "HighErrorRate") {
					t.Errorf("%s with %d: %v after %q, want the same alert twice", channel, status, err, bodies)
				}
				bodies, endless = nil, true
				err = provider.SendAlert(alertFor())
				if len(bodies) != maxAlertRedirects {
					t.Errorf("%s with %d without an end: %d requests, want %d", channel, status, len(bodies), maxAlertRedirects)
				}
				bodies = bodies[:1]
			}
			var unclear *core.UnclearError
			if !errors.As(err, &unclear) || !strings.Contains(err.Error(), advice) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "/next") || strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("%s with %d: %v, want %q and no address", channel, status, err, advice)
			}
			if len(bodies) != 1 || !strings.HasPrefix(bodies[0], "POST ") {
				t.Errorf("%s with %d: the requests are %q, want only POST", channel, status, bodies)
			}
		}
	}
	// The clients of on-call come from the same place and are as before.
	if utils.CreateHTTPClient(config.ProxyConfig{}, false).CheckRedirect != nil {
		t.Error("every client has the rule for alerts")
	}
}

// Telegram has the alert only when its answer says so, because nobody else can
// answer at its address but a proxy. A refusal counts as one whatever its status.
func TestTelegramAnswerWithASuccessStatus(t *testing.T) {
	const cut, page, other = "ended too early", "A web page came back", "Something else came back"
	fill := strings.Repeat("x", 2*maxAnswerBytes)
	for name, test := range map[string]struct {
		body    string
		missing int    // bytes that are announced and never sent
		unclear string // empty for an answer that is clear
		refused string
		pause   time.Duration // minus one when none is asked for
		plain   bool          // sent again without formatting
	}{
		"taken":                {body: `{"ok":true,"result":{"message_id":1}}`, pause: -1},
		"taken, long":          {body: `{"ok":true,"result":{"text":"` + fill + `"}}`, pause: -1},
		"refused":              {body: `{"ok":false,"error_code":403,"description":"bot was blocked"}`, refused: "code 403", pause: -1},
		"refused, no code":     {body: `{"ok":false}`, refused: "code 400", pause: -1},
		"refused, long":        {body: `{"ok":false,"error_code":403,"description":"` + fill + `"}`, refused: "code 400", pause: -1},
		"refused for its form": {body: `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`, refused: "can't parse", pause: -1, plain: true},
		"pause":                {body: `{"ok":false,"error_code":429,"parameters":{"retry_after":9}}`, refused: "code 429", pause: 9 * time.Second},
		"pause without a time": {body: `{"ok":false,"error_code":429}`, refused: "code 429", pause: 0},
		"Telegram failed":      {body: `{"ok":false,"error_code":502}`, unclear: "code 502", pause: -1},
		"cut":                  {body: `{"ok":true,"result":{"mess`, unclear: cut, pause: -1},
		"cut refusal":          {body: `{"ok":fal`, unclear: cut, pause: -1},
		"connection ended":     {body: `{"ok":true}`, missing: 10, unclear: cut, pause: -1},
		"page":                 {body: "<!DOCTYPE html><html><body>Sign in</body></html>", unclear: page, pause: -1},
		"empty":                {unclear: other, pause: -1},
		"plain text":           {body: "ok", unclear: other, pause: -1},
		"other JSON":           {body: `{"status":"ok"}`, unclear: other, pause: -1},
		"other long JSON":      {body: `["` + fill + `"]`, unclear: other, pause: -1},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Length", strconv.Itoa(len(test.body)+test.missing))
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(server.Close)
			telegram := channelsTo(t, t.Context(), server.URL, time.Minute)["telegram"]
			check := func(what string, err error) {
				want := cmp.Or(test.unclear, test.refused)
				if (err == nil) != (want == "") || err != nil && (!strings.Contains(err.Error(), want) || len(err.Error()) > maxReplyBytes+256) {
					t.Errorf("%s: %v, want %q", what, err, want)
				}
				var unclear *core.UnclearError
				if errors.As(err, &unclear) != (test.unclear != "") {
					t.Errorf("%s: %v, want unclear %t", what, err, test.unclear != "")
				}
				var limited *core.RateLimitError
				if errors.As(err, &limited) != (test.pause >= 0) || limited != nil && limited.After != test.pause {
					t.Errorf("%s: %v, want a pause of %s", what, err, test.pause)
				}
			}
			check("alert", telegram.SendAlert(alertFor()))
			wantAsked := int32(1)
			if test.plain {
				wantAsked = 2
			}
			if asked.Load() != wantAsked {
				t.Errorf("%d requests, want %d", asked.Load(), wantAsked)
			}
			check("image", telegram.(core.AttachmentSender).SendAttachment(alertFor(), core.Attachment{Filename: "report.png", Data: []byte("image")}))
		})
	}
}

// An answer that never ends is told as one that did not come in time.
func TestAnswerThatNeverEnds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	for _, channel := range []string{"lark", "viber", "msteams", "telegram"} {
		err := channelsTo(t, t.Context(), server.URL, 100*time.Millisecond)[channel].SendAlert(alertFor())
		var timeout *core.SendTimeoutError
		var unclear *core.UnclearError
		if !errors.As(err, &timeout) || !errors.As(err, &unclear) {
			t.Errorf("%s: %v, want a time limit", channel, err)
		}
	}
}

// One channel with incomplete settings says so and keeps the others going.
func TestIncompleteChannelFailsAlone(t *testing.T) {
	factory := NewAlertProviderFactory(&config.Config{Alert: config.AlertConfig{
		Slack: config.SlackConfig{Enable: true, Token: "token"},
		Viber: config.ViberConfig{Enable: true, BotToken: "token", APIType: "Bot", ChannelID: "c", TemplatePath: "x"},
		Lark:  config.LarkConfig{Enable: true, WebhookURL: "https://example.invalid", TemplatePath: "x"},
	}})
	factory.SetContext(t.Context())
	providers := factory.AllProviders()
	if len(providers) != 3 || providers[0].Name() != "slack" || providers[1].Name() != "viber" || providers[2].Name() != "lark" {
		t.Fatalf("providers = %v, want all three", providers)
	}
	for _, provider := range providers[:2] {
		if err := provider.SendAlert(alertFor()); err != errIncompleteChannel {
			t.Errorf("%s: %v, want that its settings are incomplete", provider.Name(), err)
		}
	}
	if _, ok := providers[2].(*LarkProvider); !ok {
		t.Errorf("the complete channel is %T", providers[2])
	}
}

// smtpTo talks to a mail server that answers each command as reply says.
func smtpTo(t *testing.T, reply func(command string) string) *smtp.Client {
	t.Helper()
	ours, theirs := net.Pipe()
	t.Cleanup(func() { _, _ = ours.Close(), theirs.Close() })
	go func() {
		lines := bufio.NewReader(theirs)
		fmt.Fprint(theirs, "220 ready\r\n")
		inData := false
		for {
			line, err := lines.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			answer := ""
			switch {
			case inData && line != ".":
				continue
			case inData:
				inData, answer = false, "250 taken"
			case strings.HasPrefix(line, "EHLO"):
				answer = "250-server\r\n250 AUTH PLAIN"
			case strings.HasPrefix(line, "AUTH"):
				answer = "235 welcome"
			case line == "DATA":
				inData, answer = true, "354 go on"
			default:
				answer = "250 fine"
			}
			if own := reply(line); own == "hang up" {
				_ = theirs.Close()
				return
			} else if own != "" {
				answer = own
			}
			fmt.Fprint(theirs, answer+"\r\n")
		}
	}()
	client, err := smtp.NewClient(ours, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// Once the server took the mail it is sent, and one refused address does not
// stop the others. No error names an address; the log does.
func TestEmailAfterARefusedRecipient(t *testing.T) {
	provider := &EmailProvider{smtpHost: "127.0.0.1", username: "u@example.invalid", password: "p"}
	to := []string{"first@example.invalid", "second@example.invalid"}
	for name, test := range map[string]struct {
		reply    func(command string) string
		want     string
		limited  bool
		unclear  bool // some people may have the mail
		accepted int
	}{
		"all taken": {reply: func(string) string { return "" }, accepted: 1},
		"connection lost after the mail": {accepted: 1, reply: func(command string) string {
			if command == "QUIT" {
				return "hang up"
			}
			return ""
		}},
		"no answer to the mail": {want: "EOF", unclear: true, accepted: 1, reply: func(command string) string {
			if command == "." {
				return "hang up"
			}
			return ""
		}},
		"one refused": {want: "refused 1 of 2 recipients", unclear: true, accepted: 1, reply: func(command string) string {
			if strings.Contains(command, "first@") {
				return "550 no first@example.invalid here"
			}
			return ""
		}},
		"all refused": {want: "code 550", reply: func(command string) string {
			if strings.HasPrefix(command, "RCPT") {
				return "550 no such user " + command
			}
			return ""
		}},
		"later": {want: "code 451", limited: true, reply: func(command string) string {
			if strings.HasPrefix(command, "MAIL") {
				return "451 try later " + command
			}
			return ""
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mailWarnings.Forget(to[0]) // else a repeated line waits for its time
			var out bytes.Buffer
			log.SetOutput(&out)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			accepted := 0
			err := provider.mail(smtpTo(t, func(command string) string {
				if command == "." {
					accepted++
				}
				return test.reply(command)
			}), []byte("Subject: x\r\n\r\nhello\r\n"), to)
			var limited *core.RateLimitError
			var unclear *core.UnclearError
			if (err == nil) != (test.want == "") || err != nil && (!strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "@")) || errors.As(err, &limited) != test.limited || errors.As(err, &unclear) != test.unclear {
				t.Errorf("err = %v", err)
			}
			if accepted != test.accepted {
				t.Errorf("the server took %d mails, want %d", accepted, test.accepted)
			}
			if name == "one refused" && !strings.Contains(out.String(), "first@example.invalid") {
				t.Errorf("the log does not name the refused address: %s", out.String())
			}
		})
	}
}

// Requests can pick any address, so the refused ones that are remembered have a
// limit.
func TestRefusedRecipientsAreBounded(t *testing.T) {
	mailWarnings = logging.Throttle{}
	log.SetOutput(io.Discard)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		mailWarnings = logging.Throttle{}
	})
	recipients := make([]string, maxMailWarnings+50)
	for i := range recipients {
		recipients[i] = fmt.Sprintf("user%d@example.com", i)
	}
	client := smtpTo(t, func(command string) string {
		if strings.HasPrefix(command, "RCPT") {
			return "550 no such user"
		}
		return ""
	})
	if err := client.Mail("from@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := addRecipients(client, recipients); err == nil {
		t.Error("every recipient was refused, and there is no error")
	}
	if kept := mailWarnings.Len(); kept != maxMailWarnings+1 {
		t.Errorf("%d are remembered, want %d and one for all others", kept, maxMailWarnings)
	}
}
