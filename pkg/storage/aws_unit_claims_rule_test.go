package storage

import (
	"testing"
	"time"
)

// The claim rule decided for one unit from its row, with no database: each
// case is one branch of grantAWSUnitClaim, so the rule is guarded on every
// run, not only where a Postgres test database is set.
func TestGrantAWSUnitClaimRule(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	const yield, every = 20 * time.Second, 10 * time.Minute
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	due := AWSUnitClaimRequest{Every: every}
	changed := func(d time.Duration) AWSUnitClaimRequest { return AWSUnitClaimRequest{Every: every, Changed: d} }
	// failed is a row read 30 min ago whose last attempt, by by, failed
	// failedAgo ago in a streak of streak, retrying retryIn from now.
	failed := func(streak int, by string, failedAgo, retryIn time.Duration) unitClaimRow {
		return unitClaimRow{readAt: ago(30 * time.Minute), retryAt: now.Add(retryIn), failedAt: ago(failedAgo),
			failure: AWSUnitFailure{Streak: streak, By: by}}
	}
	healthy := claimHealth{clean: true, healthyPeer: true}
	failing := claimHealth{healthyPeer: true}
	sickBeside := claimHealth{sick: true, healthyPeer: true}
	allSick := claimHealth{sick: true}
	cases := []struct {
		name     string
		request  AWSUnitClaimRequest
		row      unitClaimRow
		health   claimHealth
		probeDue bool
		want     claimGrant
	}{
		// A live lease of another replica holds the unit, forced or not.
		{"another replica's live lease", AWSUnitClaimRequest{Force: true}, unitClaimRow{holder: "b", leaseUntil: now.Add(time.Second)}, healthy, false, claimGrant{held: true}},
		{"another replica's lapsed lease", due, unitClaimRow{holder: "b", leaseUntil: now}, healthy, false, claimGrant{granted: true}},
		{"the asker's own lease", due, unitClaimRow{holder: "a", leaseUntil: now.Add(time.Minute), readAt: ago(time.Minute)}, healthy, false, claimGrant{}},
		{"forced while a retry is pending", AWSUnitClaimRequest{Force: true}, failed(3, "b", time.Second, time.Hour), healthy, false, claimGrant{granted: true}},

		// No failed attempt since the last committed whole read.
		{"never read", due, unitClaimRow{}, healthy, false, claimGrant{granted: true}},
		{"read within its interval", due, unitClaimRow{readAt: ago(every - time.Second)}, healthy, false, claimGrant{}},
		{"read an interval ago", due, unitClaimRow{readAt: ago(every)}, healthy, false, claimGrant{granted: true}},
		{"a change the last read did not cover", changed(2 * time.Minute), unitClaimRow{readAt: ago(5 * time.Minute)}, healthy, false, claimGrant{granted: true}},
		{"a change the last read covered", changed(5 * time.Minute), unitClaimRow{readAt: ago(2 * time.Minute)}, healthy, false, claimGrant{}},

		// Streak 1, the asker failed: it waits for the retry time, and for
		// a change the yield after its failure.
		{"streak 1, the failer, before the retry time", due, failed(1, "a", time.Minute, time.Minute), healthy, false, claimGrant{}},
		{"streak 1, the failer, at the retry time", due, failed(1, "a", time.Minute, 0), healthy, false, claimGrant{granted: true}},
		{"streak 1, the failer, a change within the yield", changed(10 * time.Minute), failed(1, "a", yield-time.Second, time.Minute), healthy, false, claimGrant{}},
		{"streak 1, the failer, a change after the yield", changed(10 * time.Minute), failed(1, "a", yield, time.Minute), healthy, false, claimGrant{granted: true}},

		// Streak 1, another replica failed: the asker takes over the yield
		// after the failure, and a change at once.
		{"streak 1, another failed, within the yield", due, failed(1, "b", yield-time.Second, time.Minute), healthy, false, claimGrant{}},
		{"streak 1, another failed, after the yield", due, failed(1, "b", yield, time.Minute), healthy, false, claimGrant{granted: true}},
		{"streak 1, another failed, a change at once", changed(10 * time.Minute), failed(1, "b", time.Second, time.Minute), healthy, false, claimGrant{granted: true}},

		// Streak 2 or more, while a running replica is not sick.
		{"streak 2, failing, before the retry time", due, failed(2, "b", time.Minute, time.Minute), failing, false, claimGrant{}},
		{"streak 2, failing, at the retry time", due, failed(2, "b", time.Minute, 0), failing, false, claimGrant{granted: true}},
		{"streak 2, failing, a change after the yield", changed(10 * time.Minute), failed(2, "b", yield, time.Minute), failing, false, claimGrant{granted: true}},
		{"streak 2, failing, a change within the yield", changed(10 * time.Minute), failed(2, "b", yield-time.Second, time.Minute), failing, false, claimGrant{}},
		{"streak 3, clean, after the yield", due, failed(3, "b", yield, time.Minute), healthy, false, claimGrant{granted: true}},
		{"streak 3, clean, within the yield", due, failed(3, "b", yield-time.Second, time.Minute), healthy, false, claimGrant{}},
		{"streak 2, clean, the asker failed last", due, failed(2, "a", yield, time.Minute), healthy, false, claimGrant{granted: true}},

		// Every running replica is sick: the shared backoff holds, and only
		// a change noticed after the last failure is read before it.
		{"all sick, before the retry time", due, failed(1, "b", time.Minute, time.Minute), allSick, false, claimGrant{}},
		{"all sick, at the retry time", due, failed(2, "b", time.Minute, 0), allSick, false, claimGrant{granted: true}},
		{"all sick, a fresh change", changed(30 * time.Second), failed(2, "b", time.Minute, time.Minute), allSick, false, claimGrant{granted: true}},
		{"all sick, a change older than the failure", changed(2 * time.Minute), failed(2, "b", time.Minute, time.Minute), allSick, false, claimGrant{}},
		{"all sick, a fresh change at streak 1 by the asker", changed(time.Second), failed(1, "a", 2*time.Second, time.Minute), allSick, false, claimGrant{granted: true}},
		{"all sick, never read", due, unitClaimRow{}, allSick, false, claimGrant{granted: true}},

		// A sick replica beside a running one that is not sick claims only
		// its recovery probe, when one is due, never the change feed.
		{"sick, a due unit, no probe due", due, unitClaimRow{readAt: ago(every)}, sickBeside, false, claimGrant{}},
		{"sick, a forced unit, no probe due", AWSUnitClaimRequest{Force: true}, unitClaimRow{}, sickBeside, false, claimGrant{}},
		{"sick, a due unit, probe due", due, unitClaimRow{readAt: ago(every)}, sickBeside, true, claimGrant{granted: true, probe: true}},
		{"sick, a failed unit at its retry time, probe due", due, failed(2, "a", time.Minute, 0), sickBeside, true, claimGrant{granted: true, probe: true}},
		{"sick, the change feed, probe due", AWSUnitClaimRequest{Every: every, KeepHealth: true}, unitClaimRow{}, sickBeside, true, claimGrant{}},
		{"sick, a unit not due, probe due", due, unitClaimRow{readAt: ago(time.Minute)}, sickBeside, true, claimGrant{}},
		{"sick, another replica's lease, probe due", due, unitClaimRow{holder: "b", leaseUntil: now.Add(time.Minute)}, sickBeside, true, claimGrant{held: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := grantAWSUnitClaim(tc.request, "a", yield, tc.row, now, tc.health, tc.probeDue); got != tc.want {
				t.Fatalf("grant = %+v; want %+v", got, tc.want)
			}
		})
	}
}

// A sick replica's recovery probe is due ProbeEvery after its last failure
// or probe, and at once when it has none.
func TestClaimHealthProbeDue(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	const every = 5 * time.Minute
	for _, tc := range []struct {
		name     string
		failedAt time.Time
		want     bool
	}{
		{"no failure", time.Time{}, true},
		{"within ProbeEvery", now.Add(-every + time.Second), false},
		{"at ProbeEvery", now.Add(-every), true},
	} {
		if got := (claimHealth{sick: true, failedAt: tc.failedAt}).probeDue(now, every); got != tc.want {
			t.Errorf("%s: probe due = %v; want %v", tc.name, got, tc.want)
		}
	}
}
