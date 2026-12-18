package collect

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/accessanalyzer"
	analyzertypes "github.com/aws/aws-sdk-go-v2/service/accessanalyzer/types"
	"github.com/aws/aws-sdk-go-v2/service/guardduty"
	guarddutytypes "github.com/aws/aws-sdk-go-v2/service/guardduty/types"
	"github.com/aws/aws-sdk-go-v2/service/inspector2"
	inspectortypes "github.com/aws/aws-sdk-go-v2/service/inspector2/types"
	"github.com/aws/aws-sdk-go-v2/service/securityhub"
	securityhubtypes "github.com/aws/aws-sdk-go-v2/service/securityhub/types"
	"github.com/aws/smithy-go"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// The imported findings units read what AWS's own detection services
// already found, in each Region where the service is on: GuardDuty threat
// findings, Inspector vulnerabilities with a known exploit, IAM Access
// Analyzer's external access, and Security Hub's failed controls (optional
// data). They only read: a service that is off reads "off in AWS" and is
// never turned on.
//
// Each unit reads the service's status once a day (and again when the
// change feed shows it switched), and its findings every hour, only where
// the service is on. The findings are filtered at the source and paged
// under the findings budget; a read the budget stops is capped, never
// silent. A finding keeps only allowlisted fields (type, severity, the
// affected resource, the finding's own first and last seen, its ID, the
// exploit flag, the outside principal's class and account): no address,
// user name, command line or document is stored.
const (
	serviceGuardDuty      = "guardduty"
	serviceInspector      = "inspector"
	serviceAccessAnalyzer = "access-analyzer"
	serviceSecurityHub    = "security-hub"
)

// FindingsInterval is how often the findings of a service that is on are
// read; FindingsStatusInterval how often its status is.
const (
	FindingsInterval       = time.Hour
	FindingsStatusInterval = 24 * time.Hour
)

// Record kinds (model.AttrKind) of the findings units.
const (
	findingKindStatus  = "status"
	findingKindFinding = "finding"
	findingKindHygiene = "hygiene"
)

// Status states of a findings unit's status record.
const (
	findingsOn  = "on"
	findingsOff = "off"
	// findingsElsewhere is a Security Hub Region whose findings are read
	// from the aggregation Region.
	findingsElsewhere = "aggregated"
	// findingsOptionalOff is Security Hub with its optional data setting
	// off: nothing is read.
	findingsOptionalOff = "optional_off"
)

// GuardDuty's thresholds: a finding at or above guardDutyHigh is read in
// full every hour; one from guardDutyMedium only counts toward hygiene, on
// the status read.
const (
	guardDutyHigh   = 7
	guardDutyMedium = 4
)

// findingsStatusEvents are the events that switch each service on or off:
// one stored since the last read re-reads the status at once.
var findingsStatusEvents = map[string]struct {
	source string
	names  []string
}{
	serviceGuardDuty:      {"guardduty.amazonaws.com", []string{"CreateDetector", "DeleteDetector", "UpdateDetector"}},
	serviceInspector:      {"inspector2.amazonaws.com", []string{"Enable", "Disable"}},
	serviceAccessAnalyzer: {"access-analyzer.amazonaws.com", []string{"CreateAnalyzer", "DeleteAnalyzer"}},
	serviceSecurityHub: {"securityhub.amazonaws.com", []string{"EnableSecurityHub", "DisableSecurityHub", "CreateFindingAggregator",
		"DeleteFindingAggregator", "UpdateFindingAggregator"}},
}

// findingsStatus is a findings unit's status: on or off, the IDs its
// findings are read under (detectors, analyzers, the aggregation Region),
// and the stored record it came from when it was not read again.
type findingsStatus struct {
	state  string
	ids    []string
	record model.Resource
	stored bool
}

// statusARN is the ARN of the unit's status record.
func (c *call) statusARN() string {
	return model.ARN(c.partition, c.unit.Service, c.unit.Region, c.unit.Account, "status")
}

// storedStatus is the status the unit read within FindingsStatusInterval,
// unless a stored change says the service switched since; ok is false when
// the status must be read again.
func (c *call) storedStatus(ctx context.Context, stored map[string]model.Resource) (findingsStatus, bool) {
	events := findingsStatusEvents[c.unit.Service]
	window := c.unit.Service + "#status"
	match := func(change model.Change) bool {
		return change.EventSource == events.source && eventIn(events.names...)(change)
	}
	switched := c.changedSince(ctx, window, match)
	c.env.meter.windowRead(window, 0, 0, 1, switched.through, nil)
	held, ok := stored[c.statusARN()]
	if !ok || len(switched.names) > 0 || c.now.Sub(checkedAtOf(held)) >= FindingsStatusInterval ||
		c.switchedAfter(ctx, checkedAtOf(held), match) {
		return findingsStatus{}, false
	}
	var ids []string
	if value := held.Attributes[model.AttrID]; value != "" {
		ids = strings.Split(value, ",")
	}
	return findingsStatus{state: held.State, ids: ids, record: held, stored: true}, true
}

