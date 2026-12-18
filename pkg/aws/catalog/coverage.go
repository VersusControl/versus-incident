package catalog

import "sort"

// Unit services the collectors read that are not probe rows of their own:
// VPC data comes from the EC2 API, and the tag and application sources
// have their own APIs.
const (
	unitVPC            = "vpc"
	unitTagging        = "tagging"
	unitAppRegistry    = "appregistry"
	unitTransitGateway = "transit-gateway"
	unitRAM            = "ram"
	unitOrganizations  = "organizations"
	unitKMS            = "kms"
	unitECR            = "ecr"
	unitS3Policy       = "s3-policy"
	// unitTrails reads the account's trails and their event selectors, to
	// learn how many copies of each call the account's trails keep.
	unitTrails = "trails"
	// The check units read what the reliability rules compare inventory
	// against: certificates, cluster insights, quota values and the
	// support dates of engine versions.
	unitCertificates = "acm"
	unitInsights     = "eks-insights"
	unitQuotas       = "service-quotas"
	unitSupportDates = "support-dates"
	// unitDatabaseEvents reads RDS events hourly, for the database rule.
	unitDatabaseEvents = "rds-events"
	// The exposure units read what the exposure rules follow from the
	// internet to a resource: network ACLs, the listeners of
	// internet-facing load balancers, function URLs, API route
	// authorization, and snapshots and images shared with everyone.
	unitNetworkACLs  = "network-acls"
	unitListeners    = "elb-listeners"
	unitFunctionURLs = "lambda-urls"
	unitAPIAuth      = "api-gateway-auth"
	unitPublicImages = "public-images"
	unitDBSnapshots  = "rds-snapshots"
	// The identity and leftover units read the account's IAM credential
	// report, the last use and administrator policy of the roles other
	// accounts may assume, and the EBS volumes attached to nothing.
	unitCredentialReport = "credential-report"
	unitRoleUse          = "role-use"
	unitVolumes          = "ebs-volumes"
	// The imported findings units read what AWS's detection services
	// found: GuardDuty, Inspector and IAM Access Analyzer in the default
	// policy, Security Hub as optional data.
	unitGuardDuty      = "guardduty"
	unitInspector      = "inspector"
	unitAccessAnalyzer = "access-analyzer"
	unitSecurityHub    = "security-hub"
)

// linkUnits are the unit services that read cross-account links through
// an API without a probe row, with the actions each needs. Transit gateways
// read through EC2, whose describe actions the EC2 row already grants.
var linkUnits = map[string][]string{
	unitRAM:           {"ram:ListResources", "ram:GetResourceShareAssociations"},
	unitOrganizations: {"organizations:DescribeOrganization"},
	unitKMS:           {"kms:ListKeys", "kms:GetKeyPolicy", "kms:DescribeKey"},
	unitECR:           {"ecr:Describe*", "ecr:GetRepositoryPolicy"},
	unitS3Policy:      {"s3:ListAllMyBuckets", "s3:GetBucketPolicy"},
	unitTrails:        {"cloudtrail:DescribeTrails", "cloudtrail:GetEventSelectors", "cloudtrail:GetTrailStatus"},
	unitCertificates:  {"acm:ListCertificates", "acm:DescribeCertificate"},
	unitQuotas:        {"servicequotas:GetServiceQuota"},
	// Insights and support dates read through the EKS and RDS describe
	// and list actions those rows already grant.
	unitInsights:       {"eks:List*", "eks:Describe*"},
	unitSupportDates:   {"rds:Describe*", "eks:Describe*"},
	unitDatabaseEvents: {"rds:Describe*"},
	// The exposure units read through the describe, list and GET actions
	// the EC2, ELB, Lambda, API Gateway and RDS rows already grant.
	unitNetworkACLs: {"ec2:Describe*"},
	// The network unit also reads the entries of the customer-managed
	// prefix lists its security groups name.
	unitVPC:          {"ec2:Describe*", "ec2:GetManagedPrefixListEntries"},
	unitListeners:    {"elasticloadbalancing:Describe*"},
	unitFunctionURLs: {"lambda:List*"},
	unitAPIAuth:      {"apigateway:GET"},
	unitPublicImages: {"ec2:Describe*"},
	unitDBSnapshots:  {"rds:Describe*"},
	// The credential report is read with GetCredentialReport. Generating
	// a new one is optional and named only when its denial leaves no
	// report to read (operationFixes).
	unitCredentialReport: {"iam:GetCredentialReport"},
	// Role use reads through the role list's actions, GetRole, the
	// attached and inline policy lists (iam:List*), and the customer
	// managed and inline policies themselves, to judge an administrator.
	// It also reads the inline policy a person put on a user or role, after
	// the event, for its verdict only.
	unitRoleUse: {"iam:List*", "iam:GetRole", "iam:GetPolicy", "iam:GetPolicyVersion", "iam:GetRolePolicy", "iam:GetUserPolicy"},
	unitVolumes: {"ec2:Describe*"},
	// Reading findings is free and never turns a service on.
	unitGuardDuty:      {"guardduty:ListDetectors", "guardduty:GetDetector", "guardduty:ListFindings", "guardduty:GetFindings"},
	unitInspector:      {"inspector2:BatchGetAccountStatus", "inspector2:ListFindings"},
	unitAccessAnalyzer: {"access-analyzer:ListAnalyzers", "access-analyzer:ListFindings"},
	// Optional: granted only by the optional data policy.
	unitSecurityHub: {"securityhub:ListFindingAggregators", "securityhub:GetFindings"},
}

