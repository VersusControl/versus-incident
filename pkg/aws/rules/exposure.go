package rules

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The exposure family: what anyone on the internet can reach or use,
// proven from AWS's own configuration and verdicts. A path to a port is
// proven only when every link of it was read and lets the traffic through;
// a link that was not read, or a rule form we do not follow to its end (an
// AWS-managed prefix list, IPv6 routing), leaves the path "not fully
// proven", which never ranks above medium. A customer-managed prefix list
// is followed to its entries: one holding 0.0.0.0/0 or ::/0 is open. A security-group reference is not an internet
// source at all.
func exposureRules() []issues.Rule {
	// The rules that own a resource IAM Access Analyzer or Inspector may
	// also report carry their findings as evidence (withImported): one
	// issue per resource.
	return []issues.Rule{withImported{internetPath{}}, clusterEndpointPublic{}, withImported{publicBucket{}}, withImported{functionURLOpen{}}, withImported{apiOpen{}},
		withImported{publicImage{}}, withImported{publicDBSnapshot{}}, withImported{publicRepository{}}}
}

// Unit services the exposure rules read.
const (
	inputEC2          = "ec2"
	inputS3           = "s3"
	inputECR          = "ecr"
	inputNetworkACLs  = "network-acls"
	inputListeners    = "elb-listeners"
	inputFunctionURLs = "lambda-urls"
	inputAPIAuth      = "api-gateway-auth"
	inputPublicImages = "public-images"
	inputDBSnapshots  = "rds-snapshots"
)

// Sensitive ports: data stores, cluster and container admin APIs, and
// remote login.
var (
	dataStorePorts = []int{3306, 5432, 1433, 1521, 27017, 6379, 9200, 11211, 9092, 2375, 2376}
	adminAPIPorts  = []int{6443, 10250}
	loginPorts     = []int{22, 3389}
)

func sensitivePorts() []int {
	return slices.Concat(dataStorePorts, adminAPIPorts, loginPorts)
}

// ---- reachability ----

// proof is how far a link, or a whole path, is shown: not at all (the
// traffic can't pass), assumed (not read or not modelled), or proven.
type proof int

const (
	proofNone proof = iota
	proofAssumed
	proofProven
)

func (p proof) word() string {
	if p == proofProven {
		return "proven"
	}
	return "not fully proven"
}

// link is one step of a path and how it is shown. rule and group, on a
// security-group link, are the rule that lets the traffic in and the group
// that holds it.
type link struct {
	proof  proof
	text   string
	reason string
	source string
	rule   *model.PortRule
	group  string
}

func (l link) evidence() issues.Evidence {
	status := issues.EvidenceProven
	if l.proof != proofProven {
		status = issues.EvidenceAssumed
	}
	return issues.Evidence{Text: l.text, Status: status, Reason: l.reason, Source: l.source}
}

// family is an address family: the internet reaches an IPv4 address
// through 0.0.0.0/0 rules and an IPv6 one through ::/0 rules.
type family string

const (
	ipv4 family = "ipv4"
	ipv6 family = "ipv6"
)

func (f family) world() string {
	if f == ipv6 {
		return "::/0"
	}
	return "0.0.0.0/0"
}

// candidate is something the internet may reach: a network interface
// (an instance's, or one of its own), a database or an internet-facing
// load balancer.
type candidate struct {
	resource model.Resource
	what     string
	label    string
	// address is the public address link of each family it has one in.
	address map[family]link
	vpc     string
	subnets []string
	groups  []string
	// ports are the ports to judge; nil judges every sensitive port.
	ports []int
	// anySubnet: a load balancer has a node in each subnet, so one subnet
	// with a path is enough.
	anySubnet bool
	// noGroups: a load balancer with no security group passes its
	// listeners' traffic to its targets, whose groups then decide;
	// forwards are the target groups each listener port forwards to.
	noGroups bool
	forwards map[int][]string
}

