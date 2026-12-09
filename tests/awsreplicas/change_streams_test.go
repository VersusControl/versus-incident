package awsreplicas

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// TestAWSUSEast1ChangesReadOnceForBothStreams connects one account in
// us-east-1 and its home Region on two replicas. us-east-1's change feed
// carries both the account-wide (global) events and the Region's own, and
// is read once for both: the account's us-east-1 LookupEvents requests are
// about as many as its home Region's, not twice as many. Every event, the
// first-day catch-up and the steady polls alike, is stored once under the
// right Region: an IAM event under global, an EC2 event in us-east-1 under
// us-east-1, an event in the home Region under that Region.
func TestAWSUSEast1ChangesReadOnceForBothStreams(t *testing.T) {
	run := newFindingsRun(t, "us-east-1-stream", map[string]string{"changes": "1m"}, "replica-a", "replica-b")
	s := run.s
	account := fakeaws.EstateWorkloads
	run.accounts = []string{account}
	user := "arn:aws:iam::" + account + ":user/stream-check"
	add := func(at time.Time, tag string) []string {
		events := []fakeaws.Event{
			{Account: account, Region: fakeaws.EstateGlobalRegion, Name: "CreateUser", Source: "iam.amazonaws.com", At: at, Principal: user,
				RequestParameters: map[string]any{"userName": "stream-" + tag}},
			{Account: account, Region: fakeaws.EstateGlobalRegion, Name: "RunInstances", Source: "ec2.amazonaws.com", At: at, Principal: user,
				RequestParameters: map[string]any{"instanceType": "t3.micro"}},
			{Account: account, Region: fakeaws.EstateHomeRegion, Name: "CreateVolume", Source: "ec2.amazonaws.com", At: at, Principal: user,
				RequestParameters: map[string]any{"size": 8}},
		}
		for _, event := range events {
			run.fake.AddEvent(event)
		}
		return []string{"global CreateUser " + at.UTC().Truncate(time.Second).Format(time.RFC3339),
			fakeaws.EstateGlobalRegion + " RunInstances " + at.UTC().Truncate(time.Second).Format(time.RFC3339),
			fakeaws.EstateHomeRegion + " CreateVolume " + at.UTC().Truncate(time.Second).Format(time.RFC3339)}
	}
	stored := func() map[string]int {
		out := map[string]int{}
		for _, row := range s.db.texts(`SELECT region || ' ' || event_name || ' ' || to_char(event_time AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
			FROM aws_changes WHERE account = $1 AND event_name IN ('CreateUser', 'RunInstances', 'CreateVolume')`, account) {
			out[row]++
		}
		return out
	}
	var problems []string
	expectOnce := func(phase string, want []string) {
		got := stored()
		for _, key := range want {
			if got[key] != 1 {
				problems = append(problems, fmt.Sprintf("%s: %q stored %d times, want once", phase, key, got[key]))
			}
		}
		// The same event under the other stream's Region is a double.
		for _, wanted := range want {
			_, event, _ := strings.Cut(wanted, " ")
			for key, n := range got {
				if _, other, _ := strings.Cut(key, " "); other == event && key != wanted {
					problems = append(problems, fmt.Sprintf("%s: %q also stored as %q (%d)", phase, wanted, key, n))
				}
			}
		}
	}

	started := time.Now().UTC()
	catchUp := add(started.Add(-20*time.Minute), "catch-up")
	for _, r := range run.replicas {
		run.start(r)
	}
	api := run.apis[run.replicas[0].name]
	api.connectIn(t, account, estateNames[account], fakeaws.EstateGlobalRegion, fakeaws.EstateHomeRegion)
	connectedAt := time.Now()
	waitFor(t, "the catch-up events to be stored", reliabilityGuard, func() bool {
		got := stored()
		for _, key := range catchUp {
			if got[key] == 0 {
				return false
			}
		}
		return true
	})
	caughtUp := time.Since(connectedAt).Round(time.Second)

	steady := add(time.Now().UTC(), "steady")
	steadyAt := time.Now()
	waitFor(t, "the steady events to be stored", reliabilityGuard, func() bool {
		got := stored()
		for _, key := range steady {
			if got[key] == 0 {
				return false
			}
		}
		return true
	})
	arrived := time.Since(steadyAt).Round(time.Second)

	// Steady polls, from now: count each Region's change-feed reads over
	// the next several polls.
	before := run.front.lookupCounts()
	steadyFrom := time.Now()
	marks := s.gate.evaluations(run.replicas[0].name, run.accounts)
	waitEvaluations(t, s.gate, run.replicas[0].name, marks, 5, "five more evaluations of the account")
	after := run.front.lookupCounts()
	east := after[account+" "+fakeaws.EstateGlobalRegion] - before[account+" "+fakeaws.EstateGlobalRegion]
	home := after[account+" "+fakeaws.EstateHomeRegion] - before[account+" "+fakeaws.EstateHomeRegion]
	window := time.Since(steadyFrom).Round(time.Second)

	expectOnce("catch-up", catchUp)
	expectOnce("steady", steady)
	if home == 0 || east > home+2 {
		problems = append(problems, fmt.Sprintf("over %s the account's us-east-1 change feed was read %d times and its home Region's %d; want us-east-1 read once per poll for both streams (no more than the home Region's and 2)", window, east, home))
	}
	s.out.put("us_east_1_stream", map[string]any{"caught_up_after": caughtUp.String(), "steady_arrived_after": arrived.String(),
		"stored": stored(), "catch_up_want": catchUp, "steady_want": steady, "window": window.String(),
		"lookups_us_east_1": east, "lookups_home": home, "lookups_total": after, "problems": problems})
	for _, problem := range problems {
		t.Error(problem)
	}
}
