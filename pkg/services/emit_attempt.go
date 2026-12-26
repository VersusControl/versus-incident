package services

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// EmitAttempt is an alert that is about to be sent.
type EmitAttempt struct {
	Content map[string]interface{}
	TeamID  string
	// Targets are where the alert goes under the settings and parameters of its
	// request, sorted, like "slack C0123" or "lark operations". One that has a
	// secret address is given by its name in the config, or as "default". The
	// same alert for other targets is no repeat.
	Targets []string
}

// EmitFacts is what is told about an alert that was sent without asking.
type EmitFacts struct {
	// The fields are cut when they are long. Fingerprint is that of
	// EmitFingerprint, or "sha256:" and half of its digest when it has more than
	// 512 bytes.
	Fingerprint, Source, Service, Severity, Title string

	TeamID   string
	Targets  []string
	Resolved bool
	// At is when the alert came.
	At time.Time
}

// EmitAttemptInterceptor is an EmitInterceptor that also gets the targets. When
// its answer takes too long, the alert is sent, and the OnResult of the late
// answer is still called, whatever its Action is.
type EmitAttemptInterceptor interface {
	DecideAttempt(EmitAttempt) EmitDecision
}

// EmitUnaskedObserver is implemented by an interceptor that wants to know of
// alerts it was not asked about, because it did not answer in time for others of
// the same request or has too many questions open. It is called like OnResult.
type EmitUnaskedObserver interface {
	SentWithoutAsking(EmitFacts, EmitResult)
}

// DecideAttempt makes a function that needs no targets an interceptor.
func (i EmitInterceptor) DecideAttempt(a EmitAttempt) EmitDecision { return i(a.Content, a.TeamID) }

// wantsTargets reports whether the interceptor is there and is no function that
// can't be given targets.
func wantsTargets(i EmitAttemptInterceptor) bool {
	_, plain := i.(EmitInterceptor)
	return i != nil && !plain
}

// emitTargets are the targets of an alert under cfg, which has the parameters of
// its request applied.
func emitTargets(cfg *config.Config) []string {
	alert, onCall := &cfg.Alert, &cfg.OnCall
	var targets []string
	for channel, enabled := range map[string]bool{
		"slack": alert.Slack.Enable, "telegram": alert.Telegram.Enable, "viber": alert.Viber.Enable,
		"email": alert.Email.Enable, "msteams": alert.MSTeams.Enable, "lark": alert.Lark.Enable,
	} {
		if !enabled {
			continue
		}
		for _, target := range channelTargets(alert, channel) {
			switch channel {
			case "msteams":
				target = nameOf(target, alert.MSTeams.OtherPowerURLs)
			case "lark":
				target = nameOf(target, alert.Lark.OtherWebhookURLs)
			}
			targets = append(targets, channel+" "+target)
		}
	}
	if onCall.Enable {
		named := onCall.AwsIncidentManager.OtherResponsePlanArns
		switch onCall.Provider {
		case "pagerduty":
			named = onCall.PagerDuty.OtherRoutingKeys
		case "servicenow":
			named = onCall.ServiceNow.OtherInstanceURLs
		case "incident_io":
			named = onCall.Incidentio.OtherAlertSourceConfigIDs
		}
		targets = append(targets, "on-call "+nameOf(onCallTarget(onCall)[0], named))
	}
	slices.Sort(targets)
	return targets
}

// nameOf is the name the config gives a target that is not shown.
func nameOf(target string, named map[string]string) string {
	for _, name := range slices.Sorted(maps.Keys(named)) {
		if named[name] == target {
			return strings.ToLower(name)
		}
	}
	return "default"
}

// factsOf reads the facts of an alert.
func factsOf(a EmitAttempt, at time.Time) EmitFacts {
	payload := utils.NewFoldedPayload(a.Content)
	// They are kept until the alert was sent, so they hold on to nothing else.
	short := func(text string) string { return strings.Clone(utils.FirstBytes(text, maxFactBytes)) }
	return EmitFacts{
		Fingerprint: shortFingerprint(EmitFingerprintFrom(payload)), Source: short(payload.Source()), Service: short(payload.Service()), Severity: short(payload.Severity()),
		Title: short(payload.Title()), TeamID: short(a.TeamID), Targets: a.Targets, Resolved: isResolved(a.Content), At: at,
	}
}

// bytes is the memory of the texts.
func (f EmitFacts) bytes() int64 {
	total := len(f.Fingerprint) + len(f.Source) + len(f.Service) + len(f.Severity) + len(f.Title) + len(f.TeamID)
	for _, target := range f.Targets {
		total += len(target)
	}
	return int64(total)
}

const (
	maxFactBytes = 500
	// maxFingerprintBytes is the longest fingerprint that is kept as it is.
	maxFingerprintBytes = 512
)

// shortFingerprint returns a digest for a fingerprint that is too long to keep.
// It has the form that those who store fingerprints give a long one, so both
// name the same alert.
func shortFingerprint(fingerprint string) string {
	if len(fingerprint) <= maxFingerprintBytes {
		return strings.Clone(fingerprint)
	}
	sum := sha256.Sum256([]byte(fingerprint))
	return "sha256:" + hex.EncodeToString(sum[:16])
}

// lateAnswer brings the answer of an interceptor and the result of its alert
// together when the alert did not wait for the answer.
type lateAnswer struct {
	results *emitResults

	mu                         sync.Mutex
	asked, answered, abandoned bool
	report                     func(EmitResult)
	result                     *EmitResult
}

// ask notes that the interceptor is asked now. It reports false when the alert
// went on already.
func (l *lateAnswer) ask() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = !l.abandoned
	return l.asked
}

// abandon notes that the alert goes on, and reports whether an answer can still
// come.
func (l *lateAnswer) abandon() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.abandoned = true
	return l.asked
}

func (l *lateAnswer) answer(d EmitDecision) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answered, l.report = true, d.OnResult
	l.tellLocked()
}

func (l *lateAnswer) sent(result EmitResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.result = &result
	l.tellLocked()
}

func (l *lateAnswer) tellLocked() {
	if !l.answered || l.result == nil || l.report == nil {
		return
	}
	report, result := l.report, *l.result
	l.report = nil
	l.results.add(func() { report(result) })
}