// subnetID is the ID in a subnet ARN.
func subnetID(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

// stoppedStates are instance states that carry no traffic.
var stoppedStates = map[string]bool{"stopped": true, "stopping": true, "terminated": true, "shutting-down": true}

// candidates lists what the internet may reach in the view. Every network
// interface is judged on its own, with all its addresses (primary and
// secondary, Elastic IPs, IPv6), its own security groups and its own
// subnet: an instance with two interfaces is two candidates, and the
// groups of one never open the other. An interface that is detached
// (status available), or whose instance is stopped, carries no traffic,
// so it raises no issue.
func candidates(view issues.View) []candidate {
	resources := view.Resources()
	instances := map[string]model.Resource{}
	listeners := map[string][]model.Resource{}
	for _, resource := range resources {
		switch {
		case resource.Service == inputEC2 && resource.Type == "instance":
			instances[resource.ARN] = resource
		case resource.Type == model.SettingType && resource.Service == inputListeners:
			subject := resource.Attributes[model.AttrSubject]
			listeners[subject] = append(listeners[subject], resource)
		}
	}
	var out []candidate
	for _, resource := range resources {
		item := candidate{resource: resource, address: map[family]link{}, vpc: resource.Attributes[model.AttrVPC], label: resource.Name}
		for _, relation := range resource.Relations {
			switch relation.Type {
			case model.RelationInSubnet:
				item.subnets = append(item.subnets, subnetID(relation.Target))
			case model.RelationSecurityGroup:
				item.groups = append(item.groups, relation.Target)
			}
		}
		switch {
		case resource.Service == inputVPC && resource.Type == "network-interface":
			if resource.State == "available" || !plainInterface(resource) {
				// Detached, or a load balancer's, a database's or a NAT
				// gateway's: judged with what owns it, or not at all.
				continue
			}
			item.what = "network interface"
			if owner := attachedInstance(resource); owner != "" {
				instance, known := instances[owner]
				if known && stoppedStates[instance.State] {
					continue
				}
				item.what = "instance"
				item.label = lastPart(owner, "/")
				if known {
					item.label = instance.Name
				}
				item.label += " (" + resource.Name + ")"
			}
			item.addresses(resource)
		case resource.Service == inputRDS && resource.Type == "db-instance":
			if resource.Attributes[model.AttrPublic] != "yes" {
				continue
			}
			item.what = "database"
			item.address[ipv4] = link{proof: proofProven, text: "Publicly accessible: AWS gives it a public address", source: inputRDS}
			item.ports = []int{databasePort(resource)}
		case resource.Service == inputELB && resource.Type == "load-balancer":
			if resource.Attributes[model.AttrScheme] != "internet-facing" {
				continue
			}
			item.what = "load balancer"
			if resource.Attributes[model.AttrPublicIP] != "no" {
				// Only a dual-stack load balancer without public IPv4 has
				// no IPv4 address the internet reaches.
				item.address[ipv4] = link{proof: proofProven, text: "Internet-facing load balancer", source: inputELB}
			}
			if resource.Attributes[model.AttrIPv6] == "yes" {
				// Dual-stack: IPv6 clients reach it too, through the
				// subnets' ::/0 route and the groups' ::/0 rules.
				item.address[ipv6] = link{proof: proofProven, text: "Internet-facing dual-stack load balancer", source: inputELB}
			}
			item.anySubnet, item.noGroups = true, len(item.groups) == 0
			item.forwards = map[int][]string{}
			for _, listener := range listeners[resource.ARN] {
				port, err := strconv.Atoi(listener.Attributes[model.AttrPort])
				if err != nil || !slices.Contains(sensitivePorts(), port) {
					continue
				}
				if !slices.Contains(item.ports, port) {
					item.ports = append(item.ports, port)
				}
				if groups := listener.Attributes[model.AttrTargetGroups]; groups != "" {
					item.forwards[port] = append(item.forwards[port], strings.Split(groups, ",")...)
				}
			}
			if len(item.ports) == 0 {
				// Listeners on web ports, or none: the internet reaches
				// nothing sensitive through it.
				continue
			}
		default:
			continue
		}
		if len(item.address) > 0 {
			out = append(out, item)
		}
	}
	return out
}

func (item *candidate) addresses(resource model.Resource) {
	if resource.Attributes[model.AttrPublicIP] == "yes" {
		item.address[ipv4] = link{proof: proofProven, text: "Public IPv4 address on " + resource.Name, source: resource.Service}
	}
	if resource.Attributes[model.AttrIPv6] == "yes" {
		item.address[ipv6] = link{proof: proofProven, text: "IPv6 address on " + resource.Name, source: resource.Service}
	}
}

// attachedInstance is the instance a network interface is attached to,
// or "".
func attachedInstance(resource model.Resource) string {
	for _, relation := range resource.Relations {
		if relation.Type == model.RelationAttachedTo && strings.Contains(relation.Target, ":instance/") {
			return relation.Target
		}
	}
	return ""
}

// plainInterface reports a network interface no AWS service manages for a
// load balancer or a database, and of the plain type (not a NAT gateway or
// an endpoint, which accept no connections from the internet).
func plainInterface(resource model.Resource) bool {
	switch resource.Attributes[model.AttrInterfaceType] {
	case "", "interface":
	default:
		return false
	}
	switch resource.Attributes[model.AttrRequester] {
	case "amazon-elb", "amazon-rds":
		return false
	}
	return true
}

// enginePorts are the default ports of database engines, for a database
// whose port was not read.
var enginePorts = map[string]int{"postgres": 5432, "aurora-postgresql": 5432, "mysql": 3306, "mariadb": 3306, "aurora-mysql": 3306,
	"oracle-ee": 1521, "oracle-se2": 1521, "sqlserver-ee": 1433, "sqlserver-se": 1433, "sqlserver-ex": 1433, "sqlserver-web": 1433}

func databasePort(resource model.Resource) int {
	if port, err := strconv.Atoi(resource.Attributes[model.AttrPort]); err == nil {
		return port
	}
	if port, ok := enginePorts[resource.Attributes[model.AttrEngine]]; ok {
		return port
	}
	return 5432
}

// network is what a path is judged against: the view's security groups,
// route tables, network ACLs, target groups and interfaces.
type network struct {
	view   issues.View
	groups map[string]issues.SecurityGroup
	// prefixLists are the managed prefix lists the groups refer to, by ARN.
	prefixLists map[string]model.Resource
	targets     map[string]model.Resource
	interfaces  map[string][]model.Resource
	instances   map[string]model.Resource
	// listGaps are why the prefix list reads failed, by Region and
	// operation.
	listGaps map[string]model.GapReason
}

func newNetwork(view issues.View) network {
	n := network{view: view, groups: map[string]issues.SecurityGroup{}, targets: map[string]model.Resource{}, interfaces: map[string][]model.Resource{},
		instances: map[string]model.Resource{}, prefixLists: map[string]model.Resource{}, listGaps: map[string]model.GapReason{}}
	for _, gap := range view.Gaps() {
		if gap.Operation == "DescribeManagedPrefixLists" || gap.Operation == "GetManagedPrefixListEntries" {
			n.listGaps[gap.Region+"\x00"+gap.Operation] = gap.Reason
		}
	}
	for _, group := range view.SecurityGroups() {
		n.groups[group.ARN] = group
	}
	for _, resource := range view.Resources() {
		switch {
		case resource.Type == "target-group":
			n.targets[resource.ARN] = resource
		case resource.Type == "prefix-list":
			n.prefixLists[resource.ARN] = resource
		case resource.Service == inputEC2 && resource.Type == "instance":
			n.instances[resource.ARN] = resource
		case resource.Type == "network-interface":
			if owner := attachedInstance(resource); owner != "" {
				n.interfaces[owner] = append(n.interfaces[owner], resource)
			}
		}
	}
	return n
}

// route is whether a subnet's route table sends the family's traffic to
// an internet gateway: the default route (0.0.0.0/0 or ::/0), active, to
// an igw. A blackhole is no route; a narrower route to a gateway reaches
// only part of the internet, so the link is assumed.
func (n network) route(vpc, subnet string, f family) link {
	table, ok := n.view.RouteTableFor(vpc, subnet)
	if !ok {
		return link{proof: proofAssumed, text: "Route table of subnet " + subnet, reason: "not read", source: inputVPC}
	}
	state := table.IPv4
	if f == ipv4 && state == "" && table.InternetGateway {
		state = "yes"
	}
	if f == ipv6 {
		state = table.IPv6
	}
	which := "explicit"
	if !slices.Contains(table.Subnets, subnet) {
		which = "main"
	}
	switch state {
	case "yes":
		return link{proof: proofProven, text: "Subnet " + subnet + " routes " + f.world() + " to an internet gateway (" + which + " table " +
			lastPart(table.ARN, "/") + ")", source: inputVPC}
	case "partial":
		return link{proof: proofAssumed, text: "Subnet " + subnet + " routes part of the internet to an internet gateway (" + which + " table " +
			lastPart(table.ARN, "/") + ")", reason: "only a narrower route than " + f.world() + " goes to the gateway", source: inputVPC}
	}
	return link{proof: proofNone}
}

// ephemeralPorts are the client ports a reply leaves through: Linux and
// Windows ranges.
var ephemeralPorts = []int{32768, 49152, 60999, 65535}

// aclDecides walks a network ACL's entries for one direction in rule
// order and returns whether traffic from (or to) anywhere on port is
// allowed. Only entries for the whole internet decide: a narrower deny
// leaves the rest of the internet in, a narrower allow lets in only part
// of it. An entry of every protocol covers every port. No match is the
// implicit deny.
func aclDecides(entries []model.PortRule, egress bool, port int, world string) bool {
	sorted := slices.Clone(entries)
	sort.SliceStable(sorted, func(left, right int) bool { return sorted[left].Number < sorted[right].Number })
	for _, entry := range sorted {
		if entry.Egress != egress || entry.CIDR != world || !entry.Covers(port) {
			continue
		}
		return !entry.Deny
	}
	return false
}

// acl is whether a subnet's network ACL lets the port in from anywhere and
// replies out on the client's ports.
func (n network) acl(vpc, subnet string, port int, f family) link {
	acl, ok := n.view.NetworkACLFor(vpc, subnet)
	if !ok {
		return link{proof: proofAssumed, text: "Network ACL of subnet " + subnet, reason: "not read", source: inputNetworkACLs}
	}
	out := false
	for _, ephemeral := range ephemeralPorts {
		out = out || aclDecides(acl.Entries, true, ephemeral, f.world())
	}
	if !aclDecides(acl.Entries, false, port, f.world()) || !out {
		if !acl.Complete {
			return link{proof: proofAssumed, text: "Network ACL " + lastPart(acl.ARN, "/"), reason: "not every entry was read", source: inputNetworkACLs}
		}
		return link{proof: proofNone}
	}
	return link{proof: proofProven, text: "Network ACL " + lastPart(acl.ARN, "/") + " allows port " + strconv.Itoa(port) + " in and replies out", source: inputNetworkACLs}
}

// groupRules is how security groups let a port in from the internet: the
// strongest rule and the group that holds it. wide picks the rules that
// open every port (only they) or the ones that don't. A rule whose source
// is another security group admits only that group's members, never the
// internet; a rule of every protocol from anywhere opens every port, as
// proven as a port rule. A group whose rules were cut at model.MaxPortRules
// may hold an opening that was not read: it makes the wide link assumed.
func (n network) groupRules(groups []string, port int, f family, wide bool) link {
	best := link{proof: proofNone}
	for _, arn := range groups {
		group, ok := n.groups[arn]
		if !ok {
			continue
		}
		id := lastPart(arn, "/")
		for _, rule := range group.Rules {
			if rule.Egress || rule.AllPorts() != wide || !rule.Covers(port) {
				continue
			}
			var found link
			switch {
			case rule.CIDR == f.world():
				found = link{proof: proofProven, text: "Security group " + id + " allows " + portWords(rule) + " from " + f.world(), source: inputVPC}
			case rule.PrefixList != "":
				found = n.prefixListLink(arn, rule, f)
				if found.proof == proofNone {
					continue
				}
				found.text = "Security group " + id + " allows " + portWords(rule) + " from " + found.text
			default:
				continue
			}
			if found.proof > best.proof {
				kept := rule
				found.rule, found.group = &kept, id
				best = found
			}
		}
		if wide && !group.Complete && best.proof < proofAssumed {
			best = link{proof: proofAssumed, text: "Security group " + id + " has more rules than were read", reason: "not every rule was read",
				source: inputVPC, group: id}
		}
	}
	return best
}

// prefixListLink is how a prefix list a group's rule names lets the
// internet in: proven when the list is customer-managed and holds the
// family's world range, no link when its entries were read and do not,
// and assumed when it is AWS-managed or its entries could not be read. A
// read that was refused says which permission to add; one that failed for
// another reason (throttled, timed out) names that cause; neither reads as
// closed.
func (n network) prefixListLink(groupARN string, rule model.PortRule, f family) link {
	id := rule.PrefixList
	list, ok := n.prefixLists[prefixListARN(groupARN, id)]
	notRead := ""
	if ok {
		notRead = list.Attributes[model.AttrNotRead]
	}
	switch {
	case !ok:
		return link{proof: proofAssumed, text: "prefix list " + id, reason: "prefix list entries are not read", source: inputVPC}
	case strings.Contains(notRead, "DescribeManagedPrefixLists"):
		return link{proof: proofAssumed, text: "prefix list " + id, reason: n.listReadCause(list.Region, "DescribeManagedPrefixLists"), source: inputVPC}
	case list.Attributes[model.AttrManagedBy] == "aws":
		return link{proof: proofAssumed, text: "AWS-managed prefix list " + id, reason: "AWS manages its entries", source: inputVPC}
	case strings.Contains(notRead, "GetManagedPrefixListEntries"):
		return link{proof: proofAssumed, text: "prefix list " + id, reason: n.listReadCause(list.Region, "GetManagedPrefixListEntries"), source: inputVPC}
	case list.Attributes[model.AttrOpenTo] == "":
		return link{proof: proofAssumed, text: "prefix list " + id, reason: "prefix list entries are not read", source: inputVPC}
	case slices.Contains(strings.Split(list.Attributes[model.AttrOpenTo], ","), f.world()):
		return link{proof: proofProven, text: "prefix list " + id + ", which holds " + f.world(), source: inputVPC}
	}
	return link{proof: proofNone}
}

// listReadCause is why a prefix list read in region failed: a refusal
// names the permission to add, anything else its own cause.
func (n network) listReadCause(region, operation string) string {
	switch n.listGaps[region+"\x00"+operation] {
	case model.GapDenied:
		return "not assessed, add ec2:" + operation
	case model.GapThrottled:
		return "prefix list not read (throttled), read again on the next run"
	}
	return "prefix list not read (the read failed), read again on the next run"
}

// prefixListARN is the ARN a prefix list is recorded under: in the
// security group's account and Region.
func prefixListARN(groupARN, id string) string {
	return groupARN[:strings.LastIndex(groupARN, ":")+1] + "prefix-list/" + id
}

func portWords(rule model.PortRule) string {
	switch {
	case rule.Protocol == "all":
		return "every protocol and port"
	case rule.FromPort == rule.ToPort:
		return "port " + strconv.Itoa(rule.FromPort)
	case rule.AllPorts():
		return "every TCP port"
	}
	return "ports " + strconv.Itoa(rule.FromPort) + "-" + strconv.Itoa(rule.ToPort)
}

// targetsLink is, for a load balancer with no security group, how its
// targets let a listener port's traffic in: the load balancer passes the
// client's address on, so each target's own groups and network ACL decide,
// on the port the target listens on. A target whose links were not read
// (an IP target, an instance whose interfaces were not read, a target
// group that was not read) leaves the link assumed.
func (n network) targetsLink(item candidate, port int, f family) link {
	best := link{proof: proofNone}
	unread := ""
	groups := item.forwards[port]
	if len(groups) == 0 {
		unread = "which target group the listener forwards to was not read"
	}
	for _, arn := range groups {
		group, ok := n.targets[arn]
		if !ok {
			unread = "target group " + lastPart(arn, "/") + " was not read"
			continue
		}
		ports := targetPorts(group.Attributes[model.AttrTargets])
		// A target missing from the listed ones takes its group's port.
		groupPort, err := strconv.Atoi(group.Attributes[model.AttrPort])
		if err != nil {
			groupPort = port
		}
		targets := 0
		for _, relation := range group.Relations {
			if relation.Type != model.RelationRoutesTo {
				continue
			}
			targets++
			if instance, known := n.instances[relation.Target]; known && stoppedStates[instance.State] {
				// A stopped target carries no traffic.
				continue
			}
			interfaces := n.interfaces[relation.Target]
			if !strings.Contains(relation.Target, ":instance/") || len(interfaces) == 0 {
				unread = "target " + lastPart(relation.Target, "/") + " has no interface read"
				continue
			}
			targetPort, ok := ports[lastPart(relation.Target, "/")]
			if !ok {
				targetPort = groupPort
			}
			for _, networkInterface := range interfaces {
				var groupsOf []string
				subnet := ""
				for _, relation := range networkInterface.Relations {
					switch relation.Type {
					case model.RelationSecurityGroup:
						groupsOf = append(groupsOf, relation.Target)
					case model.RelationInSubnet:
						subnet = subnetID(relation.Target)
					}
				}
				sg := n.groupRules(groupsOf, targetPort, f, false)
				if wide := n.groupRules(groupsOf, targetPort, f, true); wide.proof > sg.proof {
					sg = wide
				}
				if sg.proof == proofNone {
					continue
				}
				acl := n.acl(networkInterface.Attributes[model.AttrVPC], subnet, targetPort, f)
				through := min(sg.proof, acl.proof)
				if through > best.proof {
					best = link{proof: through, text: "Target " + lastPart(relation.Target, "/") + " (" + networkInterface.Name + "): " + sg.text,
						source: inputELB, rule: sg.rule, group: sg.group}
					if through != proofProven {
						best.reason = sg.reason + acl.reason
					}
				}
			}
		}
		if targets == 0 {
			unread = "target group " + lastPart(arn, "/") + " lists no target read"
		}
	}
	if unread != "" && best.proof < proofProven {
		return link{proof: proofAssumed, text: "No security group on the load balancer; what its targets let in", reason: unread, source: inputELB}
	}
	return best
}

// targetPorts maps each listed target of a target group to its port.
func targetPorts(listed string) map[string]int {
	out := map[string]int{}
	for _, entry := range strings.Split(listed, "; ") {
		fields := strings.Fields(entry)
		if len(fields) == 0 {
			continue
		}
		id, port, ok := strings.Cut(fields[0], ":")
		if number, err := strconv.Atoi(port); ok && err == nil {
			out[id] = number
		}
	}
	return out
}

// path is one judged path to a port.
type path struct {
	proof  proof
	family family
	links  []link
	opened link
	// reached, on a rule that opens every port, are the sensitive ports
	// whose path is shown as well as this one: they set its severity.
	reached []int
}

// judge follows the path from the internet to one port in one family:
// the address, the subnet's route and network ACL, then the security
// groups (or a load balancer's targets). The weakest link decides.
func (n network) judge(item candidate, port int, f family, wide bool) path {
	address, ok := item.address[f]
	if !ok {
		return path{}
	}
	var sg link
	switch {
	case item.noGroups && wide:
		return path{}
	case item.noGroups:
		sg = n.targetsLink(item, port, f)
	default:
		sg = n.groupRules(item.groups, port, f, wide)
	}
	if sg.proof == proofNone {
		return path{}
	}
	// The subnet links: a load balancer has a node in each of its subnets,
	// so one passing is enough; a database sits in one subnet of its group
	// and which one is not read, so the path is proven only when all pass.
	var subnetLinks []link
	subnetProof := proofNone
	if len(item.subnets) == 0 {
		subnetLinks = []link{{proof: proofAssumed, text: "Subnet", reason: "not read", source: item.resource.Service}}
		subnetProof = proofAssumed
	}
	passing, failing := 0, 0
	for _, subnet := range item.subnets {
		route := n.route(item.vpc, subnet, f)
		through := route.proof
		links := []link{route}
		if route.proof != proofNone {
			acl := n.acl(item.vpc, subnet, port, f)
			links = append(links, acl)
			through = min(through, acl.proof)
		}
		if through == proofNone {
			failing++
			continue
		}
		passing++
		if item.anySubnet || len(item.subnets) == 1 {
			if through > subnetProof {
				subnetProof, subnetLinks = through, links
			}
			continue
		}
		if passing == 1 {
			subnetProof = through
		} else {
			subnetProof = min(subnetProof, through)
		}
		subnetLinks = append(subnetLinks, links...)
	}
	if !item.anySubnet && passing > 0 && failing > 0 {
		subnetProof = min(subnetProof, proofAssumed)
		subnetLinks = append(subnetLinks, link{proof: proofAssumed, text: strconv.Itoa(failing) + " of its " + strconv.Itoa(len(item.subnets)) +
			" subnets have no internet path", reason: "which subnet holds it is not read", source: item.resource.Service})
	}
	if subnetProof == proofNone {
		return path{}
	}
	links := append([]link{address}, subnetLinks...)
	links = append(links, sg)
	return path{proof: min(address.proof, subnetProof, sg.proof), family: f, links: links, opened: sg}
}

// best is the strongest path to a port over both families.
func (n network) best(item candidate, port int, wide bool) path {
	best := path{}
	for _, f := range []family{ipv4, ipv6} {
		if found := n.judge(item, port, f, wide); found.proof > best.proof {
			best = found
		}
	}
	return best
}

type internetPath struct{}

func (internetPath) ID() string        { return "internet-path-sensitive-port" }
func (internetPath) Kind() issues.Kind { return issues.KindSecurity }
func (internetPath) Inputs() []issues.Input {
	return []issues.Input{{Service: inputEC2}, {Service: inputVPC}, {Service: inputRDS}, {Service: inputELB},
		{Service: inputNetworkACLs}, {Service: inputListeners}}
}

// Evaluate finds internet paths to sensitive ports on network interfaces
// (an instance's among them), databases and internet-facing load
// balancers. A proven path to a data store or an admin API is critical,
// to remote login high; a path not fully proven is medium. A rule that
// opens every port gives one finding for all of them; a port also opened
// on its own is judged on its own only when that path is better shown.
func (rule internetPath) Evaluate(view issues.View) []issues.Finding {
	net := newNetwork(view)
	var out []issues.Finding
	groupPaths := map[string]*groupPath{}
	var keys []string
	for _, item := range candidates(view) {
		if item.what != "instance" && item.what != "network interface" {
			for _, opened := range judgePorts(net, item) {
				out = append(out, rule.finding(item, opened.port, opened.path))
			}
			continue
		}
		// An instance's interface churns with the instance (a node group
		// replaces its nodes daily); the security group whose rule lets
		// the internet in does not, and is where the fix is made. Each
		// admitting group owns its issue, over every interface it opens.
		for _, group := range item.groups {
			one := item
			one.groups = []string{group}
			for _, opened := range judgePorts(net, one) {
				key := group + "#port/" + opened.port
				held, ok := groupPaths[key]
				if !ok {
					held = &groupPath{group: group, port: opened.port, region: item.resource.Region}
					groupPaths[key] = held
					keys = append(keys, key)
				}
				held.labels = append(held.labels, item.what+" "+item.label)
				held.hold(item, opened.path)
			}
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		out = append(out, rule.groupFinding(groupPaths[key]))
	}
	return out
}

// openedPort is one port, or "all", a candidate's path reaches.
type openedPort struct {
	port string
	path path
}

// judgePorts lists the ports the internet reaches on a candidate: one
// "all" for a rule that opens every port, and a port on its own only when
// its path is better shown than that. The other links (a network ACL) may
// let only some ports through the rule that opens every port: the "all"
// path keeps the ports that get through as well as its best one does,
// which grade it.
func judgePorts(net network, item candidate) []openedPort {
	var out []openedPort
	ports := item.ports
	var wide path
	if ports == nil {
		ports = sensitivePorts()
		var reached []int
		for _, port := range ports {
			found := net.best(item, port, true)
			switch {
			case found.proof > wide.proof:
				wide, reached = found, []int{port}
			case found.proof != proofNone && found.proof == wide.proof:
				reached = append(reached, port)
			}
		}
		if wide.proof != proofNone {
			wide.reached = reached
			out = append(out, openedPort{port: "all", path: wide})
		}
	}
	for _, port := range ports {
		found := net.best(item, port, false)
		if item.ports != nil {
			// A database's or a listener's port: any rule counts.
			if all := net.best(item, port, true); all.proof > found.proof {
				found = all
			}
		}
		if found.proof == proofNone || found.proof <= wide.proof {
			continue
		}
		out = append(out, openedPort{port: strconv.Itoa(port), path: found})
	}
	return out
}

// groupPath is what one security group lets the internet reach on one
// port: the best-shown path, from the interface it was found on, every
// interface reachable through it and, for every port, the sensitive ports
// reached at that proof on any of them.
type groupPath struct {
	group, port, region string
	best                path
	item                candidate
	labels              []string
	reached             []int
}

// hold keeps a path found on one interface: a better-shown path replaces
// the held one, and a path shown as well adds the ports it reaches, its
// evidence taking over when those grade it higher.
func (held *groupPath) hold(item candidate, found path) {
	switch {
	case found.proof > held.best.proof:
		held.best, held.item, held.reached = found, item, slices.Clone(found.reached)
	case found.proof == held.best.proof:
		if portSeverity(found.reached).Rank() > portSeverity(held.reached).Rank() {
			held.best, held.item = found, item
		}
		for _, port := range found.reached {
			if !slices.Contains(held.reached, port) {
				held.reached = append(held.reached, port)
			}
		}
	}
}

// portSeverity is the severity of a proven path to the ports: critical
// when any is a data store or an admin API, high when all are remote
// login.
func portSeverity(ports []int) issues.Severity {
	for _, port := range ports {
		if !slices.Contains(loginPorts, port) {
			return issues.SeverityCritical
		}
	}
	return issues.SeverityHigh
}

// maxReachableListed bounds the interfaces a group's issue names.
const maxReachableListed = 10

// groupFinding is a security group's issue: proven when any interface has
// a proven path through it, its severity the port's at that proof; the
// evidence is the best-shown path and the interfaces it reaches, and the
// material never names an interface, so node churn changes nothing.
func (rule internetPath) groupFinding(held *groupPath) issues.Finding {
	best := held.best
	best.reached = held.reached
	finding := rule.finding(held.item, held.port, best)
	where := "port " + held.port
	if held.port == "all" {
		where = "every port"
	}
	finding.Owner = held.group + "#port/" + held.port
	finding.Region = held.region
	finding.Title = "Internet path to " + where + " through security group " + lastPart(held.group, "/")
	if held.best.proof != proofProven {
		finding.Title += " (not fully proven)"
	}
	labels := slices.Compact(slices.Sorted(slices.Values(held.labels)))
	listed := labels[:min(len(labels), maxReachableListed)]
	text := "Reachable on " + strings.Join(listed, ", ")
	if more := len(labels) - len(listed); more > 0 {
		text += " " + andMore(more, "interface")
	}
	finding.Evidence = append(finding.Evidence, issues.Evidence{Text: text, Status: issues.EvidenceProven, Source: inputVPC})
	return finding
}

// revokeJSON is the --ip-permissions value that removes rule, in the
// family it opens to.
func revokeJSON(rule model.PortRule, f family) string {
	protocol := rule.Protocol
	ports := ""
	if protocol == "all" {
		protocol = "-1"
	} else if rule.FromPort >= 0 {
		ports = `,"FromPort":` + strconv.Itoa(rule.FromPort) + `,"ToPort":` + strconv.Itoa(rule.ToPort)
	}
	ranges := `"IpRanges":[{"CidrIp":"0.0.0.0/0"}]`
	if f == ipv6 {
		ranges = `"Ipv6Ranges":[{"CidrIpv6":"::/0"}]`
	}
	return `[{"IpProtocol":"` + protocol + `"` + ports + `,` + ranges + `}]`
}

func (internetPath) finding(item candidate, port string, found path) issues.Finding {
	resource := item.resource
	severity := issues.SeverityMedium
	if found.proof == proofProven {
		severity = issues.SeverityCritical
		if number, err := strconv.Atoi(port); err == nil && slices.Contains(loginPorts, number) && item.what != "database" {
			severity = issues.SeverityHigh
		}
		if port == "all" {
			// Every port is open in the group, but the other links may let
			// only remote login through.
			severity = portSeverity(found.reached)
		}
	}
	where := "port " + port
	if port == "all" {
		where = "every port"
	}
	title := "Internet path to " + where + " on " + item.what + " " + item.label
	if found.proof != proofProven {
		title += " (not fully proven)"
	}
	evidence := make([]issues.Evidence, 0, len(found.links)+1)
	for _, step := range found.links {
		evidence = append(evidence, step.evidence())
	}
	if port == "all" && len(found.reached) > 0 {
		evidence = append(evidence, reachedEvidence(found))
	}
	var steps []issues.Step
	opened := found.opened
	switch {
	case item.what == "database":
		steps = append(steps, issues.CommandStep("Turn off public access to the database", "RDS › Databases › "+resource.Name+" › Modify › Connectivity",
			"aws rds modify-db-instance --db-instance-identifier {} --no-publicly-accessible --apply-immediately --region {}", resource.Name, resource.Region))
	case opened.rule != nil && opened.rule.CIDR != "":
		steps = append(steps, issues.CommandStep("Remove the rule that opens "+where+" to the internet", "EC2 › Security groups › "+opened.group+" › Inbound rules",
			"aws ec2 revoke-security-group-ingress --group-id {} --ip-permissions {} --region {}", opened.group, revokeJSON(*opened.rule, found.family), resource.Region))
	case opened.group != "":
		steps = append(steps, issues.Step{Text: "Narrow the inbound rules that let the internet in", Console: "EC2 › Security groups › " + opened.group + " › Inbound rules"})
	default:
		steps = append(steps, issues.Step{Text: "Remove the listener on " + where + ", or limit who may reach it", Console: "EC2 › Load balancers › " + resource.Name + " › Listeners"})
	}
	return issues.Finding{
		Owner: resource.ARN + "#port/" + port, Region: resource.Region, Severity: severity, Title: title, Evidence: evidence, Steps: steps,
		// The port only: proof and family vary with which interface is
		// read first, and a proof that rises raises the severity, which
		// reopens a rejected issue on its own.
		Material: issues.Material{"port": port},
	}
}

// maxPortsListed bounds the sensitive ports an "every port" issue names.
const maxPortsListed = 5

// reachedEvidence names the sensitive ports an "every port" path reaches,
// in port order.
func reachedEvidence(found path) issues.Evidence {
	ports := slices.Sorted(slices.Values(found.reached))
	words := make([]string, 0, min(len(ports), maxPortsListed))
	for _, port := range ports[:min(len(ports), maxPortsListed)] {
		words = append(words, strconv.Itoa(port))
	}
	text := "Sensitive ports reachable through every link: " + strings.Join(words, ", ")
	status, reason := issues.EvidenceProven, ""
	if found.proof != proofProven {
		text = "Sensitive ports the internet may reach: " + strings.Join(words, ", ")
		status, reason = issues.EvidenceAssumed, "not every link is proven"
	}
	if more := len(ports) - len(words); more > 0 {
		text += " " + andMore(more, "port")
	}
	return issues.Evidence{Text: text, Status: status, Reason: reason, Source: inputVPC}
}

// ---- EKS endpoint ----

type clusterEndpointPublic struct{}

func (clusterEndpointPublic) ID() string             { return "eks-endpoint-public" }
func (clusterEndpointPublic) Kind() issues.Kind      { return issues.KindSecurity }
func (clusterEndpointPublic) Inputs() []issues.Input { return []issues.Input{{Service: inputEKS}} }

// Evaluate finds EKS clusters whose API endpoint accepts connections from
// the whole internet: medium, since what the cluster's own access settings
// allow is not read here. An endpoint that is private, or public only to
// named ranges, is not an issue.
func (clusterEndpointPublic) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, cluster := range view.Resources() {
		if cluster.Service != inputEKS || cluster.Type != "cluster" || cluster.Attributes[model.AttrEndpointPublic] != "yes" {
			continue
		}
		ranges := cluster.Attributes[model.AttrPublicCIDRs]
		if ranges == "" {
			// AWS reads an endpoint opened with no ranges as open to all.
			ranges = "0.0.0.0/0"
		}
		if !slices.Contains(strings.Split(ranges, ","), "0.0.0.0/0") {
			continue
		}
		out = append(out, issues.Finding{
			Owner: cluster.ARN, Region: cluster.Region, Severity: issues.SeverityMedium,
			Title: "Cluster " + cluster.Name + " API endpoint accepts connections from the whole internet",
			Evidence: []issues.Evidence{
				{Text: "Public endpoint access is on", Status: issues.EvidenceProven, Source: inputEKS},
				{Text: "Public access ranges: " + ranges, Status: issues.EvidenceProven, Source: inputEKS},
			},
			Steps: []issues.Step{issues.CommandStep("Limit the API endpoint to your networks, or make it private",
				"EKS › Clusters › "+cluster.Name+" › Networking › Manage endpoint access",
				"aws eks update-cluster-config --name {} --region {} --resources-vpc-config endpointPublicAccess=false,endpointPrivateAccess=true",
				cluster.Name, cluster.Region)},
			Material: issues.Material{"endpoint": "public", "ranges": ranges},
		})
	}
	return out
}

// ---- public bucket ----

type publicBucket struct{}

func (publicBucket) ID() string             { return "public-bucket" }
func (publicBucket) Kind() issues.Kind      { return issues.KindSecurity }
func (publicBucket) Inputs() []issues.Input { return []issues.Input{{Service: inputS3}} }

// Evaluate finds buckets AWS counts as public: a policy GetBucketPolicyStatus
// calls public while neither the bucket's nor the account's settings
// restrict public buckets, or an ACL grant to everyone or every AWS
// account while neither ignores public ACLs. Our own reading of a policy
// is never the verdict, so conditions AWS judges (an endpoint, an
// organization, CloudFront) are AWS's call. A website bucket is low only
// when its public access is exactly s3:GetObject through the policy and no
// ACL grants anyone (an ACL READ lists the bucket); any other public
// bucket is high.
func (publicBucket) Evaluate(view issues.View) []issues.Finding {
	anyoneActions := map[string]string{}
	for _, entry := range view.PolicyEntries() {
		anyoneActions[entry.Attributes[model.AttrSubject]] = entry.Attributes[model.AttrAnyoneActions]
	}
	var out []issues.Finding
	for _, bucket := range view.Resources() {
		if bucket.Service != inputS3 || bucket.Type != "bucket" {
			continue
		}
		bucketBlock, accountBlock := bucket.Attributes[model.AttrBucketBlock], bucket.Attributes[model.AttrAccountBlock]
		if bucketBlock == "" || accountBlock == "" {
			// Not read: the unit's gap leaves the rule not assessed.
			continue
		}
		on := func(setting string) bool {
			return slices.Contains(strings.Split(bucketBlock, ","), setting) || slices.Contains(strings.Split(accountBlock, ","), setting)
		}
		var by []string
		evidence := []issues.Evidence{{Text: "Block Public Access on the bucket: " + bucketBlock + "; on the account: " + accountBlock,
			Status: issues.EvidenceProven, Source: inputS3}}
		if bucket.Attributes[model.AttrPolicyPublic] == "yes" && !on("RestrictPublicBuckets") {
			by = append(by, "policy")
			evidence = append(evidence, issues.Evidence{Text: "AWS reads the bucket policy as public", Status: issues.EvidenceProven, Source: inputS3})
		}
		grants := bucket.Attributes[model.AttrPublicGrants]
		if grants != "" && grants != "none" && !on("IgnorePublicAcls") {
			by = append(by, "acl")
			evidence = append(evidence, issues.Evidence{Text: "The ACL grants " + grants, Status: issues.EvidenceProven, Source: inputS3})
		}
		if len(by) == 0 {
			continue
		}
		website := bucket.Attributes[model.AttrWebsite] == "yes"
		severity, title := issues.SeverityHigh, "Bucket "+bucket.Name+" is public"
		if website && slices.Equal(by, []string{"policy"}) && anyoneActions[bucket.ARN] == "s3:getobject" {
			severity, title = issues.SeverityLow, "Bucket "+bucket.Name+" is a public website"
			evidence = append(evidence, issues.Evidence{Text: "It hosts a static website and its policy lets anyone only s3:GetObject", Status: issues.EvidenceProven, Source: inputS3})
		}
		out = append(out, issues.Finding{
			Owner: bucket.ARN, Region: bucket.Region, Severity: severity, Title: title, Evidence: evidence,
			Steps: []issues.Step{issues.CommandStep("Block public access to the bucket", "S3 › Buckets › "+bucket.Name+" › Permissions › Block public access",
				"aws s3api put-public-access-block --bucket {} --public-access-block-configuration BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true",
				bucket.Name)},
			Material: issues.Material{"public_by": strings.Join(by, ","), "grants": grants, "website": strconv.FormatBool(website)},
		})
	}
	return out
}

// ---- function URL with no authentication ----

type functionURLOpen struct{}

func (functionURLOpen) ID() string             { return "function-url-no-auth" }
func (functionURLOpen) Kind() issues.Kind      { return issues.KindSecurity }
func (functionURLOpen) Inputs() []issues.Input { return []issues.Input{{Service: inputFunctionURLs}} }

// Evaluate finds functions with a URL anyone can call without
// authentication (auth type NONE): medium in this wave, since what the
// function does with the call is not read. AWS_IAM is not an issue.
func (functionURLOpen) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, record := range view.Resources() {
		if record.Type != model.SettingType || record.Service != inputFunctionURLs || record.Attributes[model.AttrAuth] != "NONE" {
			continue
		}
		function, name, region := record.Attributes[model.AttrSubject], record.Name, record.Region
		urls := strings.Split(record.Attributes[model.AttrURLs], ",")
		if record.Attributes[model.AttrURLs] == "" {
			urls = []string{function}
		}
		sort.Strings(urls)
		var steps []issues.Step
		for _, url := range urls {
			// A URL on an alias or version is the function's ARN with a
			// qualifier after its name.
			if qualifier := strings.TrimPrefix(url, function+":"); qualifier != url && qualifier != "" {
				steps = append(steps, issues.CommandStep("Require IAM authentication on the function URL of "+qualifier, "Lambda › Functions › "+name+" › Aliases › "+qualifier+" › Function URL",
					"aws lambda update-function-url-config --function-name {} --qualifier {} --auth-type AWS_IAM --region {}", name, qualifier, region))
				continue
			}
			steps = append(steps, issues.CommandStep("Require IAM authentication on the function URL", "Lambda › Functions › "+name+" › Configuration › Function URL",
				"aws lambda update-function-url-config --function-name {} --auth-type AWS_IAM --region {}", name, region))
		}
		firstPass, subjectAt, passStarted := firstPassOf(view, record)
		out = append(out, issues.Finding{
			FirstPass: firstPass, SubjectAt: subjectAt, PassStartedAt: passStarted,
			Owner: function, Region: region, Severity: issues.SeverityMedium,
			Title: "Function " + name + " has a URL anyone can call without authentication",
			Evidence: []issues.Evidence{{Text: "Function URL auth type is NONE", Status: issues.EvidenceProven, Source: inputFunctionURLs},
				{Text: "What the function does with an anonymous call is not read", Status: issues.EvidenceAssumed, Reason: "the function's code is never read", Source: inputFunctionURLs}},
			Steps:    steps,
			Material: issues.Material{"auth": "NONE", "urls": strings.Join(urls, ",")},
		})
	}
	return out
}

