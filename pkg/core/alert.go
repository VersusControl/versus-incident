package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// AlertProvider is implemented by every notification channel (Slack,
// Telegram, MS Teams, Lark, Viber, Email, …). Name() identifies the
// channel in failure reports so operators can tell which one failed
// without parsing the wrapped error.
type AlertProvider interface {
	Name() string
	SendAlert(incident *m.Incident) error
}

// SendLimiter is an optional capability of an AlertProvider: the longest one
// SendAlert may take, with all it does before it sends; see SendTime.
// SendAllAlerts gives a provider without it config.DefaultSendTimeout.
type SendLimiter interface {
	SendLimit() time.Duration
}

// NoteSender is an optional capability of an AlertProvider: SendAlert that also
// says how an alert that arrived differs from what it should look like, for
// example because its template failed. The note is empty when it does not.
type NoteSender interface {
	SendAlertWithNote(incident *m.Incident) (note string, err error)
}

// ShortSender is an optional capability of an AlertProvider: it sends a short
// version of an alert that is made without its template.
type ShortSender interface {
	SendShortVersion(incident *m.Incident) (note string, err error)
}

func send(p AlertProvider, incident *m.Incident) (note string, err error) {
	if sender, ok := p.(NoteSender); ok {
		return sender.SendAlertWithNote(incident)
	}
	return "", p.SendAlert(incident)
}

func sendShort(p AlertProvider, incident *m.Incident) (note string, err error) {
	if sender, ok := p.(ShortSender); ok {
		return sender.SendShortVersion(incident)
	}
	return send(p, incident)
}

type Alert struct {
	providers []AlertProvider
}

func NewAlert(providers ...AlertProvider) *Alert {
	return &Alert{providers: providers}
}

// AlertResult captures the outcome of SendAllAlerts: which providers
// succeeded, which failed (with their error), and a joined error
// containing all failures (nil when every provider succeeded). The
// list of Succeeded channel names is what the incident persistence
// layer should store as ChannelsNotified — it is the truth about
// what actually reached its destination, not a list of what was
// enabled in config.
type AlertResult struct {
	Succeeded []string
	Failed    map[string]error
	Err       error // joined errors from Failed, nil when none
	// Notes has the notes of the channels in Succeeded that gave one.
	Notes map[string]string
}

// SendAllAlerts tries every configured provider regardless of earlier
// failures. A single broken channel never prevents the others from
// firing — this is the multi-channel promise. The returned Err is
// non-nil iff at least one provider failed.
//
// The channels are sent to at the same time, so channels that don't answer
// never add up and never use up the time of a healthy one: the call returns by
// the longest provider limit plus sendGrace, which is LongestSend. Results keep the provider order.
// Providers share the incident and must not modify it.
func (a *Alert) SendAllAlerts(incident *m.Incident) AlertResult {
	return a.sendAll(incident, send)
}

// SendShortAlerts is SendAllAlerts without the templates, for an alert that may
// be one they can't handle.
func (a *Alert) SendShortAlerts(incident *m.Incident) AlertResult {
	return a.sendAll(incident, sendShort)
}

func (a *Alert) sendAll(incident *m.Incident, sendOne func(AlertProvider, *m.Incident) (string, error)) AlertResult {
	res := AlertResult{Failed: map[string]error{}}
	if len(a.providers) == 0 {
		return res
	}
	limits := make([]time.Duration, len(a.providers))
	var longest time.Duration
	for i, p := range a.providers {
		limits[i] = config.DefaultSendTimeout
		if limiter, ok := p.(SendLimiter); ok {
			limits[i] = limiter.SendLimit()
		}
		longest = max(longest, limits[i])
	}
	giveUp, cancel := context.WithTimeout(context.Background(), longest+sendGrace)
	defer cancel()
	sends := make([]<-chan error, len(a.providers))
	notes := make([]chan string, len(a.providers))
	for i, p := range a.providers {
		notes[i] = make(chan string, 1)
		sends[i] = startSend(p.Name(), func() error {
			note, err := sendOne(p, incident)
			notes[i] <- note
			return err
		})
	}
	var errs []error
	for i, p := range a.providers {
		var err error
		select {
		case err = <-sends[i]:
		case <-giveUp.Done():
			// Both can be ready; a result that did arrive wins.
			select {
			case err = <-sends[i]:
			default:
				err = &SendTimeoutError{Limit: limits[i]}
			}
		}
		if err != nil {
			// Channel errors can carry the channel's credential in the request
			// URL; redact before the error is stored, returned or logged.
			err = utils.SafeError(err)
			res.Failed[p.Name()] = err
			errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
			continue
		}
		res.Succeeded = append(res.Succeeded, p.Name())
		select {
		case note := <-notes[i]:
			if note != "" {
				if res.Notes == nil {
					res.Notes = map[string]string{}
				}
				res.Notes[p.Name()] = utils.SafeErrorText(errors.New(note))
			}
		default:
		}
	}
	if len(errs) > 0 {
		res.Err = errors.Join(errs...)
	}
	return res
}

// SendAlert is the legacy "first error wins" API. New code should use
// SendAllAlerts so a flaky Slack does not silently mute Telegram and
// Email. Kept here so external callers (and existing tests) compile
// without churn; internally we now delegate to SendAllAlerts and
// surface only the joined error.
func (a *Alert) SendAlert(incident *m.Incident) error {
	return a.SendAllAlerts(incident).Err
}

// Attachment is one rendered artifact (today, an incident report image)
// bound for a channel. Caption is the short text summary that image-capable
// channels attach alongside the binary AND that image-incapable channels
// fall back to. The Data bytes are already the final encoded image; the
// text is already redacted by the report assembler.
type Attachment struct {
	Filename string // "incident-<shortid>.png"
	MIME     string // "image/png"
	Data     []byte // the rendered image bytes
	Caption  string // short redacted text summary (also the fallback body)
}

// AttachmentSender is an OPTIONAL capability a notification channel may
// implement on top of the mandatory AlertProvider — exactly like
// storage.Searcher / storage.Lifecycle. A channel that can upload a binary
// image (Slack, Telegram, Email) implements it; a channel that cannot
// (Teams, Viber, Lark webhooks) simply does not, and the report delivery
// path detects the difference with a type assertion. The interface is
// deliberately generic: no per-channel special-casing leaks into the
// caller.
type AttachmentSender interface {
	SendAttachment(incident *m.Incident, att Attachment) error
}

// TextSender is the OPTIONAL text-fallback sibling of AttachmentSender. A
// channel that cannot upload a binary but CAN post text (Teams, Viber, Lark
// webhooks) implements it so the report delivery path can still deliver the
// already-redacted caption + a short note to that channel. Like
// AttachmentSender it is generic and detected via type assertion; a channel
// that implements neither simply receives no report and the caller records
// a graceful fallback outcome.
type TextSender interface {
	SendText(incident *m.Incident, text string) error
}
