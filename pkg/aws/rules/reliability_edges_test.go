package rules

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// Edge shapes a real estate produces for the reliability rules: the exact
// thresholds, every CloudFormation status, large attachment lists, and the
// volatile reads that must never reopen a rejected issue.

// ---- certificates at their thresholds ----

// A certificate is judged against the exact 14- and 30-day lines: under
// the line opens, on it does not. An imported certificate opens at 30
// days, a managed one only under 14 days or when its renewal is stuck.
func TestCertificateThresholds(t *testing.T) {
	rule := certificateExpiring{}
	day := 24 * time.Hour
	acmView := func(resources ...model.Resource) issues.ViewData { return viewOf([]string{"acm"}, resources) }
	want := func(id string, severity issues.Severity) []rulestest.Want {
		return []rulestest.Want{{Owner: arnOf("acm", "certificate/"+id), Severity: severity, Region: testRegion}}
	}
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "imported, exactly 14 days left", View: acmView(certificate("i14", "IMPORTED", "", publicBalancer, 14*day)), Want: want("i14", issues.SeverityMedium)},
		{Name: "imported, a second under 14 days", View: acmView(certificate("i13", "IMPORTED", "", publicBalancer, 14*day-time.Second)), Want: want("i13", issues.SeverityHigh)},
		{Name: "imported, exactly 30 days left", View: acmView(certificate("i30", "IMPORTED", "", publicBalancer, 30*day))},
		{Name: "imported, a second under 30 days", View: acmView(certificate("i29", "IMPORTED", "", publicBalancer, 30*day-time.Second)), Want: want("i29", issues.SeverityMedium)},
		{Name: "managed renewing, exactly 14 days left", View: acmView(certificate("m14", "AMAZON_ISSUED", "PENDING_AUTO_RENEWAL", publicBalancer, 14*day))},
		{Name: "managed renewing, a second under 14 days", View: acmView(certificate("m13", "AMAZON_ISSUED", "PENDING_AUTO_RENEWAL", publicBalancer, 14*day-time.Second)),
			Want: want("m13", issues.SeverityHigh)},
		{Name: "managed renewing, 20 days left", View: acmView(certificate("m20", "AMAZON_ISSUED", "PENDING_AUTO_RENEWAL", publicBalancer, 20*day))},
		{Name: "managed renewal failed, 20 days left", View: acmView(certificate("mf", "AMAZON_ISSUED", "FAILED", publicBalancer, 20*day)), Want: want("mf", issues.SeverityMedium)},
		{Name: "managed renewal failed, 5 days left", View: acmView(certificate("mf5", "AMAZON_ISSUED", "FAILED", publicBalancer, 5*day)), Want: want("mf5", issues.SeverityHigh)},
		{Name: "managed renewed (SUCCESS), 20 days left", View: acmView(certificate("ms", "AMAZON_ISSUED", "SUCCESS", publicBalancer, 20*day))},
		{Name: "expires at the as-of instant", View: acmView(certificate("now", "AMAZON_ISSUED", "", publicBalancer, 0)), Want: want("now", issues.SeverityCritical)},
		// InUseBy empty (ACM says it is attached to nothing): never an
		// issue, however close or long past.
		{Name: "imported, 5 days, attached to nothing", View: acmView(certificate("n5", "IMPORTED", "", "none", 5*day))},
		{Name: "managed renewal failed, attached to nothing", View: acmView(certificate("nf", "AMAZON_ISSUED", "FAILED", "none", 3*day))},
		{Name: "expired a year ago, attached to nothing", View: acmView(certificate("ny", "IMPORTED", "", "none", -365*day))},
		// One user, and the most the collector lists (a wildcard on many
		// load balancers and distributions): the issue is one the store
		// accepts.
		{Name: "imported, one user", View: acmView(certificate("u1", "IMPORTED", "", publicBalancer, 20*day)), Want: want("u1", issues.SeverityMedium)},
		{Name: "imported, the most users listed", View: acmView(certificate("u10", "IMPORTED", "", manyUsers(model.MaxInUseByListed), 20*day)),
			Want: want("u10", issues.SeverityMedium)},
	})
}

