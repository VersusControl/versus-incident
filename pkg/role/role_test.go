package role

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func envOf(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestParseChoosesRoleFromFlagThenEnvironment(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		env        map[string]string
		wantRole   string
		wantSource string
	}{
		{name: "nothing set is main", wantRole: Main, wantSource: "default"},
		{name: "empty environment is main", env: map[string]string{EnvVar: ""}, wantRole: Main, wantSource: "default"},
		{name: "blank environment is main", env: map[string]string{EnvVar: "  "}, wantRole: Main, wantSource: "default"},
		{name: "environment only", env: map[string]string{EnvVar: LearningWorker}, wantRole: LearningWorker, wantSource: EnvVar},
		{name: "double-dash flag with separate value", args: []string{"--role", LearningWorker}, wantRole: LearningWorker, wantSource: "--role"},
		{name: "double-dash flag with equals", args: []string{"--role=" + LearningWorker}, wantRole: LearningWorker, wantSource: "--role"},
		{name: "single-dash flag with separate value", args: []string{"-role", LearningWorker}, wantRole: LearningWorker, wantSource: "--role"},
		{name: "single-dash flag with equals", args: []string{"-role=" + LearningWorker}, wantRole: LearningWorker, wantSource: "--role"},
		{name: "flag wins over environment", args: []string{"--role=main"}, env: map[string]string{EnvVar: LearningWorker}, wantRole: Main, wantSource: "--role"},
		{name: "flag wins over environment the other way", args: []string{"--role", LearningWorker}, env: map[string]string{EnvVar: Main}, wantRole: LearningWorker, wantSource: "--role"},
		{name: "empty flag is main even with environment set", args: []string{"--role="}, env: map[string]string{EnvVar: LearningWorker}, wantRole: Main, wantSource: "default"},
		{name: "other arguments are ignored", args: []string{"--verbose", "serve", "--role=x"}, wantRole: "x", wantSource: "--role"},
		{name: "last flag wins", args: []string{"--role=a", "--role", "b"}, wantRole: "b", wantSource: "--role"},
		{name: "arguments after double dash are not read", args: []string{"--", "--role=x"}, env: map[string]string{EnvVar: "y"}, wantRole: "y", wantSource: EnvVar},
		{name: "similar flag name is not the role flag", args: []string{"--roles=x"}, wantRole: Main, wantSource: "default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotRole, gotSource, err := Parse(tc.args, envOf(tc.env))
			if err != nil {
				t.Fatalf("Parse(%q) error: %v", tc.args, err)
			}
			if gotRole != tc.wantRole || gotSource != tc.wantSource {
				t.Fatalf("Parse(%q, %v) = %q from %q; want %q from %q", tc.args, tc.env, gotRole, gotSource, tc.wantRole, tc.wantSource)
			}
		})
	}
}

func TestParseRejectsRoleFlagWithoutValue(t *testing.T) {
	for _, args := range [][]string{{"--role"}, {"-role"}} {
		if _, _, err := Parse(args, envOf(map[string]string{EnvVar: Main})); !errors.Is(err, ErrMissingValue) {
			t.Fatalf("Parse(%q) error = %v; want ErrMissingValue", args, err)
		}
	}
}

func ossRegistry(ran *[]string) *Registry {
	r := NewRegistry()
	r.Register(Main, func() { *ran = append(*ran, Main) })
	return r
}

func TestRunStartsMainWhenNoRoleIsSet(t *testing.T) {
	var ran []string
	var stderr bytes.Buffer
	if code := ossRegistry(&ran).Run(nil, envOf(nil), &stderr); code != 0 {
		t.Fatalf("Run exit code = %d; want 0 (stderr %q)", code, stderr.String())
	}
	if len(ran) != 1 || ran[0] != Main {
		t.Fatalf("ran %v; want only main", ran)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q; want nothing", stderr.String())
	}
}

