// Package model holds the normalized shapes every AWS collector produces and
// every reader consumes: resources, health, changes, security flags and the
// sync state that says how much of a view can be trusted. It is a leaf
// package: it imports only the standard library, so collectors, the snapshot
// store, the change pipeline and later read surfaces can share it without a
// cycle.
package model

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// GlobalRegion is the region label for services that have one endpoint for
// the whole account (S3 listing, CloudFront, Route 53, IAM, AWS Health).
const GlobalRegion = "global"

// ResourcePolicyType is the type of a policy entry: the grants of one
// resource's policy, stored beside the resource (as "<ARN>#policy") rather
// than on it, because they are read on another cadence. It is not a
// resource of its own, so listings, counts and compares leave it out.
const ResourcePolicyType = "resource-policy"

// PolicyEntryService is the unit that holds only policy entries: bucket
// policies.
const PolicyEntryService = "s3-policy"

// TrailType is the type of one CloudTrail trail the trails read keeps: how
// many copies of every call the account's trails keep, for the cost
// estimate. It is not inventory: listings, counts, compares, grouping and
// the graph leave it out, and only a reader that asks for trails sees it.
const TrailType = "trail"

// HealthEventType is the record of an AWS Health event whose affected
// resources a call budget did not read: it carries the not-read marker so
// the event reads as incomplete. Like a trail, it is not inventory.
const HealthEventType = "health-event"

// SettingType is the type of an access setting read beside a resource by
// another unit than the resource's own: a load balancer's listener, a
// function URL, the authorization of an API's routes. It names its
// resource in AttrSubject and, like a health event record, is not
// inventory: listings, counts, compares, grouping and the graph leave it
// out, and only readers that join records beside the inventory see it.
const SettingType = "setting"

// TrailService is the unit that holds only trails.
const TrailService = "trails"

// RedactedValue replaces a tag value whose key is not on the allowlist. The
// key stays visible so a reader can still see which tags exist.
const RedactedValue = "[redacted]"

// Unit is the smallest independently committed piece of a snapshot: one
// service in one region of one account. A failure in one unit never touches
// another.
type Unit struct {
	Account string `json:"account"`
	Region  string `json:"region"`
	Service string `json:"service"`
}

// Key is the stable identifier of a unit inside one organization.
func (unit Unit) Key() string {
	return unit.Account + "/" + unit.Region + "/" + unit.Service
}

// RelationType names a typed edge read from configuration.
type RelationType string

const (
	// RelationInVPC links a resource to the VPC it lives in.
	RelationInVPC RelationType = "in_vpc"
	// RelationInSubnet links a resource to a subnet it uses.
	RelationInSubnet RelationType = "in_subnet"
	// RelationSecurityGroup links a resource to a security group it uses.
	RelationSecurityGroup RelationType = "uses_security_group"
	// RelationRoutesTo links a load balancer to a target group, or a target
	// group to a registered target.
	RelationRoutesTo RelationType = "routes_to"
	// RelationTriggers links an event source (queue, stream, table) to the
	// function it invokes.
	RelationTriggers RelationType = "triggers"
	// RelationSubscribes links a topic to a subscribed endpoint.
	RelationSubscribes RelationType = "subscribes"
	// RelationTargets links an EventBridge rule to one of its targets.
	RelationTargets RelationType = "targets"
	// RelationPartOfStack links a resource to the CloudFormation stack that
	// created it.
	RelationPartOfStack RelationType = "part_of_stack"
	// RelationMemberOf links a member to its group: a service to its
	// cluster, a node group to its cluster, an instance to its group.
	RelationMemberOf RelationType = "member_of"
	// RelationAttachedTo links a network interface or gateway to what it
	// is attached to.
	RelationAttachedTo RelationType = "attached_to"
	// RelationDeadLetter links a queue or function to its dead-letter target.
	RelationDeadLetter RelationType = "dead_letter"
	// RelationOrigin links a distribution to an origin it serves from.
	RelationOrigin RelationType = "origin"
	// RelationMonitors links an alarm to the resource its metric describes.
	RelationMonitors RelationType = "monitors"
	// RelationAssociated links an application or a stack to a resource that
	// belongs to it.
	RelationAssociated RelationType = "associated"
	// RelationContains links a group to a member it manages, such as an Auto
	// Scaling group to its instances.
	RelationContains RelationType = "contains"
	// RelationTriggeredBy links a function to an event source that invokes it.
	RelationTriggeredBy RelationType = "triggered_by"
	// RelationAttachedToTransit links a transit gateway attachment to the
	// transit gateway it attaches to, and to the network it attaches.
	RelationAttachedToTransit RelationType = "attached_to_transit"
	// RelationSharedVia links a resource share to an account, organization
	// or organizational unit it is shared with.
	RelationSharedVia RelationType = "shared_via"
	// RelationAliasOf links a DNS record to the load balancer or
	// distribution host name it points at.
	RelationAliasOf RelationType = "alias_of"
	// RelationTrusts links a role to a principal its trust policy lets
	// assume it.
	RelationTrusts RelationType = "trusts"
	// RelationMayAccess links a resource to a principal its resource policy
	// grants access.
	RelationMayAccess RelationType = "may_access"
)

// RelationKind says how a relation is known.
type RelationKind string

const (
	// RelationConfigured is a relation AWS states in configuration: a
	// listener's target group, a DNS alias, an attachment. A relation
	// stored before kinds existed reads as configured.
	RelationConfigured RelationKind = "configured"
	// RelationKindMayAccess is a relation a policy allows: a role trust or a
	// resource policy grant. It says what is permitted, not what happens.
	RelationKindMayAccess RelationKind = "may_access"
	// RelationInferred is a relation matched by a name or an address: a
	// CNAME whose host name is a load balancer's.
	RelationInferred RelationKind = "inferred"
)

// Access classes a policy grant is reduced to.
const (
	AccessRead  = "read"
	AccessWrite = "write"
	AccessAdmin = "admin"
	// AccessConditional, on a trust that lets in any principal, says a
	// condition on the principal narrows it in a form not judged here, so
	// the trust is not fully proven open to every account.
	AccessConditional = "conditional"
)

