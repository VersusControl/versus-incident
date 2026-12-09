package snapshot

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// A rule view reads only the events the rules judge and every failed
// attempt, in one capped query with no aggregate: the other changes are
// never read, and a read over the cap says it is not complete.
func TestRuleChangesReadOnlyRuleEvents(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		provider := openBackend(t)
		if _, ok := provider.(storage.AWSChangeRowStore); !ok {
			t.Fatalf("%T has no lean change read", provider)
		}
		c := &clock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
		store := New(provider, tenancy.DefaultOrgScope(), WithClock(c.Now))
		now := c.Now()
		var found []model.Change
		for index := range 2000 {
			// Routine changes the rules never judge.
			found = append(found, feedChange(fmt.Sprintf("routine%04d", index), now.Add(-time.Duration(index)*time.Second), model.ActorPipeline, ""))
		}
		rule := func(prefix string, count int) {
			for index := range count {
				change := feedChange(fmt.Sprintf("%s%04d", prefix, index), now.Add(-time.Duration(index)*time.Second-time.Minute), model.ActorPerson, "")
				change.EventSource, change.EventName, change.Service = "iam.amazonaws.com", "CreateLoginProfile", "iam"
				found = append(found, change)
			}
		}
		rule("login", 300)
		found = append(found, failedChange("denied1", now.Add(-time.Hour), "arn:aws:iam::"+account+":user/x", "AccessDenied"))
		if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		got, complete, err := store.RuleChanges(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-24*time.Hour), now.Add(time.Second))
		elapsed := time.Since(started)
		if err != nil || !complete || len(got) != 301 {
			t.Fatalf("rule changes = %d, complete %v, %v; want the 300 logins and the 1 failed attempt", len(got), complete, err)
		}
		started = time.Now()
		full, err := store.Changes(context.Background(), Query{Account: account}, now.Add(-24*time.Hour), now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("lean read: %d of %d stored changes in %v; the full change list read: %d in %v", len(got), len(found), elapsed, len(full.Changes), time.Since(started))
		// Over the cap: not complete.
		found = nil
		rule("more", RuleChangeCap)
		if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		if got, complete, err := store.RuleChanges(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-24*time.Hour), now.Add(time.Second)); err != nil || complete || len(got) != RuleChangeCap+1 {
			t.Fatalf("over the cap: %d, complete %v, %v; want the cap and the failed attempt, not complete", len(got), complete, err)
		}
	})
}