func TestRunRefusesEnterpriseOnlyRoleInOSSImage(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		from string
	}{
		{name: "from environment", env: map[string]string{EnvVar: LearningWorker}, from: EnvVar},
		{name: "from flag", args: []string{"--role", LearningWorker}, from: "--role"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran []string
			var stderr bytes.Buffer
			code := ossRegistry(&ran).Run(tc.args, envOf(tc.env), &stderr)
			if code == 0 {
				t.Fatal("Run exit code = 0; want non-zero for an Enterprise-only role")
			}
			if len(ran) != 0 {
				t.Fatalf("ran %v; an unavailable role must not fall back to main", ran)
			}
			assertOneLine(t, stderr.String(), LearningWorker, "Enterprise image", tc.from, "this image runs: main")
		})
	}
}

func TestRunRefusesUnknownRoleNamingValidRoles(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "unknown from environment", env: map[string]string{EnvVar: "worker"}},
		{name: "unknown from flag", args: []string{"--role=worker"}},
		{name: "wrong case is unknown", env: map[string]string{EnvVar: "MAIN"}},
		{name: "flag value missing", args: []string{"--role"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran []string
			var stderr bytes.Buffer
			code := ossRegistry(&ran).Run(tc.args, envOf(tc.env), &stderr)
			if code == 0 {
				t.Fatal("Run exit code = 0; want non-zero for an unknown role")
			}
			if len(ran) != 0 {
				t.Fatalf("ran %v; an unknown role must not fall back to main", ran)
			}
			assertOneLine(t, stderr.String(), "valid roles: main")
		})
	}
}

func TestSelectErrorsMatchSentinels(t *testing.T) {
	var ran []string
	r := ossRegistry(&ran)
	if _, _, err := r.Select(nil, envOf(map[string]string{EnvVar: LearningWorker})); !errors.Is(err, ErrEnterpriseOnly) {
		t.Fatalf("Enterprise-only role error = %v; want ErrEnterpriseOnly", err)
	}
	if _, _, err := r.Select(nil, envOf(map[string]string{EnvVar: "nope"})); !errors.Is(err, ErrUnknownRole) {
		t.Fatalf("unknown role error = %v; want ErrUnknownRole", err)
	}
	if _, _, err := r.Select([]string{"--role"}, envOf(nil)); !errors.Is(err, ErrMissingValue) {
		t.Fatalf("missing value error = %v; want ErrMissingValue", err)
	}
}

func TestEnterpriseRegistryRunsLearningWorker(t *testing.T) {
	var ran []string
	r := ossRegistry(&ran)
	r.Register(LearningWorker, func() { ran = append(ran, LearningWorker) })

	var stderr bytes.Buffer
	if code := r.Run([]string{"--role", LearningWorker}, envOf(nil), &stderr); code != 0 {
		t.Fatalf("Run exit code = %d; want 0 (stderr %q)", code, stderr.String())
	}
	if code := r.Run(nil, envOf(nil), &stderr); code != 0 {
		t.Fatalf("Run exit code = %d; want 0 (stderr %q)", code, stderr.String())
	}
	if strings.Join(ran, ",") != LearningWorker+","+Main {
		t.Fatalf("ran %v; want learning-worker then main", ran)
	}
	if got := strings.Join(r.Roles(), ","); got != Main+","+LearningWorker {
		t.Fatalf("Roles() = %q; want main,learning-worker", got)
	}

	stderr.Reset()
	if code := r.Run(nil, envOf(map[string]string{EnvVar: "nope"}), &stderr); code == 0 {
		t.Fatal("Run exit code = 0; want non-zero for an unknown role")
	}
	assertOneLine(t, stderr.String(), "valid roles: main, learning-worker")
}

func TestRegisterRejectsWiringMistakes(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(r *Registry)
	}{
		{name: "empty name", do: func(r *Registry) { r.Register("", func() {}) }},
		{name: "nil runner", do: func(r *Registry) { r.Register(Main, nil) }},
		{name: "duplicate", do: func(r *Registry) { r.Register(Main, func() {}); r.Register(Main, func() {}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("Register did not panic")
				}
			}()
			tc.do(NewRegistry())
		})
	}
}

func assertOneLine(t *testing.T, out string, want ...string) {
	t.Helper()
	if !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
		t.Fatalf("stderr = %q; want exactly one line", out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("stderr = %q; want it to contain %q", out, w)
		}
	}
}