// Relation targets that are not ARNs. A target may also be a bare 12-digit
// account ID, an ARN in another account, or a DNS host name.
const (
	// OrgTargetPrefix starts a target naming a whole AWS Organization:
	// "org:o-a1b2c3d4e5".
	OrgTargetPrefix = "org:"
	// AnyPrincipal is the target of a grant to every principal.
	AnyPrincipal = "*"
)

// OrgTarget is the relation target that names an organization.
func OrgTarget(id string) string { return OrgTargetPrefix + id }

// Relation is one typed edge. Target is an ARN when one can be built, else
// the provider identifier the configuration names: an account ID, an
// organization (OrgTarget), or a host name. Kind says how the relation is
// known and Source names the AWS operation it was read from. A policy grant
// carries its access class and resource pattern; Count is how many grants
// the one relation stands for when wide grants were collapsed.
type Relation struct {
	Type    RelationType `json:"type"`
	Target  string       `json:"target"`
	Kind    RelationKind `json:"kind,omitempty"`
	Source  string       `json:"source,omitempty"`
	Access  string       `json:"access,omitempty"`
	Pattern string       `json:"pattern,omitempty"`
	Count   int          `json:"count,omitempty"`
}

// UnmarshalJSON reads a relation; one stored before kinds existed has no
// kind and reads as configured.
func (relation *Relation) UnmarshalJSON(data []byte) error {
	type plain Relation
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*relation = Relation(decoded)
	if relation.Kind == "" {
		relation.Kind = RelationConfigured
	}
	return nil
}

// relationKey is what makes two relations the same link: the source and
// the count are merged, not compared.
type relationKey struct {
	kind            RelationType
	target          string
	how             RelationKind
	access, pattern string
}

func (relation Relation) key() relationKey {
	return relationKey{relation.Type, relation.Target, relation.Kind, relation.Access, relation.Pattern}
}

// NormalizeDNSName is the form host names are matched in: lower case, no
// trailing dot, and no "dualstack." prefix, which Route 53 adds to an alias
// of a load balancer. "DualStack.Web-1.us-east-1.elb.amazonaws.com." and
// "web-1.us-east-1.elb.amazonaws.com" are the same name.
func NormalizeDNSName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimSuffix(name, ".")
	return strings.TrimPrefix(name, "dualstack.")
}

