package collect

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// collectELB lists load balancers, target groups and target health. Target
// health is summarised per target group so a 5xx alarm can be read next to
// "3 of 4 targets unhealthy".
func collectELB(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("elbv2", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := elasticloadbalancingv2.NewFromConfig(c.env.config(c.endpointRegion), func(options *elasticloadbalancingv2.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	balancers := make(map[string]int)
	lists := 0
	var marker *string
	for {
		lists++
		page, err := api.DescribeLoadBalancers(ctx, &elasticloadbalancingv2.DescribeLoadBalancersInput{PageSize: aws.Int32(400), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, balancer := range page.LoadBalancers {
			arn := deref(balancer.LoadBalancerArn)
			state := ""
			if balancer.State != nil {
				state = string(balancer.State.Code)
			}
			resource := c.newResource(arn, "load-balancer", deref(balancer.LoadBalancerName), state)
			resource.Attributes = map[string]string{
				model.AttrID:      lastSegment(arn, ":loadbalancer/"),
				model.AttrScheme:  string(balancer.Scheme),
				model.AttrDNSName: deref(balancer.DNSName),
				model.AttrVPC:     deref(balancer.VpcId),
			}
			switch balancer.IpAddressType {
			case elbtypes.IpAddressTypeDualstack:
				resource.Attributes[model.AttrIPv6] = "yes"
			case elbtypes.IpAddressTypeDualstackWithoutPublicIpv4:
				// AWS gives it no public IPv4 address: IPv6 clients only.
				resource.Attributes[model.AttrIPv6] = "yes"
				resource.Attributes[model.AttrPublicIP] = "no"
			}
			if vpc := deref(balancer.VpcId); vpc != "" {
				resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInVPC, Target: c.ec2ARN("vpc", vpc)})
			}
			for _, zone := range balancer.AvailabilityZones {
				if subnet := deref(zone.SubnetId); subnet != "" {
					resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", subnet)})
				}
			}
			for _, group := range balancer.SecurityGroups {
				resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationSecurityGroup, Target: c.ec2ARN("security-group", group)})
			}
			if balancer.Scheme == elbtypes.LoadBalancerSchemeEnumInternetFacing {
				out.flags = append(out.flags, c.flag(arn, model.FlagPublicExposure, "Load balancer is internet-facing"))
			}
			balancers[arn] = len(out.resources)
			out.resources = append(out.resources, resource)
		}
		if marker = page.NextMarker; deref(marker) == "" {
			break
		}
	}

	// On the fast cadence (sooner than the normal health interval after the
	// last full read) only the target groups that made the unit fast are
	// read again: those unhealthy on the last read, new ones, and those a
	// change named since. The rest keep their last answer until the next
	// full read, which also finds a group that turned unhealthy.
	partial := !c.fullReadAt.IsZero() && c.now.Sub(c.fullReadAt) < c.healthInterval
	var stored map[string]model.Resource
	var changed map[string]bool
	if partial {
		stored = c.storedResources(ctx)
		changed = c.changedTargetGroups(ctx)
	}
	c.fullRead = !partial
	var groups []elbtypes.TargetGroup
	marker = nil
	for {
		lists++
		page, err := api.DescribeTargetGroups(ctx, &elasticloadbalancingv2.DescribeTargetGroupsInput{PageSize: aws.Int32(400), Marker: marker})
		if err != nil {
			return out, err
		}
		groups = append(groups, page.TargetGroups...)
		if marker = page.NextMarker; deref(marker) == "" {
			break
		}
	}
	for index, group := range groups {
		arn := deref(group.TargetGroupArn)
		resource := c.newResource(arn, "target-group", deref(group.TargetGroupName), "")
		resource.Attributes = map[string]string{model.AttrID: lastSegment(arn, ":")}
		if group.Port != nil {
			resource.Attributes[model.AttrPort] = strconv.Itoa(int(*group.Port))
		}
		if vpc := deref(group.VpcId); vpc != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInVPC, Target: c.ec2ARN("vpc", vpc)})
		}
		for _, balancer := range group.LoadBalancerArns {
			if position, ok := balancers[balancer]; ok {
				out.resources[position].Relations = append(out.resources[position].Relations, model.Relation{Type: model.RelationRoutesTo, Target: arn})
			}
		}
		if held, ok := stored[arn]; ok && held.State != "unhealthy" && held.State != "" && !changed[arn] && !changed[deref(group.TargetGroupName)] {
			resource.State = held.State
			for _, key := range []string{model.AttrTargetStates, model.AttrTargets} {
				if value := held.Attributes[key]; value != "" {
					resource.Attributes[key] = value
				}
			}
			for _, relation := range held.Relations {
				if relation.Type == model.RelationRoutesTo {
					resource.Relations = append(resource.Relations, relation)
				}
			}
			out.resources = append(out.resources, resource)
			continue
		}
		if index >= maxTargetGroupHealth {
			if index == maxTargetGroupHealth {
				out.gaps = append(out.gaps, c.capGap("DescribeTargetHealth", maxTargetGroupHealth, len(groups)))
			}
			out.resources = append(out.resources, resource)
			continue
		}
		c.tried("DescribeTargetHealth", arn)
		health, err := api.DescribeTargetHealth(ctx, &elasticloadbalancingv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(arn)})
		if err != nil {
			out.gaps = append(out.gaps, c.detailGap("DescribeTargetHealth", err))
			out.resources = append(out.resources, resource)
			continue
		}
		var targets []targetState
		for _, description := range health.TargetHealthDescriptions {
			if description.Target == nil {
				continue
			}
			target := deref(description.Target.Id)
			switch group.TargetType {
			case elbtypes.TargetTypeEnumInstance:
				target = c.ec2ARN("instance", target)
			}
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationRoutesTo, Target: target})
			entry := targetState{id: deref(description.Target.Id), state: "unknown"}
			if port := description.Target.Port; port != nil {
				entry.id += ":" + strconv.Itoa(int(*port))
			}
			if description.TargetHealth != nil {
				entry.state, entry.reason = string(description.TargetHealth.State), string(description.TargetHealth.Reason)
			}
			targets = append(targets, entry)
		}
		total, unhealthy, reason := len(targets), 0, ""
		for _, target := range targets {
			if target.state == string(elbtypes.TargetHealthStateEnumUnhealthy) {
				unhealthy++
				if reason == "" {
					reason = target.reason
				}
			}
		}
		if total > 0 {
			resource.Attributes[model.AttrTargetStates], resource.Attributes[model.AttrTargets] = targetAttributes(targets)
		}
		state := "healthy"
		if total == 0 {
			state = "empty"
		}
		if unhealthy > 0 {
			state = "unhealthy"
			status := model.HealthWarning
			if unhealthy == total {
				status = model.HealthCritical
			}
			summary := strconv.Itoa(unhealthy) + " of " + strconv.Itoa(total) + " targets unhealthy"
			if reason != "" {
				summary += " (" + plainReason(reason) + ")"
			}
			out.health = append(out.health, c.healthItem(arn, model.SourceTargetHealth, status, summary, unknownSince, arn))
		}
		resource.State = state
		out.resources = append(out.resources, resource)
		if state == "unhealthy" {
			c.partialCalls++
		}
	}
	if c.fullRead {
		c.partialCalls += lists
	} else {
		c.partialCalls = 0
	}
	return out, nil
}