// FixActionsFor returns the least-privilege IAM actions that clear a denial
// for a collector unit service: the catalog row's, or the API a source
// without its own row reads through. Nil when the service is unknown.
func FixActionsFor(unitService string) []string {
	if actions, ok := linkUnits[unitService]; ok {
		return append([]string(nil), actions...)
	}
	switch unitService {
	case unitVPC, unitTransitGateway:
		unitService = "ec2"
	case unitTagging:
		return []string{"tag:GetResources"}
	case unitAppRegistry:
		return []string{"servicecatalog:ListApplications", "servicecatalog:ListAssociatedResources"}
	}
	if service, ok := ByID(unitService); ok {
		return service.FixActions
	}
	return nil
}

// operationFixes are the IAM actions that allow one detail call, keyed by
// unit service and operation. A coverage row's fix is pasted into the
// reader policy, so it names the action the denied call needs, which is
// not always the operation's own name (GetPublicAccessBlock needs
// s3:GetBucketPublicAccessBlock). A list call whose denial stops the unit
// before its describe runs also names the describe, so a user who follows
// the fix is not refused again on the next read.
var operationFixes = map[string][]string{
	"appregistry/ListAssociatedResources":               {"servicecatalog:ListAssociatedResources"},
	"ecr/GetRepositoryPolicy":                           {"ecr:GetRepositoryPolicy"},
	"kms/GetKeyPolicy":                                  {"kms:GetKeyPolicy"},
	"ram/GetResourceShareAssociations":                  {"ram:GetResourceShareAssociations"},
	"route53/ListHostedZones":                           {"route53:ListHostedZones"},
	"route53/ListResourceRecordSets":                    {"route53:ListResourceRecordSets"},
	"s3-policy/GetBucketPolicy":                         {"s3:GetBucketPolicy"},
	"transit-gateway/DescribeTransitGatewayAttachments": {"ec2:DescribeTransitGatewayAttachments"},
	"trails/GetEventSelectors":                          {"cloudtrail:GetEventSelectors"},
	"trails/GetTrailStatus":                             {"cloudtrail:GetTrailStatus"},
	"kms/DescribeKey":                                   {"kms:DescribeKey"},
	"acm/DescribeCertificate":                           {"acm:DescribeCertificate"},
	"eks-insights/ListInsights":                         {"eks:ListInsights", "eks:DescribeInsight"},
	"eks-insights/DescribeInsight":                      {"eks:DescribeInsight"},
	"service-quotas/GetServiceQuota":                    {"servicequotas:GetServiceQuota"},
	"support-dates/DescribeDBMajorEngineVersions":       {"rds:DescribeDBMajorEngineVersions"},
	"support-dates/DescribeClusterVersions":             {"eks:DescribeClusterVersions"},
	"aws-health/DescribeAffectedEntities":               {"health:DescribeAffectedEntities"},
	"cloudformation/ListStackResources":                 {"cloudformation:ListStackResources"},
	"ec2/DescribeInstanceStatus":                        {"ec2:DescribeInstanceStatus"},
	"ecs/DescribeServices":                              {"ecs:DescribeServices"},
	"eks/DescribeCluster":                               {"eks:DescribeCluster"},
	"eks/DescribeNodegroup":                             {"eks:DescribeNodegroup"},
	"eks/ListNodegroups":                                {"eks:ListNodegroups"},
	"elbv2/DescribeTargetHealth":                        {"elasticloadbalancing:DescribeTargetHealth"},
	"eventbridge/ListTargetsByRule":                     {"events:ListTargetsByRule"},
	"lambda/ListEventSourceMappings":                    {"lambda:ListEventSourceMappings"},
	"rds/DescribeDBClusters":                            {"rds:DescribeDBClusters"},
	"rds-events/DescribeEvents":                         {"rds:DescribeEvents"},
	"s3/GetBucketEncryption":                            {"s3:GetEncryptionConfiguration"},
	"s3/GetBucketPolicyStatus":                          {"s3:GetBucketPolicyStatus"},
	"s3/GetPublicAccessBlock":                           {"s3:GetBucketPublicAccessBlock"},
	// The account's block, the ACL and the website are read together to
	// judge a bucket public: a policy without one is refused the next.
	"s3/GetAccountPublicAccessBlock":                    {"s3:GetAccountPublicAccessBlock", "s3:GetBucketAcl", "s3:GetBucketWebsite"},
	"s3/GetBucketAcl":                                   {"s3:GetBucketAcl", "s3:GetBucketWebsite"},
	"s3/GetBucketWebsite":                               {"s3:GetBucketWebsite"},
	"network-acls/DescribeNetworkAcls":                  {"ec2:DescribeNetworkAcls"},
	"elb-listeners/DescribeListeners":                   {"elasticloadbalancing:DescribeListeners"},
	"lambda-urls/ListFunctionUrlConfigs":                {"lambda:ListFunctionUrlConfigs"},
	"api-gateway-auth/GetResources":                     {"apigateway:GET"},
	"api-gateway-auth/GetApis":                          {"apigateway:GET"},
	"api-gateway-auth/GetRoutes":                        {"apigateway:GET"},
	"rds-snapshots/DescribeDBSnapshotAttributes":        {"rds:DescribeDBSnapshotAttributes"},
	"rds-snapshots/DescribeDBClusterSnapshotAttributes": {"rds:DescribeDBClusterSnapshotAttributes"},
	"credential-report/GetCredentialReport":             {"iam:GetCredentialReport"},
	// Optional: allowed only where the reader policy's optional data is
	// on. Asked for when no report exists to read.
	"credential-report/GenerateCredentialReport": {"iam:GenerateCredentialReport"},
	"role-use/GetRole":                           {"iam:GetRole"},
	"role-use/ListAttachedRolePolicies":          {"iam:ListAttachedRolePolicies"},
	"role-use/GetPolicy":                         {"iam:GetPolicy", "iam:GetPolicyVersion"},
	"role-use/GetPolicyVersion":                  {"iam:GetPolicyVersion"},
	"role-use/ListRolePolicies":                  {"iam:ListRolePolicies", "iam:GetRolePolicy"},
	"role-use/GetRolePolicy":                     {"iam:GetRolePolicy"},
	"role-use/GetUserPolicy":                     {"iam:GetUserPolicy"},
	"kms/DescribeVolumes":                        {"ec2:DescribeVolumes"},
	"inspector/BatchGetAccountStatus":            {"inspector2:BatchGetAccountStatus"},
	// The prefix lists security groups let traffic in from.
	"vpc/DescribeManagedPrefixLists":  {"ec2:DescribeManagedPrefixLists", "ec2:GetManagedPrefixListEntries"},
	"vpc/GetManagedPrefixListEntries": {"ec2:GetManagedPrefixListEntries"},
	"ebs-volumes/DescribeVolumes":     {"ec2:DescribeVolumes"},
	"sns/ListSubscriptions":           {"sns:ListSubscriptions"},
	"sqs/GetQueueAttributes":          {"sqs:GetQueueAttributes"},
	"guardduty/GetDetector":           {"guardduty:GetDetector"},
	"guardduty/ListFindings":          {"guardduty:ListFindings", "guardduty:GetFindings"},
	"guardduty/GetFindings":           {"guardduty:GetFindings"},
	"inspector/ListFindings":          {"inspector2:ListFindings"},
	"access-analyzer/ListFindings":    {"access-analyzer:ListFindings"},
	// Optional: granted only by the optional data policy.
	"security-hub/GetFindings": {"securityhub:GetFindings"},
}