// Resource is one normalized AWS resource. Tags carry every key; values are
// replaced with RedactedValue unless the key is allowlisted. Attributes hold
// a closed set of metadata keys (identifiers, sizes, zones), never bodies,
// environment values or user data.
type Resource struct {
	ARN       string `json:"arn"`
	Service   string `json:"service"`
	Type      string `json:"type"`
	Account   string `json:"account"`
	Region    string `json:"region"`
	App       string `json:"app,omitempty"`
	AppSource string `json:"app_source,omitempty"`
	// AppTag is the tag key App was read from when AppSource is
	// AppSourceTags. App is then a tag value, shown only while that key is
	// on the tag-value allowlist (RedactName).
	AppTag     string            `json:"app_tag,omitempty"`
	Name       string            `json:"name"`
	State      string            `json:"state,omitempty"`
	Tags       map[string]string `json:"tags,omitempty"`
	Relations  []Relation        `json:"relations,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Attribute keys collectors may set. Anything else is dropped by Sanitize.
const (
	AttrID            = "id"
	AttrVPC           = "vpc_id"
	AttrZone          = "availability_zone"
	AttrSize          = "size"
	AttrEngine        = "engine"
	AttrRuntime       = "runtime"
	AttrScheme        = "scheme"
	AttrTaskDef       = "task_definition"
	AttrDesired       = "desired"
	AttrRunning       = "running"
	AttrDNSName       = "dns_name"
	AttrRollout       = "rollout_state"
	AttrPublicIP      = "public_ip"
	AttrStackName     = "stack_name"
	AttrBucketRegion  = "bucket_region"
	AttrApplicationID = "application_id"
	AttrResourceID    = "physical_id"
	// AttrOrganizationID and AttrManagementAccount are the organization an
	// account belongs to and its management account, the only organization
	// facts a member account can read.
	AttrOrganizationID    = "organization_id"
	AttrManagementAccount = "management_account"
	// AttrOwnerAccount is the account that owns a resource another account
	// can see: a shared transit gateway, a received resource share.
	AttrOwnerAccount = "owner_account"
	// AttrSubject is the ARN of the resource a resource-policy entry
	// describes.
	AttrSubject = "subject"
	// AttrClusterTags records each Kubernetes cluster a
	// kubernetes.io/cluster/<name> tag names and whether the resource is
	// owned by it or shared with it ("data-eks=owned,prod-eks=shared").
	// Collectors read it from the tag values before they are redacted, so
	// a hidden "shared" is never taken for ownership.
	AttrClusterTags = "cluster_tags"
	// AttrReadEvents says whether a CloudTrail trail records read
	// management events: "yes", "no" or "unknown" when its event
	// selectors could not be read (an organization trail another account
	// owns). Each trail that does keeps one more copy of every call.
	AttrReadEvents = "read_events"
	// AttrNotRead lists, comma-separated, the detail reads of a resource a
	// run's call budget skipped: what they would say (its flags, its
	// policy's grants, its target health) is not read for this run, never
	// clear. A resource read in full has no such attribute.
	AttrNotRead = "not_read"
	// AttrEngineVersion is a database's or cluster's engine version as AWS
	// reports it ("14.9", "8.0.mysql_aurora.3.04.0", "1.31").
	AttrEngineVersion = "engine_version"
	// AttrTargetStates counts a target group's targets by health state
	// ("healthy=2,unhealthy=1"), over every target it has.
	AttrTargetStates = "target_states"
	// AttrTargets lists up to MaxTargetsListed targets of a target group,
	// unhealthy first, as "id:port state reason" entries separated by
	// "; ". The reason is AWS's code (Target.FailedHealthChecks) or empty.
	AttrTargets = "targets"
	// AttrNotAfter is when a certificate expires, RFC 3339 in UTC.
	AttrNotAfter = "not_after"
	// AttrCertificateType is how a certificate was issued: AMAZON_ISSUED,
	// IMPORTED or PRIVATE.
	AttrCertificateType = "certificate_type"
	// AttrRenewal is a managed certificate's renewal status
	// (PENDING_AUTO_RENEWAL, PENDING_VALIDATION, SUCCESS, FAILED); empty
	// when no renewal has started.
	AttrRenewal = "renewal_status"
	// AttrInUseBy lists, comma-separated, up to MaxInUseByListed resources
	// a certificate is attached to; "none" when it is attached to nothing.
	// Empty means it was not read.
	AttrInUseBy = "in_use_by"
	// AttrRolloutStarted is when an ECS service's current (primary)
	// deployment was created, RFC 3339 in UTC. Unlike the deployment's
	// updatedAt, it does not move as tasks start and stop.
	AttrRolloutStarted = "rollout_started"
	// AttrMaintenanceWindow is a database's weekly maintenance window as AWS
	// writes it, in UTC ("sun:05:00-sun:05:30").
	AttrMaintenanceWindow = "maintenance_window"
	// AttrGlobalCluster is the global database an Aurora cluster belongs
	// to, by its identifier.
	AttrGlobalCluster = "global_cluster"
	// AttrIngress lists a security group's inbound rules, and AttrEntries
	// a network ACL's entries, in the form EncodePortRules writes.
	AttrIngress = "ingress"
	AttrEntries = "entries"
	// AttrDefault is "yes" on what AWS made as the default of its kind:
	// a VPC's main route table, its default network ACL (the one that
	// covers every subnet with no other) and its "default" security group;
	// the Region's default VPC and its default subnets; and the internet
	// gateway attached to the default VPC.
	AttrDefault = "default"
	// AttrIGWRoute is "yes" on a route table whose IPv4 default route
	// (0.0.0.0/0) goes to an internet gateway and is active, "partial"
	// when only a narrower route does, and "no" otherwise; a blackhole
	// route is no route. Empty means not read.
	AttrIGWRoute = "igw_route"
	// AttrIPv6 is "yes" on an instance or network interface that holds an
	// IPv6 address, and on a dual-stack load balancer (one that takes IPv6
	// clients). A dual-stack load balancer with no public IPv4 address
	// also has AttrPublicIP "no".
	AttrIPv6 = "ipv6"
	// AttrInterfaceType is a network interface's type as AWS names it
	// ("interface", "nat_gateway", "vpc_endpoint", ...), and AttrRequester
	// the service that manages it ("amazon-elb", "amazon-rds"), when one
	// does.
	AttrInterfaceType = "interface_type"
	AttrRequester     = "requester"
	// AttrPublic is AWS's own answer to "can anyone reach or use this":
	// "yes" or "no" for a database's public accessibility, a snapshot or
	// image shared with all accounts, or a repository whose policy lets
	// anyone pull; "conditional" for a grant to anyone that a condition
	// we do not model narrows.
	AttrPublic = "public"
	// AttrPort is the port a database listens on, or a listener's port.
	AttrPort = "port"
	// AttrProtocol is a listener's protocol (HTTPS, TCP, ...).
	AttrProtocol = "protocol"
	// AttrEndpointPublic is "yes" when an EKS cluster's API endpoint
	// accepts connections from the internet, and AttrPublicCIDRs the
	// addresses it accepts them from, comma-separated.
	AttrEndpointPublic = "endpoint_public"
	AttrPublicCIDRs    = "public_cidrs"
	// AttrBucketBlock and AttrAccountBlock list, comma-separated, the
	// Block Public Access settings that are on for a bucket and for its
	// account (BlockPublicAcls, IgnorePublicAcls, BlockPublicPolicy,
	// RestrictPublicBuckets); "none" when none is.
	AttrBucketBlock  = "bucket_block"
	AttrAccountBlock = "account_block"
	// AttrPolicyPublic is "yes" when AWS says a bucket's policy makes it
	// public (GetBucketPolicyStatus) and "no" otherwise.
	AttrPolicyPublic = "policy_public"
	// AttrPublicGrants lists the ACL grants to everyone or to every AWS
	// account ("AllUsers:READ,AuthenticatedUsers:WRITE"); "none" when
	// there are none. Empty means the ACL was not read.
	AttrPublicGrants = "public_grants"
	// AttrWebsite is "yes" when a bucket hosts a static website and "no"
	// when it does not; empty means not read.
	AttrWebsite = "website"
	// AttrAuth is how a function URL or an API's routes authenticate
	// callers: AWS_IAM or NONE for a function URL; "none" or "required"
	// for an API, by whether any route takes calls with no
	// authentication at the gateway.
	AttrAuth = "auth"
	// AttrEndpointType is an API's endpoint type: EDGE, REGIONAL or
	// PRIVATE.
	AttrEndpointType = "endpoint_type"
	// AttrOpenRoutes lists up to MaxRoutesListed routes of an API that
	// take calls with no authentication ("GET /orders; POST /orders"),
	// and AttrOpenRouteCount how many there are in all.
	AttrOpenRoutes     = "open_routes"
	AttrOpenRouteCount = "open_route_count"
	// AttrIGWRoute6 is AttrIGWRoute for IPv6: "yes" when ::/0 goes to an
	// internet gateway, "partial" when only a narrower route does.
	AttrIGWRoute6 = "igw_route_v6"
	// AttrTargetGroups lists, comma-separated, the target groups a
	// listener forwards to.
	AttrTargetGroups = "target_groups"
	// AttrAnyoneActions lists, comma-separated and sorted, the actions a
	// bucket policy grants to anyone with no narrowing condition.
	AttrAnyoneActions = "anyone_actions"
	// AttrURLs lists, comma-separated, a function's URLs (by qualified
	// function ARN) that take calls with no authentication.
	AttrURLs = "urls"
	// AttrKind is the kind of resource a setting record answers for
	// ("snapshot", "image", "db-snapshot", "db-cluster-snapshot").
	AttrKind = "kind"
	// AttrCheckedAt is when a setting record's answer was read as it
	// stands, RFC 3339 in UTC: a later read that answers the same keeps
	// it, so an unchanged answer stores the same record. On a credential
	// record it is when IAM generated the credential report it comes from.
	AttrCheckedAt = "checked_at"
	// AttrPassword is "yes" when an IAM user has a console password and
	// "no" when it has none; the root user has none of its own record.
	// AttrPasswordUsed is when the password was last used to sign in,
	// RFC 3339 in UTC; empty when it never was or IAM does not know.
	AttrPassword     = "password"
	AttrPasswordUsed = "password_used"
	// AttrMFA is "yes" when an IAM user or the root user has an MFA device
	// and "no" otherwise.
	AttrMFA = "mfa"
	// AttrAccessKeys lists an identity's access keys in the form
	// EncodeAccessKeys writes: each key's slot, whether it is active, when
	// it was created (last rotated) and when it was last used.
	AttrAccessKeys = "access_keys"
	// AttrRefresh is "denied" on a credential record whose report could
	// not be refreshed because the reader may not generate a new one.
	AttrRefresh = "refresh"
	// AttrLastUsed is when a role was last used, RFC 3339 in UTC, or
	// "never"; empty means not read.
	AttrLastUsed = "last_used"
	// AttrAdmin is "yes" when a role is an administrator (AdministratorAccess
	// attached, or an attached customer managed or inline policy allowing
	// every action on every resource) and "no" when every policy was read
	// and none is; "pending" when its policies wait for a later read; empty
	// means a read failed. Only the verdict is kept, never a policy
	// document.
	AttrAdmin = "admin"
	// AttrExternalIDFor lists, comma-separated, the principals a role's
	// trust lets in only with an ExternalId. The ExternalId itself is
	// never kept.
	AttrExternalIDFor = "external_id_for"
	// AttrCIProvider names the CI identity provider a role trusts through
	// web identity ("github", "gitlab", "terraform", or "other" for an
	// OIDC provider the rules do not judge); AttrCIPinning says how its
	// trust narrows the token's subject ("pinned", "repository wildcard",
	// "no subject condition"); AttrCISubject is the subject pattern that
	// leaves it unpinned, when there is one.
	AttrCIProvider = "ci_provider"
	AttrCIPinning  = "ci_pinning"
	AttrCISubject  = "ci_subject"
	// AttrCIUnrecognised is "yes" on a role that also trusts an OIDC
	// provider the rules do not recognise, beside the one AttrCIProvider
	// names.
	AttrCIUnrecognised = "ci_unrecognised"
	// AttrCreatedAt is when a volume or an IAM user was created and
	// AttrDetachedAt when a volume was last detached (from the stored
	// CloudTrail changes), RFC 3339 in UTC; AttrEncrypted is "yes" or "no".
	AttrCreatedAt  = "created_at"
	AttrDetachedAt = "detached_at"
	AttrEncrypted  = "encrypted"
	// AttrCreatedBy names what created a volume: "cluster:<name>" for a
	// Kubernetes cluster that tags its volumes with its name, "kubernetes"
	// for a CSI driver that does not name the cluster, empty when no tag
	// says.
	AttrCreatedBy = "created_by"
	// AttrFirstPass is set on an item of a capped, rotating per-item read
	// (snapshot sharing, function URLs, API authorization) that was listed
	// when the read's first pass began: "pending" until it is attempted,
	// "failed" when its read failed, then the time of its first answer
	// (RFC 3339), kept for good. An answer whose check time is that time
	// is the item's first, so the item existed when the read began unless
	// its own time or a change event says otherwise; a later change is an
	// ordinary change.
	AttrFirstPass = "first_pass"
	// AttrPassRead and AttrPassTotal are, on a capped read's partial
	// first-pass record, how many of the pass's items have been attempted
	// and how many it covers; AttrPassStarted is when the pass began.
	AttrPassRead    = "pass_read"
	AttrPassTotal   = "pass_total"
	AttrPassStarted = "pass_started"
	// AttrPassListed is "complete" on a first-pass record once the read
	// has listed its items in full: the items the pass covers are fixed
	// from that listing on.
	AttrPassListed = "pass_listed"
	// FirstPassKind is the AttrKind of a capped read's first-pass record,
	// whose State is "complete" or "partial".
	FirstPassKind = "first-pass"
	// AttrManagedBy says who manages a prefix list: "aws" or "customer".
	// AttrOpenTo lists, comma-separated, the world ranges (0.0.0.0/0,
	// ::/0) a customer-managed prefix list holds, "none" when it holds
	// neither; empty means its entries were not read.
	AttrManagedBy = "managed_by"
	AttrOpenTo    = "open_to"
	// AttrPolicyVersion is the default version a customer managed
	// policy's admin verdict (AttrAdmin) was judged at. AttrInlinePolicies
	// is a short digest of the names of a role's inline policies and
	// AttrInlineAdmin their verdict, "yes" or "no": the names and the
	// documents are never kept.
	AttrPolicyVersion  = "policy_version"
	AttrInlinePolicies = "inline_policies"
	AttrInlineAdmin    = "inline_admin"
	// The fields an imported finding (GuardDuty, Inspector, IAM Access
	// Analyzer, Security Hub) keeps; nothing else of it is stored.
	// AttrSubject holds the affected resource's ARN. AttrFindingType is
	// the finding's type (or the vulnerability or control ID),
	// AttrSeverity its severity as the service gives it (a number or a
	// label), AttrFirstSeen and AttrLastSeen the finding's own times (RFC
	// 3339, last seen kept to the day), AttrFindingID the service's ID,
	// AttrExploit "yes" when a known exploit exists, AttrResourceType the
	// kind of the affected resource, and AttrPrincipalClass ("any",
	// "account", "organization", "service", "federated") with
	// AttrPrincipalAccount the outside principal of an external-access
	// finding. AttrFindingCount counts findings kept only as a number (a
	// hygiene count).
	AttrFindingType      = "finding_type"
	AttrSeverity         = "severity"
	AttrFirstSeen        = "first_seen"
	AttrLastSeen         = "last_seen"
	AttrFindingID        = "finding_id"
	AttrExploit          = "exploit"
	AttrResourceType     = "resource_type"
	AttrPrincipalClass   = "principal_class"
	AttrPrincipalAccount = "principal_account"
	AttrFindingCount     = "finding_count"
	// AttrLogging is "yes" when a trail is logging now, "no" when it is
	// stopped; empty means its status was not read. AttrSeenOn is "yes" on
	// a trail, detector, analyzer, Security Hub or Config recorder once it
	// has been read on: switching it off is then a loss of detection, not
	// a service never turned on. AttrKeyState and AttrKeyManager are a KMS
	// key's state (Enabled, Disabled, PendingDeletion) and who manages it
	// (CUSTOMER or AWS).
	AttrLogging    = "logging"
	AttrSeenOn     = "seen_on"
	AttrKeyState   = "key_state"
	AttrKeyManager = "key_manager"
	// AttrKMSKey is the ARN of the customer KMS key a volume, bucket or
	// database is encrypted with.
	AttrKMSKey = "kms_key"
)

// MaxTargetsListed bounds AttrTargets, and MaxInUseByListed AttrInUseBy,
// so one large target group or a certificate on many resources does not
// grow the stored record without bound. The counts stay complete.
const (
	MaxTargetsListed = 50
	MaxInUseByListed = 10
	// MaxKeyVolumesRead bounds the volumes a Region's read for a key
	// pending deletion pages through; a key in a Region with more has
	// "DescribeVolumes" in its AttrNotRead.
	MaxKeyVolumesRead = 2000
	MaxRoutesListed   = 10
)

// DatabaseEventWindow is how long an unplanned database event keeps its
// issue open.
const DatabaseEventWindow = 24 * time.Hour

var allowedAttributes = map[string]bool{
	AttrID: true, AttrVPC: true, AttrZone: true, AttrSize: true, AttrEngine: true,
	AttrRuntime: true, AttrScheme: true, AttrTaskDef: true, AttrDesired: true,
	AttrRunning: true, AttrDNSName: true, AttrRollout: true, AttrPublicIP: true,
	AttrStackName: true, AttrBucketRegion: true, AttrApplicationID: true,
	AttrResourceID: true, AttrOrganizationID: true, AttrManagementAccount: true,
	AttrOwnerAccount: true, AttrSubject: true, AttrClusterTags: true, AttrReadEvents: true, AttrNotRead: true,
	AttrEngineVersion: true, AttrTargetStates: true, AttrTargets: true, AttrNotAfter: true,
	AttrCertificateType: true, AttrRenewal: true, AttrInUseBy: true, AttrRolloutStarted: true, AttrMaintenanceWindow: true, AttrGlobalCluster: true,
	AttrIngress: true, AttrEntries: true, AttrDefault: true, AttrIGWRoute: true, AttrIPv6: true, AttrInterfaceType: true, AttrRequester: true,
	AttrPublic: true, AttrPort: true, AttrProtocol: true, AttrEndpointPublic: true, AttrPublicCIDRs: true, AttrBucketBlock: true,
	AttrAccountBlock: true, AttrPolicyPublic: true, AttrPublicGrants: true, AttrWebsite: true, AttrAuth: true, AttrEndpointType: true,
	AttrOpenRoutes: true, AttrOpenRouteCount: true, AttrIGWRoute6: true, AttrTargetGroups: true, AttrAnyoneActions: true, AttrURLs: true,
	AttrKind: true, AttrCheckedAt: true, AttrPassword: true, AttrPasswordUsed: true, AttrMFA: true, AttrAccessKeys: true,
	AttrRefresh: true, AttrLastUsed: true, AttrAdmin: true, AttrExternalIDFor: true, AttrCIProvider: true, AttrCIPinning: true,
	AttrCISubject: true, AttrCIUnrecognised: true, AttrCreatedAt: true, AttrDetachedAt: true, AttrEncrypted: true, AttrCreatedBy: true,
	AttrManagedBy: true, AttrOpenTo: true, AttrPolicyVersion: true, AttrInlinePolicies: true, AttrInlineAdmin: true,
	AttrFindingType: true, AttrSeverity: true, AttrFirstSeen: true, AttrLastSeen: true, AttrFindingID: true, AttrExploit: true,
	AttrResourceType: true, AttrPrincipalClass: true, AttrPrincipalAccount: true, AttrFindingCount: true,
	AttrLogging: true, AttrSeenOn: true, AttrKeyState: true, AttrKeyManager: true, AttrKMSKey: true,
	AttrFirstPass: true, AttrPassRead: true, AttrPassTotal: true, AttrPassStarted: true, AttrPassListed: true,
}

// AllowedAttribute reports whether key is part of the closed attribute set.
func AllowedAttribute(key string) bool { return allowedAttributes[key] }

// HealthStatus is a closed vocabulary rendered as a word plus an icon.
type HealthStatus string

const (
	HealthOK       HealthStatus = "ok"
	HealthWarning  HealthStatus = "warning"
	HealthCritical HealthStatus = "critical"
	HealthUnknown  HealthStatus = "unknown"
)

// NotReadOperations returns the detail reads a resource's AttrNotRead
// names; nil when it was read in full.
func NotReadOperations(resource Resource) []string {
	value := resource.Attributes[AttrNotRead]
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

// Health sources.
const (
	SourceAlarm          = "alarm"
	SourceInstanceStatus = "instance_status"
	SourceTargetHealth   = "target_health"
	SourceRollout        = "rollout"
	SourceDatabaseEvent  = "database_event"
	SourceAWSHealth      = "aws_health"
	SourceStackStatus    = "stack_status"
	// SourceUpgradeInsight and SourceConfigInsight are EKS cluster
	// insights in error: upgrade readiness and misconfiguration. Ref is
	// the insight ID.
	SourceUpgradeInsight = "eks_upgrade_insight"
	SourceConfigInsight  = "eks_config_insight"
	// SourceServiceQuota and SourceSupportDates are account facts, not
	// health: a quota's applied value and a version's support dates. They
	// name no resource and are always ok; QuotaFactOf and SupportFactOf
	// read them.
	SourceServiceQuota = "service_quota"
	SourceSupportDates = "support_dates"
)

// Health is one health signal about one resource. Resource is the ARN of the
// affected resource when the signal names one; Ref is the alarm, event or
// stack the signal came from.
type Health struct {
	Resource string       `json:"resource,omitempty"`
	Account  string       `json:"account"`
	Region   string       `json:"region"`
	Source   string       `json:"source"`
	Status   HealthStatus `json:"status"`
	Summary  string       `json:"summary"`
	Since    time.Time    `json:"since,omitzero"`
	Ref      string       `json:"ref,omitempty"`
	Children []string     `json:"children,omitempty"`
}

// ActorClass says who made a change, coarsely, without keeping the person's
// session name.
type ActorClass string

const (
	ActorPipeline   ActorClass = "pipeline"
	ActorPerson     ActorClass = "person"
	ActorAWSService ActorClass = "aws_service"
	ActorUnknown    ActorClass = "unknown"
)

// Actor is the classified principal of a change. PrincipalARN is the user or
// role ARN, never an assumed-role session ARN, so a session name (often an
// email address) is not stored.
type Actor struct {
	Class         ActorClass `json:"class"`
	PrincipalType string     `json:"principal_type,omitempty"`
	PrincipalARN  string     `json:"principal_arn,omitempty"`
	SessionClass  string     `json:"session_class,omitempty"`
	// Via names the AWS service that made the call on the principal's
	// behalf (cloudformation, servicecatalog). The change is still the
	// principal's.
	Via string `json:"via,omitempty"`
	// Key is PrincipalKey of the principal's ARN before it was masked: a
	// rule groups and matches on it.
	Key string `json:"key,omitempty"`
}

// Change is one write event in plain language. Fields holds only the
// identifier fields the event's template allowlists; request and response
// bodies are never kept.
type Change struct {
	ID          string    `json:"id"`
	Time        time.Time `json:"time"`
	Account     string    `json:"account"`
	Region      string    `json:"region"`
	Service     string    `json:"service"`
	EventSource string    `json:"event_source"`
	EventName   string    `json:"event_name"`
	Template    string    `json:"template"`
	Summary     string    `json:"summary"`
	// Resources are canonical ARNs only, resolved at ingest from the
	// resource type, account and Region. A name that could not be resolved
	// is kept in Unresolved instead, never guessed into an ARN.
	Resources []string `json:"resources,omitempty"`
	// MaskedKeys are PrincipalKey of each resource ARN masked for display
	// (kept as unresolved): a rule matches the resource on them.
	MaskedKeys []string          `json:"masked_keys,omitempty"`
	Unresolved []string          `json:"unresolved,omitempty"`
	Actor      Actor             `json:"actor"`
	ErrorCode  string            `json:"error_code,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
}

