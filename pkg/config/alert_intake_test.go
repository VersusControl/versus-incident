package config

import (
	"strings"
	"testing"
)

func TestAlertIntakeLimitsAreReadClonedAndChecked(t *testing.T) {
	defaults, err := loadYAML(t, "name: test\n")
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Alert.MaxRequestBytes != DefaultMaxAlertBytes || defaults.Alert.MaxAlertsPerRequest != DefaultMaxAlerts {
		t.Errorf("defaults are %d bytes and %d alerts, want %d and %d", defaults.Alert.MaxRequestBytes, defaults.Alert.MaxAlertsPerRequest, DefaultMaxAlertBytes, DefaultMaxAlerts)
	}
	loaded, err := loadYAML(t, "alert:\n  max_request_bytes: 2097152\n  max_alerts_per_request: 900\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cloneConfig(loaded).Alert; got.MaxRequestBytes != 2<<20 || got.MaxAlertsPerRequest != 900 {
		t.Errorf("the clone has %d bytes and %d alerts, want 2 MiB and 900", got.MaxRequestBytes, got.MaxAlertsPerRequest)
	}
	for _, setting := range []string{"max_request_bytes: 0", "max_request_bytes: 65535", "max_request_bytes: 4194305", "max_alerts_per_request: 0", "max_alerts_per_request: 5001"} {
		name, _, _ := strings.Cut(setting, ":")
		if _, err := loadYAML(t, "alert:\n  "+setting+"\n"); err == nil || !strings.Contains(err.Error(), "alert."+name) {
			t.Errorf("%s: err = %v, want it refused by name", setting, err)
		}
	}
}

func TestWaitingAlertLimitsAreReadClonedAndChecked(t *testing.T) {
	limits := func(c *Config) [2]int {
		all, perSource := c.WaitingAlertLimits()
		return [2]int{all, perSource}
	}
	defaults, err := loadYAML(t, "name: test\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := limits(defaults); got != [2]int{DefaultMaxWaiting, DefaultMaxWaitingPerSource} {
		t.Errorf("defaults are %v", got)
	}
	loaded, err := loadYAML(t, "alert:\n  max_waiting_alerts: 5000\n  max_waiting_alerts_per_source: 700\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := limits(cloneConfig(loaded)); got != [2]int{5000, 700} {
		t.Errorf("the clone has %v, want 5000 and 700", got)
	}
	if got := limits(&Config{Alert: AlertConfig{MaxWaitingAlerts: 200}}); got != [2]int{200, 200} {
		t.Errorf("a source may use %v, want no more than all", got)
	}
	for _, setting := range []string{"max_waiting_alerts: 99", "max_waiting_alerts: 1000001", "max_waiting_alerts_per_source: 0", "max_waiting_alerts_per_source: 100001"} {
		name, _, _ := strings.Cut(setting, ":")
		if _, err := loadYAML(t, "alert:\n  "+setting+"\n"); err == nil || !strings.Contains(err.Error(), "alert."+name+" must") {
			t.Errorf("%s: err = %v, want it refused by name", setting, err)
		}
	}
}

func TestAlertTokensAreReadAndChecked(t *testing.T) {
	const first, second = "first-token-0123456789", "second-token-0123456789"
	for _, test := range []struct {
		name, yaml, tokens, own, required string
		want                              []string
		refused                           string
	}{
		{name: "off by default"},
		{name: "empty text is off", yaml: `tokens: ""`},
		{name: "environment", tokens: first, want: []string{first}},
		{name: "two in the environment", tokens: first + ", " + second, want: []string{first, second}},
		{name: "yaml list", yaml: "tokens: [" + first + ", \"${OWN_TOKEN}\"]", own: second, want: []string{first, second}},
		{name: "next token not set yet", yaml: "tokens: [" + first + ", \"${OWN_TOKEN}\"]", want: []string{first}},
		{name: "environment wins", yaml: "tokens: [" + first + "]", tokens: second, want: []string{second}},
		{name: "short", tokens: "short-private", refused: "16"},
		{name: "one of two is short", tokens: first + ",short-private", refused: "token 2"},
		{name: "space inside", tokens: "private token 0123456789", refused: "space"},
		{name: "three", tokens: first + "," + second + ",third-token-0123456789", refused: "the most is 2"},
		{name: "yaml list of unset variables", yaml: `tokens: ["${OWN_TOKEN}"]`, refused: "holds no token"},
		{name: "only a comma", tokens: ",", refused: "holds no token"},
		{name: "only spaces in the environment", tokens: "   ", refused: "holds no token"},
		{name: "own variable", yaml: "tokens: ${OWN_TOKEN}", own: first, want: []string{first}},
		{name: "own variable not set", yaml: "tokens: ${OWN_TOKEN}", refused: "holds no token"},
		{name: "own variable holds only spaces", yaml: "tokens: ${OWN_TOKEN}", own: "  ", refused: "holds no token"},
		{name: "only spaces in the file", yaml: `tokens: "  "`, refused: "holds no token"},
		{name: "written as in the default config", yaml: "tokens: ${ALERT_TOKENS}"},
		{name: "map", yaml: "tokens: {a: private}", refused: "alert.tokens must be a list"},
		{name: "required and missing", required: "true", refused: "ALERT_TOKENS_REQUIRED"},
		{name: "required as yes", required: "yes", refused: "ALERT_TOKENS_REQUIRED is set"},
		{name: "required as ON", required: " ON ", refused: "ALERT_TOKENS_REQUIRED is set"},
		{name: "not required as no", required: "no"},
		{name: "required is mistyped", required: "ture", refused: "ALERT_TOKENS_REQUIRED must be true or false"},
		{name: "required is mistyped with a token", required: "ture", tokens: first, refused: "ALERT_TOKENS_REQUIRED must be true or false"},
		{name: "required and set", required: "true", tokens: first, want: []string{first}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("ALERT_TOKENS", test.tokens)
			t.Setenv("OWN_TOKEN", test.own)
			t.Setenv("ALERT_TOKENS_REQUIRED", test.required)
			loaded, err := loadYAML(t, "alert:\n  debug_body: false\n  "+test.yaml+"\n")
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) || strings.Contains(err.Error(), "private") {
					t.Fatalf("err = %v, want a refusal naming %q without the token", err, test.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cloneConfig(loaded).Alert.Tokens; strings.Join(got, "|") != strings.Join(test.want, "|") {
				t.Errorf("got %d tokens, want %d", len(got), len(test.want))
			}
		})
	}
}
