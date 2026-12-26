package common

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssmincidents"
	"github.com/slack-go/slack"
)

const (
	testSendLimit = 50 * time.Millisecond
	// hangGuard only ends a test whose send never returns.
	hangGuard = time.Minute
	secret    = "SECRETTOKEN"
)

func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(hangGuard):
		t.Fatalf("%s never happened", what)
		panic("unreachable")
	}
}

// silentServer accepts connections, runs talk on each and then says nothing
// more. closed receives one value when a client closes its connection.
type silentServer struct {
	host, port string
	closed     chan struct{}
}

func newSilentServer(t *testing.T, talk func(net.Conn)) *silentServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	s := &silentServer{host: host, port: port, closed: make(chan struct{}, 16)}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if talk != nil {
					talk(conn)
				}
				_, _ = io.Copy(io.Discard, conn)
				s.closed <- struct{}{}
			}()
		}
	}()
	return s
}

func (s *silentServer) url() string { return "http://" + net.JoinHostPort(s.host, s.port) }

// redirect sends every request of a client to one test server, for providers
// whose API address is fixed.
type redirect struct {
	base http.RoundTripper
	host string
}

func redirectTo(client *http.Client, serverURL string) {
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = redirect{base, strings.TrimPrefix(serverURL, "http://")}
}

func (r redirect) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.URL.Scheme, request.URL.Host = "http", r.host
	return r.base.RoundTrip(request)
}