// A workload failing 20 calls an hour for 14 days never caps the rule
// read: failures are read for the last 25 hours only, under their own
// cap, and the named events stay complete.
func TestNoisyFailuresDoNotCapTheRuleRead(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		provider := openBackend(t)
		c := &clock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
		store := New(provider, tenancy.DefaultOrgScope(), WithClock(c.Now))
		now := c.Now()
		var found []model.Change
		for hour := range 14 * 24 {
			for index := range 20 {
				at := now.Add(-time.Duration(hour)*time.Hour - time.Duration(index)*time.Minute)
				found = append(found, failedChange(fmt.Sprintf("noise%03d-%02d", hour, index), at, "arn:aws:iam::"+account+":role/app", "AccessDenied"))
			}
		}
		login := feedChange("login", now.Add(-10*24*time.Hour), model.ActorPerson, "")
		login.EventSource, login.EventName, login.Service = "iam.amazonaws.com", "CreateLoginProfile", "iam"
		found = append(found, login)
		if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Covered: []changes.Interval{{From: now.Add(-15 * 24 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		got, complete, err := store.RuleChanges(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
		if err != nil || !complete {
			t.Fatalf("rule read over a noisy workload: complete %v, %v; want complete", complete, err)
		}
		failures, logins := 0, 0
		for _, change := range got {
			switch {
			case change.ErrorCode != "":
				failures++
				if now.Sub(change.Time) > RuleFailureWindow {
					t.Fatalf("a failure from %v ago was read", now.Sub(change.Time))
				}
			case change.EventName == "CreateLoginProfile":
				logins++
			}
		}
		if logins != 1 || failures == 0 || failures > 26*20 {
			t.Fatalf("read %d logins and %d failures; want the login and only the last 25 hours of failures", logins, failures)
		}
	})
}

// More denied attempts in the window than their cap leaves the named
// events complete but says the denials were capped, and the read holds the
// newest of them; under the cap they are not capped.
func TestCappedFailuresAreSaidApart(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		provider := openBackend(t)
		c := &clock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
		store := New(provider, tenancy.DefaultOrgScope(), WithClock(c.Now))
		now := c.Now()
		var found []model.Change
		// One failure each from many principals: the feed keeps a few per
		// principal, so only many callers fill the cap.
		for index := range RuleFailureCap + 1 {
			found = append(found, failedChange(fmt.Sprintf("burst%05d", index), now.Add(-time.Duration(index)*time.Second),
				fmt.Sprintf("arn:aws:iam::%s:role/app-%05d", account, index), "AccessDenied"))
		}
		if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
		if err != nil || !read.Complete || !read.FailedCapped || len(read.Changes) != RuleFailureCap {
			t.Fatalf("over the failure cap: complete %v, failures capped %v, %d read, %v; want complete and capped at %d", read.Complete, read.FailedCapped,
				len(read.Changes), err, RuleFailureCap)
		}
		if newest := read.Changes[len(read.Changes)-1].ID; newest != "burst00000" || slices.ContainsFunc(read.Changes, func(change model.Change) bool {
			return change.ID == fmt.Sprintf("burst%05d", RuleFailureCap)
		}) {
			t.Fatalf("a capped read's newest is %s; want the newest %d denials", newest, RuleFailureCap)
		}
		under, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(-time.Hour))
		if err != nil || under.FailedCapped {
			t.Fatalf("under the failure cap: failures capped %v, %v; want not capped", under.FailedCapped, err)
		}
	})
}

// Only denied attempts count toward the failure cap: 10,000 failed writes
// AWS refused for other reasons (already exists, validation, throttling)
// are not read, so the cap is not hit and three denials among them are.
func TestOnlyDeniedAttemptsFillTheFailureCap(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		provider := openBackend(t)
		c := &clock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
		store := New(provider, tenancy.DefaultOrgScope(), WithClock(c.Now))
		now := c.Now()
		codes := []string{"EntityAlreadyExists", "ValidationException", "ThrottlingException", "InvalidParameterValue"}
		var found []model.Change
		// The feed keeps a few rows per principal, code, event and hour,
		// so many callers make the 10,000 rows.
		for caller := range 500 {
			for index := range 20 {
				found = append(found, failedChange(fmt.Sprintf("noise%03d-%02d", caller, index), now.Add(-time.Duration(caller*20+index)*100*time.Millisecond),
					fmt.Sprintf("arn:aws:iam::%s:role/pipeline-%03d", account, caller), codes[caller%len(codes)]))
			}
		}
		denials := []string{"AccessDenied", "AccessDeniedException", "Client.UnauthorizedOperation"}
		for index, code := range denials {
			found = append(found, failedChange(fmt.Sprintf("denied%d", index), now.Add(-time.Duration(index+1)*time.Hour), "arn:aws:iam::555500007777:role/recon", code))
		}
		if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
		if err != nil || !read.Complete || read.FailedCapped {
			t.Fatalf("10,000 failed writes and 3 denials: complete %v, failures capped %v, %v; want complete, not capped", read.Complete, read.FailedCapped, err)
		}
		var codesRead []string
		for _, change := range read.Changes {
			codesRead = append(codesRead, change.ErrorCode)
		}
		slices.Sort(codesRead)
		if want := slices.Sorted(slices.Values(denials)); !slices.Equal(codesRead, want) {
			t.Fatalf("read the failed attempts %v; want only the denials %v", codesRead, want)
		}
	})
}

