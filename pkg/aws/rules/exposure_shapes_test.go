package rules

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// Network shapes real estates hold, each judged by the internet path rule
// as AWS would route the traffic.

var sshGroupOwner = portOwner(ec2ARN("security-group", "sg-ssh"), "22")

// aclOf is a network ACL on the public subnet with the given entries.
func aclOf(entries ...model.PortRule) model.Resource {
	return networkACL("acl-edge", false, entries, pubSubnet)
}

func aclIn(number int, deny bool, protocol string, from, to int, cidr string) model.PortRule {
	return model.PortRule{Number: number, Deny: deny, Protocol: protocol, FromPort: from, ToPort: to, CIDR: cidr}
}

func aclOut(number int, deny bool, protocol string, from, to int, cidr string) model.PortRule {
	rule := aclIn(number, deny, protocol, from, to, cidr)
	rule.Egress = true
	return rule
}

// Network ACL entries are evaluated in rule-number order, first match
// wins, in each direction: a lower deny shadows a higher allow, a deny of
// part of the internet leaves the rest in, and the reply leaves only when
// the client's ephemeral ports are allowed out.
func TestInternetPathNetworkACLOrder(t *testing.T) {
	ssh := securityGroup("sg-ssh", world("tcp", 22, 22))
	bastion := host("i-0bastion", pubSubnet, true, false, "sg-ssh")
	allOut := aclOut(100, false, "all", -1, -1, "0.0.0.0/0")
	high := []rulestest.Want{{Owner: sshGroupOwner, Severity: issues.SeverityHigh, Region: testRegion}}
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "a lower deny of every protocol shadows a later allow of the port", View: pathView(bastion, ssh,
			aclOf(aclIn(90, true, "all", -1, -1, "0.0.0.0/0"), aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), allOut))},
		{Name: "a lower deny of a port range shadows a later allow of everything", View: pathView(bastion, ssh,
			aclOf(aclIn(90, true, "tcp", 0, 1023, "0.0.0.0/0"), aclIn(100, false, "all", -1, -1, "0.0.0.0/0"), allOut))},
		{Name: "a lower allow wins over a later deny of the port", View: pathView(bastion, ssh,
			aclOf(aclIn(100, false, "tcp", 0, 1023, "0.0.0.0/0"), aclIn(110, true, "tcp", 22, 22, "0.0.0.0/0"), allOut)), Want: high},
		{Name: "a deny of one range leaves the rest of the internet in", View: pathView(bastion, ssh,
			aclOf(aclIn(90, true, "tcp", 22, 22, "203.0.113.0/24"), aclIn(100, false, "all", -1, -1, "0.0.0.0/0"), allOut)), Want: high},
		{Name: "an allow of one range only is no internet path", View: pathView(bastion, ssh,
			aclOf(aclIn(100, false, "tcp", 22, 22, "203.0.113.0/24"), allOut))},
		{Name: "the port in, replies out on 1024-65535", View: pathView(bastion, ssh,
			aclOf(aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), aclOut(100, false, "tcp", 1024, 65535, "0.0.0.0/0"))), Want: high},
		{Name: "the port in, every ephemeral port denied out before the allow", View: pathView(bastion, ssh,
			aclOf(aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), aclOut(90, true, "tcp", 1024, 65535, "0.0.0.0/0"), allOut))},
		{Name: "the port in, replies out only to IPv6", View: pathView(bastion, ssh,
			aclOf(aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), aclOut(100, false, "all", -1, -1, "::/0")))},
		{Name: "the port in over UDP only", View: pathView(bastion, ssh,
			aclOf(aclIn(100, false, "udp", 0, 65535, "0.0.0.0/0"), allOut))},
	})
}

