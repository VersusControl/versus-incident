package awsreplicas

// The trust replicas test runs the unknown-account trust rule on two
// replicas of the real server binary sharing one Postgres database, with
// the same in-code fake AWS estate as identity_test.go. It checks that a
// role trust is one issue per connected account and unknown account
// (never one per role, never one per replica), that an issue stored under
// the earlier per-role key resolves on the next complete evaluation, even
// when the other replica takes over the evaluation, and that expired
// sessions read as the server's credentials (no_server_identity) on every
// unit, the EC2 ones (RequestExpired) included, without resolving anything.
//
// It skips unless the variables reliability_test.go lists are set.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// legacyTrust is an issue as the earlier per-role trust rule stored it:
// one row per role, the role's ARN as the owner.
type legacyTrust struct {
	account, unknown, path, role, state string
}

func (l legacyTrust) arn() string {
	return "arn:aws:iam::" + l.account + ":role" + l.path + l.role
}

func (l legacyTrust) id() string {
	return issues.IssueID(trustRule, issues.OwnerKey(l.account, l.arn()))
}

func (l legacyTrust) title() string { return "Role " + l.role + " trusts unknown account " + l.unknown }

// trustKey is the per-account key of the trust issue on one unknown
// account.
func trustKey(account, unknown string) string {
	return issues.IssueID(trustRule, issues.OwnerKey(account, unknown))
}

var twelveDigitOwner = regexp.MustCompile(`^\d{12}$`)

// trustPairs maps "account unknown" to the issue IDs listed for it.
func trustPairs(items []listedIssue) map[string][]string {
	out := map[string][]string{}
	for _, item := range itemsOfRules(items, trustRule) {
		key := item.Account + " " + item.Owner
		out[key] = append(out[key], item.ID)
	}
	return out
}

