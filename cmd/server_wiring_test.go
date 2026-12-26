package main

import (
	"testing"

	"github.com/VersusControl/versus-incident/pkg/httpserver/httpservertest"
)

// The binary has one HTTP server, made and run by the shared package, and
// hands it every setting. A missing one changes a limit and shows nowhere else.
func TestServerIsBuiltAndServedByTheSharedPackage(t *testing.T) {
	options := httpservertest.ServerOptions(t, ".")
	for name, want := range map[string]string{
		"MaxAlertBytes": "cfg.Alert.MaxRequestBytes",
		"MaxAlerts":     "cfg.Alert.MaxAlertsPerRequest",
		"AlertTokens":   "cfg.Alert.Tokens",
		"SNSPath":       "snsPath",
		"SignedIn":      "controllers.SignedIn",
	} {
		if options[name] != want {
			t.Errorf("httpserver.Options.%s is %q, want %s", name, options[name], want)
		}
	}
}
