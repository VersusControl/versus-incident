package collect

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigateway"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/rds"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// The exposure units read what the exposure rules follow from the internet
// to a resource, each as a unit of its own so a read an install's policy
// denies leaves only its own rule not assessed: network ACLs, the
// listeners of internet-facing load balancers, function URLs, the
// authorization of API routes, and snapshots, images and database
// snapshots shared with everyone. Every read is free; none runs on the
// health cadence.
const (
	serviceNetworkACLs  = "network-acls"
	serviceListeners    = "elb-listeners"
	serviceFunctionURLs = "lambda-urls"
	serviceAPIAuth      = "api-gateway-auth"
	servicePublicImages = "public-images"
	serviceDBSnapshots  = "rds-snapshots"
)

// AuthInterval is how often function URLs and API authorization are read
// in full. They are read per function and per API, so they run daily; a
// change to a function URL or an API re-reads them sooner through the
// change feed.
const AuthInterval = 24 * time.Hour

// Detail caps of the exposure units.
const (
	maxListenerReads    = 100
	maxFunctionURLReads = 200
	maxAPIReads         = 50
	maxSnapshotReads    = 100
)

// collectNetworkACLs lists the Region's network ACLs with their entries and
// the subnets each covers.
func collectNetworkACLs(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := ec2Client(c)
	if err != nil {
		return out, err
	}
	var token *string
	for {
		page, err := api.DescribeNetworkAcls(ctx, &ec2.DescribeNetworkAclsInput{MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, acl := range page.NetworkAcls {
			out.resources = append(out.resources, c.networkACL(acl))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	return out, nil
}

// networkACL is one network ACL as the network ACL read stores it.
func (c *call) networkACL(acl ec2types.NetworkAcl) model.Resource {
	id := deref(acl.NetworkAclId)
	resource := c.newResource(c.ec2ARN("network-acl", id), "network-acl", c.nameTag(acl.Tags, id), "")
	resource.Attributes = map[string]string{model.AttrID: id, model.AttrEntries: model.EncodePortRules(aclEntries(acl.Entries))}
	if derefBool(acl.IsDefault) {
		resource.Attributes[model.AttrDefault] = "yes"
	}
	if vpc := deref(acl.VpcId); vpc != "" {
		resource.Attributes[model.AttrVPC] = vpc
		resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationInVPC, Target: c.ec2ARN("vpc", vpc)})
	}
	for _, association := range acl.Associations {
		if subnet := deref(association.SubnetId); subnet != "" {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: c.ec2ARN("subnet", subnet)})
		}
	}
	c.applyTags(&resource, ec2Tags(acl.Tags))
	return resource
}

