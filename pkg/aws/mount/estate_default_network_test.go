package mount

import (
	"slices"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	awssnapshot "github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// The mounted Overview and resource list leave a Region holding only the
// default VPC network out of their Region choices while
// connectors.aws.collect.count_default_resources is unset, and offer it as
// soon as the setting turns on, with no restart. The resource list counts
// the network either way. Over Postgres too, the default mark survives the
// stored read.
func TestMountedRegionChoicesFollowTheDefaultNetworkSetting(t *testing.T) {
	for name, provider := range estateProviders(t) {
		t.Run(name, func(t *testing.T) {
			app, mounted, config := estateApp(t, provider(t), tenancy.OrgScope{}, estateRead)
			arn := func(resource string) string { return "arn:aws:ec2:" + estateRegion + ":" + estateRead + ":" + resource }
			vpc := arn("vpc/vpc-default")
			marked := map[string]string{model.AttrDefault: "yes"}
			resources := []model.Resource{{ARN: vpc, Service: "vpc", Type: "vpc", Account: estateRead, Region: estateRegion, Name: "vpc-default", Attributes: marked}}
			for kind, id := range map[string]string{"subnet": "subnet-a", "security-group": "sg-default", "route-table": "rtb-main", "network-acl": "acl-default"} {
				resources = append(resources, model.Resource{ARN: arn(kind + "/" + id), Service: "vpc", Type: kind, Account: estateRead, Region: estateRegion,
					Name: id, Attributes: marked, Relations: []model.Relation{{Type: model.RelationInVPC, Target: vpc}}})
			}
			if _, err := mounted.Snapshots.Commit(model.Unit{Account: estateRead, Region: estateRegion, Service: "vpc"}, awssnapshot.Candidate{Resources: resources}); err != nil {
				t.Fatal(err)
			}
			type answer struct {
				Regions []string `json:"regions"`
				Total   int      `json:"total"`
			}
			read := func(path string) answer {
				t.Helper()
				var out answer
				if status := getJSON(t, app, path, &out); status != 200 {
					t.Fatalf("%s = %d", path, status)
				}
				return out
			}
			if got := read("/api/admin/aws/overview").Regions; len(got) != 0 {
				t.Errorf("overview regions with defaults ignored = %v; want none", got)
			}
			list := read("/api/admin/aws/resources")
			if len(list.Regions) != 0 || list.Total != len(resources) {
				t.Errorf("resource list with defaults ignored = regions %v total %d; want no regions, total %d", list.Regions, list.Total, len(resources))
			}
			config.Connectors.AWS.Collect.CountDefaultResources = true
			if got := read("/api/admin/aws/overview").Regions; !slices.Equal(got, []string{estateRegion}) {
				t.Errorf("overview regions with defaults counted = %v; want [%s]", got, estateRegion)
			}
			list = read("/api/admin/aws/resources")
			if !slices.Equal(list.Regions, []string{estateRegion}) || list.Total != len(resources) {
				t.Errorf("resource list with defaults counted = regions %v total %d; want [%s], total %d", list.Regions, list.Total, estateRegion, len(resources))
			}
		})
	}
}
