package collect

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	autoscalingtypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

func ec2Client(c *call) (*ec2.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("ec2", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return ec2.NewFromConfig(c.env.config(c.endpointRegion), func(options *ec2.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

func ec2Tags(tags []ec2types.Tag) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	out := make(map[string]string, len(tags))
	for _, tag := range tags {
		if key := deref(tag.Key); key != "" {
			out[key] = deref(tag.Value)
		}
	}
	return out
}

// nameTag is the Name tag value, used as the display name only while the
// Name tag is allowlisted; otherwise, or without one, the fallback ID.
func (c *call) nameTag(tags []ec2types.Tag, fallback string) string {
	if !model.TagAllowed(c.allowlist, model.NameTagKey) {
		return fallback
	}
	for _, tag := range tags {
		if deref(tag.Key) == model.NameTagKey && deref(tag.Value) != "" {
			return deref(tag.Value)
		}
	}
	return fallback
}

func (c *call) ec2ARN(kind, id string) string {
	return c.arn("ec2", kind+"/"+id)
}

// collectEC2 lists instances and their status checks. A failed status read
// keeps the inventory and names the gap.
func collectEC2(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := ec2Client(c)
	if err != nil {
		return out, err
	}
	var token *string
	for {
		page, err := api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, reservation := range page.Reservations {
			for _, instance := range reservation.Instances {
				id := deref(instance.InstanceId)
				if id == "" {
					continue
				}
				state := ""
				if instance.State != nil {
					state = string(instance.State.Name)
				}
				resource := c.newResource(c.ec2ARN("instance", id), "instance", c.nameTag(instance.Tags, id), state)
				resource.Attributes = map[string]string{
					model.AttrID:   id,
					model.AttrVPC:  deref(instance.VpcId),
					model.AttrSize: string(instance.InstanceType),
				}
				if instance.Placement != nil {
					resource.Attributes[model.AttrZone] = deref(instance.Placement.AvailabilityZone)
				}
				if vpc := deref(instance.VpcId); vpc != "" {
					resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInVPC, Target: c.ec2ARN("vpc", vpc)})
				}
				if subnet := deref(instance.SubnetId); subnet != "" {
					resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", subnet)})
				}
				for _, group := range instance.SecurityGroups {
					if id := deref(group.GroupId); id != "" {
						resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationSecurityGroup, Target: c.ec2ARN("security-group", id)})
					}
				}
				c.applyTags(&resource, ec2Tags(instance.Tags))
				if instanceHasIPv6(instance) {
					resource.Attributes[model.AttrIPv6] = "yes"
				}
				if deref(instance.PublicIpAddress) != "" {
					resource.Attributes[model.AttrPublicIP] = "yes"
					out.flags = append(out.flags, c.flag(resource.ARN, model.FlagPublicExposure, "Instance has a public IP address"))
				}
				out.resources = append(out.resources, resource)
			}
		}
		token = page.NextToken
		if deref(token) == "" {
			break
		}
	}

	token = nil
	for {
		page, err := api.DescribeInstanceStatus(ctx, &ec2.DescribeInstanceStatusInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			out.gaps = append(out.gaps, c.detailGap("DescribeInstanceStatus", err))
			break
		}
		for _, status := range page.InstanceStatuses {
			arn := c.ec2ARN("instance", deref(status.InstanceId))
			system := status.SystemStatus != nil && status.SystemStatus.Status == ec2types.SummaryStatusImpaired
			instance := status.InstanceStatus != nil && status.InstanceStatus.Status == ec2types.SummaryStatusImpaired
			switch {
			case system && instance:
				out.health = append(out.health, c.healthItem(arn, model.SourceInstanceStatus, model.HealthCritical, "System and instance status checks failing", unknownSince, ""))
			case system:
				out.health = append(out.health, c.healthItem(arn, model.SourceInstanceStatus, model.HealthCritical, "System status check failing", unknownSince, ""))
			case instance:
				out.health = append(out.health, c.healthItem(arn, model.SourceInstanceStatus, model.HealthCritical, "Instance status check failing", unknownSince, ""))
			}
			for _, event := range status.Events {
				out.health = append(out.health, c.healthItem(arn, model.SourceInstanceStatus, model.HealthWarning,
					"Scheduled event: "+strings.ReplaceAll(string(event.Code), "-", " "), derefTime(event.NotBefore), ""))
			}
		}
		token = page.NextToken
		if deref(token) == "" {
			break
		}
	}
	return out, nil
}

