package estate

import (
	"context"
	"slices"
	"sort"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// regionsWithResources lists the Regions holding at least one listed
// resource (the ones the resource list and the Overview count) in the
// accounts the caller may read, sorted and never nil. The global bucket is
// listed when it holds resources. read must be over every connected
// account and Region (Scope{}), so no page filter shrinks it; an off
// Region holds nothing and is never listed. Unless countDefaults is set,
// the default network AWS creates in every Region does not make a Region
// count: a Region is listed for any other resource it holds.
func regionsWithResources(read estateRead, allowed map[string]bool, countDefaults bool) []string {
	var defaultVPCs map[string]bool
	if !countDefaults {
		defaultVPCs = defaultVPCsOf(read)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, resource := range read.listedResources(allowed) {
		region := resourceRegion(resource.Region)
		if seen[region] || awsDefaultNetwork(resource, defaultVPCs) {
			continue
		}
		seen[region] = true
		out = append(out, region)
	}
	sort.Strings(out)
	return out
}

// defaultNetworkTypes are the resource types AWS creates in each Region's
// default VPC, the VPC included.
var defaultNetworkTypes = map[string]bool{
	"vpc": true, "subnet": true, "security-group": true, "route-table": true, "network-acl": true, "internet-gateway": true,
}

// defaultVPCsOf is the ARNs of the default VPCs in read.
func defaultVPCsOf(read estateRead) map[string]bool {
	out := map[string]bool{}
	for index := range read.kept {
		resource := &read.kept[index]
		if resource.Type == "vpc" && resource.Attributes[model.AttrDefault] == "yes" {
			out[resource.ARN] = true
		}
	}
	return out
}

// awsDefaultNetwork reports whether resource is part of a default VPC's
// own network: the default VPC itself, or its default subnet, security
// group, main route table, network ACL or attached internet gateway. The
// default security group, main route table and network ACL of a VPC the
// user built are not. A record stored without the default mark, or whose
// VPC was not read, is not either.
func awsDefaultNetwork(resource *model.Resource, defaultVPCs map[string]bool) bool {
	if len(defaultVPCs) == 0 || !defaultNetworkTypes[resource.Type] || resource.Attributes[model.AttrDefault] != "yes" {
		return false
	}
	if resource.Type == "vpc" {
		return defaultVPCs[resource.ARN]
	}
	for _, relation := range resource.Relations {
		if (relation.Type == model.RelationInVPC || relation.Type == model.RelationAttachedTo) && defaultVPCs[relation.Target] {
			return true
		}
	}
	return false
}

// withSelected adds the Regions a page has selected to its Region choices,
// so a selected Region with nothing in it can still be seen and cleared.
func withSelected(regions []string, selected ...string) []string {
	added := false
	for _, region := range selected {
		if region != "" && !slices.Contains(regions, region) {
			regions = append(regions, region)
			added = true
		}
	}
	if added {
		sort.Strings(regions)
	}
	return regions
}

// regionChoices is the Region picker of a page read over scope: the
// named Regions with resources in the caller's accounts whatever the
// scope, and the scope's own Region. A read over a narrower scope reads the whole
// estate once more, without drawing it.
func (s *Service) regionChoices(ctx context.Context, read estateRead, allowed map[string]bool) ([]string, error) {
	selected := read.scope.Region
	if selected != "" || len(read.scope.Accounts) > 0 {
		every, err := s.readWith(ctx, Scope{}, false)
		if err != nil {
			return nil, err
		}
		read = every
	}
	return withSelected(namedRegions(regionsWithResources(read, allowed, s.countsDefaultResources())), selected), nil
}

// namedRegions keeps the named AWS Regions of a Region list, leaving out
// the global bucket: Overview, Topology and Coverage scope a read to one
// named Region and refuse any other value, so offering it would only
// answer with a refusal.
func namedRegions(regions []string) []string {
	out := make([]string, 0, len(regions))
	for _, region := range regions {
		if scopeRegionPattern.MatchString(region) {
			out = append(out, region)
		}
	}
	return out
}

// RegionsWithResources lists the named AWS Regions holding at least one
// resource in the accounts the caller may read, for a page outside this
// package that offers a Region picker scoped to one named Region: the
// global bucket is left out. Sorted; empty, never nil, when the connector
// is off or nothing was read.
func (s *Service) RegionsWithResources(ctx context.Context) ([]string, error) {
	if s.snapshots == nil {
		return []string{}, nil
	}
	ctx = s.snapshots.ReadContext(ctx)
	read, err := s.readWith(ctx, Scope{}, false)
	if err != nil || !read.enabled {
		return []string{}, err
	}
	return namedRegions(regionsWithResources(read, callerAccounts(ctx), s.countsDefaultResources())), nil
}

// countsDefaultResources reports whether the default network AWS creates
// in every Region makes a Region count in the Region choices.
func (s *Service) countsDefaultResources() bool {
	return s.countDefaults != nil && s.countDefaults()
}
