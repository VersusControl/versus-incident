package collect

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/smithy-go"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The check units read what the reliability rules compare inventory
// against: certificates and their expiry, EKS cluster insights, Service
// Quotas values and the support dates of engine versions. Each is small,
// changes slowly and runs on its own fixed cadence, never on the health
// cadence.
const (
	serviceCertificates = "acm"
	serviceInsights     = "eks-insights"
	serviceQuotas       = "service-quotas"
	serviceSupportDates = "support-dates"
)

// Fixed cadences of the check units.
const (
	// ChecksInterval is how often certificates, cluster insights and quotas
	// are read.
	ChecksInterval = time.Hour
	// SupportDatesInterval is how often the support dates of engine
	// versions are read: AWS publishes them months ahead.
	SupportDatesInterval = 24 * time.Hour
)

// findingsServices are the imported findings units: read at the
// configured findings interval (hourly by default) where the service is
// on; each reads the service's status itself once a day.
var findingsServices = map[string]bool{serviceGuardDuty: true, serviceInspector: true, serviceAccessAnalyzer: true, serviceSecurityHub: true}

// fixedCadences are the units that run on a fixed cadence of their own.
var fixedCadences = map[string]time.Duration{
	serviceCertificates: ChecksInterval,
	serviceInsights:     ChecksInterval,
	serviceQuotas:       ChecksInterval,
	serviceSupportDates: SupportDatesInterval,
	// RDS events are read hourly over the last 25 hours: the database
	// rule judges a day, and an event waits at most two hours for its
	// CloudTrail to settle.
	serviceDatabaseEvents: ChecksInterval,
	// Function URLs and API authorization are read per function and per
	// API: daily, with the change feed re-reading them sooner.
	serviceFunctionURLs: AuthInterval,
	serviceAPIAuth:      AuthInterval,
	// The last use and administrator policy of roles another account may
	// assume are read daily, and sooner after a change to a role.
	serviceRoleUse: RoleUseInterval,
	// Config recorders are read daily, and sooner after a recorder change.
	serviceConfig: ConfigInterval,
}

// Detail caps of the check units.
const (
	// certificateRenewalWindow is how close to expiry an attached
	// certificate is described, for what uses it and how its renewal is
	// going: ACM starts renewing a managed certificate 60 days ahead.
	certificateRenewalWindow = 60 * 24 * time.Hour
	maxCertificatesDescribed = 100
	maxInsightsDescribed     = 20
	maxInsightResources      = 5
)

// collectCertificates lists the Region's ACM certificates of every key
// type, and describes the attached ones within certificateRenewalWindow of
// expiry (or past it) for what uses them and their renewal status.
func collectCertificates(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("acm", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := acm.NewFromConfig(c.env.config(c.endpointRegion), func(options *acm.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	// Without Includes, ACM lists RSA 1024 and 2048 certificates only.
	includes := &acmtypes.Filters{KeyTypes: []acmtypes.KeyAlgorithm{
		acmtypes.KeyAlgorithmRsa1024, acmtypes.KeyAlgorithmRsa2048, acmtypes.KeyAlgorithmRsa3072, acmtypes.KeyAlgorithmRsa4096,
		acmtypes.KeyAlgorithmEcPrime256v1, acmtypes.KeyAlgorithmEcSecp384r1, acmtypes.KeyAlgorithmEcSecp521r1,
	}}
	var summaries []acmtypes.CertificateSummary
	var token *string
	for {
		page, err := api.ListCertificates(ctx, &acm.ListCertificatesInput{Includes: includes, MaxItems: aws.Int32(1000), NextToken: token})
		if err != nil {
			return out, err
		}
		summaries = append(summaries, page.CertificateSummaryList...)
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	described := 0
	for _, summary := range summaries {
		arn := deref(summary.CertificateArn)
		if arn == "" {
			continue
		}
		resource := c.newResource(arn, "certificate", deref(summary.DomainName), strings.ToLower(string(summary.Status)))
		resource.Attributes = map[string]string{model.AttrID: lastSegment(arn, "/"), model.AttrCertificateType: string(summary.Type)}
		notAfter := derefTime(summary.NotAfter)
		if !notAfter.IsZero() {
			resource.Attributes[model.AttrNotAfter] = notAfter.UTC().Format(time.RFC3339)
		}
		inUse := summary.InUse == nil || *summary.InUse
		if !inUse {
			resource.Attributes[model.AttrInUseBy] = "none"
		}
		if !inUse || notAfter.IsZero() || notAfter.Sub(c.now) > certificateRenewalWindow {
			out.resources = append(out.resources, resource)
			continue
		}
		if described >= maxCertificatesDescribed {
			if described == maxCertificatesDescribed {
				out.gaps = append(out.gaps, c.capGap("DescribeCertificate", maxCertificatesDescribed, 0))
			}
			described++
			out.resources = append(out.resources, resource)
			continue
		}
		described++
		c.tried("DescribeCertificate", arn)
		detail, err := api.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: aws.String(arn)})
		if err != nil || detail.Certificate == nil {
			out.gaps = append(out.gaps, c.detailGap("DescribeCertificate", err))
			out.resources = append(out.resources, resource)
			continue
		}
		certificate := detail.Certificate
		resource.Attributes[model.AttrInUseBy] = inUseByAttribute(certificate.InUseBy)
		if renewal := certificate.RenewalSummary; renewal != nil {
			resource.Attributes[model.AttrRenewal] = string(renewal.RenewalStatus)
		}
		for _, user := range certificate.InUseBy {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: user})
		}
		out.resources = append(out.resources, resource)
	}
	return out, nil
}