// Two subnets of one VPC: one on the main route table, which routes to the
// internet gateway, and one with an explicit table that does not. A group
// on an interface in each owns one issue that lists only the reachable
// interface.
func TestInternetPathMainTableAndExplicitTable(t *testing.T) {
	pg := securityGroup("sg-pg", world("tcp", 5432, 5432))
	view := pathView(host("i-0onmain", mainSubnet, true, false, "sg-pg"), host("i-0explicit", privSubnet, true, false, "sg-pg"), pg)
	findings := internetPath{}.Evaluate(issues.NewView(view))
	if len(findings) != 1 || findings[0].Owner != portOwner(ec2ARN("security-group", "sg-pg"), "5432") || findings[0].Severity != issues.SeverityCritical {
		t.Fatalf("findings %+v; want one critical issue on sg-pg port 5432", findings)
	}
	reach := findings[0].Evidence[len(findings[0].Evidence)-1].Text
	if !strings.Contains(reach, "eni-i-0onmain") || strings.Contains(reach, "eni-i-0explicit") {
		t.Fatalf("reachable %q; want the main-table interface only", reach)
	}
	var mainLink bool
	for _, evidence := range findings[0].Evidence {
		mainLink = mainLink || strings.Contains(evidence.Text, "main table rtb-main")
	}
	if !mainLink {
		t.Fatalf("evidence %+v; want the route through the main table named", findings[0].Evidence)
	}
}

// An instance with three interfaces, each in its own subnet behind its own
// group: only the interface with a public address, in a subnet with an
// internet route, opens its group's port. Moving the Elastic IP to another
// interface moves the issue to that interface's group.
func TestInternetPathThreeInterfacesAndAMovedElasticIP(t *testing.T) {
	groups := []model.Resource{securityGroup("sg-a-ssh", world("tcp", 22, 22)), securityGroup("sg-b-pg", world("tcp", 5432, 5432)),
		securityGroup("sg-c-all", world("all", -1, -1))}
	instance := instanceIn("i-0multi", "running")
	eipOn := func(public string) []model.Resource {
		out := []model.Resource{instance,
			attachedInterface("eni-eth0", "i-0multi", privSubnet, public == "eth0", false, "sg-a-ssh"),
			attachedInterface("eni-eth1", "i-0multi", pubSubnet, public == "eth1", false, "sg-b-pg"),
			attachedInterface("eni-eth2", "i-0multi", mainSubnet, public == "eth2", false, "sg-c-all")}
		return append(out, groups...)
	}
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "Elastic IP on eth1", View: pathView(eipOn("eth1")...),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-b-pg"), "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "Elastic IP moved to eth2", View: pathView(eipOn("eth2")...),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-c-all"), "all"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "Elastic IP on eth0 in the private subnet", View: pathView(eipOn("eth0")...)},
		{Name: "no Elastic IP", View: pathView(eipOn("")...)},
	})
}

// A dual-stack host: the path is proven over whichever family every link
// lets through, and the fix revokes the rule of that family.
func TestInternetPathDualStack(t *testing.T) {
	both := securityGroup("sg-ssh", world("tcp", 22, 22), model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "::/0"})
	onlyV4 := securityGroup("sg-ssh", world("tcp", 22, 22))
	dual := host("i-0dual", pubSubnet, true, true, "sg-ssh")
	denyV4 := networkACL("acl-v6only", false, []model.PortRule{aclIn(50, true, "all", -1, -1, "0.0.0.0/0"), aclIn(100, false, "all", -1, -1, "::/0"),
		aclOut(100, false, "all", -1, -1, "::/0"), aclOut(110, false, "all", -1, -1, "0.0.0.0/0")}, pubSubnet)
	view := func(ipv4, ipv6 string, resources ...model.Resource) issues.ViewData {
		return viewOf(pathInputs, append([]model.Resource{routeTableFor("rtb-dual", false, ipv4, ipv6, pubSubnet), networkACL("acl-default", true, openACL())}, resources...))
	}
	high := []rulestest.Want{{Owner: sshGroupOwner, Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "port 22"}}
	medium := []rulestest.Want{{Owner: sshGroupOwner, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "not fully proven"}}
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "IPv4 denied by the network ACL, IPv6 proven", View: view("yes", "yes", dual, both, denyV4), Want: high},
		{Name: "IPv4 route only narrower, IPv6 proven", View: view("partial", "yes", dual, both), Want: high},
		{Name: "IPv4 proven, no IPv6 route", View: view("yes", "no", dual, both), Want: high},
		{Name: "both families only narrower routes", View: view("partial", "partial", dual, both), Want: medium},
		{Name: "IPv4 denied, and the group opens only IPv4", View: view("yes", "yes", dual, onlyV4, denyV4)},
	})
	findings := internetPath{}.Evaluate(issues.NewView(view("yes", "yes", dual, both, denyV4)))
	if len(findings) != 1 || len(findings[0].Steps) != 1 || !strings.Contains(findings[0].Steps[0].Command, `"Ipv6Ranges":[{"CidrIpv6":"::/0"}]`) {
		t.Fatalf("findings %+v; want the fix to revoke the ::/0 rule, the one the proven path uses", findings)
	}
}