// FixFor returns the IAM actions that clear a denial of one read: the
// operation's own actions when it is a known detail call, otherwise the
// unit service's.
func FixFor(unitService, operation string) []string {
	if operation != "" {
		if actions, ok := operationFixes[unitService+"/"+operation]; ok {
			return append([]string(nil), actions...)
		}
	}
	return append([]string(nil), FixActionsFor(unitService)...)
}

// OperationFix returns the actions for one detail call and whether the
// call has its own entry.
func OperationFix(unitService, operation string) ([]string, bool) {
	actions, ok := operationFixes[unitService+"/"+operation]
	return append([]string(nil), actions...), ok
}

// OperationFixActions returns every action a detail-call fix names, sorted
// and without repeats, for checking the reader policy artefacts.
func OperationFixActions() []string {
	seen := map[string]bool{}
	var out []string
	for _, actions := range operationFixes {
		for _, action := range actions {
			if !seen[action] {
				seen[action] = true
				out = append(out, action)
			}
		}
	}
	sort.Strings(out)
	return out
}

// UnitFixActions returns every service-level fix action: the catalog rows
// and the unit services that read through another API. Sorted, no repeats.
func UnitFixActions() []string {
	seen := map[string]bool{}
	var out []string
	add := func(actions []string) {
		for _, action := range actions {
			if !seen[action] {
				seen[action] = true
				out = append(out, action)
			}
		}
	}
	for _, service := range services {
		add(service.FixActions)
	}
	for _, unit := range []string{unitVPC, unitTagging, unitAppRegistry, unitTransitGateway, unitRAM, unitOrganizations, unitKMS, unitECR, unitS3Policy, unitTrails,
		unitCertificates, unitInsights, unitQuotas, unitSupportDates, unitDatabaseEvents, unitNetworkACLs, unitListeners, unitFunctionURLs,
		unitAPIAuth, unitPublicImages, unitDBSnapshots, unitCredentialReport, unitRoleUse, unitVolumes,
		// Security Hub is optional data: its actions are in the optional
		// policy, not here.
		unitGuardDuty, unitInspector, unitAccessAnalyzer} {
		add(FixActionsFor(unit))
	}
	sort.Strings(out)
	return out
}

