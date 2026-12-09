package awsreplicas

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/awscapture"
)

// TestAWSCapturedInventoryExposure reads a real account's captured EC2
// network and EKS clusters with the real collector, every Region, into
// Postgres, and runs the internet-path and public-endpoint rules over what
// it stored. Every other read answers empty. AWS_CAPTURE_INTERNET_PATHS and
// AWS_CAPTURE_PUBLIC_ENDPOINTS, when set, are the issue counts the account's
// ground truth holds.
//
// It needs a capture in testdata/aws-capture/<AWS_CAPTURE_ACCOUNT>; it skips
// otherwise.
func TestAWSCapturedInventoryExposure(t *testing.T) {
	name := os.Getenv("AWS_CAPTURE_ACCOUNT")
	dir := filepath.Join("..", "..", "testdata", "aws-capture", name)
	if name == "" {
		t.Skip("needs AWS_CAPTURE_ACCOUNT")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("no capture at %s", dir)
	}
	dsn, out := busyDir(t, "capture-exposure-"+name)
	const account = "210987654321"
	capture, err := awscapture.Load(dir, account)
	if err != nil {
		t.Fatal(err)
	}
	now := capture.Start.Add(25 * time.Hour)
	clock := func() time.Time { return now }
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	scope := tenancy.DefaultOrgScope()
	store := snapshot.New(provider, scope, snapshot.WithClock(clock))
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	collector := collect.New(store, limiter, collect.WithClock(clock),
		collect.WithHTTPClient(&http.Client{Transport: awscapture.Transport{Replay: awscapture.Replay{Capture: capture, Days: 1, Lag: 5 * time.Minute, Now: clock}}}),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	target := collect.Target{AccountID: account, Regions: capture.Regions,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDCAPTURE", "capture-secret", "session-"+account)}
	report, err := collector.Sync(context.Background(), target, collect.KindInventory, collect.KindHealth)
	if err != nil {
		t.Fatal(err)
	}
	var problems []string
	outcomes := map[string]map[string]int{}
	for _, unit := range report.Units {
		switch unit.Unit.Service {
		case "vpc", "network-acls", "ec2", "eks":
		default:
			continue
		}
		key := unit.Unit.Service
		if outcomes[key] == nil {
			outcomes[key] = map[string]int{}
		}
		outcomes[key][string(unit.Outcome)+" "+unit.ErrorCode]++
		if unit.Outcome != collect.OutcomeCommitted {
			problems = append(problems, unit.Unit.Key()+": "+string(unit.Outcome)+" "+unit.ErrorCode)
		}
	}
	// What the store holds of the captured interfaces.
	interfaces := map[string]int{}
	for _, region := range capture.Regions {
		generation, _, ok, err := store.Current(context.Background(), model.Unit{Account: account, Region: region, Service: "vpc"})
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		for _, resource := range generation.Resources {
			if resource.Type != "network-interface" {
				continue
			}
			interfaces["stored"]++
			if resource.State == "in-use" {
				interfaces["in_use"]++
			}
			if resource.Attributes[model.AttrPublicIP] == "yes" {
				interfaces["public_ipv4"]++
			}
			if resource.Attributes[model.AttrIPv6] == "yes" {
				interfaces["ipv6"]++
			}
		}
	}
	view, err := issues.NewSnapshotSource(store).View(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string][]string{}
	for _, rule := range rulesByID(t, "internet-path-sensitive-port", "eks-endpoint-public") {
		found[rule.ID()] = []string{}
		for _, finding := range rule.Evaluate(view) {
			found[rule.ID()] = append(found[rule.ID()], finding.Title)
		}
		sort.Strings(found[rule.ID()])
	}
	for env, rule := range map[string]string{"AWS_CAPTURE_INTERNET_PATHS": "internet-path-sensitive-port", "AWS_CAPTURE_PUBLIC_ENDPOINTS": "eks-endpoint-public"} {
		if want, err := strconv.Atoi(os.Getenv(env)); err == nil && len(found[rule]) != want {
			problems = append(problems, rule+": "+strconv.Itoa(len(found[rule]))+" issues on the captured inventory; the ground truth holds "+strconv.Itoa(want))
		}
	}
	if interfaces["stored"] == 0 {
		problems = append(problems, "no captured interface was stored")
	}
	out.put("capture_exposure", map[string]any{"regions": len(capture.Regions), "outcomes": outcomes, "interfaces": interfaces,
		"findings": found, "calls": capture.Calls(), "problems": problems})
	for _, problem := range problems {
		t.Error(problem)
	}
}

// rulesByID are the shipped rules with these IDs.
func rulesByID(t *testing.T, ids ...string) []issues.Rule {
	t.Helper()
	var out []issues.Rule
	for _, id := range ids {
		var rule issues.Rule
		for _, candidate := range rules.All() {
			if candidate.ID() == id {
				rule = candidate
			}
		}
		if rule == nil {
			t.Fatalf("no rule %s", id)
		}
		out = append(out, rule)
	}
	return out
}