// switchedAfter reports a stored switch event of the unit's account and
// Region after its last status read, however recent. Re-reading the
// current state needs no settled feed: the status read is the proof and
// the event only says who and when, so a switch is read on the run it
// triggers rather than when its stretch settles.
func (c *call) switchedAfter(ctx context.Context, since time.Time, match func(model.Change) bool) bool {
	if c.changes == nil || since.IsZero() {
		return false
	}
	stored, err := c.changes(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region}, since, c.now)
	if err != nil {
		return false
	}
	for _, change := range stored.Changes {
		if !change.Time.Before(since) && change.ErrorCode == "" && match(change) {
			return true
		}
	}
	return false
}

// statusRecord is the record of a status read now. A service once read on
// stays marked seen on, so switching it off later is a loss of detection,
// not a service never turned on.
func (c *call) statusRecord(status findingsStatus, stored map[string]model.Resource) model.Resource {
	if status.stored {
		return status.record
	}
	record := c.settingRecord(c.statusARN(), "", c.unit.Service)
	record.State = status.state
	record.Attributes[model.AttrKind] = findingKindStatus
	if len(status.ids) > 0 {
		record.Attributes[model.AttrID] = strings.Join(status.ids, ",")
	}
	if seenOn(stored[c.statusARN()], status.state == findingsOn || status.state == findingsElsewhere) {
		record.Attributes[model.AttrSeenOn] = "yes"
	}
	return record
}

// offGap says the service is off in this Region: the account's choice, not
// a gap in what Versus read.
func (c *call) offGap() model.Gap {
	return model.Gap{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service, Reason: model.GapNotEnabled}
}

// findingRecord is one finding's record: its own identity, the affected
// resource and the allowlisted fields only.
func (c *call) findingRecord(id, findingType, resource string) model.Resource {
	record := c.settingRecord(id, "", findingType)
	record.Attributes[model.AttrKind] = findingKindFinding
	record.Attributes[model.AttrFindingType] = findingType
	if resource != "" {
		record.Attributes[model.AttrSubject] = resource
	} else {
		delete(record.Attributes, model.AttrSubject)
	}
	return record
}

// seenDay is a finding time kept to the day, so a finding seen again every
// hour stores the same answer; "" when the time is not known.
func seenDay(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
}

// findingTime reads a finding time the services write as RFC 3339 text.
func findingTime(value *string) time.Time {
	if value == nil {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339Nano, *value)
	if err != nil {
		return time.Time{}
	}
	return at
}

// setSeen stores a finding's own first and last seen.
func setSeen(record model.Resource, first, last time.Time) {
	if !first.IsZero() {
		record.Attributes[model.AttrFirstSeen] = first.UTC().Format(time.RFC3339)
	}
	if day := seenDay(last); day != "" {
		record.Attributes[model.AttrLastSeen] = day
	}
}

// pageAllowed reports whether the run's findings budget holds another
// page; when it does not, the caller names the read capped with what it
// saw.
func (c *call) pageAllowed() bool { return c.budgetAllows(1) }

// shortDigest names a value in a short, fixed form.
func shortDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// ---- GuardDuty ----