// Impact is what a source that is not read leaves out: Hides is the data a
// Not read or Capped row is missing, CantRun the check an Off in AWS row
// cannot run. Both are short phrases the page prefixes with "Hides:" or
// "Can't run:".
type Impact struct {
	Hides   string `json:"hides,omitempty"`
	CantRun string `json:"cant_run,omitempty"`
}

// impacts maps a unit service onto its impact. The per-operation entries
// (service + "/" + operation) describe one detail call when it says more
// than the service line.
var impacts = map[string]Impact{
	"api-gateway":      {Hides: "which APIs exist and what they call"},
	"auto-scaling":     {Hides: "scaling groups and their instances"},
	"aws-health":       {Hides: "AWS events and scheduled maintenance"},
	"cloudformation":   {Hides: "stack status and which resources each stack owns"},
	"cloudfront":       {Hides: "distributions and their origins"},
	"cloudtrail":       {Hides: "who changed what, and the likely cause of a problem"},
	"cloudwatch":       {Hides: "alarms and what is alarming now"},
	"config":           {Hides: "whether AWS Config is recording", CantRun: "the detection-off check for Config"},
	"dynamodb":         {Hides: "tables and their settings"},
	"ec2":              {Hides: "instances and their status checks"},
	"ecs":              {Hides: "clusters, services and rollouts"},
	"eks":              {Hides: "clusters and node groups", CantRun: "who called the cluster API"},
	"elasticache":      {Hides: "cache clusters"},
	"elbv2":            {Hides: "load balancers, target groups and target health"},
	"eventbridge":      {Hides: "rules and what they trigger"},
	"iam":              {Hides: "roles and who can assume them"},
	"kinesis":          {Hides: "streams"},
	"lambda":           {Hides: "functions and what triggers them"},
	"rds":              {Hides: "databases and their status"},
	"route53":          {Hides: "health checks and which names point at load balancers"},
	"s3":               {Hides: "buckets and whether they are public"},
	"sns":              {Hides: "topics and their subscribers"},
	"sqs":              {Hides: "queues and their dead-letter queues"},
	"step-functions":   {Hides: "state machines"},
	unitVPC:            {Hides: "networks, subnets, routes and security groups", CantRun: "traffic evidence for exposure"},
	unitTagging:        {Hides: "tags and the applications they name"},
	unitAppRegistry:    {Hides: "applications registered in AWS"},
	"account":          {Hides: "everything in these accounts"},
	unitTransitGateway: {Hides: "which networks are joined through transit gateways"},
	unitRAM:            {Hides: "what is shared with or by other accounts"},
	unitOrganizations:  {Hides: "which organization these accounts belong to"},
	unitKMS:            {Hides: "keys and which accounts may use them"},
	unitECR:            {Hides: "image repositories and which accounts may pull from them"},
	unitS3Policy:       {Hides: "which accounts bucket policies let in"},
	unitTrails:         {Hides: "how many of your trails record our calls, so what extra trail copies cost"},
	unitCertificates:   {Hides: "certificates and when they expire", CantRun: "the expiring certificate check"},
	unitInsights:       {Hides: "EKS cluster insights in error", CantRun: "the cluster insight check"},
	unitQuotas:         {Hides: "how close VPC quotas are to their limits", CantRun: "the quota check"},
	unitSupportDates:   {Hides: "when database and Kubernetes versions leave support", CantRun: "the end-of-support check for engines"},
	unitDatabaseEvents: {Hides: "database failovers, restarts and low-storage events", CantRun: "the database event check"},
	unitNetworkACLs:    {Hides: "network ACLs", CantRun: "the internet path check"},
	unitListeners:      {Hides: "which ports internet-facing load balancers listen on", CantRun: "the internet path check for load balancers"},
	unitFunctionURLs:   {Hides: "function URLs and how they authenticate", CantRun: "the function URL check"},
	unitAPIAuth:        {Hides: "which API routes take calls with no authentication", CantRun: "the API authentication check"},
	unitPublicImages:   {Hides: "snapshots and images shared with everyone", CantRun: "the public snapshot and image check"},
	unitDBSnapshots:    {Hides: "database snapshots shared with everyone", CantRun: "the public snapshot and image check"},
	unitCredentialReport: {Hides: "access key ages and use, console passwords, MFA and root use",
		CantRun: "the access key, root and MFA checks"},
	unitRoleUse: {Hides: "when roles other accounts may assume were last used, and whether they are administrators",
		CantRun: "the unknown-account trust check"},
	unitVolumes:   {Hides: "EBS volumes attached to nothing", CantRun: "the detached volume check"},
	unitGuardDuty: {Hides: "GuardDuty's threat findings", CantRun: "the GuardDuty finding check"},
	unitInspector: {Hides: "vulnerabilities with a known exploit that Inspector found",
		CantRun: "the known-exploited vulnerability check"},
	unitAccessAnalyzer: {Hides: "resources IAM Access Analyzer finds shared outside the account",
		CantRun: "the external access check"},
	unitSecurityHub:                {Hides: "Security Hub's failed controls", CantRun: "the Security Hub control count"},
	"guardduty/GetDetector":        {Hides: "whether GuardDuty is on, and so its threat findings"},
	"guardduty/GetFindings":        {Hides: "the details of those GuardDuty findings"},
	"guardduty/ListFindings":       {Hides: "some GuardDuty findings"},
	"inspector/ListFindings":       {Hides: "some Inspector findings"},
	"access-analyzer/ListFindings": {Hides: "some external access findings"},
	"security-hub/GetFindings":     {Hides: "some failed Security Hub controls"},

	"elbv2/DescribeTargetHealth":                        {Hides: "which targets are unhealthy"},
	"s3/GetPublicAccessBlock":                           {Hides: "whether those buckets are public"},
	"s3/GetBucketPolicyStatus":                          {Hides: "whether those bucket policies make them public"},
	"s3/GetBucketEncryption":                            {Hides: "whether those buckets are encrypted"},
	"s3/GetAccountPublicAccessBlock":                    {Hides: "whether the account blocks public buckets"},
	"s3/GetBucketAcl":                                   {Hides: "whether those bucket ACLs make them public"},
	"s3/GetBucketWebsite":                               {Hides: "whether those public buckets host a website"},
	"cloudformation/ListStackResources":                 {Hides: "which resources those stacks own"},
	"aws-health/DescribeAffectedEntities":               {Hides: "which resources those AWS events affect"},
	"appregistry/ListAssociatedResources":               {Hides: "which resources belong to those applications"},
	"ecs/DescribeServices":                              {Hides: "services and rollouts in those clusters"},
	"eks/DescribeNodegroup":                             {Hides: "node groups and their sizes"},
	"eventbridge/ListTargetsByRule":                     {Hides: "what those rules trigger"},
	"sqs/GetQueueAttributes":                            {Hides: "encryption and dead-letter queues of those queues"},
	"sns/ListSubscriptions":                             {Hides: "who receives those topics"},
	"lambda/ListEventSourceMappings":                    {Hides: "which queues and streams trigger functions"},
	"ec2/DescribeInstanceStatus":                        {Hides: "instance status checks"},
	"rds-events/DescribeEvents":                         {Hides: "recent database events"},
	"rds/DescribeDBClusters":                            {Hides: "database clusters"},
	"eks/DescribeCluster":                               {Hides: "cluster settings and network exposure"},
	"eks/ListNodegroups":                                {Hides: "node groups"},
	"route53/ListHostedZones":                           {Hides: "which names point at load balancers and distributions"},
	"route53/ListResourceRecordSets":                    {Hides: "which names point at load balancers and distributions"},
	"transit-gateway/DescribeTransitGatewayAttachments": {Hides: "which networks are attached to transit gateways"},
	"ram/GetResourceShareAssociations":                  {Hides: "who those shares are shared with"},
	"kms/GetKeyPolicy":                                  {Hides: "which accounts those key policies let in"},
	"ecr/GetRepositoryPolicy":                           {Hides: "which accounts may pull from those repositories"},
	"s3-policy/GetBucketPolicy":                         {Hides: "which accounts those bucket policies let in"},
	"trails/GetEventSelectors":                          {Hides: "whether those trails record read events"},
	"trails/GetTrailStatus":                             {Hides: "whether those trails are logging"},
	"kms/DescribeKey":                                   {Hides: "whether those keys are scheduled for deletion"},
	"acm/DescribeCertificate":                           {Hides: "what those certificates are attached to and how their renewal is going"},
	"eks-insights/DescribeInsight":                      {Hides: "which Kubernetes resources those insights name"},
	"support-dates/DescribeDBMajorEngineVersions":       {Hides: "when database versions leave support"},
	"support-dates/DescribeClusterVersions":             {Hides: "when Kubernetes versions leave support"},
	"credential-report/GenerateCredentialReport": {Hides: "access key ages and use, console passwords, MFA and root use: no report has been generated; " +
		credentialReportFix},
	"role-use/GetRole":                  {Hides: "when those roles were last used"},
	"role-use/ListAttachedRolePolicies": {Hides: "whether those roles are administrators"},
	"role-use/GetPolicy":                {Hides: "whether those roles are administrators through their customer managed policies"},
	"role-use/GetPolicyVersion":         {Hides: "whether those roles are administrators through their customer managed policies"},
	"role-use/ListRolePolicies":         {Hides: "whether those roles are administrators through their inline policies"},
	"role-use/GetRolePolicy":            {Hides: "whether those roles are administrators through their inline policies"},
	"role-use/GetUserPolicy":            {Hides: "whether an inline policy a person put on a user makes it an administrator"},
	"kms/DescribeVolumes":               {Hides: "which volumes use a key pending deletion"},
	"inspector/BatchGetAccountStatus":   {Hides: "whether Inspector scans in this account"},
	"vpc/DescribeManagedPrefixLists":    {Hides: "who manages the prefix lists security groups let traffic in from"},
	"vpc/GetManagedPrefixListEntries":   {Hides: "whether those prefix lists let in the whole internet"},
}