// SecurityFlagKind is the closed list of metadata-only checks.
type SecurityFlagKind string

const (
	FlagPublicExposure SecurityFlagKind = "public_exposure"
	FlagEncryptionOff  SecurityFlagKind = "encryption_off"
	FlagAdminPortOpen  SecurityFlagKind = "admin_port_open"
	FlagNoAlarms       SecurityFlagKind = "no_alarms"
	FlagNoTags         SecurityFlagKind = "no_tags"
)

// SecurityFlag is one metadata finding on one resource.
type SecurityFlag struct {
	Resource string           `json:"resource"`
	Account  string           `json:"account"`
	Region   string           `json:"region"`
	Kind     SecurityFlagKind `json:"kind"`
	Summary  string           `json:"summary"`
}

// GapReason names why data is missing. A gap is never rendered as zero.
type GapReason string

const (
	GapDenied     GapReason = "denied"
	GapNotEnabled GapReason = "not_enabled"
	GapThrottled  GapReason = "throttled"
	GapNotChecked GapReason = "not_checked"
	// GapNotInRegion means the service has no endpoint in the region: there
	// is nothing to read there, which is not a failure.
	GapNotInRegion GapReason = "not_available_in_region"
	// GapNotOnPlan means the account's support plan does not offer the
	// service (AWS Health on Basic support).
	GapNotOnPlan GapReason = "not_on_plan"
	// GapOptionalOff means the read is optional data whose setting is off:
	// Versus did not ask AWS, and nothing was refused. It is still a gap,
	// so what needs the data reads as not assessed.
	GapOptionalOff GapReason = "optional_data_off"
	// GapCapped means a per-cycle fan-out cap stopped the read: Seen were
	// read and the rest were not. With Total unknown the count reads as
	// "more than Seen".
	GapCapped GapReason = "capped"
)