// ---- API with no authentication at the gateway ----

type apiOpen struct{}

func (apiOpen) ID() string             { return "api-no-auth" }
func (apiOpen) Kind() issues.Kind      { return issues.KindSecurity }
func (apiOpen) Inputs() []issues.Input { return []issues.Input{{Service: inputAPIAuth}} }

// Evaluate finds public APIs with routes that take calls with no
// authentication at the gateway: medium in this wave, one issue per API,
// with its routes as evidence (an API of a thousand open methods is one
// question, not a thousand). A private API, and routes with an
// authorizer, IAM or an API key, are not issues. Authentication may live
// in the backend, which is not read.
func (apiOpen) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, record := range view.Resources() {
		if record.Type != model.SettingType || record.Service != inputAPIAuth || record.Attributes[model.AttrAuth] != "none" ||
			record.Attributes[model.AttrEndpointType] == "PRIVATE" {
			continue
		}
		count, _ := strconv.Atoi(record.Attributes[model.AttrOpenRouteCount])
		listed := strings.Split(record.Attributes[model.AttrOpenRoutes], "; ")
		evidence := []issues.Evidence{{Text: "Endpoint type " + record.Attributes[model.AttrEndpointType], Status: issues.EvidenceProven, Source: inputAPIAuth}}
		for _, route := range listed {
			if route != "" {
				evidence = append(evidence, issues.Evidence{Text: route + ": no authorizer, IAM or API key", Status: issues.EvidenceProven, Source: inputAPIAuth})
			}
		}
		if more := count - len(listed); more > 0 {
			evidence = append(evidence, issues.Evidence{Text: andMore(more, "route"), Status: issues.EvidenceProven, Source: inputAPIAuth})
		}
		evidence = append(evidence, issues.Evidence{Text: "Authentication in the backend is not read", Status: issues.EvidenceAssumed,
			Reason: "only the gateway's settings are read", Source: inputAPIAuth})
		firstPass, subjectAt, passStarted := firstPassOf(view, record)
		out = append(out, issues.Finding{
			FirstPass: firstPass, SubjectAt: subjectAt, PassStartedAt: passStarted,
			Owner: record.Attributes[model.AttrSubject], Region: record.Region, Severity: issues.SeverityMedium,
			Title: "API " + record.Name + " takes calls with no authentication at the gateway", Evidence: evidence,
			Steps: []issues.Step{{Text: "Add an authorizer, IAM authorization or an API key to the open routes, or make the API private",
				Console: "API Gateway › APIs › " + record.Name + " › Authorization"}},
			Material: issues.Material{"auth": "none at the gateway", "endpoint": record.Attributes[model.AttrEndpointType]},
		})
	}
	return out
}