// manyUsers is count load balancer ARNs, comma-separated as the collector
// stores them.
func manyUsers(count int) string {
	var users []string
	for index := range count {
		users = append(users, arnOf("elasticloadbalancing", "loadbalancer/app/edge-"+strconv.Itoa(index)+"/0a1b2c3d4e5f6a7b"))
	}
	return strings.Join(users, ",")
}

// A certificate on more resources than the collector lists says so: the
// evidence must not read as if the listed ones were all of them.
func TestCertificateEvidenceDoesNotUnderstateItsUsers(t *testing.T) {
	cert := certificate("wild", "IMPORTED", "", manyUsers(model.MaxInUseByListed), 20*24*time.Hour)
	cert.Relations = nil
	for index := range 150 {
		cert.Relations = append(cert.Relations, model.Relation{Type: model.RelationAttachedTo,
			Target: arnOf("elasticloadbalancing", "loadbalancer/app/edge-"+strconv.Itoa(index)+"/0a1b2c3d4e5f6a7b")})
	}
	findings := certificateExpiring{}.Evaluate(issues.NewView(viewOf([]string{"acm"}, []model.Resource{cert})))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v; want one", findings)
	}
	for _, link := range findings[0].Evidence {
		if strings.HasPrefix(link.Text, "Attached to ") && !strings.Contains(link.Text, "150") && !strings.Contains(link.Text, "more") {
			t.Fatalf("evidence %q names %d of 150 users and does not say there are more", link.Text, model.MaxInUseByListed)
		}
	}
}

// A certificate's material holds only its band and a stuck renewal: the
// days left inside a band, the list of users and a renewal moving between
// normal states never reopen a rejected issue; a stuck renewal does.
func TestCertificateMaterialStability(t *testing.T) {
	day := 24 * time.Hour
	rulestest.MaterialStability(t, certificateExpiring{}, rulestest.Stability{
		View: viewOf([]string{"acm"}, []model.Resource{certificate("m", "AMAZON_ISSUED", "PENDING_AUTO_RENEWAL", publicBalancer, 10*day)}),
		Volatile: func(cycle int, data *issues.ViewData) {
			attributes := data.Resources[0].Attributes
			attributes[model.AttrNotAfter] = rulestest.Now.Add(time.Duration(1+cycle%12) * day).Format(time.RFC3339)
			attributes[model.AttrInUseBy] = manyUsers(1 + cycle%model.MaxInUseByListed)
		},
		Material: func(data *issues.ViewData) { data.Resources[0].Attributes[model.AttrRenewal] = "FAILED" },
	})
}

// ---- runtimes at their deprecation date ----

// The runtime table turns at UTC midnight of the deprecation date, by the
// view's as-of time, whatever zone that time is written in; 90 days before
// is soon. A runtime the table does not know never raises.
func TestRuntimeSupportAtItsDate(t *testing.T) {
	midnight := day("2026-11-10") // dotnet8
	tokyo := time.FixedZone("JST", 9*60*60)
	for name, tc := range map[string]struct {
		runtime string
		asOf    time.Time
		want    Support
	}{
		"on the date, UTC midnight":         {"dotnet8", midnight, SupportPast},
		"a second before the date":          {"dotnet8", midnight.Add(-time.Second), SupportSoon},
		"a second before, written in Tokyo": {"dotnet8", midnight.Add(-time.Second).In(tokyo), SupportSoon},
		"on the date, written in Tokyo":     {"dotnet8", midnight.In(tokyo), SupportPast},
		"exactly 90 days before":            {"nodejs22.x", day("2027-05-30").Add(-soonWindow), SupportSoon},
		"90 days and a second before":       {"nodejs22.x", day("2027-05-30").Add(-soonWindow - time.Second), SupportSupported},
		"unknown runtime":                   {"python3.16", midnight, SupportUnknown},
		"unknown runtime long after":        {"nodejs30.x", day("2040-01-01"), SupportUnknown},
		"container image, no runtime":       {"", midnight, SupportUnknown},
	} {
		if got, _ := RuntimeSupport(tc.runtime, tc.asOf); got != tc.want {
			t.Errorf("%s: %s at %s reads %s; want %s", name, tc.runtime, tc.asOf.Format(time.RFC3339), got, tc.want)
		}
	}
	// The rule reads the view's as-of time, never the wall clock: a view
	// read the day before the date says soon, even when evaluated later.
	lambdaView := func(asOf time.Time, resources ...model.Resource) issues.ViewData {
		view := viewOf([]string{"lambda"}, resources)
		view.AsOf = asOf
		return view
	}
	owner := arnOf("lambda", "function:billing")
	rulestest.Run(t, runtimeEndOfSupport{}, []rulestest.Case{
		{Name: "the day before, soon", View: lambdaView(midnight.Add(-time.Hour), function("billing", "dotnet8")),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "reaches end of support on 2026-11-10"}}},
		{Name: "at midnight, past", View: lambdaView(midnight, function("billing", "dotnet8")),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "past end of support (2026-11-10)"}}},
		{Name: "unknown runtime", View: lambdaView(midnight, function("billing", "dotnet11"))},
	})
}