// ReadOutcome is how a read ended, as the coverage view groups it. Every
// gap reason maps to exactly one outcome. A "not set" answer (no bucket
// policy, no tag set) is a successful read and never a gap, so it has no
// outcome here.
type ReadOutcome string

const (
	// OutcomeNotRead is a read that has no answer: denied, throttled, not
	// on the support plan, or not checked. It is a gap.
	OutcomeNotRead ReadOutcome = "not_read"
	// OutcomeCapped is a read stopped by a per-cycle cap. It is a gap.
	OutcomeCapped ReadOutcome = "capped"
	// OutcomeOffInAWS is a feature the account has not turned on (a
	// detector, an analyzer, a log). It is the account's choice, not a gap.
	OutcomeOffInAWS ReadOutcome = "off_in_aws"
	// OutcomeNotOffered is a service with no endpoint in the Region. There
	// is nothing to read, so it is not a gap.
	OutcomeNotOffered ReadOutcome = "not_offered"
)

// OutcomeForReason maps a gap reason onto its read outcome. An unknown
// reason reads as not read, never as clear.
func OutcomeForReason(reason GapReason) ReadOutcome {
	switch reason {
	case GapCapped:
		return OutcomeCapped
	case GapNotEnabled:
		return OutcomeOffInAWS
	case GapNotInRegion:
		return OutcomeNotOffered
	default:
		return OutcomeNotRead
	}
}

