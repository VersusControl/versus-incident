package rules

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// ---- a network built in code ----

const (
	netVPC     = "vpc-0e0e0e0e"
	pubSubnet  = "subnet-0pub"
	privSubnet = "subnet-0priv"
	mainSubnet = "subnet-0main"
)

// pathInputs are the units the internet path rule reads.
var pathInputs = []string{inputEC2, inputVPC, inputRDS, inputELB, inputNetworkACLs, inputListeners}

func ec2ARN(kind, id string) string { return arnOf("ec2", kind+"/"+id) }

func world(protocol string, from, to int) model.PortRule {
	return model.PortRule{Protocol: protocol, FromPort: from, ToPort: to, CIDR: "0.0.0.0/0"}
}

func securityGroup(id string, rules ...model.PortRule) model.Resource {
	return resource(inputVPC, "security-group", ec2ARN("security-group", id), id, "",
		map[string]string{model.AttrID: id, model.AttrVPC: netVPC, model.AttrIngress: model.EncodePortRules(rules)})
}

func routeTable(id string, main, gateway bool, subnets ...string) model.Resource {
	ipv4 := "no"
	if gateway {
		ipv4 = "yes"
	}
	return routeTableFor(id, main, ipv4, "no", subnets...)
}

// routeTableFor is a route table whose IPv4 and IPv6 internet routes are
// "yes" (the default route to a gateway), "partial" (a narrower one) or
// "no".
func routeTableFor(id string, main bool, ipv4, ipv6 string, subnets ...string) model.Resource {
	attributes := map[string]string{model.AttrID: id, model.AttrVPC: netVPC, model.AttrIGWRoute: ipv4, model.AttrIGWRoute6: ipv6}
	if main {
		attributes[model.AttrDefault] = "yes"
	}
	var relations []model.Relation
	for _, subnet := range subnets {
		relations = append(relations, model.Relation{Type: model.RelationAttachedTo, Target: ec2ARN("subnet", subnet)})
	}
	return resource(inputVPC, "route-table", ec2ARN("route-table", id), id, "", attributes, relations...)
}

