package estate

import (
	"context"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/grouping"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

const (
	readsAccount = "123400000301"
	readsRegion  = "eu-south-2"
)

// countingIssues counts the issue reads one by one; counts read through.
type countingIssues struct {
	storage.Provider
	storage.AWSIssueStore
	reads int
}

func (store *countingIssues) AWSIssues(ctx context.Context, scope tenancy.OrgScope, query storage.AWSIssueQuery) ([]storage.AWSIssueRecord, error) {
	store.reads++
	return store.AWSIssueStore.AWSIssues(ctx, scope, query)
}

// panickingLabels and panickingCorrections stand for the stores a search
// must not read.
type panickingLabels struct{ storage.AWSAccountLabelStore }

func (panickingLabels) AWSAccountLabels(context.Context, tenancy.OrgScope) ([]storage.AWSAccountLabel, error) {
	panic("a search read the account labels")
}

type panickingCorrections struct {
	storage.AWSGroupCorrectionStore
}

func (panickingCorrections) AWSGroupCorrections(context.Context, tenancy.OrgScope, string) ([]storage.AWSGroupCorrection, error) {
	panic("a search read the group corrections")
}

func readsFixture(t *testing.T, options ...Option) (*Service, *snapshot.Store) {
	t.Helper()
	provider := storage.NewMemory()
	store := snapshot.New(provider, tenancy.DefaultOrgScope())
	var resources []model.Resource
	for _, name := range []string{"checkout-web", "checkout-api", "billing"} {
		resources = append(resources, model.Resource{ARN: "arn:aws:lambda:" + readsRegion + ":" + readsAccount + ":function:" + name,
			Service: "lambda", Type: "function", Account: readsAccount, Region: readsRegion, Name: name,
			Attributes: map[string]string{model.AttrStackName: "shop"}})
	}
	if _, err := store.Commit(model.Unit{Account: readsAccount, Region: readsRegion, Service: "lambda"}, snapshot.Candidate{Resources: resources}); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: readsAccount, Regions: []string{readsRegion}}}, true, nil
	}
	return New(store, tenancy.DefaultOrgScope(), scope, options...), store
}

// A search reads the scope and the stored resources only: no labels, no
// corrections, no graph and no grouping.
func TestSearchMakesNoHeavyRead(t *testing.T) {
	service, _ := readsFixture(t, WithAccountLabels(panickingLabels{}), WithGroupCorrections(panickingCorrections{}))
	graphs, groupings := 0, 0
	buildGraph = func([]model.Resource, []graph.Account, []graph.Label) graph.Graph {
		graphs++
		panic("a search built the graph")
	}
	buildGroups = func([]model.Resource, grouping.TagKeys, []grouping.Correction, grouping.Options) grouping.Result {
		groupings++
		panic("a search built the groups")
	}
	t.Cleanup(func() { buildGraph, buildGroups = graph.Build, grouping.Build })
	found, err := service.Search(context.Background(), SearchQuery{Text: "checkout", Scope: Scope{Accounts: []string{readsAccount}, Region: readsRegion}})
	if err != nil || len(found.Items) != 2 || graphs+groupings != 0 {
		t.Fatalf("search = %+v, %v; graph builds %d, grouping builds %d", found, err, graphs, groupings)
	}
}

// The Accounts view needs each account's issue summary only: it reads no
// issue one by one. A view that shows the account's groups does.
func TestAccountCardsReadNoIssueList(t *testing.T) {
	provider := storage.NewMemory()
	inner, ok := storage.AWSIssuesOf(provider)
	if !ok {
		t.Fatal("no issue store")
	}
	counting := &countingIssues{Provider: provider, AWSIssueStore: inner}
	actions, err := issues.NewActions(counting, tenancy.DefaultOrgScope(), nil)
	if err != nil {
		t.Fatal(err)
	}
	service, _ := readsFixture(t, WithIssues(actions))
	if _, err := service.Topology(context.Background(), TopologyQuery{Level: LevelAccounts}); err != nil {
		t.Fatal(err)
	}
	if counting.reads != 0 {
		t.Fatalf("the accounts view read the issue list %d times; want none", counting.reads)
	}
	if _, err := service.Topology(context.Background(), TopologyQuery{Level: LevelGroups, Account: readsAccount}); err != nil {
		t.Fatal(err)
	}
	if counting.reads == 0 {
		t.Fatal("the groups view did not read the issue list it places on groups")
	}
}

// With no change feed to read, a Focus resource's last change is not
// known: never "no change".
func TestFocusLastChangeNotKnownWithoutAFeed(t *testing.T) {
	service, _ := readsFixture(t)
	view, err := service.Topology(context.Background(), TopologyQuery{Level: LevelFocus,
		Ref: "arn:aws:lambda:" + readsRegion + ":" + readsAccount + ":function:billing"})
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range view.Nodes {
		if node.Kind == NodeKindResource && (node.LastChange != nil || node.LastChangeKnown == nil || *node.LastChangeKnown) {
			t.Fatalf("node %s = last change %+v, known %v; want not known", node.ID, node.LastChange, node.LastChangeKnown)
		}
	}
}

// hostileBucket is a bucket name holding a link, "//" and ":", which the
// where line must quote whole.
const hostileBucket = "logs [label](https://evil.example) a:b"