// IsGap reports whether an outcome leaves data missing: only not read and
// capped do.
func (outcome ReadOutcome) IsGap() bool {
	return outcome == OutcomeNotRead || outcome == OutcomeCapped
}

// Gap is one named hole in a view: the unit (or one detail call inside it)
// that has no current answer, why, and the last time it had one.
type Gap struct {
	Account    string    `json:"account"`
	Region     string    `json:"region"`
	Service    string    `json:"service"`
	Reason     GapReason `json:"reason"`
	Operation  string    `json:"operation,omitempty"`
	LastGoodAt time.Time `json:"last_good_at,omitzero"`
	// Seen and Total count the items a per-item detail call covered: Seen
	// were read, Total were attempted or known ("28 of 35 functions"). A
	// capped gap with Total zero means more than Seen exist. Both are zero
	// for a single call.
	Seen  int `json:"seen,omitempty"`
	Total int `json:"total,omitempty"`
	// Cause, when known, says in plain words what fills a read the cap
	// stopped: "Most changes in ap-southeast-5 are denied CreateLogStream
	// calls from one role (node-group)".
	Cause string `json:"cause,omitempty"`
}

// Outcome is the read outcome the gap's reason maps to.
func (gap Gap) Outcome() ReadOutcome { return OutcomeForReason(gap.Reason) }