// credentialReportFix is how a user gets a credential report to read when
// Versus may not ask IAM for one.
const credentialReportFix = "turn on optional data credential report (it needs iam:GenerateCredentialReport from the optional policy), " +
	"or run aws iam generate-credential-report"

// securityHubFix is how a user has Security Hub's controls read.
const securityHubFix = "turn on optional data security hub (it needs securityhub:GetFindings and securityhub:ListFindingAggregators " +
	"from the optional policy)"

// OptionalRead is a read Versus makes only when an optional data setting
// is on and the reader's optional policy grants it. Its denial (or the
// setting off) never means a permission was removed.
type OptionalRead struct {
	// Cause says in plain words why nothing could be read.
	Cause string
	// Fix is what the user does to have it read.
	Fix string
}

// optionalReads are the optional reads, by unit service and operation.
var optionalReads = map[string]OptionalRead{
	"security-hub/GetFindings": {Cause: "Security Hub's failed controls are optional data",
		Fix: securityHubFix},
	"security-hub/ListFindingAggregators": {Cause: "Security Hub's failed controls are optional data",
		Fix: securityHubFix},
	"credential-report/GenerateCredentialReport": {Cause: "the IAM credential report is missing or expired, and Versus may not generate one",
		Fix: credentialReportFix},
}