// firstPassOf says whether a record is the first answer of an item a
// capped read's first pass covers (its first-pass time is its check time),
// the item's own creation time when the read gives one, and when the pass
// began, from the read's first-pass record in the view.
func firstPassOf(view issues.View, record model.Resource) (bool, time.Time, time.Time) {
	value := record.Attributes[model.AttrFirstPass]
	created, _ := time.Parse(time.RFC3339, record.Attributes[model.AttrCreatedAt])
	if value == "" || value != record.Attributes[model.AttrCheckedAt] {
		return false, created, time.Time{}
	}
	// The item names the pass it belongs to; the read's first-pass record
	// answers for an item stored before items did.
	if at, err := time.Parse(time.RFC3339, record.Attributes[model.AttrPassStarted]); err == nil {
		return true, created, at
	}
	for _, marker := range view.Resources() {
		if marker.Type == model.SettingType && marker.Service == record.Service && marker.Region == record.Region &&
			marker.Attributes[model.AttrKind] == model.FirstPassKind {
			started, err := time.Parse(time.RFC3339, marker.Attributes[model.AttrPassStarted])
			if err != nil {
				return false, created, time.Time{}
			}
			return true, created, started
		}
	}
	return false, created, time.Time{}
}

// ---- public snapshot, image or repository ----

