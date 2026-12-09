package awsreplicas

// The exposure tests run the AWS exposure rules end to end on the same
// harness as the reliability tests (reliability_test.go): a real server
// binary on one Postgres database, the estate accounts connected through
// the Settings wizard, the in-code fake AWS behind a front in this process.
//
// TestAWSEstateIssuesEndToEnd (reliability_test.go) holds the estate's
// exposure issues beside its reliability ones; the tests here add node
// churn behind an exposed security group, the previous release's reader
// policy, and a day of the sizing account's collection read back through
// the cost card.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/callcost"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// exposureRules are the S2 rule IDs.
var exposureRules = []string{
	"internet-path-sensitive-port", "eks-endpoint-public", "public-bucket", "function-url-no-auth", "api-no-auth",
	"public-snapshot-image", "public-db-snapshot", "public-repository",
}

const sshPathRule = "internet-path-sensitive-port"

// estateCluster is the cluster name each estate account runs.
var estateCluster = map[string]string{
	fakeaws.EstateHub: "estate-hub", fakeaws.EstateWorkloads: "estate-wkl", fakeaws.EstateShared: "estate-shr", fakeaws.EstateData: "estate-dat",
}

// exposureWant are the 9 exposure issues of the fake estate
// (pkg/aws/rules/exposure_estate_test.go).
var exposureWant = func() []wantIssue {
	out := []wantIssue{
		// High on its own; critical with the bastion behind it, whose
		// known-exploited vulnerability Inspector reports.
		{fakeaws.EstateHub, sshPathRule, "critical", regexp.MustCompile(`^Internet path to port 22 through security group ` + fakeaws.WorldAdminGroup + `$`), false},
		{fakeaws.EstateData, "public-bucket", "high", regexp.MustCompile(`^Bucket ` + fakeaws.EstatePublicBucket + ` is public$`), false},
		{fakeaws.EstateData, "public-snapshot-image", "high", regexp.MustCompile(`^EBS snapshot ` + fakeaws.EstatePublicSnapshot + ` is public$`), false},
		{fakeaws.EstateShared, "public-snapshot-image", "medium", regexp.MustCompile(`^Machine image ` + fakeaws.EstatePublicImage + ` is public$`), false},
		{fakeaws.EstateWorkloads, "api-no-auth", "medium", regexp.MustCompile(`^API versus-api takes calls with no authentication at the gateway$`), false},
	}
	for _, account := range fakeaws.EstateAccounts() {
		out = append(out, wantIssue{account, "eks-endpoint-public", "medium",
			regexp.MustCompile(`^Cluster ` + estateCluster[account] + ` API endpoint accepts connections from the whole internet$`), false})
	}
	return out
}()

// exposureOwners are the stable owners of the exposure issues, by the
// wanted issue: the security group and port for an interface path (H2),
// the resource's ARN otherwise.
var exposureOwners = func() map[string]*regexp.Regexp {
	out := map[string]*regexp.Regexp{}
	for _, w := range exposureWant {
		var owner string
		switch {
		case w.rule == sshPathRule:
			owner = `(^|/)` + fakeaws.WorldAdminGroup + `#port/22$`
		case w.rule == "public-bucket":
			owner = `^arn:aws:s3:::` + fakeaws.EstatePublicBucket + `$`
		case w.rule == "public-snapshot-image" && w.severity == "high":
			// EC2 snapshot and image ARNs carry no account, as AWS writes them.
			owner = `^arn:aws:ec2:` + fakeaws.EstateHomeRegion + `::snapshot/` + fakeaws.EstatePublicSnapshot + `$`
		case w.rule == "public-snapshot-image":
			owner = `^arn:aws:ec2:` + fakeaws.EstateHomeRegion + `::image/` + fakeaws.EstatePublicImage + `$`
		case w.rule == "api-no-auth":
			owner = `^arn:aws:apigateway:` + fakeaws.EstateHomeRegion + `::/restapis/` + fakeaws.EstateOpenAPI + `$`
		case w.rule == "eks-endpoint-public":
			owner = `^arn:aws:eks:` + fakeaws.EstateHomeRegion + `:` + w.account + `:cluster/` + estateCluster[w.account] + `$`
		}
		out[w.String()] = regexp.MustCompile(owner)
	}
	return out
}()

// allEstateWant is every estate issue: reliability, exposure, identity
// and leftovers, then the imported findings and the key scheduled for
// deletion (findings_activity_test.go), which need no change event.
func allEstateWant() []wantIssue {
	return append(append(append(slices.Clone(estateWant), exposureWant...), identityWant...), findingsWant...)
}

// estateNegatives are the real-shape exposure negatives of the estate: a
// listed issue that names one is a false alarm.
var estateNegatives = []string{
	fakeaws.EstateNodeENI, fakeaws.EstateNodeGroup, // public EKS node behind the cluster group
	fakeaws.WorldSecurityGroup, "eni-0a1b2c3d", "port 443", // 443-only web hosts
	"edge-public", "port 80", // the internet-facing load balancer on 80 and 443
	fakeaws.ForeignPublicSnapshot,          // another account's public snapshot
	fakeaws.EstateDataDBGroup, "port 5432", // open to the world with no public path
	fakeaws.EstateSharedSnapshot,                          // shared with one named account
	"shr-ci-cache-9d0e1f", "dat-archive-5d6e7f", "assets", // blocks off, nothing public
}

func negativesListed(items []listedIssue) []string {
	var out []string
	for _, item := range items {
		for _, negative := range estateNegatives {
			if strings.Contains(item.Title, negative) || strings.Contains(item.Owner, negative) {
				out = append(out, negative+": "+item.String())
			}
		}
	}
	return out
}

func ownersOf(matched map[int]listedIssue, want []wantIssue) map[string]string {
	out := map[string]string{}
	for index, item := range matched {
		if index >= len(estateWant) {
			out[want[index].String()] = item.Owner
		}
	}
	return out
}

// onlyFunctionURLsNotAssessed reports whether every exposure row is the
// function URL rule naming exactly lambda:ListFunctionUrlConfigs.
func onlyFunctionURLsNotAssessed(rows []string) bool {
	for _, row := range rows {
		if !strings.Contains(row, " function-url-no-auth ") || !strings.HasSuffix(row, " add=lambda:ListFunctionUrlConfigs") {
			return false
		}
	}
	return true
}

// ---- node churn behind the exposed security group ----

// nodeGeneration is what the front serves in the hub bastion's place:
// nodes new instances, each with its own interface and public address,
// behind the SSH group, and the previous generation's instances listed as
// terminated (EC2 lists them for about an hour, with no address).
type nodeGeneration struct {
	gen, nodes, previous int
}

// churnNode names one node of a generation; generation 0 is the estate's
// own bastion.
func churnNode(gen, n int) (instance, eni, ip string) {
	if gen == 0 {
		return fakeaws.EstateBastion, fakeaws.EstateBastionENI, estateBastionIP
	}
	return fmt.Sprintf("i-0c4a%04d%09d", gen, n), fmt.Sprintf("eni-0c4a%04d%09d", gen, n), fmt.Sprintf("198.51.100.%d", 40+4*gen+n)
}

const estateBastionIP = "198.51.100.7"

func (f *estateFront) setChurn(g nodeGeneration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.churn = &g
}

// servedOf counts the answers of one operation rewritten for gen.
func (f *estateFront) servedOf(operation string, gen int) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.served[fmt.Sprintf("%s#%d", operation, gen)]
}

func (f *estateFront) churnFailures() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.churnFailed
}