// SyncStatus is the state of one unit.
type SyncStatus string

const (
	// SyncPending means the unit is expected but has never been attempted.
	SyncPending SyncStatus = "pending"
	// SyncOK means the last attempt committed or confirmed a snapshot.
	SyncOK SyncStatus = "ok"
	// SyncFailed means the last attempt failed; any committed snapshot is
	// kept and served as of LastGoodAt.
	SyncFailed SyncStatus = "failed"
)

// SyncState is the honest status of one unit.
type SyncState struct {
	State       SyncStatus `json:"state"`
	LastGoodAt  time.Time  `json:"last_good_at,omitzero"`
	AttemptedAt time.Time  `json:"attempted_at,omitzero"`
	ErrorCode   string     `json:"error_code,omitempty"`
	Gaps        []Gap      `json:"gaps,omitempty"`
	// NotSet is how many settings the last committed read found not set
	// (no bucket policy, no tag set): answers, not gaps. Nil when not
	// known.
	NotSet *int `json:"not_set,omitempty"`
}

// GapReasonForCode maps the closed error vocabulary onto a gap reason.
// Anything unrecognized is not_checked, never zero and never a denial.
func GapReasonForCode(code string) GapReason {
	switch code {
	case "denied", "trust_denied", "external_id_mismatch", "role_not_found":
		return GapDenied
	case "not_on_plan":
		return GapNotOnPlan
	case "region_disabled", "not_enabled":
		return GapNotEnabled
	case "throttled":
		return GapThrottled
	case string(GapCapped):
		return GapCapped
	case string(GapNotInRegion):
		return GapNotInRegion
	default:
		return GapNotChecked
	}
}

// PartitionForRegion returns the ARN partition for a region.
func PartitionForRegion(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	default:
		return "aws"
	}
}

// ARN builds an ARN from its parts.
// PrincipalKey is a stable short keyed hash (HMAC-SHA-256 under the
// deployment's secret, 24 hex characters) of a principal or resource ARN:
// the identity a rule matches on when the ARN itself is masked for display
// (an email-named user), so two people never share one, the email is never
// kept, and a key cannot be reversed by hashing guessed emails.
// It is "" while no secret is loaded: a masked principal is then neither
// matched nor stored by key, rather than keyed by a guessable hash.
func PrincipalKey(arn string) string {
	principalKeyMu.RLock()
	secret := principalKeySecret
	principalKeyMu.RUnlock()
	if arn == "" || len(secret) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(arn))
	return hex.EncodeToString(mac.Sum(nil)[:12])
}

var (
	principalKeyMu     sync.RWMutex
	principalKeySecret []byte
)

// SetPrincipalKeySecret sets the deployment's secret PrincipalKey is keyed
// with. It is set once at start, before any change is read; the secret is
// never logged or exported.
func SetPrincipalKeySecret(secret []byte) {
	principalKeyMu.Lock()
	defer principalKeyMu.Unlock()
	principalKeySecret = append([]byte(nil), secret...)
}

func ARN(partition, service, region, account, resource string) string {
	return "arn:" + partition + ":" + service + ":" + region + ":" + account + ":" + resource
}

// Sanitize returns a copy of resource with attributes outside the closed set
// removed, relations de-duplicated and sorted, and empty maps dropped, so two
// equal inventories always encode to the same bytes.
func Sanitize(resource Resource) Resource {
	out := resource
	if len(resource.Attributes) > 0 {
		out.Attributes = make(map[string]string, len(resource.Attributes))
		for key, value := range resource.Attributes {
			if allowedAttributes[key] && value != "" {
				out.Attributes[key] = value
			}
		}
		if len(out.Attributes) == 0 {
			out.Attributes = nil
		}
	}
	if len(resource.Tags) > 0 {
		out.Tags = make(map[string]string, len(resource.Tags))
		for key, value := range resource.Tags {
			out.Tags[key] = value
		}
	} else {
		out.Tags = nil
	}
	if len(resource.Relations) > 0 {
		seen := make(map[relationKey]int, len(resource.Relations))
		relations := make([]Relation, 0, len(resource.Relations))
		for _, relation := range resource.Relations {
			if relation.Target == "" {
				continue
			}
			if relation.Kind == "" {
				relation.Kind = RelationConfigured
			}
			if relation.Count < 0 {
				relation.Count = 0
			}
			if index, ok := seen[relation.key()]; ok {
				// The same link read twice (an A and an AAAA alias, two
				// statements granting the same) stays one link: the larger
				// count and the first source in sort order win, so the
				// result does not depend on read order.
				kept := &relations[index]
				kept.Count = max(kept.Count, relation.Count)
				if kept.Source == "" || (relation.Source != "" && relation.Source < kept.Source) {
					kept.Source = relation.Source
				}
				continue
			}
			seen[relation.key()] = len(relations)
			relations = append(relations, relation)
		}
		sort.Slice(relations, func(left, right int) bool {
			a, b := relations[left], relations[right]
			switch {
			case a.Type != b.Type:
				return a.Type < b.Type
			case a.Target != b.Target:
				return a.Target < b.Target
			case a.Kind != b.Kind:
				return a.Kind < b.Kind
			case a.Access != b.Access:
				return a.Access < b.Access
			}
			return a.Pattern < b.Pattern
		})
		out.Relations = relations
		if len(out.Relations) == 0 {
			out.Relations = nil
		}
	} else {
		out.Relations = nil
	}
	return out
}