// instanceHasIPv6 reports whether an instance holds an IPv6 address on any
// of its network interfaces.
func instanceHasIPv6(instance ec2types.Instance) bool {
	if deref(instance.Ipv6Address) != "" {
		return true
	}
	for _, networkInterface := range instance.NetworkInterfaces {
		if len(networkInterface.Ipv6Addresses) > 0 {
			return true
		}
	}
	return false
}

// internetRoutes says whether a route table reaches the internet, for
// IPv4 and for IPv6: "yes" when the default route (0.0.0.0/0, ::/0) goes
// to an internet gateway and is active, "partial" when only a narrower
// destination (or a prefix list) does, "no" otherwise. A blackhole route
// carries nothing, and an egress-only gateway takes no inbound traffic.
func internetRoutes(routes []ec2types.Route) (ipv4, ipv6 string) {
	ipv4, ipv6 = "no", "no"
	mark := func(current *string, destination, defaultRoute string) {
		switch {
		case destination == defaultRoute:
			*current = "yes"
		case *current == "no":
			*current = "partial"
		}
	}
	for _, route := range routes {
		if !strings.HasPrefix(deref(route.GatewayId), "igw-") || route.State == ec2types.RouteStateBlackhole {
			continue
		}
		if destination := deref(route.DestinationCidrBlock); destination != "" {
			mark(&ipv4, destination, "0.0.0.0/0")
		}
		if destination := deref(route.DestinationIpv6CidrBlock); destination != "" {
			mark(&ipv6, destination, "::/0")
		}
		if deref(route.DestinationPrefixListId) != "" {
			mark(&ipv4, "prefix-list", "0.0.0.0/0")
		}
	}
	return ipv4, ipv6
}

// interfaceHasPublicIP reports whether any of a network interface's
// addresses, primary or secondary, has a public IP or an Elastic IP.
func interfaceHasPublicIP(networkInterface ec2types.NetworkInterface) bool {
	if networkInterface.Association != nil && deref(networkInterface.Association.PublicIp) != "" {
		return true
	}
	for _, address := range networkInterface.PrivateIpAddresses {
		if address.Association != nil && deref(address.Association.PublicIp) != "" {
			return true
		}
	}
	return false
}

// ingressRules lists a security group's inbound rules, one per peer: an
// IPv4 or IPv6 range, a prefix list or another group (with its account
// when that is not the group's own).
func ingressRules(permissions []ec2types.IpPermission, account string) []model.PortRule {
	var out []model.PortRule
	for _, permission := range permissions {
		base := model.PortRule{Protocol: model.ProtocolName(deref(permission.IpProtocol)), FromPort: -1, ToPort: -1}
		if permission.FromPort != nil {
			base.FromPort = int(*permission.FromPort)
		}
		if permission.ToPort != nil {
			base.ToPort = int(*permission.ToPort)
		}
		for _, ipRange := range permission.IpRanges {
			rule := base
			rule.CIDR = deref(ipRange.CidrIp)
			out = append(out, rule)
		}
		for _, ipRange := range permission.Ipv6Ranges {
			rule := base
			rule.CIDR = deref(ipRange.CidrIpv6)
			out = append(out, rule)
		}
		for _, list := range permission.PrefixListIds {
			rule := base
			rule.PrefixList = deref(list.PrefixListId)
			out = append(out, rule)
		}
		for _, pair := range permission.UserIdGroupPairs {
			rule := base
			rule.Group = deref(pair.GroupId)
			if user := deref(pair.UserId); user != "" && user != account {
				rule.Group = user + "/" + rule.Group
			}
			out = append(out, rule)
		}
	}
	return out
}

// adminPorts are the ports a world-open ingress rule must not expose.
var adminPorts = []int32{22, 3389}

