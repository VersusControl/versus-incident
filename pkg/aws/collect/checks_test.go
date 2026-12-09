package collect

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// unitHealth reads one unit's health items.
func unitHealth(t *testing.T, h harness, account, service string) []model.Health {
	t.Helper()
	result, err := h.store.Health(context.Background(), snapshot.Query{Account: account})
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Health
	for _, item := range result.Health {
		switch {
		case service == serviceQuotas && item.Source == model.SourceServiceQuota,
			service == serviceSupportDates && item.Source == model.SourceSupportDates,
			service == serviceInsights && (item.Source == model.SourceUpgradeInsight || item.Source == model.SourceConfigInsight):
			out = append(out, item)
		}
	}
	return out
}

// A target group keeps the state of each target, unhealthy first, with
// AWS's reason code, and counts every target by state.
func TestTargetAttributesListUnhealthyFirst(t *testing.T) {
	counts, listed := targetAttributes([]targetState{
		{id: "10.2.42.17:8080", state: "healthy"},
		{id: "10.2.42.35:8080", state: "unhealthy", reason: "Target.ResponseCodeMismatch"},
		{id: "10.2.42.9:8080", state: "initial", reason: "Elb.RegistrationInProgress"},
		{id: "10.2.42.26:8080", state: "unhealthy", reason: "Target.Timeout"},
	})
	if counts != "healthy=1,initial=1,unhealthy=2" {
		t.Fatalf("counts = %q", counts)
	}
	want := "10.2.42.26:8080 unhealthy Target.Timeout; 10.2.42.35:8080 unhealthy Target.ResponseCodeMismatch; " +
		"10.2.42.17:8080 healthy; 10.2.42.9:8080 initial Elb.RegistrationInProgress"
	if listed != want {
		t.Fatalf("targets = %q; want %q", listed, want)
	}
	var many []targetState
	for index := range model.MaxTargetsListed + 30 {
		many = append(many, targetState{id: "10.0.0." + string(rune('a'+index%26)), state: "healthy"})
	}
	counts, listed = targetAttributes(many)
	if counts != "healthy=80" || strings.Count(listed, "; ")+1 != model.MaxTargetsListed {
		t.Fatalf("80 targets stored counts %q and %d entries; want every target counted and %d listed", counts, strings.Count(listed, "; ")+1, model.MaxTargetsListed)
	}
}

// The estate's target groups store each target's state: the payments group
// two healthy and one failing on response code, the ingest group nothing
// healthy, the unused group nothing at all.
func TestTargetStatesFromTheEstate(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	mustSync(t, h, target(fakeaws.EstateWorkloads, fakeaws.EstateHomeRegion))
	mustSync(t, h, target(fakeaws.EstateData, fakeaws.EstateHomeRegion))
	states := map[string]string{}
	for _, account := range []string{fakeaws.EstateWorkloads, fakeaws.EstateData} {
		for _, resource := range resourcesByARN(t, h, account) {
			if resource.Type == "target-group" {
				states[resource.Name] = resource.Attributes[model.AttrTargetStates] + " | " + resource.Attributes[model.AttrTargets]
			}
		}
	}
	want := map[string]string{
		"k8s-payments-paymentsapi-0b0b0b0b0b": "healthy=2,unhealthy=1 | 10.2.42.35:8080 unhealthy Target.ResponseCodeMismatch; 10.2.42.17:8080 healthy; 10.2.42.26:8080 healthy",
		"k8s-ingest-ingestnl-0c0c0c0c0c":      "unhealthy=2 | 10.4.42.17:9000 unhealthy Target.FailedHealthChecks; 10.4.42.26:9000 unhealthy Target.FailedHealthChecks",
		"k8s-old-oldsvc-0d0d0d0d0d":           " | ",
	}
	for name, value := range want {
		if states[name] != value {
			t.Errorf("target group %s = %q; want %q", name, states[name], value)
		}
	}
}