// The rule read carries the feed's counts of denied calls summed per
// caller, API and clock hour over session classes, newest hour first, with
// the first and last counted minute: they hold the calls past the rows the
// feed keeps. Counts of other failures are not read.
func TestRuleReadCarriesDeniedCounts(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		provider := openBackend(t)
		c := &clock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
		store := New(provider, tenancy.DefaultOrgScope(), WithClock(c.Now))
		now := c.Now()
		const prober = "arn:aws:iam::555500007777:role/recon"
		var found []model.Change
		var counts []storage.AWSChangeCount
		for minute := range 90 {
			at := now.Add(-90*time.Minute + time.Duration(minute)*time.Minute)
			found = append(found, failedChange(fmt.Sprintf("denied%02d", minute), at, prober, "AccessDenied"))
			for _, session := range []string{"", "console"} {
				counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: "PutRolePolicy", Actor: prober, SessionClass: session,
					ErrorCode: "AccessDenied", Minute: at, Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: 80 + int64(minute%2)*5})
			}
			counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: "PutRolePolicy", Actor: prober,
				ErrorCode: "ThrottlingException", Minute: at, Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: 500})
		}
		if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Counts: counts, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
		if err != nil || !read.DeniedCountsComplete {
			t.Fatalf("denied counts complete %v, %v; want complete", read.DeniedCountsComplete, err)
		}
		want := []DeniedCount{
			{Principal: prober, ActorClass: model.ActorPipeline, EventName: "PutRolePolicy", ErrorCode: "AccessDenied", Hour: now.Add(-time.Hour),
				First: now.Add(-time.Hour), Last: now.Add(-time.Minute), Calls: 30*160 + 30*170},
			{Principal: prober, ActorClass: model.ActorPipeline, EventName: "PutRolePolicy", ErrorCode: "AccessDenied", Hour: now.Add(-2 * time.Hour),
				First: now.Add(-90 * time.Minute), Last: now.Add(-61 * time.Minute), Calls: 15*160 + 15*170},
		}
		if len(read.DeniedCounts) != len(want) {
			t.Fatalf("read %+v; want one group per clock hour, newest first: %+v", read.DeniedCounts, want)
		}
		for index := range want {
			got := read.DeniedCounts[index]
			if got.Principal != want[index].Principal || got.ActorClass != want[index].ActorClass || got.EventName != want[index].EventName ||
				got.ErrorCode != want[index].ErrorCode || !got.Hour.Equal(want[index].Hour) || !got.First.Equal(want[index].First) ||
				!got.Last.Equal(want[index].Last) || got.Calls != want[index].Calls {
				t.Fatalf("group %d = %+v; want %+v", index, got, want[index])
			}
		}
	})
}

// A stretch the feed recorded as not read marks the rule read skipped in
// the window it falls in: the last 25 hours for the denied attempts, the
// whole change window for the named events. A stretch read since is not
// skipped.
func TestRuleReadSaysWhereTheFeedSkipped(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                   string
		gap                    *ChangeGapLabel
		readSince              bool
		skipped, failedSkipped bool
	}{
		{"nothing skipped", nil, false, false, false},
		{"too busy an hour ago", &ChangeGapLabel{From: now.Add(-2 * time.Hour), To: now.Add(-time.Hour), Reason: GapTooBusy}, false, true, true},
		{"throttled three days ago", &ChangeGapLabel{From: now.Add(-73 * time.Hour), To: now.Add(-72 * time.Hour), Reason: GapChangesThrottled}, false, true, false},
		{"too busy, read since", &ChangeGapLabel{From: now.Add(-2 * time.Hour), To: now.Add(-time.Hour), Reason: GapTooBusy}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachBackend(t, func(t *testing.T) {
				store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
				poll := ChangePoll{Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}
				if tc.gap != nil {
					// The poll covered everything but the stretch it skipped.
					poll.Gaps = []ChangeGapLabel{*tc.gap}
					poll.Covered = []changes.Interval{{From: now.Add(-100 * time.Hour), To: tc.gap.From}, {From: tc.gap.To, To: now}}
				}
				if err := store.RecordChangePoll(account, region, poll); err != nil {
					t.Fatal(err)
				}
				if tc.readSince {
					if err := store.RecordChangePoll(account, region, ChangePoll{Read: []changes.Interval{{From: now.Add(-3 * time.Hour), To: now}}}); err != nil {
						t.Fatal(err)
					}
				}
				read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
				if err != nil || read.Skipped != tc.skipped || read.FailedSkipped != tc.failedSkipped {
					t.Fatalf("skipped %v, failed skipped %v, %v; want %v, %v", read.Skipped, read.FailedSkipped, err, tc.skipped, tc.failedSkipped)
				}
			})
		})
	}
}

