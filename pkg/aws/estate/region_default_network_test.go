package estate_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// defaultNetworkFixture commits, in one account, a Region holding only the
// default VPC network AWS creates everywhere, and Regions where something
// else sits beside that network: an instance in the default VPC, the
// "default" security group of a VPC the user built, and a default VPC
// stored before the default mark existed.
type defaultNetworkFixture struct {
	store                                    *snapshot.Store
	scope                                    estate.ScopeFunc
	defaultOnly, withInstance, builtVPC, old string
}

const defaultNetworkAccount = "444400000009"

func newDefaultNetworkFixture(t *testing.T) defaultNetworkFixture {
	t.Helper()
	fixture := defaultNetworkFixture{
		store:       snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope()),
		defaultOnly: "ap-northeast-3", withInstance: "eu-north-1", builtVPC: "sa-east-1", old: "ca-central-1",
	}
	account := defaultNetworkAccount
	arn := func(region, resource string) string { return listARN(account, region, "ec2", resource) }
	marked := map[string]string{model.AttrDefault: "yes"}
	// network is the default VPC set of region as the network read stores it.
	network := func(region string, markVPC bool) []model.Resource {
		vpc := arn(region, "vpc/vpc-default")
		inVPC := []model.Relation{{Type: model.RelationInVPC, Target: vpc}}
		vpcAttributes := map[string]string{model.AttrID: "vpc-default"}
		if markVPC {
			vpcAttributes[model.AttrDefault] = "yes"
		}
		resource := func(kind, id string, relations []model.Relation) model.Resource {
			return model.Resource{ARN: arn(region, kind+"/"+id), Service: "vpc", Type: kind, Account: account, Region: region, Name: id,
				Attributes: marked, Relations: relations}
		}
		return []model.Resource{
			{ARN: vpc, Service: "vpc", Type: "vpc", Account: account, Region: region, Name: "vpc-default", Attributes: vpcAttributes},
			resource("subnet", "subnet-a", inVPC),
			resource("subnet", "subnet-b", inVPC),
			resource("security-group", "sg-default", inVPC),
			resource("route-table", "rtb-main", inVPC),
			resource("network-acl", "acl-default", inVPC),
			resource("internet-gateway", "igw-default", []model.Relation{{Type: model.RelationAttachedTo, Target: vpc}}),
		}
	}
	commit := func(region string, resources []model.Resource) {
		t.Helper()
		if _, err := fixture.store.Commit(model.Unit{Account: account, Region: region, Service: "vpc"}, snapshot.Candidate{Resources: resources}); err != nil {
			t.Fatal(err)
		}
	}
	commit(fixture.defaultOnly, network(fixture.defaultOnly, true))
	commit(fixture.withInstance, append(network(fixture.withInstance, true), model.Resource{
		ARN: arn(fixture.withInstance, "instance/i-1"), Service: "vpc", Type: "instance", Account: account, Region: fixture.withInstance, Name: "web",
		Relations: []model.Relation{{Type: model.RelationInVPC, Target: arn(fixture.withInstance, "vpc/vpc-default")}}}))
	commit(fixture.builtVPC, append(network(fixture.builtVPC, true), model.Resource{
		ARN: arn(fixture.builtVPC, "security-group/sg-built-default"), Service: "vpc", Type: "security-group", Account: account,
		Region: fixture.builtVPC, Name: "default", Attributes: marked,
		Relations: []model.Relation{{Type: model.RelationInVPC, Target: arn(fixture.builtVPC, "vpc/vpc-built")}}}))
	commit(fixture.old, network(fixture.old, false))
	regions := []string{fixture.defaultOnly, fixture.withInstance, fixture.builtVPC, fixture.old}
	fixture.scope = func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: account, Name: "dev", Regions: regions}}, true, nil
	}
	return fixture
}

func (fixture defaultNetworkFixture) service(options ...estate.Option) *estate.Service {
	return estate.New(fixture.store, tenancy.DefaultOrgScope(), fixture.scope, options...)
}

func counted(value bool) estate.Option {
	return estate.WithDefaultResourcesCounted(func() bool { return value })
}