// Port ranges as groups write them: a range is judged per sensitive port
// inside it, TCP over the whole range or every protocol is one finding for
// every port, and UDP or ICMP opens no TCP port.
func TestInternetPathPortRanges(t *testing.T) {
	owner := func(port string) string { return portOwner(ec2ARN("security-group", "sg-range"), port) }
	view := func(rules ...model.PortRule) issues.ViewData {
		return pathView(host("i-0range", pubSubnet, true, false, "sg-range"), securityGroup("sg-range", rules...))
	}
	critical := func(ports ...string) []rulestest.Want {
		var out []rulestest.Want
		for _, port := range ports {
			out = append(out, rulestest.Want{Owner: owner(port), Severity: issues.SeverityCritical, Region: testRegion})
		}
		return out
	}
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "tcp 0-65535", View: view(world("tcp", 0, 65535)), Want: critical("all")},
		{Name: "tcp 1-65535", View: view(world("tcp", 1, 65535)), Want: critical("all")},
		{Name: "every protocol (-1)", View: view(world("all", -1, -1)), Want: critical("all")},
		{Name: "tcp 3300-3400 holds 3306 and 3389", View: view(world("tcp", 3300, 3400)),
			Want: append(critical("3306"), rulestest.Want{Owner: owner("3389"), Severity: issues.SeverityHigh, Region: testRegion})},
		{Name: "tcp 6000-6500 holds 6379 and 6443", View: view(world("tcp", 6000, 6500)), Want: critical("6379", "6443")},
		{Name: "tcp 2375-2376", View: view(world("tcp", 2375, 2376)), Want: critical("2375", "2376")},
		{Name: "a single 22", View: view(world("tcp", 22, 22)), Want: []rulestest.Want{{Owner: owner("22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "tcp 23-1432 holds no sensitive port", View: view(world("tcp", 23, 1432))},
		{Name: "udp 0-65535", View: view(world("udp", 0, 65535))},
		{Name: "icmp", View: view(world("icmp", -1, -1))},
	})
}

// A group that opens every port behind a network ACL that lets only SSH in
// reaches remote login only: the proven path is to port 22, which is high,
// never critical.
func TestInternetPathEveryPortBehindAnSSHOnlyACL(t *testing.T) {
	sshOnly := aclOf(aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), aclOut(100, false, "all", -1, -1, "0.0.0.0/0"))
	for name, group := range map[string]model.Resource{
		"every protocol": securityGroup("sg-wide", world("all", -1, -1)),
		"tcp 0-65535":    securityGroup("sg-wide", world("tcp", 0, 65535)),
	} {
		findings := internetPath{}.Evaluate(issues.NewView(pathView(host("i-0wide", pubSubnet, true, false, "sg-wide"), group, sshOnly)))
		if len(findings) == 0 {
			t.Fatalf("%s: no finding; the internet reaches SSH", name)
		}
		for _, finding := range findings {
			if finding.Severity == issues.SeverityCritical {
				t.Errorf("%s: %s %q is critical; only port 22 is reachable, which is high", name, finding.Owner, finding.Title)
			}
		}
	}
}