// TestAWSTrustIssuesPerAccountOnTwoReplicas connects the four estate
// accounts through replica A with the organization unreadable and no
// account labelled, replica B running on the same database. Every
// connected account's landing-zone roles trust the management and security
// tooling accounts, and the data account's roles trust the vendor and the
// outside account (two roles), so there are exactly ten trust issues: one
// per connected account and unknown account, keyed by both, the data
// account's outside trust titled "2 roles trust unknown account". Both
// replicas list the same issues at every sample, and each was opened once.
//
// Issues stored under the earlier per-role key (an open one and an
// acknowledged one) are then written beside them, and the replica that has
// been evaluating is killed: the other replica takes over and the next
// complete evaluation resolves each per-role issue once ("not found in a
// complete read") while the per-account issues stay open. The killed
// replica comes back and two more evaluations change nothing.
//
// Last, every AWS answer turns into an expired session (RequestExpired on
// EC2, ExpiredToken elsewhere): each failed unit reads no_server_identity,
// and nothing resolves or is sent. A 30-second health cadence (a documented
// setting) keeps the evaluations about a minute apart.
func TestAWSTrustIssuesPerAccountOnTwoReplicas(t *testing.T) {
	s := newReliabilitySetup(t, "trust-replicas")
	s.health = "30s"
	s.out.put("health_interval", s.health)
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	front.deny("organizations:DescribeOrganization")
	accounts := fakeaws.EstateAccounts()
	// Every account has a report two hours old, so the first-read summary
	// is not held for the hub (see the estate test).
	sim := newReportSim(20 * time.Second)
	sim.present(2*time.Hour, accounts...)
	front.setReports(sim)

	a := newReplica(t, s.root, "replica-a", nil)
	t.Cleanup(a.stop)
	b := newReplica(t, s.root, "replica-b", nil)
	t.Cleanup(b.stop)
	var passwordA, passwordB string
	apiA := s.start(a, front, &passwordA)
	apiB := s.start(b, front, &passwordB)
	replicas := map[string]*replica{a.name: a, b.name: b}
	apis := map[string]session{a.name: apiA, b.name: apiB}
	started := time.Now().UTC()
	for _, account := range accounts {
		apiA.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}

	// The wanted trust issues: one per connected account and unknown
	// account.
	wantPairs := map[string]string{}
	for _, account := range accounts {
		for _, unknown := range []string{fakeaws.EstateManagement, fakeaws.EstateSecurityTooling} {
			wantPairs[account+" "+unknown] = trustKey(account, unknown)
		}
	}
	wantPairs[fakeaws.EstateData+" "+fakeaws.EstateVendor] = trustKey(fakeaws.EstateData, fakeaws.EstateVendor)
	wantPairs[fakeaws.EstateData+" "+fakeaws.EstateOutside] = trustKey(fakeaws.EstateData, fakeaws.EstateOutside)
	legacy := []legacyTrust{
		{fakeaws.EstateHub, fakeaws.EstateManagement, "/", "lz-admin", "open"},
		{fakeaws.EstateData, fakeaws.EstateVendor, "/", "vendor-monitoring", "open"},
		{fakeaws.EstateData, fakeaws.EstateOutside, "/", "gha-etl-deploy", "acknowledged"},
		{fakeaws.EstateData, fakeaws.EstateOutside, "/service-role/", "batch-export", "open"},
	}
	legacyIDs := map[string]bool{}
	for _, l := range legacy {
		legacyIDs[l.id()] = true
	}

	var failures, violations []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	// sample reads the list on every running replica and checks the
	// invariants that hold at every moment: no two trust issues on the same
	// account and unknown account, every per-account issue keyed by both,
	// no trust issue owned by a role except the per-role rows written
	// below, and the two replicas agreeing (a difference counts only when
	// the first replica's list did not move between the two reads).
	samples := 0
	sample := func(phase string) map[string][]listedIssue {
		samples++
		now := time.Now().UTC().Format(time.RFC3339)
		lists := map[string][]listedIssue{}
		names := make([]string, 0, len(replicas))
		for name, r := range replicas {
			if r.cmd != nil {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			lists[name] = itemsOfRules(apis[name].issues(t).Items, trustRule)
		}
		for name, items := range lists {
			for pair, ids := range trustPairs(items) {
				var current []string
				for _, id := range ids {
					if !legacyIDs[id] {
						current = append(current, id)
					}
				}
				if len(current) > 1 {
					violations = append(violations, fmt.Sprintf("%s %s %s: %d trust issues on %s: %v", now, phase, name, len(current), pair, current))
				}
			}
			for _, item := range items {
				if legacyIDs[item.ID] {
					continue
				}
				if !twelveDigitOwner.MatchString(item.Owner) {
					violations = append(violations, fmt.Sprintf("%s %s %s: trust issue owned by %q, not an account: %s", now, phase, name, item.Owner, item))
				} else if item.ID != trustKey(item.Account, item.Owner) {
					violations = append(violations, fmt.Sprintf("%s %s %s: trust issue %s not keyed by account and unknown account: %s", now, phase, name, item.ID, item))
				}
			}
		}
		if len(names) == 2 {
			first, second := idsOfItems(lists[names[0]]), idsOfItems(lists[names[1]])
			if !sameSet(first, second) {
				again := idsOfItems(itemsOfRules(apis[names[0]].issues(t).Items, trustRule))
				if sameSet(first, again) {
					violations = append(violations, fmt.Sprintf("%s %s: replicas disagree: %s %v, %s %v", now, phase, names[0], first, names[1], second))
				}
			}
		}
		return lists
	}
	// evaluated counts the evaluations of every account across both
	// replicas.
	evaluated := func() map[string]int {
		out := map[string]int{}
		for _, account := range accounts {
			out[account] = s.gate.count(a.name, account) + s.gate.count(b.name, account)
		}
		return out
	}
	waitAny := func(n int, what string) {
		from := evaluated()
		waitFor(t, what, reliabilityGuard, func() bool {
			sample(what)
			now := evaluated()
			for account, count := range from {
				if now[account] < count+n {
					return false
				}
			}
			return true
		})
	}
	listed := func(items []listedIssue) map[string]listedIssue {
		out := map[string]listedIssue{}
		for _, item := range items {
			out[item.ID] = item
		}
		return out
	}

	// 1. The first read on two replicas.
	var firstLists map[string][]listedIssue
	reached := sampleUntil(t, reliabilityGuard, func() bool {
		firstLists = sample("first read")
		for _, items := range firstLists {
			got := listed(items)
			for _, id := range wantPairs {
				if _, ok := got[id]; !ok {
					return false
				}
			}
		}
		return true
	})
	waitAny(1, "one more evaluation of every account after the first read")
	firstLists = sample("after the first read")
	for name, items := range firstLists {
		got := listed(items)
		if !reached || len(items) != len(wantPairs) {
			fail("%s after the first read lists %d trust issues, want %d (one per account and unknown account): %v", name, len(items), len(wantPairs), itemStrings(items))
		}
		for pair, id := range wantPairs {
			item, ok := got[id]
			if !ok {
				fail("%s: no trust issue keyed by %s", name, pair)
				continue
			}
			if item.State != "open" {
				fail("%s: %s is %s, want open", name, item, item.State)
			}
		}
		outside := got[wantPairs[fakeaws.EstateData+" "+fakeaws.EstateOutside]]
		if outside.Title != "2 roles trust unknown account "+fakeaws.EstateOutside {
			fail("%s: the outside account's trust issue is titled %q, want one issue for both roles", name, outside.Title)
		}
	}
	trustIDs := make([]string, 0, len(wantPairs))
	for _, id := range wantPairs {
		trustIDs = append(trustIDs, id)
	}
	sort.Strings(trustIDs)
	opened := s.db.texts(`SELECT issue_id || ' ' || count(*) FROM aws_issue_events WHERE kind = 'opened' AND issue_id = ANY($1) GROUP BY issue_id ORDER BY 1`, trustIDs)
	for _, row := range opened {
		if !strings.HasSuffix(row, " 1") {
			fail("a trust issue was opened more than once: %s", row)
		}
	}
	if len(opened) != len(trustIDs) {
		fail("opened events for %d of the %d trust issues: %v", len(opened), len(trustIDs), opened)
	}
	firstEvaluations := map[string]map[string]int{a.name: s.gate.evaluations(a.name, accounts), b.name: s.gate.evaluations(b.name, accounts)}
	s.out.put("first_read", map[string]any{"reached": reached, "lists": map[string][]string{a.name: itemStrings(firstLists[a.name]), b.name: itemStrings(firstLists[b.name])},
		"opened_events": opened, "evaluations": firstEvaluations})

	// 2. Issues stored under the per-role key, then the evaluating replica
	// is killed.
	baseLark, basePages := len(s.lark.messages()), s.pages.count()
	for _, l := range legacy {
		source := trustKey(l.account, l.unknown)
		result, err := s.db.db.Exec(`INSERT INTO aws_issues (org_id, id, rule, kind, severity, tier, state, confirm, account_id, region, owner, group_id, title,
			since, first_seen, opened_at, resolved_at, rejected_at, review_on, version, updated_at, payload)
			SELECT org_id, $1, rule, kind, severity, tier, $2, confirm, account_id, region, $3, group_id, $4,
			since, first_seen - interval '30 days', opened_at - interval '30 days', NULL, NULL, NULL, 1, now(), payload
			FROM aws_issues WHERE id = $5`, l.id(), l.state, l.arn(), l.title(), source)
		if err != nil {
			t.Fatalf("store the per-role issue %s: %v", l.arn(), err)
		}
		if n, _ := result.RowsAffected(); n != 1 {
			t.Fatalf("store the per-role issue %s: %d rows from %s", l.arn(), n, source)
		}
	}
	stored := s.db.texts(`SELECT id || ' ' || state || ' ' || owner FROM aws_issues WHERE id = ANY($1) ORDER BY owner`, keysOf(legacyIDs))
	holder, survivor := a, b
	if total(firstEvaluations[b.name]) > total(firstEvaluations[a.name]) {
		holder, survivor = b, a
	}
	inserted := time.Now().UTC()
	holder.kill()
	survivorFrom := s.gate.evaluations(survivor.name, accounts)
	waitFor(t, "the surviving replica to evaluate every account twice", reliabilityGuard, func() bool {
		sample("per-role rows, one replica")
		for account, count := range survivorFrom {
			if s.gate.count(survivor.name, account) < count+2 {
				return false
			}
		}
		return true
	})
	legacyResolved := sampleUntil(t, reliabilityGuard, func() bool {
		sample("per-role rows resolving")
		return s.db.count(`SELECT count(*) FROM aws_issues WHERE id = ANY($1) AND state = 'resolved'`, keysOf(legacyIDs)) == len(legacy)
	})
	legacyStates := s.db.texts(`SELECT owner || ' ' || state FROM aws_issues WHERE id = ANY($1) ORDER BY owner`, keysOf(legacyIDs))
	legacyEvents := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE issue_id = ANY($1) ORDER BY at, seq`, keysOf(legacyIDs))
	if !legacyResolved {
		fail("the per-role trust issues did not all resolve: %v", legacyStates)
	}
	for _, l := range legacy {
		var resolvedEvents []string
		for _, event := range legacyEvents {
			if strings.HasPrefix(event, l.id()+" resolved ") {
				resolvedEvents = append(resolvedEvents, event)
			}
		}
		if len(resolvedEvents) != 1 || !strings.HasSuffix(resolvedEvents[0], " resolved not found in a complete read") {
			fail("the per-role issue of %s (%s) has resolve events %v; want one, not found in a complete read", l.arn(), l.state, resolvedEvents)
		}
	}
	afterLegacy := sample("per-role rows resolved")
	for _, items := range afterLegacy {
		for _, item := range items {
			if legacyIDs[item.ID] {
				fail("a resolved per-role issue is still listed: %s", item)
			}
		}
	}
	if moved := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('resolved', 'regressed') AND issue_id = ANY($1)`, trustIDs); len(moved) > 0 {
		fail("per-account trust issues resolved or regressed: %v", moved)
	}
	if s.pages.count() != basePages {
		fail("resolving the per-role issues sent %d pages", s.pages.count()-basePages)
	}
	s.out.put("per_role", map[string]any{"stored": stored, "killed": holder.name, "survivor": survivor.name, "inserted_at": inserted,
		"resolved_after": time.Since(inserted).Round(time.Second).String(), "states": legacyStates, "events": legacyEvents,
		"messages_since": s.lark.messages()[baseLark:], "pages_since": s.pages.count() - basePages,
		"survivor_evaluations": s.gate.evaluations(survivor.name, accounts)})

	// 3. The killed replica comes back; two more evaluations change nothing.
	if holder == a {
		apis[a.name] = s.start(a, front, &passwordA)
	} else {
		apis[b.name] = s.start(b, front, &passwordB)
	}
	waitAny(2, "two evaluations with both replicas back")
	both := sample("both replicas back")
	for name, items := range both {
		got := listed(items)
		if len(items) != len(wantPairs) {
			fail("%s with both replicas back lists %d trust issues, want %d: %v", name, len(items), len(wantPairs), itemStrings(items))
		}
		for pair, id := range wantPairs {
			if item, ok := got[id]; !ok || item.State != "open" {
				fail("%s with both replicas back: %s is %v", name, pair, item)
			}
		}
	}
	evaluations := map[string]map[string]int{a.name: s.gate.evaluations(a.name, accounts), b.name: s.gate.evaluations(b.name, accounts)}
	for name, counts := range evaluations {
		if total(counts) == 0 {
			fail("replica %s never evaluated: %v", name, evaluations)
		}
	}
	s.out.put("both_back", map[string]any{"lists": map[string][]string{a.name: itemStrings(both[a.name]), b.name: itemStrings(both[b.name])}, "evaluations": evaluations})

	// 4. Every session expires.
	expiredLark, expiredPages := len(s.lark.messages()), s.pages.count()
	opsBefore, _ := front.counts()
	fake.SetExpiredToken(true)
	expired := time.Now().UTC()
	waitFor(t, "every account's EC2 unit to fail after the sessions expired", reliabilityGuard, func() bool {
		sample("sessions expired")
		for _, account := range accounts {
			if s.db.count(`SELECT count(*) FROM aws_sync_units WHERE account = $1 AND service = 'ec2' AND attempted_at >= $2 AND error_code <> ''`, account, expired) == 0 {
				return false
			}
		}
		return true
	})
	waitAny(2, "two evaluations with the sessions expired")
	codes := s.db.texts(`SELECT account || ' ' || region || ' ' || service || ' ' || error_code FROM aws_sync_units WHERE attempted_at >= $1 AND error_code <> '' ORDER BY 1`, expired)
	opsAfter, _ := front.counts()
	ec2Calls := int64(0)
	for key, value := range opsAfter {
		if strings.HasPrefix(key, "ec2:") {
			ec2Calls += value - opsBefore[key]
		}
	}
	for _, row := range codes {
		if !strings.HasSuffix(row, " no_server_identity") {
			fail("with the sessions expired a unit failed with another code: %s", row)
		}
	}
	if ec2Calls == 0 {
		fail("with the sessions expired no EC2 call reached AWS, so no RequestExpired answer was read")
	}
	expiredList := sample("sessions expired, after two evaluations")
	for name, items := range expiredList {
		if len(items) != len(wantPairs) {
			fail("%s with the sessions expired lists %d trust issues, want %d: %v", name, len(items), len(wantPairs), itemStrings(items))
		}
	}
	movedExpired := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('resolved', 'regressed') AND at >= $1`, expired)
	if len(movedExpired) > 0 {
		fail("with the sessions expired issues resolved or regressed: %v", movedExpired)
	}
	// The reads that fail send coverage notices (one per open high or
	// critical issue whose input is no longer read, at most once across
	// the two replicas); nothing else is sent, no page, and no notice says
	// a permission was removed: the session expired.
	notices := s.lark.messages()[expiredLark:]
	open := apis[survivor.name].issues(t).Items
	named := map[string]int{}
	for _, notice := range notices {
		if !strings.Contains(notice, "Coverage notice") {
			fail("with the sessions expired a message other than a coverage notice was sent: %.400q", notice)
			continue
		}
		if strings.Contains(notice, "permission removed") || strings.Contains(notice, " back to the Versus read role") {
			fail("with the sessions expired a coverage notice says a permission was removed: %.400q", notice)
		}
		for _, item := range open {
			if (item.Severity == "high" || item.Severity == "critical") && strings.Contains(notice, item.Title) {
				named[item.ID]++
			}
		}
	}
	for id, count := range named {
		if count > 1 {
			fail("with the sessions expired issue %s was named by %d coverage notices, want 1", id, count)
		}
	}
	if s.pages.count() != expiredPages {
		fail("with the sessions expired %d pages were sent", s.pages.count()-expiredPages)
	}
	fake.SetExpiredToken(false)

	if len(violations) > 0 {
		fail("%d sample violations in %d samples; first: %s", len(violations), samples, violations[0])
	}
	kinds := kindsOf(s.lark.messages())
	s.out.put("expired", map[string]any{"failed_units": codes, "ec2_calls": ec2Calls, "moved": movedExpired, "notices": notices, "noticed_issues": named})
	s.out.put("summary", map[string]any{"samples": samples, "violations": violations, "started": started,
		"summaries": len(kinds.summaries), "singles": len(kinds.singles), "digests": len(kinds.digests), "pages": s.pages.count(),
		"server_logs": []string{a.dir, b.dir}, "failures": failures})
}

func total(counts map[string]int) int {
	n := 0
	for _, count := range counts {
		n += count
	}
	return n
}

func keysOf(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