// The rule read judges thinning against the configured keep: with a keep
// of 10, an hour of 10 denied rows for one API is thinned. Its counts make
// it counted; when the counts read hits its cap it is uncounted.
func TestRuleReadJudgesThinningAgainstTheKeep(t *testing.T) {
	const prober = "arn:aws:iam::555500007777:role/recon"
	for _, tc := range []struct {
		name      string
		counted   bool
		extra     int
		uncounted bool
	}{
		{"no counts", false, 0, true},
		{"counted", true, 0, false},
		{"counted, the group read capped", true, RuleDeniedGroupCap, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachBackend(t, func(t *testing.T) {
				now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
				store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }),
					WithOptions(func() Options { return Options{FailureKeep: 10} }))
				hour := now.Add(-time.Hour)
				var found []model.Change
				var counts []storage.AWSChangeCount
				for index := range 10 {
					found = append(found, failedChange(fmt.Sprintf("denied%02d", index), hour.Add(time.Duration(index)*time.Minute), prober, "AccessDenied"))
				}
				if tc.counted {
					for minute := range 10 {
						counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: "PutRolePolicy", Actor: prober, ErrorCode: "AccessDenied",
							Minute: hour.Add(time.Duration(minute) * time.Minute), Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: 40})
					}
				}
				// Other callers in the prober's hour, after it in the read
				// order, fill the group cap: the read keeps the prober's
				// group and says it is capped.
				for index := range tc.extra {
					counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: "PutRolePolicy",
						Actor: fmt.Sprintf("arn:aws:iam::999999999999:role/app-%05d", index), ErrorCode: "AccessDenied", Minute: hour.Add(5 * time.Minute),
						Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: 1})
				}
				if err := store.RecordChangePoll(account, region, ChangePoll{Found: found, Counts: counts, FailureKeep: 10,
					Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
					t.Fatal(err)
				}
				read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
				proberCounts := 0
				for _, count := range read.DeniedCounts {
					if count.Principal == prober {
						proberCounts++
					}
				}
				if tc.extra > 0 && (proberCounts == 0 || read.DeniedCountsComplete) {
					t.Fatalf("the capped count read holds %d of the prober's minutes, complete %v; want some, capped", proberCounts, read.DeniedCountsComplete)
				}
				if err != nil || read.FailureKeep != 10 || read.FailedUncounted != tc.uncounted {
					t.Fatalf("keep %d, uncounted %v (counts complete %v), %v; want keep 10, uncounted %v", read.FailureKeep, read.FailedUncounted,
						read.DeniedCountsComplete, err, tc.uncounted)
				}
			})
		})
	}
}

// withoutSkips is a store that reads changes but cannot say which
// stretches the feed skipped.
type withoutSkips struct {
	inventoryProvider
	storage.AWSChangeRowStore
	storage.AWSDeniedCallStore
}