// openACL is a VPC's default network ACL as AWS creates it.
func openACL() []model.PortRule {
	return []model.PortRule{
		{Number: 100, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"},
		{Number: 101, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "::/0"},
		{Number: 32767, Deny: true, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"},
		{Egress: true, Number: 100, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"},
		{Egress: true, Number: 101, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "::/0"},
		{Egress: true, Number: 32767, Deny: true, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"},
	}
}

func networkACL(id string, isDefault bool, entries []model.PortRule, subnets ...string) model.Resource {
	attributes := map[string]string{model.AttrID: id, model.AttrVPC: netVPC, model.AttrEntries: model.EncodePortRules(entries)}
	if isDefault {
		attributes[model.AttrDefault] = "yes"
	}
	var relations []model.Relation
	for _, subnet := range subnets {
		relations = append(relations, model.Relation{Type: model.RelationAttachedTo, Target: ec2ARN("subnet", subnet)})
	}
	return model.Resource{ARN: ec2ARN("network-acl", id), Service: inputNetworkACLs, Type: "network-acl", Account: rulestest.Account,
		Region: testRegion, Name: id, Attributes: attributes, Relations: relations}
}

// host is the primary network interface (eni-<id>) of instance id, in
// subnet behind groups; public gives it a public IPv4 address (its own or
// an Elastic IP), v6 an IPv6 one.
func host(id, subnet string, public, v6 bool, groups ...string) model.Resource {
	return attachedInterface("eni-"+id, id, subnet, public, v6, groups...)
}

// attachedInterface is a network interface attached to instance (none for
// "").
func attachedInterface(eni, instance, subnet string, public, v6 bool, groups ...string) model.Resource {
	attributes := map[string]string{model.AttrID: eni, model.AttrVPC: netVPC, model.AttrInterfaceType: "interface"}
	if public {
		attributes[model.AttrPublicIP] = "yes"
	}
	if v6 {
		attributes[model.AttrIPv6] = "yes"
	}
	relations := []model.Relation{{Type: model.RelationInSubnet, Target: ec2ARN("subnet", subnet)}}
	if instance != "" {
		relations = append(relations, model.Relation{Type: model.RelationAttachedTo, Target: ec2ARN("instance", instance)})
	}
	for _, group := range groups {
		relations = append(relations, model.Relation{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", group)})
	}
	return resource(inputVPC, "network-interface", ec2ARN("network-interface", eni), eni, "in-use", attributes, relations...)
}

// instanceIn is an instance in a state.
func instanceIn(id, state string) model.Resource {
	return resource(inputEC2, "instance", ec2ARN("instance", id), id, state, map[string]string{model.AttrID: id, model.AttrVPC: netVPC})
}

// publicNet is a VPC with a public subnet (explicit table with a gateway
// route), a private subnet (explicit table without one), a subnet on the
// main table (with a gateway route) and the default network ACL.
func publicNet() []model.Resource {
	return []model.Resource{
		routeTable("rtb-pub", false, true, pubSubnet),
		routeTable("rtb-priv", false, false, privSubnet),
		routeTable("rtb-main", true, true),
		networkACL("acl-default", true, openACL()),
	}
}

// pathView is a view of publicNet plus resources, every input read.
func pathView(resources ...model.Resource) issues.ViewData {
	return viewOf(pathInputs, append(publicNet(), resources...))
}

func portOwner(arn, port string) string { return arn + "#port/" + port }

var bastion = ec2ARN("network-interface", "eni-i-0bastion")

// The internet path rule, over each form a path can take: a proven path is
// critical to a data store or admin API and high to remote login; a link
// that was not read or a rule form not followed to its end (prefix list,
// group reference, all-protocol rule, IPv6 routing) is medium and never
// critical; a network ACL deny, a private subnet, a missing public address
// or an internet-facing load balancer that listens on web ports only
// leaves no path.
func TestInternetPathForms(t *testing.T) {
	ssh := securityGroup("sg-ssh", world("tcp", 22, 22))
	denyACL := append([]model.PortRule{{Number: 50, Deny: true, Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "0.0.0.0/0"}}, openACL()...)
	noReplies := []model.PortRule{
		{Number: 100, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"},
		{Egress: true, Number: 100, Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "0.0.0.0/0"},
	}
	eip := resource(inputVPC, "network-interface", ec2ARN("network-interface", "eni-0eip"), "eni-0eip", "in-use",
		map[string]string{model.AttrVPC: netVPC, model.AttrPublicIP: "yes", model.AttrInterfaceType: "interface"},
		model.Relation{Type: model.RelationInSubnet, Target: ec2ARN("subnet", pubSubnet)},
		model.Relation{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", "sg-ssh")})
	natENI := eip
	natENI.ARN, natENI.Attributes = ec2ARN("network-interface", "eni-0nat"), map[string]string{model.AttrVPC: netVPC, model.AttrPublicIP: "yes", model.AttrInterfaceType: "nat_gateway"}
	elbENI := eip
	elbENI.ARN, elbENI.Attributes = ec2ARN("network-interface", "eni-0elb"), map[string]string{model.AttrVPC: netVPC, model.AttrPublicIP: "yes",
		model.AttrInterfaceType: "interface", model.AttrRequester: "amazon-elb"}
	pg := securityGroup("sg-pg", world("tcp", 5432, 5432))
	web443 := securityGroup("sg-443", world("tcp", 443, 443))

	webLB := arnOf("elasticloadbalancing", "loadbalancer/app/edge/0a0a")
	kafkaLB := arnOf("elasticloadbalancing", "loadbalancer/net/kafka/0b0b")
	internalLB := arnOf("elasticloadbalancing", "loadbalancer/net/inside/0c0c")
	loadBalancer := func(arn, scheme string, groups ...string) model.Resource {
		relations := []model.Relation{{Type: model.RelationInSubnet, Target: ec2ARN("subnet", pubSubnet)},
			{Type: model.RelationInSubnet, Target: ec2ARN("subnet", privSubnet)}}
		for _, group := range groups {
			relations = append(relations, model.Relation{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", group)})
		}
		return resource(inputELB, "load-balancer", arn, lastPart(arn, "/"), "active", map[string]string{model.AttrScheme: scheme, model.AttrVPC: netVPC}, relations...)
	}
	listener := func(balancer string, port int, groups ...string) model.Resource {
		record := model.Resource{ARN: balancer + "/listener/" + strconv.Itoa(port), Service: inputListeners, Type: model.SettingType, Account: rulestest.Account,
			Region: testRegion, Name: "TCP:" + strconv.Itoa(port), Attributes: map[string]string{model.AttrSubject: balancer, model.AttrPort: strconv.Itoa(port)}}
		if len(groups) > 0 {
			record.Attributes[model.AttrTargetGroups] = strings.Join(groups, ",")
		}
		return record
	}
	kafkaTargets := arnOf("elasticloadbalancing", "targetgroup/kafka/0d0d")
	targetGroup := func(targets ...string) model.Resource {
		var relations []model.Relation
		var listed []string
		for _, target := range targets {
			relations = append(relations, model.Relation{Type: model.RelationRoutesTo, Target: target})
			listed = append(listed, lastPart(target, "/")+":9092 healthy")
		}
		return resource(inputELB, "target-group", kafkaTargets, "kafka", "healthy", map[string]string{model.AttrTargets: strings.Join(listed, "; ")}, relations...)
	}
	broker := func(groups ...string) model.Resource {
		return attachedInterface("eni-broker", "i-0broker", privSubnet, false, false, groups...)
	}
	brokerInstance := ec2ARN("instance", "i-0broker")
	kafkaOpen := securityGroup("sg-kafka", world("tcp", 9092, 9092))
	kafkaVPC := securityGroup("sg-kafka", model.PortRule{Protocol: "tcp", FromPort: 9092, ToPort: 9092, CIDR: "10.0.0.0/16"})
	web := securityGroup("sg-web", world("tcp", 443, 443), world("tcp", 80, 80))

	database := func(id string, public bool, subnets ...string) model.Resource {
		attributes := map[string]string{model.AttrVPC: netVPC, model.AttrPublic: "no", model.AttrPort: "5432", model.AttrEngine: "postgres"}
		if public {
			attributes[model.AttrPublic] = "yes"
		}
		relations := []model.Relation{{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", "sg-db")}}
		for _, subnet := range subnets {
			relations = append(relations, model.Relation{Type: model.RelationInSubnet, Target: ec2ARN("subnet", subnet)})
		}
		return resource(inputRDS, "db-instance", arnOf("rds", "db:"+id), id, "available", attributes, relations...)
	}
	dbGroup := securityGroup("sg-db", world("tcp", 5432, 5432))
	ordersDB := arnOf("rds", "db:orders")

	// Dual-stack load balancers: the public subnet routes ::/0 to the
	// gateway too, unless v6Route is "no"; the private one routes nothing.
	dualLB := arnOf("elasticloadbalancing", "loadbalancer/app/dual/0e0e")
	dualStack := func(balancer model.Resource) model.Resource {
		balancer.Attributes[model.AttrIPv6] = "yes"
		return balancer
	}
	ipv6Only := func(balancer model.Resource) model.Resource {
		balancer = dualStack(balancer)
		balancer.Attributes[model.AttrPublicIP] = "no"
		return balancer
	}
	pgV4 := securityGroup("sg-pg4", world("tcp", 5432, 5432))
	v6View := func(v6Route string, resources ...model.Resource) issues.ViewData {
		return viewOf(pathInputs, append([]model.Resource{routeTableFor("rtb-dual", false, "yes", v6Route, pubSubnet),
			routeTable("rtb-priv", false, false, privSubnet), networkACL("acl-default", true, openACL())}, resources...))
	}
	pgV6 := securityGroup("sg-pg6", model.PortRule{Protocol: "tcp", FromPort: 5432, ToPort: 5432, CIDR: "::/0"})
	webV6 := securityGroup("sg-web6", model.PortRule{Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "::/0"})
	kafkaV6 := securityGroup("sg-kafka", model.PortRule{Protocol: "tcp", FromPort: 9092, ToPort: 9092, CIDR: "::/0"})

	noACLs := viewOf(pathInputs, []model.Resource{routeTable("rtb-pub", false, true, pubSubnet), host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh})
	noTables := viewOf(pathInputs, []model.Resource{networkACL("acl-default", true, openACL()), host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh})

	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "SSH open to the world on a public address", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh),
			Want:       []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "port 22"}},
			Assessment: issues.AssessComplete, Region: testRegion},
		{Name: "a data-store port open to the world on a public address",
			View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-pg"), securityGroup("sg-pg", world("tcp", 5432, 5432))),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-pg"), "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a prefix list is not followed", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-pl"),
			securityGroup("sg-pl", model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, PrefixList: "pl-0corp"})),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-pl"), "22"), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "not fully proven"}}},
		{Name: "a group reference is no internet source", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-ref"),
			securityGroup("sg-ref", model.PortRule{Protocol: "tcp", FromPort: 5432, ToPort: 5432, Group: "sg-0app"}))},
		{Name: "an all-protocol rule from anywhere is one proven finding", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-all"),
			securityGroup("sg-all", world("all", -1, -1))),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-all"), "all"), Severity: issues.SeverityCritical, Region: testRegion, TitleHas: "every port"}}},
		{Name: "an all-protocol rule from ::/0 on an IPv4-only host", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-all6"),
			securityGroup("sg-all6", model.PortRule{Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "::/0"}))},
		{Name: "every TCP port open is one critical finding", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-tcp"),
			securityGroup("sg-tcp", world("tcp", 0, 65535))),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-tcp"), "all"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "two groups that open the same host each own their issue", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-all", "sg-ssh"),
			securityGroup("sg-all", world("all", -1, -1)), ssh),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-all"), "all"), Severity: issues.SeverityCritical, Region: testRegion},
				{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a port open on its own is judged on its own when better shown", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-pl", "sg-ssh"),
			securityGroup("sg-pl", model.PortRule{Protocol: "all", FromPort: -1, ToPort: -1, PrefixList: "pl-0corp"}), ssh),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-pl"), "all"), Severity: issues.SeverityMedium, Region: testRegion},
				{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a network ACL that allows every protocol lets the port through", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh,
			networkACL("acl-all", false, []model.PortRule{{Number: 100, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"},
				{Egress: true, Number: 100, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"}}, pubSubnet)),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "IPv6 ::/0 on an IPv6 address with ::/0 to a gateway", View: viewOf(pathInputs, []model.Resource{routeTableFor("rtb-v6", false, "no", "yes", pubSubnet),
			networkACL("acl-default", true, openACL()), host("i-0bastion", pubSubnet, false, true, "sg-v6"),
			securityGroup("sg-v6", model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "::/0"})}),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-v6"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "IPv6 ::/0 on an IPv6 address with no IPv6 internet route", View: pathView(host("i-0bastion", pubSubnet, false, true, "sg-v6"),
			securityGroup("sg-v6", model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "::/0"}))},
		{Name: "a blackhole or missing default route is no internet route", View: viewOf(pathInputs, []model.Resource{routeTableFor("rtb-hole", false, "no", "no", pubSubnet),
			networkACL("acl-default", true, openACL()), host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh})},
		{Name: "only a narrower route goes to a gateway", View: viewOf(pathInputs, []model.Resource{routeTableFor("rtb-narrow", false, "partial", "no", pubSubnet),
			networkACL("acl-default", true, openACL()), host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh}),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "not fully proven"}}},
		{Name: "a group cut at its rule limit may hold an opening", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-big"), bigGroup()),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-big"), "all"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "IPv6 ::/0 with only an IPv4 address", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-v6"),
			securityGroup("sg-v6", model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "::/0"}))},
		{Name: "a network ACL denies the port", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh,
			networkACL("acl-strict", false, denyACL, pubSubnet))},
		{Name: "a network ACL lets no reply out", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh,
			networkACL("acl-strict", false, noReplies, pubSubnet))},
		{Name: "network ACLs not read for the VPC", View: noACLs,
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "the implicit main table routes to a gateway", View: pathView(host("i-0bastion", mainSubnet, true, false, "sg-ssh"), ssh),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "route tables not read", View: noTables,
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "a private subnet", View: pathView(host("i-0bastion", privSubnet, true, false, "sg-ssh"), ssh)},
		{Name: "a group open to the world on a host with no public address", View: pathView(host("i-0bastion", pubSubnet, false, false, "sg-ssh"), ssh)},
		{Name: "a narrower range", View: pathView(host("i-0bastion", pubSubnet, true, false, "sg-vpn"),
			securityGroup("sg-vpn", model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "10.0.0.0/8"}))},
		{Name: "an Elastic IP on a network interface", View: pathView(eip, ssh),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a NAT gateway's and a load balancer's interfaces", View: pathView(natENI, elbENI, ssh)},
		{Name: "an Elastic IP on eth1 with 5432 open", View: pathView(host("i-0db", privSubnet, false, false, "sg-443"),
			attachedInterface("eni-eth1", "i-0db", pubSubnet, true, false, "sg-pg"), pg, web443),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-pg"), "5432"), Severity: issues.SeverityCritical, Region: testRegion, TitleHas: "security group sg-pg"}}},
		{Name: "groups of one interface never open another", View: pathView(host("i-0db", privSubnet, false, false, "sg-pg"),
			attachedInterface("eni-eth1", "i-0db", pubSubnet, true, false, "sg-443"), pg, web443)},
		{Name: "a stopped instance carries no traffic", View: pathView(instanceIn("i-0bastion", "stopped"), host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh)},
		{Name: "a running instance's interface is judged", View: pathView(instanceIn("i-0bastion", "running"), host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a detached interface carries no traffic", View: pathView(detached(eip), ssh)},
		{Name: "public instances with only 443 open", View: pathView(host("i-0web1", pubSubnet, true, false, "sg-443"), host("i-0web2", mainSubnet, true, false, "sg-443"), web443)},
		{Name: "an internet-facing load balancer forwarding only 80 and 443", View: pathView(loadBalancer(webLB, "internet-facing", "sg-web"), web,
			listener(webLB, 80), listener(webLB, 443))},
		{Name: "a network load balancer with no group on 9092, its targets not read", View: pathView(loadBalancer(kafkaLB, "internet-facing"),
			listener(kafkaLB, 9092), listener(kafkaLB, 443)),
			Want: []rulestest.Want{{Owner: portOwner(kafkaLB, "9092"), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "not fully proven"}}},
		{Name: "a network load balancer with no group whose target opens 9092 to the world", View: pathView(loadBalancer(kafkaLB, "internet-facing"),
			listener(kafkaLB, 9092, kafkaTargets), targetGroup(brokerInstance), broker("sg-kafka"), kafkaOpen),
			Want: []rulestest.Want{{Owner: portOwner(kafkaLB, "9092"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a network load balancer with no group whose target admits only the VPC", View: pathView(loadBalancer(kafkaLB, "internet-facing"),
			listener(kafkaLB, 9092, kafkaTargets), targetGroup(brokerInstance), broker("sg-kafka"), kafkaVPC)},
		{Name: "a target missing from the listed ones takes its group's port", View: pathView(loadBalancer(kafkaLB, "internet-facing"),
			listener(kafkaLB, 9092, kafkaTargets), unlistedTargets(kafkaTargets, "9093", brokerInstance), broker("sg-kafka-9093"),
			securityGroup("sg-kafka-9093", world("tcp", 9093, 9093))),
			Want: []rulestest.Want{{Owner: portOwner(kafkaLB, "9092"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a stopped target carries no traffic", View: pathView(loadBalancer(kafkaLB, "internet-facing"),
			listener(kafkaLB, 9092, kafkaTargets), targetGroup(brokerInstance), instanceIn("i-0broker", "stopped"), broker("sg-kafka"), kafkaOpen)},
		{Name: "a network load balancer with no group and an IP target", View: pathView(loadBalancer(kafkaLB, "internet-facing"),
			listener(kafkaLB, 9092, kafkaTargets), targetGroup("10.0.1.25")),
			Want: []rulestest.Want{{Owner: portOwner(kafkaLB, "9092"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "an internal load balancer", View: pathView(loadBalancer(internalLB, "internal"), listener(internalLB, 9092))},
		{Name: "a dual-stack load balancer whose group opens 5432 to ::/0, listening on 5432", View: v6View("yes",
			dualStack(loadBalancer(dualLB, "internet-facing", "sg-pg6")), pgV6, listener(dualLB, 5432, kafkaTargets)),
			Want: []rulestest.Want{{Owner: portOwner(dualLB, "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "an IPv4-only load balancer whose group opens 5432 only to ::/0", View: v6View("yes",
			loadBalancer(dualLB, "internet-facing", "sg-pg6"), pgV6, listener(dualLB, 5432, kafkaTargets))},
		{Name: "a dual-stack load balancer whose subnets have no ::/0 route", View: v6View("no",
			dualStack(loadBalancer(dualLB, "internet-facing", "sg-pg6")), pgV6, listener(dualLB, 5432, kafkaTargets))},
		{Name: "a dual-stack load balancer without public IPv4 whose group opens 5432 to 0.0.0.0/0", View: v6View("yes",
			ipv6Only(loadBalancer(dualLB, "internet-facing", "sg-pg4")), pgV4, listener(dualLB, 5432, kafkaTargets))},
		{Name: "a dual-stack load balancer without public IPv4 whose group opens 5432 to ::/0", View: v6View("yes",
			ipv6Only(loadBalancer(dualLB, "internet-facing", "sg-pg6")), pgV6, listener(dualLB, 5432, kafkaTargets)),
			Want: []rulestest.Want{{Owner: portOwner(dualLB, "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a dual-stack load balancer with ::/0 on 443 forwarding to target port 5432", View: v6View("yes",
			dualStack(loadBalancer(dualLB, "internet-facing", "sg-web6")), webV6, listener(dualLB, 443, kafkaTargets), pgV6)},
		{Name: "a dual-stack network load balancer with no group whose target opens 9092 to ::/0", View: v6View("yes",
			dualStack(loadBalancer(kafkaLB, "internet-facing")), listener(kafkaLB, 9092, kafkaTargets), targetGroup(brokerInstance), broker("sg-kafka"), kafkaV6),
			Want: []rulestest.Want{{Owner: portOwner(kafkaLB, "9092"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a public database in public subnets", View: pathView(database("orders", true, pubSubnet, mainSubnet), dbGroup),
			Want: []rulestest.Want{{Owner: portOwner(ordersDB, "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a public database whose group spans a private subnet", View: pathView(database("orders", true, pubSubnet, privSubnet), dbGroup),
			Want: []rulestest.Want{{Owner: portOwner(ordersDB, "5432"), Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "a database group open to the world on a private database", View: pathView(database("orders", false, pubSubnet), dbGroup)},
		{Name: "network ACLs denied", View: denied(pathView(host("i-0bastion", pubSubnet, true, false, "sg-ssh"), ssh), inputNetworkACLs, "DescribeNetworkAcls"),
			Region: testRegion, Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-ssh"), "22"), Severity: issues.SeverityHigh, Region: testRegion}}},
	})
	requireAdd(t, internetPath{}, denied(pathView(), inputListeners, "DescribeListeners"), "elasticloadbalancing:DescribeListeners")
}

// unlistedTargets is a target group on port whose targets are not among
// the listed ones (the list keeps only the first entries).
func unlistedTargets(arn, port string, targets ...string) model.Resource {
	var relations []model.Relation
	for _, target := range targets {
		relations = append(relations, model.Relation{Type: model.RelationRoutesTo, Target: target})
	}
	return resource(inputELB, "target-group", arn, "kafka", "healthy", map[string]string{model.AttrPort: port, model.AttrTargets: "i-other:9092 healthy"}, relations...)
}

// detached is an interface as AWS lists it once detached: status available.
func detached(networkInterface model.Resource) model.Resource {
	networkInterface.State = "available"
	return networkInterface
}

// bigGroup is a security group whose rules were cut at the limit: only
// narrow, closed rules were kept.
func bigGroup() model.Resource {
	rules := make([]model.PortRule, 0, model.MaxPortRules+1)
	for index := range model.MaxPortRules + 1 {
		rules = append(rules, model.PortRule{Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "10.1." + strconv.Itoa(index%250) + ".0/24"})
	}
	return securityGroup("sg-big", rules...)
}

// The fix for a path is a command that removes exactly the rule that
// opens it, for its family and ports: an IPv6 rule and a port range are
// revoked as they were written.
func TestInternetPathRevokesTheOpeningRule(t *testing.T) {
	for name, tc := range map[string]struct {
		group model.Resource
		v6    bool
		want  string
	}{
		"IPv4 port": {securityGroup("sg-ssh", world("tcp", 22, 22)), false,
			`'[{"IpProtocol":"tcp","FromPort":22,"ToPort":22,"IpRanges":[{"CidrIp":"0.0.0.0/0"}]}]'`},
		"IPv6 range": {securityGroup("sg-ssh", model.PortRule{Protocol: "tcp", FromPort: 20, ToPort: 25, CIDR: "::/0"}), true,
			`'[{"IpProtocol":"tcp","FromPort":20,"ToPort":25,"Ipv6Ranges":[{"CidrIpv6":"::/0"}]}]'`},
		"every protocol": {securityGroup("sg-ssh", world("all", -1, -1)), false,
			`'[{"IpProtocol":"-1","IpRanges":[{"CidrIp":"0.0.0.0/0"}]}]'`},
	} {
		view := viewOf(pathInputs, []model.Resource{routeTableFor("rtb-both", false, "yes", "yes", pubSubnet), networkACL("acl-default", true, openACL()),
			host("i-0bastion", pubSubnet, !tc.v6, tc.v6, "sg-ssh"), tc.group})
		findings := internetPath{}.Evaluate(issues.NewView(view))
		if len(findings) != 1 || len(findings[0].Steps) != 1 {
			t.Fatalf("%s: findings %+v; want one with one step", name, findings)
		}
		command := findings[0].Steps[0].Command
		if !strings.Contains(command, "--group-id 'sg-ssh' --ip-permissions "+tc.want) {
			t.Errorf("%s: command %q; want --ip-permissions %s", name, command, tc.want)
		}
	}
}

// An EKS node with a public address in a public subnet, whose group lets
// in only the cluster's group (every protocol, the shape EKS creates),
// has no internet path: a group reference is no internet source.
func TestPublicNodeBehindClusterGroupHasNoPath(t *testing.T) {
	node := securityGroup("sg-node", model.PortRule{Protocol: "all", FromPort: -1, ToPort: -1, Group: "sg-0cluster"},
		model.PortRule{Protocol: "tcp", FromPort: 10250, ToPort: 10250, Group: "sg-0cluster"},
		model.PortRule{Protocol: "tcp", FromPort: 443, ToPort: 443, Group: "sg-0cluster"})
	rulestest.Run(t, internetPath{}, []rulestest.Case{{Name: "public node behind the cluster group",
		View: pathView(host("i-0node", pubSubnet, true, false, "sg-node"), node), Region: testRegion, Assessment: issues.AssessComplete}})
}

// Twenty open security groups on internal things, as the real accounts
// hold them (on internal load balancers' and endpoints' interfaces, with no
// public address and no gateway route), give no finding.
func TestInternetPathRealShapeNegatives(t *testing.T) {
	var resources []model.Resource
	for index := range 20 {
		id := "sg-" + strconv.Itoa(1000+index)
		resources = append(resources, securityGroup(id, world("tcp", dataStorePorts[index%len(dataStorePorts)], dataStorePorts[index%len(dataStorePorts)]), world("tcp", 22, 22)),
			resource(inputVPC, "network-interface", ec2ARN("network-interface", "eni-"+strconv.Itoa(index)), "eni", "in-use",
				map[string]string{model.AttrVPC: netVPC, model.AttrInterfaceType: "vpc_endpoint"},
				model.Relation{Type: model.RelationInSubnet, Target: ec2ARN("subnet", privSubnet)},
				model.Relation{Type: model.RelationSecurityGroup, Target: ec2ARN("security-group", id)}))
	}
	resources = append(resources, host("i-0internal", privSubnet, false, false, "sg-1000"))
	rulestest.Run(t, internetPath{}, []rulestest.Case{{Name: "open groups with no public path", View: pathView(resources...)}})
}

// An IPv4 node and an IPv6 node behind one group, neither path fully
// proven, read in a new order on every evaluation: a rejected issue on the
// group stays rejected, since its material is the port only. When the
// IPv4 path becomes proven the severity rises, and that reopens it.
func TestInternetPathMaterialStability(t *testing.T) {
	dual := securityGroup("sg-dual", world("tcp", 22, 22), model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "::/0"})
	network := []model.Resource{routeTableFor("rtb-v4", false, "partial", "no", pubSubnet), routeTableFor("rtb-v6", false, "no", "partial", privSubnet),
		networkACL("acl-default", true, openACL()), dual}
	nodes := []model.Resource{host("i-node-v4", pubSubnet, true, false, "sg-dual"), host("i-node-v6", privSubnet, false, true, "sg-dual")}
	base := viewOf(pathInputs, append(slices.Clone(network), nodes...))
	rulestest.MaterialStability(t, internetPath{}, rulestest.Stability{
		View:   base,
		Cycles: 50,
		Volatile: func(cycle int, data *issues.ViewData) {
			// Shuffle the nodes: on odd cycles the IPv6 node comes first.
			if cycle%2 == 1 {
				last := len(data.Resources) - 1
				data.Resources[last-1], data.Resources[last] = data.Resources[last], data.Resources[last-1]
			}
		},
		Material: func(data *issues.ViewData) {
			// The IPv4 subnet's default route now goes to the gateway: a
			// proven path, so the issue rises from medium to high.
			data.Resources[0] = routeTableFor("rtb-v4", false, "yes", "no", pubSubnet)
		},
	})
}

// Replacing every node behind a group 50 times, with new instance and
// interface IDs each time, keeps one stable issue on the group: the owner
// never changes, so nothing opens again and nothing resolves.
func TestInternetPathOwnerSurvivesNodeChurn(t *testing.T) {
	group := securityGroup("sg-node-ssh", world("tcp", 22, 22))
	owner := portOwner(ec2ARN("security-group", "sg-node-ssh"), "22")
	views := make([]issues.ViewData, 50)
	for round := range views {
		var nodes []model.Resource
		for node := range 3 {
			id := "i-" + strconv.Itoa(round) + "-" + strconv.Itoa(node)
			nodes = append(nodes, instanceIn(id, "running"), host(id, pubSubnet, true, false, "sg-node-ssh"))
		}
		views[round] = pathView(append(nodes, group)...)
		findings := internetPath{}.Evaluate(issues.NewView(views[round]))
		if len(findings) != 1 || findings[0].Owner != owner {
			t.Fatalf("round %d: findings %+v; want one issue owned by %s", round, findings, owner)
		}
		if findings[0].Material.Digest() != (issues.Material{"port": "22"}).Digest() {
			t.Fatalf("round %d: material %v names more than the port", round, findings[0].Material)
		}
	}
	if opens := rulestest.Opens(t, internetPath{}, views); opens != 1 {
		t.Fatalf("50 node replacements opened %d issues; want 1", opens)
	}
}

// A group that opens every port is graded by the sensitive ports the
// other links let through: remote login only is high, any data store is
// critical, on any interface the group opens. The evidence names the
// reachable ports, capped, and the material stays the port "all".
func TestInternetPathEveryPortGradedByReachablePorts(t *testing.T) {
	wide := securityGroup("sg-wide", world("all", -1, -1))
	owner := portOwner(ec2ARN("security-group", "sg-wide"), "all")
	allowIn := func(ports ...int) model.Resource {
		entries := []model.PortRule{{Egress: true, Number: 100, Protocol: "all", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"}}
		for index, port := range ports {
			entries = append(entries, model.PortRule{Number: 100 + index, Protocol: "tcp", FromPort: port, ToPort: port, CIDR: "0.0.0.0/0"})
		}
		return networkACL("acl-edge", false, entries, pubSubnet)
	}
	cases := []struct {
		name     string
		view     issues.ViewData
		severity issues.Severity
		evidence string
	}{
		{"SSH only through the network ACL", pathView(host("i-0wide", pubSubnet, true, false, "sg-wide"), wide, allowIn(22)),
			issues.SeverityHigh, "Sensitive ports reachable through every link: 22"},
		{"SSH and RDP through the network ACL", pathView(host("i-0wide", pubSubnet, true, false, "sg-wide"), wide, allowIn(3389, 22)),
			issues.SeverityHigh, "Sensitive ports reachable through every link: 22, 3389"},
		{"SSH and Postgres through the network ACL", pathView(host("i-0wide", pubSubnet, true, false, "sg-wide"), wide, allowIn(22, 5432)),
			issues.SeverityCritical, "Sensitive ports reachable through every link: 22, 5432"},
		{"every port through the network ACL", pathView(host("i-0wide", pubSubnet, true, false, "sg-wide"), wide),
			issues.SeverityCritical, "Sensitive ports reachable through every link: 22, 1433, 1521, 2375, 2376 and 10 more ports"},
		{"one interface SSH only, another every port", pathView(host("i-0ssh", pubSubnet, true, false, "sg-wide"),
			host("i-0open", mainSubnet, true, false, "sg-wide"), wide, allowIn(22)),
			issues.SeverityCritical, "and 10 more ports"},
	}
	for _, tc := range cases {
		findings := internetPath{}.Evaluate(issues.NewView(tc.view))
		if len(findings) != 1 || findings[0].Owner != owner {
			t.Fatalf("%s: findings %+v; want one issue owned by %s", tc.name, findings, owner)
		}
		finding := findings[0]
		if finding.Severity != tc.severity {
			t.Errorf("%s: severity %s; want %s", tc.name, finding.Severity, tc.severity)
		}
		if finding.Material.Digest() != (issues.Material{"port": "all"}).Digest() {
			t.Errorf("%s: material %v; want the port only", tc.name, finding.Material)
		}
		named := false
		for _, item := range finding.Evidence {
			named = named || strings.Contains(item.Text, tc.evidence)
		}
		if !named {
			t.Errorf("%s: evidence %+v; want %q", tc.name, finding.Evidence, tc.evidence)
		}
	}
}

// Each group that admits the internet owns its issue; a group whose
// interfaces have no public path owns none; reachable interfaces are
// listed, capped, and the proof is the strongest any of them has.
func TestInternetPathGroupOwners(t *testing.T) {
	pgA, pgB := securityGroup("sg-pg-a", world("tcp", 5432, 5432)), securityGroup("sg-pg-b", world("tcp", 5432, 5432))
	var many []model.Resource
	for index := range 12 {
		many = append(many, host("i-web-"+strconv.Itoa(index), pubSubnet, true, false, "sg-ssh"))
	}
	many = append(many, host("i-narrow", mainSubnet, true, false, "sg-ssh"), securityGroup("sg-ssh", world("tcp", 22, 22)))
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "two groups both admit 5432", View: pathView(host("i-0db", pubSubnet, true, false, "sg-pg-a", "sg-pg-b"), pgA, pgB),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-pg-a"), "5432"), Severity: issues.SeverityCritical, Region: testRegion},
				{Owner: portOwner(ec2ARN("security-group", "sg-pg-b"), "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
		{Name: "a group admits the internet but no interface using it is public", View: pathView(host("i-in", privSubnet, true, false, "sg-pg-a"),
			host("i-out", pubSubnet, false, false, "sg-pg-a"), pgA)},
		{Name: "an Elastic IP on a secondary address of one member makes the group's issue critical",
			View: pathView(host("i-private", privSubnet, true, false, "sg-pg-a"), host("i-eip", pubSubnet, true, false, "sg-pg-a"), pgA),
			Want: []rulestest.Want{{Owner: portOwner(ec2ARN("security-group", "sg-pg-a"), "5432"), Severity: issues.SeverityCritical, Region: testRegion}}},
	})
	findings := internetPath{}.Evaluate(issues.NewView(pathView(many...)))
	if len(findings) != 1 {
		t.Fatalf("findings %+v; want the group's one issue", findings)
	}
	reach := findings[0].Evidence[len(findings[0].Evidence)-1].Text
	if !strings.Contains(reach, "and 3 more interfaces") || findings[0].Severity != issues.SeverityHigh {
		t.Fatalf("group issue %s / %q; want high, listing ten interfaces and 3 more", findings[0].Severity, reach)
	}
}

// ---- EKS endpoint ----

func clusterView(public, cidrs string) issues.ViewData {
	attributes := map[string]string{model.AttrID: "prod"}
	if public != "" {
		attributes[model.AttrEndpointPublic] = public
	}
	if cidrs != "" {
		attributes[model.AttrPublicCIDRs] = cidrs
	}
	return viewOf([]string{inputEKS}, []model.Resource{resource(inputEKS, "cluster", arnOf("eks", "cluster/prod"), "prod", "active", attributes)})
}

func TestClusterEndpointPublic(t *testing.T) {
	cluster := arnOf("eks", "cluster/prod")
	rulestest.Run(t, clusterEndpointPublic{}, []rulestest.Case{
		{Name: "open to the world", View: clusterView("yes", "0.0.0.0/0"),
			Want: []rulestest.Want{{Owner: cluster, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "prod"}}},
		{Name: "public with no ranges named", View: clusterView("yes", ""),
			Want: []rulestest.Want{{Owner: cluster, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "public to named ranges", View: clusterView("yes", "203.0.113.0/24,198.51.100.0/24")},
		{Name: "private endpoint", View: clusterView("no", "")},
		{Name: "not described", View: clusterView("", "")},
		{Name: "eks not read", View: denied(clusterView("yes", "0.0.0.0/0"), inputEKS, "DescribeCluster"), Region: testRegion, Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: cluster, Severity: issues.SeverityMedium, Region: testRegion}}},
	})
	rulestest.MaterialStability(t, clusterEndpointPublic{}, rulestest.Stability{
		View: clusterView("yes", "0.0.0.0/0"),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrEngine] = "kubernetes 1." + strconv.Itoa(28+cycle%4)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrPublicCIDRs] = "0.0.0.0/0,203.0.113.0/24"
		},
		Cycles: 20,
	})
}

// ---- public bucket ----

var bucketARNOf = func(name string) string { return model.ARN("aws", "s3", "", "", name) }

// bucket is a bucket read with the given blocks, AWS's policy verdict, ACL
// grants to everyone and website answer; an empty value was not read.
func bucket(name, bucketBlock, accountBlock, policyPublic, grants, website string) model.Resource {
	attributes := map[string]string{model.AttrID: name, model.AttrBucketBlock: bucketBlock, model.AttrAccountBlock: accountBlock,
		model.AttrPolicyPublic: policyPublic, model.AttrPublicGrants: grants, model.AttrWebsite: website}
	for key, value := range attributes {
		if value == "" {
			delete(attributes, key)
		}
	}
	return model.Resource{ARN: bucketARNOf(name), Service: inputS3, Type: "bucket", Account: rulestest.Account, Region: testRegion, Name: name, Attributes: attributes}
}

// anyoneEntry is a bucket policy entry granting anyone actions (as the
// collector lists them: lower case, comma-separated) of access classes.
func anyoneEntry(name, actions string, access ...string) model.Resource {
	entry := model.Resource{ARN: bucketARNOf(name) + "#policy", Service: model.PolicyEntryService, Type: model.ResourcePolicyType, Account: rulestest.Account,
		Region: testRegion, Name: name, Attributes: map[string]string{model.AttrSubject: bucketARNOf(name), model.AttrAnyoneActions: actions}}
	for _, class := range access {
		entry.Relations = append(entry.Relations, model.Relation{Type: model.RelationMayAccess, Target: model.AnyPrincipal, Kind: model.RelationKindMayAccess, Access: class})
	}
	return entry
}

func bucketView(buckets []model.Resource, entries ...model.Resource) issues.ViewData {
	view := viewOf(nil, buckets)
	view.Reads = map[issues.ReadKey]issues.Read{{Service: inputS3, Region: model.GlobalRegion}: issues.ReadOK}
	view.PolicyEntries = entries
	return view
}

func TestPublicBucket(t *testing.T) {
	const allFour = "BlockPublicAcls,IgnorePublicAcls,BlockPublicPolicy,RestrictPublicBuckets"
	site := bucketARNOf("docs-site")
	rulestest.Run(t, publicBucket{}, []rulestest.Case{
		{Name: "policy public, no blocks", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "no")}),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "is public"}}},
		{Name: "ACL grants everyone read, no blocks", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "no", "AllUsers:READ", "no")}),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "ACL public, the bucket ignores public ACLs", View: bucketView([]model.Resource{bucket("docs-site", "BlockPublicAcls,IgnorePublicAcls", "none", "no", "AllUsers:READ", "")})},
		{Name: "ACL public, the account ignores public ACLs", View: bucketView([]model.Resource{bucket("docs-site", "none", "IgnorePublicAcls", "no", "AllUsers:READ", "")})},
		{Name: "policy public, the account restricts public buckets", View: bucketView([]model.Resource{bucket("docs-site", "none", "RestrictPublicBuckets", "yes", "none", "")})},
		{Name: "every block on", View: bucketView([]model.Resource{bucket("docs-site", allFour, allFour, "no", "", "")})},
		// The real accounts' buckets: blocks not set, AWS reads no policy as
		// public (CloudFront, endpoint and organization conditions), and
		// the ACL grants only the owner.
		{Name: "blocks off, nothing public", View: bucketView([]model.Resource{bucket("wkl-assets", "none", "none", "no", "none", ""),
			bucket("dat-landing", "none", "none", "no", "none", ""), bucket("dat-archive", "none", "none", "no", "none", "")}, anyoneEntry("wkl-assets", "s3:getobject", model.AccessRead))},
		{Name: "a website anyone may only s3:GetObject", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "yes")},
			anyoneEntry("docs-site", "s3:getobject", model.AccessRead)),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityLow, Region: testRegion, TitleHas: "public website"}}},
		{Name: "a website anyone may write to", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "yes")},
			anyoneEntry("docs-site", "s3:getobject,s3:putobject", model.AccessRead, model.AccessWrite)),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a website whose policy grants were not read", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "yes")}),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a website whose policy also lets anyone list", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "yes")},
			anyoneEntry("docs-site", "s3:getobject,s3:listbucket", model.AccessRead)),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a website whose policy grants s3:Get*", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "yes")},
			anyoneEntry("docs-site", "s3:get*", model.AccessRead)),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a website public by an ACL READ, which lists the bucket", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "no", "AllUsers:READ", "yes")}),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a website public by policy and an ACL READ", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "AllUsers:READ", "yes")},
			anyoneEntry("docs-site", "s3:getobject", model.AccessRead)),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "a website public by an ACL that writes", View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "no", "AllUsers:READ,AllUsers:WRITE", "yes")}),
			Want: []rulestest.Want{{Owner: site, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "the account block not read", View: bucketView([]model.Resource{bucket("docs-site", "none", "", "yes", "none", "")})},
	})
	old := bucketView([]model.Resource{bucket("docs-site", "none", "", "yes", "", "")})
	old.Reads[issues.ReadKey{Service: inputS3, Region: model.GlobalRegion}] = issues.ReadNotRead
	old.Gaps = []model.Gap{{Account: rulestest.Account, Region: model.GlobalRegion, Service: inputS3, Reason: model.GapDenied, Operation: "GetAccountPublicAccessBlock"}}
	assessed := issues.AssessWhere(publicBucket{}, issues.NewView(old), testRegion)
	if assessed.Assessment != issues.AssessNotAssessed || strings.Join(assessed.Add, ",") != "s3:GetAccountPublicAccessBlock,s3:GetBucketAcl,s3:GetBucketWebsite" {
		t.Fatalf("an old reader policy: %s, add %v; want not assessed with the three S3 reads", assessed.Assessment, assessed.Add)
	}
	rulestest.MaterialStability(t, publicBucket{}, rulestest.Stability{
		View: bucketView([]model.Resource{bucket("docs-site", "none", "none", "yes", "none", "no")}),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrBucketRegion] = "eu-west-" + strconv.Itoa(cycle%3)
		},
		Material: func(data *issues.ViewData) { data.Resources[0].Attributes[model.AttrPublicGrants] = "AllUsers:READ" },
	})
}