// The where line names the cluster an EKS insight is on, not the insight's
// ID, and a service quota by its code, not as the resource its usage
// counts; a bucket keeps its whole name, the stored name first.
func TestWhereNamesTheClusterOfAnInsightAndTheQuota(t *testing.T) {
	cluster := "arn:aws:eks:" + readsRegion + ":" + readsAccount + ":cluster/estate-wkl"
	cases := []struct {
		owner string
		read  estateRead
		want  string
	}{
		{cluster + "/insight/0a0a0a0a-0000-4000-8000-0000000000b1", estateRead{}, "cluster estate-wkl"},
		{cluster + "/insight/0a0a0a0a-0000-4000-8000-0000000000b1",
			estateRead{nodeIndex: map[string]graph.Node{cluster: {Type: "eks-cluster", Name: "estate-wkl"}}}, "eks cluster estate-wkl"},
		{"arn:aws:servicequotas:" + readsRegion + ":" + readsAccount + ":vpc/L-F678F1CE", estateRead{}, "quota L-F678F1CE"},
		{"arn:aws:s3:::logs", estateRead{}, "bucket logs"},
		{"arn:aws:s3:::" + hostileBucket, estateRead{}, "bucket " + hostileBucket},
		{"arn:aws:s3:::" + hostileBucket, estateRead{nodeIndex: map[string]graph.Node{"arn:aws:s3:::" + hostileBucket: {Type: "bucket", Name: "stored-name"}}},
			"bucket stored-name"},
	}
	for _, c := range cases {
		if got := c.read.where(issues.Issue{Account: readsAccount, Region: readsRegion, Owner: c.owner}); got != c.want {
			t.Errorf("where(%s) = %q, want %q", c.owner, got, c.want)
		}
	}
}

// countingUnits counts the whole unit reads the snapshot store makes.
type countingUnits struct {
	storage.Provider
	storage.AWSInventoryStore
	reads int
	rows  int
}

func (store *countingUnits) AWSAccountView(ctx context.Context, scope tenancy.OrgScope, account string, asOf time.Time) (storage.AWSSnapshotView, error) {
	store.rows++
	return store.AWSInventoryStore.AWSAccountView(ctx, scope, account, asOf)
}

func (store *countingUnits) AWSUnits(ctx context.Context, scope tenancy.OrgScope, query storage.AWSUnitQuery) ([]storage.AWSUnitStatus, error) {
	store.reads++
	return store.AWSInventoryStore.AWSUnits(ctx, scope, query)
}

// One page of the resource list reads the units a small, fixed number of
// times however many Regions the accounts read, and each account's issue
// queue once, whether the page sorts by issues or not.
func TestResourcesReadUnitsAndIssuesOncePerRequest(t *testing.T) {
	provider := storage.NewMemory()
	inventory, ok := storage.AWSInventory(provider)
	if !ok {
		t.Fatal("no inventory store")
	}
	units := &countingUnits{Provider: provider, AWSInventoryStore: inventory}
	store := snapshot.New(units, tenancy.DefaultOrgScope())
	accounts := []string{"123400000501", "123400000502"}
	regions := []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "sa-east-1", "eu-west-1", "eu-west-2", "eu-west-3",
		"eu-central-1", "eu-north-1", "eu-south-2", "ap-south-1", "ap-northeast-1", "ap-northeast-2", "ap-southeast-1", "ap-southeast-2"}
	var scope []snapshot.ScopeAccount
	for _, account := range accounts {
		scope = append(scope, snapshot.ScopeAccount{Account: account, Regions: regions})
		for _, region := range regions {
			arn := "arn:aws:lambda:" + region + ":" + account + ":function:fn"
			if _, err := store.Commit(model.Unit{Account: account, Region: region, Service: "lambda"}, snapshot.Candidate{Resources: []model.Resource{
				{ARN: arn, Service: "lambda", Type: "function", Account: account, Region: region, Name: "fn"}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	inner, _ := storage.AWSIssuesOf(provider)
	issueReads := &countingIssues{Provider: provider, AWSIssueStore: inner}
	actions, err := issues.NewActions(issueReads, tenancy.DefaultOrgScope(), nil)
	if err != nil {
		t.Fatal(err)
	}
	service := New(store, tenancy.DefaultOrgScope(), func(context.Context) ([]snapshot.ScopeAccount, bool, error) { return scope, true, nil },
		WithIssues(actions))
	// The Overview reads the same estate; the list adds one read of the
	// units for every Region's state.
	units.reads, units.rows = 0, 0
	if _, err := service.Overview(context.Background(), Scope{}); err != nil {
		t.Fatal(err)
	}
	overviewReads := units.reads
	if units.rows > len(accounts) {
		t.Errorf("a cold Overview read account rows %d times; want at most once per account (%d)", units.rows, len(accounts))
	}
	units.reads, units.rows = 0, 0
	if _, err := service.Overview(context.Background(), Scope{}); err != nil {
		t.Fatal(err)
	}
	if units.rows != 0 {
		t.Errorf("a warm Overview read account rows %d times; want none", units.rows)
	}
	// A warm read checks each account's unit statuses once for its key.
	overviewReads = units.reads
	for _, sortBy := range []string{SortIssues, SortName} {
		units.reads, units.rows, issueReads.reads = 0, 0, 0
		list, err := service.Resources(context.Background(), ResourcesQuery{Sort: sortBy, Limit: 200})
		if err != nil || list.Total != len(accounts)*len(regions) || len(list.Coverage.Regions) != len(regions) {
			t.Fatalf("%s: list total %d, %d Regions, %v", sortBy, list.Total, len(list.Coverage.Regions), err)
		}
		if units.reads > overviewReads+1 {
			t.Errorf("%s: one page read the units %d times; want the Overview's %d and one more, not one per Region", sortBy, units.reads, overviewReads)
		}
		if units.rows != 0 {
			t.Errorf("%s: a warm page read account rows %d times; want none", sortBy, units.rows)
		}
		if issueReads.reads != len(accounts) {
			t.Errorf("%s: one page read the issue queue %d times; want once per account (%d)", sortBy, issueReads.reads, len(accounts))
		}
	}
}