func openToWorld(permission ec2types.IpPermission) bool {
	for _, ipRange := range permission.IpRanges {
		if deref(ipRange.CidrIp) == "0.0.0.0/0" {
			return true
		}
	}
	for _, ipRange := range permission.Ipv6Ranges {
		if deref(ipRange.CidrIpv6) == "::/0" {
			return true
		}
	}
	return false
}

func exposesAdminPort(permission ec2types.IpPermission) (int32, bool) {
	protocol := deref(permission.IpProtocol)
	if protocol != "tcp" && protocol != "-1" && protocol != "6" {
		return 0, false
	}
	if protocol == "-1" {
		return adminPorts[0], true
	}
	from, to := derefInt32(permission.FromPort), derefInt32(permission.ToPort)
	for _, port := range adminPorts {
		if from <= port && port <= to {
			return port, true
		}
	}
	return 0, false
}

// collectVPC lists the network: VPCs, subnets, route tables, gateways,
// security groups, network interfaces and endpoints.
func collectVPC(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := ec2Client(c)
	if err != nil {
		return out, err
	}
	inVPC := c.inVPC
	// The default VPCs of the Region, so the internet gateway attached to
	// one is marked as part of the network AWS created.
	defaultVPCs := map[string]bool{}

	var token *string
	for {
		page, err := api.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, vpc := range page.Vpcs {
			id := deref(vpc.VpcId)
			resource := c.newResource(c.ec2ARN("vpc", id), "vpc", c.nameTag(vpc.Tags, id), string(vpc.State))
			resource.Attributes = map[string]string{model.AttrID: id}
			if derefBool(vpc.IsDefault) {
				resource.Attributes[model.AttrDefault] = "yes"
				defaultVPCs[id] = true
			}
			// A VPC another account shares in through RAM is listed here
			// too; it counts against its owner's quota, not this one's.
			if owner := deref(vpc.OwnerId); owner != "" && owner != c.unit.Account {
				resource.Attributes[model.AttrOwnerAccount] = owner
			}
			c.applyTags(&resource, ec2Tags(vpc.Tags))
			out.resources = append(out.resources, resource)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}

	token = nil
	for {
		page, err := api.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, subnet := range page.Subnets {
			id := deref(subnet.SubnetId)
			resource := c.newResource(c.ec2ARN("subnet", id), "subnet", c.nameTag(subnet.Tags, id), string(subnet.State))
			resource.Attributes = map[string]string{model.AttrID: id, model.AttrZone: deref(subnet.AvailabilityZone)}
			if derefBool(subnet.DefaultForAz) {
				resource.Attributes[model.AttrDefault] = "yes"
			}
			inVPC(&resource, deref(subnet.VpcId))
			c.applyTags(&resource, ec2Tags(subnet.Tags))
			out.resources = append(out.resources, resource)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}

	token = nil
	for {
		page, err := api.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{MaxResults: aws.Int32(100), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, table := range page.RouteTables {
			out.resources = append(out.resources, c.routeTable(table))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}

	token = nil
	for {
		page, err := api.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, gateway := range page.InternetGateways {
			id := deref(gateway.InternetGatewayId)
			resource := c.newResource(c.ec2ARN("internet-gateway", id), "internet-gateway", c.nameTag(gateway.Tags, id), "")
			resource.Attributes = map[string]string{model.AttrID: id}
			for _, attachment := range gateway.Attachments {
				if vpc := deref(attachment.VpcId); vpc != "" {
					resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: c.ec2ARN("vpc", vpc)})
					if defaultVPCs[vpc] {
						resource.Attributes[model.AttrDefault] = "yes"
					}
				}
			}
			c.applyTags(&resource, ec2Tags(gateway.Tags))
			out.resources = append(out.resources, resource)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}

	token = nil
	for {
		page, err := api.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, gateway := range page.NatGateways {
			id := deref(gateway.NatGatewayId)
			resource := c.newResource(c.ec2ARN("natgateway", id), "nat-gateway", c.nameTag(gateway.Tags, id), string(gateway.State))
			resource.Attributes = map[string]string{model.AttrID: id}
			inVPC(&resource, deref(gateway.VpcId))
			if subnet := deref(gateway.SubnetId); subnet != "" {
				resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", subnet)})
			}
			c.applyTags(&resource, ec2Tags(gateway.Tags))
			out.resources = append(out.resources, resource)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}

	token = nil
	groupsFrom := len(out.resources)
	for {
		page, err := api.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, group := range page.SecurityGroups {
			resource, flags := c.securityGroup(group)
			out.resources = append(out.resources, resource)
			out.flags = append(out.flags, flags...)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	lists := c.readPrefixLists(ctx, api, referencedPrefixLists(out.resources[groupsFrom:]))
	out.resources = append(out.resources, lists.resources...)
	if lists.describeErr != nil {
		out.gaps = append(out.gaps, c.detailGap("DescribeManagedPrefixLists", lists.describeErr))
	}
	for _, err := range lists.entryErrs {
		out.gaps = append(out.gaps, c.detailGap("GetManagedPrefixListEntries", err))
	}

	token = nil
	for {
		page, err := api.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, networkInterface := range page.NetworkInterfaces {
			out.resources = append(out.resources, c.networkInterface(networkInterface))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}

	token = nil
	for {
		page, err := api.DescribeVpcEndpoints(ctx, &ec2.DescribeVpcEndpointsInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, endpoint := range page.VpcEndpoints {
			id := deref(endpoint.VpcEndpointId)
			resource := c.newResource(c.ec2ARN("vpc-endpoint", id), "vpc-endpoint", deref(endpoint.ServiceName), string(endpoint.State))
			resource.Attributes = map[string]string{model.AttrID: id}
			inVPC(&resource, deref(endpoint.VpcId))
			for _, subnet := range endpoint.SubnetIds {
				resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", subnet)})
			}
			c.applyTags(&resource, ec2Tags(endpoint.Tags))
			out.resources = append(out.resources, resource)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	return out, nil
}

// inVPC relates a resource to its VPC and records the VPC's ID.
func (c *call) inVPC(resource *model.Resource, vpc string) {
	if vpc != "" {
		resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInVPC, Target: c.ec2ARN("vpc", vpc)})
		if resource.Attributes == nil {
			resource.Attributes = map[string]string{}
		}
		resource.Attributes[model.AttrVPC] = vpc
	}
}

// networkInterface is one network interface as the network read stores it.
func (c *call) networkInterface(networkInterface ec2types.NetworkInterface) model.Resource {
	id := deref(networkInterface.NetworkInterfaceId)
	resource := c.newResource(c.ec2ARN("network-interface", id), "network-interface", id, string(networkInterface.Status))
	resource.Attributes = map[string]string{model.AttrID: id, model.AttrZone: deref(networkInterface.AvailabilityZone)}
	c.inVPC(&resource, deref(networkInterface.VpcId))
	if subnet := deref(networkInterface.SubnetId); subnet != "" {
		resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", subnet)})
	}
	for _, group := range networkInterface.Groups {
		if groupID := deref(group.GroupId); groupID != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationSecurityGroup, Target: c.ec2ARN("security-group", groupID)})
		}
	}
	if networkInterface.Attachment != nil {
		if instance := deref(networkInterface.Attachment.InstanceId); instance != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: c.ec2ARN("instance", instance)})
		}
	}
	if interfaceHasPublicIP(networkInterface) {
		resource.Attributes[model.AttrPublicIP] = "yes"
	}
	if len(networkInterface.Ipv6Addresses) > 0 {
		resource.Attributes[model.AttrIPv6] = "yes"
	}
	resource.Attributes[model.AttrInterfaceType] = string(networkInterface.InterfaceType)
	if derefBool(networkInterface.RequesterManaged) {
		resource.Attributes[model.AttrRequester] = deref(networkInterface.RequesterId)
	}
	c.applyTags(&resource, ec2Tags(networkInterface.TagSet))
	return resource
}

// routeTable is one route table as the network read stores it.
func (c *call) routeTable(table ec2types.RouteTable) model.Resource {
	id := deref(table.RouteTableId)
	resource := c.newResource(c.ec2ARN("route-table", id), "route-table", c.nameTag(table.Tags, id), "")
	resource.Attributes = map[string]string{model.AttrID: id}
	c.inVPC(&resource, deref(table.VpcId))
	for _, association := range table.Associations {
		if derefBool(association.Main) {
			resource.Attributes[model.AttrDefault] = "yes"
		}
		if subnet := deref(association.SubnetId); subnet != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: c.ec2ARN("subnet", subnet)})
		}
	}
	resource.Attributes[model.AttrIGWRoute], resource.Attributes[model.AttrIGWRoute6] = internetRoutes(table.Routes)
	for _, route := range table.Routes {
		if gateway := deref(route.GatewayId); strings.HasPrefix(gateway, "igw-") {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationRoutesTo, Target: c.ec2ARN("internet-gateway", gateway)})
		}
		if nat := deref(route.NatGatewayId); nat != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationRoutesTo, Target: c.ec2ARN("natgateway", nat)})
		}
	}
	c.applyTags(&resource, ec2Tags(table.Tags))
	return resource
}