// ---- quotas at their thresholds ----

// Usage is compared with the quota in whole percent: exactly 80 % is
// medium and exactly 90 % high, a hair under each is the band below. A
// quota of 0, or none read, raises nothing. Internet gateways and security
// groups count per Region like VPCs.
func TestQuotaThresholds(t *testing.T) {
	rule := quotaNearLimit{}
	const sgCode, igwCode = "L-E79EC296", "L-A4707A72"
	owner := func(code string) string {
		return model.ARN("aws", "servicequotas", testRegion, rulestest.Account, "vpc/"+code)
	}
	groups := func(region string, count int) []model.Resource {
		var out []model.Resource
		for index := range count {
			group := resource("vpc", "security-group", model.ARN("aws", "ec2", region, rulestest.Account, "security-group/sg-"+strconv.Itoa(index)), "sg", "", nil)
			group.Region = region
			out = append(out, group)
		}
		return out
	}
	gateways := func(count int) []model.Resource {
		var out []model.Resource
		for index := range count {
			out = append(out, resource("vpc", "internet-gateway", arnOf("ec2", "internet-gateway/igw-"+strconv.Itoa(index)), "igw", "", nil))
		}
		return out
	}
	quotaView := func(resources []model.Resource, health ...model.Health) issues.ViewData {
		return viewOf([]string{"service-quotas", "vpc"}, resources, health...)
	}
	sgQuota := quota(testRegion, sgCode, "VPC security groups per Region", 2500)
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "security groups exactly 80 %", View: quotaView(groups(testRegion, 2000), sgQuota),
			Want: []rulestest.Want{{Owner: owner(sgCode), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "80%"}}},
		{Name: "security groups one under 80 %", View: quotaView(groups(testRegion, 1999), sgQuota)},
		{Name: "security groups exactly 90 %", View: quotaView(groups(testRegion, 2250), sgQuota),
			Want: []rulestest.Want{{Owner: owner(sgCode), Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "90%"}}},
		{Name: "security groups one under 90 %", View: quotaView(groups(testRegion, 2249), sgQuota),
			Want: []rulestest.Want{{Owner: owner(sgCode), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "89%"}}},
		{Name: "over the limit", View: quotaView(groups(testRegion, 2600), sgQuota),
			Want: []rulestest.Want{{Owner: owner(sgCode), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "security groups in another Region", View: quotaView(groups(otherRegion, 2400), sgQuota)},
		{Name: "internet gateways 4 of 5", View: quotaView(gateways(4), quota(testRegion, igwCode, "Internet gateways per Region", 5)),
			Want: []rulestest.Want{{Owner: owner(igwCode), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "a quota of 0", View: quotaView(vpcs(testRegion, 3), quota(testRegion, "L-F678F1CE", "VPCs per Region", 0))},
		{Name: "no quota value read", View: quotaView(vpcs(testRegion, 5))},
		{Name: "an empty Region at a quota of 5", View: quotaView(nil, quota(testRegion, "L-F678F1CE", "VPCs per Region", 5))},
	})
}

// ---- stacks across every CloudFormation status ----

// Every status AWS documents for a stack: the *_FAILED ones are medium,
// ROLLBACK_COMPLETE (a creation that failed and was never retried) is
// low, and everything in progress or settled raises nothing.
func TestStackEveryCloudFormationStatus(t *testing.T) {
	medium := []string{"CREATE_FAILED", "ROLLBACK_FAILED", "DELETE_FAILED", "UPDATE_FAILED", "UPDATE_ROLLBACK_FAILED", "IMPORT_ROLLBACK_FAILED"}
	quiet := []string{"CREATE_IN_PROGRESS", "CREATE_COMPLETE", "ROLLBACK_IN_PROGRESS", "DELETE_IN_PROGRESS", "DELETE_COMPLETE",
		"UPDATE_IN_PROGRESS", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "UPDATE_COMPLETE", "UPDATE_ROLLBACK_IN_PROGRESS",
		"UPDATE_ROLLBACK_COMPLETE_CLEANUP_IN_PROGRESS", "UPDATE_ROLLBACK_COMPLETE", "REVIEW_IN_PROGRESS", "IMPORT_IN_PROGRESS",
		"IMPORT_COMPLETE", "IMPORT_ROLLBACK_IN_PROGRESS", "IMPORT_ROLLBACK_COMPLETE"}
	stackView := func(resources ...model.Resource) issues.ViewData {
		return viewOf([]string{"cloudformation"}, resources)
	}
	var cases []rulestest.Case
	for _, status := range medium {
		// The collector stores the status in lower case.
		item := stack("s", strings.ToLower(status))
		cases = append(cases, rulestest.Case{Name: status, View: stackView(item),
			Want: []rulestest.Want{{Owner: item.ARN, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: status}}})
	}
	rolledBack := stack("s", "rollback_complete")
	cases = append(cases, rulestest.Case{Name: "ROLLBACK_COMPLETE", View: stackView(rolledBack),
		Want: []rulestest.Want{{Owner: rolledBack.ARN, Severity: issues.SeverityLow, Region: testRegion, TitleHas: "not retried"}}})
	for _, status := range quiet {
		cases = append(cases, rulestest.Case{Name: status, View: stackView(stack("s", strings.ToLower(status)))})
	}
	rulestest.Run(t, stackFailed{}, cases)
}

// ---- target groups behind several load balancers ----

// A target group two load balancers route to: critical when either faces
// the internet, high when both are internal, and the evidence names both.
func TestTargetGroupBehindTwoLoadBalancers(t *testing.T) {
	secondInternal := arnOf("elasticloadbalancing", "loadbalancer/app/edge-internal/1a1b2c3d4e5f6a7b")
	failing := targetGroup(webGroup, "unhealthy=2", "10.2.42.1:8080 unhealthy Target.Timeout; 10.2.42.2:8080 unhealthy Target.Timeout")
	want := func(severity issues.Severity) []rulestest.Want {
		return []rulestest.Want{{Owner: webGroup, Severity: severity, Region: testRegion, TitleHas: "no healthy targets"}}
	}
	rulestest.Run(t, targetGroupUnhealthy{}, []rulestest.Case{
		{Name: "one internal, one internet-facing", View: elbView(balancer(secondInternal, "internal", webGroup), balancer(publicBalancer, "internet-facing", webGroup), failing),
			Want: want(issues.SeverityCritical)},
		{Name: "internet-facing listed first", View: elbView(balancer(publicBalancer, "internet-facing", webGroup), balancer(secondInternal, "internal", webGroup), failing),
			Want: want(issues.SeverityCritical)},
		{Name: "both internal", View: elbView(balancer(secondInternal, "internal", webGroup), balancer(internalBalancer, "internal", webGroup), failing),
			Want: want(issues.SeverityHigh)},
		{Name: "draining and unused targets only", View: elbView(balancer(publicBalancer, "internet-facing", webGroup), targetGroup(webGroup, "draining=2,unused=1", ""))},
	})
	findings := targetGroupUnhealthy{}.Evaluate(issues.NewView(elbView(
		balancer(secondInternal, "internal", webGroup), balancer(publicBalancer, "internet-facing", webGroup), failing)))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v; want one per target group", findings)
	}
	behind := ""
	for _, link := range findings[0].Evidence {
		if strings.HasPrefix(link.Text, "Behind load balancer") {
			behind = link.Text
		}
	}
	// The kit's load balancers are named by the last part of their ARN.
	if !strings.Contains(behind, lastPart(publicBalancer, "/")) || !strings.Contains(behind, lastPart(secondInternal, "/")) {
		t.Fatalf("evidence %q; want both load balancers named", behind)
	}
	// The count of failing targets is volatile; a second load balancer
	// turning internet-facing is material.
	rulestest.MaterialStability(t, targetGroupUnhealthy{}, rulestest.Stability{
		View: elbView(balancer(secondInternal, "internal", webGroup), balancer(internalBalancer, "internal", webGroup), failing),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[2].Attributes = map[string]string{model.AttrTargetStates: "unhealthy=" + strconv.Itoa(1+cycle%7),
				model.AttrTargets: "10.2.42." + strconv.Itoa(cycle%250) + ":8080 unhealthy Target.Timeout"}
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes = map[string]string{model.AttrScheme: "internet-facing"}
		},
	})
}