// changedTargetGroups are the target groups (by ARN and name) a stored
// change of the unit's Region named since the last full read.
func (c *call) changedTargetGroups(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	if c.changes == nil {
		return out
	}
	stored, err := c.changes(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region}, c.fullReadAt.Add(-trailLateDelivery), c.now)
	if err != nil {
		return out
	}
	for _, change := range stored.Changes {
		if change.EventSource != "elasticloadbalancing.amazonaws.com" {
			continue
		}
		for _, values := range [][]string{change.Resources, change.Unresolved} {
			for _, value := range values {
				out[value] = true
			}
		}
		for _, value := range change.Fields {
			out[value] = true
		}
	}
	return out
}

// targetState is one target of a target group and its health.
type targetState struct {
	id, state, reason string
}

// targetAttributes are a target group's target counts by state, over every
// target, and the list of up to model.MaxTargetsListed targets, unhealthy
// first, then by state and ID, so the same targets always store the same.
func targetAttributes(targets []targetState) (counts, listed string) {
	byState := map[string]int{}
	for _, target := range targets {
		byState[target.state]++
	}
	states := make([]string, 0, len(byState))
	for state := range byState {
		states = append(states, state)
	}
	sort.Strings(states)
	parts := make([]string, 0, len(states))
	for _, state := range states {
		parts = append(parts, state+"="+strconv.Itoa(byState[state]))
	}
	ordered := slices.Clone(targets)
	sort.SliceStable(ordered, func(left, right int) bool {
		leftBad, rightBad := ordered[left].state == "unhealthy", ordered[right].state == "unhealthy"
		if leftBad != rightBad {
			return leftBad
		}
		if ordered[left].state != ordered[right].state {
			return ordered[left].state < ordered[right].state
		}
		return ordered[left].id < ordered[right].id
	})
	if len(ordered) > model.MaxTargetsListed {
		ordered = ordered[:model.MaxTargetsListed]
	}
	entries := make([]string, 0, len(ordered))
	for _, target := range ordered {
		entries = append(entries, strings.TrimSpace(target.id+" "+target.state+" "+target.reason))
	}
	return strings.Join(parts, ","), strings.Join(entries, "; ")
}

// plainReason renders an ELB reason code such as Target.ResponseCodeMismatch
// as "response code mismatch".
func plainReason(reason string) string {
	reason = strings.TrimPrefix(strings.TrimPrefix(reason, "Target."), "Elb.")
	words := splitCamel(reason)
	return strings.ToLower(strings.Join(words, " "))
}