// readNetworkACLsNamed re-reads the named network ACLs, by ID.
func readNetworkACLsNamed(ctx context.Context, c *call, arns []string, _ snapshot.Generation) (result, map[string]bool, error) {
	var out result
	asked := askedSet(arns)
	api, err := ec2Client(c)
	if err != nil {
		return out, asked, err
	}
	for _, batch := range chunks(idsOf(arns, "network-acl"), ec2FilterSize) {
		var token *string
		for {
			page, err := api.DescribeNetworkAcls(ctx, &ec2.DescribeNetworkAclsInput{MaxResults: aws.Int32(1000), NextToken: token,
				Filters: []ec2types.Filter{{Name: aws.String("network-acl-id"), Values: batch}}})
			if err != nil {
				return out, asked, err
			}
			for _, acl := range page.NetworkAcls {
				out.resources = append(out.resources, c.networkACL(acl))
			}
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
	}
	return out, asked, nil
}

// aclEntries are a network ACL's entries in rule-number order, the order
// AWS evaluates them in.
func aclEntries(entries []ec2types.NetworkAclEntry) []model.PortRule {
	out := make([]model.PortRule, 0, len(entries))
	for _, entry := range entries {
		rule := model.PortRule{Egress: derefBool(entry.Egress), Number: int(derefInt32(entry.RuleNumber)),
			Deny: entry.RuleAction == ec2types.RuleActionDeny, Protocol: model.ProtocolName(deref(entry.Protocol)), FromPort: -1, ToPort: -1}
		if entry.PortRange != nil {
			rule.FromPort, rule.ToPort = int(derefInt32(entry.PortRange.From)), int(derefInt32(entry.PortRange.To))
		}
		rule.CIDR = deref(entry.CidrBlock)
		if rule.CIDR == "" {
			rule.CIDR = deref(entry.Ipv6CidrBlock)
		}
		out = append(out, rule)
	}
	sort.SliceStable(out, func(left, right int) bool {
		if out[left].Egress != out[right].Egress {
			return !out[left].Egress
		}
		return out[left].Number < out[right].Number
	})
	return out
}

// collectListeners lists the listeners of the Region's internet-facing load
// balancers: the ports the internet reaches them on. An internal load
// balancer is not read.
func collectListeners(ctx context.Context, c *call) (result, error) {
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
	var public []string
	var marker *string
	for {
		page, err := api.DescribeLoadBalancers(ctx, &elasticloadbalancingv2.DescribeLoadBalancersInput{PageSize: aws.Int32(400), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, balancer := range page.LoadBalancers {
			if balancer.Scheme == elbtypes.LoadBalancerSchemeEnumInternetFacing {
				public = append(public, deref(balancer.LoadBalancerArn))
			}
		}
		if marker = page.NextMarker; deref(marker) == "" {
			break
		}
	}
	for index, balancer := range public {
		if index >= maxListenerReads {
			out.gaps = append(out.gaps, c.capGap("DescribeListeners", maxListenerReads, len(public)))
			break
		}
		marker = nil
		for {
			c.tried("DescribeListeners")
			page, err := api.DescribeListeners(ctx, &elasticloadbalancingv2.DescribeListenersInput{LoadBalancerArn: aws.String(balancer), Marker: marker})
			if err != nil {
				out.gaps = append(out.gaps, c.detailGap("DescribeListeners", err))
				break
			}
			for _, listener := range page.Listeners {
				port := int(derefInt32(listener.Port))
				record := c.newResource(deref(listener.ListenerArn), model.SettingType, string(listener.Protocol)+":"+strconv.Itoa(port), "")
				record.Attributes = map[string]string{model.AttrSubject: balancer, model.AttrPort: strconv.Itoa(port), model.AttrProtocol: string(listener.Protocol)}
				if groups := forwardTargets(listener.DefaultActions); groups != "" {
					record.Attributes[model.AttrTargetGroups] = groups
				}
				out.resources = append(out.resources, record)
			}
			if marker = page.NextMarker; deref(marker) == "" {
				break
			}
		}
	}
	return out, nil
}

// forwardTargets lists, sorted and comma-separated, the target groups a
// listener's default actions forward to.
func forwardTargets(actions []elbtypes.Action) string {
	var groups []string
	for _, action := range actions {
		if arn := deref(action.TargetGroupArn); arn != "" {
			groups = append(groups, arn)
		}
		if action.ForwardConfig != nil {
			for _, group := range action.ForwardConfig.TargetGroups {
				if arn := deref(group.TargetGroupArn); arn != "" {
					groups = append(groups, arn)
				}
			}
		}
	}
	sort.Strings(groups)
	return strings.Join(slices.Compact(groups), ",")
}

// settingRecord starts the setting record that answers for item, stored
// beside it as item + suffix, checked now.
func (c *call) settingRecord(item, suffix, name string) model.Resource {
	record := c.newResource(item+suffix, model.SettingType, name, "")
	record.Attributes = map[string]string{model.AttrSubject: item, model.AttrCheckedAt: c.now.UTC().Format(time.RFC3339)}
	return record
}

// unchangedAnswer keeps the stored record when a fresh read answers the
// same: checked_at then stays at the read that first gave the answer, so
// an unchanged answer commits as unchanged and writes no new generation.
func unchangedAnswer(record model.Resource, stored map[string]model.Resource) model.Resource {
	held, ok := stored[record.ARN]
	if !ok || held.Name != record.Name || len(held.Attributes) != len(record.Attributes) {
		return record
	}
	for key, value := range record.Attributes {
		if key != model.AttrCheckedAt && held.Attributes[key] != value {
			return record
		}
	}
	return held
}

// answeredKeys are the keys whose setting record (key + suffix) a past
// read stored.
func answeredKeys(keys []string, stored map[string]model.Resource, suffix string) map[string]bool {
	out := map[string]bool{}
	for _, key := range keys {
		if _, ok := stored[key+suffix]; ok {
			out[key] = true
		}
	}
	return out
}

// collectFunctionURLs lists the Region's functions and reads each one's URL
// configurations, keeping one setting record per function: whether a URL
// takes calls with no authentication (NONE), every URL requires IAM
// (AWS_IAM), or it has no URL (none). It reads at most maxFunctionURLReads
// functions a run, rotating (see rotation.go): functions a stored
// CreateFunctionUrlConfig, UpdateFunctionUrlConfig or
// DeleteFunctionUrlConfig touched first.
func collectFunctionURLs(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("lambda", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := lambda.NewFromConfig(c.env.config(c.endpointRegion), func(options *lambda.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	names := map[string]string{}
	var keys []string
	var marker *string
	for {
		page, err := api.ListFunctions(ctx, &lambda.ListFunctionsInput{MaxItems: aws.Int32(50), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, item := range page.Functions {
			arn := deref(item.FunctionArn)
			if _, seen := names[arn]; !seen && arn != "" {
				names[arn] = deref(item.FunctionName)
				keys = append(keys, arn)
			}
		}
		if marker = page.NextMarker; deref(marker) == "" {
			break
		}
	}
	sort.Strings(keys)
	stored := c.storedSettings(ctx)
	touchedBy := c.changedSince(ctx, serviceFunctionURLs, eventIn("CreateFunctionUrlConfig", "UpdateFunctionUrlConfig", "DeleteFunctionUrlConfig"))
	pass := c.openPass(serviceFunctionURLs, "#url", stored)
	plan := c.planRotation(serviceFunctionURLs, keys, touchedBy, func(key string) bool { return touchedBy.touches(key, names[key]) },
		answeredKeys(keys, stored, "#url"), maxFunctionURLReads, pass.first(keys))
	fresh := map[string]model.Resource{}
	read := 0
reading:
	for _, index := range plan.order {
		arn := keys[index]
		var open []string
		auth := "none"
		var created string
		var token *string
		for {
			c.listed("ListFunctionUrlConfigs")
			page, err := api.ListFunctionUrlConfigs(ctx, &lambda.ListFunctionUrlConfigsInput{FunctionName: aws.String(names[arn]), Marker: token})
			if errorCode(err) == CodeCapped {
				break reading
			}
			if err != nil {
				if apiErrorCode(err) != "ResourceNotFoundException" {
					// A function deleted since it was listed has nothing
					// to read.
					out.gaps = append(out.gaps, c.detailGap("ListFunctionUrlConfigs", err))
					if record, ok := pass.failed(c, arn, names[arn]); ok {
						fresh[arn] = record
					}
				}
				auth = ""
				break
			}
			for _, config := range page.FunctionUrlConfigs {
				switch config.AuthType {
				case "NONE":
					url := deref(config.FunctionArn)
					if url == "" {
						url = arn
					}
					open, auth = append(open, url), "NONE"
					if at := deref(config.CreationTime); at != "" && (created == "" || at < created) {
						created = at
					}
				default:
					if auth == "none" {
						auth = string(config.AuthType)
					}
				}
			}
			if token = page.NextMarker; deref(token) == "" {
				break
			}
		}
		read++
		if auth == "" {
			continue
		}
		record := c.settingRecord(arn, "#url", names[arn])
		record.Attributes[model.AttrAuth] = auth
		if len(open) > 0 {
			sort.Strings(open)
			record.Attributes[model.AttrURLs] = strings.Join(open, ",")
			if at, err := time.Parse(time.RFC3339Nano, created); err == nil {
				record.Attributes[model.AttrCreatedAt] = at.UTC().Format(time.RFC3339)
			}
		}
		pass.answered(arn, &record)
		fresh[arn] = unchangedAnswer(record, stored)
	}
	c.rotationDone(plan, read)
	var added []model.Resource
	var short bool
	out.resources, added, short = keepPassAnswers(c, pass, plan, read, keys, names, fresh)
	if short {
		out.gaps = append(out.gaps, c.capGap("ListFunctionUrlConfigs", passAnswered(out.resources), len(keys)))
	}
	out.resources = append(out.resources, added...)
	return out, nil
}

// keepAnswers lists every item's setting record, this run's or the one a
// past read stored. short is set when the cap or the budget stopped the
// run before an item that was never answered: the caller names the rest
// as capped.
func keepAnswers(plan rotationPlan, read int, keys []string, suffix string, fresh, stored map[string]model.Resource) (out []model.Resource, short bool) {
	for _, key := range keys {
		if record, ok := fresh[key]; ok {
			out = append(out, record)
			continue
		}
		if record, ok := stored[key+suffix]; ok {
			out = append(out, record)
		}
	}
	limited := len(plan.order) < len(keys) || read < len(plan.order)
	return out, limited && len(out) < len(keys)
}

// keepPassAnswers is keepAnswers for a read with a first pass: every
// item's record kept this run, the pass's placeholders and record to add,
// and whether items are left with no answer because the run was capped.
func keepPassAnswers(c *call, pass *firstPass, plan rotationPlan, read int, keys []string, names map[string]string,
	fresh map[string]model.Resource) (kept, added []model.Resource, short bool) {
	kept, _ = keepAnswers(plan, read, keys, pass.suffix, fresh, pass.stored)
	answers := make(map[string]model.Resource, len(kept))
	for _, record := range kept {
		answers[record.Attributes[model.AttrSubject]] = record
	}
	added, real := pass.finish(c, keys, names, answers)
	limited := len(plan.order) < len(keys) || read < len(plan.order)
	return kept, added, limited && real < len(keys)
}

// passAnswered counts the records that are answers, not first-pass
// placeholders.
func passAnswered(records []model.Resource) int {
	count := 0
	for _, record := range records {
		if value := record.Attributes[model.AttrFirstPass]; value != passPending && value != passFailed {
			count++
		}
	}
	return count
}

// apiRecord is one API's authorization summary: which routes take calls
// with no authentication at the gateway.
func (c *call) apiRecord(arn, name, endpointType string, open []string) model.Resource {
	record := c.settingRecord(arn, "#auth", name)
	record.Attributes[model.AttrEndpointType] = endpointType
	record.Attributes[model.AttrAuth] = "required"
	record.Attributes[model.AttrOpenRouteCount] = strconv.Itoa(len(open))
	if len(open) > 0 {
		sort.Strings(open)
		record.Attributes[model.AttrAuth] = "none"
		record.Attributes[model.AttrOpenRoutes] = strings.Join(open[:min(len(open), model.MaxRoutesListed)], "; ")
	}
	return record
}

// collectAPIAuth reads, for each REST, HTTP and WebSocket API of the Region,
// which routes take calls with no authentication at the gateway: a REST
// method with no authorizer, IAM or API key (CORS preflight OPTIONS
// methods are left out), an HTTP route with no authorizer, a WebSocket
// API whose $connect route has none. A private REST API is reachable only
// from inside a VPC, so its methods are not read. It reads at most
// maxAPIReads APIs a run, rotating (see rotation.go): the APIs a stored
// API Gateway change touched first.
func collectAPIAuth(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("apigateway", c.endpointRegion)
	if err != nil {
		return out, err
	}
	rest := apigateway.NewFromConfig(c.env.config(c.endpointRegion), func(options *apigateway.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	http := apigatewayv2.NewFromConfig(c.env.config(c.endpointRegion), func(options *apigatewayv2.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	type api struct {
		id, name, endpointType, protocol string
		created                          *time.Time
	}
	apis := map[string]api{}
	var keys []string
	var position *string
	for {
		page, err := rest.GetRestApis(ctx, &apigateway.GetRestApisInput{Limit: aws.Int32(500), Position: position})
		if err != nil {
			return out, err
		}
		for _, item := range page.Items {
			id := deref(item.Id)
			arn := model.ARN(c.partition, "apigateway", c.unit.Region, "", "/restapis/"+id)
			endpointType := "EDGE"
			if item.EndpointConfiguration != nil && len(item.EndpointConfiguration.Types) > 0 {
				endpointType = string(item.EndpointConfiguration.Types[0])
			}
			if endpointType == "PRIVATE" {
				out.resources = append(out.resources, c.apiRecord(arn, deref(item.Name), endpointType, nil))
				continue
			}
			apis[arn] = api{id: id, name: deref(item.Name), endpointType: endpointType, created: item.CreatedDate}
			keys = append(keys, arn)
		}
		if position = page.Position; deref(position) == "" {
			break
		}
	}
	listedAll, listingRefused := true, false
	var token *string
	for {
		page, err := http.GetApis(ctx, &apigatewayv2.GetApisInput{MaxResults: aws.String("100"), NextToken: token})
		if err != nil {
			gap := c.detailGap("GetApis", err)
			out.gaps = append(out.gaps, gap)
			// A listing refused partway (denied, not on the plan, not
			// offered) is as listed as it will get: the pass covers what
			// it listed, and the gap stays. Only a stop that clears by
			// itself leaves the listing open.
			listedAll, listingRefused = !listingStopClears(gap.Reason), !listingStopClears(gap.Reason)
			break
		}
		for _, item := range page.Items {
			id := deref(item.ApiId)
			arn := model.ARN(c.partition, "apigateway", c.unit.Region, "", "/apis/"+id)
			apis[arn] = api{id: id, name: deref(item.Name), endpointType: "REGIONAL", protocol: string(item.ProtocolType), created: item.CreatedDate}
			keys = append(keys, arn)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	sort.Strings(keys)
	stored := c.storedSettings(ctx)
	touchedBy := c.changedSince(ctx, serviceAPIAuth, func(change model.Change) bool {
		return change.Service == "apigateway" || change.Service == "api-gateway"
	})
	pass := c.openPass(serviceAPIAuth, "#auth", stored)
	c.listing(pass, !listedAll, listingRefused)
	plan := c.planRotation(serviceAPIAuth, keys, touchedBy, func(key string) bool {
		for name := range touchedBy.names {
			if name == apis[key].id || strings.Contains(name, "/restapis/"+apis[key].id) || strings.Contains(name, "/apis/"+apis[key].id) {
				return true
			}
		}
		return false
	}, answeredKeys(keys, stored, "#auth"), maxAPIReads, pass.first(keys))
	fresh := map[string]model.Resource{}
	read := 0
	for _, index := range plan.order {
		arn := keys[index]
		item := apis[arn]
		var open []string
		var err error
		if item.protocol == "" {
			c.listed("GetResources")
			open, err = c.restOpenMethods(ctx, rest, item.id)
		} else {
			c.listed("GetRoutes")
			open, err = c.httpOpenRoutes(ctx, http, item.id, item.protocol)
		}
		if errorCode(err) == CodeCapped {
			break
		}
		read++
		if err != nil {
			if item.protocol == "" {
				out.gaps = append(out.gaps, c.detailGap("GetResources", err))
			} else {
				out.gaps = append(out.gaps, c.detailGap("GetRoutes", err))
			}
			if record, ok := pass.failed(c, arn, item.name); ok {
				fresh[arn] = record
			}
			continue
		}
		record := c.apiRecord(arn, item.name, item.endpointType, open)
		if item.created != nil {
			record.Attributes[model.AttrCreatedAt] = item.created.UTC().Format(time.RFC3339)
		}
		pass.answered(arn, &record)
		fresh[arn] = unchangedAnswer(record, stored)
	}
	c.rotationDone(plan, read)
	apiNames := make(map[string]string, len(apis))
	for arn, item := range apis {
		apiNames[arn] = item.name
	}
	kept, added, short := keepPassAnswers(c, pass, plan, read, keys, apiNames, fresh)
	out.resources = append(out.resources, kept...)
	if short {
		out.gaps = append(out.gaps, c.capGap("GetResources", passAnswered(kept), len(keys)))
	}
	out.resources = append(out.resources, added...)
	return out, nil
}

// restOpenMethods lists a REST API's methods that need no authentication:
// "<METHOD> <path>".
func (c *call) restOpenMethods(ctx context.Context, api *apigateway.Client, id string) ([]string, error) {
	var open []string
	var position *string
	for {
		c.tried("GetResources")
		page, err := api.GetResources(ctx, &apigateway.GetResourcesInput{RestApiId: aws.String(id), Embed: []string{"methods"},
			Limit: aws.Int32(500), Position: position})
		if err != nil {
			return nil, err
		}
		for _, resource := range page.Items {
			for verb, method := range resource.ResourceMethods {
				if strings.EqualFold(verb, "OPTIONS") || derefBool(method.ApiKeyRequired) {
					continue
				}
				if kind := strings.ToUpper(deref(method.AuthorizationType)); kind == "" || kind == "NONE" {
					open = append(open, strings.ToUpper(verb)+" "+deref(resource.Path))
				}
			}
		}
		if position = page.Position; deref(position) == "" {
			return open, nil
		}
	}
}

// httpOpenRoutes lists an HTTP or WebSocket API's routes that need no
// authentication. Of a WebSocket API only $connect is read: the other
// routes run on a connection $connect accepted.
func (c *call) httpOpenRoutes(ctx context.Context, api *apigatewayv2.Client, id, protocol string) ([]string, error) {
	var open []string
	var token *string
	for {
		c.tried("GetRoutes")
		page, err := api.GetRoutes(ctx, &apigatewayv2.GetRoutesInput{ApiId: aws.String(id), MaxResults: aws.String("100"), NextToken: token})
		if err != nil {
			return nil, err
		}
		for _, route := range page.Items {
			key := deref(route.RouteKey)
			if strings.EqualFold(protocol, "WEBSOCKET") && key != "$connect" {
				continue
			}
			if derefBool(route.ApiKeyRequired) {
				continue
			}
			if kind := strings.ToUpper(string(route.AuthorizationType)); kind == "" || kind == "NONE" {
				open = append(open, key)
			}
		}
		if token = page.NextToken; deref(token) == "" {
			return open, nil
		}
	}
}

// shareRecord is the compact answer for one snapshot or image: its id, its
// kind, whether every AWS account may use it, when that was read, and the
// resource it answers for. Only an issue carries more.
func (c *call) shareRecord(arn, id, kind string, public bool) model.Resource {
	record := c.settingRecord(arn, "#share", id)
	record.Attributes[model.AttrID] = id
	record.Attributes[model.AttrKind] = kind
	record.Attributes[model.AttrPublic] = yesNo(public)
	return record
}

// collectPublicImages lists the account's own EBS snapshots and machine
// images that every AWS account may use, one filtered call each: AWS
// answers with only the public ones. Each is kept as a share record; one
// that is no longer listed is no longer public.
func collectPublicImages(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := ec2Client(c)
	if err != nil {
		return out, err
	}
	// A share that stays public keeps the stored record, so the time it
	// was checked doesn't commit a new generation every run.
	stored := c.storedSettings(ctx)
	var token *string
	for {
		page, err := api.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{OwnerIds: []string{"self"}, RestorableByUserIds: []string{"all"},
			MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, snapshot := range page.Snapshots {
			id := deref(snapshot.SnapshotId)
			out.resources = append(out.resources, unchangedAnswer(c.shareRecord(model.ARN(c.partition, "ec2", c.unit.Region, "", "snapshot/"+id), id, "snapshot", true), stored))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	token = nil
	for {
		page, err := api.DescribeImages(ctx, &ec2.DescribeImagesInput{Owners: []string{"self"}, ExecutableUsers: []string{"all"},
			MaxResults: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		for _, image := range page.Images {
			id := deref(image.ImageId)
			out.resources = append(out.resources, unchangedAnswer(c.shareRecord(model.ARN(c.partition, "ec2", c.unit.Region, "", "image/"+id), id, "image", true), stored))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	return out, nil
}

// collectDBSnapshots lists the Region's manual database and cluster
// snapshots and reads who may restore each, keeping one share record per
// snapshot: public when every AWS account may restore it. Automated
// snapshots can't be shared, so they are not read. It reads at most
// maxSnapshotReads snapshots a run, rotating (see rotation.go): the
// snapshots a stored ModifyDBSnapshotAttribute or
// ModifyDBClusterSnapshotAttribute change touched first, then the ones
// never answered, then the window.
func collectDBSnapshots(ctx context.Context, c *call) (result, error) {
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
	type dbSnapshot struct {
		id, kind string
		created  *time.Time
	}
	snapshots := map[string]dbSnapshot{}
	var keys []string
	add := func(id, arn, kind string, created *time.Time) {
		if arn == "" {
			arn = c.arn("rds", "snapshot:"+id)
		}
		if _, seen := snapshots[arn]; !seen {
			snapshots[arn] = dbSnapshot{id: id, kind: kind, created: created}
			keys = append(keys, arn)
		}
	}
	var marker *string
	for {
		page, err := api.DescribeDBSnapshots(ctx, &rds.DescribeDBSnapshotsInput{SnapshotType: aws.String("manual"), MaxRecords: aws.Int32(100), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, item := range page.DBSnapshots {
			add(deref(item.DBSnapshotIdentifier), deref(item.DBSnapshotArn), "db-snapshot", item.SnapshotCreateTime)
		}
		if marker = page.Marker; deref(marker) == "" {
			break
		}
	}
	marker = nil
	for {
		page, err := api.DescribeDBClusterSnapshots(ctx, &rds.DescribeDBClusterSnapshotsInput{SnapshotType: aws.String("manual"), MaxRecords: aws.Int32(100), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, item := range page.DBClusterSnapshots {
			add(deref(item.DBClusterSnapshotIdentifier), deref(item.DBClusterSnapshotArn), "db-cluster-snapshot", item.SnapshotCreateTime)
		}
		if marker = page.Marker; deref(marker) == "" {
			break
		}
	}
	sort.Strings(keys)
	stored := c.storedSettings(ctx)
	touchedBy := c.changedSince(ctx, serviceDBSnapshots, eventIn("ModifyDBSnapshotAttribute", "ModifyDBClusterSnapshotAttribute"))
	pass := c.openPass(serviceDBSnapshots, "#share", stored)
	plan := c.planRotation(serviceDBSnapshots, keys, touchedBy, func(key string) bool { return touchedBy.touches(key, snapshots[key].id) },
		answeredKeys(keys, stored, "#share"), maxSnapshotReads, pass.first(keys))
	fresh := map[string]model.Resource{}
	read := 0
	for _, index := range plan.order {
		arn := keys[index]
		item := snapshots[arn]
		var restore []string
		if item.kind == "db-snapshot" {
			c.listed("DescribeDBSnapshotAttributes")
			attributes, err := api.DescribeDBSnapshotAttributes(ctx, &rds.DescribeDBSnapshotAttributesInput{DBSnapshotIdentifier: aws.String(item.id)})
			if errorCode(err) == CodeCapped {
				break
			}
			read++
			if err != nil {
				out.gaps = append(out.gaps, c.detailGap("DescribeDBSnapshotAttributes", err))
				if record, ok := pass.failed(c, arn, item.id); ok {
					fresh[arn] = record
				}
				continue
			}
			if result := attributes.DBSnapshotAttributesResult; result != nil {
				for _, attribute := range result.DBSnapshotAttributes {
					if deref(attribute.AttributeName) == "restore" {
						restore = append(restore, attribute.AttributeValues...)
					}
				}
			}
		} else {
			c.listed("DescribeDBClusterSnapshotAttributes")
			attributes, err := api.DescribeDBClusterSnapshotAttributes(ctx, &rds.DescribeDBClusterSnapshotAttributesInput{DBClusterSnapshotIdentifier: aws.String(item.id)})
			if errorCode(err) == CodeCapped {
				break
			}
			read++
			if err != nil {
				out.gaps = append(out.gaps, c.detailGap("DescribeDBClusterSnapshotAttributes", err))
				if record, ok := pass.failed(c, arn, item.id); ok {
					fresh[arn] = record
				}
				continue
			}
			if result := attributes.DBClusterSnapshotAttributesResult; result != nil {
				for _, attribute := range result.DBClusterSnapshotAttributes {
					if deref(attribute.AttributeName) == "restore" {
						restore = append(restore, attribute.AttributeValues...)
					}
				}
			}
		}
		record := c.shareRecord(arn, item.id, item.kind, slices.Contains(restore, "all"))
		if item.created != nil {
			record.Attributes[model.AttrCreatedAt] = item.created.UTC().Format(time.RFC3339)
		}
		pass.answered(arn, &record)
		fresh[arn] = unchangedAnswer(record, stored)
	}
	c.rotationDone(plan, read)
	snapshotNames := make(map[string]string, len(snapshots))
	for arn, item := range snapshots {
		snapshotNames[arn] = item.id
	}
	var added []model.Resource
	var short bool
	out.resources, added, short = keepPassAnswers(c, pass, plan, read, keys, snapshotNames, fresh)
	if short {
		out.gaps = append(out.gaps, c.capGap("DescribeDBSnapshotAttributes", passAnswered(out.resources), len(keys)))
	}
	out.resources = append(out.resources, added...)
	return out, nil
}
