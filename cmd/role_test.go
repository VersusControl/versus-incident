package main

import (
	"reflect"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/role"
)

// The binary with no role set must take the existing server path, and the
// learning worker must be refused rather than run as a second server.
func TestRoleRegistryDefaultsToServerPath(t *testing.T) {
	reg := roleRegistry()
	name, run, err := reg.Select(nil, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Select with no role: %v", err)
	}
	if name != role.Main {
		t.Fatalf("role = %q; want %q", name, role.Main)
	}
	if reflect.ValueOf(run).Pointer() != reflect.ValueOf(runMain).Pointer() {
		t.Fatal("no role set did not select runMain, the existing server path")
	}
	if got := reg.Roles(); len(got) != 1 || got[0] != role.Main {
		t.Fatalf("OSS roles = %v; want only main", got)
	}
}

func TestRoleRegistryRefusesLearningWorker(t *testing.T) {
	_, run, err := roleRegistry().Select(nil, func(key string) string {
		if key == role.EnvVar {
			return role.LearningWorker
		}
		return ""
	})
	if run != nil || err == nil {
		t.Fatalf("learning-worker in the OSS binary: run=%v err=%v; want refusal", run != nil, err)
	}
}