// Load balancers: a listener on 443 is no path to the target's 5432; a
// network load balancer with no group is judged through its targets in
// their own subnet; an internal load balancer is never internet.
func TestInternetPathLoadBalancerShapes(t *testing.T) {
	balancer := func(arn, scheme string, groups ...string) model.Resource {
		relations := []model.Relation{{Type: model.RelationInSubnet, Target: ec2ARN("subnet", pubSubnet)}}
		for _, group := range groups {
			relations = append(relations, model.Relation{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", group)})
		}
		return resource(inputELB, "load-balancer", arn, lastPart(arn, "/"), "active", map[string]string{model.AttrScheme: scheme, model.AttrVPC: netVPC}, relations...)
	}
	listenerOn := func(balancer string, port, groups string) model.Resource {
		return model.Resource{ARN: balancer + "/listener/" + port, Service: inputListeners, Type: model.SettingType, Account: rulestest.Account,
			Region: testRegion, Name: "TCP:" + port, Attributes: map[string]string{model.AttrSubject: balancer, model.AttrPort: port, model.AttrTargetGroups: groups}}
	}
	targets := arnOf("elasticloadbalancing", "targetgroup/pg/0e0e")
	pgTargets := resource(inputELB, "target-group", targets, "pg", "healthy", map[string]string{model.AttrPort: "5432", model.AttrTargets: "i-0pg:5432 healthy"},
		model.Relation{Type: model.RelationRoutesTo, Target: ec2ARN("instance", "i-0pg")})
	pgTarget := attachedInterface("eni-pg", "i-0pg", privSubnet, false, false, "sg-pg")
	pgOpen := securityGroup("sg-pg", world("tcp", 5432, 5432))
	alb := arnOf("elasticloadbalancing", "loadbalancer/app/front/0f0f")
	nlb := arnOf("elasticloadbalancing", "loadbalancer/net/pg/0a1a")
	internal := arnOf("elasticloadbalancing", "loadbalancer/net/inside/0b1b")
	denyPG := networkACL("acl-priv", false, []model.PortRule{aclIn(90, true, "tcp", 5432, 5432, "0.0.0.0/0"), aclIn(100, false, "all", -1, -1, "0.0.0.0/0"),
		aclOut(100, false, "all", -1, -1, "0.0.0.0/0")}, privSubnet)
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "an ALB on 443 forwarding to target port 5432", View: pathView(balancer(alb, "internet-facing", "sg-443"), securityGroup("sg-443", world("tcp", 443, 443)),
			listenerOn(alb, "443", targets), pgTargets, pgTarget, pgOpen)},
		{Name: "an NLB with no group on 5432 to an instance in a private subnet", View: pathView(balancer(nlb, "internet-facing"), listenerOn(nlb, "5432", targets),
			pgTargets, pgTarget, pgOpen),
			Want: []rulestest.Want{{Owner: portOwner(nlb, "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "an NLB whose target's subnet ACL denies the port", View: pathView(balancer(nlb, "internet-facing"), listenerOn(nlb, "5432", targets),
			pgTargets, pgTarget, pgOpen, denyPG)},
		{Name: "an internal load balancer whose group opens everything", View: pathView(balancer(internal, "internal", "sg-all"), securityGroup("sg-all", world("all", -1, -1)),
			listenerOn(internal, "22", ""), listenerOn(internal, "5432", targets), pgTargets, pgTarget, pgOpen)},
	})
}

// A rejected issue whose path drops to "not fully proven" and back stays
// rejected: the severity never rises above what it was rejected at, and the
// material is the port only.
func TestInternetPathSeverityDropNeverReopens(t *testing.T) {
	pg := securityGroup("sg-pg", world("tcp", 5432, 5432))
	at := func(route string) issues.ViewData {
		return viewOf(pathInputs, []model.Resource{routeTableFor("rtb-pub", false, route, "no", pubSubnet), networkACL("acl-default", true, openACL()),
			host("i-0db", pubSubnet, true, false, "sg-pg"), pg})
	}
	views := []issues.ViewData{at("yes")}
	for cycle := range 20 {
		if cycle%2 == 0 {
			views = append(views, at("partial"))
		} else {
			views = append(views, at("yes"))
		}
	}
	if reopens := rejectedReopens(t, internetPath{}, views); reopens != 0 {
		t.Fatalf("a critical issue rejected, then dropping to medium and back 10 times, reopened %d times; want 0", reopens)
	}
	// Rejected at medium, the rise to critical reopens it once.
	rise := []issues.ViewData{at("partial"), at("partial"), at("yes"), at("yes")}
	if reopens := rejectedReopens(t, internetPath{}, rise); reopens != 1 {
		t.Fatalf("a medium issue rejected, then proven critical, reopened %d times; want 1", reopens)
	}
}

// rejectedReopens runs rule through the real life cycle: a baseline of an
// empty account, the first view (which must open an issue), a rejection
// of every open issue, then every later view, counting reopens of a
// rejected issue.
func rejectedReopens(t *testing.T, rule issues.Rule, views []issues.ViewData) int {
	t.Helper()
	now := rulestest.Now
	stored := map[string]issues.Issue{}
	pending := map[string]issues.PendingMark{}
	cadence := func(service string) time.Duration { return collect.CadenceOf(service, collect.Intervals{}) }
	run := func(data issues.ViewData, baseline bool) int {
		now = now.Add(issues.ConfirmAfter)
		data.Account, data.AsOf = rulestest.Account, now
		data.ReadAt = map[issues.ReadKey]time.Time{}
		for key := range data.Reads {
			data.ReadAt[key] = now
		}
		view := issues.NewView(data)
		whole := issues.AssessWhere(rule, view, "")
		outcome := issues.RuleOutcome{Rule: rule.ID(), Kind: rule.Kind(), Assessment: whole.Assessment, Missing: whole.Missing, Needs: whole.Needs, Add: whole.Add, Fix: whole.Fix,
			ObservedAt: whole.ObservedAt, ConfirmWindow: issues.ConfirmWindowFor(rule, cadence), Baseline: baseline,
			Regions: map[string]issues.Assessed{}, Findings: rule.Evaluate(view)}
		for _, region := range view.Regions() {
			assessed := issues.AssessWhere(rule, view, region)
			assessed.Baseline = baseline
			outcome.Regions[region] = assessed
		}
		held := make([]issues.Issue, 0, len(stored))
		for _, issue := range stored {
			held = append(held, issue)
		}
		sort.Slice(held, func(left, right int) bool { return held[left].ID < held[right].ID })
		result := issues.Advance(issues.Cycle{Account: rulestest.Account, Now: now, Issues: held, Outcomes: []issues.RuleOutcome{outcome}, Pending: pending})
		for _, mark := range result.Pend {
			pending[mark.IssueID] = mark
		}
		for _, id := range result.Unpend {
			delete(pending, id)
		}
		reopened := 0
		for _, change := range result.Changes {
			if change.Before != nil && change.Before.Rejection != nil && change.Issue.State == issues.StateRegressed {
				reopened++
			}
			stored[change.Issue.ID] = change.Issue
		}
		return reopened
	}
	empty := views[0]
	empty.Resources = nil
	run(empty, true)
	run(views[0], false)
	rejected := 0
	for id, issue := range stored {
		if !issue.State.Active() {
			continue
		}
		next, _, err := issues.Reject(issue, "qa", "accepted risk", "", now)
		if err != nil {
			t.Fatal(err)
		}
		next.Version++
		stored[id] = next
		rejected++
	}
	if rejected == 0 {
		t.Fatal("the first view opened no issue to reject")
	}
	reopens := 0
	for _, data := range views[1:] {
		reopens += run(data, false)
	}
	return reopens
}

// Buckets as real accounts hold them: the account's block covers a bucket
// whose own block is off; AWS's IsPublic verdict stands even when the
// policy grants only under conditions (AWS judged them); an ACL grant to
// every AWS account is public; a block that only stops new public
// policies leaves an existing public policy public.
func TestPublicBucketRealShapes(t *testing.T) {
	const allFour = "BlockPublicAcls,IgnorePublicAcls,BlockPublicPolicy,RestrictPublicBuckets"
	site := bucketARNOf("docs-site")
	high := []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}
	rulestest.Run(t, publicBucket{}, []rulestest.Case{
		{Name: "account block on, bucket block off, policy public", View: bucketView([]model.Resource{bucket("docs-site", "none", allFour, "yes", "", "")})},
		{Name: "account block on, bucket block off, ACL public", View: bucketView([]model.Resource{bucket("docs-site", "none", allFour, "no", "AllUsers:READ", "")})},
		{Name: "IsPublic with a condition-only policy", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "no")},
			anyoneEntry("docs-site", "")), Want: high},
		{Name: "an ACL grant to every AWS account", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "no", "AuthenticatedUsers:READ", "no")}), Want: high},
		{Name: "only new public policies blocked", View: bucketView([]model.Resource{bucket("docs-site", "BlockPublicPolicy", "none", "yes", "none", "no")}), Want: high},
		{Name: "a website anyone may list as well as read", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "yes")},
			anyoneEntry("docs-site", "s3:getobject,s3:listbucket", model.AccessRead)), Want: high},
	})
}