func splitCamel(value string) []string {
	var words []string
	start := 0
	for index := 1; index < len(value); index++ {
		if value[index] >= 'A' && value[index] <= 'Z' && !(value[index-1] >= 'A' && value[index-1] <= 'Z') {
			words = append(words, value[start:index])
			start = index
		}
	}
	return append(words, value[start:])
}

// collectRDS lists database instances and clusters. Their events are read
// by the database-events unit, on its own cadence.
func collectRDS(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("rds", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := rds.NewFromConfig(c.env.config(c.endpointRegion), func(options *rds.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var marker *string
	for {
		page, err := api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{MaxRecords: aws.Int32(100), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, instance := range page.DBInstances {
			arn := deref(instance.DBInstanceArn)
			id := deref(instance.DBInstanceIdentifier)
			resource := c.newResource(arn, "db-instance", id, deref(instance.DBInstanceStatus))
			resource.Attributes = map[string]string{
				model.AttrID:     id,
				model.AttrEngine: deref(instance.Engine),
				model.AttrSize:   deref(instance.DBInstanceClass),
				model.AttrZone:   deref(instance.AvailabilityZone),

				model.AttrEngineVersion:     deref(instance.EngineVersion),
				model.AttrMaintenanceWindow: deref(instance.PreferredMaintenanceWindow),
			}
			if key := c.keyARN(deref(instance.KmsKeyId)); key != "" {
				resource.Attributes[model.AttrKMSKey] = key
			}
			if cluster := deref(instance.DBClusterIdentifier); cluster != "" {
				resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationMemberOf, Target: c.arn("rds", "cluster:"+cluster)})
			}
			if group := instance.DBSubnetGroup; group != nil {
				if vpc := deref(group.VpcId); vpc != "" {
					resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInVPC, Target: c.ec2ARN("vpc", vpc)})
					resource.Attributes[model.AttrVPC] = vpc
				}
				for _, subnet := range group.Subnets {
					if id := deref(subnet.SubnetIdentifier); id != "" {
						resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInSubnet, Target: c.ec2ARN("subnet", id)})
					}
				}
			}
			for _, group := range instance.VpcSecurityGroups {
				if id := deref(group.VpcSecurityGroupId); id != "" {
					resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationSecurityGroup, Target: c.ec2ARN("security-group", id)})
				}
			}
			tags := make(map[string]string, len(instance.TagList))
			for _, tag := range instance.TagList {
				if key := deref(tag.Key); key != "" {
					tags[key] = deref(tag.Value)
				}
			}
			c.applyTags(&resource, tags)
			resource.Attributes[model.AttrPublic] = "no"
			if derefBool(instance.PubliclyAccessible) {
				resource.Attributes[model.AttrPublic] = "yes"
			}
			if instance.Endpoint != nil && instance.Endpoint.Port != nil {
				resource.Attributes[model.AttrPort] = strconv.Itoa(int(*instance.Endpoint.Port))
			}
			if derefBool(instance.PubliclyAccessible) {
				out.flags = append(out.flags, c.flag(arn, model.FlagPublicExposure, "Database is publicly accessible"))
			}
			if !derefBool(instance.StorageEncrypted) {
				out.flags = append(out.flags, c.flag(arn, model.FlagEncryptionOff, "Database storage is not encrypted"))
			}
			if status := deref(instance.DBInstanceStatus); status != "" && status != "available" {
				out.health = append(out.health, c.healthItem(arn, model.SourceDatabaseEvent, model.HealthWarning, "Database status: "+strings.ReplaceAll(status, "-", " "), unknownSince, ""))
			}
			out.resources = append(out.resources, resource)
		}
		if marker = page.Marker; deref(marker) == "" {
			break
		}
	}

	marker = nil
	for {
		page, err := api.DescribeDBClusters(ctx, &rds.DescribeDBClustersInput{MaxRecords: aws.Int32(100), Marker: marker})
		if err != nil {
			out.gaps = append(out.gaps, c.detailGap("DescribeDBClusters", err))
			break
		}
		for _, cluster := range page.DBClusters {
			arn := deref(cluster.DBClusterArn)
			id := deref(cluster.DBClusterIdentifier)
			resource := c.newResource(arn, "db-cluster", id, deref(cluster.Status))
			resource.Attributes = map[string]string{model.AttrID: id, model.AttrEngine: deref(cluster.Engine), model.AttrEngineVersion: deref(cluster.EngineVersion),
				model.AttrMaintenanceWindow: deref(cluster.PreferredMaintenanceWindow), model.AttrGlobalCluster: deref(cluster.GlobalClusterIdentifier)}
			tags := make(map[string]string, len(cluster.TagList))
			for _, tag := range cluster.TagList {
				if key := deref(tag.Key); key != "" {
					tags[key] = deref(tag.Value)
				}
			}
			c.applyTags(&resource, tags)
			if !derefBool(cluster.StorageEncrypted) {
				out.flags = append(out.flags, c.flag(arn, model.FlagEncryptionOff, "Database cluster storage is not encrypted"))
			}
			out.resources = append(out.resources, resource)
		}
		if marker = page.Marker; deref(marker) == "" {
			break
		}
	}

	return out, nil
}