// Each kind of share is its own rule over its own read, so a capped read
// of one kind (thousands of database snapshots) leaves only its own issues
// unconfirmed: EBS snapshots and images, database snapshots and
// repositories open and resolve on their own.

type publicImage struct{}

func (publicImage) ID() string             { return "public-snapshot-image" }
func (publicImage) Kind() issues.Kind      { return issues.KindSecurity }
func (publicImage) Inputs() []issues.Input { return []issues.Input{{Service: inputPublicImages}} }

// Evaluate finds the account's EBS snapshots (high: their data) and
// machine images (medium) every AWS account may use. Sharing with named
// accounts is not an issue.
func (publicImage) Evaluate(view issues.View) []issues.Finding {
	return shareFindings(view, inputPublicImages)
}

type publicDBSnapshot struct{}

func (publicDBSnapshot) ID() string             { return "public-db-snapshot" }
func (publicDBSnapshot) Kind() issues.Kind      { return issues.KindSecurity }
func (publicDBSnapshot) Inputs() []issues.Input { return []issues.Input{{Service: inputDBSnapshots}} }

// Evaluate finds database and cluster snapshots every AWS account may
// restore: high, they hold the data.
func (publicDBSnapshot) Evaluate(view issues.View) []issues.Finding {
	return shareFindings(view, inputDBSnapshots)
}