// ---- function URL ----

var reportFunction = arnOf("lambda", "function:report")

// urlRecord is a function's URL answer; open are the qualifiers whose URL
// takes calls with no authentication ("" for the function's own).
func urlRecord(auth string, open ...string) model.Resource {
	var urls []string
	for _, qualifier := range open {
		if qualifier == "" {
			urls = append(urls, reportFunction)
			continue
		}
		urls = append(urls, reportFunction+":"+qualifier)
	}
	return model.Resource{ARN: reportFunction + "#url", Service: inputFunctionURLs, Type: model.SettingType, Account: rulestest.Account, Region: testRegion, Name: "report",
		Attributes: map[string]string{model.AttrSubject: reportFunction, model.AttrAuth: auth, model.AttrURLs: strings.Join(urls, ",")}}
}

func TestFunctionURLOpen(t *testing.T) {
	rulestest.Run(t, functionURLOpen{}, []rulestest.Case{
		{Name: "a URL anyone may call", View: viewOf([]string{inputFunctionURLs}, []model.Resource{urlRecord("NONE", "")}),
			Want: []rulestest.Want{{Owner: reportFunction, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "report"}}},
		{Name: "two URLs on aliases are one issue", View: viewOf([]string{inputFunctionURLs}, []model.Resource{urlRecord("NONE", "", "live")}),
			Want: []rulestest.Want{{Owner: reportFunction, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "IAM authentication", View: viewOf([]string{inputFunctionURLs}, []model.Resource{urlRecord("AWS_IAM")})},
		{Name: "denied for most functions", View: denied(viewOf([]string{inputFunctionURLs}, []model.Resource{urlRecord("NONE", "")}), inputFunctionURLs, "ListFunctionUrlConfigs"),
			Region: testRegion, Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: reportFunction, Severity: issues.SeverityMedium, Region: testRegion}}},
	})
	rulestest.MaterialStability(t, functionURLOpen{}, rulestest.Stability{
		View:     viewOf([]string{inputFunctionURLs}, []model.Resource{urlRecord("NONE", "")}),
		Volatile: func(cycle int, data *issues.ViewData) { data.Resources[0].Name = "report-" + strconv.Itoa(cycle) },
		Material: func(data *issues.ViewData) { data.Resources[0] = urlRecord("NONE", "", "live") },
	})
	// A URL on an alias is fixed on the alias.
	findings := functionURLOpen{}.Evaluate(issues.NewView(viewOf([]string{inputFunctionURLs}, []model.Resource{urlRecord("NONE", "live")})))
	if len(findings) != 1 || len(findings[0].Steps) != 1 || !strings.Contains(findings[0].Steps[0].Command, "--function-name 'report' --qualifier 'live' --auth-type AWS_IAM") {
		t.Fatalf("alias URL steps = %+v; want update-function-url-config with --qualifier 'live'", findings)
	}
}

