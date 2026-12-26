package utils

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Delivery and on-call errors become text that is stored on incidents,
// returned by the API (including the unauthenticated intake response) and
// logged. Go's HTTP client puts the full request URL in its errors, and several
// channels carry their credential in that URL: the Telegram bot token in the
// path, the Teams Power Automate signature in the query, the Lark hook token
// in the path. RedactSecrets and SafeError strip those before the text leaves
// the process.

var (
	// A URL with a scheme, up to the first character that cannot be part of
	// it in an error message (whitespace, quotes, angle brackets).
	urlInTextRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s"'<>` + "`" + `]+`)
	// Telegram-style bot credential: bot<id>:<token>, as a path segment or
	// in free text.
	botTokenRE = regexp.MustCompile(`\bbot[A-Za-z0-9_\-]*:[A-Za-z0-9_\-]+`)
	// Credential-bearing query or form values outside a full URL.
	secretParamRE = regexp.MustCompile(`(?i)\b(sig|signature|token|access_token|key|api_key|apikey|password|secret|code)=[^&\s"'<>]+`)
)

const redacted = "[redacted]"

// RedactSecrets returns s with every URL cut to scheme://host (no userinfo,
// path, query or fragment), Telegram-style bot<id>:<token> credentials
// replaced, and sig=/token=/key= style values replaced; then, in a second
// pass over that result, AWS credentials a person pastes replaced (see
// redactAWS). The second pass only replaces more text with the marker, so
// everything the first pass removes stays removed. Applying it again
// changes nothing, except where a URL's host was itself cut to the marker.
// Last, see redactCredentials.
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	return redactCredentials(redactAWS(redactSecretsFirstPass(s)))
}

var (
	// A quoted value of a connection string: password='a b'.
	quotedSecretRE = regexp.MustCompile(`(?i)\b(password|passwd)=('[^']*'|"[^"]*")`)
	// An Authorization value. Its length keeps "Bearer token" in a sentence.
	authorizationRE = regexp.MustCompile(`\b(Bearer|Basic) [A-Za-z0-9._~+/=\-]{12,}`)
	// A mail login a server repeats in its answer: AUTH PLAIN AHVzZXIAcGFzcw==.
	mailLoginRE = regexp.MustCompile(`(?i)\b(AUTH PLAIN) ([A-Za-z0-9+/]{4,}={0,2})`)
	// An API key that an AI provider repeats in its answer.
	providerKeyRE = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{8,}`)
)

// redactCredentials replaces the credentials that databases, HTTP APIs and AI
// providers repeat in their errors.
func redactCredentials(s string) string {
	s = quotedSecretRE.ReplaceAllString(s, "${1}="+redacted)
	s = authorizationRE.ReplaceAllString(s, "${1} "+redacted)
	s = mailLoginRE.ReplaceAllStringFunc(s, redactMailLogin)
	return providerKeyRE.ReplaceAllString(s, redacted)
}

// redactMailLogin replaces the login after AUTH PLAIN. A login has a zero byte
// between the user and the password, which tells it from a word of a sentence.
func redactMailLogin(match string) string {
	at := strings.LastIndexByte(match, ' ') + 1
	login, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(match[at:], "="))
	if err != nil || !bytes.ContainsRune(login, 0) {
		return match
	}
	return match[:at] + redacted
}

// redactSecretsFirstPass is the URL, bot token and name=value redaction
// every caller has always had.
func redactSecretsFirstPass(s string) string {
	s = urlInTextRE.ReplaceAllStringFunc(s, redactURL)
	s = botTokenRE.ReplaceAllString(s, "bot"+redacted)
	s = secretParamRE.ReplaceAllString(s, "${1}="+redacted)
	return s
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		scheme, _, _ := strings.Cut(raw, "://")
		return scheme + "://" + redacted
	}
	if u.Host == "" {
		return u.Scheme + "://" + redacted
	}
	return u.Scheme + "://" + u.Host
}

// safeError carries the redacted text of an error while keeping the original
// in the chain for errors.Is / errors.As.
type safeError struct {
	msg string
	err error
}

func (e *safeError) Error() string { return e.msg }
func (e *safeError) Unwrap() error { return e.err }

// SafeError returns err with its message passed through RedactSecrets, so
// anything that formats it (storage, API responses, logs, %w wrapping) gets
// the redacted text. What a service answers can be any bytes, so they are
// made valid text as well. A *url.Error is reduced to its operation, host and
// cause. Nil stays nil, and an already-safe error is returned as is.
func SafeError(err error) error {
	if err == nil {
		return nil
	}
	var already *safeError
	if errors.As(err, &already) && already == err {
		return err
	}
	return &safeError{msg: RedactSecrets(ValidText(err.Error())), err: err}
}

// SafeErrorText is SafeError(err).Error(), or "" for a nil error.
func SafeErrorText(err error) string {
	if err == nil {
		return ""
	}
	return SafeError(err).Error()
}