// securityGroup is one security group as the network read stores it, with
// the flag of an administration port open to the internet.
func (c *call) securityGroup(group ec2types.SecurityGroup) (model.Resource, []model.SecurityFlag) {
	id := deref(group.GroupId)
	resource := c.newResource(c.ec2ARN("security-group", id), "security-group", deref(group.GroupName), "")
	resource.Attributes = map[string]string{model.AttrID: id, model.AttrIngress: model.EncodePortRules(ingressRules(group.IpPermissions, c.unit.Account))}
	// Every VPC has one group named "default" that AWS made with it and
	// that cannot be renamed; no other group may take that name.
	if deref(group.GroupName) == "default" {
		resource.Attributes[model.AttrDefault] = "yes"
	}
	c.inVPC(&resource, deref(group.VpcId))
	c.applyTags(&resource, ec2Tags(group.Tags))
	var flags []model.SecurityFlag
	for _, permission := range group.IpPermissions {
		if !openToWorld(permission) {
			continue
		}
		if port, ok := exposesAdminPort(permission); ok {
			flags = append(flags, c.flag(resource.ARN, model.FlagAdminPortOpen, "Port "+strconv.Itoa(int(port))+" is open to the internet"))
			break
		}
	}
	return resource, flags
}

// ec2FilterSize is the most values one EC2 filter takes.
const ec2FilterSize = 200