// ---- API with no authentication ----

var ordersAPI = model.ARN("aws", "apigateway", testRegion, "", "/restapis/abc123")

func apiRecord(endpoint, auth string, count int, routes ...string) model.Resource {
	return model.Resource{ARN: ordersAPI + "#auth", Service: inputAPIAuth, Type: model.SettingType, Account: rulestest.Account, Region: testRegion, Name: "orders",
		Attributes: map[string]string{model.AttrSubject: ordersAPI, model.AttrEndpointType: endpoint, model.AttrAuth: auth,
			model.AttrOpenRouteCount: strconv.Itoa(count), model.AttrOpenRoutes: strings.Join(routes, "; ")}}
}

func TestAPIOpen(t *testing.T) {
	rulestest.Run(t, apiOpen{}, []rulestest.Case{
		{Name: "a regional API with open routes", View: viewOf([]string{inputAPIAuth}, []model.Resource{apiRecord("REGIONAL", "none", 1209, "GET /orders", "POST /orders")}),
			Want: []rulestest.Want{{Owner: ordersAPI, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "orders"}}},
		{Name: "a private API", View: viewOf([]string{inputAPIAuth}, []model.Resource{apiRecord("PRIVATE", "none", 3, "GET /a")})},
		{Name: "every route authenticates", View: viewOf([]string{inputAPIAuth}, []model.Resource{apiRecord("EDGE", "required", 0)})},
		{Name: "not read", View: denied(viewOf([]string{inputAPIAuth}, nil), inputAPIAuth, "GetResources"), Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.MaterialStability(t, apiOpen{}, rulestest.Stability{
		View: viewOf([]string{inputAPIAuth}, []model.Resource{apiRecord("REGIONAL", "none", 2, "GET /orders", "POST /orders")}),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0] = apiRecord("REGIONAL", "none", 2+cycle, "GET /orders", "GET /v"+strconv.Itoa(cycle))
		},
		Material: func(data *issues.ViewData) { data.Resources[0] = apiRecord("EDGE", "none", 2, "GET /orders") },
	})
}

// ---- public snapshot, image or repository ----

func shareRecord(service, kind, arn, id, public string) model.Resource {
	return model.Resource{ARN: arn + "#share", Service: service, Type: model.SettingType, Account: rulestest.Account, Region: testRegion, Name: id,
		Attributes: map[string]string{model.AttrSubject: arn, model.AttrID: id, model.AttrKind: kind, model.AttrPublic: public,
			model.AttrCheckedAt: "2026-11-25T08:00:00Z"}}
}

func repository(arn, name, public string) model.Resource {
	attributes := map[string]string{model.AttrID: name}
	if public != "" {
		attributes[model.AttrPublic] = public
	}
	return resource(inputECR, "repository", arn, name, "", attributes)
}

func TestPublicShares(t *testing.T) {
	snapshot := model.ARN("aws", "ec2", testRegion, "", "snapshot/snap-0a")
	image := model.ARN("aws", "ec2", testRegion, "", "image/ami-0a")
	dbSnapshot := arnOf("rds", "snapshot:orders-final")
	clusterSnapshot := arnOf("rds", "cluster-snapshot:ledger-final")
	scratch := arnOf("ecr", "repository/tools/scratch")
	images := []string{inputPublicImages}
	rulestest.Run(t, publicImage{}, []rulestest.Case{
		{Name: "an EBS snapshot and an image shared with everyone", View: viewOf(images, []model.Resource{shareRecord(inputPublicImages, "snapshot", snapshot, "snap-0a", "yes"),
			shareRecord(inputPublicImages, "image", image, "ami-0a", "yes")}),
			Want: []rulestest.Want{{Owner: snapshot, Severity: issues.SeverityHigh, Region: testRegion}, {Owner: image, Severity: issues.SeverityMedium, Region: testRegion}}},
		{Name: "a database snapshot record is not this rule's", View: viewOf(images, []model.Resource{shareRecord(inputDBSnapshots, "db-snapshot", dbSnapshot, "orders-final", "yes")})},
	})
	rulestest.Run(t, publicDBSnapshot{}, []rulestest.Case{
		{Name: "database and cluster snapshots shared with everyone", View: viewOf([]string{inputDBSnapshots}, []model.Resource{
			shareRecord(inputDBSnapshots, "db-snapshot", dbSnapshot, "orders-final", "yes"), shareRecord(inputDBSnapshots, "db-cluster-snapshot", clusterSnapshot, "ledger-final", "yes")}),
			Want: []rulestest.Want{{Owner: dbSnapshot, Severity: issues.SeverityHigh, Region: testRegion}, {Owner: clusterSnapshot, Severity: issues.SeverityHigh, Region: testRegion}}},
		{Name: "shared with named accounts only", View: viewOf([]string{inputDBSnapshots}, []model.Resource{shareRecord(inputDBSnapshots, "db-snapshot", dbSnapshot, "orders-final", "no")})},
		{Name: "database snapshots not read", View: denied(viewOf([]string{inputDBSnapshots}, nil), inputDBSnapshots, "DescribeDBSnapshotAttributes"),
			Region: testRegion, Assessment: issues.AssessNotAssessed},
	})
	rulestest.Run(t, publicRepository{}, []rulestest.Case{
		{Name: "a repository anyone may pull", View: viewOf([]string{inputECR}, []model.Resource{repository(scratch, "tools/scratch", "yes")}),
			Want: []rulestest.Want{{Owner: scratch, Severity: issues.SeverityMedium, Region: testRegion}}},
		// The organization pull of the real registry, a grant narrowed by
		// a source condition, and a repository with no policy.
		{Name: "repositories not open to anyone", View: viewOf([]string{inputECR}, []model.Resource{repository(scratch, "payments-api", "no"),
			repository(arnOf("ecr", "repository/vpce"), "vpce", "conditional"), repository(arnOf("ecr", "repository/x"), "x", "")})},
	})
	rulestest.MaterialStability(t, publicImage{}, rulestest.Stability{
		View: viewOf(images, []model.Resource{shareRecord(inputPublicImages, "snapshot", snapshot, "snap-0a", "yes")}),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrCheckedAt] = "2026-11-25T0" + strconv.Itoa(cycle%10) + ":00:00Z"
		},
		Material: func(data *issues.ViewData) { data.Resources[0].Attributes[model.AttrKind] = "image" },
	})
	rulestest.MaterialStability(t, publicDBSnapshot{}, rulestest.Stability{
		View:     viewOf([]string{inputDBSnapshots}, []model.Resource{shareRecord(inputDBSnapshots, "db-snapshot", dbSnapshot, "orders-final", "yes")}),
		Volatile: func(cycle int, data *issues.ViewData) { data.Resources[0].Name = "orders-final-" + strconv.Itoa(cycle) },
		Material: func(data *issues.ViewData) { data.Resources[0].Attributes[model.AttrKind] = "db-cluster-snapshot" },
	})
	// A repository's material is only that anyone may pull: nothing about
	// it changes while it stays public, so evaluations that change what
	// is volatile open one issue.
	views := make([]issues.ViewData, 20)
	for index := range views {
		views[index] = viewOf([]string{inputECR}, []model.Resource{repository(scratch, "tools/scratch", "yes")})
		views[index].Resources[0].State = strconv.Itoa(index)
	}
	if opens := rulestest.Opens(t, publicRepository{}, views); opens != 1 {
		t.Fatalf("a public repository opened %d issues over 20 evaluations; want 1", opens)
	}
}

