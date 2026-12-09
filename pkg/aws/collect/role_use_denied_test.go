package collect

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// roleUseRule is a rule that reads only role use, to ask the issue kit
// what a read leaves it able to say.
type roleUseRule struct{}

func (roleUseRule) ID() string                            { return "role-use-reader" }
func (roleUseRule) Kind() issues.Kind                     { return issues.KindSecurity }
func (roleUseRule) Inputs() []issues.Input                { return []issues.Input{{Service: serviceRoleUse}} }
func (roleUseRule) Evaluate(issues.View) []issues.Finding { return nil }

// getRoleGate sits in front of the fake AWS: it counts the GetRole calls
// that reach IAM and, while denied is set, answers them AccessDenied, the
// way IAM answers a reader policy without iam:GetRole.
type getRoleGate struct {
	next   http.RoundTripper
	mu     sync.Mutex
	denied bool
	calls  int
}

func (gate *getRoleGate) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body)+"&", "Action=GetRole&") {
			gate.mu.Lock()
			gate.calls++
			denied := gate.denied
			gate.mu.Unlock()
			if denied {
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"text/xml"}}, Request: request,
					Body: io.NopCloser(strings.NewReader(`<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/">` +
						`<Error><Type>Sender</Type><Code>AccessDenied</Code><Message>not authorized to perform: iam:GetRole</Message></Error>` +
						`<RequestId>role-use-gate</RequestId></ErrorResponse>`))}, nil
			}
		}
	}
	return gate.next.RoundTrip(request)
}

func (gate *getRoleGate) set(denied bool) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.denied = denied
}

func (gate *getRoleGate) count() int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.calls
}

// roleUseSetup is an account with 15 roles another account may assume,
// read through gate.
func roleUseSetup(t *testing.T, clock *fakeClock) (harness, *getRoleGate) {
	t.Helper()
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetCrossAccountRoles(15)
	gate := &getRoleGate{next: h.fake.HTTPClient().Transport}
	return h, gate
}

// roleUseCollector is one process reading through gate, logging to logs.
func roleUseCollector(h harness, gate *getRoleGate, clock *fakeClock, logs *lines) *Collector {
	collector := New(h.store, h.limiter, WithHTTPClient(&http.Client{Transport: gate}), WithSleep(noSleep), WithRetries(0),
		WithClock(clock.Now), WithLogger(logs.logf))
	return collector
}

var roleUseUnit = model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}

func syncRoleUse(t *testing.T, collector *Collector) {
	t.Helper()
	if _, err := collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{roleUseUnit.Key(): true}); err != nil {
		t.Fatal(err)
	}
}

// roleUseAdd is what the issue kit says a role use rule needs added.
func roleUseAdd(t *testing.T, h harness) (issues.Read, string) {
	t.Helper()
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	return view.Read(serviceRoleUse), strings.Join(issues.AssessWhere(roleUseRule{}, view, "").Add, ",")
}

// A reader policy without iam:GetRole: the role use read asks IAM once,
// logs one line naming the permission, and keeps the refusal, so neither
// a restarted process nor the hourly runs ask again within the day. The
// rule reads "not assessed, add iam:GetRole" throughout.
func TestRoleUseDenialIsKeptForTheCycle(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h, gate := roleUseSetup(t, clock)
	gate.set(true)
	logs := &lines{}
	syncRoleUse(t, roleUseCollector(h, gate, clock, logs))
	if got := gate.count(); got != 1 {
		t.Fatalf("first run asked GetRole %d times; want 1", got)
	}
	if got := logs.count("add iam:GetRole to the Versus read role"); got != 1 || len(logs.all) != 1 {
		t.Fatalf("first run logged %q; want one line naming iam:GetRole", logs.all)
	}
	if read, add := roleUseAdd(t, h); read != issues.ReadNotRead || add != "iam:GetRole" {
		t.Fatalf("after the denial: read %s, add %q; want not read, add iam:GetRole", read, add)
	}
	for _, step := range []time.Duration{time.Hour, 11 * time.Hour, 11*time.Hour + 59*time.Minute} {
		clock.Advance(step)
		restarted := &lines{}
		syncRoleUse(t, roleUseCollector(h, gate, clock, restarted))
		if got := gate.count(); got != 1 {
			t.Fatalf("a restarted process %s later asked GetRole again: %d calls in all; want 1", clock.Now().Sub(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)), got)
		}
		if len(restarted.all) != 0 {
			t.Fatalf("a run within the cycle logged %q; want nothing", restarted.all)
		}
		if read, add := roleUseAdd(t, h); read != issues.ReadNotRead || add != "iam:GetRole" {
			t.Fatalf("within the cycle: read %s, add %q; want not read, add iam:GetRole", read, add)
		}
	}
}

// A grant after the denial is picked up in the next cycle: the run a day
// after the refusal reads every role again and the rule is assessed.
func TestRoleUseGrantIsPickedUpNextCycle(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h, gate := roleUseSetup(t, clock)
	gate.set(true)
	logs := &lines{}
	collector := roleUseCollector(h, gate, clock, logs)
	syncRoleUse(t, collector)
	gate.set(false)
	clock.Advance(RoleUseInterval)
	syncRoleUse(t, collector)
	if got := gate.count(); got != 16 {
		t.Fatalf("GetRole asked %d times in all; want the refused call and one per role the next day", got)
	}
	if read, add := roleUseAdd(t, h); read != issues.ReadOK || add != "" {
		t.Fatalf("after the grant: read %s, add %q; want read, nothing to add", read, add)
	}
	answered := 0
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service == serviceRoleUse && resource.Attributes[model.AttrLastUsed] != "" {
			answered++
		}
	}
	if answered != 15 {
		t.Fatalf("%d roles answered after the grant; want 15", answered)
	}
}