// A Region holding only the default VPC network is left out of every
// Region choice: the resource list's, Overview's, Topology's and the
// Coverage page's. An instance in the default VPC, a built VPC's "default"
// security group, or a default VPC stored without the default mark each
// keep their Region in. Set to count defaults, the Region is offered.
func TestRegionChoicesLeaveOutRegionsHoldingOnlyTheDefaultNetwork(t *testing.T) {
	fixture := newDefaultNetworkFixture(t)
	withData := []string{fixture.old, fixture.withInstance, fixture.builtVPC}
	slices.Sort(withData)
	every := append([]string{fixture.defaultOnly}, withData...)
	slices.Sort(every)

	for _, c := range []struct {
		name    string
		service *estate.Service
		want    []string
	}{
		{"setting not given", fixture.service(), withData},
		{"defaults ignored", fixture.service(counted(false)), withData},
		{"defaults counted", fixture.service(counted(true)), every},
	} {
		if got := fixtureList(t, c.service, estate.ResourcesQuery{}).Regions; !slices.Equal(got, c.want) {
			t.Errorf("%s: resource list regions = %v; want %v", c.name, got, c.want)
		}
		if got, err := c.service.RegionsWithResources(context.Background()); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: coverage Regions with resources = %v, %v; want %v", c.name, got, err, c.want)
		}
		overview, err := c.service.Overview(context.Background(), estate.Scope{})
		if err != nil {
			t.Fatalf("%s: overview: %v", c.name, err)
		}
		if !slices.Equal(overview.Regions, c.want) {
			t.Errorf("%s: overview regions = %v; want %v", c.name, overview.Regions, c.want)
		}
		view, err := c.service.Topology(context.Background(), estate.TopologyQuery{})
		if err != nil {
			t.Fatalf("%s: topology: %v", c.name, err)
		}
		if !slices.Equal(view.Regions, c.want) {
			t.Errorf("%s: topology regions = %v; want %v", c.name, view.Regions, c.want)
		}
	}
}

// A selected Region holding only the default network is still offered,
// so it can be seen and cleared.
func TestRegionChoicesKeepASelectedDefaultOnlyRegion(t *testing.T) {
	fixture := newDefaultNetworkFixture(t)
	service := fixture.service()
	if got := fixtureList(t, service, estate.ResourcesQuery{Regions: []string{fixture.defaultOnly}}).Regions; !slices.Contains(got, fixture.defaultOnly) {
		t.Errorf("resource list regions with %s selected = %v; want it kept", fixture.defaultOnly, got)
	}
	overview, err := service.Overview(context.Background(), estate.Scope{Region: fixture.defaultOnly})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(overview.Regions, fixture.defaultOnly) {
		t.Errorf("overview regions with %s selected = %v; want it kept", fixture.defaultOnly, overview.Regions)
	}
}

// Leaving the default network out of the Region choices changes nothing
// else: the totals, every facet (the Region facet included) and the rows
// are the same whether defaults count or not, and the default-only Region
// is in the Region facet with all seven of its resources.
func TestDefaultNetworkStillListedAndCounted(t *testing.T) {
	fixture := newDefaultNetworkFixture(t)
	ignored := fixtureList(t, fixture.service(counted(false)), estate.ResourcesQuery{})
	countedList := fixtureList(t, fixture.service(counted(true)), estate.ResourcesQuery{})
	if ignored.Total != countedList.Total || ignored.TotalAll != countedList.TotalAll || ignored.Total != 30 {
		t.Errorf("totals = %d/%d ignored, %d/%d counted; want 30 either way", ignored.Total, ignored.TotalAll, countedList.Total, countedList.TotalAll)
	}
	left, _ := json.Marshal(ignored.Facets)
	right, _ := json.Marshal(countedList.Facets)
	if string(left) != string(right) {
		t.Errorf("facets differ:\nignored %s\ncounted %s", left, right)
	}
	if got := facetCount(t, ignored.Facets.Region, fixture.defaultOnly); got == nil || *got != 7 {
		t.Errorf("Region facet %s = %v; want 7, the default network listed", fixture.defaultOnly, got)
	}
	left, _ = json.Marshal(ignored.Items)
	right, _ = json.Marshal(countedList.Items)
	if string(left) != string(right) {
		t.Errorf("rows differ between defaults ignored and counted")
	}
}