// ---- ECS services scaled to zero ----

// A service scaled to zero is never below desired, whatever its tasks or
// rollout show while it drains; the running count moving inside "below
// desired" never reopens a rejected issue.
func TestECSServiceScaledToZero(t *testing.T) {
	ecsView := func(resources ...model.Resource) issues.ViewData { return viewOf([]string{"ecs"}, resources) }
	rulestest.Run(t, ecsServiceBelowDesired{}, []rulestest.Case{
		{Name: "desired 0, tasks still stopping", View: ecsView(ecsService(0, 3, "completed"))},
		{Name: "desired 0, rollout stuck for hours", View: ecsView(started(ecsService(0, 0, "in_progress"), 5*time.Hour))},
		{Name: "desired 0, rollout failed", View: ecsView(started(ecsService(0, 0, "failed"), time.Hour))},
		{Name: "desired unreadable", View: ecsView(resource("ecs", "service", checkoutService, "checkout", "active", map[string]string{model.AttrRunning: "0"}))},
	})
	rulestest.MaterialStability(t, ecsServiceBelowDesired{}, rulestest.Stability{
		View: ecsView(ecsService(10, 6, "completed")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrRunning] = strconv.Itoa(1 + cycle%9)
		},
		Material: func(data *issues.ViewData) { data.Resources[0].Attributes[model.AttrRunning] = "0" },
	})
}