// A capped database snapshot read leaves only the database snapshot rule
// partly assessed: the public image rule reads complete in the same view
// and keeps its finding, and repositories are judged on their own.
func TestDatabaseSnapshotCapDoesNotHideAnImage(t *testing.T) {
	image := model.ARN("aws", "ec2", testRegion, "", "image/ami-0a")
	view := viewOf([]string{inputPublicImages, inputECR}, []model.Resource{shareRecord(inputPublicImages, "image", image, "ami-0a", "yes")})
	view.Reads[issues.ReadKey{Service: inputDBSnapshots, Region: testRegion}] = issues.ReadCapped
	rulestest.Run(t, publicImage{}, []rulestest.Case{{Name: "public image beside a capped snapshot read", View: view, Region: testRegion,
		Assessment: issues.AssessComplete, Want: []rulestest.Want{{Owner: image, Severity: issues.SeverityMedium, Region: testRegion}}}})
	rulestest.Run(t, publicDBSnapshot{}, []rulestest.Case{{Name: "the capped snapshot read", View: view, Region: testRegion, Assessment: issues.AssessPartial}})
	rulestest.Run(t, publicRepository{}, []rulestest.Case{{Name: "repositories beside it", View: view, Region: testRegion, Assessment: issues.AssessComplete}})
}