// serveChurned answers the hub's instance or interface list from the fake
// with the bastion replaced by the generation's nodes. Only the home
// Region holds the bastion; other Regions pass through.
func (f *estateFront) serveChurned(writer http.ResponseWriter, request *http.Request, operation string, g nodeGeneration) {
	recorder := httptest.NewRecorder()
	f.fake.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(body, fakeaws.EstateBastion) {
		relay(writer, recorder, recorder.Body.Bytes())
		return
	}
	out, ok := "", false
	switch operation {
	case "DescribeInstances":
		out, ok = churnInstances(body, g)
	case "DescribeNetworkInterfaces":
		out, ok = churnInterfaces(body, g)
	}
	f.mu.Lock()
	if ok {
		f.served[fmt.Sprintf("%s#%d", operation, g.gen)]++
	} else {
		f.churnFailed++
	}
	f.mu.Unlock()
	if !ok {
		out = body
	}
	relay(writer, recorder, []byte(out))
}

func churnInstances(body string, g nodeGeneration) (string, bool) {
	const open, end = "<instancesSet><item>", "</item></instancesSet>"
	start, stop := strings.Index(body, open), strings.Index(body, end)
	if start < 0 || stop < start {
		return "", false
	}
	template := body[start+len(open) : stop]
	const running = "<instanceState><code>16</code><name>running</name></instanceState>"
	if !strings.Contains(template, running) || !strings.Contains(template, "<ipAddress>"+estateBastionIP+"</ipAddress>") {
		return "", false
	}
	var items []string
	for n := 0; n < g.previous; n++ {
		instance, _, _ := churnNode(g.gen-1, n)
		item := strings.ReplaceAll(template, fakeaws.EstateBastion, instance)
		item = strings.Replace(item, running, "<instanceState><code>48</code><name>terminated</name></instanceState>", 1)
		item = strings.Replace(item, "<ipAddress>"+estateBastionIP+"</ipAddress>", "", 1)
		items = append(items, item)
	}
	for n := 0; n < g.nodes; n++ {
		instance, _, ip := churnNode(g.gen, n)
		item := strings.ReplaceAll(template, fakeaws.EstateBastion, instance)
		items = append(items, strings.ReplaceAll(item, estateBastionIP, ip))
	}
	return body[:start] + open + strings.Join(items, "</item><item>") + end + body[stop+len(end):], true
}

func churnInterfaces(body string, g nodeGeneration) (string, bool) {
	start := strings.Index(body, "<item><networkInterfaceId>"+fakeaws.EstateBastionENI+"</networkInterfaceId>")
	stop := strings.Index(body, "</networkInterfaceSet>")
	if start < 0 || stop < start {
		return "", false
	}
	template := body[start:stop]
	var items []string
	for n := 0; n < g.nodes; n++ {
		instance, eni, ip := churnNode(g.gen, n)
		// The interface ID holds the instance ID ("en" + "i-..."): the
		// interface is renamed first.
		item := strings.ReplaceAll(template, fakeaws.EstateBastionENI, eni)
		item = strings.ReplaceAll(item, fakeaws.EstateBastion, instance)
		items = append(items, strings.ReplaceAll(item, estateBastionIP, ip))
	}
	return body[:start] + strings.Join(items, "") + body[stop:], true
}

// hubPathRow is the hub's internet-path issue as stored.
type hubPathRow struct {
	id, state, severity, owner, payload string
}

