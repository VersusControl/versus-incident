package collect

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
)

// s3Client builds an S3 client pinned to the global endpoint, or to a
// bucket's regional endpoint in path style so the pinned host never changes
// with the bucket name.
func s3Client(c *call, bucketRegion string) (*s3.Client, error) {
	client, signing := "s3-global", c.endpointRegion
	if bucketRegion != "" && awsauth.ValidateRegion(bucketRegion) == nil {
		client, signing = "s3", bucketRegion
	}
	endpoint, transport, stack, err := c.env.endpoint(client, bucketRegion)
	if err != nil {
		return nil, err
	}
	return s3.NewFromConfig(c.env.config(signing), func(options *s3.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = transport
		options.RetryMaxAttempts = 1
		options.UsePathStyle = true
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// s3ControlClient builds the S3 Control client the account's own Block
// Public Access settings are read through. S3 Control puts the account ID
// in the host name, so the pinned host carries it.
func s3ControlClient(c *call) (*s3control.Client, error) {
	endpoint, _, stack, err := c.env.endpoint("s3control", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	pinned := pinnedHTTPClient{client: c.env.httpClient, host: c.unit.Account + "." + strings.TrimPrefix(endpoint, "https://")}
	return s3control.NewFromConfig(c.env.config(c.endpointRegion), func(options *s3control.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = pinned
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// blockSettings lists the Block Public Access settings that are on,
// comma-separated, or "none".
func blockSettings(acls, ignoreACLs, policy, restrict bool) string {
	var on []string
	for _, setting := range []struct {
		name string
		on   bool
	}{{"BlockPublicAcls", acls}, {"IgnorePublicAcls", ignoreACLs}, {"BlockPublicPolicy", policy}, {"RestrictPublicBuckets", restrict}} {
		if setting.on {
			on = append(on, setting.name)
		}
	}
	if len(on) == 0 {
		return "none"
	}
	return strings.Join(on, ",")
}

// publicGroups are the ACL grantees that mean everyone (AllUsers) and every
// AWS account (AuthenticatedUsers).
var publicGroups = map[string]string{
	"http://acs.amazonaws.com/groups/global/AllUsers":           "AllUsers",
	"http://acs.amazonaws.com/groups/global/AuthenticatedUsers": "AuthenticatedUsers",
}

// publicGrants lists a bucket ACL's grants to everyone or to every AWS
// account, sorted ("AllUsers:READ"), or "none".
func publicGrants(grants []s3types.Grant) string {
	var out []string
	for _, grant := range grants {
		if grant.Grantee == nil {
			continue
		}
		if group, ok := publicGroups[deref(grant.Grantee.URI)]; ok {
			out = append(out, group+":"+string(grant.Permission))
		}
	}
	if len(out) == 0 {
		return "none"
	}
	sort.Strings(out)
	return strings.Join(slices.Compact(out), ",")
}

// collectS3 lists buckets and, for the first buckets, the metadata reads
// behind the public-exposure and encryption flags: the bucket's and the
// account's Block Public Access, AWS's verdict on the bucket policy, the
// ACL's grants to everyone (only when the blocks don't make ACLs ignored)
// and, for a bucket that is public, whether it hosts a website. Object
// contents and policy documents are never read.
func collectS3(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := s3Client(c, "")
	if err != nil {
		return out, err
	}
	// The account's settings apply to every bucket: one read.
	accountBlock := ""
	if control, err := s3ControlClient(c); err != nil {
		out.gaps = append(out.gaps, c.detailGap("GetAccountPublicAccessBlock", err))
	} else {
		block, err := control.GetPublicAccessBlock(ctx, &s3control.GetPublicAccessBlockInput{AccountId: aws.String(c.unit.Account)})
		switch {
		case err == nil && block.PublicAccessBlockConfiguration != nil:
			settings := block.PublicAccessBlockConfiguration
			accountBlock = blockSettings(derefBool(settings.BlockPublicAcls), derefBool(settings.IgnorePublicAcls),
				derefBool(settings.BlockPublicPolicy), derefBool(settings.RestrictPublicBuckets))
		case c.notSet(err), err == nil:
			accountBlock = "none"
		default:
			out.gaps = append(out.gaps, c.detailGap("GetAccountPublicAccessBlock", err))
		}
	}
	// A denied ACL or website read is denied for every bucket: it is
	// named once and not asked again this run.
	aclDenied, websiteDenied := false, false
	var token *string
	type bucket struct{ name, region string }
	var buckets []bucket
	for {
		page, err := api.ListBuckets(ctx, &s3.ListBucketsInput{MaxBuckets: aws.Int32(1000), ContinuationToken: token})
		if err != nil {
			return out, err
		}
		for _, item := range page.Buckets {
			buckets = append(buckets, bucket{name: deref(item.Name), region: deref(item.BucketRegion)})
		}
		if token = page.ContinuationToken; deref(token) == "" {
			break
		}
	}
	for index, item := range buckets {
		resource := c.newResource(model.ARN(c.partition, "s3", "", "", item.name), "bucket", item.name, "")
		resource.Attributes = map[string]string{model.AttrID: item.name, model.AttrBucketRegion: item.region}
		if item.region != "" {
			resource.Region = item.region
		}
		if index >= maxBucketDetails {
			if index == maxBucketDetails {
				out.gaps = append(out.gaps, c.capGap("GetPublicAccessBlock", maxBucketDetails, len(buckets)))
			}
			out.resources = append(out.resources, resource)
			continue
		}
		c.tried("GetPublicAccessBlock", resource.ARN)
		detail, err := s3Client(c, item.region)
		if err != nil {
			out.gaps = append(out.gaps, c.detailGap("GetPublicAccessBlock", err))
			out.resources = append(out.resources, resource)
			continue
		}
		flag := func(kind model.SecurityFlagKind, summary string) {
			flagged := c.flag(resource.ARN, kind, summary)
			flagged.Region = resource.Region
			out.flags = append(out.flags, flagged)
		}

		blocked := false
		bucketBlock := "none"
		block, err := detail.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: aws.String(item.name)})
		switch {
		case err == nil && block.PublicAccessBlockConfiguration != nil:
			settings := block.PublicAccessBlockConfiguration
			blocked = derefBool(settings.BlockPublicAcls) && derefBool(settings.IgnorePublicAcls) &&
				derefBool(settings.BlockPublicPolicy) && derefBool(settings.RestrictPublicBuckets)
			bucketBlock = blockSettings(derefBool(settings.BlockPublicAcls), derefBool(settings.IgnorePublicAcls),
				derefBool(settings.BlockPublicPolicy), derefBool(settings.RestrictPublicBuckets))
		case c.notSet(err):
		case err != nil:
			out.gaps = append(out.gaps, c.detailGap("GetPublicAccessBlock", err))
			out.resources = append(out.resources, resource)
			continue
		}

		resource.Attributes[model.AttrBucketBlock] = bucketBlock
		if accountBlock != "" {
			resource.Attributes[model.AttrAccountBlock] = accountBlock
		}

		public, judged := false, true
		c.tried("GetBucketPolicyStatus", resource.ARN)
		status, err := detail.GetBucketPolicyStatus(ctx, &s3.GetBucketPolicyStatusInput{Bucket: aws.String(item.name)})
		switch {
		case err == nil && status.PolicyStatus != nil:
			public = derefBool(status.PolicyStatus.IsPublic)
			resource.Attributes[model.AttrPolicyPublic] = yesNo(public)
		case c.notSet(err):
			resource.Attributes[model.AttrPolicyPublic] = "no"
		case err != nil:
			out.gaps = append(out.gaps, c.detailGap("GetBucketPolicyStatus", err))
			judged = false
		}

		// ACL grants count only while neither the bucket's nor the
		// account's settings ignore public ACLs. The ACL and the website
		// are read only for a bucket whose verdict was read: they are
		// bounded by the bucket cap, and are counted, never budgeted.
		ignored := blockHas(bucketBlock, "IgnorePublicAcls") || blockHas(accountBlock, "IgnorePublicAcls")
		aclPublic := false
		if judged && !ignored && !aclDenied {
			c.listed("GetBucketAcl")
			acl, err := detail.GetBucketAcl(ctx, &s3.GetBucketAclInput{Bucket: aws.String(item.name)})
			if err != nil {
				out.gaps = append(out.gaps, c.detailGap("GetBucketAcl", err))
				aclDenied = errorCode(err) == CodeDenied
			} else {
				resource.Attributes[model.AttrPublicGrants] = publicGrants(acl.Grants)
				aclPublic = resource.Attributes[model.AttrPublicGrants] != "none"
			}
		}
		restricted := blockHas(bucketBlock, "RestrictPublicBuckets") || blockHas(accountBlock, "RestrictPublicBuckets")
		if judged && ((public && !restricted) || aclPublic) && !websiteDenied {
			// Only a bucket that is public is asked about a website.
			c.listed("GetBucketWebsite")
			_, err := detail.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: aws.String(item.name)})
			switch {
			case err == nil:
				resource.Attributes[model.AttrWebsite] = "yes"
			case c.notSet(err):
				resource.Attributes[model.AttrWebsite] = "no"
			default:
				out.gaps = append(out.gaps, c.detailGap("GetBucketWebsite", err))
				websiteDenied = errorCode(err) == CodeDenied
			}
		}
		switch {
		case public:
			flag(model.FlagPublicExposure, "Bucket policy makes the bucket public")
		case !blocked:
			flag(model.FlagPublicExposure, "Public access is not fully blocked")
		}

		c.tried("GetBucketEncryption", resource.ARN)
		encryption, err := detail.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String(item.name)})
		switch {
		case err == nil:
			if key := bucketKey(encryption); key != "" {
				resource.Attributes[model.AttrKMSKey] = c.keyARNIn(key, item.region)
			}
		case apiErrorCode(err) == "ServerSideEncryptionConfigurationNotFoundError":
			flag(model.FlagEncryptionOff, "Bucket has no default encryption")
		default:
			out.gaps = append(out.gaps, c.detailGap("GetBucketEncryption", err))
		}
		out.resources = append(out.resources, resource)
	}
	return out, nil
}

// blockHas reports whether a block setting list names setting.
func blockHas(settings, setting string) bool {
	return slices.Contains(strings.Split(settings, ","), setting)
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func collectCloudFront(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("cloudfront", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := cloudfront.NewFromConfig(c.env.config(c.endpointRegion), func(options *cloudfront.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var marker *string
	for {
		page, err := api.ListDistributions(ctx, &cloudfront.ListDistributionsInput{MaxItems: aws.Int32(100), Marker: marker})
		if err != nil {
			return out, err
		}
		list := page.DistributionList
		if list == nil {
			break
		}
		for _, distribution := range list.Items {
			id := deref(distribution.Id)
			arn := deref(distribution.ARN)
			if arn == "" {
				arn = c.arn("cloudfront", "distribution/"+id)
			}
			resource := c.newResource(arn, "distribution", deref(distribution.DomainName), deref(distribution.Status))
			resource.Attributes = map[string]string{model.AttrID: id, model.AttrDNSName: deref(distribution.DomainName)}
			if distribution.Origins != nil {
				for _, origin := range distribution.Origins.Items {
					if domain := deref(origin.DomainName); domain != "" {
						resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationOrigin, Target: domain})
					}
				}
			}
			out.resources = append(out.resources, resource)
		}
		if marker = list.NextMarker; !derefBool(list.IsTruncated) || deref(marker) == "" {
			break
		}
	}
	return out, nil
}

// collectRoute53 lists health checks, then hosted zones and the records
// that point at a load balancer or a distribution.
func collectRoute53(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := route53Client(c)
	if err != nil {
		return out, err
	}
	var marker *string
	for {
		page, err := api.ListHealthChecks(ctx, &route53.ListHealthChecksInput{MaxItems: aws.Int32(100), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, check := range page.HealthChecks {
			id := deref(check.Id)
			name := id
			if check.HealthCheckConfig != nil && deref(check.HealthCheckConfig.FullyQualifiedDomainName) != "" {
				name = deref(check.HealthCheckConfig.FullyQualifiedDomainName)
			}
			resource := c.newResource(model.ARN(c.partition, "route53", "", "", "healthcheck/"+id), "health-check", name, "")
			resource.Attributes = map[string]string{model.AttrID: id}
			out.resources = append(out.resources, resource)
		}
		if marker = page.NextMarker; !page.IsTruncated || deref(marker) == "" {
			break
		}
	}
	// Hosted zones and their records: a record is kept only when it points
	// at a load balancer or a distribution. An alias is a configured link,
	// a CNAME an inferred one; an alias for A and AAAA under one name is
	// one record.
	var zones []struct{ id, name string }
	marker = nil
	for {
		c.listed("ListHostedZones")
		page, err := api.ListHostedZones(ctx, &route53.ListHostedZonesInput{MaxItems: aws.Int32(100), Marker: marker})
		if err != nil {
			// The health checks are read; the zones are a gap of their own.
			out.gaps = append(out.gaps, c.detailGap("ListHostedZones", err))
			return out, nil
		}
		for _, zone := range page.HostedZones {
			zones = append(zones, struct{ id, name string }{lastSegment(deref(zone.Id), "/"), recordName(deref(zone.Name))})
		}
		if marker = page.NextMarker; !page.IsTruncated || deref(marker) == "" {
			break
		}
	}
	for index, zone := range zones {
		if index >= maxHostedZones {
			out.gaps = append(out.gaps, c.capGap("ListResourceRecordSets", maxHostedZones, len(zones)))
			break
		}
		zoneResource := c.newResource(model.ARN(c.partition, "route53", "", "", "hostedzone/"+zone.id), "hosted-zone", zone.name, "")
		zoneResource.Attributes = map[string]string{model.AttrID: zone.id}
		out.resources = append(out.resources, zoneResource)
		records := map[string]*model.Resource{}
		var order []string
		input := &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(zone.id), MaxItems: aws.Int32(300)}
		pages := 0
		for {
			c.listed("ListResourceRecordSets")
			page, err := api.ListResourceRecordSets(ctx, input)
			if err != nil {
				out.gaps = append(out.gaps, c.detailGap("ListResourceRecordSets", err))
				break
			}
			pages++
			for _, record := range page.ResourceRecordSets {
				name := recordName(deref(record.Name))
				var target string
				kind := model.RelationConfigured
				switch {
				case record.AliasTarget != nil:
					target = model.NormalizeDNSName(deref(record.AliasTarget.DNSName))
				case record.Type == "CNAME" && len(record.ResourceRecords) == 1:
					target = model.NormalizeDNSName(deref(record.ResourceRecords[0].Value))
					kind = model.RelationInferred
				}
				if target == "" || !dnsTargetHost(target) {
					continue
				}
				resource, ok := records[name]
				if !ok {
					made := c.newResource(model.ARN(c.partition, "route53", "", "", "hostedzone/"+zone.id+"/record/"+name), "dns-record", name, "")
					made.Attributes = map[string]string{model.AttrID: name}
					resource = &made
					records[name] = resource
					order = append(order, name)
				}
				resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAliasOf, Target: target, Kind: kind, Source: sourceRecordSets})
			}
			if !page.IsTruncated || deref(page.NextRecordName) == "" {
				break
			}
			if pages >= maxRecordPages {
				out.gaps = append(out.gaps, c.capGap("ListResourceRecordSets", pages*300, 0))
				break
			}
			input.StartRecordName, input.StartRecordType, input.StartRecordIdentifier = page.NextRecordName, page.NextRecordType, page.NextRecordIdentifier
		}
		for _, name := range order {
			records[name].Relations = append(records[name].Relations, model.Relation{Type: model.RelationMemberOf, Target: zoneResource.ARN})
			out.resources = append(out.resources, *records[name])
		}
	}
	return out, nil
}

// collectIAM lists roles by name and path. The trust policy ListRoles
// returns is reduced to who may assume each role, the principals it lets
// in only with an ExternalId (never the ExternalId), and how it narrows a
// CI provider's tokens; the document is never stored and no permission
// policy is read.
func collectIAM(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("iam", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := iam.NewFromConfig(c.env.config(c.endpointRegion), func(options *iam.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var marker *string
	for {
		page, err := api.ListRoles(ctx, &iam.ListRolesInput{MaxItems: aws.Int32(1000), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, role := range page.Roles {
			name := deref(role.RoleName)
			resource := c.newResource(deref(role.Arn), "role", name, "")
			resource.Attributes = map[string]string{model.AttrID: name}
			resource.Relations = grantRelations(model.RelationTrusts, sourceTrust,
				reducePolicy(deref(role.AssumeRolePolicyDocument), c.unit.Account, "", assumeActions))
			roleTrustAttributes(&resource, deref(role.AssumeRolePolicyDocument), c.unit.Account)
			out.resources = append(out.resources, resource)
		}
		if marker = page.Marker; !page.IsTruncated || deref(marker) == "" {
			break
		}
	}
	if record, ok := c.readerRecord(ctx); ok {
		out.resources = append(out.resources, record)
	}
	return out, nil
}

// ReaderKind is the model.AttrKind of the record that names the role Versus
// reads the account through.
const ReaderKind = "reader"

// readerRecord names the principal Versus reads the account through, so its
// own calls in the change feed are never judged as someone else's: the
// role it assumes or, reading with the host's own credentials, the
// identity GetCallerIdentity answers (for an assumed role, the role).
func (c *call) readerRecord(ctx context.Context) (model.Resource, bool) {
	reader := c.readerRole
	if reader == "" {
		// Through the limiter and the call ledger like every other call.
		endpoint, client, stack, err := c.env.endpoint("sts", c.endpointRegion)
		if err != nil {
			return model.Resource{}, false
		}
		api := sts.NewFromConfig(c.env.config(c.endpointRegion), func(options *sts.Options) {
			options.BaseEndpoint = &endpoint
			options.HTTPClient = client
			options.RetryMaxAttempts = 1
			options.APIOptions = append(options.APIOptions, stack...)
		})
		identity, err := api.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
		if err != nil {
			return model.Resource{}, false
		}
		reader = sessionRole(aws.ToString(identity.Arn))
	}
	if reader == "" {
		return model.Resource{}, false
	}
	record := c.settingRecord(model.ARN(c.partition, "iam", "", c.unit.Account, "reader"), "", "reader")
	record.Attributes[model.AttrSubject] = reader
	record.Attributes[model.AttrKind] = ReaderKind
	return record, true
}

// sessionRole is the role of an assumed-role session ARN
// (arn:aws:sts::<account>:assumed-role/<role>/<session>); any other ARN
// is itself.
func sessionRole(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[2] != "sts" || !strings.HasPrefix(parts[5], "assumed-role/") {
		return arn
	}
	path := strings.Split(strings.TrimPrefix(parts[5], "assumed-role/"), "/")
	if len(path) < 2 {
		return arn
	}
	return "arn:" + parts[1] + ":iam::" + parts[4] + ":role/" + strings.Join(path[:len(path)-1], "/")
}
