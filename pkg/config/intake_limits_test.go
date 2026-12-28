package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func loadYAML(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return loadConfigFromPath(path)
}

func TestSendTimeoutAndHistoryLimitAreReadAndCloned(t *testing.T) {
	loaded, err := loadYAML(t, "alert:\n  send_timeout: 5s\nstorage:\n  file:\n    max_history_bytes: 1048576\n")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Alert.SendLimit() != 5*time.Second || loaded.Storage.File.MaxHistoryBytes != 1<<20 {
		t.Fatalf("send limit %s, history %d", loaded.Alert.SendLimit(), loaded.Storage.File.MaxHistoryBytes)
	}
	cloned := cloneConfig(loaded)
	if cloned.Alert.SendTimeout != loaded.Alert.SendTimeout || !reflect.DeepEqual(cloned.Storage, loaded.Storage) {
		t.Fatal("the clone lost a limit")
	}
}

// A send timeout can't be switched off or made longer than senders wait.
func TestSendTimeoutOutOfRangeIsRefused(t *testing.T) {
	for _, value := range []string{"0s", "-1s", "10", "15s"} {
		if _, err := loadYAML(t, "alert:\n  send_timeout: "+value+"\n"); err == nil || !strings.Contains(err.Error(), "alert.send_timeout") {
			t.Errorf("send_timeout %s: err = %v, want it refused by name", value, err)
		}
	}
	if got := (AlertConfig{}).SendLimit(); got != DefaultSendTimeout {
		t.Errorf("a config built in code has send limit %s, want %s", got, DefaultSendTimeout)
	}
}

func TestRequestedOnCallWaitIsClamped(t *testing.T) {
	for value, want := range map[string]int{"0": 0, "-5": 0, "3.14": 3, "1440": 1440, "1000000": 1440, "1e300": 1440, "Inf": 1440, "-Inf": 0, "NaN": 7, "x": 7} {
		cfg := &Config{OnCall: OnCallConfig{WaitMinutes: 7}}
		applyParamsOverwrite(cfg, &map[string]string{"oncall_wait_minutes": value})
		if cfg.OnCall.WaitMinutes != want {
			t.Errorf("oncall_wait_minutes=%s gives %d, want %d", value, cfg.OnCall.WaitMinutes, want)
		}
	}
}

func TestRequestedEmailSubjectIsOneLine(t *testing.T) {
	cfg := &Config{}
	applyParamsOverwrite(cfg, &map[string]string{"email_subject": "s\nX: 1\rY: 2"})
	if cfg.Alert.Email.Subject != "s X: 1 Y: 2" {
		t.Fatalf("subject %q", cfg.Alert.Email.Subject)
	}
}