// NameTagKey is the tag AWS consoles show as a resource's name. Its value is
// a tag value like any other: shown only while the key is allowlisted.
const NameTagKey = "Name"

// AppSourceTags marks an application read from a configured tag key.
const AppSourceTags = "tags"

// nameTagTypes are the resource types whose display name a collector takes
// from the Name tag (EC2 and VPC resources have no name of their own).
var nameTagTypes = map[string]bool{
	"instance": true, "vpc": true, "subnet": true, "route-table": true,
	"internet-gateway": true, "nat-gateway": true,
}

// NameFromTag reports that a resource type takes its display name from the
// Name tag.
func NameFromTag(resourceType string) bool { return nameTagTypes[resourceType] }

// ResourceID is the resource's own ID from an ARN: the last segment of the
// resource part ("arn:aws:ec2:us-east-1:111122223333:instance/i-0abc" →
// "i-0abc", "arn:aws:lambda:…:function:checkout" → "checkout"), so the
// account ID never travels with it. A value that is not an ARN is returned
// unchanged. It fails closed: anything that looks like an ARN (any case,
// surrounding spaces) but is not a well-formed one, or leaves no resource
// ID, answers RedactedValue, never the raw string.
func ResourceID(arn string) string {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(arn)), "arn:") {
		return arn
	}
	if !strings.HasPrefix(arn, "arn:") {
		return RedactedValue
	}
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 || parts[1] == "" || parts[2] == "" || parts[5] == "" {
		return RedactedValue
	}
	resource := parts[5]
	if index := strings.LastIndex(resource, "/"); index >= 0 {
		resource = resource[index+1:]
	} else if _, name, ok := strings.Cut(resource, ":"); ok {
		resource = name
	}
	if resource == "" || strings.ContainsAny(resource, " \t\r\n") {
		return RedactedValue
	}
	return resource
}

// ClusterTagKeyPrefix starts the tag Kubernetes puts on what a cluster
// owns or shares: kubernetes.io/cluster/<name>.
const ClusterTagKeyPrefix = "kubernetes.io/cluster/"

// Cluster tag markers.
const (
	ClusterOwned  = "owned"
	ClusterShared = "shared"
)

// ClusterTagAttribute is the AttrClusterTags value for a resource's
// unredacted tags: each cluster tag whose value is owned or shared (any
// case), sorted by cluster. Any other value is left out. It is empty when
// there is none.
func ClusterTagAttribute(tags map[string]string) string {
	var parts []string
	for key, value := range tags {
		name, ok := strings.CutPrefix(key, ClusterTagKeyPrefix)
		if !ok || name == "" || strings.ContainsAny(name, "=,") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case ClusterOwned:
			parts = append(parts, name+"="+ClusterOwned)
		case ClusterShared:
			parts = append(parts, name+"="+ClusterShared)
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// ParseClusterTags reads an AttrClusterTags value: cluster name to owned
// or shared.
func ParseClusterTags(value string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(value, ",") {
		name, marker, ok := strings.Cut(part, "=")
		if ok && name != "" && (marker == ClusterOwned || marker == ClusterShared) {
			out[name] = marker
		}
	}
	return out
}

// TagAllowed reports whether the allowlist holds key. Tag keys are matched
// without regard to case, so "app" allows "App" and "APP".
func TagAllowed(allowlist map[string]bool, key string) bool {
	if allowlist[key] {
		return true
	}
	for allowed, on := range allowlist {
		if on && strings.EqualFold(allowed, key) {
			return true
		}
	}
	return false
}

// RedactName applies the tag-value allowlist to a resource's display name,
// application and tags. Allowlist keys match tag keys without regard to
// case (TagAllowed). Unless the Name tag is allowlisted, a name taken from
// the Name tag is replaced by the resource ID. An application read from a
// tag is a tag value too: unless the tag key it came from is allowlisted,
// it is left empty. Every tag value
// whose key is not allowlisted is redacted. Collectors call it before a
// resource is stored and readers call it again on every read, so narrowing
// the allowlist hides values stored while it was wider.
func RedactName(resource *Resource, allowlist map[string]bool) {
	redactNameAndApp(resource, allowlist)
	if len(resource.Tags) > 0 {
		resource.Tags = RedactTags(resource.Tags, allowlist)
	}
}

// Redacted is resource as RedactName leaves it, made without changing the
// resource or anything it shares: the copy keeps the resource's own tag
// map, relations and attributes when no tag value needs hiding, and gets a
// new tag map otherwise. Readers that share one stored resource use it and
// never write to what it returns.
func Redacted(resource Resource, allowlist map[string]bool) Resource {
	redactNameAndApp(&resource, allowlist)
	for key, value := range resource.Tags {
		if value != RedactedValue && !TagAllowed(allowlist, key) {
			resource.Tags = RedactTags(resource.Tags, allowlist)
			break
		}
	}
	return resource
}

// redactNameAndApp hides a name taken from a Name tag and an application
// taken from a tag, unless their keys are allowlisted.
func redactNameAndApp(resource *Resource, allowlist map[string]bool) {
	if !TagAllowed(allowlist, NameTagKey) {
		value, tagged := resource.Tags[NameTagKey]
		if tagged && (NameFromTag(resource.Type) || (value != "" && resource.Name == value)) {
			resource.Name = ResourceID(resource.ARN)
		}
	}
	if resource.AppSource == AppSourceTags && (resource.AppTag == "" || !TagAllowed(allowlist, resource.AppTag)) {
		resource.App, resource.AppSource = "", ""
	}
}

// RedactTags keeps every key and replaces each value whose key is not in
// allowlist. Keys match without regard to case.
func RedactTags(tags map[string]string, allowlist map[string]bool) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	out := make(map[string]string, len(tags))
	for key, value := range tags {
		if TagAllowed(allowlist, key) {
			out[key] = value
		} else {
			out[key] = RedactedValue
		}
	}
	return out
}
