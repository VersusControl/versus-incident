package rules

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// estateSource reads the estate's views as the mount does: the four estate
// accounts connected, the organization's management account known from the
// organization record, and labels a user set.
func estateSource(store *snapshot.Store, labels ...graph.Label) *issues.SnapshotSource {
	labeler := func(ctx context.Context) (func(string) issues.AccountLabel, error) {
		var accounts []graph.Account
		for _, account := range fakeaws.EstateAccounts() {
			accounts = append(accounts, graph.Account{ID: account, Connected: true})
		}
		organizations, err := store.Resources(ctx, snapshot.Query{Type: "organization"})
		if err != nil {
			return nil, err
		}
		labeler := graph.NewAccountLabeler(organizations.Resources, accounts, labels)
		return func(account string) issues.AccountLabel {
			label, name := labeler.Label(account)
			return issues.AccountLabel{Label: label, Name: name}
		}, nil
	}
	return issues.NewSnapshotSource(store, issues.WithLabeler(labeler))
}

// familyFindings runs rules over each estate account's view and lists
// "account rule severity title".
func familyFindings(t *testing.T, source *issues.SnapshotSource, rules []issues.Rule) []string {
	t.Helper()
	var out []string
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range rules {
			for _, finding := range rule.Evaluate(view) {
				out = append(out, account+" "+rule.ID()+" "+string(finding.Severity)+" "+finding.Title)
			}
		}
	}
	sort.Strings(out)
	return out
}

// The estate, read through the collectors as AWS answers, raises exactly
// the identity and leftover issues its shapes hold, with the security
// tooling account labelled by a user: the workloads account's two machine
// users whose keys are over a year old and used this week; the shared
// account's root key used three weeks ago; the data account's analyst who
// signs in without MFA; the shared CI runner role that trusts every
// repository of the GitHub organization; the two accounts nobody labelled
// that the data account's roles trust (the vendor's, trusted by a role that
// requires an ExternalId, used today; and an outside account, trusted by
// one role whose second statement lets in its runner role, used this week,
// and by an export role never used); and the twelve volumes the data cluster left behind over a month
// ago. The real-shape negatives raise nothing: the landing zone's roles
// trusting the management account (labelled from the organization) and
// the security tooling account; trusts between the connected accounts, on
// the organization, by AWS services, the SSO provider and the clusters'
// service accounts, and on deleted principals; the pinned GitHub roles; a
// deactivated key and a young key never used; a console password never
// used; the root users that last signed in 518 days ago; the volume the
// data cluster detached two days ago and the workloads cluster's volumes
// from this week.
func TestEstateIdentityAndLeftoverFindings(t *testing.T) {
	store, _ := readEstate(t, false, 1)
	source := estateSource(store, graph.Label{AccountID: fakeaws.EstateSecurityTooling, Label: graph.LabelKnown, Name: "security tooling"})
	got := familyFindings(t, source, append(identityRules(), leftoverRules()...))
	want := []string{
		fakeaws.EstateWorkloads + " access-key-old-in-use high Access key of user svc-legacy-sync is over 2 years old and still in use",
		fakeaws.EstateWorkloads + " access-key-old-in-use high Access key of user svc-reporting is over 1 year old and still in use",
		fakeaws.EstateShared + " root-access-key-or-use critical The root user has an access key that was used in the last 90 days",
		fakeaws.EstateData + " console-user-without-mfa high Console user analyst signs in without MFA",
		fakeaws.EstateShared + " ci-trust-unpinned high Role ci-runner lets every GitHub repository matching repo:example-org/* assume it",
		fakeaws.EstateData + " role-trusts-unknown-account medium Role vendor-monitoring trusts unknown account " + fakeaws.EstateVendor,
		fakeaws.EstateData + " role-trusts-unknown-account medium 2 roles trust unknown account " + fakeaws.EstateOutside,
		fakeaws.EstateData + " detached-volumes medium 12 volumes left behind by cluster estate-dat, 1.2 TiB, not encrypted",
		// The old volume encrypted with the key pending deletion.
		fakeaws.EstateData + " detached-volumes medium 1 volume in eu-south-2 attached to nothing, 20 GiB, all encrypted",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("estate identity and leftover findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Without the user's label, the landing zone's security audit role in
	// each account trusts an unknown account: the label is what clears it.
	unlabelled := familyFindings(t, estateSource(store), []issues.Rule{unknownAccountTrust{}})
	audits := 0
	for _, line := range unlabelled {
		if strings.Contains(line, "lz-security-audit") {
			audits++
		}
	}
	if audits != 4 || len(unlabelled) != 6 {
		t.Fatalf("trusts without the tooling label:\n%s\nwant the 2 above plus the 4 accounts' security audit roles", strings.Join(unlabelled, "\n"))
	}
}

// The hub has no credential report and the optional data setting that
// lets Versus generate one is off (the default): the credential rules are
// not assessed there and name the setting as the fix, with no permission
// to add since nothing was denied, while the role rules read in full.
func TestEstateHubCredentialReportNotAssessed(t *testing.T) {
	store, _ := readEstate(t, false, 2)
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateHub)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []issues.Rule{oldKeyInUse{}, rootUse{}, consoleWithoutMFA{}} {
		assessed := issues.AssessWhere(rule, view, "")
		if assessed.Assessment != issues.AssessNotAssessed || len(assessed.Add) != 0 || !strings.HasPrefix(assessed.Fix, "turn on optional data credential report") {
			t.Errorf("%s in the hub: %s, add %v, fix %q; want not assessed, nothing to add, the optional setting as the fix",
				rule.ID(), assessed.Assessment, assessed.Add, assessed.Fix)
		}
	}
	for _, rule := range []issues.Rule{unknownAccountTrust{}, ciTrustUnpinned{}} {
		if assessed := issues.AssessWhere(rule, view, ""); assessed.Assessment != issues.AssessComplete {
			t.Errorf("%s in the hub: %s, missing %v; want complete", rule.ID(), assessed.Assessment, assessed.Missing)
		}
	}
}