// OptionalReadFor returns the optional read of one detail call, and
// whether the call is one.
func OptionalReadFor(unitService, operation string) (OptionalRead, bool) {
	read, ok := optionalReads[unitService+"/"+operation]
	return read, ok
}

// ImpactFor returns what a source that is not read leaves out, preferring
// the operation's own line. An unknown source has an empty impact.
func ImpactFor(unitService, operation string) Impact {
	general := impacts[unitService]
	if operation == "" {
		return general
	}
	specific, ok := impacts[unitService+"/"+operation]
	if !ok {
		return general
	}
	if specific.CantRun == "" {
		specific.CantRun = general.CantRun
	}
	return specific
}

// enrichmentReads are the per-resource detail calls that only add facts
// to resources a list already returned: when one is denied, fails or is
// capped, every resource is still stored, with less known about it. A
// gap on any other call may leave resources out (a list, a page cap, a
// call whose answers are resources), so resource counts are lower bounds
// until the call is added here, after checking that the collector stores
// each resource whether or not the call answers.
var enrichmentReads = map[string]bool{
	"DescribeCertificate":  true, // certificate renewal and use; every certificate is stored
	"DescribeKey":          true, // key state and rotation; every key is stored
	"DescribeListeners":    true, // listener settings of public load balancers; settings are not listed resources
	"DescribeTargetHealth": true, // target health; every target group is stored
	"GetBucketAcl":         true, // bucket grants; every bucket is stored
	"GetBucketEncryption":  true, // default encryption; every bucket is stored
	"GetKeyPolicy":         true, // key policy grants; every key is stored
	"GetPublicAccessBlock": true, // bucket public access block; every bucket is stored
	"GetQueueAttributes":   true, // queue settings; every queue is stored
	"GetRepositoryPolicy":  true, // repository policy; every repository is stored
	"ListTargetsByRule":    true, // rule targets, as links; every rule is stored
}

// enrichmentUnits are the unit services that list no resources of their
// own: what they read is stored as setting records or health events
// beside resources other units list, and no resource count includes
// either. When one is not read, in whole or in part, every resource is
// still listed. A unit belongs here only after checking that its collector
// stores nothing a resource count includes.
var enrichmentUnits = map[string]bool{
	// AWS events, kept as health items and health-event records; most
	// accounts are not on a support plan that offers the API.
	"aws-health": true,
	// One setting record per user and the root user; the iam unit lists
	// the users themselves.
	unitCredentialReport: true,
	// One setting record per function URL; the lambda unit lists the
	// functions.
	unitFunctionURLs: true,
}

// EnrichmentOnly reports whether a gap on operation of a unit service
// leaves every resource stored: the unit lists no resources of its own, or
// the call only adds facts to resources already listed. An empty operation
// is the whole unit (never read, failed, or denied whole). An unknown unit
// or operation is not one.
func EnrichmentOnly(unitService, operation string) bool {
	return enrichmentUnits[unitService] || operation != "" && enrichmentReads[operation]
}