// shareFindings reads the share records of one unit.
func shareFindings(view issues.View, service string) []issues.Finding {
	var out []issues.Finding
	for _, record := range view.Resources() {
		if record.Type != model.SettingType || record.Service != service || record.Attributes[model.AttrPublic] != "yes" {
			continue
		}
		owner, id, kind, region := record.Attributes[model.AttrSubject], record.Attributes[model.AttrID], record.Attributes[model.AttrKind], record.Region
		var severity issues.Severity
		var what string
		var step issues.Step
		switch kind {
		case "snapshot":
			severity, what = issues.SeverityHigh, "EBS snapshot"
			step = issues.CommandStep("Stop sharing the snapshot with everyone", "EC2 › Snapshots › "+id+" › Snapshot settings › Modify permissions",
				"aws ec2 modify-snapshot-attribute --snapshot-id {} --attribute createVolumePermission --operation-type remove --group-names all --region {}", id, region)
		case "image":
			severity, what = issues.SeverityMedium, "Machine image"
			step = issues.CommandStep("Stop sharing the image with everyone", "EC2 › AMIs › "+id+" › Edit AMI permissions",
				"aws ec2 modify-image-attribute --image-id {} --attribute launchPermission --operation-type remove --user-groups all --region {}", id, region)
		case "db-snapshot":
			severity, what = issues.SeverityHigh, "Database snapshot"
			step = issues.CommandStep("Stop sharing the snapshot with everyone", "RDS › Snapshots › "+id+" › Share snapshot",
				"aws rds modify-db-snapshot-attribute --db-snapshot-identifier {} --attribute-name restore --values-to-remove all --region {}", id, region)
		case "db-cluster-snapshot":
			severity, what = issues.SeverityHigh, "Database cluster snapshot"
			step = issues.CommandStep("Stop sharing the snapshot with everyone", "RDS › Snapshots › "+id+" › Share snapshot",
				"aws rds modify-db-cluster-snapshot-attribute --db-cluster-snapshot-identifier {} --attribute-name restore --values-to-remove all --region {}", id, region)
		default:
			continue
		}
		firstPass, subjectAt, passStarted := firstPassOf(view, record)
		out = append(out, issues.Finding{
			FirstPass: firstPass, SubjectAt: subjectAt, PassStartedAt: passStarted,
			Owner: owner, Region: region, Severity: severity, Title: what + " " + id + " is public",
			Evidence: []issues.Evidence{{Text: "Every AWS account may use it", Status: issues.EvidenceProven, Source: service,
				AsOf: checkedAt(record)}},
			Steps:    []issues.Step{step},
			Material: issues.Material{"public": "yes", "kind": kind},
		})
	}
	return out
}

