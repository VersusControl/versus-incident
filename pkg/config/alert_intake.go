package config

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/viper"
)

const (
	// DefaultMaxAlertBytes is alert.max_request_bytes when it is not set.
	DefaultMaxAlertBytes = 1 << 20
	minMaxAlertBytes     = 64 << 10
	maxMaxAlertBytes     = 4 << 20
	// DefaultMaxAlerts is alert.max_alerts_per_request when it is not set.
	DefaultMaxAlerts = 500
	maxMaxAlerts     = 5000
	// DefaultMaxWaiting and DefaultMaxWaitingPerSource are
	// alert.max_waiting_alerts and alert.max_waiting_alerts_per_source when
	// they are not set.
	DefaultMaxWaiting          = 100_000
	DefaultMaxWaitingPerSource = 10_000
	minMaxWaiting              = 100
	maxMaxWaiting              = 1_000_000

	maxAlertTokens     = 2
	minAlertTokenChars = 16
	maxAlertTokenChars = 512
)

// checkIntakeLimits refuses limits that would block ordinary alerts or let one
// request use too much memory.
func (c AlertConfig) checkIntakeLimits() error {
	if c.MaxRequestBytes < minMaxAlertBytes || c.MaxRequestBytes > maxMaxAlertBytes {
		return fmt.Errorf("alert.max_request_bytes must be between %d and %d, for example %d", minMaxAlertBytes, maxMaxAlertBytes, DefaultMaxAlertBytes)
	}
	if c.MaxAlertsPerRequest < 1 || c.MaxAlertsPerRequest > maxMaxAlerts {
		return fmt.Errorf("alert.max_alerts_per_request must be between 1 and %d, for example %d", maxMaxAlerts, DefaultMaxAlerts)
	}
	if c.MaxWaitingAlerts < minMaxWaiting || c.MaxWaitingAlerts > maxMaxWaiting {
		return fmt.Errorf("alert.max_waiting_alerts must be between %d and %d, for example %d", minMaxWaiting, maxMaxWaiting, DefaultMaxWaiting)
	}
	if c.MaxWaitingAlertsPerSource < minMaxWaiting || c.MaxWaitingAlertsPerSource > c.MaxWaitingAlerts {
		return fmt.Errorf("alert.max_waiting_alerts_per_source must be between %d and alert.max_waiting_alerts (%d), for example %d", minMaxWaiting, c.MaxWaitingAlerts, min(DefaultMaxWaitingPerSource, c.MaxWaitingAlerts))
	}
	return nil
}

// WaitingAlertLimits returns how many alerts may wait to be sent, in all and of
// one source. A config made in code may leave them out.
func (c *Config) WaitingAlertLimits() (all, perSource int) {
	if c != nil {
		all, perSource = c.Alert.MaxWaitingAlerts, c.Alert.MaxWaitingAlertsPerSource
	}
	if all <= 0 {
		all = DefaultMaxWaiting
	}
	if perSource <= 0 {
		perSource = DefaultMaxWaitingPerSource
	}
	return all, min(all, perSource)
}

const (
	tokenSetting = "alert.tokens"
	// defaultTokens is how the default config writes alert.tokens. Only this
	// text may come out empty, because ALERT_TOKENS is optional.
	defaultTokens = "${ALERT_TOKENS}"
)

// errBlankTokens stops a start that would take alerts from anyone although a
// token was meant to be set.
var errBlankTokens = errors.New("alert.tokens is set but holds no token; check the environment variable or Secret it is read from, or leave it out to need no token")

// checkAlertTokens refuses tokens that are easy to guess or that senders can't
// put in a header. ALERT_TOKENS_REQUIRED, which a deployment sets when it reads
// the tokens from a separately created Secret, refuses to start without one
// instead of taking alerts from anyone. No error shows a token.
func checkAlertTokens(tokens []string) error {
	required, err := alertTokensRequired()
	if err != nil {
		return err
	}
	if required && len(tokens) == 0 {
		return fmt.Errorf("the alert token is missing: ALERT_TOKENS is empty and ALERT_TOKENS_REQUIRED is set; check the Secret that holds the token")
	}
	if len(tokens) > maxAlertTokens {
		return fmt.Errorf("alert.tokens holds %d tokens; the most is %d, the current one and the next one", len(tokens), maxAlertTokens)
	}
	for i, token := range tokens {
		if len(token) < minAlertTokenChars || len(token) > maxAlertTokenChars {
			return fmt.Errorf("alert.tokens: token %d must have %d to %d characters; make one with: openssl rand -hex 32", i+1, minAlertTokenChars, maxAlertTokenChars)
		}
		if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return fmt.Errorf("alert.tokens: token %d holds a space or a character that can't be sent in a header; make one with: openssl rand -hex 32", i+1)
		}
	}
	return nil
}

func alertTokensRequired() (bool, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ALERT_TOKENS_REQUIRED"))) {
	case "true", "t", "1", "yes", "y", "on":
		return true, nil
	case "", "false", "f", "0", "no", "n", "off":
		return false, nil
	}
	return false, errors.New("ALERT_TOKENS_REQUIRED must be true or false")
}

// listSettings are the settings that hold several values: a YAML list, or one
// text with commas, which is how an environment variable gives them.
var listSettings = []string{
	tokenSetting,
	"alert.slack.other_channel_ids",
	"alert.telegram.other_chat_ids",
	"alert.viber.other_user_ids",
	"alert.viber.other_channel_ids",
	"alert.email.other_recipients",
}

// readLists turns every list setting into a list of texts. writtenTokens is
// alert.tokens as the config file has it, before variables were filled in: a
// variable that is not set must not look like a setting left out.
func readLists(v *viper.Viper, writtenTokens any) error {
	for _, setting := range listSettings {
		values, given := []string{}, false
		switch typed := v.Get(setting).(type) {
		case nil:
		case []any:
			given = len(typed) > 0
			for _, item := range typed {
				text, ok := scalarText(item)
				if !ok {
					return listError(setting)
				}
				values = append(values, splitList(os.ExpandEnv(text))...)
			}
		default:
			text, ok := scalarText(typed)
			if !ok {
				return listError(setting)
			}
			values, given = splitList(text), writtenTokens != "" && writtenTokens != defaultTokens
		}
		if setting == tokenSetting && given && len(values) == 0 {
			return errBlankTokens
		}
		v.Set(setting, values)
	}
	return nil
}

func listError(setting string) error {
	return fmt.Errorf("%s must be a list of texts, for example [\"first\", \"second\"]", setting)
}

// scalarText reads one list item. Chat IDs are often written as bare numbers.
func scalarText(value any) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "", true
	case string:
		return typed, true
	case int, int64, uint64:
		return fmt.Sprint(typed), true
	}
	return "", false
}

func splitList(text string) []string {
	values := []string{}
	for _, value := range strings.Split(text, ",") {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, value)
		}
	}
	return values
}