// readNetworkNamed re-reads the named security groups (with the prefix
// lists they refer to), prefix lists, route tables and network interfaces
// of the network read, by ID, and the interfaces attached to the named
// instances.
func readNetworkNamed(ctx context.Context, c *call, arns []string, current snapshot.Generation) (result, map[string]bool, error) {
	var out result
	asked := askedSet(arns)
	api, err := ec2Client(c)
	if err != nil {
		return out, asked, err
	}
	// A filter by ID, not a list of IDs: a group deleted since the event
	// is simply not in the answer, where a list of IDs fails the call.
	for _, batch := range chunks(idsOf(arns, "security-group"), ec2FilterSize) {
		var token *string
		groupsFrom := len(out.resources)
		for {
			page, err := api.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{MaxResults: aws.Int32(1000), NextToken: token,
				Filters: []ec2types.Filter{{Name: aws.String("group-id"), Values: batch}}})
			if err != nil {
				return out, asked, err
			}
			for _, group := range page.SecurityGroups {
				resource, flags := c.securityGroup(group)
				out.resources = append(out.resources, resource)
				out.flags = append(out.flags, flags...)
			}
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
		lists := c.readPrefixLists(ctx, api, referencedPrefixLists(out.resources[groupsFrom:]))
		for _, list := range lists.resources {
			asked[list.ARN] = true
		}
		out.resources = append(out.resources, lists.resources...)
		if lists.describeErr != nil {
			out.gaps = append(out.gaps, c.detailGap("DescribeManagedPrefixLists", lists.describeErr))
		}
		for _, err := range lists.entryErrs {
			out.gaps = append(out.gaps, c.detailGap("GetManagedPrefixListEntries", err))
		}
	}
	// Prefix lists named on their own that no re-read group referred to.
	var lists []string
	for _, id := range idsOf(arns, "prefix-list") {
		if !slices.ContainsFunc(out.resources, func(resource model.Resource) bool { return resource.ARN == c.ec2ARN("prefix-list", id) }) {
			lists = append(lists, id)
		}
	}
	if read := c.prefixListsByID(ctx, api, lists); len(lists) > 0 {
		out.resources = append(out.resources, read.resources...)
		if read.describeErr != nil {
			out.gaps = append(out.gaps, c.detailGap("DescribeManagedPrefixLists", read.describeErr))
		}
		for _, err := range read.entryErrs {
			out.gaps = append(out.gaps, c.detailGap("GetManagedPrefixListEntries", err))
		}
	}
	for _, batch := range chunks(idsOf(arns, "route-table"), ec2FilterSize) {
		var token *string
		for {
			page, err := api.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{MaxResults: aws.Int32(100), NextToken: token,
				Filters: []ec2types.Filter{{Name: aws.String("route-table-id"), Values: batch}}})
			if err != nil {
				return out, asked, err
			}
			for _, table := range page.RouteTables {
				out.resources = append(out.resources, c.routeTable(table))
			}
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
	}
	for _, batch := range chunks(idsOf(arns, "network-interface"), ec2FilterSize) {
		interfaces, err := interfacesByID(ctx, api, batch)
		if err != nil {
			return out, asked, err
		}
		for _, networkInterface := range interfaces {
			out.resources = append(out.resources, c.networkInterface(networkInterface))
		}
	}
	instances := slices.DeleteFunc(idsOf(arns, "instance"), func(id string) bool { return !ec2IDShaped(id, "i") })
	if len(instances) > 0 {
		// The answer is the whole truth for every interface the stored read
		// has on a named instance: one no longer attached is gone from it.
		named := map[string]bool{}
		for _, id := range instances {
			named[c.ec2ARN("instance", id)] = true
		}
		for _, resource := range current.Resources {
			if resource.Type != "network-interface" {
				continue
			}
			for _, relation := range resource.Relations {
				if relation.Type == model.RelationAttachedTo && named[relation.Target] {
					asked[resource.ARN] = true
				}
			}
		}
	}
	for _, batch := range chunks(instances, ec2FilterSize) {
		var token *string
		for {
			page, err := api.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{MaxResults: aws.Int32(1000), NextToken: token,
				Filters: []ec2types.Filter{{Name: aws.String("attachment.instance-id"), Values: batch}}})
			if err != nil {
				return out, asked, err
			}
			for _, networkInterface := range page.NetworkInterfaces {
				resource := c.networkInterface(networkInterface)
				asked[resource.ARN] = true
				out.resources = append(out.resources, resource)
			}
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
	}
	return out, asked, nil
}