// ---- EKS insights flipping between WARNING and ERROR ----

// An insight that flips between WARNING (the collector keeps nothing) and
// ERROR, with AWS rewording its reason and the resources it lists each
// time, keeps a rejected issue rejected; the insight's category changing is
// material.
func TestClusterInsightFlipKeepsARejection(t *testing.T) {
	insightView := func(health ...model.Health) issues.ViewData { return viewOf([]string{"eks-insights"}, nil, health...) }
	upgrade := insight(model.SourceUpgradeInsight, "0a0a0a0a-0000-4000-8000-0000000000b1",
		"Deprecated APIs removed in Kubernetes v1.32: Deprecated API usage detected within last 30 days.")
	rulestest.MaterialStability(t, clusterInsight{}, rulestest.Stability{
		View: insightView(upgrade),
		Volatile: func(cycle int, data *issues.ViewData) {
			if cycle%2 == 1 {
				// WARNING: the collector keeps no item.
				data.Health = nil
				return
			}
			data.Health[0].Summary = "Deprecated APIs removed in Kubernetes v1.32: Deprecated API usage detected within last " + strconv.Itoa(cycle) + " days."
			data.Health[0].Since = rulestest.Now.Add(-time.Duration(cycle) * time.Hour)
			data.Health[0].Children = []string{"/apis/policy/v1beta1/podsecuritypolicies/" + strconv.Itoa(cycle)}
		},
		Material: func(data *issues.ViewData) { data.Health[0].Source = model.SourceConfigInsight },
	})
	// Not rejected, each flip back to ERROR opens the issue again: the
	// rule is not transient, so WARNING resolves it.
	var flips []issues.ViewData
	for cycle := range 6 {
		if cycle%2 == 0 {
			flips = append(flips, insightView(upgrade))
		} else {
			flips = append(flips, insightView())
		}
	}
	if opens := rulestest.Opens(t, clusterInsight{}, flips); opens != 3 {
		t.Fatalf("three ERROR spells opened %d times; want 3", opens)
	}
}