// One group that opens every port on two interfaces: SSH alone reaches one
// (its subnet's ACL lets only 22 in), 5432 reaches the other. The group's
// one issue is critical whichever interface is read first; with SSH alone
// reachable on both it is high.
func TestInternetPathEveryPortGradedAcrossInterfaces(t *testing.T) {
	wide := securityGroup("sg-wide", world("all", -1, -1))
	sshOnly := aclOf(aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), aclOut(100, false, "all", -1, -1, "0.0.0.0/0"))
	sshOnMain := networkACL("acl-main", false, []model.PortRule{aclIn(100, false, "tcp", 22, 22, "0.0.0.0/0"), aclOut(100, false, "all", -1, -1, "0.0.0.0/0")}, mainSubnet)
	ssh := host("i-0ssh", pubSubnet, true, false, "sg-wide")
	pg := host("i-0pg", mainSubnet, true, false, "sg-wide")
	owner := portOwner(ec2ARN("security-group", "sg-wide"), "all")
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "SSH interface read first", View: pathView(ssh, pg, wide, sshOnly),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "5432 interface read first", View: pathView(pg, ssh, wide, sshOnly),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "SSH alone on both", View: pathView(ssh, pg, wide, sshOnly, sshOnMain),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityHigh, Region: testRegion}}},
	})
	findings := internetPath{}.Evaluate(issues.NewView(pathView(ssh, pg, wide, sshOnly)))
	if len(findings) != 1 || findings[0].Material.Digest() != (issues.Material{"port": "all"}).Digest() {
		t.Fatalf("findings %+v; want one issue whose material is the port only", findings)
	}
}

