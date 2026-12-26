package safegotest

import (
	"strings"
	"testing"
)

// Only the shared intake of pkg/controllers hands alerts from outside on.
func TestAlertsFromOutsideGoThroughTheSharedIntake(t *testing.T) {
	found, err := DirectIntake("../../..", "pkg/controllers/outside_alerts.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("an alert can set the fields only Versus may set:\n%s", strings.Join(found, "\n"))
	}
}

// An import with a dot has no package name to look for.
func TestDirectIntakeFindsADotImport(t *testing.T) {
	const head = "package p\n\nimport . \"github.com/VersusControl/versus-incident/pkg/services\"\n\n"
	for body, want := range map[string]int{
		"func f() { CreateIncident(\"\", nil) }":                       1,
		"func f() { g := (IngestIncident); g(\"\", nil) }":             1,
		"func f(c Controller) { c.CreateIncident(); SetStorage(nil) }": 0,
	} {
		if found, err := DirectIntake(write(t, head+body+"\n")); err != nil || len(found) != want {
			t.Errorf("%s: found %q (%v), want %d", body, found, err, want)
		}
	}
}

func TestDirectIntakeFindsEachForm(t *testing.T) {
	for body, want := range map[string]bool{
		`services.CreateIncident("", alert)`:                    true,
		`listen(services.IngestIncident)`:                       true,
		`x := services.IngestIncidentsFrom; x()`:                true,
		`go func() { services.IngestIncidents() }()`:            true,
		`(services.CreateIncident)("", alert)`:                  true,
		`(services).CreateIncident("", alert)`:                  true,
		`services.CreateIncidentFromFinding(finding)`:           false,
		`controllers.CreateIncident(c); other.CreateIncident()`: false,
	} {
		found, err := DirectIntake(write(t, "package p\n\nimport (\n\t\"github.com/VersusControl/versus-incident/pkg/controllers\"\n\t\"github.com/VersusControl/versus-incident/pkg/services\"\n)\n\nfunc f() {\n\t"+body+"\n}\n"))
		if err != nil || (len(found) > 0) != want {
			t.Errorf("%s: found %q (%v), want found=%v", body, found, err, want)
		}
	}
}