// channelsTo builds every alert channel through the factory and points it at
// one server.
func channelsTo(t *testing.T, ctx context.Context, serverURL string, limit time.Duration) map[string]core.AlertProvider {
	t.Helper()
	template := filepath.Join(t.TempDir(), "alert.tmpl")
	if err := os.WriteFile(template, []byte(`{{.title}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(serverURL, "http://"))
	factory := NewAlertProviderFactory(&config.Config{Alert: config.AlertConfig{
		SendTimeout: limit,
		Slack:       config.SlackConfig{Enable: true, Token: secret, ChannelID: "C1", TemplatePath: template},
		Telegram:    config.TelegramConfig{Enable: true, BotToken: secret, ChatID: "1", TemplatePath: template},
		Viber:       config.ViberConfig{Enable: true, BotToken: secret, APIType: "channel", ChannelID: secret, TemplatePath: template},
		Email:       config.EmailConfig{Enable: true, SMTPHost: host, SMTPPort: port, Username: "u", Password: secret, To: "a@example.invalid", TemplatePath: template},
		MSTeams:     config.MSTeamsConfig{Enable: true, PowerAutomateURL: serverURL + "/hook?sig=" + secret, TemplatePath: template},
		Lark:        config.LarkConfig{Enable: true, WebhookURL: serverURL + "/hook/" + secret, TemplatePath: template},
	}})
	factory.SetContext(ctx)
	providers, err := factory.CreateProviders()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]core.AlertProvider{}
	for _, provider := range providers {
		switch p := provider.(type) {
		case *SlackProvider:
			p.client = slack.New(secret, slack.OptionAPIURL(serverURL+"/"), slack.OptionHTTPClient(slackHTTPClient()))
		case *TelegramProvider:
			redirectTo(p.client, serverURL)
		case *ViberProvider:
			redirectTo(p.client, serverURL)
		}
		byName[provider.Name()] = provider
	}
	if len(byName) != 6 {
		t.Fatalf("built %d channels, want 6", len(byName))
	}
	return byName
}

func alertFor() *m.Incident {
	content := map[string]interface{}{"title": "HighErrorRate"}
	return &m.Incident{ID: "incident", Content: &content}
}

func sendResult(t *testing.T, send func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- send() }()
	return await(t, done, "the send's return")
}

func requireTimeout(t *testing.T, err error, limit time.Duration) {
	t.Helper()
	var timeout *core.SendTimeoutError
	if !errors.As(err, &timeout) || timeout.Limit != limit {
		t.Fatalf("err = %v, want the send limit of %s", err, limit)
	}
	requireNoAddress(t, err)
}

func requireNoAddress(t *testing.T, err error) {
	t.Helper()
	for _, leak := range []string{secret, "http://", "https://", "/hook"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error text holds %q: %v", leak, err)
		}
	}
}

// A channel that accepts the connection and never answers ends at the send
// limit, says so without its URL, and leaves no open connection behind.
func TestEveryChannelEndsAtTheSendLimit(t *testing.T) {
	for _, name := range []string{"slack", "telegram", "viber", "email", "msteams", "lark"} {
		t.Run(name, func(t *testing.T) {
			server := newSilentServer(t, nil)
			channel := channelsTo(t, t.Context(), server.url(), testSendLimit)[name]
			err := sendResult(t, func() error { return channel.SendAlert(alertFor()) })
			requireTimeout(t, err, testSendLimit)
			await(t, server.closed, "the client closing its connection")
		})
	}
}

// The text and image paths of the incident report are limited as well.
func TestReportTextEndsAtTheSendLimit(t *testing.T) {
	for _, name := range []string{"viber", "msteams", "lark"} {
		t.Run(name, func(t *testing.T) {
			server := newSilentServer(t, nil)
			channel := channelsTo(t, t.Context(), server.url(), testSendLimit)[name].(core.TextSender)
			requireTimeout(t, sendResult(t, func() error { return channel.SendText(alertFor(), "report") }), testSendLimit)
		})
	}
}

// An upload has a longer limit of its own, and the caller's shorter deadline
// still ends it.
func TestReportUploadEndsAtTheCallersDeadline(t *testing.T) {
	for _, name := range []string{"slack", "telegram", "email"} {
		t.Run(name, func(t *testing.T) {
			server := newSilentServer(t, nil)
			ctx, cancel := context.WithTimeout(t.Context(), testSendLimit)
			defer cancel()
			channel := channelsTo(t, ctx, server.url(), config.DefaultSendTimeout)[name].(core.AttachmentSender)
			err := sendResult(t, func() error { return channel.SendAttachment(alertFor(), pngAttachment()) })
			var limit *core.SendTimeoutError
			if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &limit) {
				t.Fatalf("err = %v, want the caller's own deadline", err)
			}
			requireNoAddress(t, err)
		})
	}
}

// A channel built without the factory gets the default limit.
func TestChannelWithoutAFactoryHasALimit(t *testing.T) {
	provider := NewMSTeamsProvider(config.MSTeamsConfig{})
	if got := provider.SendLimit(); got != core.SendTime(config.DefaultSendTimeout) {
		t.Fatalf("limit = %s, want that of the default timeout", got)
	}
	ctx, cancel := provider.begin()
	defer cancel()
	if end, ok := ctx.Deadline(); !ok || time.Until(end) > config.DefaultSendTimeout {
		t.Fatalf("a send ends at %s", end)
	}
}

// A mail server may go silent at any step, not only before its greeting.
func TestEmailEndsAtTheSendLimitAtEveryStep(t *testing.T) {
	expect := func(conn net.Conn, reply string) {
		buffer := make([]byte, 1024)
		if _, err := conn.Read(buffer); err == nil {
			_, _ = io.WriteString(conn, reply)
		}
	}
	for name, talk := range map[string]func(net.Conn){
		"after the greeting": func(conn net.Conn) { _, _ = io.WriteString(conn, "220 mail\r\n") },
		"in the TLS handshake": func(conn net.Conn) {
			_, _ = io.WriteString(conn, "220 mail\r\n")
			expect(conn, "250-mail\r\n250 STARTTLS\r\n")
			expect(conn, "220 go ahead\r\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newSilentServer(t, talk)
			channel := channelsTo(t, t.Context(), server.url(), testSendLimit)["email"]
			requireTimeout(t, sendResult(t, func() error { return channel.SendAlert(alertFor()) }), testSendLimit)
			await(t, server.closed, "the client closing its connection")
		})
	}
}

// Every on-call provider ends at the deadline of the context it is given.
func TestEveryOnCallProviderEndsAtTheDeadline(t *testing.T) {
	for name, build := range map[string]func(serverURL string) core.OnCallProvider{
		"pagerduty": func(serverURL string) core.OnCallProvider {
			p := NewPagerDutyProvider(secret)
			redirectTo(p.httpClient, serverURL)
			return p
		},
		"servicenow": func(serverURL string) core.OnCallProvider {
			return NewServiceNowProvider(serverURL, "u", secret, "")
		},
		"incident_io": func(serverURL string) core.OnCallProvider {
			p := NewIncidentioProvider(secret, "source")
			p.baseURL = serverURL
			return p
		},
		"aws_incident_manager": func(serverURL string) core.OnCallProvider {
			return NewAwsIncidentManagerProvider(ssmincidents.New(ssmincidents.Options{
				Region: "us-east-1", BaseEndpoint: aws.String(serverURL),
				Credentials: credentials.NewStaticCredentialsProvider("id", secret, ""),
			}), "arn:aws:ssm-incidents::111111111111:response-plan/test")
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newSilentServer(t, nil)
			provider := build(server.url())
			ctx, cancel := core.SendContext(t.Context(), testSendLimit)
			defer cancel()
			err := sendResult(t, func() error { return provider.TriggerOnCall(ctx, "incident", nil) })
			requireTimeout(t, core.SendError(ctx, err), testSendLimit)
			await(t, server.closed, "the client closing its connection")
		})
	}
}

func TestSNSSubscriptionEndsAtItsDeadline(t *testing.T) {
	server := newSilentServer(t, nil)
	t.Setenv("AWS_ENDPOINT_URL", server.url())
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "key")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	previous := subscribeTimeout
	subscribeTimeout = testSendLimit
	t.Cleanup(func() { subscribeTimeout = previous })
	listener := NewSNSListener(config.SNSConfig{TopicARN: "arn:aws:sns:us-east-1:111111111111:topic"}, "https://versus.invalid/sns", true)
	if err := sendResult(t, func() error { return listener.StartListening(nil) }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
}

// endless answers with status and then sends start and filler for as long as
// the client reads.
func endless(t *testing.T, status int, start string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, start)
		filler := strings.Repeat("x", 32<<10)
		for {
			if _, err := io.WriteString(w, filler); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// A refusal quotes only the start of the answer, however long it is.
func TestChannelReadsABoundedReply(t *testing.T) {
	for _, name := range []string{"telegram", "viber", "msteams", "lark"} {
		t.Run(name, func(t *testing.T) {
			server := endless(t, http.StatusBadGateway, "")
			channel := channelsTo(t, t.Context(), server.URL, 30*time.Second)[name]
			err := sendResult(t, func() error { return channel.SendAlert(alertFor()) })
			if err == nil || !strings.Contains(err.Error(), "502") || len(err.Error()) > maxReplyBytes+256 {
				t.Fatalf("error of %d bytes, want the 502 status and at most %d bytes of the answer", len(err.Error()), maxReplyBytes)
			}
		})
	}
	t.Run("slack", func(t *testing.T) {
		server := endless(t, http.StatusOK, `{"ok":true,"error":"`)
		channel := channelsTo(t, t.Context(), server.URL, 30*time.Second)["slack"]
		if err := sendResult(t, func() error { return channel.SendAlert(alertFor()) }); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want the reply cut short", err)
		}
	})
	t.Run("email", func(t *testing.T) {
		server := newSilentServer(t, func(conn net.Conn) {
			filler := strings.Repeat("x", 32<<10)
			for {
				if _, err := io.WriteString(conn, filler); err != nil {
					return
				}
			}
		})
		channel := channelsTo(t, t.Context(), server.url(), 30*time.Second)["email"]
		if err := sendResult(t, func() error { return channel.SendAlert(alertFor()) }); err == nil || !strings.Contains(err.Error(), "sent more than") {
			t.Fatalf("err = %v, want the reply limit", err)
		}
	})
}

