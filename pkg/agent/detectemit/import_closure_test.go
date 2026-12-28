package detectemit_test

import (
	"os/exec"
	"strings"
	"testing"
)

// The emission path and its detect-only constructor must never link code
// that can act on a system or run an analyze tool: a process that only
// detects (the learning worker) guards its own imports on this package. A
// failure here means one of them gained such an import; move the dependency
// out, do not relax the list.
func TestImportClosureHasNoActionOrToolPackage(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	const module = "github.com/VersusControl/versus-incident/"
	subtrees := []string{
		module + "pkg/agent/act",
		module + "pkg/agent/ai/tools",
		module + "pkg/agent/ai/analyze",
		module + "pkg/agent/ai/chat",
	}
	// The agent package itself wires actions and tools; its subpackages
	// other than the ones above are allowed.
	exact := []string{module + "pkg/agent"}
	deps := strings.Fields(string(out))
	if len(deps) == 0 {
		t.Fatal("go list -deps returned nothing")
	}
	for _, dep := range deps {
		for _, bad := range subtrees {
			if dep == bad || strings.HasPrefix(dep, bad+"/") {
				t.Errorf("detectemit imports %s", dep)
			}
		}
		for _, bad := range exact {
			if dep == bad {
				t.Errorf("detectemit imports %s", dep)
			}
		}
	}
}