// inUseByAttribute lists up to model.MaxInUseByListed users of a
// certificate, sorted; "none" for none.
func inUseByAttribute(users []string) string {
	if len(users) == 0 {
		return "none"
	}
	sorted := append([]string(nil), users...)
	sort.Strings(sorted)
	if len(sorted) > model.MaxInUseByListed {
		sorted = sorted[:model.MaxInUseByListed]
	}
	return strings.Join(sorted, ",")
}

// collectInsights lists the Region's EKS clusters and the insights in
// error on each, and describes those for the Kubernetes resources they
// name. An insight in error is a health item on its cluster; passing and
// warning insights are not kept.
func collectInsights(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("eks", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := eks.NewFromConfig(c.env.config(c.endpointRegion), func(options *eks.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var names []string
	var token *string
	for {
		page, err := api.ListClusters(ctx, &eks.ListClustersInput{MaxResults: aws.Int32(100), NextToken: token})
		if err != nil {
			return out, err
		}
		names = append(names, page.Clusters...)
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	if len(names) > maxClusters {
		out.gaps = append(out.gaps, c.capGap("ListInsights", maxClusters, len(names)))
		names = names[:maxClusters]
	}
	described := 0
	for _, name := range names {
		arn := c.arn("eks", "cluster/"+name)
		var insights []ekstypes.InsightSummary
		token = nil
		failed := false
		for {
			c.tried("ListInsights", arn)
			page, err := api.ListInsights(ctx, &eks.ListInsightsInput{ClusterName: aws.String(name), NextToken: token,
				Filter: &ekstypes.InsightsFilter{Statuses: []ekstypes.InsightStatusValue{ekstypes.InsightStatusValueError}}})
			if err != nil {
				out.gaps = append(out.gaps, c.detailGap("ListInsights", err))
				failed = true
				break
			}
			insights = append(insights, page.Insights...)
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
		if failed {
			continue
		}
		for _, insight := range insights {
			source := insightSource(insight.Category)
			if source == "" || insight.InsightStatus == nil || insight.InsightStatus.Status != ekstypes.InsightStatusValueError {
				continue
			}
			summary := deref(insight.Name)
			if reason := deref(insight.InsightStatus.Reason); reason != "" {
				summary += ": " + reason
			}
			item := c.healthItem(arn, source, model.HealthWarning, clip(summary, 512), derefTime(insight.LastTransitionTime), deref(insight.Id))
			if described < maxInsightsDescribed {
				described++
				c.tried("DescribeInsight", arn)
				detail, err := api.DescribeInsight(ctx, &eks.DescribeInsightInput{ClusterName: aws.String(name), Id: insight.Id})
				switch {
				case err != nil:
					out.gaps = append(out.gaps, c.detailGap("DescribeInsight", err))
				case detail.Insight != nil:
					item.Children = insightResources(detail.Insight.Resources)
				}
			} else if described == maxInsightsDescribed {
				described++
				out.gaps = append(out.gaps, c.capGap("DescribeInsight", maxInsightsDescribed, 0))
			}
			out.health = append(out.health, item)
		}
	}
	return out, nil
}

// insightSource is the health source of an insight category; "" for a
// category no rule reads.
func insightSource(category ekstypes.Category) string {
	switch category {
	case ekstypes.CategoryUpgradeReadiness:
		return model.SourceUpgradeInsight
	case ekstypes.CategoryMisconfiguration:
		return model.SourceConfigInsight
	}
	return ""
}

// insightResources names up to maxInsightResources Kubernetes resources an
// insight in error found, sorted.
func insightResources(resources []ekstypes.InsightResourceDetail) []string {
	var out []string
	for _, resource := range resources {
		if uri := deref(resource.KubernetesResourceUri); uri != "" {
			out = append(out, clip(uri, 256))
		}
	}
	sort.Strings(out)
	if more := len(out) - maxInsightResources; more > 0 {
		// Past the cap, the last entry says how many are left out.
		out = append(out[:maxInsightResources], "and "+strconv.Itoa(more)+" more")
	}
	return out
}

// QuotaCount is a quota whose usage is a count of one inventory resource
// type in the Region: the only quotas the quota rule assesses, because
// their usage needs no billed metric.
type QuotaCount struct {
	Service, Code, Name string
	// Type is the resource type whose count in the Region is the usage.
	Type string
	// Unit is the unit service that reads those resources.
	Unit string
}

// QuotaCounts are the quotas the quotas unit reads.
func QuotaCounts() []QuotaCount {
	return []QuotaCount{
		{Service: "vpc", Code: "L-F678F1CE", Name: "VPCs per Region", Type: "vpc", Unit: "vpc"},
		{Service: "vpc", Code: "L-A4707A72", Name: "Internet gateways per Region", Type: "internet-gateway", Unit: "vpc"},
		{Service: "vpc", Code: "L-E79EC296", Name: "VPC security groups per Region", Type: "security-group", Unit: "vpc"},
	}
}

// collectQuotas reads the applied value of each QuotaCounts quota in the
// Region. A quota AWS does not have there is left out; a denial fails the
// unit, so the quota rule reads not assessed.
func collectQuotas(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("servicequotas", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := servicequotas.NewFromConfig(c.env.config(c.endpointRegion), func(options *servicequotas.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	for _, quota := range QuotaCounts() {
		answer, err := api.GetServiceQuota(ctx, &servicequotas.GetServiceQuotaInput{ServiceCode: aws.String(quota.Service), QuotaCode: aws.String(quota.Code)})
		if err != nil {
			var apiError smithy.APIError
			if errors.As(err, &apiError) && awsCode(apiError.ErrorCode()) == "NoSuchResourceException" {
				continue
			}
			if code := errorCode(err); code == CodeDenied || code == CodeCapped {
				return out, err
			}
			out.gaps = append(out.gaps, c.detailGap("GetServiceQuota", err))
			continue
		}
		if answer.Quota == nil || answer.Quota.Value == nil {
			continue
		}
		name := deref(answer.Quota.QuotaName)
		if name == "" {
			name = quota.Name
		}
		fact := model.QuotaFact{Service: quota.Service, Code: quota.Code, Name: clip(name, 128), Value: int(*answer.Quota.Value)}
		out.health = append(out.health, fact.Health(c.unit.Account, c.unit.Region))
	}
	return out, nil
}

// collectSupportDates reads when AWS ends standard and extended support for
// each major version of the open-source RDS engines and of Kubernetes on
// EKS in the Region.
func collectSupportDates(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("rds", c.endpointRegion)
	if err != nil {
		return out, err
	}
	databases := rds.NewFromConfig(c.env.config(c.endpointRegion), func(options *rds.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var firstErr error
	var marker *string
	for {
		page, err := databases.DescribeDBMajorEngineVersions(ctx, &rds.DescribeDBMajorEngineVersionsInput{MaxRecords: aws.Int32(100), Marker: marker})
		if err != nil {
			firstErr = err
			out.gaps = append(out.gaps, c.detailGap("DescribeDBMajorEngineVersions", err))
			break
		}
		for _, version := range page.DBMajorEngineVersions {
			if fact, ok := databaseSupport(version); ok {
				out.health = append(out.health, fact.Health(c.unit.Account, c.unit.Region))
			}
		}
		if marker = page.Marker; deref(marker) == "" {
			break
		}
	}

	endpoint, client, stack, err = c.env.endpoint("eks", c.endpointRegion)
	if err != nil {
		return out, err
	}
	clusters := eks.NewFromConfig(c.env.config(c.endpointRegion), func(options *eks.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	var token *string
	for {
		page, err := clusters.DescribeClusterVersions(ctx, &eks.DescribeClusterVersionsInput{IncludeAll: aws.Bool(true), NextToken: token})
		if err != nil {
			if firstErr != nil {
				// Neither read answered: the unit read nothing, so it
				// fails as its first read did rather than commit an empty
				// answer.
				return out, firstErr
			}
			out.gaps = append(out.gaps, c.detailGap("DescribeClusterVersions", err))
			break
		}
		for _, version := range page.ClusterVersions {
			if deref(version.ClusterVersion) == "" {
				continue
			}
			fact := model.SupportFact{Engine: "kubernetes", Version: deref(version.ClusterVersion),
				StandardEnds: derefTime(version.EndOfStandardSupportDate), ExtendedEnds: derefTime(version.EndOfExtendedSupportDate)}
			out.health = append(out.health, fact.Health(c.unit.Account, c.unit.Region))
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	return out, nil
}

// databaseSupport is the support fact of one RDS major engine version;
// ok is false when AWS publishes no dates for it.
func databaseSupport(version rdstypes.DBMajorEngineVersion) (model.SupportFact, bool) {
	fact := model.SupportFact{Engine: deref(version.Engine), Version: deref(version.MajorEngineVersion)}
	for _, lifecycle := range version.SupportedEngineLifecycles {
		switch lifecycle.LifecycleSupportName {
		case rdstypes.LifecycleSupportNameOpenSourceRdsStandardSupport:
			fact.StandardEnds = derefTime(lifecycle.LifecycleSupportEndDate)
		case rdstypes.LifecycleSupportNameOpenSourceRdsExtendedSupport:
			fact.ExtendedEnds = derefTime(lifecycle.LifecycleSupportEndDate)
		}
	}
	ok := fact.Engine != "" && fact.Version != "" && (!fact.StandardEnds.IsZero() || !fact.ExtendedEnds.IsZero())
	return fact, ok
}
