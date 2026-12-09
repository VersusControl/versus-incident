package fakeaws

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestEstateAllReadableGrantsHubCredentialReport(t *testing.T) {
	server := newEstate(t)
	if reply := estateQuery(t, server, EstateHub, EstateGlobalRegion, "iam", url.Values{"Action": {"GenerateCredentialReport"}}); reply.status != http.StatusForbidden {
		t.Fatalf("default GenerateCredentialReport in the hub = %d, want denied", reply.status)
	}
	t.Setenv(EnvEstateAllReadable, "1")
	for _, action := range []string{"GenerateCredentialReport", "GetCredentialReport"} {
		if reply := estateQuery(t, server, EstateHub, EstateGlobalRegion, "iam", url.Values{"Action": {action}}); reply.status != http.StatusOK {
			t.Fatalf("%s in the hub with %s = %d %s", action, EnvEstateAllReadable, reply.status, reply.body)
		}
	}
}

func TestEstatePeopleChangesAreOptIn(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	call := estateCall{account: EstateHub, region: EstateHomeRegion, now: now}
	if events := estatePeopleTrail(call); len(events) != 0 {
		t.Fatalf("default estate trail = %d events, want none", len(events))
	}
	t.Setenv(EnvEstatePeopleChanges, "1")
	total := 0
	for _, account := range []string{EstateHub, EstateWorkloads, EstateShared, EstateData} {
		for _, region := range []string{EstateHomeRegion, EstateGlobalRegion} {
			for _, event := range estatePeopleTrail(estateCall{account: account, region: region, now: now}) {
				total++
				if age := now.Sub(event.at); age <= 0 || age > 24*time.Hour {
					t.Fatalf("%s at %s is not within the last day", event.name, event.at)
				}
			}
		}
	}
	if total < 3 {
		t.Fatalf("people changes = %d, want at least 3", total)
	}
}

func TestEstateFewerCriticalIsOptIn(t *testing.T) {
	away := estateCall{account: EstateHub, region: EstateGlobalRegion}
	home := estateCall{account: EstateHub, region: EstateHomeRegion}
	if estateSSHIngress(away) == "" {
		t.Fatal("default hub SSH group opens nothing outside its home Region")
	}
	defaultReport := EstateCredentialReport(EstateShared, time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC))
	t.Setenv(EnvEstateFewerCritical, "1")
	if estateSSHIngress(away) != "" || estateSSHIngress(home) == "" {
		t.Fatal("with the switch the SSH group opens port 22 only in the home Region")
	}
	if report := EstateCredentialReport(EstateShared, time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)); report == defaultReport {
		t.Fatal("with the switch the shared root user still has its access key")
	}
}

func TestCostExtraIncreasesAreOptIn(t *testing.T) {
	base := CostScenarioData(ScenarioCostCredits)
	data := CostScenarioData(ScenarioCostCredits)
	addCostIncreases(data)
	if len(data.Series) != len(base.Series)+3 {
		t.Fatalf("series = %d, want %d", len(data.Series), len(base.Series)+3)
	}
	services := map[string]bool{}
	for _, line := range data.Series[len(base.Series):] {
		services[line.Service] = true
		before, _ := parseCostMicros(line.Steps[0].Cost)
		after, _ := parseCostMicros(line.Steps[len(line.Steps)-1].Cost)
		if len(line.Steps) != 2 || after <= before {
			t.Fatalf("%s %s does not step up: %+v", line.Service, line.UsageType, line.Steps)
		}
	}
	if len(services) != 3 {
		t.Fatalf("added services = %v, want three", services)
	}
}

func TestCostLinkedChangeIsOptIn(t *testing.T) {
	w := world{account: "111122223333", region: "us-east-1", now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	if events := costLinkedChange(w); len(events) != 0 {
		t.Fatalf("default world = %d linked changes, want none", len(events))
	}
	t.Setenv(EnvCostLinkedChange, ScenarioCostCredits)
	events := costLinkedChange(w)
	if len(events) != 1 || events[0].name != "ReplaceRoute" {
		t.Fatalf("linked change = %+v, want one ReplaceRoute", events)
	}
	// The data set's own NAT step is Oct 25; the change is the day before.
	if day := events[0].at.Format(time.DateOnly); day != "2026-10-24" {
		t.Fatalf("change on %s, want 2026-10-24", day)
	}
	w.region = "eu-west-1"
	if events := costLinkedChange(w); len(events) != 0 {
		t.Fatalf("eu-west-1 = %d linked changes, want none", len(events))
	}
}

func TestCostEndTodayKeepsStepsBeforeNow(t *testing.T) {
	now := time.Date(2027, 3, 18, 9, 0, 0, 0, time.UTC)
	t.Setenv(EnvCostEndToday, "1")
	t.Setenv(EnvCostStepDays, "8")
	data := CostScenarioData(ScenarioCostCredits)
	shiftCostDates(data, now)
	if data.Range.End != "2027-03-18" {
		t.Fatalf("range end = %s, want today", data.Range.End)
	}
	w := world{account: "111122223333", region: "us-east-1", now: now}
	t.Setenv(EnvCostLinkedChange, ScenarioCostCredits)
	events := costLinkedChange(w)
	if len(events) != 1 {
		t.Fatalf("linked change = %d", len(events))
	}
	// The NAT step lands 7 days before today; the change the day before.
	if day := events[0].at.Format(time.DateOnly); day != "2027-03-10" {
		t.Fatalf("change on %s, want 2027-03-10", day)
	}
}

func TestCostExtraIncreasesFollowEndToday(t *testing.T) {
	now := time.Date(2027, 3, 18, 9, 0, 0, 0, time.UTC)
	t.Setenv(EnvCostEndToday, "1")
	t.Setenv(EnvCostStepDays, "8")
	data := CostScenarioData(ScenarioCostCredits)
	base := len(data.Series)
	addCostIncreases(data)
	shiftCostDates(data, now)
	want := map[string]string{"USE1-BoxUsage:c6i.2xlarge": "2027-03-12", "USE1-DataTransfer-Out-Bytes": "2027-03-13", "USE1-InstanceUsage:db.r6g.2xlarge": "2027-03-14"}
	for _, line := range data.Series[base:] {
		if got := line.Steps[1].From; got != want[line.UsageType] {
			t.Fatalf("%s steps on %s, want %s", line.UsageType, got, want[line.UsageType])
		}
		if line.Steps[0].From != "2026-10-01" {
			t.Fatalf("%s baseline starts %s, want the data set's first day", line.UsageType, line.Steps[0].From)
		}
	}
	for _, line := range data.Series[:base] {
		if strings.Contains(line.UsageType, "NatGateway") && line.Steps[len(line.Steps)-1].From != "2027-03-11" {
			t.Fatalf("NAT steps on %s, want 7 days before today", line.Steps[len(line.Steps)-1].From)
		}
	}
}