// A store that cannot say which stretches the feed skipped reads as
// skipped everywhere: what it does not show is never taken as absent.
func TestRuleReadWithoutSkipsIsSkipped(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	provider := storage.NewMemory().(inventoryProvider)
	wrapped := withoutSkips{inventoryProvider: provider, AWSChangeRowStore: provider.(storage.AWSChangeRowStore), AWSDeniedCallStore: provider.(storage.AWSDeniedCallStore)}
	if _, ok := any(wrapped).(storage.AWSChangeSkipStore); ok {
		t.Fatal("the wrapped store still reads skips")
	}
	store := New(wrapped, tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
	if err := store.RecordChangePoll(account, region, ChangePoll{Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
		t.Fatal(err)
	}
	read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
	if err != nil || !read.Complete || !read.Skipped || !read.FailedSkipped {
		t.Fatalf("complete %v, skipped %v, failed skipped %v, %v; want complete rows, skipped both", read.Complete, read.Skipped, read.FailedSkipped, err)
	}
}

// maskedDenied is calls denied calls from an email-named caller with key,
// across apis, step apart from from.
func maskedDenied(id, key string, apis []string, calls int, from time.Time, step time.Duration) []model.Change {
	masked := "arn:aws:iam::" + account + ":user/" + changes.MaskedEmail
	out := make([]model.Change, 0, calls)
	for index := range calls {
		change := failedChange(fmt.Sprintf("%s-%04d", id, index), from.Add(time.Duration(index)*step), masked, "AccessDenied")
		change.EventName, change.Actor.Key, change.Actor.Class = apis[index%len(apis)], key, model.ActorPerson
		out = append(out, change)
	}
	return out
}

// Each email-named caller has its own keep: three callers in one hour,
// the third after the first two have used up what a shared keep would
// hold, each keep their own first rows per API. With no key loaded they
// share one keep, and the rule read says the hour is uncounted even with
// the masked ARN's counts read in full, as those counts are shared.
func TestMaskedCallersKeepTheirOwnRows(t *testing.T) {
	eight := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail", "PutUserPolicy", "UpdateLoginProfile"}
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	hour := now.Add(-2 * time.Hour)
	for _, tc := range []struct {
		name         string
		keyed, apart bool
	}{
		{"keyed, one poll", true, false},
		{"keyed, the third caller in a later poll", true, true},
		{"no key", false, false},
	} {
		keyed := tc.keyed
		t.Run(tc.name, func(t *testing.T) {
			eachBackend(t, func(t *testing.T) {
				store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
				key := func(name string) string {
					if keyed {
						return name
					}
					return ""
				}
				// One poll holds all three callers, kept against each other;
				// or the third caller comes in a later poll, kept against
				// the rows already stored.
				first := append(maskedDenied("a1", key("key-a1"), eight[:4], 80, hour.Add(time.Minute), time.Second),
					maskedDenied("a2", key("key-a2"), eight[4:], 80, hour.Add(3*time.Minute), time.Second)...)
				third := maskedDenied("b", key("key-b"), eight, 400, hour.Add(10*time.Minute), 5*time.Second)
				polls := [][]model.Change{append(first, third...)}
				if tc.apart {
					polls = [][]model.Change{first, third}
				}
				for _, calls := range polls {
					// The feed's counts of the masked ARN, read in full.
					sums := map[[2]string]int64{}
					for _, call := range calls {
						sums[[2]string{call.EventName, call.Time.Truncate(time.Minute).Format(time.RFC3339)}]++
					}
					var counts []storage.AWSChangeCount
					for cell, events := range sums {
						minute, _ := time.Parse(time.RFC3339, cell[1])
						counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: cell[0], Actor: calls[0].Actor.PrincipalARN,
							ErrorCode: "AccessDenied", Minute: minute, Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPerson), Events: events})
					}
					if err := store.RecordChangePoll(account, region, ChangePoll{Found: calls, Counts: counts, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
						t.Fatal(err)
					}
				}
				read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
				if err != nil {
					t.Fatal(err)
				}
				byKey := map[string]int{}
				for _, change := range read.Changes {
					byKey[change.Actor.Key]++
				}
				if keyed {
					if byKey["key-a1"] != 80 || byKey["key-a2"] != 80 || byKey["key-b"] != 160 {
						t.Fatalf("rows per caller = %v; want 80, 80 and the third caller's 20 per API, 160", byKey)
					}
					return
				}
				if len(read.Changes) != 160 || !read.FailedUncounted {
					t.Fatalf("no key: %d rows, uncounted %v; want one shared keep of 20 per API, 160 rows, uncounted", len(read.Changes), read.FailedUncounted)
				}
			})
		})
	}
}

