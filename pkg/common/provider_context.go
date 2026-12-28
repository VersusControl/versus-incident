package common

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

const (
	// maxReplyBytes is how much of a channel's refusal goes into the error.
	maxReplyBytes = 4 << 10
	// maxAnswerBytes is how much is read of an answer that can hold a refusal
	// although its status is a success.
	maxAnswerBytes = 64 << 10
	// maxSlackReplyBytes bounds a reply the Slack client parses. Slack echoes
	// the posted message, so it is far above the largest one Slack accepts.
	maxSlackReplyBytes = 1 << 20
	// maxSMTPReplyBytes bounds everything a mail server sends during one
	// delivery, TLS handshake included.
	maxSMTPReplyBytes = 1 << 20
	// uploadTimeout is the least time a report image upload gets: it is
	// larger than an alert and takes several requests on Slack.
	uploadTimeout = 30 * time.Second
)

// subscribeTimeout bounds loading the AWS config and subscribing the SNS
// endpoint at startup. Tests shorten it.
var subscribeTimeout = 30 * time.Second

// sendScope is the caller's context and the alert.send_timeout of one channel. The
// zero value is an unbounded caller and the default limit, so a provider built
// without a factory is limited too.
type sendScope struct {
	parent context.Context
	limit  time.Duration
	// publicHost is the address of Versus, for links to an incident.
	publicHost string
}

func (s *sendScope) setPublicHost(host string) { s.publicHost = host }

func (s *sendScope) bindSends(ctx context.Context, limit time.Duration) {
	s.parent, s.limit = ctx, limit
}

// timeout is the effective alert.send_timeout.
func (s *sendScope) timeout() time.Duration {
	if s.limit <= 0 {
		return config.DefaultSendTimeout
	}
	return s.limit
}

// SendLimit implements core.SendLimiter.
func (s *sendScope) SendLimit() time.Duration { return core.SendTime(s.timeout()) }

// lastMoment is when an alert that starts now has used up all its time. Nothing
// is sent after it, because the alert is then recorded as failed.
func (s *sendScope) lastMoment() time.Time { return time.Now().Add(s.SendLimit()) }

// begin starts one alert or text delivery: every request of it shares the
// returned deadline.
func (s *sendScope) begin() (context.Context, context.CancelFunc) {
	return core.SendContext(s.parent, s.timeout())
}

// beginBefore is begin for an alert that has time until last.
func (s *sendScope) beginBefore(last time.Time) (context.Context, context.CancelFunc) {
	whole, stop := context.WithDeadlineCause(cmp.Or(s.parent, context.Background()), last, &core.SendTimeoutError{Limit: s.SendLimit()})
	ctx, cancel := core.SendContext(whole, s.timeout())
	return ctx, func() { cancel(); stop() }
}

// beginUpload starts one report image delivery.
func (s *sendScope) beginUpload() (context.Context, context.CancelFunc) {
	return core.SendContext(s.parent, max(s.timeout(), uploadTimeout))
}

// maxAlertRedirects is how many requests one alert takes at most, as many as an HTTP client of Go follows by itself.
const maxAlertRedirects = 10

// withoutLosingAlerts lets a client of a channel follow only redirects that
// repeat the request with its body (307 and 308). After the others Go asks for the
// new page without the alert, and that page can answer with a success. A redirect
// that is not followed is the answer; see redirected.
func withoutLosingAlerts(client *http.Client) *http.Client {
	client.CheckRedirect = func(next *http.Request, before []*http.Request) error {
		if next.Method != before[0].Method || len(before) >= maxAlertRedirects {
			// Any other error would have the address in its text.
			return http.ErrUseLastResponse
		}
		return nil
	}
	return client
}

// replyText returns the start of a channel's answer for an error message.
func replyText(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes+1))
	return shownReply(string(body))
}

func shownReply(body string) string {
	return utils.ValidText(utils.FirstBytes(body, maxReplyBytes))
}

// limitedReplies caps the response bodies of a client library that reads them
// itself.
type limitedReplies struct {
	base  http.RoundTripper
	bytes int64
}

func (t limitedReplies) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return response, err
	}
	response.Body = limitedBody{io.LimitReader(response.Body, t.bytes), response.Body}
	return response, nil
}

type limitedBody struct {
	io.Reader
	io.Closer
}

// limitedConn fails reads once the peer has sent more than remaining bytes.
type limitedConn struct {
	net.Conn
	remaining int64
}

func (c *limitedConn) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, fmt.Errorf("the server sent more than %d bytes", int64(maxSMTPReplyBytes))
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.Conn.Read(p)
	c.remaining -= int64(n)
	return n, err
}

// setIdempotencyKey sends the key of a webhook request, when it has one, as its
// Idempotency-Key header. Every attempt to send one notification carries the
// same key, so a receiver can drop a repeat.
func setIdempotencyKey(request *http.Request, key string) {
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
}

// deliveryKey is the key of an incident's message: its delivery ID.
func deliveryKey(incident *m.Incident) string {
	if incident == nil {
		return ""
	}
	return incident.DeliveryID
}

// plainDeliveryKey is the key of the plain message that follows a refused one.
// A receiver that remembers the refused request must not take it for a repeat.
func plainDeliveryKey(incident *m.Incident) string {
	if key := deliveryKey(incident); key != "" {
		return key + "-plain"
	}
	return ""
}
