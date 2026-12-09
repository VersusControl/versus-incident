package rules

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

const (
	testRegion  = "eu-south-2"
	otherRegion = "eu-west-1"
)

func arnOf(service, resource string) string {
	return model.ARN("aws", service, testRegion, rulestest.Account, resource)
}

// viewOf is a view of the kit's account whose given input services were
// read in testRegion.
func viewOf(services []string, resources []model.Resource, health ...model.Health) issues.ViewData {
	reads := map[issues.ReadKey]issues.Read{}
	for _, service := range services {
		reads[issues.ReadKey{Service: service, Region: testRegion}] = issues.ReadOK
	}
	return issues.ViewData{Account: rulestest.Account, AsOf: rulestest.Now, Resources: resources, Health: health, Reads: reads}
}

// denied is view with service's read denied in testRegion, as an install
// whose reader policy predates the read leaves it.
func denied(view issues.ViewData, service, operation string) issues.ViewData {
	view.Reads[issues.ReadKey{Service: service, Region: testRegion}] = issues.ReadNotRead
	view.Gaps = append(view.Gaps, model.Gap{Account: rulestest.Account, Region: testRegion, Service: service, Reason: model.GapDenied, Operation: operation})
	return view
}

func resource(service, typ, arn, name, state string, attributes map[string]string, relations ...model.Relation) model.Resource {
	return model.Resource{ARN: arn, Service: service, Type: typ, Account: rulestest.Account, Region: testRegion, Name: name, State: state,
		Attributes: attributes, Relations: relations}
}

// requireAdd checks that a denied read leaves the rule not assessed and
// names the permission to add, never an issue.
func requireAdd(t *testing.T, rule issues.Rule, view issues.ViewData, want ...string) {
	t.Helper()
	assessed := issues.AssessWhere(rule, issues.NewView(view), testRegion)
	if assessed.Assessment != issues.AssessNotAssessed {
		t.Fatalf("%s with a denied read: %s; want not assessed", rule.ID(), assessed.Assessment)
	}
	for _, action := range want {
		if !slices.Contains(assessed.Add, action) {
			t.Fatalf("%s with a denied read adds %v; want %s in it", rule.ID(), assessed.Add, action)
		}
	}
}

// ---- target groups ----

var (
	publicBalancer   = arnOf("elasticloadbalancing", "loadbalancer/app/edge-public/0a1b2c3d4e5f6a7b")
	internalBalancer = arnOf("elasticloadbalancing", "loadbalancer/net/k8s-ingest-ingestnl-5f6a7b8c9d/2c3d4e5f6a7b8c9d")
	webGroup         = arnOf("elasticloadbalancing", "targetgroup/edge-web/0a0a0a0a0a0a0a01")
	ingestGroup      = arnOf("elasticloadbalancing", "targetgroup/k8s-ingest-ingestnl-0c0c0c0c0c/0c0c0c0c0c0c0c03")
	oldGroup         = arnOf("elasticloadbalancing", "targetgroup/k8s-old-oldsvc-0d0d0d0d0d/0d0d0d0d0d0d0d04")
)

func balancer(arn, scheme string, groups ...string) model.Resource {
	var relations []model.Relation
	for _, group := range groups {
		relations = append(relations, model.Relation{Type: model.RelationRoutesTo, Target: group})
	}
	return resource("elbv2", "load-balancer", arn, lastPart(arn, "/"), "active", map[string]string{model.AttrScheme: scheme}, relations...)
}

func targetGroup(arn, states, targets string) model.Resource {
	attributes := map[string]string{model.AttrTargetStates: states, model.AttrTargets: targets}
	if states == "" {
		attributes = nil
	}
	name, _, _ := strings.Cut(lastPart(arn, "targetgroup/"), "/")
	return resource("elbv2", "target-group", arn, name, "", attributes)
}

func elbView(resources ...model.Resource) issues.ViewData {
	return viewOf([]string{"elbv2"}, resources)
}