// Each email-named caller's counts are its own: 1,000 denied calls to one
// API and another caller's 300 to the same API in the same minutes read as
// two groups of 1,000 and 300, and the hour is counted. Counted with no
// keyed hash, the callers share one count of 1,300 and the hour reads
// uncounted.
func TestMaskedCallersCountedApart(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	hour := now.Add(-2 * time.Hour)
	for _, keyed := range []bool{true, false} {
		t.Run(fmt.Sprintf("keyed %v", keyed), func(t *testing.T) {
			eachBackend(t, func(t *testing.T) {
				store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
				key := func(name string) string {
					if keyed {
						return name
					}
					return ""
				}
				calls := append(maskedDenied("a", key("key-a"), []string{"PutRolePolicy"}, 1000, hour, 3*time.Second),
					maskedDenied("b", key("key-b"), []string{"PutRolePolicy"}, 300, hour, 10*time.Second)...)
				sums := map[[3]string]int64{}
				for _, call := range calls {
					sums[[3]string{call.Actor.PrincipalARN, call.Actor.Key, call.Time.Truncate(time.Minute).Format(time.RFC3339)}]++
				}
				var counts []storage.AWSChangeCount
				for cell, events := range sums {
					minute, _ := time.Parse(time.RFC3339, cell[2])
					counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: "PutRolePolicy", Actor: cell[0], ActorKey: cell[1],
						ErrorCode: "AccessDenied", Minute: minute, Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPerson), Events: events})
				}
				if err := store.RecordChangePoll(account, region, ChangePoll{Found: calls, Counts: counts, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
					t.Fatal(err)
				}
				read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
				if err != nil {
					t.Fatal(err)
				}
				byKey := map[string]int64{}
				for _, group := range read.DeniedCounts {
					byKey[group.Key] += group.Calls
				}
				if keyed {
					if len(byKey) != 2 || byKey["key-a"] != 1000 || byKey["key-b"] != 300 || read.FailedUncounted {
						t.Fatalf("groups %v, uncounted %v; want 1,000 and 300 apart, counted", byKey, read.FailedUncounted)
					}
					return
				}
				if len(byKey) != 1 || byKey[""] != 1300 || !read.FailedUncounted {
					t.Fatalf("no key: groups %v, uncounted %v; want one shared 1,300, uncounted", byKey, read.FailedUncounted)
				}
			})
		})
	}
}

// deniedFrom is calls denied calls from principal across apis, step
// apart from from.
func deniedFrom(id, principal string, apis []string, calls int, from time.Time, step time.Duration) []model.Change {
	out := make([]model.Change, 0, calls)
	for index := range calls {
		change := failedChange(fmt.Sprintf("%s-%06d", id, index), from.Add(time.Duration(index)*step), principal, "AccessDenied")
		change.EventName = apis[index%len(apis)]
		out = append(out, change)
	}
	return out
}

// minuteCounts is the per-minute counts the collector writes for calls.
func minuteCounts(calls []model.Change) []storage.AWSChangeCount {
	type cell struct {
		name, actor string
		minute      time.Time
	}
	sums := map[cell]int64{}
	var order []cell
	for _, call := range calls {
		at := cell{call.EventName, call.Actor.PrincipalARN, call.Time.Truncate(time.Minute)}
		if sums[at] == 0 {
			order = append(order, at)
		}
		sums[at]++
	}
	out := make([]storage.AWSChangeCount, 0, len(order))
	for _, at := range order {
		out = append(out, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: at.name, Actor: at.actor, ErrorCode: "AccessDenied",
			Minute: at.minute, Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: sums[at]})
	}
	return out
}

// apiNames is count API names, Create000 on.
func apiNames(count int) []string {
	out := make([]string, count)
	for index := range out {
		out[index] = fmt.Sprintf("Create%03d", index)
	}
	return out
}

