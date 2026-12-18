// Package collect reads a connected AWS account into committed snapshots:
// inventory, typed relations, applications, health, security flags and the
// CloudTrail change history. It is read-only: every call is a Describe, List,
// Get (metadata) or LookupEvents operation, and every call waits on the same
// per-account, per-region limiter the settings probes use.
package collect

import (
	"context"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// Kind groups units by how often they run.
type Kind string

const (
	// KindInventory units describe what exists.
	KindInventory Kind = "inventory"
	// KindHealth units describe what is unhealthy now.
	KindHealth Kind = "health"
	// KindChanges is the CloudTrail poller.
	KindChanges Kind = "changes"
	// KindPolicy units read resource policies (bucket, key and repository
	// policies); bucket and key requests are metered. They run on
	// PolicyInterval.
	KindPolicy Kind = "policy"
)

// PolicyInterval is the shortest time between two reads of a policy unit:
// metered reads run at most four times a day, whatever the inventory
// interval.
const PolicyInterval = 6 * time.Hour

// Detail fan-out caps. Beyond them a unit still commits its list and names
// the unread remainder as a gap.
const (
	maxTargetGroupHealth = 100
	maxStacksDescribed   = 50
	maxBucketDetails     = 200
	maxQueueDetails      = 200
	maxRuleTargets       = 100
	maxClusters          = 50
	maxServicesPerCall   = 10
	maxHealthEvents      = 20
	maxApplications      = 50
	maxNodegroups        = 100
)

// KindOf names the collection kind of a unit service: health units run on
// the health interval, the change poller on its own, the rest are inventory.
func KindOf(service string) Kind {
	if service == snapshot.ChangeService {
		return KindChanges
	}
	if kind, ok := specKinds[service]; ok {
		return kind
	}
	return KindInventory
}

// specKinds is each unit service's kind, from specs. The scheduler asks
// for a unit's kind for every unit and stretch level it prices on every
// tick, so the answer is a map lookup rather than a walk of specs.
var specKinds = func() map[string]Kind {
	kinds := make(map[string]Kind, len(specs))
	for _, entry := range specs {
		if _, ok := kinds[entry.service]; !ok {
			kinds[entry.service] = entry.kind
		}
	}
	return kinds
}()

// spec describes one unit service.
type spec struct {
	service string
	global  bool
	kind    Kind
	run     func(context.Context, *call) (result, error)
}

// specs is the full unit list in collection order. Health-kind units run
// first so a first sync shows what is broken early.
var specs = []spec{
	{service: "cloudwatch", kind: KindHealth, run: collectCloudWatch},
	{service: "ecs", kind: KindHealth, run: collectECS},
	{service: "elbv2", kind: KindHealth, run: collectELB},
	{service: "ec2", kind: KindHealth, run: collectEC2},
	{service: "rds", kind: KindHealth, run: collectRDS},
	{service: "cloudformation", kind: KindHealth, run: collectCloudFormation},
	{service: "aws-health", global: true, kind: KindHealth, run: collectAWSHealth},
	{service: "vpc", kind: KindInventory, run: collectVPC},
	{service: "auto-scaling", kind: KindInventory, run: collectAutoScaling},
	{service: "lambda", kind: KindInventory, run: collectLambda},
	{service: "eks", kind: KindInventory, run: collectEKS},
	{service: "dynamodb", kind: KindInventory, run: collectDynamoDB},
	{service: "elasticache", kind: KindInventory, run: collectElastiCache},
	{service: "sqs", kind: KindInventory, run: collectSQS},
	{service: "sns", kind: KindInventory, run: collectSNS},
	{service: "eventbridge", kind: KindInventory, run: collectEventBridge},
	{service: "step-functions", kind: KindInventory, run: collectStepFunctions},
	{service: "kinesis", kind: KindInventory, run: collectKinesis},
	{service: "api-gateway", kind: KindInventory, run: collectAPIGateway},
	{service: snapshot.TagService, kind: KindInventory, run: collectTags},
	{service: snapshot.AppRegistryService, kind: KindInventory, run: collectAppRegistry},
	{service: "s3", global: true, kind: KindInventory, run: collectS3},
	{service: "cloudfront", global: true, kind: KindInventory, run: collectCloudFront},
	{service: "route53", global: true, kind: KindInventory, run: collectRoute53},
	{service: "iam", global: true, kind: KindInventory, run: collectIAM},
	{service: serviceCredentialReport, global: true, kind: KindInventory, run: collectCredentialReport},
	{service: serviceRoleUse, global: true, kind: KindInventory, run: collectRoleUse},
	{service: serviceTransitGateway, kind: KindInventory, run: collectTransitGateways},
	{service: serviceRAM, kind: KindInventory, run: collectRAM},
	{service: serviceOrganizations, global: true, kind: KindInventory, run: collectOrganization},
	{service: serviceTrails, kind: KindInventory, run: collectTrails},
	{service: serviceCertificates, kind: KindInventory, run: collectCertificates},
	{service: serviceInsights, kind: KindInventory, run: collectInsights},
	{service: serviceQuotas, kind: KindInventory, run: collectQuotas},
	{service: serviceSupportDates, kind: KindInventory, run: collectSupportDates},
	{service: serviceDatabaseEvents, kind: KindInventory, run: collectDatabaseEvents},
	{service: serviceNetworkACLs, kind: KindInventory, run: collectNetworkACLs},
	{service: serviceListeners, kind: KindInventory, run: collectListeners},
	{service: serviceFunctionURLs, kind: KindInventory, run: collectFunctionURLs},
	{service: serviceAPIAuth, kind: KindInventory, run: collectAPIAuth},
	{service: servicePublicImages, kind: KindInventory, run: collectPublicImages},
	{service: serviceDBSnapshots, kind: KindInventory, run: collectDBSnapshots},
	{service: serviceVolumes, kind: KindInventory, run: collectVolumes},
	{service: serviceGuardDuty, kind: KindInventory, run: collectGuardDuty},
	{service: serviceInspector, kind: KindInventory, run: collectInspector},
	{service: serviceAccessAnalyzer, kind: KindInventory, run: collectAccessAnalyzer},
	{service: serviceSecurityHub, kind: KindInventory, run: collectSecurityHub},
	{service: serviceConfig, kind: KindInventory, run: collectConfig},
	{service: serviceECR, kind: KindPolicy, run: collectECR},
	{service: serviceKMS, kind: KindPolicy, run: collectKMS},
	{service: serviceS3Policy, global: true, kind: KindPolicy, run: collectBucketPolicies},
}

// Services lists every unit service the collectors produce, in collection
// order, including the change poller.
func Services() []string {
	out := make([]string, 0, len(specs)+1)
	for _, entry := range specs {
		out = append(out, entry.service)
	}
	return append(out, snapshot.ChangeService)
}

// fixActions returns the IAM actions that clear a denial for a unit service.
func fixActions(service string) []string { return catalog.FixActionsFor(service) }

// result is one unit's candidate before it is committed.
type result struct {
	resources []model.Resource
	health    []model.Health
	flags     []model.SecurityFlag
	gaps      []model.Gap
	// readNothing says the unit asked AWS nothing (its optional read is
	// off): what it commits never counts as a read of its Region.
	readNothing bool
}

// call is the context one unit runs with.
type call struct {
	env       env
	unit      model.Unit
	partition string
	// endpointRegion is the region a regional client signs for; for a global
	// unit it is the limiter region.
	endpointRegion string
	allowlist      map[string]bool
	appTagKeys     []string
	now            time.Time
	// writer commits for this sync and refuses writes once the account or
	// region was purged.
	writer *snapshot.Writer
	// transientCode is the error code of the first detail call that failed
	// for a passing reason. A unit with one keeps its last good generation.
	transientCode string
	// tries counts the calls of each per-item detail operation (one call
	// per bucket, target group, cluster), so the failures of one operation
	// can be named once with how many items were read.
	tries map[string]int
	// changes reads the CloudTrail changes already stored for the account;
	// nil when there is no store.
	changes func(ctx context.Context, query snapshot.Query, since, until time.Time) (snapshot.ChangesResult, error)
	// inventory reads the resources already stored for the account; nil
	// when there is no store.
	inventory func(ctx context.Context, query snapshot.Query) (snapshot.ResourcesResult, error)
	// storedHealth reads the health items already stored for the account;
	// nil when there is no store.
	storedHealth func(ctx context.Context, query snapshot.Query) (snapshot.HealthResult, error)
	// generateReports lets the credential report read ask IAM for a new
	// report (Options.GenerateCredentialReport).
	generateReports bool
	// securityHub lets the Security Hub unit read failed controls
	// (Options.SecurityHub).
	securityHub bool
	// readerRole is the role Versus reads the account through
	// (Target.ReaderRole), or "".
	readerRole string
	// regions are the Regions the sync reads.
	regions []string
	// logf writes a default-level line the user can act on.
	logf func(format string, args ...any)
	// changeShare and changesOver are the target's (Target.changeShare,
	// Target.changesOver), for a change poll.
	changeShare int
	changesOver bool
	// changeCost is what the Region's change polls cost at their interval
	// in force (Target.changeCosts).
	changeCost changeCost
	// changePageShare, changeFallback, changeSqueeze and changeHeadroom are
	// the target's.
	changePageShare  int
	changeFallback   time.Duration
	changeSqueeze    string
	changeRelease    bool
	changeHeadroom   float64
	changeBusy       bool
	changePaced      bool
	changeSqueezeAll bool
	changeGoverned   bool
	// changeBudget is what a capped feed's cause adds while the backstop
	// holds the account's reads; changeHeld is set while it holds every
	// poll to one page.
	changeBudget string
	changeHeld   bool
	// changeEvery is the interval the scheduler polls this unit's change
	// feed at (QuietChangesInterval in a quiet Region); zero outside the
	// scheduler.
	changeEvery time.Duration
	// changeSwitch is set when the scheduler made the poll due only
	// because the pair's stored poll interval is shorter than changeEvery.
	changeSwitch bool
	// flood is the Region's flood state from its polls before this one:
	// with this poll's own reading added, it says whether a stretch a
	// page budget under the normal one leaves unread is the Region's own
	// writes' (too busy) or the daily call budget's.
	flood floodState
	// recheck, set by a unit run, reads the unit again this long after it
	// commits, sooner than its cadence: AWS was still preparing part of
	// the answer.
	recheck time.Duration
	// notSetCount counts the settings AWS answered as not set in this run.
	notSetCount int
	// fullReadAt is when this process last read every item of the unit's
	// health (every target group's targets), zero when it never has;
	// healthInterval is the normal health cadence. A run sooner than that,
	// on the fast cadence, reads only what made it fast. fullRead is set
	// by a run that read every item.
	fullReadAt     time.Time
	healthInterval time.Duration
	fullRead       bool
	// catchUp, set by a change poll, is how many of its pages read back
	// over history a steady poll does not read.
	catchUp int
	// firstRead is set on the run that committed the unit's first
	// generation: its calls go on the first-read ledger row.
	firstRead bool
	// changeDriven is set on a run due only because changes made the unit
	// stale: its calls go on the unit's re-read ledger row.
	changeDriven bool
	// partialCalls, set by a full read, is what a run reading only what is
	// unhealthy would cost now: its lists and the unhealthy items.
	partialCalls int
	// namedRead, set by a re-read of named resources, is how many it read.
	namedRead int
	// mergedOn, set by a re-read of named resources, is the stored
	// generation its records were merged into: the commit lands only while
	// it is still the current one. remerge merges the same records into
	// the generation current now, with its sequence; ok is false when
	// none can be read.
	mergedOn uint64
	remerge  func(ctx context.Context) (merged result, seq uint64, ok bool)
	// heldNamed, set by remerge, are the named resources it left as the
	// other replica's generation holds them: they are read again on the
	// next poll.
	heldNamed []string
	// driven are the IDs of the changes that drove this run: a rotating
	// read reads the items they touched now, before they settle.
	driven map[string]bool
}

// notSet reports whether err is AWS saying a setting is not set (no bucket
// policy, no public access block, ...), and counts each such answer: the
// unit's commit records how many it found, so the coverage page can say
// how many settings are not set rather than leave it blank.
func (c *call) notSet(err error) bool {
	if !notSetAnswer(err) {
		return false
	}
	c.notSetCount++
	return true
}

// listed counts one call of a list that is read per item but always runs
// to the end (hosted zones and their record pages, attachments, share
// associations): its failures are named "N of M", and the budget never
// cuts it.
func (c *call) listed(operation string) {
	if c.tries == nil {
		c.tries = make(map[string]int)
	}
	c.tries[operation]++
}

// tried counts one call of a per-item detail operation.
//
// It also marks the next request as a per-item detail call, the calls the
// run's budget limits; resource, when given, names the item, so one the
// budget skips is shown as not read.
func (c *call) tried(operation string, resource ...string) {
	if c.tries == nil {
		c.tries = make(map[string]int)
	}
	c.tries[operation]++
	arn := ""
	if len(resource) > 0 {
		arn = resource[0]
	}
	c.env.meter.mark(operation, arn)
}

func (c *call) arn(service, resource string) string {
	region := c.unit.Region
	if region == model.GlobalRegion {
		region = ""
	}
	return model.ARN(c.partition, service, region, c.unit.Account, resource)
}

func (c *call) regionalARN(service, region, resource string) string {
	return model.ARN(c.partition, service, region, c.unit.Account, resource)
}

// newResource starts a resource owned by this unit.
func (c *call) newResource(arn, typ, name, state string) model.Resource {
	return model.Resource{
		ARN:     arn,
		Service: c.unit.Service,
		Type:    typ,
		Account: c.unit.Account,
		Region:  c.unit.Region,
		Name:    name,
		State:   state,
	}
}

// applyTags resolves the tag-based application from the first configured
// tag key that is allowlisted and set, then redacts values outside the
// allowlist: the application is a tag value too, kept only when its tag key
// is allowlisted.
func (c *call) applyTags(resource *model.Resource, tags map[string]string) {
	if len(tags) == 0 {
		return
	}
	for _, key := range c.appTagKeys {
		if !model.TagAllowed(c.allowlist, key) {
			continue
		}
		if value := strings.TrimSpace(tags[key]); value != "" && resource.App == "" {
			resource.App = clip(value, 128)
			resource.AppSource = snapshot.AppSourceTags
			resource.AppTag = key
		}
	}
	if clusters := model.ClusterTagAttribute(tags); clusters != "" {
		if resource.Attributes == nil {
			resource.Attributes = map[string]string{}
		}
		resource.Attributes[model.AttrClusterTags] = clusters
	}
	resource.Tags = tags
	model.RedactName(resource, c.allowlist)
}

func (c *call) healthItem(resource, source string, status model.HealthStatus, summary string, since time.Time, ref string) model.Health {
	return model.Health{
		Resource: resource,
		Account:  c.unit.Account,
		Region:   c.unit.Region,
		Source:   source,
		Status:   status,
		Summary:  summary,
		Since:    since.UTC(),
		Ref:      ref,
	}
}

func (c *call) flag(resource string, kind model.SecurityFlagKind, summary string) model.SecurityFlag {
	return model.SecurityFlag{Resource: resource, Account: c.unit.Account, Region: c.unit.Region, Kind: kind, Summary: summary}
}

// detailGap names one detail call that could not be read. A failure that
// may pass on the next attempt (throttling, a timeout, the network) is
// remembered so the unit keeps its last good generation instead of
// replacing detail with nothing.
func (c *call) detailGap(operation string, err error) model.Gap {
	code := c.env.resolve(errorCode(err))
	if transientCode(code) && c.transientCode == "" {
		c.transientCode = code
	}
	return model.Gap{
		Account:   c.unit.Account,
		Region:    c.unit.Region,
		Service:   c.unit.Service,
		Reason:    model.GapReasonForCode(code),
		Operation: operation,
	}
}

// transientCode reports whether a failure may clear by itself. A denial or
// a missing subscription stays until someone changes the account.
func transientCode(code string) bool {
	switch code {
	case "", CodeDenied, CodeNotOnPlan, CodeNotInRegion, CodeCapped:
		// A call the budget skipped is not a failure: the run commits
		// with it named, unless a real failure keeps the last read.
		return false
	}
	return true
}

// capGap names detail calls skipped because a fan-out cap was reached:
// seen items were read; total is how many exist, or zero when the unit
// stopped before it could know.
func (c *call) capGap(operation string, seen, total int) model.Gap {
	if total < seen {
		total = 0
	}
	return model.Gap{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service, Reason: model.GapCapped,
		Operation: operation, Seen: seen, Total: total}
}

// mergeDetailGaps folds the gaps of one unit into one per operation and
// reason, in first-seen order. A per-item operation (counted with tried)
// gets Seen as the calls that answered and Total as the calls made, so 7
// denied function calls out of 35 read as one gap "28 of 35". A cap gap
// keeps its own counts.
func (c *call) mergeDetailGaps(gaps []model.Gap) []model.Gap {
	if len(gaps) == 0 {
		return gaps
	}
	type key struct {
		operation string
		reason    model.GapReason
	}
	// A capped gap with no counts is a call the run's budget refused: it
	// counts against its operation like a failed call. A fan-out cap keeps
	// its own counts.
	counted := func(gap model.Gap) bool {
		return gap.Reason != model.GapCapped || gap.Seen == 0 && gap.Total == 0
	}
	failed := make(map[string]int)
	for _, gap := range gaps {
		if counted(gap) {
			failed[gap.Operation]++
		}
	}
	index := make(map[key]int, len(gaps))
	out := make([]model.Gap, 0, len(gaps))
	for _, gap := range gaps {
		k := key{gap.Operation, gap.Reason}
		if position, ok := index[k]; ok {
			if gap.Reason == model.GapCapped {
				merged := &out[position]
				merged.Seen = max(merged.Seen, gap.Seen)
				merged.Total = max(merged.Total, gap.Total)
			}
			continue
		}
		if tries := c.tries[gap.Operation]; counted(gap) && gap.Operation != "" && tries > 0 {
			gap.Total = tries
			gap.Seen = max(tries-failed[gap.Operation], 0)
		}
		index[k] = len(out)
		out = append(out, gap)
	}
	return out
}

func clip(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func derefInt32(value *int32) int32 {
	if value == nil {
		return 0
	}
	return *value
}

func derefBool(value *bool) bool {
	return value != nil && *value
}

func derefTime(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return *value
}

func lastSegment(value, separator string) string {
	if index := strings.LastIndex(value, separator); index >= 0 {
		return value[index+len(separator):]
	}
	return value
}

// unknownSince marks a health signal whose start time AWS does not report.
// A zero time keeps two identical syncs byte-identical, so an unchanged
// account does not grow a new generation on every pass.
var unknownSince time.Time
