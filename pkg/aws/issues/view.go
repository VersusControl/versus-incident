package issues

import (
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// AccountLabel is how the topology names an account: connected, the
// management account of a connected account's organization (same_org), an
// account a user labelled or an AWS service account (known), or unknown.
type AccountLabel struct {
	Label string `json:"label"`
	Name  string `json:"name,omitempty"`
}

// Edge is one relation a resource in the view holds: From is the resource
// it is read on (for a resource-policy entry, the resource the policy
// guards).
type Edge struct {
	From     string
	Account  string
	Region   string
	Relation model.Relation
}

// PortRule is one entry of a security group or a network ACL.
type PortRule = model.PortRule

// SecurityGroup is a security group's inbound rules. Complete is false
// when they were not read in full.
type SecurityGroup struct {
	ARN      string     `json:"arn"`
	VPC      string     `json:"vpc"`
	Region   string     `json:"region"`
	Rules    []PortRule `json:"rules"`
	Complete bool       `json:"complete"`
}

// NetworkACL is a network ACL's entries and the subnets it covers. Default
// marks the VPC's default ACL, which covers every subnet with no other.
type NetworkACL struct {
	ARN      string     `json:"arn"`
	VPC      string     `json:"vpc"`
	Region   string     `json:"region"`
	Default  bool       `json:"default,omitempty"`
	Subnets  []string   `json:"subnets,omitempty"`
	Entries  []PortRule `json:"entries"`
	Complete bool       `json:"complete"`
}

// RouteTable is a route table's subnet associations. Main marks the VPC's
// main table, which routes every subnet with no explicit association;
// InternetGateway says its IPv4 default route goes to an internet
// gateway. IPv4 and IPv6 say, per family, "yes" for an active default
// route to an internet gateway, "partial" when only a narrower route goes
// to one, "no" for none; empty is not read (IPv4 then follows
// InternetGateway). Subnets are subnet IDs.
type RouteTable struct {
	ARN             string   `json:"arn"`
	VPC             string   `json:"vpc"`
	Region          string   `json:"region"`
	Main            bool     `json:"main,omitempty"`
	Subnets         []string `json:"subnets,omitempty"`
	InternetGateway bool     `json:"internet_gateway,omitempty"`
	IPv4            string   `json:"ipv4,omitempty"`
	IPv6            string   `json:"ipv6,omitempty"`
}

// Relations lists every relation of the given types (every relation when
// none is given) that the view's resources and resource-policy entries
// hold, in resource order. Each relation is a copy.
func (view View) Relations(types ...model.RelationType) []Edge {
	var out []Edge
	add := func(from string, resource model.Resource) {
		for _, relation := range resource.Relations {
			if len(types) == 0 || slices.Contains(types, relation.Type) {
				out = append(out, Edge{From: from, Account: resource.Account, Region: resource.Region, Relation: relation})
			}
		}
	}
	for _, resource := range view.data.Resources {
		add(resource.ARN, resource)
	}
	for _, entry := range view.data.PolicyEntries {
		if subject := entry.Attributes[model.AttrSubject]; subject != "" {
			add(subject, entry)
		}
	}
	return out
}

// AccountLabel is how the topology labels an account. ok is false when the
// labels could not be read, so a rule that needs them is not assessed;
// an account the labels do not name is unknown.
func (view View) AccountLabel(account string) (label AccountLabel, ok bool) {
	if view.data.Labels == nil {
		return AccountLabel{}, false
	}
	if label, found := view.data.Labels[account]; found {
		return label, true
	}
	return AccountLabel{Label: graph.LabelUnknown}, true
}

// Saving is the monthly saving, in micros, FinOps found for deleting the
// resource with this ID; ok is false when none is known.
func (view View) Saving(id string) (micros int64, ok bool) {
	micros, ok = view.data.Savings[id]
	return micros, ok
}

// SecurityGroups returns a copy of the account's security groups and their
// inbound rules: the ones given to the view, then the ones its resources
// hold that it was not given.
func (view View) SecurityGroups() []SecurityGroup {
	out := slices.Clone(view.data.SecurityGroups)
	given := map[string]bool{}
	for index := range out {
		out[index].Rules = slices.Clone(out[index].Rules)
		given[out[index].ARN] = true
	}
	for _, resource := range view.data.Resources {
		if resource.Type != "security-group" || given[resource.ARN] {
			continue
		}
		rules, complete := model.DecodePortRules(resource.Attributes[model.AttrIngress])
		out = append(out, SecurityGroup{ARN: resource.ARN, VPC: resource.Attributes[model.AttrVPC], Region: resource.Region,
			Rules: rules, Complete: complete})
	}
	return out
}

// NetworkACLs returns a copy of the account's network ACLs: the ones given
// to the view, then the ones its resources hold.
func (view View) NetworkACLs() []NetworkACL {
	out := slices.Clone(view.data.NetworkACLs)
	given := map[string]bool{}
	for index := range out {
		out[index].Subnets = slices.Clone(out[index].Subnets)
		out[index].Entries = slices.Clone(out[index].Entries)
		given[out[index].ARN] = true
	}
	for _, resource := range view.data.Resources {
		if resource.Type != "network-acl" || given[resource.ARN] {
			continue
		}
		entries, complete := model.DecodePortRules(resource.Attributes[model.AttrEntries])
		out = append(out, NetworkACL{ARN: resource.ARN, VPC: resource.Attributes[model.AttrVPC], Region: resource.Region,
			Default: resource.Attributes[model.AttrDefault] == "yes", Subnets: attachedSubnets(resource), Entries: entries, Complete: complete})
	}
	return out
}

// RouteTables returns a copy of the account's route tables: the ones given
// to the view, then the ones its resources hold.
func (view View) RouteTables() []RouteTable {
	out := slices.Clone(view.data.RouteTables)
	given := map[string]bool{}
	for index := range out {
		out[index].Subnets = slices.Clone(out[index].Subnets)
		given[out[index].ARN] = true
	}
	for _, resource := range view.data.Resources {
		if resource.Type != "route-table" || given[resource.ARN] {
			continue
		}
		ipv4 := resource.Attributes[model.AttrIGWRoute]
		if ipv4 == "" && routesToGateway(resource) {
			// Read before the routes were judged: a gateway route of
			// unknown destination.
			ipv4 = "partial"
		}
		out = append(out, RouteTable{ARN: resource.ARN, VPC: resource.Attributes[model.AttrVPC], Region: resource.Region,
			Main: resource.Attributes[model.AttrDefault] == "yes", Subnets: attachedSubnets(resource),
			InternetGateway: ipv4 == "yes", IPv4: ipv4, IPv6: resource.Attributes[model.AttrIGWRoute6]})
	}
	return out
}

// PolicyEntries returns a copy of the view's resource-policy entries.
func (view View) PolicyEntries() []model.Resource { return cloneResources(view.data.PolicyEntries) }

// attachedSubnets lists the subnet IDs a route table or network ACL is
// attached to.
func attachedSubnets(resource model.Resource) []string {
	var out []string
	for _, relation := range resource.Relations {
		if relation.Type == model.RelationAttachedTo && strings.Contains(relation.Target, ":subnet/") {
			out = append(out, relation.Target[strings.LastIndex(relation.Target, "/")+1:])
		}
	}
	return out
}

// routesToGateway reports a route table read before the gateway attribute
// was kept, by its relation to an internet gateway.
func routesToGateway(resource model.Resource) bool {
	for _, relation := range resource.Relations {
		if relation.Type == model.RelationRoutesTo && strings.Contains(relation.Target, ":internet-gateway/") {
			return true
		}
	}
	return false
}

// RouteTableFor is the route table that routes a subnet: the one
// explicitly associated with it, or else its VPC's main table. ok is false
// when neither was read.
func (view View) RouteTableFor(vpc, subnet string) (RouteTable, bool) {
	var main *RouteTable
	tables := view.RouteTables()
	for index := range tables {
		table := &tables[index]
		if table.VPC != vpc {
			continue
		}
		if slices.Contains(table.Subnets, subnet) {
			return *table, true
		}
		if table.Main && main == nil {
			main = table
		}
	}
	if main == nil {
		return RouteTable{}, false
	}
	return *main, true
}

// NetworkACLFor is the network ACL that covers a subnet: the one
// associated with it, or else its VPC's default ACL. ok is false when
// neither was read.
func (view View) NetworkACLFor(vpc, subnet string) (NetworkACL, bool) {
	var fallback *NetworkACL
	acls := view.NetworkACLs()
	for index := range acls {
		acl := &acls[index]
		if acl.VPC != vpc {
			continue
		}
		if slices.Contains(acl.Subnets, subnet) {
			return *acl, true
		}
		if acl.Default && fallback == nil {
			fallback = acl
		}
	}
	if fallback == nil {
		return NetworkACL{}, false
	}
	return *fallback, true
}

// RelationAccounts lists the accounts the view's relations name: a bare
// account ID, or the account of an ARN. A source labels these.
func RelationAccounts(resources []model.Resource) []string {
	seen := map[string]bool{}
	var out []string
	for _, resource := range resources {
		for _, relation := range resource.Relations {
			account := targetAccount(relation.Target)
			if account != "" && !seen[account] {
				seen[account] = true
				out = append(out, account)
			}
		}
	}
	slices.Sort(out)
	return out
}

// targetAccount is the account a relation target names, or "".
func targetAccount(target string) string {
	if isAccountID(target) {
		return target
	}
	if !strings.HasPrefix(target, "arn:") {
		return ""
	}
	parts := strings.SplitN(target, ":", 6)
	if len(parts) == 6 && isAccountID(parts[4]) {
		return parts[4]
	}
	return ""
}

func isAccountID(value string) bool {
	if len(value) != 12 {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// cloneViewData copies everything a view holds, so neither the caller nor
// a rule can change the other's copy.
func cloneViewData(data ViewData) ViewData {
	data.Resources = cloneResources(data.Resources)
	data.PolicyEntries = cloneResources(data.PolicyEntries)
	data.Health = slices.Clone(data.Health)
	data.Gaps = slices.Clone(data.Gaps)
	data.Changes = slices.Clone(data.Changes)
	reads := make(map[ReadKey]Read, len(data.Reads))
	for key, read := range data.Reads {
		reads[key] = read
	}
	data.Reads = reads
	if data.ReadAt != nil {
		times := make(map[ReadKey]time.Time, len(data.ReadAt))
		for key, at := range data.ReadAt {
			times[key] = at
		}
		data.ReadAt = times
	}
	if data.CheckedAt != nil {
		times := make(map[ReadKey]time.Time, len(data.CheckedAt))
		for key, at := range data.CheckedAt {
			times[key] = at
		}
		data.CheckedAt = times
	}
	if data.Labels != nil {
		labels := make(map[string]AccountLabel, len(data.Labels))
		for account, label := range data.Labels {
			labels[account] = label
		}
		data.Labels = labels
	}
	if data.Savings != nil {
		savings := make(map[string]int64, len(data.Savings))
		for id, micros := range data.Savings {
			savings[id] = micros
		}
		data.Savings = savings
	}
	data.SecurityGroups = slices.Clone(data.SecurityGroups)
	for index := range data.SecurityGroups {
		data.SecurityGroups[index].Rules = slices.Clone(data.SecurityGroups[index].Rules)
	}
	data.NetworkACLs = slices.Clone(data.NetworkACLs)
	for index := range data.NetworkACLs {
		data.NetworkACLs[index].Subnets = slices.Clone(data.NetworkACLs[index].Subnets)
		data.NetworkACLs[index].Entries = slices.Clone(data.NetworkACLs[index].Entries)
	}
	data.RouteTables = slices.Clone(data.RouteTables)
	for index := range data.RouteTables {
		data.RouteTables[index].Subnets = slices.Clone(data.RouteTables[index].Subnets)
	}
	return data
}

// cloneResources copies resources with their tags, relations and
// attributes.
func cloneResources(resources []model.Resource) []model.Resource {
	if resources == nil {
		return nil
	}
	out := make([]model.Resource, len(resources))
	for index, resource := range resources {
		resource.Tags = cloneStrings(resource.Tags)
		resource.Attributes = cloneStrings(resource.Attributes)
		resource.Relations = slices.Clone(resource.Relations)
		out[index] = resource
	}
	return out
}

func cloneStrings(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