// A dual-stack internet-facing ALB without public IPv4 whose group opens
// 5432 to ::/0: with no ::/0 route in its subnet there is no path; with
// one, the path is proven.
func TestDualStackLoadBalancerNeedsAnIPv6Route(t *testing.T) {
	alb := arnOf("elasticloadbalancing", "loadbalancer/app/dual/0c1c")
	balancer := resource(inputELB, "load-balancer", alb, "dual", "active",
		map[string]string{model.AttrScheme: "internet-facing", model.AttrVPC: netVPC, model.AttrIPv6: "yes", model.AttrPublicIP: "no"},
		model.Relation{Type: model.RelationInSubnet, Target: ec2ARN("subnet", pubSubnet)},
		model.Relation{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", "sg-v6pg")})
	group := securityGroup("sg-v6pg", world("tcp", 5432, 5432), model.PortRule{Protocol: "tcp", FromPort: 5432, ToPort: 5432, CIDR: "::/0"})
	listener := model.Resource{ARN: alb + "/listener/5432", Service: inputListeners, Type: model.SettingType, Account: rulestest.Account, Region: testRegion,
		Name: "TCP:5432", Attributes: map[string]string{model.AttrSubject: alb, model.AttrPort: "5432"}}
	view := func(ipv6 string) issues.ViewData {
		return viewOf(pathInputs, []model.Resource{routeTableFor("rtb-pub", false, "yes", ipv6, pubSubnet), networkACL("acl-default", true, openACL()),
			balancer, group, listener})
	}
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "no ::/0 route", View: view("no")},
		{Name: "a ::/0 route", View: view("yes"), Want: []rulestest.Want{{Owner: portOwner(alb, "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
	})
}