func (d *database) hubPathRows(org string) []hubPathRow {
	d.t.Helper()
	rows, err := d.db.Query(`SELECT id, state, severity, owner, coalesce(payload::text, '') FROM aws_issues WHERE org_id = $1 AND rule = $2 AND account_id = $3 ORDER BY id`,
		org, sshPathRule, fakeaws.EstateHub)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []hubPathRow
	for rows.Next() {
		var row hubPathRow
		if err := rows.Scan(&row.id, &row.state, &row.severity, &row.owner, &row.payload); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// TestAWSExposureNodeChurn connects the estate with a 30-second health
// and a one-minute inventory cadence (documented settings), so the
// instance and interface reads run every minute or so. Once the
// first-read summary is out, the hub's bastion behind the SSH group is
// replaced twice by nodes with new instance IDs, interface IDs and public
// addresses (one node, then two), the previous instances listed as
// terminated. Sampled every 2 s: the hub has exactly one internet-path
// issue, always the same one, open and high; nothing is resolved or
// reopened; no channel message or page goes out. Then the issue is
// rejected and the nodes are replaced once more: it stays rejected, with
// no event and no message. After each generation the issue page names the
// generation's interfaces.
func TestAWSExposureNodeChurn(t *testing.T) {
	s := newReliabilitySetup(t, "churn")
	s.health, s.inventory = "30s", "1m"
	s.out.put("intervals", map[string]string{"health": s.health, "inventory": s.inventory})
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	var password string
	api := s.start(server, front, &password)
	accounts := fakeaws.EstateAccounts()
	hub := fakeaws.EstateHub
	connectedAt := time.Now().UTC()
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}

	var ssh listedIssue
	ready := sampleUntil(t, confirmGuard, func() bool {
		ssh = listedIssue{}
		for _, item := range api.issues(t).Items {
			if item.Account == hub && item.Rule == sshPathRule {
				ssh = item
			}
		}
		return ssh.ID != "" && len(kindsOf(s.lark.messages()).summaries) == 1
	})
	if !ready {
		t.Fatalf("after %s: SSH issue %q, %d first-read summaries; want the issue and one summary. messages %q, episodes %v",
			confirmGuard, ssh.ID, len(kindsOf(s.lark.messages()).summaries), s.lark.arrivals(), s.db.episodeRows())
	}
	marks := s.gate.evaluations(server.name, []string{hub})
	waitEvaluations(t, s.gate, server.name, marks, 1, "one evaluation of the hub after the first-read summary")
	larkBase, pagesBase := len(s.lark.messages()), s.pages.count()
	s.out.put("baseline", map[string]any{"issue": ssh.String(), "id": ssh.ID, "owner": ssh.Owner, "after": time.Since(connectedAt).Round(time.Second).String(),
		"lark": larkBase, "pages": pagesBase})

	// The first-read summary records itself on the issue as one alerted
	// event; only events after it count.
	eventKinds := []string{"resolved", "regressed", "reopened", "alerted"}
	eventsBase := map[string]int{}
	for _, kind := range eventKinds {
		eventsBase[kind] = s.db.events(ssh.ID, kind)
	}
	s.out.put("baseline_events", s.db.eventLog(ssh.ID))
	wantState := "open"
	var violations []string
	samples := 0
	check := func() {
		samples++
		now := time.Now().UTC().Format(time.RFC3339)
		rows := s.db.hubPathRows(s.org)
		if len(rows) != 1 || rows[0].id != ssh.ID || rows[0].state != wantState || rows[0].severity != "high" {
			var got []string
			for _, row := range rows {
				got = append(got, row.id+" "+row.state+" "+row.severity+" "+row.owner)
			}
			violations = append(violations, fmt.Sprintf("%s hub internet-path rows %v, want only %s %s high", now, got, ssh.ID, wantState))
		}
		for _, kind := range eventKinds {
			if n := s.db.events(ssh.ID, kind) - eventsBase[kind]; n > 0 {
				violations = append(violations, fmt.Sprintf("%s the issue has %d new %s events", now, n, kind))
			}
		}
		if n := len(s.lark.messages()); n != larkBase {
			violations = append(violations, fmt.Sprintf("%s %d new channel messages", now, n-larkBase))
		}
		if n := s.pages.count(); n != pagesBase {
			violations = append(violations, fmt.Sprintf("%s %d new pages", now, n-pagesBase))
		}
	}

	type generationResult struct {
		Gen, Nodes, Previous int
		State                string
		Interfaces           []string
		Named, Stale         []string
		ReadAfter            string
	}
	var generations []generationResult
	var stale []string
	churn := func(g nodeGeneration) {
		t.Helper()
		front.setChurn(g)
		at := time.Now()
		read := sampleUntil(t, reliabilityGuard, func() bool {
			check()
			return front.servedOf("DescribeInstances", g.gen) > 0 && front.servedOf("DescribeNetworkInterfaces", g.gen) > 0
		})
		if !read {
			t.Fatalf("generation %d: the hub's instance and interface reads did not run within %s", g.gen, reliabilityGuard)
		}
		marks := s.gate.evaluations(server.name, []string{hub})
		if !sampleUntil(t, reliabilityGuard, func() bool { check(); return s.gate.count(server.name, hub) >= marks[hub]+2 }) {
			t.Fatalf("generation %d: two evaluations of the hub did not run within %s", g.gen, reliabilityGuard)
		}
		check()
		result := generationResult{Gen: g.gen, Nodes: g.nodes, Previous: g.previous, State: wantState, ReadAfter: time.Since(at).Round(time.Second).String()}
		detail := api.do(http.MethodGet, "/api/admin/aws/issues/"+ssh.ID, "")
		for n := 0; n < g.nodes; n++ {
			_, eni, _ := churnNode(g.gen, n)
			result.Interfaces = append(result.Interfaces, eni)
			if strings.Contains(string(detail.body), eni) {
				result.Named = append(result.Named, eni)
			}
		}
		for gen := 0; gen < g.gen; gen++ {
			for n := 0; n < 3; n++ {
				if _, eni, _ := churnNode(gen, n); strings.Contains(string(detail.body), eni) && !slices.Contains(result.Stale, eni) {
					result.Stale = append(result.Stale, eni)
				}
			}
		}
		if len(result.Named) != g.nodes || len(result.Stale) > 0 {
			stale = append(stale, fmt.Sprintf("generation %d: the issue page names %v of %v and old interfaces %v (status %d)", g.gen, result.Named, result.Interfaces, result.Stale, detail.status))
		}
		generations = append(generations, result)
		// Written as it goes, so a run cut short keeps what it saw.
		s.out.put("churn_progress", map[string]any{"generations": generations, "samples": samples, "violations": violations, "stale_evidence": stale})
	}

	for _, g := range []nodeGeneration{{1, 1, 1}, {2, 2, 1}} {
		churn(g)
	}
	reject := api.do(http.MethodPost, "/api/admin/aws/issues/"+ssh.ID+"/reject", `{"reason":"Bastion SSH is reached only from the office VPN ranges"}`)
	if reject.status != http.StatusOK || pathOf(reject.json(), "issue", "state") != "rejected" {
		t.Fatalf("reject = %d %.400s", reject.status, reject.body)
	}
	wantState = "rejected"
	larkBase, pagesBase = len(s.lark.messages()), s.pages.count()
	churn(nodeGeneration{3, 1, 2})
	events := s.db.eventLog(ssh.ID)
	s.out.put("churn", map[string]any{"samples": samples, "violations": violations, "generations": generations, "rewrite_failures": front.churnFailures(),
		"events": events, "stale_evidence": stale, "lark_total": len(s.lark.messages()), "pages_total": s.pages.count(), "rows": fmt.Sprint(s.db.hubPathRows(s.org))})

	if len(violations) > 0 {
		t.Errorf("%d sample violations in %d samples; first: %s", len(violations), samples, violations[0])
	}
	if n := front.churnFailures(); n > 0 {
		t.Errorf("the front could not rewrite %d hub answers", n)
	}
	if len(stale) > 0 {
		t.Errorf("the issue page does not follow the churn: %v", stale)
	}
}

// ---- the previous release's reader policy ----

// exposureReadsDenied are the S2 actions an install keeps out of its
// reader policy when it does not update it.
var exposureReadsDenied = []string{
	"s3:GetBucketAcl", "s3:GetBucketWebsite", "s3:GetAccountPublicAccessBlock", "apigateway:GET", "lambda:ListFunctionUrlConfigs",
}

// rowRules turns "account rule region add=..." rows into the set of
// "account rule add=..." (one per Region read), sorted.
func rowRules(rows []string) []string {
	var out []string
	for _, row := range rows {
		fields := strings.Fields(row)
		if len(fields) < 3 {
			continue
		}
		key := fields[0] + " " + fields[1] + " " + fields[len(fields)-1]
		if !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// withoutFunctionURLs drops the function URL rows: the estate denies most
// function URL reads under every policy.
func withoutFunctionURLs(rows []string) []string {
	var out []string
	for _, row := range rows {
		if !strings.Contains(row, " function-url-no-auth ") {
			out = append(out, row)
		}
	}
	return out
}

// TestAWSExposureOldReaderPolicy runs the estate under the previous
// release's reader policy, run literally (every action the current policy
// adds is refused). The bucket and repository rules read not assessed with
// the exact actions to add and open nothing over two more evaluations; the
// other exposure issues are listed; each denied unit is logged once; one
// first-read summary and no alert or page.
func TestAWSExposureOldReaderPolicy(t *testing.T) {
	s := newReliabilitySetup(t, "exposure-old-policy")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	without := func(rules ...string) []wantIssue {
		var out []wantIssue
		for _, w := range exposureWant {
			if !slices.Contains(rules, w.rule) {
				out = append(out, w)
			}
		}
		return out
	}
	opened := func(answer issuesAnswer, rules ...string) []string {
		var out []string
		for _, item := range answer.Items {
			if slices.Contains(rules, item.Rule) {
				out = append(out, time.Now().UTC().Format(time.RFC3339)+" "+item.String())
			}
		}
		return out
	}
	multiLogged := func(denials map[string]int) []string {
		var out []string
		for key, n := range denials {
			if n > 1 {
				out = append(out, fmt.Sprintf("%s x%d", key, n))
			}
		}
		sort.Strings(out)
		return out
	}

	// Phase 1: the old policy from the start.
	front.deny(oldPolicyDenied...)
	started := time.Now().UTC()
	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	waitFor(t, "the bucket and repository reads of every account", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"s3", "ecr", "api-gateway-auth", "lambda-urls"}, started)
	})
	wantOld := without("public-bucket", "public-repository")
	var openedOld []string
	oldComplete := sampleUntil(t, reliabilityGuard, func() bool {
		answer := api.issues(t)
		openedOld = append(openedOld, opened(answer, "public-bucket", "public-repository")...)
		missingWant, _, _ := matchIssues(wantOld, answer.Items)
		return len(missingWant) == 0
	})
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations of every account under the old policy")
	old := api.issues(t)
	openedOld = append(openedOld, opened(old, "public-bucket", "public-repository")...)
	oldMissing, _, _ := matchIssues(wantOld, old.Items)
	oldRows := notAssessedFor(old, exposureRules)
	oldDenials := denialLines(server, 0)
	_, oldRefused := front.counts()
	oldKinds := kindsOf(s.lark.messages())
	if len(openedOld) > 0 {
		fail("under the old policy the bucket or repository rule opened issues: %v", openedOld)
	}
	if !oldComplete || len(oldMissing) > 0 {
		fail("under the old policy the other exposure rules lack %v", oldMissing)
	}
	var wantOldRows []string
	for _, account := range accounts {
		wantOldRows = append(wantOldRows,
			account+" public-bucket add=s3:GetAccountPublicAccessBlock,s3:GetBucketAcl,s3:GetBucketWebsite",
			account+" public-repository add=ecr:Describe*,ecr:GetRepositoryPolicy")
	}
	sort.Strings(wantOldRows)
	if got := rowRules(withoutFunctionURLs(oldRows)); !slices.Equal(got, wantOldRows) {
		fail("old policy exposure not-assessed rules:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantOldRows, "\n"))
	}
	if !onlyFunctionURLsNotAssessed(rowsOfRule(oldRows, "function-url-no-auth")) {
		fail("old policy function URL rows name other actions: %v", rowsOfRule(oldRows, "function-url-no-auth"))
	}
	if repeated := multiLogged(oldDenials); len(repeated) > 0 {
		fail("under the old policy denials were logged more than once per unit: %v", repeated)
	}
	for _, account := range accounts {
		if n := oldDenials[account+" "+fakeaws.EstateHomeRegion+" ecr denied"]; n != 1 {
			fail("under the old policy %s ecr logged %d denial lines, want 1 (%v)", account, n, oldDenials)
		}
	}
	if len(oldKinds.singles) > 0 || len(oldKinds.digests) > 0 || s.pages.count() > 0 || len(oldKinds.summaries) != 1 {
		fail("under the old policy: %d summaries, %d alerts, %d digests, %d pages; want 1, 0, 0, 0",
			len(oldKinds.summaries), len(oldKinds.singles), len(oldKinds.digests), s.pages.count())
	}
	oldLark, oldPages := len(s.lark.messages()), s.pages.count()
	s.out.put("old_policy", map[string]any{"denied": oldPolicyDenied, "refused": oldRefused, "not_assessed": oldRows, "denial_lines": oldDenials,
		"listed": len(old.Items), "missing": fmt.Sprint(oldMissing), "evaluations": s.gate.evaluations(server.name, accounts),
		"summaries": oldKinds.summaries, "lark": oldLark, "pages": oldPages, "opened_bucket_or_repository": openedOld})

}

// TestAWSExposurePolicyGranted runs the estate under the previous
// release's reader policy until its first read is summarised, then grants
// the current policy and restarts the server. The public bucket opens as a
// first read: exactly one first-read message across the accounts, no alert,
// no digest, no page. The repository rule may still read not assessed: its
// read is a resource-policy unit retried within the hour, not at a restart.
func TestAWSExposurePolicyGranted(t *testing.T) {
	s := newReliabilitySetup(t, "exposure-policy-granted")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	without := func(rules ...string) []wantIssue {
		var out []wantIssue
		for _, w := range exposureWant {
			if !slices.Contains(rules, w.rule) {
				out = append(out, w)
			}
		}
		return out
	}

	// The old policy from the start, until its first read is summarised.
	front.deny(oldPolicyDenied...)
	started := time.Now().UTC()
	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	waitFor(t, "the bucket reads of every account", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"s3"}, started)
	})
	if !sampleUntil(t, confirmGuard, func() bool {
		missingWant, _, _ := matchIssues(without("public-bucket", "public-repository"), api.issues(t).Items)
		// Accounts connected one after another may settle in different
		// evaluations, each with its own summary: wait for all of them.
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) >= 1 && s.db.unsentEpisodes() == 0
	}) {
		t.Fatalf("under the old policy the exposure issues and the first-read summary did not come within %s", confirmGuard)
	}
	oldLark, oldPages := len(s.lark.messages()), s.pages.count()
	s.out.put("old_policy", map[string]any{"denied": oldPolicyDenied, "lark": oldLark, "pages": oldPages,
		"not_assessed": notAssessedFor(api.issues(t), exposureRules), "episodes": s.db.episodeRows(), "at": time.Now().UTC(),
		"held": s.db.heldFirstRead(), "message_times": s.lark.arrivals(), "units": s.db.unitStates(fakeaws.EstateAccounts())})

	// The current policy; a restart reads everything again.
	server.stop()
	front.deny()
	granted := time.Now().UTC()
	logFrom := server.logSize()
	api = s.start(server, front, &password)
	grantOps, _ := front.counts()
	// The bucket read runs again at the restart. The repository read is a
	// resource-policy unit: its cadence is kept in the store and a failed
	// read is retried within the hour, not at a restart, so the repository
	// rule may still read not assessed here.
	if !sampleUntil(t, reliabilityGuard, func() bool { return s.db.unitsAttempted(accounts, []string{"s3"}, granted) }) {
		after, _ := front.counts()
		calls := map[string]int64{}
		for key, n := range after {
			if strings.HasPrefix(key, "s3:") || strings.HasPrefix(key, "ecr:") {
				calls[key] = n - grantOps[key]
			}
		}
		units := s.db.texts(`SELECT account || ' ' || region || ' ' || service || ' ' || state || ' ' || error_code || ' attempted ' || coalesce(attempted_at::text, '-') || ' good ' || coalesce(last_good_at::text, '-')
			FROM aws_sync_units WHERE service IN ('s3', 'ecr', 's3-policy') ORDER BY 1`)
		s.out.put("grant_wait", map[string]any{"granted": granted, "calls_since_grant": calls, "units": units})
		t.Fatalf("the bucket reads did not run within %s of the grant: calls %v, units %v", reliabilityGuard, calls, units)
	}
	grantedComplete := sampleUntil(t, reliabilityGuard, func() bool {
		missingWant, _, _ := matchIssues(exposureWant, api.issues(t).Items)
		return len(missingWant) == 0
	})
	// The rules assessed for the first time in several accounts give one
	// first-read message, held until every account has assessed them
	// (FirstReadSettle); two more evaluations send nothing more.
	summarized := sampleUntil(t, reliabilityGuard, func() bool { return len(kindsOf(s.lark.messages()[oldLark:]).summaries) >= 1 })
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the grant's first-read message")
	grantedAnswer := api.issues(t)
	grantedMissing, _, grantedMatched := matchIssues(exposureWant, grantedAnswer.Items)
	grantedKinds := kindsOf(s.lark.messages()[oldLark:])
	if !grantedComplete || len(grantedMissing) > 0 {
		fail("after the grant the list lacks %v", grantedMissing)
	}
	grantedRows := notAssessedFor(grantedAnswer, exposureRules)
	var repositoryRows []string
	for _, row := range rowRules(withoutFunctionURLs(grantedRows)) {
		if !strings.HasSuffix(row, " public-repository add=ecr:Describe*,ecr:GetRepositoryPolicy") {
			fail("after the grant %q still reads not assessed", row)
			continue
		}
		repositoryRows = append(repositoryRows, row)
	}
	if !onlyFunctionURLsNotAssessed(rowsOfRule(grantedRows, "function-url-no-auth")) {
		fail("after the grant the function URL rows name other actions: %v", rowsOfRule(grantedRows, "function-url-no-auth"))
	}
	if !summarized || len(grantedKinds.summaries) != 1 {
		fail("the grant sent %d first-read messages, want 1: %.900q", len(grantedKinds.summaries), grantedKinds.summaries)
	}
	if len(grantedKinds.singles) > 0 || len(grantedKinds.digests) > 0 || s.pages.count() != oldPages {
		fail("the grant sent %d alerts, %d digests, %d pages; a rule assessed for the first time sends only a first-read summary: %.600q",
			len(grantedKinds.singles), len(grantedKinds.digests), s.pages.count()-oldPages, grantedKinds.singles)
	}
	keep := map[string]string{}
	for index, item := range grantedMatched {
		if rule := exposureWant[index].rule; rule == "public-bucket" || rule == "api-no-auth" {
			keep[item.ID] = item.String()
		}
	}
	s.out.put("granted", map[string]any{"missing": fmt.Sprint(grantedMissing), "summaries": grantedKinds.summaries, "summary_count": len(grantedKinds.summaries), "failures": failures, "singles": grantedKinds.singles,
		"pages": s.pages.count() - oldPages, "kept": keep, "not_assessed": grantedRows, "repository_waits_for_retry": repositoryRows,
		"ecr_units":    s.db.texts(`SELECT account || ' ' || state || ' ' || error_code || ' attempted ' || coalesce(attempted_at::text, '-') FROM aws_sync_units WHERE service = 'ecr' ORDER BY 1`),
		"denial_lines": denialLines(server, logFrom), "granted_at": granted, "message_times": s.lark.arrivals(), "episodes": s.db.episodeRows(),
		"held": s.db.texts(`SELECT org_id || ' ' || id || ' ' || rule || ' ' || account_id FROM aws_issues WHERE payload->'alerted'->'pending' @> '[{"group":"first-read"}]' ORDER BY 1`)})

}