// bucketSource serves one account's view, built in code, to an evaluator.
type bucketSource struct{ view issues.ViewData }

func (source bucketSource) Accounts(context.Context) ([]string, error) {
	return []string{source.view.Account}, nil
}

func (source bucketSource) View(context.Context, string) (issues.View, error) {
	return issues.NewView(source.view), nil
}

// The public-bucket rule reads the account-wide bucket list. For an
// account that reads only eu-west-1, a public bucket in ap-south-1 opens
// and stays open over five evaluations: the Region selection never
// resolves it as a Region no longer read.
func TestPublicBucketOutsideTheRegionSelectionStaysOpen(t *testing.T) {
	outside := bucket("logs-mumbai", "none", "none", "yes", "none", "no")
	outside.Region = "ap-south-1"
	view := bucketView([]model.Resource{outside})
	view.Reads[issues.ReadKey{Service: inputVPC, Region: "eu-west-1"}] = issues.ReadOK
	registry := issues.NewRegistry()
	if err := registry.Register(publicBucket{}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	provider, scope := storage.NewMemory(), tenancy.DefaultOrgScope()
	evaluator, err := issues.NewEvaluator(provider, scope, bucketSource{view: view}, issues.WithRules(registry), issues.WithClock(func() time.Time { return now }),
		issues.WithConnectedAccounts(func(context.Context) ([]issues.ConnectedAccount, error) {
			return []issues.ConnectedAccount{{Account: rulestest.Account, Regions: []string{"eu-west-1"}}}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	for cycle := range 5 {
		now = now.Add(10 * time.Minute)
		if _, err := evaluator.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
		records, err := provider.(storage.AWSIssueStore).AWSIssues(context.Background(), scope, storage.AWSIssueQuery{AccountID: rulestest.Account})
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 1 || records[0].Region != "ap-south-1" || !issues.State(records[0].State).Active() {
			t.Fatalf("evaluation %d: %+v; want the bucket in ap-south-1 open", cycle+1, records)
		}
	}
}

// prefixList is a managed prefix list record as the VPC unit keeps it.
func prefixList(id string, attributes map[string]string) model.Resource {
	attributes[model.AttrID] = id
	return resource(inputVPC, "prefix-list", ec2ARN("prefix-list", id), id, "create-complete", attributes)
}

// A security group rule whose source is a prefix list is followed to the
// list: a customer-managed list holding 0.0.0.0/0 (or ::/0 for IPv6) is as
// open as the range itself; one whose entries hold neither leaves no path;
// an AWS-managed list, or one whose entries could not be read, stays not
// fully proven, and a refused read names the permission, never clears.
func TestInternetPathFollowsPrefixLists(t *testing.T) {
	sshFrom := func(list string) model.Resource {
		return securityGroup("sg-pl", model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, PrefixList: list})
	}
	owner := portOwner(ec2ARN("security-group", "sg-pl"), "22")
	open := prefixList("pl-0open", map[string]string{model.AttrManagedBy: "customer", model.AttrOpenTo: "0.0.0.0/0"})
	openV6 := prefixList("pl-0open6", map[string]string{model.AttrManagedBy: "customer", model.AttrOpenTo: "::/0"})
	closed := prefixList("pl-0corp", map[string]string{model.AttrManagedBy: "customer", model.AttrOpenTo: "none"})
	byAWS := prefixList("pl-0aws", map[string]string{model.AttrManagedBy: "aws"})
	refused := prefixList("pl-0denied", map[string]string{model.AttrManagedBy: "customer", model.AttrNotRead: "GetManagedPrefixListEntries"})
	bastionHost := host("i-0bastion", pubSubnet, true, false, "sg-pl")
	failedWith := func(reason model.GapReason, resources ...model.Resource) issues.ViewData {
		view := pathView(resources...)
		view.Gaps = append(view.Gaps, model.Gap{Account: rulestest.Account, Region: testRegion, Service: inputVPC, Reason: reason,
			Operation: "GetManagedPrefixListEntries"})
		return view
	}
	rulestest.Run(t, internetPath{}, []rulestest.Case{
		{Name: "a customer list holding 0.0.0.0/0 is open", View: pathView(bastionHost, sshFrom("pl-0open"), open),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityHigh, Region: testRegion, TitleHas: "port 22"}}},
		{Name: "a customer list holding only ::/0 does not open an IPv4 host", View: pathView(bastionHost, sshFrom("pl-0open6"), openV6)},
		{Name: "a customer list holding neither leaves no path", View: pathView(bastionHost, sshFrom("pl-0corp"), closed)},
		{Name: "an AWS-managed list is not fully proven", View: pathView(bastionHost, sshFrom("pl-0aws"), byAWS),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "not fully proven"}}},
		{Name: "a list whose entries were refused is not fully proven", View: pathView(bastionHost, sshFrom("pl-0denied"), refused),
			Want: []rulestest.Want{{Owner: owner, Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "not fully proven"}}},
	})

	unread := prefixList("pl-0unread", map[string]string{model.AttrManagedBy: "customer"})
	for _, check := range []struct {
		name, list string
		view       issues.ViewData
		want, not  string
	}{
		{"open", "pl-0open", pathView(bastionHost, sshFrom("pl-0open"), open), "which holds 0.0.0.0/0", ""},
		{"refused", "pl-0denied", failedWith(model.GapDenied, bastionHost, sshFrom("pl-0denied"), refused), "add ec2:GetManagedPrefixListEntries", ""},
		{"throttled", "pl-0denied", failedWith(model.GapThrottled, bastionHost, sshFrom("pl-0denied"), refused), "(throttled)", "add ec2:"},
		{"timed out", "pl-0denied", failedWith(model.GapNotChecked, bastionHost, sshFrom("pl-0denied"), refused), "(the read failed)", "add ec2:"},
		{"entries missing", "pl-0unread", pathView(bastionHost, sshFrom("pl-0unread"), unread), "prefix list entries are not read", "add ec2:"},
		{"AWS-managed", "pl-0aws", pathView(bastionHost, sshFrom("pl-0aws"), byAWS), "AWS-managed prefix list", ""},
	} {
		findings := internetPath{}.Evaluate(issues.NewView(check.view))
		if len(findings) != 1 {
			t.Fatalf("%s: findings = %+v", check.name, findings)
		}
		said := ""
		for _, evidence := range findings[0].Evidence {
			said += evidence.Text + " (" + evidence.Reason + "); "
		}
		if !strings.Contains(said, check.want) || check.not != "" && strings.Contains(said, check.not) {
			t.Fatalf("%s: evidence %q; want %q, not %q", check.name, said, check.want, check.not)
		}
	}
}