// A caller's busiest hour is read per caller, so other callers' denied
// calls never push it out: a burst of 36 calls straddling a clock hour
// behind one caller's 6,000, and 60 calls behind 70 callers making 300
// each, both read in full with their APIs. More callers than the read
// takes say so.
func TestRuleReadTakesEachCallersBusiestHour(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	quiet := "arn:aws:iam::" + account + ":role/stolen"
	edge := now.Add(-3 * time.Hour).Truncate(time.Hour)
	straddle := append(deniedFrom("p1a", quiet, six, 18, edge.Add(-2*time.Minute), 5*time.Second),
		deniedFrom("p1b", quiet, six, 18, edge.Add(10*time.Second), 5*time.Second)...)
	straddle = append(straddle, deniedFrom("p2", "arn:aws:iam::"+account+":role/throwaway", apiNames(300), 6000, edge.Add(5*time.Minute), 100*time.Millisecond)...)
	start := now.Add(-3 * time.Hour)
	many := deniedFrom("p1", quiet, six, 60, start, 2*time.Second)
	for caller := range 70 {
		many = append(many, deniedFrom(fmt.Sprintf("m%02d", caller), fmt.Sprintf("arn:aws:iam::%s:role/a-%02d", account, caller), apiNames(300), 300,
			start.Add(5*time.Minute+time.Duration(caller)*10*time.Second), 20*time.Millisecond)...)
	}
	for _, tc := range []struct {
		name  string
		calls []model.Change
		want  int64
	}{
		{"a burst straddling the hour behind one flood", straddle, 36},
		{"a burst behind 70 callers", many, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachBackend(t, func(t *testing.T) {
				store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
				if err := store.RecordChangePoll(account, region, ChangePoll{Found: tc.calls, Counts: minuteCounts(tc.calls),
					Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
					t.Fatal(err)
				}
				read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
				if err != nil {
					t.Fatal(err)
				}
				var calls int64
				apis := map[string]bool{}
				for _, minute := range read.DeniedMinutes {
					if minute.Principal == quiet {
						calls += minute.Calls
						apis[minute.EventName] = true
					}
				}
				if read.FailedCallersCapped || calls != tc.want || len(apis) != 6 {
					t.Fatalf("the quiet caller's busiest hour = %d calls across %d APIs, callers capped %v; want %d across 6, all callers read",
						calls, len(apis), read.FailedCallersCapped, tc.want)
				}
			})
		})
	}
	t.Run("more callers than the read takes", func(t *testing.T) {
		eachBackend(t, func(t *testing.T) {
			// A cap of 3 callers: 3 callers that could make a burst, 20
			// calls to 5 APIs each, and one more with 25. The read keeps
			// the highest totals and says it is capped.
			const callerCap = 3
			store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
			store.deniedCaps = deniedCaps{callers: callerCap}
			var counts []storage.AWSChangeCount
			for caller := range callerCap + 1 {
				per := int64(4)
				if caller == callerCap {
					per = 5
				}
				for _, api := range six[:5] {
					counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: api,
						Actor: fmt.Sprintf("arn:aws:iam::%s:role/c-%05d", account, caller), ErrorCode: "AccessDenied", Minute: now.Add(-time.Hour),
						Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: per})
				}
			}
			if err := store.RecordChangePoll(account, region, ChangePoll{Counts: counts, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
				t.Fatal(err)
			}
			read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
			if err != nil || !read.FailedCallersCapped {
				t.Fatalf("callers capped %v, %v; want capped", read.FailedCallersCapped, err)
			}
			top := fmt.Sprintf("arn:aws:iam::%s:role/c-%05d", account, callerCap)
			if !slices.ContainsFunc(read.DeniedMinutes, func(minute DeniedMinute) bool { return minute.Principal == top }) {
				t.Fatal("the caller with the highest total was left out of the capped read")
			}
		})
	})
	t.Run("more minutes than one caller's read takes", func(t *testing.T) {
		eachBackend(t, func(t *testing.T) {
			// A cap of 30 minutes per caller: one caller with 45 counted
			// minutes per API is read capped, its newest 30.
			const minuteCap = 30
			store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
			store.deniedCaps = deniedCaps{minutes: minuteCap}
			var counts []storage.AWSChangeCount
			apis := apiNames(15)
			for minute := range minuteCap/len(apis) + 1 {
				for _, api := range apis {
					counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: api, Actor: quiet, ErrorCode: "AccessDenied",
						Minute: now.Add(-24 * time.Hour).Add(time.Duration(minute) * time.Minute), Service: "iam", EventSource: "iam.amazonaws.com",
						ActorClass: string(model.ActorPipeline), Events: 1})
				}
			}
			if err := store.RecordChangePoll(account, region, ChangePoll{Counts: counts, Covered: []changes.Interval{{From: now.Add(-25 * time.Hour), To: now}}}); err != nil {
				t.Fatal(err)
			}
			read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
			if err != nil || read.FailedCallersCapped || !read.DeniedMinutesCapped[DeniedCallerID{Principal: quiet}] || len(read.DeniedMinutes) != minuteCap {
				t.Fatalf("callers capped %v, minutes capped %v, %d minutes, %v; want this caller's minutes capped at %d", read.FailedCallersCapped,
					read.DeniedMinutesCapped, len(read.DeniedMinutes), err, minuteCap)
			}
			for _, minute := range read.DeniedMinutes {
				if minute.Minute.Before(now.Add(-24 * time.Hour).Add(time.Minute)) {
					t.Fatalf("read minute %v; want only the newest", minute.Minute)
				}
			}
		})
	})
}

