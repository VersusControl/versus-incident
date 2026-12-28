// Package role chooses which process role a Versus binary runs.
//
// One image can start as the server (the default role, main) or as a
// background worker. The choice is the first thing a binary does, before it
// reads config or opens storage, so a worker never depends on the server's
// setup and an unknown or unavailable role stops the process at once instead
// of silently running as a second server.
//
// The OSS binary registers main. Roles that exist only in the Enterprise image
// are known by name so that asking for one in the OSS image fails with a
// message that says which image to use. The Enterprise binary builds its own
// registry, registers runners for those roles, and calls the same parser.
package role

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// EnvVar is the environment variable that selects the role.
const EnvVar = "VERSUS_ROLE"

// FlagName is the command-line flag that selects the role (--role or -role).
// It wins over EnvVar when both are set.
const FlagName = "role"

// Role names.
const (
	// Main is the server: UI, API, alert intake, agent and scheduler. It is
	// the role when none is set.
	Main = "main"
	// LearningWorker is the background learning worker. Only the Enterprise
	// image runs it.
	LearningWorker = "learning-worker"
)

// enterpriseOnly lists the roles the OSS image knows by name but cannot run.
// A registry starts with these marked unavailable; registering a runner for
// one makes it available.
var enterpriseOnly = []string{LearningWorker}

// ExitCode is the process exit status when the role cannot be chosen.
const ExitCode = 2

// Runner runs one role. It returns when the process should exit normally;
// fatal errors inside a role keep their existing handling.
type Runner func()

// ErrUnknownRole is returned for a role name no image provides.
var ErrUnknownRole = errors.New("unknown role")

// ErrEnterpriseOnly is returned for a role that only the Enterprise image runs.
var ErrEnterpriseOnly = errors.New("role needs the Enterprise image")

// ErrMissingValue is returned when the role flag has no value.
var ErrMissingValue = errors.New("role flag has no value")

// Registry maps role names to runners.
type Registry struct {
	order    []string
	runners  map[string]Runner
	reserved map[string]bool
}

// NewRegistry returns a registry with no runners. Enterprise-only role names
// are known so that asking for them gives a clear error until a runner is
// registered for them.
func NewRegistry() *Registry {
	r := &Registry{runners: map[string]Runner{}, reserved: map[string]bool{}}
	for _, name := range enterpriseOnly {
		r.reserved[name] = true
	}
	return r
}

// Register adds a runner for a role. It panics on an empty name, a nil runner
// or a name registered twice, since each is a wiring mistake in the binary.
func (r *Registry) Register(name string, run Runner) {
	if name == "" || run == nil {
		panic("role: Register needs a name and a runner")
	}
	if _, dup := r.runners[name]; dup {
		panic(fmt.Sprintf("role: %q registered twice", name))
	}
	r.runners[name] = run
	r.order = append(r.order, name)
	delete(r.reserved, name)
}

// Roles returns the runnable role names in registration order.
func (r *Registry) Roles() []string {
	return append([]string(nil), r.order...)
}

// Parse returns the requested role name and where it came from ("--role",
// EnvVar, or "default"). The flag wins over the environment. An empty or
// unset value means Main. Args are the process arguments without the program
// name; arguments other than the role flag are ignored, and parsing stops at
// "--". The flag accepts --role value, --role=value, -role value and
// -role=value.
func Parse(args []string, getenv func(string) string) (name, source string, err error) {
	flagValue, flagSet, err := roleFlag(args)
	if err != nil {
		return "", "--" + FlagName, err
	}
	switch {
	case flagSet:
		name, source = strings.TrimSpace(flagValue), "--"+FlagName
	case getenv != nil:
		name, source = strings.TrimSpace(getenv(EnvVar)), EnvVar
	}
	if name == "" {
		return Main, "default", nil
	}
	return name, source, nil
}

func roleFlag(args []string) (value string, set bool, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		for _, prefix := range []string{"--" + FlagName, "-" + FlagName} {
			if arg == prefix {
				if i+1 >= len(args) {
					return "", true, ErrMissingValue
				}
				value, set = args[i+1], true
				i++
				break
			}
			if v, ok := strings.CutPrefix(arg, prefix+"="); ok {
				value, set = v, true
				break
			}
		}
	}
	return value, set, nil
}

// selectError carries a one-line message and the sentinel it matches.
type selectError struct {
	msg  string
	kind error
}

func (e *selectError) Error() string { return e.msg }
func (e *selectError) Unwrap() error { return e.kind }

// Select parses the role and returns its runner. The error text is one line
// suitable for printing before exit; it matches ErrMissingValue,
// ErrEnterpriseOnly or ErrUnknownRole under errors.Is.
func (r *Registry) Select(args []string, getenv func(string) string) (string, Runner, error) {
	valid := strings.Join(r.order, ", ")
	name, source, err := Parse(args, getenv)
	if err != nil {
		return "", nil, &selectError{msg: fmt.Sprintf("role: --%s needs a value; valid roles: %s", FlagName, valid), kind: err}
	}
	if run, ok := r.runners[name]; ok {
		return name, run, nil
	}
	if r.reserved[name] {
		return name, nil, &selectError{msg: fmt.Sprintf("role: %q (from %s) needs the Enterprise image; this image runs: %s", name, source, valid), kind: ErrEnterpriseOnly}
	}
	return name, nil, &selectError{msg: fmt.Sprintf("role: unknown role %q (from %s); valid roles: %s", name, source, valid), kind: ErrUnknownRole}
}

// Run selects the role and runs it. When the role cannot be chosen it writes
// one line to stderr and returns ExitCode without running anything; it never
// falls back to Main. It returns 0 after the runner returns.
func (r *Registry) Run(args []string, getenv func(string) string, stderr io.Writer) int {
	_, run, err := r.Select(args, getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return ExitCode
	}
	run()
	return 0
}

// Execute is the entry point a binary's main calls first: it runs the role
// chosen by os.Args and the environment, and exits non-zero when none can be
// chosen.
func Execute(r *Registry) {
	if code := r.Run(os.Args[1:], os.Getenv, os.Stderr); code != 0 {
		os.Exit(code)
	}
}