// TestAWSExposurePolicyGrantedWithoutRestart is the grant above with no
// restart: the server keeps running and each account picks the current
// policy up on its next bucket read (inventory every 2 minutes). The
// rules assessed for the first time go out as first-read summaries that
// page nobody: one summary per evaluation that opened them, never one per
// account of the same evaluation, every new issue in exactly one summary,
// and nothing held afterwards.
func TestAWSExposurePolicyGrantedWithoutRestart(t *testing.T) {
	s := newReliabilitySetup(t, "exposure-grant-no-restart")
	s.inventory = "2m"
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string

	// The old policy until its first read is summarised.
	front.deny(oldPolicyDenied...)
	started := time.Now().UTC()
	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	waitFor(t, "the bucket reads of every account", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"s3"}, started)
	})
	// Every account's initial episode is sent before the grant, so the
	// grant's summaries are told apart from the first connect's.
	unsentEpisodes := s.db.unsentEpisodes
	deadline := time.Now().Add(12 * time.Minute)
	if !sampleUntil(t, confirmGuard, func() bool { return len(kindsOf(s.lark.messages()).summaries) >= 1 && unsentEpisodes() == 0 }) {
		s.out.put("old_policy_unsent", map[string]any{"episodes": s.db.episodeRows(), "message_times": s.lark.arrivals(), "held": s.db.heldFirstRead(),
			"units": s.db.unitStates(accounts)})
		t.Fatalf("under the old policy the initial episodes were not all sent within %s: episodes %v, %d messages", confirmGuard, s.db.episodeRows(), s.lark.count())
	}
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 1, "one evaluation after the old policy's summary")
	oldLark, oldPages := len(s.lark.messages()), s.pages.count()
	oldEpisodes := s.db.episodeRows()

	// The current policy, with the server running.
	front.deny()
	granted := time.Now().UTC()
	pickup := map[string]time.Time{}
	waitFor(t, "every account's first bucket read after the grant", reliabilityGuard, func() bool {
		for _, account := range accounts {
			if !pickup[account].IsZero() {
				continue
			}
			var at sql.NullTime
			if err := s.db.db.QueryRow(`SELECT min(last_good_at) FROM aws_sync_units WHERE account = $1 AND service = 's3' AND last_good_at >= $2`, account, granted).Scan(&at); err != nil {
				t.Fatal(err)
			}
			if at.Valid {
				pickup[account] = at.Time.UTC()
			}
		}
		return len(pickup) == len(accounts)
	})
	// The summaries of the grant: wait for one, then for every open episode
	// to be sent (each later episode is capped at 15 minutes, so a held
	// one shows as unsent here), then two more evaluations.
	summarized := sampleUntil(t, min(reliabilityGuard, time.Until(deadline)), func() bool { return len(kindsOf(s.lark.messages()[oldLark:]).summaries) >= 1 })
	settled := sampleUntil(t, min(reliabilityGuard, time.Until(deadline)), func() bool { return unsentEpisodes() == 0 })
	marks = s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the grant's summaries")

	fresh := s.lark.messages()[oldLark:]
	kinds := kindsOf(fresh)
	// The issues the grant opened, and the evaluations that opened them:
	// evaluations are at least a minute apart, so openings within 30 s of
	// each other are one evaluation.
	type opening struct {
		id string
		at time.Time
	}
	var openings []opening
	rows, err := s.db.db.Query(`SELECT issue_id, min(at) FROM aws_issue_events WHERE kind = 'opened' AND at >= $1
		GROUP BY issue_id ORDER BY 2, 1`, granted)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var one opening
		if err := rows.Scan(&one.id, &one.at); err != nil {
			t.Fatal(err)
		}
		openings = append(openings, one)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	var evaluations []time.Time
	for _, one := range openings {
		if len(evaluations) == 0 || one.at.Sub(evaluations[len(evaluations)-1]) > 30*time.Second {
			evaluations = append(evaluations, one.at)
		}
	}
	inSummaries := s.db.texts(`SELECT DISTINCT issue_id FROM aws_issue_events WHERE kind = 'alerted' AND at >= $1 AND detail LIKE 'alert recorded: in a first-read summary%' ORDER BY 1`, granted)
	otherAlerts := s.db.texts(`SELECT org_id || ' ' || issue_id || ' ' || detail FROM aws_issue_events WHERE kind = 'alerted' AND at >= $1 AND detail NOT LIKE 'alert recorded: in a first-read summary%'
		ORDER BY 1`, granted)
	held := s.db.texts(`SELECT org_id || ' ' || id || ' ' || rule FROM aws_issues WHERE payload->'alerted'->'pending' @> '[{"group":"first-read"}]' ORDER BY 1`)
	counted := 0
	for _, summary := range kinds.summaries {
		counted += firstReadCount(summary)
	}
	pickups := map[string]string{}
	for account, at := range pickup {
		pickups[account] = at.Sub(granted).Round(time.Second).String()
	}

	if !summarized || len(kinds.summaries) == 0 || len(openings) == 0 {
		t.Errorf("the grant opened %d issues and sent %d first-read summaries; want the new rules' issues in a summary", len(openings), len(kinds.summaries))
	}
	if len(kinds.summaries) > len(evaluations) {
		t.Errorf("the grant sent %d first-read summaries for openings in %d evaluations: one per account, not one per pickup. messages: %.1200q",
			len(kinds.summaries), len(evaluations), kinds.summaries)
	}
	if len(kinds.singles) > 0 || len(kinds.digests) > 0 || s.pages.count() != oldPages || len(otherAlerts) > 0 {
		t.Errorf("the grant sent %d alerts, %d digests, %d pages (alerted outside a summary: %v); want only first-read summaries: %.600q",
			len(kinds.singles), len(kinds.digests), s.pages.count()-oldPages, otherAlerts, kinds.singles)
	}
	if counted != len(inSummaries) || len(inSummaries) != len(openings) {
		t.Errorf("the summaries name %d issues, %d were put in a summary, %d opened after the grant; want all equal", counted, len(inSummaries), len(openings))
	}
	if !settled || len(held) > 0 {
		t.Errorf("after the grant: %d episodes unsent, held in a first-read summary %v; episodes %v", unsentEpisodes(), held, s.db.episodeRows())
	}
	openingRows := make([]string, 0, len(openings))
	for _, one := range openings {
		openingRows = append(openingRows, one.at.Format("15:04:05.000")+" "+one.id)
	}
	s.out.put("granted", map[string]any{"granted": granted, "pickup_after_grant": pickups, "openings": openingRows, "opening_evaluations": len(evaluations),
		"summary_count": len(kinds.summaries), "summaries": kinds.summaries, "summarised_issues": counted, "in_summaries": len(inSummaries),
		"singles": kinds.singles, "digests": kinds.digests, "pages": s.pages.count() - oldPages, "other_alerts": otherAlerts, "held": held,
		"old_messages": oldLark, "old_pages": oldPages, "old_episodes": oldEpisodes, "episodes": s.db.episodeRows(), "message_times": s.lark.arrivals(),
		"units": s.db.unitStates(accounts),
		"opened_rows": s.db.texts(`SELECT i.org_id || ' ' || i.id || ' ' || i.rule || ' ' || i.account_id || ' ' || i.severity FROM aws_issues i
			WHERE i.id IN (SELECT issue_id FROM aws_issue_events WHERE kind = 'opened' AND at >= $1) ORDER BY 1`, granted)})
}