// prefixListRefused are EC2's answers to a read of prefix lists that names
// one it does not know, or one that is not a prefix list ID: the whole
// call fails.
var prefixListRefused = []string{"InvalidPrefixListID.NotFound", "InvalidPrefixListId.Malformed"}

// prefixListsByID reads prefix lists by ID, as readPrefixLists does, with
// one filtered list: a list deleted since it was named is not in the
// answer and is left out (deleted). A batch EC2 still refuses is asked one
// list at a time, and one AWS refuses is left out.
func (c *call) prefixListsByID(ctx context.Context, api *ec2.Client, ids []string) prefixListRead {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !ec2IDShaped(id, "pl") })
	read := c.readPrefixListsBy(ctx, api, ids, true)
	switch {
	case !prefixListMissing(read.describeErr):
		return read
	case len(ids) == 1:
		return prefixListRead{}
	}
	var out prefixListRead
	for _, id := range ids {
		one := c.readPrefixListsBy(ctx, api, []string{id}, true)
		if prefixListMissing(one.describeErr) {
			continue
		}
		out.resources = append(out.resources, one.resources...)
		out.entryErrs = append(out.entryErrs, one.entryErrs...)
		if one.describeErr != nil && out.describeErr == nil {
			out.describeErr = one.describeErr
		}
	}
	return out
}

// prefixListMissing reports EC2 refusing a prefix list ID: unknown or
// malformed.
func prefixListMissing(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && slices.Contains(prefixListRefused, awsCode(apiErr.ErrorCode()))
}

// interfaceMalformed is EC2's answer to a read of interfaces that names
// one with an ID that is not an interface ID at all: the whole call fails,
// a filter by ID too.
const interfaceMalformed = "InvalidNetworkInterfaceId.Malformed"

