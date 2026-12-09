package rules

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// exposureFindings runs every exposure rule over each estate account's
// view, as the evaluator reads it, and lists "account rule severity title".
func exposureFindings(t *testing.T, store *snapshot.Store) []string {
	t.Helper()
	source := issues.NewSnapshotSource(store)
	var out []string
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range exposureRules() {
			for _, finding := range rule.Evaluate(view) {
				out = append(out, account+" "+rule.ID()+" "+string(finding.Severity)+" "+finding.Title)
			}
		}
	}
	sort.Strings(out)
	return out
}

// The estate, read through the collectors as AWS answers, raises exactly
// the exposure its shapes hold: each account's cluster API open to the
// world (as in every real account); the hub's bastion reachable on SSH
// through its public address, the subnet's internet route, the default
// network ACL and its SSH group (critical: Inspector finds a
// known-exploited vulnerability on the bastion); the data account's scratch bucket that
// grants everyone read through its ACL while the account's Block Public
// Access is unset; the data account's EBS snapshot shared with everyone;
// the shared-services image published to everyone; the workloads API whose
// GET /orders takes calls with no authentication. The real-shape negatives
// raise nothing: the group open to the world on 5432 that nothing public
// uses, the web servers' public interfaces whose group opens only 443, the
// workloads' public EKS node whose group lets in only the cluster group,
// another account's public snapshot (read only for Owner=self), the
// hub's internet-facing load balancer that listens on 80 and 443, the
// buckets with their own blocks off but no public grant, the bucket a
// CloudFront distribution reads, the database snapshot shared with one
// named account, the repository the organization may pull from, the
// function URL that requires IAM and the CORS preflight methods.
func TestEstateExposureFindings(t *testing.T) {
	store, _ := readEstate(t, false, 1)
	got := exposureFindings(t, store)
	want := []string{
		// The bastion behind it has a known-exploited vulnerability: the
		// path ranks with it.
		fakeaws.EstateHub + " internet-path-sensitive-port critical Internet path to port 22 through security group " + fakeaws.WorldAdminGroup,
		fakeaws.EstateData + " public-bucket high Bucket " + fakeaws.EstatePublicBucket + " is public",
		fakeaws.EstateData + " public-snapshot-image high EBS snapshot " + fakeaws.EstatePublicSnapshot + " is public",
		fakeaws.EstateShared + " public-snapshot-image medium Machine image " + fakeaws.EstatePublicImage + " is public",
		fakeaws.EstateWorkloads + " api-no-auth medium API versus-api takes calls with no authentication at the gateway",
	}
	for _, account := range fakeaws.EstateAccounts() {
		want = append(want, account+" eks-endpoint-public medium Cluster estate-"+strings.ToLower(estateShortName(account))+
			" API endpoint accepts connections from the whole internet")
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("estate exposure findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// estateShortName is the short account name the estate's cluster names
// carry.
func estateShortName(account string) string {
	switch account {
	case fakeaws.EstateHub:
		return "hub"
	case fakeaws.EstateWorkloads:
		return "wkl"
	case fakeaws.EstateShared:
		return "shr"
	}
	return "dat"
}

// The estate's function URL reads are denied for most functions, as in the
// real accounts: the function URL rule is not assessed there and names the
// permission to add, while the other exposure rules still read in full.
func TestEstateFunctionURLsDeniedReadNotAssessed(t *testing.T) {
	store, _ := readEstate(t, false, 1)
	view, err := issues.NewSnapshotSource(store).View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	assessed := issues.AssessWhere(functionURLOpen{}, view, fakeaws.EstateHomeRegion)
	if assessed.Assessment != issues.AssessNotAssessed || strings.Join(assessed.Add, ",") != "lambda:ListFunctionUrlConfigs" {
		t.Fatalf("function URL rule with denied reads: %s, add %v; want not assessed, add lambda:ListFunctionUrlConfigs", assessed.Assessment, assessed.Add)
	}
	for _, rule := range []issues.Rule{internetPath{}, clusterEndpointPublic{}, publicBucket{}, apiOpen{}, publicImage{}, publicDBSnapshot{}, publicRepository{}} {
		if assessed := issues.AssessWhere(rule, view, fakeaws.EstateHomeRegion); assessed.Assessment != issues.AssessComplete {
			t.Errorf("%s: %s, missing %v; want complete", rule.ID(), assessed.Assessment, assessed.Missing)
		}
	}
}