// The per-minute read stays within its budget over all callers: with a
// budget of ten callers at the per-caller cap, eleven such callers are
// read busiest first, the ten busiest in full, and the least busy is
// capped with none of its minutes read.
func TestDeniedMinutesStayWithinTheBudget(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	apis := apiNames(10)
	const minuteCap, budget = 30, 10 * 30
	const callers = budget/minuteCap + 1
	eachBackend(t, func(t *testing.T) {
		store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(func() time.Time { return now }))
		store.deniedCaps = deniedCaps{minutes: minuteCap, cells: budget}
		caller := func(index int) string { return fmt.Sprintf("arn:aws:iam::%s:role/c-%02d", account, index) }
		var counts []storage.AWSChangeCount
		for index := range callers {
			for minute := range minuteCap / len(apis) {
				for _, api := range apis {
					// Caller 0 is the least busy.
					counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: api, Actor: caller(index), ErrorCode: "AccessDenied",
						Minute: now.Add(-24 * time.Hour).Add(time.Duration(minute) * time.Minute), Service: "iam", EventSource: "iam.amazonaws.com",
						ActorClass: string(model.ActorPipeline), Events: int64(index + 1)})
				}
			}
		}
		if err := store.RecordChangePoll(account, region, ChangePoll{Counts: counts, Covered: []changes.Interval{{From: now.Add(-25 * time.Hour), To: now}}}); err != nil {
			t.Fatal(err)
		}
		read, err := store.RuleChangesRead(context.Background(), account, []string{"CreateLoginProfile"}, now.Add(-14*24*time.Hour), now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		byCaller := map[string]int{}
		for _, minute := range read.DeniedMinutes {
			byCaller[minute.Principal]++
		}
		if len(read.DeniedMinutes) > budget || read.FailedCallersCapped || len(read.DeniedMinutesCapped) != 1 ||
			!read.DeniedMinutesCapped[DeniedCallerID{Principal: caller(0)}] || byCaller[caller(0)] != 0 {
			t.Fatalf("%d minutes, callers capped %v, minutes capped %v; want at most %d minutes and only the least busy caller capped, unread",
				len(read.DeniedMinutes), read.FailedCallersCapped, read.DeniedMinutesCapped, budget)
		}
		for index := 1; index < callers; index++ {
			if byCaller[caller(index)] != minuteCap {
				t.Fatalf("caller %d read %d minutes; want all %d", index, byCaller[caller(index)], minuteCap)
			}
		}
	})
}