// interfacesByID reads network interfaces by ID: one filtered list per
// batch, so an interface deleted since the event is simply not in the
// answer (gone), where a list of IDs fails the call once for each deleted
// one. Only IDs of the shape EC2 issues are asked. A batch EC2 still
// refuses as malformed is asked one ID at a time, and the refused one is
// left out, so the other interfaces are still read.
func interfacesByID(ctx context.Context, api *ec2.Client, ids []string) ([]ec2types.NetworkInterface, error) {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !ec2IDShaped(id, "eni") })
	if len(ids) == 0 {
		return nil, nil
	}
	var out []ec2types.NetworkInterface
	var token *string
	for {
		page, err := api.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{MaxResults: aws.Int32(1000), NextToken: token,
			Filters: []ec2types.Filter{{Name: aws.String("network-interface-id"), Values: ids}}})
		if err != nil {
			var apiErr smithy.APIError
			if !errors.As(err, &apiErr) || awsCode(apiErr.ErrorCode()) != interfaceMalformed {
				return nil, err
			}
			if len(ids) == 1 {
				return nil, nil
			}
			out = out[:0]
			for _, id := range ids {
				found, err := interfacesByID(ctx, api, []string{id})
				if err != nil {
					return nil, err
				}
				out = append(out, found...)
			}
			return out, nil
		}
		out = append(out, page.NetworkInterfaces...)
		if token = page.NextToken; deref(token) == "" {
			return out, nil
		}
	}
}

// ec2IDShaped reports an EC2 ID of the shape AWS issues for its prefix:
// the prefix, a hyphen and 8 or 17 lowercase hex digits. A hidden name
// (HIDDEN_DUE_TO_SECURITY_REASONS), an address or a forged value is not.
func ec2IDShaped(id, prefix string) bool {
	rest, found := strings.CutPrefix(id, prefix+"-")
	return found && changes.EC2HexID(rest)
}

func collectAutoScaling(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("autoscaling", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := autoscaling.NewFromConfig(c.env.config(c.endpointRegion), func(options *autoscaling.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var token *string
	for {
		page, err := api.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{MaxRecords: aws.Int32(100), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, group := range page.AutoScalingGroups {
			out.resources = append(out.resources, c.autoScalingGroup(group, &out))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	return out, nil
}

func (c *call) autoScalingGroup(group autoscalingtypes.AutoScalingGroup, out *result) model.Resource {
	name := deref(group.AutoScalingGroupName)
	arn := deref(group.AutoScalingGroupARN)
	if arn == "" {
		arn = c.arn("autoscaling", "autoScalingGroup:*:autoScalingGroupName/"+name)
	}
	resource := c.newResource(arn, "auto-scaling-group", name, deref(group.Status))
	running := 0
	for _, instance := range group.Instances {
		id := deref(instance.InstanceId)
		resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationContains, Target: c.ec2ARN("instance", id)})
		if instance.LifecycleState == autoscalingtypes.LifecycleStateInService {
			running++
		}
		if strings.EqualFold(deref(instance.HealthStatus), "Unhealthy") {
			out.health = append(out.health, c.healthItem(c.ec2ARN("instance", id), model.SourceInstanceStatus, model.HealthWarning,
				"Auto Scaling marked the instance unhealthy", unknownSince, arn))
		}
	}
	for _, subnet := range strings.Split(deref(group.VPCZoneIdentifier), ",") {
		if subnet = strings.TrimSpace(subnet); subnet != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", subnet)})
		}
	}
	for _, targetGroup := range group.TargetGroupARNs {
		resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: targetGroup})
	}
	resource.Attributes = map[string]string{
		model.AttrID:      name,
		model.AttrDesired: strconv.Itoa(int(derefInt32(group.DesiredCapacity))),
		model.AttrRunning: strconv.Itoa(running),
	}
	tags := make(map[string]string, len(group.Tags))
	for _, tag := range group.Tags {
		if key := deref(tag.Key); key != "" {
			tags[key] = deref(tag.Value)
		}
	}
	c.applyTags(&resource, tags)
	return resource
}