// Certificates of every key type are listed; only the attached one near
// expiry is described, for what uses it.
func TestCertificatesListEveryKeyTypeAndDescribeOnlyNearExpiry(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	mustSync(t, h, target(productionAccount))
	byARN := resourcesByARN(t, h, productionAccount)
	imported := byARN[arnOf("acm", "certificate/"+fakeaws.WorldImportedCertificateID)]
	if imported.Attributes[model.AttrCertificateType] != "IMPORTED" || imported.Attributes[model.AttrInUseBy] == "" ||
		imported.Attributes[model.AttrInUseBy] == "none" || imported.Attributes[model.AttrNotAfter] == "" {
		t.Fatalf("the ECDSA certificate near expiry = %+v; want it listed and described", imported)
	}
	managed := byARN[arnOf("acm", "certificate/"+fakeaws.WorldCertificateID)]
	if managed.ARN == "" || managed.Attributes[model.AttrInUseBy] != "" {
		t.Fatalf("the certificate 200 days out = %+v; want it listed and not described", managed)
	}
	if calls := h.fake.OperationCount("acm:DescribeCertificate"); calls != 1 {
		t.Fatalf("described %d certificates; want only the one near expiry", calls)
	}
}

// The estate's insights: the workloads cluster's one insight in error is
// kept, with the deprecated API it found; warnings and passing insights in
// shared services leave nothing.
func TestInsightsKeepOnlyErrors(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	mustSync(t, h, target(fakeaws.EstateWorkloads, fakeaws.EstateHomeRegion))
	mustSync(t, h, target(fakeaws.EstateShared, fakeaws.EstateHomeRegion))
	workloads := unitHealth(t, h, fakeaws.EstateWorkloads, serviceInsights)
	if len(workloads) != 1 || workloads[0].Source != model.SourceUpgradeInsight || workloads[0].Ref != "0a0a0a0a-0000-4000-8000-0000000000b1" ||
		!strings.HasPrefix(workloads[0].Summary, "Deprecated APIs removed in Kubernetes v1.32: ") ||
		len(workloads[0].Children) != 1 || workloads[0].Children[0] != "/apis/flowcontrol.apiserver.k8s.io/v1beta3/flowschemas" ||
		!strings.HasSuffix(workloads[0].Resource, ":cluster/estate-wkl") {
		t.Fatalf("workloads insights = %+v", workloads)
	}
	if shared := unitHealth(t, h, fakeaws.EstateShared, serviceInsights); len(shared) != 0 {
		t.Fatalf("shared-services insights = %+v; want none (warning only)", shared)
	}
}

// Quotas AWS does not have in the Region are left out; the ones it has
// keep their applied value. Support dates are kept for every major
// version AWS publishes them for.
func TestQuotaAndSupportFacts(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	mustSync(t, h, target(fakeaws.EstateHub, fakeaws.EstateHomeRegion))
	quotas := unitHealth(t, h, fakeaws.EstateHub, serviceQuotas)
	if len(quotas) != 1 {
		t.Fatalf("hub quotas = %+v; want the one the estate answers", quotas)
	}
	// The hub's VPC quota was raised from the default 5 to 7.
	if fact, ok := model.QuotaFactOf(quotas[0]); !ok || fact.Code != "L-F678F1CE" || fact.Value != 7 || fact.Name != "VPCs per Region" {
		t.Fatalf("hub VPC quota = %+v", fact)
	}
	support := map[string]model.SupportFact{}
	for _, item := range unitHealth(t, h, fakeaws.EstateHub, serviceSupportDates) {
		fact, ok := model.SupportFactOf(item)
		if !ok {
			t.Fatalf("unreadable support fact %+v", item)
		}
		support[fact.Engine+" "+fact.Version] = fact
	}
	if fact := support["kubernetes 1.31"]; fact.StandardEnds.IsZero() || !fact.ExtendedEnds.After(fact.StandardEnds) {
		t.Fatalf("kubernetes 1.31 = %+v", fact)
	}
	if fact := support["postgres 12"]; fact.StandardEnds.IsZero() || fact.ExtendedEnds.IsZero() {
		t.Fatalf("postgres 12 = %+v", fact)
	}
}

// The check units run on their own cadences: certificates, insights and
// quotas hourly, support dates daily, whatever the inventory interval.
func TestCheckUnitCadences(t *testing.T) {
	for service, want := range map[string]time.Duration{serviceCertificates: time.Hour, serviceInsights: time.Hour, serviceQuotas: time.Hour,
		serviceSupportDates: 24 * time.Hour} {
		if got := CadenceOf(service, Intervals{Inventory: 15 * time.Minute}); got != want {
			t.Errorf("%s runs every %s; want %s", service, got, want)
		}
		unit := model.Unit{Account: productionAccount, Region: testRegion, Service: service}
		if got := cadenceOf(unit, nil, Intervals{}, 1, time.Time{}); got.Interval != want {
			t.Errorf("%s scheduled every %s; want %s", service, got.Interval, want)
		}
		if SourceOf(service) != SourceInventory {
			t.Errorf("%s counts against %s; want the inventory budget", service, SourceOf(service))
		}
	}
}