// The rules of the capped, rotating reads mark a finding first-pass only
// from an item's first answer (its first-pass time is its check time),
// with the item's creation time and its pass's start from the read's
// first-pass record; a later answer of the same item is not first-pass.
func TestCappedReadFindingsCarryTheFirstPass(t *testing.T) {
	created := rulestest.Now.Add(-48 * time.Hour)
	started := rulestest.Now.Add(-time.Hour)
	checked := rulestest.Now.Format(time.RFC3339)
	mark := func(record model.Resource, first string) model.Resource {
		record.Attributes[model.AttrCheckedAt] = checked
		record.Attributes[model.AttrFirstPass] = first
		record.Attributes[model.AttrCreatedAt] = created.Format(time.RFC3339)
		return record
	}
	pass := func(service string) model.Resource {
		return resource(service, model.SettingType, arnOf(service, "first-pass/"+service), service, "partial",
			map[string]string{model.AttrKind: model.FirstPassKind, model.AttrPassStarted: started.Format(time.RFC3339)})
	}
	snapshot := arnOf("rds", "snapshot:orders-final")
	function := arnOf("lambda", "function:orders")
	api := model.ARN("aws", "apigateway", testRegion, "", "/restapis/a1")
	for name, tc := range map[string]struct {
		rule   issues.Rule
		input  string
		record model.Resource
	}{
		"database snapshot": {publicDBSnapshot{}, inputDBSnapshots, shareRecord(inputDBSnapshots, "db-snapshot", snapshot, "orders-final", "yes")},
		"function URL": {functionURLOpen{}, inputFunctionURLs, resource(inputFunctionURLs, model.SettingType, function+"#url", "orders", "",
			map[string]string{model.AttrSubject: function, model.AttrAuth: "NONE"})},
		"API": {apiOpen{}, inputAPIAuth, resource(inputAPIAuth, model.SettingType, api+"#auth", "orders-api", "",
			map[string]string{model.AttrSubject: api, model.AttrAuth: "none", model.AttrEndpointType: "REGIONAL", model.AttrOpenRouteCount: "1", model.AttrOpenRoutes: "GET /"})},
	} {
		got := tc.rule.Evaluate(issues.NewView(viewOf([]string{tc.input}, []model.Resource{mark(tc.record, checked), pass(tc.input)})))
		if len(got) != 1 || !got[0].FirstPass || !got[0].SubjectAt.Equal(created) || !got[0].PassStartedAt.Equal(started) {
			t.Fatalf("%s first answer = %+v; want first pass with the creation time and the pass's start", name, got)
		}
		earlier := rulestest.Now.Add(-30 * time.Minute).Format(time.RFC3339)
		got = tc.rule.Evaluate(issues.NewView(viewOf([]string{tc.input}, []model.Resource{mark(tc.record, earlier), pass(tc.input)})))
		if len(got) != 1 || got[0].FirstPass {
			t.Fatalf("%s later answer = %+v; want not first pass", name, got)
		}
	}
}