// checkedAt is when a setting record's answer was read; zero when unknown.
func checkedAt(record model.Resource) time.Time {
	at, err := time.Parse(time.RFC3339, record.Attributes[model.AttrCheckedAt])
	if err != nil {
		return time.Time{}
	}
	return at
}

type publicRepository struct{}

func (publicRepository) ID() string             { return "public-repository" }
func (publicRepository) Kind() issues.Kind      { return issues.KindSecurity }
func (publicRepository) Inputs() []issues.Input { return []issues.Input{{Service: inputECR}} }

// Evaluate finds image repositories whose policy lets anyone pull, with no
// condition: medium. A grant a condition narrows is not an issue.
func (publicRepository) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, resource := range view.Resources() {
		if resource.Service != inputECR || resource.Type != "repository" || resource.Attributes[model.AttrPublic] != "yes" {
			continue
		}
		out = append(out, issues.Finding{
			Owner: resource.ARN, Region: resource.Region, Severity: issues.SeverityMedium, Title: "Repository " + resource.Name + " is public",
			Evidence: []issues.Evidence{{Text: "The repository policy lets anyone pull, with no condition", Status: issues.EvidenceProven, Source: inputECR}},
			Steps: []issues.Step{{Text: "Remove the policy statement that lets anyone pull",
				Console: "ECR › Private registry › Repositories › " + resource.Name + " › Permissions"}},
			Material: issues.Material{"public": "yes", "kind": "repository"},
		})
	}
	return out
}
