package rulestest

import (
	"strconv"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
)

// A rejected issue that resolves keeps its rejection; when the finding
// comes back with other material it reopens from resolved. The check
// counts that as a reopen too: a rule whose volatile fact is in Material
// and whose finding comes and goes must fail it.
func TestMaterialStabilityCountsAReopenAfterAResolve(t *testing.T) {
	flapping := Stability{
		View: bucketView("public"),
		Volatile: func(cycle int, data *issues.ViewData) {
			if cycle%2 == 0 {
				data.Resources[0].State = "blocked"
				return
			}
			data.Resources[0].Tags["objects"] = strconv.Itoa(cycle)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Tags["principals"] = "*, arn:aws:iam::999900000000:root"
		},
	}
	lines := check(t, func(tb testing.TB) { MaterialStability(tb, bucketRule{countInMaterial: true}, flapping) })
	if len(lines) == 0 || !strings.Contains(lines[0], "volatile cycles reopened") {
		t.Fatalf("a volatile fact in material, on a finding that comes and goes, passed the check: %q", lines)
	}
	// The same flapping with the volatile fact kept out of Material passes.
	if lines := check(t, func(tb testing.TB) { MaterialStability(tb, bucketRule{}, flapping) }); len(lines) != 0 {
		t.Fatalf("a stable rule whose finding comes and goes failed the check: %q", lines)
	}
}