// The shapes of the real survey: groups with nothing healthy behind a
// listener, one target failing on response code beside healthy ones, an
// empty group no load balancer uses, a deploy still registering targets.
func TestTargetGroupUnhealthy(t *testing.T) {
	rule := targetGroupUnhealthy{}
	allFailing := targetGroup(ingestGroup, "unhealthy=2",
		"10.4.42.17:9000 unhealthy Target.FailedHealthChecks; 10.4.42.26:9000 unhealthy Target.FailedHealthChecks")
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "nothing healthy behind an internet-facing load balancer", View: elbView(balancer(publicBalancer, "internet-facing", ingestGroup), allFailing),
			Want: []rulestest.Want{{Owner: ingestGroup, Severity: issues.SeverityCritical, Region: testRegion, TitleHas: "no healthy targets"}}},
		{Name: "nothing healthy behind an internal load balancer", View: elbView(balancer(internalBalancer, "internal", ingestGroup), allFailing),
			Want: []rulestest.Want{{Owner: ingestGroup, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "one of three failing on response code", View: elbView(balancer(internalBalancer, "internal", webGroup),
			targetGroup(webGroup, "healthy=2,unhealthy=1", "10.2.42.35:8080 unhealthy Target.ResponseCodeMismatch; 10.2.42.17:8080 healthy; 10.2.42.26:8080 healthy")),
			Want: []rulestest.Want{{Owner: webGroup, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "new targets still starting beside one failing", View: elbView(balancer(publicBalancer, "internet-facing", webGroup),
			targetGroup(webGroup, "initial=2,unhealthy=1", "")),
			Want: []rulestest.Want{{Owner: webGroup, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "unhealthy targets but no load balancer", View: elbView(allFailing),
			Want: []rulestest.Want{{Owner: ingestGroup, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "empty group no load balancer uses", View: elbView(targetGroup(oldGroup, "", ""))},
		{Name: "empty group behind a listener", View: elbView(balancer(publicBalancer, "internet-facing", oldGroup), targetGroup(oldGroup, "", ""))},
		{Name: "deploy registering and draining targets", View: elbView(balancer(publicBalancer, "internet-facing", webGroup),
			targetGroup(webGroup, "draining=2,initial=2", "10.2.42.1:80 draining; 10.2.42.2:80 draining; 10.2.42.3:80 initial Elb.RegistrationInProgress; 10.2.42.4:80 initial Elb.RegistrationInProgress"))},
		{Name: "every target healthy", View: elbView(balancer(publicBalancer, "internet-facing", webGroup), targetGroup(webGroup, "healthy=2", ""))},
		{Name: "target health not read", View: denied(elbView(targetGroup(ingestGroup, "", "")), "elbv2", "DescribeTargetHealth"), Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: elbView(balancer(internalBalancer, "internal", webGroup), targetGroup(webGroup, "healthy=2,unhealthy=1", "10.2.42.35:8080 unhealthy Target.Timeout")),
		Volatile: func(cycle int, data *issues.ViewData) {
			// Pods churn: new addresses and counts, still some healthy.
			healthy, unhealthy := 1+cycle%3, 1+cycle%2
			data.Resources[1].Attributes[model.AttrTargetStates] = "healthy=" + strconv.Itoa(healthy) + ",unhealthy=" + strconv.Itoa(unhealthy)
			data.Resources[1].Attributes[model.AttrTargets] = "10.2.42." + strconv.Itoa(cycle%250) + ":8080 unhealthy Target.Timeout"
		},
		Material: func(data *issues.ViewData) {
			data.Resources[1].Attributes[model.AttrTargetStates] = "unhealthy=3"
		},
	})
}

// The issue page draws a strip of every listed target from the evidence:
// one link per target, its state in the source, AWS's reason code.
func TestTargetGroupEvidenceCarriesTheTargetStrip(t *testing.T) {
	view := issues.NewView(elbView(balancer(internalBalancer, "internal", webGroup),
		targetGroup(webGroup, "healthy=1,unhealthy=1", "10.2.42.35:8080 unhealthy Target.ResponseCodeMismatch; 10.2.42.17:8080 healthy")))
	findings := targetGroupUnhealthy{}.Evaluate(view)
	if len(findings) != 1 {
		t.Fatalf("findings = %+v", findings)
	}
	var strip []issues.Evidence
	for _, link := range findings[0].Evidence {
		if len(link.Source) > len(TargetStripSource) && link.Source[:len(TargetStripSource)] == TargetStripSource {
			strip = append(strip, link)
		}
	}
	want := []issues.Evidence{
		{Text: "10.2.42.35:8080", Status: issues.EvidenceProven, Source: "target_health:unhealthy", Reason: "Target.ResponseCodeMismatch"},
		{Text: "10.2.42.17:8080", Status: issues.EvidenceProven, Source: "target_health:healthy"},
	}
	if !slices.Equal(strip, want) {
		t.Fatalf("target strip = %+v; want %+v", strip, want)
	}
}

// ---- ECS services ----

var checkoutService = arnOf("ecs", "service/versus-cluster/checkout")

func ecsService(desired, running int, rollout string) model.Resource {
	return resource("ecs", "service", checkoutService, "checkout", "active", map[string]string{
		model.AttrDesired: strconv.Itoa(desired), model.AttrRunning: strconv.Itoa(running), model.AttrRollout: rollout, model.AttrTaskDef: "checkout:42",
	}, model.Relation{Type: model.RelationMemberOf, Target: arnOf("ecs", "cluster/versus-cluster")})
}

// rolloutSince is the rollout's health signal, as the collector stores it:
// its time is the deployment's updatedAt, which moves with every task.
func rolloutSince(ago time.Duration) model.Health {
	return model.Health{Resource: checkoutService, Account: rulestest.Account, Region: testRegion, Source: model.SourceRollout,
		Status: model.HealthWarning, Summary: "Rollout of checkout:42 in progress (3 of 4 tasks running)", Since: rulestest.Now.Add(-ago), Ref: "ecs-svc/1"}
}

// started sets when the service's primary deployment was created.
func started(service model.Resource, ago time.Duration) model.Resource {
	service.Attributes[model.AttrRolloutStarted] = rulestest.Now.Add(-ago).Format(time.RFC3339)
	return service
}

func TestECSServiceBelowDesired(t *testing.T) {
	rule := ecsServiceBelowDesired{}
	ecsView := func(service model.Resource, health ...model.Health) issues.ViewData {
		return viewOf([]string{"ecs"}, []model.Resource{service}, health...)
	}
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "nothing running", View: ecsView(ecsService(3, 0, "completed")),
			Want: []rulestest.Want{{Owner: checkoutService, Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "below desired", View: ecsView(ecsService(4, 2, "completed")),
			Want: []rulestest.Want{{Owner: checkoutService, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "rollout failed", View: ecsView(started(ecsService(4, 3, "failed"), 20*time.Minute), rolloutSince(time.Minute)),
			Want: []rulestest.Want{{Owner: checkoutService, Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "failed"}}},
		{Name: "rollout stuck for two hours", View: ecsView(started(ecsService(4, 3, "in_progress"), 2*time.Hour), rolloutSince(2*time.Hour)),
			Want: []rulestest.Want{{Owner: checkoutService, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "failed rollout left nothing running", View: ecsView(started(ecsService(4, 0, "failed"), 20*time.Minute), rolloutSince(time.Minute)),
			Want: []rulestest.Want{{Owner: checkoutService, Severity: issues.SeverityCritical, Region: testRegion}}},
		// The bad-deploy shape: a rollout four minutes in, 3 of 4 running.
		{Name: "rollout in progress inside its time", View: ecsView(started(ecsService(4, 3, "in_progress"), 4*time.Minute), rolloutSince(4*time.Minute))},
		// A rollout crash-looping for two hours: a task starts and dies every
		// minute, so the deployment's updatedAt is a minute old, but it was
		// created two hours ago.
		{Name: "crash-looping rollout at zero for two hours", View: ecsView(started(ecsService(3, 0, "in_progress"), 2*time.Hour), rolloutSince(time.Minute)),
			Want: []rulestest.Want{{Owner: checkoutService, Severity: issues.SeverityCritical, Region: testRegion, TitleHas: "has not finished"}}},
		{Name: "crash-looping rollout at zero for twenty minutes", View: ecsView(started(ecsService(3, 0, "in_progress"), 20*time.Minute), rolloutSince(time.Minute))},
		{Name: "scaled to zero", View: ecsView(ecsService(0, 0, "completed"))},
		{Name: "running as desired", View: ecsView(ecsService(4, 4, "completed"))},
		{Name: "ecs not read", View: denied(viewOf([]string{"ecs"}, nil), "ecs", ""), Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: ecsView(ecsService(4, 2, "completed")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrRunning] = strconv.Itoa(1 + cycle%3)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrRollout] = "failed"
		},
	})
}

// ---- database events ----

var ordersDB = arnOf("rds", "db:orders-db")

func database(state string) model.Resource {
	return resource("rds", "db-instance", ordersDB, "orders-db", state,
		map[string]string{model.AttrID: "orders-db", model.AttrEngine: "postgres", model.AttrEngineVersion: "16.4"})
}

// eventFact is a judged event on orders-db, as the database-events unit
// stores it.
func eventFact(kind, class string, ago time.Duration) model.Health {
	fact := model.DatabaseEventFact{Kind: kind, Class: class, At: rulestest.Now.Add(-ago)}
	return fact.Health(rulestest.Account, testRegion, ordersDB, kind)
}

func ago(duration time.Duration) string { return rulestest.Now.Add(-duration).Format(time.RFC3339) }

func dbView(state string, facts ...model.Health) issues.ViewData {
	return viewOf([]string{"rds", "rds-events"}, []model.Resource{database(state)}, facts...)
}

func TestDatabaseEvent(t *testing.T) {
	rule := databaseEvent{}
	high := func(title string) []rulestest.Want {
		return []rulestest.Want{{Owner: ordersDB, Severity: issues.SeverityHigh, Region: testRegion, TitleHas: title}}
	}
	cases := []rulestest.Case{
		{Name: "unplanned failover two hours ago", View: dbView("available", eventFact("failover", "unplanned", 2*time.Hour)),
			Want: high("failed over with no planned cause")},
		{Name: "unplanned restart", View: dbView("available", eventFact("restart", "unplanned", 30*time.Minute)), Want: high("restarted with no planned cause")},
		{Name: "low storage", View: dbView("available", eventFact("low_storage", "unplanned", 3*time.Hour)), Want: high("is low on storage")},
		// CloudTrail denied, off, capped or unsettled for two hours: the
		// cause is not proven, so medium, never an unplanned high.
		{Name: "restart whose cause is not proven", View: dbView("available", eventFact("restart", "unproven", 3*time.Hour)),
			Want: []rulestest.Want{{Owner: ordersDB, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "restarted; cause not proven (CloudTrail not read)"}}},
		{Name: "unproven restart beside low storage", View: dbView("available", eventFact("restart", "unproven", 3*time.Hour), eventFact("low_storage", "unplanned", time.Hour)),
			Want: high("cause not proven")},
		{Name: "failover and restart together", View: dbView("available", eventFact("failover", "unplanned", 2*time.Hour), eventFact("restart", "unplanned", 2*time.Hour)),
			Want: high("failed over with no planned cause and restarted with no planned cause")},
		// The shared-services shape: a failover three days ago.
		{Name: "event older than a day", View: dbView("available", eventFact("failover", "unplanned", 26*time.Hour))},
		{Name: "no events", View: dbView("available")},
		{Name: "events not read", View: denied(viewOf([]string{"rds"}, []model.Resource{database("available")}), "rds-events", "DescribeEvents"),
			Region: testRegion, Assessment: issues.AssessNotAssessed},
	}
	for _, state := range []string{"failed", "storage-full", "restore-error", "inaccessible-encryption-credentials", "incompatible-parameters", "incompatible-network"} {
		cases = append(cases, rulestest.Case{Name: "failure status " + state, View: dbView(state), Want: high("is in status " + state)})
	}
	// Routine work never opens, holds or reopens an issue.
	for _, state := range routineDatabaseStates {
		cases = append(cases, rulestest.Case{Name: "routine status " + state, View: dbView(state)},
			rulestest.Case{Name: "routine status " + state + " after an old event", View: dbView(state, eventFact("failover", "unplanned", 30*time.Hour))})
	}
	rulestest.Run(t, rule, cases)
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: dbView("available", eventFact("restart", "unplanned", time.Hour)),
		Volatile: func(cycle int, data *issues.ViewData) {
			// Another restart, minutes later: the same answer.
			data.Health[0] = eventFact("restart", "unplanned", time.Duration(cycle%50)*time.Minute)
		},
		Material: func(data *issues.ViewData) {
			data.Health = append(data.Health, eventFact("low_storage", "unplanned", time.Minute))
		},
	})
}

// routineDatabaseStates are the statuses RDS shows during routine work.
var routineDatabaseStates = []string{"available", "backing-up", "modifying", "maintenance", "storage-optimization", "stopped", "stopping", "starting",
	"rebooting", "upgrading", "renaming", "configuring-enhanced-monitoring", "configuring-log-exports"}

// A database that failed stays one open issue while it stays failed, and
// resolves when it is available again; a run of routine statuses after an
// old failover never reopens it.
func TestDatabaseFailureHoldsAndRoutineNeverReopens(t *testing.T) {
	rule := databaseEvent{}
	var failed []issues.ViewData
	for range 5 {
		failed = append(failed, dbView("failed"))
	}
	failed = append(failed, dbView("available"), dbView("available"))
	if opens := rulestest.Opens(t, rule, failed); opens != 1 {
		t.Fatalf("a database failed for five reads opened %d issues; want 1", opens)
	}
	var routine []issues.ViewData
	routine = append(routine, dbView("available", eventFact("failover", "unplanned", time.Hour)))
	for cycle := range 60 {
		routine = append(routine, dbView(routineDatabaseStates[cycle%len(routineDatabaseStates)]))
	}
	if opens := rulestest.Opens(t, rule, routine); opens != 1 {
		t.Fatalf("a failover then 60 reads of routine statuses opened %d issues; want 1", opens)
	}
}

// ---- EKS insights ----

var workloadsCluster = arnOf("eks", "cluster/estate-workloads")

func insight(source, id, summary string) model.Health {
	return model.Health{Resource: workloadsCluster, Account: rulestest.Account, Region: testRegion, Source: source, Status: model.HealthWarning,
		Summary: summary, Since: rulestest.Now.Add(-9 * 24 * time.Hour), Ref: id, Children: []string{"/apis/flowcontrol.apiserver.k8s.io/v1beta3/flowschemas"}}
}

func TestClusterInsight(t *testing.T) {
	rule := clusterInsight{}
	insightView := func(health ...model.Health) issues.ViewData { return viewOf([]string{"eks-insights"}, nil, health...) }
	upgrade := insight(model.SourceUpgradeInsight, "0a0a0a0a-0000-4000-8000-0000000000b1",
		"Deprecated APIs removed in Kubernetes v1.32: Deprecated API usage detected within last 30 days and your cluster is on Kubernetes v1.31.")
	config := insight(model.SourceConfigInsight, "0a0a0a0a-0000-4000-8000-0000000000c9", "Cluster health issues: The cluster role is missing.")
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "upgrade readiness in error", View: insightView(upgrade),
			Want: []rulestest.Want{{Owner: workloadsCluster + "/insight/0a0a0a0a-0000-4000-8000-0000000000b1", Severity: issues.SeverityMedium, Region: testRegion,
				TitleHas: "Deprecated APIs removed in Kubernetes v1.32"}}},
		{Name: "misconfiguration in error", View: insightView(config),
			Want: []rulestest.Want{{Owner: workloadsCluster + "/insight/0a0a0a0a-0000-4000-8000-0000000000c9", Severity: issues.SeverityHigh, Region: testRegion}}},
		// The collector keeps only insights in error: passing and warning
		// ones leave nothing to find.
		{Name: "only passing and warning insights", View: insightView()},
		{Name: "another health source", View: insightView(model.Health{Resource: workloadsCluster, Region: testRegion, Source: model.SourceAlarm, Ref: "x"})},
		{Name: "insights not read", View: denied(insightView(), "eks-insights", "ListInsights"), Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: insightView(upgrade),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Health[0].Children = []string{"/apis/x/v1beta" + strconv.Itoa(cycle)}
		},
		Material: func(data *issues.ViewData) { data.Health[0].Source = model.SourceConfigInsight },
	})
}

// ---- end of support ----

func function(name, runtime string) model.Resource {
	return resource("lambda", "function", arnOf("lambda", "function:"+name), name, "active", map[string]string{model.AttrID: name, model.AttrRuntime: runtime})
}

// The workloads shapes: two functions on deprecated runtimes, a container
// image function with no runtime, and current runtimes.
func TestRuntimeEndOfSupport(t *testing.T) {
	rule := runtimeEndOfSupport{}
	lambdaView := func(resources ...model.Resource) issues.ViewData { return viewOf([]string{"lambda"}, resources) }
	soon := lambdaView(function("billing", "dotnet8"))
	soon.AsOf = day("2026-10-01")
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "deprecated runtimes", View: lambdaView(function("payments-webhook", "nodejs16.x"), function("orders-export", "python3.8")),
			Want: []rulestest.Want{{Owner: arnOf("lambda", "function:payments-webhook"), Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "nodejs16.x"},
				{Owner: arnOf("lambda", "function:orders-export"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "within 90 days", View: soon,
			Want: []rulestest.Want{{Owner: arnOf("lambda", "function:billing"), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "2026-11-10"}}},
		{Name: "current runtimes and an image", View: lambdaView(function("etl-trigger", "python3.12"), function("ci-cleanup", "provided.al2023"), function("image-resize", ""))},
		// A runtime newer than the table reads unknown, not supported and
		// not a finding.
		{Name: "a runtime the table does not know", View: lambdaView(function("next", "python3.16"))},
		{Name: "lambda not read", View: denied(lambdaView(), "lambda", ""), Region: testRegion,
			Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: lambdaView(function("payments-webhook", "nodejs16.x")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].State = []string{"active", "pending", "inactive"}[cycle%3]
		},
		Material: func(data *issues.ViewData) { data.Resources[0].Attributes[model.AttrRuntime] = "nodejs18.x" },
	})
}

func supportFact(region, engine, version string, standard time.Duration) model.Health {
	fact := model.SupportFact{Engine: engine, Version: version, StandardEnds: rulestest.Now.Add(standard).Truncate(24 * time.Hour)}
	fact.ExtendedEnds = fact.StandardEnds.Add(3 * 365 * 24 * time.Hour)
	return fact.Health(rulestest.Account, region)
}

func TestEngineEndOfSupport(t *testing.T) {
	rule := engineEndOfSupport{}
	days := func(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }
	facts := []model.Health{
		supportFact(testRegion, "postgres", "12", -days(200)), supportFact(testRegion, "postgres", "16", days(1100)),
		supportFact(testRegion, "aurora-mysql", "5.7", -days(400)), supportFact(testRegion, "aurora-mysql", "8.0", days(600)),
		supportFact(testRegion, "kubernetes", "1.29", days(40)), supportFact(testRegion, "kubernetes", "1.31", days(320)),
		supportFact(otherRegion, "postgres", "16", -days(10)),
	}
	engineView := func(resources ...model.Resource) issues.ViewData {
		return viewOf([]string{"rds", "eks", "support-dates"}, resources, facts...)
	}
	db := func(name, engine, version string, relations ...model.Relation) model.Resource {
		return resource("rds", "db-instance", arnOf("rds", "db:"+name), name, "available",
			map[string]string{model.AttrEngine: engine, model.AttrEngineVersion: version}, relations...)
	}
	auroraCluster := resource("rds", "db-cluster", arnOf("rds", "cluster:legacy"), "legacy", "available",
		map[string]string{model.AttrEngine: "aurora-mysql", model.AttrEngineVersion: "5.7.mysql_aurora.2.11.2"})
	member := db("legacy-1", "aurora-mysql", "5.7.mysql_aurora.2.11.2", model.Relation{Type: model.RelationMemberOf, Target: auroraCluster.ARN})
	cluster := func(version string) model.Resource {
		return resource("eks", "cluster", workloadsCluster, "estate-workloads", "active", map[string]string{model.AttrEngine: "kubernetes " + version})
	}
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "postgres past standard support", View: engineView(db("orders-db", "postgres", "12.19")),
			Want: []rulestest.Want{{Owner: arnOf("rds", "db:orders-db"), Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "past end of support"}}},
		{Name: "aurora judged on its cluster, not its instance", View: engineView(auroraCluster, member),
			Want: []rulestest.Want{{Owner: auroraCluster.ARN, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "kubernetes within 90 days", View: engineView(cluster("1.29")),
			Want: []rulestest.Want{{Owner: workloadsCluster, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "supported versions", View: engineView(db("orders-db", "postgres", "16.4"), cluster("1.31"))},
		// A version AWS publishes no dates for, here or in this Region,
		// reads unknown.
		{Name: "a version with no published dates", View: engineView(db("next-db", "postgres", "17.2"), db("maria", "mariadb", "10.11.6"), cluster("1.35"))},
		{Name: "dates read in another Region only", View: viewOf([]string{"rds", "eks", "support-dates"},
			[]model.Resource{db("orders-db", "postgres", "16.4")}, supportFact(otherRegion, "postgres", "16", -days(10)))},
		{Name: "support dates not read", View: denied(viewOf([]string{"rds", "eks"}, []model.Resource{db("orders-db", "postgres", "12.19")}), "support-dates", "DescribeDBMajorEngineVersions"),
			Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: engineView(db("orders-db", "postgres", "12.19")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrEngineVersion] = "12." + strconv.Itoa(10+cycle%9)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrEngineVersion] = "16.4"
			data.Health = append(data.Health, supportFact(testRegion, "postgres", "16", -24*time.Hour))
			data.Health = slices.DeleteFunc(data.Health, func(item model.Health) bool {
				fact, _ := model.SupportFactOf(item)
				return fact.Engine == "postgres" && fact.Version == "16" && fact.StandardEnds.After(rulestest.Now)
			})
		},
	})
	requireAdd(t, rule, denied(engineView(), "support-dates", "DescribeDBMajorEngineVersions"), "rds:DescribeDBMajorEngineVersions")
}

// ---- certificates ----

func certificate(id, kind, renewal, users string, left time.Duration) model.Resource {
	attributes := map[string]string{model.AttrID: id, model.AttrCertificateType: kind, model.AttrNotAfter: rulestest.Now.Add(left).Format(time.RFC3339)}
	if renewal != "" {
		attributes[model.AttrRenewal] = renewal
	}
	if users != "" {
		attributes[model.AttrInUseBy] = users
	}
	state := "issued"
	if left <= 0 {
		state = "expired"
	}
	return resource("acm", "certificate", arnOf("acm", "certificate/"+id), id+".shop.example.com", state, attributes)
}

// The estate's shapes: expired certificates attached to nothing, and an
// attached managed certificate months from expiry that renews on its own.
func TestCertificateExpiring(t *testing.T) {
	rule := certificateExpiring{}
	day := 24 * time.Hour
	acmView := func(resources ...model.Resource) issues.ViewData { return viewOf([]string{"acm"}, resources) }
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "expired and attached", View: acmView(certificate("a", "AMAZON_ISSUED", "", publicBalancer, -2*day)),
			Want: []rulestest.Want{{Owner: arnOf("acm", "certificate/a"), Severity: issues.SeverityCritical, Region: testRegion, TitleHas: "expired"}}},
		{Name: "managed with ten days left", View: acmView(certificate("b", "AMAZON_ISSUED", "PENDING_AUTO_RENEWAL", publicBalancer, 10*day)),
			Want: []rulestest.Want{{Owner: arnOf("acm", "certificate/b"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "imported with twenty days left", View: acmView(certificate("c", "IMPORTED", "", publicBalancer, 20*day)),
			Want: []rulestest.Want{{Owner: arnOf("acm", "certificate/c"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "managed renewal waiting for validation", View: acmView(certificate("d", "AMAZON_ISSUED", "PENDING_VALIDATION", publicBalancer, 45*day)),
			Want: []rulestest.Want{{Owner: arnOf("acm", "certificate/d"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "attached, users not listed", View: acmView(certificate("e", "IMPORTED", "", "", 5*day)),
			Want: []rulestest.Want{{Owner: arnOf("acm", "certificate/e"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "expired and attached to nothing", View: acmView(certificate("f", "AMAZON_ISSUED", "", "none", -60*day), certificate("g", "IMPORTED", "", "none", -12*day))},
		{Name: "managed renewing normally 45 days out", View: acmView(certificate("h", "AMAZON_ISSUED", "PENDING_AUTO_RENEWAL", publicBalancer, 45*day))},
		{Name: "managed months from expiry", View: acmView(certificate("i", "AMAZON_ISSUED", "", "", 150*day))},
		{Name: "imported 40 days out", View: acmView(certificate("j", "IMPORTED", "", publicBalancer, 40*day))},
		{Name: "certificates not read", View: denied(acmView(), "acm", ""), Region: testRegion,
			Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: acmView(certificate("c", "IMPORTED", "", publicBalancer, 20*day)),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrNotAfter] = rulestest.Now.Add(time.Duration(16+cycle%13) * day).Format(time.RFC3339)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrNotAfter] = rulestest.Now.Add(-day).Format(time.RFC3339)
		},
	})
	requireAdd(t, rule, denied(acmView(), "acm", "ListCertificates"), "acm:ListCertificates", "acm:DescribeCertificate")
}

// ---- quotas ----

func vpcs(region string, count int) []model.Resource {
	var out []model.Resource
	for index := range count {
		vpc := resource("vpc", "vpc", model.ARN("aws", "ec2", region, rulestest.Account, "vpc/vpc-0"+strconv.Itoa(index)), "vpc", "available", nil)
		vpc.Region = region
		out = append(out, vpc)
	}
	return out
}

// sharedIn marks VPCs as owned by another account, as DescribeVpcs lists
// VPCs shared in through RAM.
func sharedIn(resources []model.Resource) []model.Resource {
	for index := range resources {
		resources[index].ARN += "-shared"
		resources[index].Attributes = map[string]string{model.AttrOwnerAccount: "123400000001"}
	}
	return resources
}

func quota(region, code, name string, value int) model.Health {
	return model.QuotaFact{Service: "vpc", Code: code, Name: name, Value: value}.Health(rulestest.Account, region)
}

func TestQuotaNearLimit(t *testing.T) {
	rule := quotaNearLimit{}
	vpcQuota := quota(testRegion, "L-F678F1CE", "VPCs per Region", 5)
	owner := model.ARN("aws", "servicequotas", testRegion, rulestest.Account, "vpc/L-F678F1CE")
	quotaView := func(resources []model.Resource, health ...model.Health) issues.ViewData {
		return viewOf([]string{"service-quotas", "vpc"}, resources, health...)
	}
	rulestest.Run(t, rule, []rulestest.Case{
		// The survey's account A: one Region at 80 % of its VPCs.
		{Name: "four of five VPCs", View: quotaView(vpcs(testRegion, 4), vpcQuota),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "80%"}}},
		{Name: "five of five VPCs", View: quotaView(vpcs(testRegion, 5), vpcQuota),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "three of five VPCs", View: quotaView(vpcs(testRegion, 3), vpcQuota)},
		// A participant account: its default VPC and four VPCs another
		// account shares in. Only its own counts.
		{Name: "default VPC and four shared-in VPCs", View: quotaView(append(vpcs(testRegion, 1), sharedIn(vpcs(testRegion, 4))...), vpcQuota)},
		// VPCs in another Region use that Region's quota.
		{Name: "VPCs counted per Region", View: quotaView(append(vpcs(testRegion, 2), vpcs(otherRegion, 4)...), vpcQuota)},
		{Name: "a quota with no count", View: quotaView(vpcs(testRegion, 5), model.QuotaFact{Service: "lambda", Code: "L-B99A9384", Name: "Concurrent executions", Value: 10}.Health(rulestest.Account, testRegion))},
		{Name: "the inventory not read", View: denied(quotaView(nil, vpcQuota), "vpc", ""), Region: testRegion, Assessment: issues.AssessNotAssessed},
		{Name: "quotas not read", View: denied(quotaView(vpcs(testRegion, 5)), "service-quotas", ""), Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: quotaView(vpcs(testRegion, 16), quota(testRegion, "L-F678F1CE", "VPCs per Region", 20)),
		// The count moves inside its band: 80 to 89 %.
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources = append(data.Resources[:0], vpcs(testRegion, 16+cycle%2)...)
		},
		Material: func(data *issues.ViewData) { data.Resources = vpcs(testRegion, 19) },
	})
	requireAdd(t, rule, denied(quotaView(nil), "service-quotas", ""), "servicequotas:GetServiceQuota")
}

// ---- stacks ----

func stack(name, state string) model.Resource {
	return resource("cloudformation", "stack", arnOf("cloudformation", "stack/"+name+"/00000000-0000-4000-8000-000000000001"), name, state,
		map[string]string{model.AttrID: name})
}

func TestStackFailed(t *testing.T) {
	rule := stackFailed{}
	stackView := func(resources ...model.Resource) issues.ViewData {
		return viewOf([]string{"cloudformation"}, resources)
	}
	rulestest.Run(t, rule, []rulestest.Case{
		{Name: "update rollback failed", View: stackView(stack("payments", "update_rollback_failed")),
			Want: []rulestest.Want{{Owner: stack("payments", "").ARN, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "delete failed", View: stackView(stack("old", "delete_failed")),
			Want: []rulestest.Want{{Owner: stack("old", "").ARN, Severity: issues.SeverityMedium, Region: testRegion}}},
		// A creation that failed months ago and was never retried.
		{Name: "stable rollback complete", View: stackView(stack("trial", "rollback_complete")),
			Want: []rulestest.Want{{Owner: stack("trial", "").ARN, Severity: issues.SeverityLow, Region: testRegion, TitleHas: "not retried"}}},
		{Name: "in progress and settled stacks", View: stackView(stack("a", "update_in_progress"), stack("b", "update_rollback_complete"),
			stack("c", "create_complete"), stack("d", "rollback_in_progress"))},
		{Name: "stacks not read", View: denied(stackView(), "cloudformation", ""), Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, rule, rulestest.Stability{
		View: stackView(stack("trial", "rollback_complete")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Tags = map[string]string{"cycle": strconv.Itoa(cycle)}
		},
		Material: func(data *issues.ViewData) { data.Resources[0].State = "delete_failed" },
	})
}

// Every reliability rule is in the shipped set, and the quota rule reads
// each quota's usage from the unit that holds its resources.
func TestReliabilityRulesShip(t *testing.T) {
	var ids []string
	for _, rule := range All() {
		ids = append(ids, rule.ID())
	}
	for _, rule := range reliabilityRules() {
		if !slices.Contains(ids, rule.ID()) {
			t.Errorf("rule %s is not shipped", rule.ID())
		}
	}
	for _, quota := range collect.QuotaCounts() {
		if !slices.Contains(quotaNearLimit{}.Inputs(), issues.Input{Service: quota.Unit}) {
			t.Errorf("quota %s counts %s, which the rule does not read", quota.Code, quota.Unit)
		}
	}
}

// A runtime or engine version with no published date reads unknown, never
// supported: the table and AWS's dates are the only source of "supported".
func TestUnknownVersionsReadUnknown(t *testing.T) {
	asOf := day("2026-11-29")
	for runtime, want := range map[string]Support{
		"python3.16": SupportUnknown, "nodejs28.x": SupportUnknown, "": SupportUnknown, "custom": SupportUnknown,
		"python3.13": SupportSupported, "python3.11": SupportSupported, "nodejs22.x": SupportSupported, "java17": SupportSupported,
		// Deprecated on dates AWS published and that have passed.
		"python3.10": SupportPast, "dotnet8": SupportPast, "provided.al2": SupportPast, "dotnet7": SupportPast,
		"dotnetcore2.1": SupportPast, "ruby2.5": SupportPast, "nodejs8.10": SupportPast,
	} {
		if got, _ := RuntimeSupport(runtime, asOf); got != want {
			t.Errorf("runtime %q reads %s; want %s", runtime, got, want)
		}
	}
	if got, _ := RuntimeSupport("nodejs22.x", day("2027-03-01")); got != SupportSoon {
		t.Errorf("nodejs22.x three months before its date reads %s; want soon", got)
	}
	if got, ends := RuntimeSupport("python3.10", asOf); got != SupportPast || !ends.Equal(day("2026-10-31")) {
		t.Errorf("python3.10 reads %s, deprecated %s; want past, 2026-10-31", got, ends)
	}
	facts := []model.SupportFact{{Engine: "postgres", Version: "16", StandardEnds: day("2028-11-09")}, {Engine: "postgres", Version: "15"}}
	for version, want := range map[string]Support{"16.4": SupportSupported, "17.2": SupportUnknown, "15.8": SupportUnknown} {
		if got, _ := EngineSupport(facts, version, asOf); got != want {
			t.Errorf("postgres %s reads %s; want %s", version, got, want)
		}
	}
}

// evaluatedAt is when rulestest.Opens evaluates its index-th view: after
// the baseline, each issues.ConfirmAfter apart.
func evaluatedAt(index int) time.Time {
	return rulestest.Now.Add(time.Duration(index+2) * issues.ConfirmAfter)
}

// A rolling deploy behind an internet-facing load balancer, 100 cycles:
// targets register (initial), old ones drain, and a new target fails its
// first check for one read before it passes. None of it opens an issue. A
// real outage, every target failing for three evaluations, opens exactly
// one.
func TestTargetGroupRollingDeployDoesNotFlap(t *testing.T) {
	rule := targetGroupUnhealthy{}
	group := func(states, targets string) issues.ViewData {
		return elbView(balancer(publicBalancer, "internet-facing", webGroup), targetGroup(webGroup, states, targets))
	}
	phases := []issues.ViewData{
		group("healthy=3", "10.2.42.1:8080 healthy; 10.2.42.2:8080 healthy; 10.2.42.3:8080 healthy"),
		group("draining=2,healthy=1,initial=2", "10.2.42.1:8080 draining Target.DeregistrationInProgress; 10.2.42.4:8080 initial Elb.RegistrationInProgress"),
		group("draining=1,healthy=2,unhealthy=1", "10.2.42.5:8080 unhealthy Target.FailedHealthChecks; 10.2.42.4:8080 healthy"),
		group("healthy=3", "10.2.42.4:8080 healthy; 10.2.42.5:8080 healthy; 10.2.42.6:8080 healthy"),
	}
	var deploy []issues.ViewData
	for cycle := range 100 {
		deploy = append(deploy, phases[cycle%len(phases)])
	}
	if opens := rulestest.Opens(t, rule, deploy); opens != 0 {
		t.Fatalf("100 cycles of rolling deploys opened %d issues; want 0", opens)
	}
	outage := []issues.ViewData{phases[0]}
	for range 3 {
		outage = append(outage, group("unhealthy=3", "10.2.42.4:8080 unhealthy Target.Timeout; 10.2.42.5:8080 unhealthy Target.Timeout"))
	}
	outage = append(outage, phases[0], phases[0])
	if opens := rulestest.Opens(t, rule, outage); opens != 1 {
		t.Fatalf("a three-evaluation outage opened %d issues; want 1", opens)
	}
}

// An ECS service deploying every 20 minutes for 100 cycles: each rollout
// starts with fewer tasks running than desired and completes in ten
// minutes. None of it opens an issue. Nothing running for three
// evaluations opens exactly one.
func TestECSRolloutsDoNotFlap(t *testing.T) {
	rule := ecsServiceBelowDesired{}
	view := func(index, running int, rollout string, startedAgo time.Duration) issues.ViewData {
		service := ecsService(4, running, rollout)
		service.Attributes[model.AttrRolloutStarted] = evaluatedAt(index).Add(-startedAgo).Format(time.RFC3339)
		return viewOf([]string{"ecs"}, []model.Resource{service})
	}
	var deploy []issues.ViewData
	for cycle := range 100 {
		switch cycle % 4 {
		case 0:
			deploy = append(deploy, view(cycle, 4, "completed", 20*time.Minute))
		case 1:
			deploy = append(deploy, view(cycle, 2, "in_progress", time.Minute))
		case 2:
			deploy = append(deploy, view(cycle, 3, "in_progress", 6*time.Minute))
		default:
			deploy = append(deploy, view(cycle, 4, "completed", 11*time.Minute))
		}
	}
	if opens := rulestest.Opens(t, rule, deploy); opens != 0 {
		t.Fatalf("100 cycles of rollouts opened %d issues; want 0", opens)
	}
	outage := []issues.ViewData{view(0, 4, "completed", time.Hour)}
	for index := 1; index <= 3; index++ {
		outage = append(outage, view(index, 0, "completed", time.Hour))
	}
	outage = append(outage, view(4, 4, "completed", time.Hour))
	if opens := rulestest.Opens(t, rule, outage); opens != 1 {
		t.Fatalf("a three-evaluation outage opened %d issues; want 1", opens)
	}
}

// Evidence that lists a capped set says how many it leaves out: a target
// group of 80 failing targets lists 50 and says 30 more; an insight that
// found more resources than the collector keeps says how many more.
func TestCappedEvidenceListsSayHowManyMore(t *testing.T) {
	var listed []string
	for index := range model.MaxTargetsListed {
		listed = append(listed, "10.2.42."+strconv.Itoa(index)+":8080 unhealthy Target.Timeout")
	}
	view := issues.NewView(elbView(balancer(internalBalancer, "internal", webGroup), targetGroup(webGroup, "unhealthy=80", strings.Join(listed, "; "))))
	findings := targetGroupUnhealthy{}.Evaluate(view)
	if len(findings) != 1 {
		t.Fatalf("findings = %+v", findings)
	}
	more := ""
	for _, link := range findings[0].Evidence {
		if strings.HasPrefix(link.Text, "and ") {
			more = link.Text
		}
	}
	if more != "and 30 more targets" {
		t.Fatalf("target evidence ends %q; want \"and 30 more targets\"", more)
	}

	upgrade := insight(model.SourceUpgradeInsight, "0a0a0a0a-0000-4000-8000-0000000000b1", "Deprecated APIs removed in Kubernetes v1.32: in use.")
	upgrade.Children = []string{"/apis/a", "/apis/b", "/apis/c", "/apis/d", "/apis/e", "and 7 more"}
	findings = clusterInsight{}.Evaluate(issues.NewView(viewOf([]string{"eks-insights"}, nil, upgrade)))
	last := findings[0].Evidence[len(findings[0].Evidence)-1].Text
	if last != "and 7 more" {
		t.Fatalf("insight evidence ends %q; want \"and 7 more\"", last)
	}
}