// An item names the first pass it belongs to: a pass begun later (a
// listing granted after a refusal) anchors its items, not the read's
// first one.
func TestFirstPassAnchorIsTheItemsOwnPass(t *testing.T) {
	first := rulestest.Now.Add(-48 * time.Hour)
	granted := rulestest.Now.Add(-time.Hour)
	checked := rulestest.Now.Format(time.RFC3339)
	api := model.ARN("aws", "apigateway", testRegion, "", "/apis/h00110")
	record := resource(inputAPIAuth, model.SettingType, api+"#auth", "api-h00110", "", map[string]string{model.AttrSubject: api, model.AttrAuth: "none",
		model.AttrEndpointType: "REGIONAL", model.AttrOpenRouteCount: "1", model.AttrOpenRoutes: "GET /", model.AttrCheckedAt: checked,
		model.AttrFirstPass: checked, model.AttrPassStarted: granted.Format(time.RFC3339)})
	pass := resource(inputAPIAuth, model.SettingType, arnOf(inputAPIAuth, "first-pass/"+inputAPIAuth), inputAPIAuth, "complete",
		map[string]string{model.AttrKind: model.FirstPassKind, model.AttrPassStarted: first.Format(time.RFC3339)})
	got := (apiOpen{}).Evaluate(issues.NewView(viewOf([]string{inputAPIAuth}, []model.Resource{record, pass})))
	if len(got) != 1 || !got[0].FirstPass || !got[0].PassStartedAt.Equal(granted) {
		t.Fatalf("finding = %+v; want first pass anchored at the grant %v", got, granted)
	}
}