// The channels build a client per incident, so a finished send must close its
// connection instead of parking it.
func TestFinishedSendClosesItsConnection(t *testing.T) {
	closed := make(chan struct{}, 4)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	channel := channelsTo(t, t.Context(), server.URL, 30*time.Second)["lark"]
	if err := channel.SendAlert(alertFor()); err != nil {
		t.Fatal(err)
	}
	await(t, closed, "the connection closing")
}

// No value ends its header line, so an alert can't add headers to a mail.
func TestEmailHeadersAreOneLine(t *testing.T) {
	const evil = "x\r\nReply-To: a@example.invalid\nBcc: b@example.invalid\rCc: c@example.invalid"
	alert := NewEmailProvider(config.EmailConfig{Username: evil, To: evil, Subject: evil})
	for name, message := range map[string]string{
		"alert":  string(alert.alertMessage("body")),
		"report": string(buildReportMIME(evil, evil, evil, core.Attachment{MIME: evil, Filename: evil, Data: []byte("x")})),
	} {
		for _, line := range strings.FieldsFunc(message, func(r rune) bool { return r == '\r' || r == '\n' }) {
			for _, header := range []string{"Reply-To:", "Bcc:", "Cc:"} {
				if strings.HasPrefix(line, header) {
					t.Errorf("%s: an injected header line %q", name, line)
				}
			}
		}
	}
}

// The answer of a channel is cut between two characters, and what is no text in
// it is replaced.
func TestReplyText_IsValidText(t *testing.T) {
	for body, want := range map[string]string{
		strings.Repeat("x", maxReplyBytes-1) + "é": strings.Repeat("x", maxReplyBytes-1),
		"bad \xe9\x00 end":                         "bad \uFFFD\uFFFD end",
	} {
		if got := replyText(&http.Response{Body: io.NopCloser(strings.NewReader(body))}); got != want {
			t.Errorf("got %d bytes ending in %q, want %d", len(got), got[max(0, len(got)-20):], len(want))
		}
	}
}