func guardDutyClient(c *call) (*guardduty.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("guardduty", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return guardduty.NewFromConfig(c.env.config(c.endpointRegion), func(options *guardduty.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// collectGuardDuty reads the Region's GuardDuty findings of severity 7 or
// more (attack sequences among them) that are not archived, and, on the
// status read, how many medium findings there are.
func collectGuardDuty(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := guardDutyClient(c)
	if err != nil {
		return out, err
	}
	stored := c.storedSettings(ctx)
	status, fresh := c.storedStatus(ctx, stored)
	if !fresh {
		status = findingsStatus{state: findingsOff}
		var token *string
		for {
			page, err := api.ListDetectors(ctx, &guardduty.ListDetectorsInput{NextToken: token})
			if err != nil {
				return out, err
			}
			status.ids = append(status.ids, page.DetectorIds...)
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
		// A detector that exists may be suspended: only an enabled one is
		// on.
		if len(status.ids) > 0 {
			detector, err := api.GetDetector(ctx, &guardduty.GetDetectorInput{DetectorId: aws.String(status.ids[0])})
			if err != nil {
				// Whether the detector is on is not known: a gap naming
				// the call, never off.
				out.gaps = append(out.gaps, c.detailGap("GetDetector", err))
				return out, nil
			}
			if detector.Status == guarddutytypes.DetectorStatusEnabled {
				status.state = findingsOn
			}
		}
	}
	out.resources = append(out.resources, c.statusRecord(status, stored))
	if status.state != findingsOn {
		out.gaps = append(out.gaps, c.offGap())
		return out, nil
	}
	detector := status.ids[0]
	high := map[string]guarddutytypes.Condition{
		"severity":         {GreaterThanOrEqual: aws.Int64(guardDutyHigh)},
		"service.archived": {Equals: []string{"false"}},
	}
	// The highest severity first, each page described as it is listed:
	// a read the budget stops keeps the worst findings it reached.
	var token *string
	seen := 0
	for {
		if !c.budgetAllows(2) {
			out.gaps = append(out.gaps, c.capGap("ListFindings", seen, 0))
			break
		}
		page, err := api.ListFindings(ctx, &guardduty.ListFindingsInput{DetectorId: aws.String(detector), MaxResults: aws.Int32(50),
			NextToken: token, FindingCriteria: &guarddutytypes.FindingCriteria{Criterion: high},
			SortCriteria: &guarddutytypes.SortCriteria{AttributeName: aws.String("severity"), OrderBy: guarddutytypes.OrderByDesc}})
		if err != nil {
			return out, err
		}
		if len(page.FindingIds) > 0 {
			found, err := api.GetFindings(ctx, &guardduty.GetFindingsInput{DetectorId: aws.String(detector), FindingIds: page.FindingIds})
			if err != nil {
				return out, err
			}
			for _, finding := range found.Findings {
				if finding.Service != nil && derefBool(finding.Service.Archived) {
					continue
				}
				out.resources = append(out.resources, c.guardDutyRecord(finding))
			}
		}
		seen += len(page.FindingIds)
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	if !fresh {
		// The medium findings count toward hygiene only: their number is
		// read with the status, never their contents.
		medium := map[string]guarddutytypes.Condition{
			"severity":         {GreaterThanOrEqual: aws.Int64(guardDutyMedium), LessThan: aws.Int64(guardDutyHigh)},
			"service.archived": {Equals: []string{"false"}},
		}
		mediumIDs, counted, err := c.guardDutyIDs(ctx, api, detector, medium)
		if err != nil {
			return out, err
		}
		if counted {
			out.resources = append(out.resources, c.hygieneRecord(len(mediumIDs)))
		} else {
			// The budget stopped the count: capped, and the last count
			// stands rather than one that only looks smaller.
			out.gaps = append(out.gaps, c.capGap("ListFindings", len(mediumIDs), 0))
			if held, ok := stored[c.hygieneARN()]; ok {
				out.resources = append(out.resources, held)
			}
		}
	} else if held, ok := stored[c.hygieneARN()]; ok {
		out.resources = append(out.resources, held)
	}
	return c.settled(out, stored), nil
}

// settled keeps the stored record of every finding and count read again
// with the same answer, so an hour with nothing new writes no new
// generation. The status record keeps its own read time: it says when the
// status was last read.
func (c *call) settled(out result, stored map[string]model.Resource) result {
	for index, record := range out.resources {
		if record.Attributes[model.AttrKind] != findingKindStatus {
			out.resources[index] = unchangedAnswer(record, stored)
		}
	}
	return out
}

// guardDutyIDs pages the finding IDs criteria select, under the budget;
// complete is false when the budget stopped it.
func (c *call) guardDutyIDs(ctx context.Context, api *guardduty.Client, detector string, criteria map[string]guarddutytypes.Condition) ([]string, bool, error) {
	var ids []string
	var token *string
	for {
		if !c.pageAllowed() {
			return ids, false, nil
		}
		page, err := api.ListFindings(ctx, &guardduty.ListFindingsInput{DetectorId: aws.String(detector), MaxResults: aws.Int32(50),
			NextToken: token, FindingCriteria: &guarddutytypes.FindingCriteria{Criterion: criteria}})
		if err != nil {
			return ids, false, err
		}
		ids = append(ids, page.FindingIds...)
		if token = page.NextToken; deref(token) == "" {
			return ids, true, nil
		}
	}
}

// guardDutyRecord keeps a GuardDuty finding's allowlisted fields. The
// affected resource is the one GuardDuty names: an instance, a cluster, a
// bucket, a function or a database; for an attack sequence, which has no
// resource details of its own, the primary resource of the sequence.
func (c *call) guardDutyRecord(finding guarddutytypes.Finding) model.Resource {
	resource, kind := c.guardDutyResource(finding.Resource)
	if resource == "" && finding.Service != nil && finding.Service.Detection != nil && finding.Service.Detection.Sequence != nil {
		resource = c.sequenceResource(finding.Service.Detection.Sequence.Resources)
	}
	record := c.findingRecord(deref(finding.Arn), deref(finding.Type), resource)
	record.Attributes[model.AttrFindingID] = deref(finding.Id)
	if finding.Severity != nil {
		record.Attributes[model.AttrSeverity] = strconv.FormatFloat(*finding.Severity, 'f', 1, 64)
	}
	if kind != "" {
		record.Attributes[model.AttrResourceType] = kind
	}
	first, last := findingTime(finding.CreatedAt), findingTime(finding.UpdatedAt)
	if finding.Service != nil {
		if at := findingTime(finding.Service.EventFirstSeen); !at.IsZero() {
			first = at
		}
		if at := findingTime(finding.Service.EventLastSeen); !at.IsZero() {
			last = at
		}
	}
	setSeen(record, first, last)
	return record
}

func (c *call) guardDutyResource(resource *guarddutytypes.Resource) (arn, kind string) {
	if resource == nil {
		return "", ""
	}
	kind = deref(resource.ResourceType)
	switch {
	case resource.EksClusterDetails != nil && deref(resource.EksClusterDetails.Arn) != "":
		return deref(resource.EksClusterDetails.Arn), kind
	case resource.InstanceDetails != nil && deref(resource.InstanceDetails.InstanceId) != "":
		return model.ARN(c.partition, "ec2", c.unit.Region, c.unit.Account, "instance/"+deref(resource.InstanceDetails.InstanceId)), kind
	case len(resource.S3BucketDetails) > 0 && deref(resource.S3BucketDetails[0].Arn) != "":
		return deref(resource.S3BucketDetails[0].Arn), kind
	case resource.LambdaDetails != nil && deref(resource.LambdaDetails.FunctionArn) != "":
		return deref(resource.LambdaDetails.FunctionArn), kind
	case resource.RdsDbInstanceDetails != nil && deref(resource.RdsDbInstanceDetails.DbInstanceArn) != "":
		return deref(resource.RdsDbInstanceDetails.DbInstanceArn), kind
	}
	return "", kind
}

// sequenceRanks orders the resources of an attack sequence by how well
// each names what was compromised: the cluster before its nodes, a node
// before a bucket. Workloads, containers, access keys and the rest have no
// ARN of their own and are never kept.
var sequenceRanks = map[guarddutytypes.FindingResourceType]int{
	guarddutytypes.FindingResourceTypeEksCluster:  1,
	guarddutytypes.FindingResourceTypeEc2Instance: 2,
	guarddutytypes.FindingResourceTypeS3Bucket:    3,
}

// sequenceResource is the ARN of an attack sequence's primary resource,
// "" when it names none Versus keeps. Only the ARN is kept, built from the
// resource's own ID for a node or a bucket; names, tags and data are not.
func (c *call) sequenceResource(resources []guarddutytypes.ResourceV2) string {
	best, rank := "", 0
	for _, resource := range resources {
		at, ok := sequenceRanks[resource.ResourceType]
		if !ok || rank != 0 && at >= rank {
			continue
		}
		id := deref(resource.Uid)
		var arn string
		switch resource.ResourceType {
		case guarddutytypes.FindingResourceTypeEksCluster:
			if strings.HasPrefix(id, "arn:") && strings.Contains(id, ":eks:") {
				arn = id
			}
		case guarddutytypes.FindingResourceTypeEc2Instance:
			if strings.HasPrefix(id, "i-") {
				region := cmp.Or(deref(resource.Region), c.unit.Region)
				arn = model.ARN(c.partition, "ec2", region, c.unit.Account, "instance/"+id)
			}
		case guarddutytypes.FindingResourceTypeS3Bucket:
			switch {
			case strings.HasPrefix(id, "arn:") && strings.Contains(id, ":s3:::"):
				arn = id
			case id != "" && !strings.ContainsAny(id, ":/"):
				arn = "arn:" + c.partition + ":s3:::" + id
			}
		}
		if arn != "" {
			best, rank = arn, at
		}
	}
	return best
}

func (c *call) hygieneARN() string {
	return model.ARN(c.partition, c.unit.Service, c.unit.Region, c.unit.Account, "hygiene")
}

// hygieneRecord counts the findings kept only as a number.
func (c *call) hygieneRecord(count int) model.Resource {
	record := c.settingRecord(c.hygieneARN(), "", c.unit.Service)
	record.Attributes[model.AttrKind] = findingKindHygiene
	record.Attributes[model.AttrFindingCount] = strconv.Itoa(count)
	return record
}

// ---- Inspector ----

func inspectorClient(c *call) (*inspector2.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("inspector2", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return inspector2.NewFromConfig(c.env.config(c.endpointRegion), func(options *inspector2.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// collectInspector reads the Region's active Inspector findings with a
// known exploit. Network reachability findings are left out: the exposure
// rules own paths.
func collectInspector(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := inspectorClient(c)
	if err != nil {
		return out, err
	}
	stored := c.storedSettings(ctx)
	status, fresh := c.storedStatus(ctx, stored)
	if !fresh {
		answer, err := api.BatchGetAccountStatus(ctx, &inspector2.BatchGetAccountStatusInput{AccountIds: []string{c.unit.Account}})
		if err != nil {
			return out, err
		}
		if len(answer.FailedAccounts) > 0 {
			// Inspector could not say: a gap with its cause, never off.
			failed := answer.FailedAccounts[0]
			code := "not_checked"
			if failed.ErrorCode == inspectortypes.ErrorCodeAccessDenied {
				code = CodeDenied
			}
			out.gaps = append(out.gaps, model.Gap{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service,
				Reason: model.GapReasonForCode(code), Operation: "BatchGetAccountStatus"})
			return out, nil
		}
		status = findingsStatus{state: findingsOff}
		for _, account := range answer.Accounts {
			if account.ResourceState == nil {
				continue
			}
			for name, state := range map[string]*inspectortypes.State{"ec2": account.ResourceState.Ec2, "ecr": account.ResourceState.Ecr,
				"lambda": account.ResourceState.Lambda} {
				if state != nil && state.Status == inspectortypes.StatusEnabled {
					status.state = findingsOn
					status.ids = append(status.ids, name)
				}
			}
		}
		sort.Strings(status.ids)
	}
	out.resources = append(out.resources, c.statusRecord(status, stored))
	if status.state != findingsOn {
		out.gaps = append(out.gaps, c.offGap())
		return out, nil
	}
	// The resource types the rules judge (instances and functions) are each
	// read in a list of their own, the most severe first, so findings on
	// images can never take the budget they need; instances read at most
	// inspectorInstanceShare of the budget left, so they never starve the
	// functions. Images are hygiene only: their findings are counted, on
	// the status read, with what budget is left.
	seen, capped := 0, false
	for index, kind := range inspectorJudged {
		pages := 0
		if left, bounded := c.budgetLeft(); bounded && index < len(inspectorJudged)-1 {
			pages = max(left*inspectorInstanceShare/100, 1)
		}
		read, complete, err := c.inspectorFindings(ctx, api, kind, pages, func(finding inspectortypes.Finding) {
			out.resources = append(out.resources, c.inspectorRecord(finding))
		})
		if err != nil {
			return out, err
		}
		seen += read
		capped = capped || !complete
	}
	if capped {
		out.gaps = append(out.gaps, c.capGap("ListFindings", seen, 0))
	}
	if !fresh {
		count, complete, err := c.inspectorFindings(ctx, api, inspectortypes.ResourceTypeAwsEcrContainerImage, 0, func(inspectortypes.Finding) {})
		if err != nil {
			return out, err
		}
		if !complete {
			// The budget stopped the count: it is a lower bound, and never
			// lower than the last count.
			if held, ok := stored[c.hygieneARN()]; ok {
				if previous, err := strconv.Atoi(held.Attributes[model.AttrFindingCount]); err == nil {
					count = max(count, previous)
				}
			}
		}
		record := c.hygieneRecord(count)
		if !complete {
			record.Attributes[model.AttrNotRead] = "ListFindings"
		}
		out.resources = append(out.resources, record)
	} else if held, ok := stored[c.hygieneARN()]; ok {
		out.resources = append(out.resources, held)
	}
	return c.settled(out, stored), nil
}

// inspectorInstanceShare is the percent of the findings budget left that
// the instance findings may read; the functions read the rest.
const inspectorInstanceShare = 75

// budgetLeft is how many calls the run's budget has left; bounded is false
// for a run without a budget.
func (c *call) budgetLeft() (int, bool) {
	if c.env.meter == nil || c.env.meter.budget <= 0 {
		return 0, false
	}
	made, _, _, _ := c.env.meter.counts()
	return max(c.env.meter.budget-made, 0), true
}

// inspectorJudged are the resource types the known-exploited vulnerability
// rule judges, read in this order.
var inspectorJudged = []inspectortypes.ResourceType{inspectortypes.ResourceTypeAwsEc2Instance, inspectortypes.ResourceTypeAwsLambdaFunction}

// inspectorFindings pages the Region's active findings with a known exploit
// on one resource type, the most severe first, under the findings budget
// and at most pages pages (0 is no limit of its own), and hands each to
// keep. It returns how many it read, and whether it read them all.
func (c *call) inspectorFindings(ctx context.Context, api *inspector2.Client, kind inspectortypes.ResourceType, pages int,
	keep func(inspectortypes.Finding)) (int, bool, error) {
	equals := func(value string) []inspectortypes.StringFilter {
		return []inspectortypes.StringFilter{{Comparison: inspectortypes.StringComparisonEquals, Value: aws.String(value)}}
	}
	criteria := &inspectortypes.FilterCriteria{ExploitAvailable: equals("YES"), FindingStatus: equals("ACTIVE"), ResourceType: equals(string(kind)),
		FindingType: []inspectortypes.StringFilter{{Comparison: inspectortypes.StringComparisonNotEquals, Value: aws.String("NETWORK_REACHABILITY")}}}
	order := &inspectortypes.SortCriteria{Field: inspectortypes.SortFieldSeverity, SortOrder: inspectortypes.SortOrderDesc}
	var token *string
	read, listed := 0, 0
	for {
		if !c.pageAllowed() || pages > 0 && listed >= pages {
			return read, false, nil
		}
		listed++
		page, err := api.ListFindings(ctx, &inspector2.ListFindingsInput{FilterCriteria: criteria, SortCriteria: order, MaxResults: aws.Int32(100), NextToken: token})
		if err != nil {
			return read, false, err
		}
		for _, finding := range page.Findings {
			if finding.Type == inspectortypes.FindingTypeNetworkReachability || finding.ExploitAvailable != inspectortypes.ExploitAvailableYes ||
				finding.Status != inspectortypes.FindingStatusActive {
				continue
			}
			read++
			keep(finding)
		}
		if token = page.NextToken; deref(token) == "" {
			return read, true, nil
		}
	}
}

// inspectorRecord keeps an Inspector finding's allowlisted fields: the
// vulnerability ID is its type.
func (c *call) inspectorRecord(finding inspectortypes.Finding) model.Resource {
	vulnerability := string(finding.Type)
	if finding.PackageVulnerabilityDetails != nil && deref(finding.PackageVulnerabilityDetails.VulnerabilityId) != "" {
		vulnerability = deref(finding.PackageVulnerabilityDetails.VulnerabilityId)
	}
	resource, kind := "", ""
	if len(finding.Resources) > 0 {
		kind = string(finding.Resources[0].Type)
		resource = deref(finding.Resources[0].Id)
		if finding.Resources[0].Type == inspectortypes.ResourceTypeAwsEc2Instance && !strings.HasPrefix(resource, "arn:") {
			region := deref(finding.Resources[0].Region)
			if region == "" {
				region = c.unit.Region
			}
			resource = model.ARN(c.partition, "ec2", region, c.unit.Account, "instance/"+resource)
		}
		if finding.Resources[0].Type == inspectortypes.ResourceTypeAwsLambdaFunction {
			resource = unqualifiedFunction(resource)
		}
	}
	record := c.findingRecord(deref(finding.FindingArn), vulnerability, resource)
	record.Attributes[model.AttrFindingID] = lastSegment(deref(finding.FindingArn), "/")
	record.Attributes[model.AttrSeverity] = string(finding.Severity)
	record.Attributes[model.AttrExploit] = "yes"
	if kind != "" {
		record.Attributes[model.AttrResourceType] = kind
	}
	setSeen(record, derefTime(finding.FirstObservedAt), derefTime(finding.LastObservedAt))
	return record
}

// unqualifiedFunction is a function ARN without the version or alias
// qualifier Inspector names it with (…:function:name:$LATEST), so it
// matches the function itself.
func unqualifiedFunction(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) > 7 && parts[5] == "function" {
		return strings.Join(parts[:7], ":")
	}
	return arn
}

// ---- IAM Access Analyzer ----

func analyzerClient(c *call) (*accessanalyzer.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("access-analyzer", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return accessanalyzer.NewFromConfig(c.env.config(c.endpointRegion), func(options *accessanalyzer.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// collectAccessAnalyzer reads the active external-access findings of the
// Region's account and organization analyzers. A resource two analyzers
// report for the same principal is kept once.
func collectAccessAnalyzer(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := analyzerClient(c)
	if err != nil {
		return out, err
	}
	stored := c.storedSettings(ctx)
	status, fresh := c.storedStatus(ctx, stored)
	if !fresh {
		status = findingsStatus{state: findingsOff}
		var token *string
		for {
			page, err := api.ListAnalyzers(ctx, &accessanalyzer.ListAnalyzersInput{NextToken: token})
			if err != nil {
				return out, err
			}
			for _, analyzer := range page.Analyzers {
				// Only these analyzers report external access; the
				// unused-access ones report something else.
				external := analyzer.Type == analyzertypes.TypeAccount || analyzer.Type == analyzertypes.TypeOrganization
				if external && analyzer.Status == analyzertypes.AnalyzerStatusActive {
					status.ids = append(status.ids, deref(analyzer.Arn))
				}
			}
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
		if len(status.ids) > 0 {
			status.state = findingsOn
		}
	}
	out.resources = append(out.resources, c.statusRecord(status, stored))
	if status.state != findingsOn {
		out.gaps = append(out.gaps, c.offGap())
		return out, nil
	}
	kept := map[string]bool{}
	seen := 0
	for _, analyzer := range status.ids {
		var token *string
		for {
			if !c.pageAllowed() {
				out.gaps = append(out.gaps, c.capGap("ListFindings", seen, 0))
				return c.settled(out, stored), nil
			}
			page, err := api.ListFindings(ctx, &accessanalyzer.ListFindingsInput{AnalyzerArn: aws.String(analyzer), MaxResults: aws.Int32(100),
				NextToken: token, Filter: map[string]analyzertypes.Criterion{"status": {Eq: []string{"ACTIVE"}}}})
			if err != nil {
				return out, err
			}
			for _, finding := range page.Findings {
				seen++
				if finding.Status != analyzertypes.FindingStatusActive {
					continue
				}
				record := c.analyzerRecord(analyzer, finding)
				key := record.Attributes[model.AttrSubject] + "|" + record.Attributes[model.AttrPrincipalClass] + "|" + record.Attributes[model.AttrPrincipalAccount]
				if kept[key] {
					continue
				}
				kept[key] = true
				out.resources = append(out.resources, record)
			}
			if token = page.NextToken; deref(token) == "" {
				break
			}
		}
	}
	return c.settled(out, stored), nil
}

// analyzerRecord keeps an external-access finding's resource and the class
// and account of the principal it lets in; the condition and the actions
// are not kept.
func (c *call) analyzerRecord(analyzer string, finding analyzertypes.FindingSummary) model.Resource {
	class, account := principalClassOf(finding.Principal, finding.Condition, derefBool(finding.IsPublic))
	record := c.findingRecord(analyzer+"/finding/"+deref(finding.Id), "ExternalAccess", deref(finding.Resource))
	record.Attributes[model.AttrFindingID] = deref(finding.Id)
	record.Attributes[model.AttrResourceType] = string(finding.ResourceType)
	record.Attributes[model.AttrPrincipalClass] = class
	if account != "" {
		record.Attributes[model.AttrPrincipalAccount] = account
	}
	setSeen(record, derefTime(finding.CreatedAt), derefTime(finding.UpdatedAt))
	return record
}

// principalClassOf reduces an Access Analyzer finding's principal to its
// class and, for an account, the account ID. Access Analyzer's own
// IsPublic says "anyone"; a "*" principal it does not call public is
// narrowed by a condition: an organization condition makes it the
// organization, any other (a source VPC or address) makes it
// "conditional", which is not proven open to anyone.
func principalClassOf(principal, condition map[string]string, public bool) (class, account string) {
	if public {
		return "any", ""
	}
	for _, key := range slices.Sorted(maps.Keys(condition)) {
		lower := strings.ToLower(key)
		if lower == "aws:principalorgid" || lower == "aws:principalorgpaths" {
			return "organization", ""
		}
	}
	for _, key := range slices.Sorted(maps.Keys(principal)) {
		value := principal[key]
		switch {
		case value == "*":
			class = "conditional"
		case strings.EqualFold(key, "Service"):
			class = "service"
		case strings.EqualFold(key, "Federated"):
			class = "federated"
		case strings.EqualFold(key, "AWS"):
			if id := principalAccount(value); accountIDPattern.MatchString(id) {
				return "account", id
			}
			if accountIDPattern.MatchString(value) {
				return "account", value
			}
		}
	}
	if class == "" {
		class = "other"
	}
	return class, ""
}

// ---- Security Hub ----

func securityHubClient(c *call, region string) (*securityhub.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("securityhub", region)
	if err != nil {
		return nil, err
	}
	return securityhub.NewFromConfig(c.env.config(region), func(options *securityhub.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// collectSecurityHub reads Security Hub's failed controls, only when its
// optional data setting is on: once from the aggregation Region when there
// is a finding aggregator, else in each Region. When the aggregation
// Region is not one Versus reads, the first Region it reads reads the
// aggregated controls from there. A control failing on one resource under
// two standards is kept once. Security Hub off, read so or answered so,
// is never asked for findings until its status is read again.
func collectSecurityHub(ctx context.Context, c *call) (result, error) {
	var out result
	if !c.securityHub {
		// Read nothing from AWS; a hub seen on before stays marked so.
		out.resources = append(out.resources, c.statusRecord(findingsStatus{state: findingsOptionalOff}, c.storedSettings(ctx)))
		out.readNothing = true
		return out, nil
	}
	api, err := securityHubClient(c, c.endpointRegion)
	if err != nil {
		return out, err
	}
	stored := c.storedSettings(ctx)
	status, fresh := c.storedStatus(ctx, stored)
	if fresh && status.state == findingsOptionalOff {
		fresh = false
	}
	if !fresh {
		page, err := api.ListFindingAggregators(ctx, &securityhub.ListFindingAggregatorsInput{})
		if err != nil && !hubNotEnabled(err) {
			return out, err
		}
		status = findingsStatus{state: findingsOn}
		if hubNotEnabled(err) {
			status.state = findingsOff
		} else if len(page.FindingAggregators) > 0 {
			if region := arnRegion(deref(page.FindingAggregators[0].FindingAggregatorArn)); region != "" {
				status.ids = []string{region}
				if region != c.unit.Region {
					status.state = findingsElsewhere
				}
			}
		}
	}
	if status.state == findingsOff {
		out.resources = append(out.resources, c.statusRecord(status, stored))
		out.gaps = append(out.gaps, c.offGap())
		return out, nil
	}
	if status.state == findingsElsewhere {
		aggregation := status.ids[0]
		if slices.Contains(c.regions, aggregation) || len(c.regions) == 0 || slices.Min(c.regions) != c.unit.Region {
			// Read once, by the aggregation Region's own unit, or by the
			// first Region read when that Region is not read. A status
			// still fresh in the store asked AWS nothing on this run.
			out.resources = append(out.resources, c.statusRecord(status, stored))
			out.readNothing = status.stored
			return c.settled(out, stored), nil
		}
		if api, err = securityHubClient(c, aggregation); err != nil {
			return out, err
		}
	}
	equals := func(values ...string) []securityhubtypes.StringFilter {
		var out []securityhubtypes.StringFilter
		for _, value := range values {
			out = append(out, securityhubtypes.StringFilter{Comparison: securityhubtypes.StringFilterComparisonEquals, Value: aws.String(value)})
		}
		return out
	}
	filters := &securityhubtypes.AwsSecurityFindingFilters{ComplianceStatus: equals("FAILED"), RecordState: equals("ACTIVE"),
		WorkflowStatus: equals("NEW", "NOTIFIED"), ProductName: equals("Security Hub")}
	kept := map[string]bool{}
	var records []model.Resource
	var token *string
	seen := 0
	for {
		if !c.pageAllowed() {
			out.gaps = append(out.gaps, c.capGap("GetFindings", seen, 0))
			break
		}
		page, err := api.GetFindings(ctx, &securityhub.GetFindingsInput{Filters: filters, MaxResults: aws.Int32(100), NextToken: token})
		if hubNotEnabled(err) {
			// Turned off since its status was read: stored as off now.
			status = findingsStatus{state: findingsOff}
			break
		}
		if err != nil {
			return out, err
		}
		for _, finding := range page.Findings {
			seen++
			record, key := c.controlRecord(finding)
			if key == "" || kept[key] {
				continue
			}
			kept[key] = true
			records = append(records, record)
		}
		if token = page.NextToken; deref(token) == "" {
			break
		}
	}
	out.resources = append(out.resources, c.statusRecord(status, stored))
	if status.state == findingsOff {
		out.gaps = append(out.gaps, c.offGap())
		return out, nil
	}
	out.resources = append(out.resources, records...)
	return c.settled(out, stored), nil
}

// controlRecord keeps a failed control finding's control ID, resource and
// severity; key is the control and resource it is kept once for.
func (c *call) controlRecord(finding securityhubtypes.AwsSecurityFinding) (model.Resource, string) {
	control := ""
	if finding.Compliance != nil {
		control = deref(finding.Compliance.SecurityControlId)
	}
	if control == "" {
		return model.Resource{}, ""
	}
	resource := ""
	if len(finding.Resources) > 0 {
		resource = deref(finding.Resources[0].Id)
	}
	key := control + "|" + resource
	id := model.ARN(c.partition, "securityhub", c.unit.Region, c.unit.Account, "control/"+control) + "#" + shortDigest(resource)
	record := c.findingRecord(id, control, resource)
	record.Attributes[model.AttrFindingID] = control
	if finding.Severity != nil && finding.Severity.Label != "" {
		record.Attributes[model.AttrSeverity] = string(finding.Severity.Label)
	}
	setSeen(record, findingTime(finding.FirstObservedAt), findingTime(finding.LastObservedAt))
	return record, key
}

// hubNotEnabled reports Security Hub answering that the account has not
// turned it on.
func hubNotEnabled(err error) bool {
	var apiError smithy.APIError
	if !errors.As(err, &apiError) {
		return false
	}
	return awsCode(apiError.ErrorCode()) == "InvalidAccessException" && strings.Contains(strings.ToLower(apiError.ErrorMessage()), "not subscribed")
}

// arnRegion is the Region field of an ARN.
func arnRegion(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return ""
	}
	return parts[3]
}