// TestAWSExposureReadsRevoked connects the estate with the current reader
// policy, waits for the exposure issues and the first-read summary, then
// takes the S2 actions away (s3:GetBucketAcl, s3:GetBucketWebsite,
// s3:GetAccountPublicAccessBlock, apigateway:GET,
// lambda:ListFunctionUrlConfigs) and restarts the server so the reads run
// again. The bucket, API and function URL rules read not assessed with the
// exact actions to add; the bucket and API issues stay open; nothing
// resolves or reopens; the one message is the coverage notice for the high
// bucket issue, and nothing pages. Each denial is logged at most once per
// unit per process.
func TestAWSExposureReadsRevoked(t *testing.T) {
	s := newReliabilitySetup(t, "exposure-revoked")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	multiLogged := func(denials map[string]int) []string {
		var out []string
		for key, n := range denials {
			if n > 1 {
				out = append(out, fmt.Sprintf("%s x%d", key, n))
			}
		}
		sort.Strings(out)
		return out
	}

	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	var matched map[int]listedIssue
	if !sampleUntil(t, confirmGuard, func() bool {
		var missingWant []wantIssue
		missingWant, _, matched = matchIssues(exposureWant, api.issues(t).Items)
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) == 1
	}) {
		t.Fatalf("the exposure issues and the first-read summary did not come within %s: %d first-read summaries, messages %q, episodes %v",
			confirmGuard, len(kindsOf(s.lark.messages()).summaries), s.lark.arrivals(), s.db.episodeRows())
	}
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 1, "one more evaluation of every account")
	keep := map[string]string{}
	for index, item := range matched {
		if rule := exposureWant[index].rule; rule == "public-bucket" || rule == "api-no-auth" {
			keep[item.ID] = item.String()
		}
	}

	// The S2 actions taken away; a restart reads everything again.
	server.stop()
	front.deny(exposureReadsDenied...)
	revoked := time.Now().UTC()
	logFrom := server.logSize()
	revokedLark, revokedPages := len(s.lark.messages()), s.pages.count()
	api = s.start(server, front, &password)
	waitFor(t, "the bucket, API and function URL reads after the revoke", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"s3", "api-gateway-auth", "lambda-urls"}, revoked)
	})
	marks = s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the revoke")
	revokedAnswer := api.issues(t)
	revokedRows := notAssessedFor(revokedAnswer, exposureRules)
	revokedDenials := denialLines(server, logFrom)
	changed := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('resolved', 'regressed', 'reopened') ORDER BY at`)
	var kept []string
	for id, text := range keep {
		var state string
		if err := s.db.db.QueryRow(`SELECT state FROM aws_issues WHERE id = $1`, id).Scan(&state); err != nil {
			fail("issue %s: %v", id, err)
			continue
		}
		kept = append(kept, text+" -> "+state)
		if state != "open" {
			fail("after the revoke %s is %s, want still open", text, state)
		}
	}
	sort.Strings(kept)
	if len(keep) != 2 {
		fail("kept %d issues across the revoke (%v), want the bucket and API issues", len(keep), keep)
	}
	if len(changed) > 0 {
		fail("issues resolved, regressed or reopened: %v", changed)
	}
	// A high or critical open issue that can no longer be confirmed gets
	// one coverage notice (the issue alert path): the public bucket. The API
	// issue is medium and gets none. Nothing else is sent, nothing pages.
	fresh := s.lark.messages()[revokedLark:]
	notice := len(fresh) == 1 && strings.Contains(fresh[0], "Coverage notice") && strings.Contains(fresh[0], "Bucket "+fakeaws.EstatePublicBucket+" is public") &&
		strings.Contains(fresh[0], "s3:GetAccountPublicAccessBlock, s3:GetBucketAcl, s3:GetBucketWebsite") && !strings.Contains(fresh[0], "versus-api")
	if !notice || s.pages.count() != revokedPages {
		fail("the revoke sent %d channel messages and %d pages, want one coverage notice for the bucket issue: %.900q", len(fresh), s.pages.count()-revokedPages, fresh)
	}
	var wantRevoked []string
	for _, account := range accounts {
		wantRevoked = append(wantRevoked,
			account+" public-bucket add=s3:GetAccountPublicAccessBlock,s3:GetBucketAcl,s3:GetBucketWebsite",
			account+" api-no-auth add=apigateway:GET")
	}
	sort.Strings(wantRevoked)
	if got := rowRules(withoutFunctionURLs(revokedRows)); !slices.Equal(got, wantRevoked) {
		fail("after the revoke exposure not-assessed rules:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantRevoked, "\n"))
	}
	urlRows := rowsOfRule(revokedRows, "function-url-no-auth")
	if len(urlRows) == 0 || !onlyFunctionURLsNotAssessed(urlRows) {
		fail("after the revoke the function URL rule reads %v; want not assessed, add lambda:ListFunctionUrlConfigs", urlRows)
	}
	if repeated := multiLogged(revokedDenials); len(repeated) > 0 {
		fail("after the revoke denials were logged more than once per unit: %v", repeated)
	}
	_, revokedRefused := front.counts()
	s.out.put("revoked", map[string]any{"denied": exposureReadsDenied, "not_assessed": revokedRows, "denial_lines": revokedDenials,
		"kept": kept, "changed_events": changed, "refused_total": revokedRefused, "evaluations": s.gate.evaluations(server.name, accounts),
		"messages": len(s.lark.messages()) - revokedLark, "pages": s.pages.count() - revokedPages, "failures": failures})
}

func rowsOfRule(rows []string, rule string) []string {
	var out []string
	for _, row := range rows {
		if strings.Contains(row, " "+rule+" ") {
			out = append(out, row)
		}
	}
	return out
}

// ---- a day of the sizing account ----

// sizingAccount is the large account of the cost plan's sizing example.
const sizingAccount = "111122223333"

// sizingDay is the cost plan's figure for the sizing account's day
// (pkg/aws/collect sizing_day_test.go), the imported findings (Security
// Hub's optional data on) and the activity reads included: about 16,958
// calls.
const sizingDay = 16958

// The sizing account's day is collected in two halves, by Region set, so
// each fits the time box: the primary Region (the web tier), the fifteen
// Regions that are off and the account's global units in one; the other
// two Regions with resources in the other. Global units are part of every
// account plan, so the second half reads them too and leaves them out of
// its count. The launcher adds the two counts and checks the day against
// the sizing figure (tests/aws/sizing-day-total.mjs).

// TestAWSSizingAccountDayPrimaryRegion is the first half of the sizing
// account's day: us-east-1, the Regions that are off, and the global units.
func TestAWSSizingAccountDayPrimaryRegion(t *testing.T) {
	sizingAccountDay(t, "cost-sizing-primary", append([]string{fakeaws.SizingPrimaryRegion}, fakeaws.SizingOffRegions()...), true)
}

// TestAWSSizingAccountDayOtherRegions is the second half: the two other
// Regions with resources; the global units it also reads are not counted.
func TestAWSSizingAccountDayOtherRegions(t *testing.T) {
	var regions []string
	for _, region := range fakeaws.SizingRegions() {
		if region != fakeaws.SizingPrimaryRegion {
			regions = append(regions, region)
		}
	}
	sizingAccountDay(t, "cost-sizing-other", regions, false)
}

// sizingAccountDay collects the sizing account in regions for a day of
// compressed time in this process, on the default cadences, into the
// server's Postgres database, then starts the server with the account
// configured and reads its Settings cost card. The card's account total
// equals the ledger's; each named read (the six exposure reads among them)
// is its own line with calls equal to the ledger's; the half stays under
// the 20,000 daily target; nothing read CloudWatch metric data. The
// verdict's counted_calls are the half's share of the day: every row, or
// only the regional rows when countGlobal is false.
func sizingAccountDay(t *testing.T, dir string, regions []string, countGlobal bool) {
	s := newReliabilitySetup(t, dir)
	if s.licence != "" {
		t.Skip("the day is collected under the default organization")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: s.dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	ledger, ok := storage.AWSCallCountsOf(provider)
	if !ok {
		t.Fatal("the Postgres provider keeps no call ledger")
	}
	now := time.Now().UTC()
	start := now.Truncate(time.Hour).Add(-23 * time.Hour)
	clock := &dayClock{now: start}
	fake, err := fakeaws.NewServer(fakeaws.ScenarioSizingLarge)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	fake.SetClock(clock.Now)
	// A busy database's day, as the sizing figure was measured with.
	fake.SetDBEvents(48, 1, false)
	scope := tenancy.DefaultOrgScope()
	store := snapshot.New(provider, scope, snapshot.WithClock(clock.Now))
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	collector := collect.New(store, limiter, collect.WithHTTPClient(fake.HTTPClient()), collect.WithClock(clock.Now),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		// Security Hub's optional data on, as the sizing figure was
		// measured.
		collect.WithOptions(func() collect.Options {
			return collect.Options{CallBudgets: collect.DefaultCallBudgets(), SecurityHub: true}
		}),
		collect.WithCallLedger(func(ctx context.Context, counts []storage.AWSCallCount) error {
			return ledger.AddAWSCallCounts(ctx, scope, counts)
		}))
	target := collect.Target{AccountID: sizingAccount, Regions: regions,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDSIZING", "sizing-secret", "session-"+sizingAccount)}
	// The daily call target as the server wires it (the default 20,000,
	// steady ledger totals): on the sizing account the scheduler's plan
	// stays unstretched all day.
	scheduler := collect.NewScheduler(collector, func(context.Context) []collect.Target { return []collect.Target{target} },
		func() collect.Intervals { return collect.Intervals{} }, nil, collect.WithSchedulerClock(clock.Now),
		collect.WithCallTarget(func() int { return 20000 }, func(ctx context.Context, since time.Time) (map[string]int64, error) {
			return callcost.SteadyTotals(ctx, ledger, scope, since.Add(24*time.Hour))
		}))
	// stretchedPlan lists what the daily target slowed at a moment: a
	// quiet Region read beyond its daily interval, or any read slowed for
	// the target. Empty is the plan {1,1,1,1}.
	stretchedPlan := func() []string {
		var out []string
		for _, slowed := range scheduler.SlowedReads(context.Background()) {
			if slowed.Why == collect.SlowedDailyTarget || slowed.IntervalSeconds > int64(collect.QuietRegionInterval/time.Second) {
				out = append(out, fmt.Sprintf("%s %s%s %s every %ds", slowed.Account, slowed.Region, slowed.Service, slowed.Why, slowed.IntervalSeconds))
			}
		}
		for account, factor := range scheduler.Stretched() {
			out = append(out, fmt.Sprintf("%s inventory stretched x%d", account, factor))
		}
		return out
	}
	planByHour := map[string][]string{}
	quietRegions := 0
	simulated := time.Now()
	for !clock.Now().After(now) {
		scheduler.RunDue(context.Background())
		if clock.Now().Minute() == 0 {
			if stretched := stretchedPlan(); len(stretched) > 0 {
				planByHour[clock.Now().Format(time.RFC3339)] = stretched
			}
		}
		clock.Advance(time.Minute)
	}
	took := time.Since(simulated)
	for _, slowed := range scheduler.SlowedReads(context.Background()) {
		if slowed.Why == collect.SlowedQuietRegion {
			quietRegions++
		}
	}
	finalStretch := stretchedPlan()

	// ledgerAt reads the ledger the way the cost card does at a moment:
	// the last true 24 hours, the hour the window starts in counted only for
	// its part inside it (callcost.windowRows), rounded per row.
	type ledgerView struct {
		stored        map[string]int64
		byUnit        map[string]int64 // first-read and re-read rows under their unit, as the card shows them
		total, global int64
	}
	ledgerAt := func(at time.Time) ledgerView {
		view := ledgerView{stored: map[string]int64{}, byUnit: map[string]int64{}}
		start := at.UTC().Add(-24 * time.Hour)
		rows, err := s.db.db.Query(`SELECT source, region, hour, calls FROM aws_call_counts WHERE org_id = 'default' AND account_id = $1 AND hour >= $2`,
			sizingAccount, start.Truncate(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var source, region string
			var hour time.Time
			var calls int64
			if err := rows.Scan(&source, &region, &hour, &calls); err != nil {
				t.Fatal(err)
			}
			if hour.Before(start) {
				calls = int64(math.Round(float64(calls) * float64(hour.Add(time.Hour).Sub(start)) / float64(time.Hour)))
			}
			view.stored[source] += calls
			view.byUnit[collect.UnitOfRow(source)] += calls
			view.total += calls
			if region == "global" {
				view.global += calls
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return view
	}

	fronted := newEstateFront(fake, fakeaws.ScenarioSizingLarge)
	t.Cleanup(fronted.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	var password string
	api := s.start(server, fronted, &password, sizingAccount)
	// The card's window ends when the server answers: between before and
	// after. A run that crosses an hour boundary starts that window inside
	// the simulated day's first hour, which the card counts in part.
	before := time.Now()
	cost := api.do(http.MethodGet, "/api/admin/aws/settings/cost", "")
	after := time.Now()
	high, low := ledgerAt(before), ledgerAt(after)
	stored, total, global := high.stored, high.total, high.global
	within := func(value, lowest, highest int64) bool { return value >= lowest && value <= highest }
	var doc struct {
		Calls24h      int64 `json:"calls_24h"`
		EstimateMonth struct {
			DirectUSD float64 `json:"direct_usd"`
		} `json:"estimate_month"`
		Plans []struct {
			Account   string `json:"account"`
			Projected int64  `json:"projected_calls_per_day"`
			Target    int    `json:"target"`
			Reason    string `json:"reason"`
			Plan      struct {
				Quiet     int `json:"quiet"`
				Healthy   int `json:"healthy_target_groups"`
				Rotation  int `json:"rotation"`
				Inventory int `json:"inventory"`
			} `json:"plan"`
		} `json:"plans"`
		ByAccountSource []struct {
			Account string `json:"account"`
			Source  string `json:"source"`
			Calls   int64  `json:"calls"`
		} `json:"by_account_source"`
		Reads []struct {
			Account string `json:"account"`
			Read    string `json:"read"`
			Source  string `json:"source"`
			Calls   int64  `json:"calls"`
		} `json:"reads"`
	}
	_ = json.Unmarshal(cost.body, &doc)
	var cardTotal int64
	bySource := map[string]int64{}
	ledgerBySource := map[string]int64{}
	lowBySource := map[string]int64{}
	for source, calls := range stored {
		ledgerBySource[collect.SourceOf(source)] += calls
	}
	for source, calls := range low.stored {
		lowBySource[collect.SourceOf(source)] += calls
	}
	for _, row := range doc.ByAccountSource {
		if row.Account == sizingAccount {
			cardTotal += row.Calls
			bySource[row.Source] += row.Calls
		}
	}
	lines := map[string]int64{}
	var disagree []string
	// Each card line is the ledger row the product names for it
	// (Security Hub's among them: its optional data is on here).
	unitOf := map[string]string{}
	for _, named := range collect.NamedReads() {
		unitOf[named.Key] = named.Row
	}
	for _, line := range doc.Reads {
		if line.Account != sizingAccount {
			continue
		}
		lines[line.Read] = line.Calls
		if unit := unitOf[line.Read]; !within(line.Calls, low.byUnit[unit], high.byUnit[unit]) {
			disagree = append(disagree, fmt.Sprintf("%s: card %d, ledger %d to %d", line.Read, line.Calls, low.byUnit[unit], high.byUnit[unit]))
		}
	}
	for read, unit := range unitOf {
		if high.byUnit[unit] > 0 && lines[read] == 0 {
			disagree = append(disagree, fmt.Sprintf("%s: ledger %d, no card line", read, high.byUnit[unit]))
		}
	}
	// A first-read or re-read row is never a card line or source of its
	// own: it is shown and priced as its unit's.
	var ownRows []string
	for _, row := range doc.ByAccountSource {
		if strings.HasSuffix(row.Source, "-first-read") || strings.HasSuffix(row.Source, "-reread") {
			ownRows = append(ownRows, row.Source)
		}
	}
	for _, line := range doc.Reads {
		if strings.HasSuffix(line.Read, "-first-read") || strings.HasSuffix(line.Read, "-reread") {
			ownRows = append(ownRows, line.Read)
		}
	}
	suffixed := map[string]int64{}
	for source, calls := range stored {
		if collect.UnitOfRow(source) != source {
			suffixed[source] = calls
		}
	}
	sort.Strings(disagree)
	metric := map[string]int64{}
	for _, operation := range []string{"GetMetricData", "GetMetricStatistics"} {
		if n := fake.OperationCount(operation); n > 0 {
			metric[operation] = n
		}
	}
	for key, n := range fronted.metricReads() {
		metric["server "+key] = n
	}
	counted := total
	if !countGlobal {
		counted = total - global
	}
	s.out.put("cost_sizing", map[string]any{"regions": regions, "count_global": countGlobal, "counted_calls": counted, "global_calls": global, "simulated_from": start, "simulated_to": now, "simulation_seconds": took.Seconds(),
		"fake_requests": fake.TotalRequests(), "ledger_calls": total, "ledger": stored, "card_status": cost.status, "card_calls_24h": doc.Calls24h,
		"card_account_total": cardTotal, "card_by_source": bySource, "card_reads": lines, "disagree": disagree, "metric_reads": metric, "sizing_figure": sizingDay,
		"ledger_by_source": ledgerBySource, "stretched_by_hour": planByHour, "stretched_at_end": finalStretch, "quiet_regions_at_end": quietRegions,
		"card_plans": json.RawMessage(planField(cost.body)), "card_direct_usd": doc.EstimateMonth.DirectUSD, "ledger_first_read_and_reread_rows": suffixed,
		"card_own_rows": ownRows})

	if cost.status != http.StatusOK {
		t.Fatalf("cost card = %d %.300s", cost.status, cost.body)
	}
	// The cost answer names the plan each account's reads run at, the
	// projected day it was chosen from and why.
	if !strings.Contains(string(cost.body), `"plans":`) {
		t.Errorf("the cost answer carries no plans field: %.300s", cost.body)
	}
	if len(doc.Plans) != 1 || doc.Plans[0].Account != sizingAccount || doc.Plans[0].Target != 20000 || doc.Plans[0].Projected <= 0 || doc.Plans[0].Reason == "" ||
		doc.Plans[0].Plan.Quiet < 1 || doc.Plans[0].Plan.Healthy < 1 || doc.Plans[0].Plan.Rotation < 1 || doc.Plans[0].Plan.Inventory < 1 {
		t.Errorf("the cost answer's plans[] is not the account's one plan at the 20,000 target: %s", planField(cost.body))
	}
	if len(suffixed) == 0 {
		t.Errorf("the ledger holds no first-read or re-read row after a first day: the card's pricing of them is not exercised")
	}
	if len(ownRows) > 0 {
		t.Errorf("the cost card shows first-read or re-read rows on their own: %v", ownRows)
	}
	if countGlobal && doc.EstimateMonth.DirectUSD <= 0 {
		t.Errorf("the cost card's direct USD is %.2f after a day that read S3", doc.EstimateMonth.DirectUSD)
	}
	if total > 20000 {
		t.Errorf("half of the sizing account's day made %d calls, over the 20,000 daily target", total)
	}
	if global == 0 {
		t.Errorf("no global unit calls in the ledger: the global units did not run")
	}
	if !within(cardTotal, low.total, high.total) || !within(doc.Calls24h, low.total, high.total) {
		t.Errorf("the cost card shows %d calls for the account (%d in all) and the ledger %d to %d", cardTotal, doc.Calls24h, low.total, high.total)
	}
	for _, read := range []string{"network_acls", "listeners", "function_urls", "api_auth", "public_images", "rds_snapshots"} {
		if lines[read] <= 0 {
			t.Errorf("after a day the cost card shows no calls for the %s read: %v", read, lines)
		}
	}
	if len(disagree) > 0 {
		t.Errorf("the cost card and the ledger disagree: %v", disagree)
	}
	if countGlobal && (bySource[collect.SourceCredentialReport] == 0 ||
		!within(bySource[collect.SourceCredentialReport], lowBySource[collect.SourceCredentialReport], ledgerBySource[collect.SourceCredentialReport])) {
		t.Errorf("the credential report source: card %d, ledger %d; want equal and read", bySource[collect.SourceCredentialReport], ledgerBySource[collect.SourceCredentialReport])
	}
	if len(metric) > 0 {
		t.Errorf("a day of collection read CloudWatch metric data: %v", metric)
	}
	if len(planByHour) > 0 || len(finalStretch) > 0 {
		t.Errorf("the daily target stretched the sizing account's reads, want the plan {1,1,1,1} all day: by hour %v, at the end %v", planByHour, finalStretch)
	}
}

// planField is the cost answer's plans field as sent, or null.
func planField(body []byte) []byte {
	var doc struct {
		Plans json.RawMessage `json:"plans"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Plans) == 0 {
		return []byte("null")
	}
	return doc.Plans
}