// The imported findings units and the trails run at the configured
// findings and trails intervals, hourly and daily when unset; the daily
// target slows the findings reads like the other hourly reads.
func TestFindingsAndTrailsFollowTheirIntervals(t *testing.T) {
	set := Intervals{Findings: 15 * time.Minute, Trails: 6 * time.Hour}
	for _, service := range []string{serviceGuardDuty, serviceInspector, serviceAccessAnalyzer, serviceSecurityHub} {
		unit := model.Unit{Account: productionAccount, Region: testRegion, Service: service}
		if got := cadenceOf(unit, nil, set, 1, time.Time{}); got.Interval != 15*time.Minute {
			t.Errorf("%s scheduled every %s at a 15m findings interval", service, got.Interval)
		}
		if got := cadenceOf(unit, nil, Intervals{}, 1, time.Time{}); got.Interval != time.Hour {
			t.Errorf("%s scheduled every %s by default; want hourly", service, got.Interval)
		}
		if got := cadenceOf(unit, nil, set, 2, time.Time{}); got.Interval != 30*time.Minute || !got.Stretched {
			t.Errorf("%s over the daily target = %+v; want 30m, stretched", service, got)
		}
		if got := CadenceOf(service, set); got != 15*time.Minute {
			t.Errorf("%s cadence %s at a 15m findings interval", service, got)
		}
	}
	if got := CadenceOf(serviceTrails, set); got != 6*time.Hour {
		t.Errorf("trails cadence %s at a 6h trails interval", got)
	}
}

// A VPC the hub shares into workloads keeps its owner, so it never counts
// against the workloads account's quota; the hub's own VPCs have none.
func TestSharedInVPCKeepsItsOwner(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	mustSync(t, h, target(fakeaws.EstateWorkloads, fakeaws.EstateHomeRegion), KindInventory)
	mustSync(t, h, target(fakeaws.EstateHub, fakeaws.EstateHomeRegion), KindInventory)
	shared := model.ARN("aws", "ec2", fakeaws.EstateHomeRegion, fakeaws.EstateWorkloads, "vpc/"+fakeaws.EstateSharedVPC)
	if owner := resourcesByARN(t, h, fakeaws.EstateWorkloads)[shared].Attributes[model.AttrOwnerAccount]; owner != fakeaws.EstateHub {
		t.Fatalf("shared-in VPC owner = %q; want the hub", owner)
	}
	for _, resource := range resourcesByARN(t, h, fakeaws.EstateHub) {
		if resource.Type == "vpc" && resource.Attributes[model.AttrOwnerAccount] != "" {
			t.Fatalf("the hub's own VPC %s names an owner %q", resource.ARN, resource.Attributes[model.AttrOwnerAccount])
		}
	}
}

// An ECS service keeps when its primary deployment was created, which a
// stuck rollout is timed from, not its updatedAt, which moves every time a
// task fails and is replaced.
func TestECSRolloutStartIsTheDeploymentsCreation(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioEstateHubSpoke, clock)
	mustSync(t, h, target(fakeaws.EstateData, fakeaws.EstateHomeRegion), KindHealth)
	arn := model.ARN("aws", "ecs", fakeaws.EstateHomeRegion, fakeaws.EstateData, "service/"+fakeaws.WorldCluster+"/"+fakeaws.EstateBatchService)
	service := resourcesByARN(t, h, fakeaws.EstateData)[arn]
	want := clock.Now().Truncate(time.Hour).Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	if got := service.Attributes[model.AttrRolloutStarted]; got != want {
		t.Fatalf("rollout started = %q; want %q, the deployment's createdAt", got, want)
	}
}

// An insight that names more Kubernetes resources than the collector keeps
// keeps the first, sorted, and says how many more.
func TestInsightResourcesSayHowManyMore(t *testing.T) {
	var details []ekstypes.InsightResourceDetail
	for _, uri := range []string{"/apis/g", "/apis/a", "/apis/f", "/apis/b", "/apis/e", "/apis/c", "/apis/d"} {
		details = append(details, ekstypes.InsightResourceDetail{KubernetesResourceUri: aws.String(uri)})
	}
	got := insightResources(details)
	want := []string{"/apis/a", "/apis/b", "/apis/c", "/apis/d", "/apis/e", "and 2 more"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("insight resources = %v; want %v", got, want)
	}
}
