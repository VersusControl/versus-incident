package rules

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The reliability family: what is broken or about to break, read from
// AWS's own status (target health, ECS deployments, RDS events, EKS
// insights, certificate expiry, support dates, quotas, stack status). No
// rule reads a billed metric.
func reliabilityRules() []issues.Rule {
	return []issues.Rule{
		targetGroupUnhealthy{}, ecsServiceBelowDesired{}, databaseEvent{}, clusterInsight{},
		runtimeEndOfSupport{}, engineEndOfSupport{}, certificateExpiring{}, quotaNearLimit{}, stackFailed{},
	}
}

// soonWindow is how far ahead an end of support reads as soon.
const soonWindow = 90 * 24 * time.Hour

// Unit services the reliability rules read.
const (
	inputELB            = "elbv2"
	inputECS            = "ecs"
	inputRDS            = "rds"
	inputEKS            = "eks"
	inputLambda         = "lambda"
	inputInsights       = "eks-insights"
	inputCertificates   = "acm"
	inputQuotas         = "service-quotas"
	inputSupportDates   = "support-dates"
	inputVPC            = "vpc"
	inputStacks         = "cloudformation"
	inputDatabaseEvents = "rds-events"
)

// ---- target group with no healthy targets ----

type targetGroupUnhealthy struct{}

func (targetGroupUnhealthy) ID() string             { return "target-group-unhealthy" }
func (targetGroupUnhealthy) Kind() issues.Kind      { return issues.KindReliability }
func (targetGroupUnhealthy) Inputs() []issues.Input { return []issues.Input{{Service: inputELB}} }
func (targetGroupUnhealthy) ConfirmInputs() []issues.Input {
	return []issues.Input{{Service: inputELB}}
}

// Evaluate finds target groups with unhealthy targets. Every serving
// target unhealthy, behind a load balancer, is an outage: critical when the
// load balancer faces the internet. Some unhealthy is medium. Targets
// starting (initial) or leaving (draining) are neither healthy nor
// unhealthy, so a deploy that is still registering targets is not an
// outage; an empty group is not one either.
func (targetGroupUnhealthy) Evaluate(view issues.View) []issues.Finding {
	resources := view.Resources()
	balancers := map[string][]model.Resource{}
	for _, resource := range resources {
		if resource.Type != "load-balancer" {
			continue
		}
		for _, relation := range resource.Relations {
			if relation.Type == model.RelationRoutesTo {
				balancers[relation.Target] = append(balancers[relation.Target], resource)
			}
		}
	}
	var out []issues.Finding
	for _, group := range resources {
		if group.Type != "target-group" {
			continue
		}
		counts := stateCounts(group.Attributes[model.AttrTargetStates])
		unhealthy := counts["unhealthy"]
		if unhealthy == 0 {
			continue
		}
		total := 0
		for _, count := range counts {
			total += count
		}
		front := balancers[group.ARN]
		public := false
		var names []string
		for _, balancer := range front {
			names = append(names, balancer.Name)
			public = public || balancer.Attributes[model.AttrScheme] == "internet-facing"
		}
		sort.Strings(names)
		none := counts["healthy"] == 0 && counts["initial"] == 0
		severity, state := issues.SeverityMedium, "some unhealthy"
		title := "Target group " + group.Name + " has unhealthy targets"
		if none && len(front) > 0 {
			severity, state = issues.SeverityHigh, "none healthy"
			if public {
				severity = issues.SeverityCritical
			}
			title = "Target group " + group.Name + " has no healthy targets"
		}
		evidence := []issues.Evidence{{Text: strconv.Itoa(unhealthy) + " of " + strconv.Itoa(total) + " targets unhealthy", Status: issues.EvidenceProven,
			Source: model.SourceTargetHealth, AsOf: view.AsOf()}}
		if len(front) > 0 {
			where := "internal"
			if public {
				where = "internet-facing"
			}
			evidence = append(evidence, issues.Evidence{Text: "Behind load balancer " + strings.Join(names, ", ") + " (" + where + ")",
				Status: issues.EvidenceProven, Source: inputELB})
		} else {
			evidence = append(evidence, issues.Evidence{Text: "No load balancer routes to it", Status: issues.EvidenceProven, Source: inputELB})
		}
		strip := targetStrip(group.Attributes[model.AttrTargets])
		evidence = append(evidence, strip...)
		if more := total - len(strip); len(strip) > 0 && more > 0 {
			// The collector lists up to model.MaxTargetsListed targets.
			evidence = append(evidence, issues.Evidence{Text: andMore(more, "target"), Status: issues.EvidenceProven, Source: model.SourceTargetHealth})
		}
		out = append(out, issues.Finding{
			Owner: group.ARN, Region: group.Region, Severity: severity, Title: title, Evidence: evidence,
			Steps: []issues.Step{issues.CommandStep("See why the targets fail their health checks",
				"EC2 › Target groups › "+group.Name+" › Targets",
				"aws elbv2 describe-target-health --target-group-arn {} --region {}", group.ARN, group.Region)},
			Material: issues.Material{"targets": state, "behind_load_balancer": strconv.FormatBool(len(front) > 0), "internet_facing": strconv.FormatBool(public)},
		})
	}
	return out
}

// TargetStripSource prefixes the source of each target's evidence link:
// "target_health:<state>", for the issue page's target strip.
const TargetStripSource = model.SourceTargetHealth + ":"

// targetStrip is one evidence link per listed target: its ID and port as
// the text, its state in the source, AWS's reason code as the reason.
func targetStrip(listed string) []issues.Evidence {
	if listed == "" {
		return nil
	}
	var out []issues.Evidence
	for _, entry := range strings.Split(listed, "; ") {
		fields := strings.Fields(entry)
		if len(fields) < 2 {
			continue
		}
		link := issues.Evidence{Text: fields[0], Status: issues.EvidenceProven, Source: TargetStripSource + fields[1]}
		if len(fields) > 2 {
			link.Reason = fields[2]
		}
		out = append(out, link)
	}
	return out
}

// stateCounts reads "state=count,..." into a map.
func stateCounts(value string) map[string]int {
	out := map[string]int{}
	for _, part := range strings.Split(value, ",") {
		state, count, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(count); err == nil {
			out[state] = n
		}
	}
	return out
}

// ---- ECS service below desired count ----

type ecsServiceBelowDesired struct{}

func (ecsServiceBelowDesired) ID() string             { return "ecs-service-below-desired" }
func (ecsServiceBelowDesired) Kind() issues.Kind      { return issues.KindReliability }
func (ecsServiceBelowDesired) Inputs() []issues.Input { return []issues.Input{{Service: inputECS}} }
func (ecsServiceBelowDesired) ConfirmInputs() []issues.Input {
	return []issues.Input{{Service: inputECS}}
}

// RolloutStuckAfter is how long an ECS rollout may stay in progress before
// it reads as stuck. A rollout with the circuit breaker fails on its own
// well inside it; one without can wait for tasks forever.
const RolloutStuckAfter = time.Hour

// Evaluate finds ECS services running fewer tasks than they want: none at
// all is critical, some missing medium, a failed or stuck rollout high. A
// service scaled to zero, and a rollout still inside RolloutStuckAfter,
// are not problems.
func (ecsServiceBelowDesired) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, service := range view.Resources() {
		if service.Service != inputECS || service.Type != "service" {
			continue
		}
		desired, _ := strconv.Atoi(service.Attributes[model.AttrDesired])
		running, _ := strconv.Atoi(service.Attributes[model.AttrRunning])
		if desired <= 0 {
			continue
		}
		taskDefinition := service.Attributes[model.AttrTaskDef]
		// A rollout is timed from when its deployment was created: the
		// deployment's updatedAt moves every time a task starts or stops, so
		// a crash-looping rollout would never look old.
		since, _ := time.Parse(time.RFC3339, service.Attributes[model.AttrRolloutStarted])
		var severity issues.Severity
		var state, title string
		switch rollout := service.Attributes[model.AttrRollout]; {
		case rollout == "failed":
			severity, state, title = issues.SeverityHigh, "rollout failed", "Rollout of "+taskDefinition+" failed on service "+service.Name
		case rollout == "in_progress":
			if since.IsZero() || view.AsOf().Sub(since) < RolloutStuckAfter {
				continue
			}
			severity, state, title = issues.SeverityHigh, "rollout stuck", "Rollout of "+taskDefinition+" on service "+service.Name+" has not finished in "+RolloutStuckAfter.String()
		case running == 0:
			severity, state, title = issues.SeverityCritical, "none running", "Service "+service.Name+" runs no tasks"
		case running < desired:
			severity, state, title = issues.SeverityMedium, "below desired", "Service "+service.Name+" runs fewer tasks than desired"
		default:
			continue
		}
		if running == 0 {
			// A failed or stuck rollout that left nothing running is an
			// outage.
			severity = issues.SeverityCritical
		}
		material := issues.Material{"state": state}
		if strings.HasPrefix(state, "rollout") {
			material["task_definition"] = taskDefinition
		}
		cluster := ""
		for _, relation := range service.Relations {
			if relation.Type == model.RelationMemberOf {
				cluster = relation.Target
			}
		}
		finding := issues.Finding{
			Owner: service.ARN, Region: service.Region, Severity: severity, Title: title, Material: material,
			Evidence: []issues.Evidence{{Text: strconv.Itoa(running) + " of " + strconv.Itoa(desired) + " tasks running", Status: issues.EvidenceProven,
				Source: inputECS, AsOf: view.AsOf()}},
		}
		if strings.HasPrefix(state, "rollout") {
			finding.Since = since
		}
		if cluster != "" {
			finding.Steps = []issues.Step{issues.CommandStep("Read the service's events for why tasks stop or do not start",
				"ECS › Clusters › "+lastPart(cluster, "/")+" › Services › "+service.Name+" › Events",
				"aws ecs describe-services --cluster {} --services {} --region {} --query 'services[0].events[:10]'", cluster, service.ARN, service.Region)}
		}
		out = append(out, finding)
	}
	return out
}

// ---- database failover, restart or low storage ----

type databaseEvent struct{}

func (databaseEvent) ID() string        { return "rds-database-event" }
func (databaseEvent) Kind() issues.Kind { return issues.KindReliability }
func (databaseEvent) Inputs() []issues.Input {
	return []issues.Input{{Service: inputRDS}, {Service: inputDatabaseEvents}}
}

// databaseEventWords describe each event kind in a title.
var databaseEventWords = map[string]string{
	collect.DBEventFailover:   "failed over",
	collect.DBEventRestart:    "restarted",
	collect.DBEventLowStorage: "is low on storage",
}

// databaseFailed reports whether a database's status is a failure: one it
// does not leave on its own. Routine work (backing-up, modifying,
// maintenance, rebooting, stopped, starting, upgrading) is not.
func databaseFailed(state string) bool {
	switch state {
	case "failed", "storage-full", "restore-error", "inaccessible-encryption-credentials", "inaccessible-encryption-credentials-recoverable":
		return true
	}
	return strings.HasPrefix(state, "incompatible-")
}

// Evaluate raises one issue per database that, by its latest reads,
// failed over, restarted (or recovered) with no planned cause, or ran low
// on storage in the last day, or is in a failure status. Each is high; an
// event whose cause CloudTrail could not show is medium, "cause not
// proven", never an unplanned high. The issue resolves once the reads show
// none of these; a routine status never holds it open or reopens it.
func (databaseEvent) Evaluate(view issues.View) []issues.Finding {
	facts := map[string][]model.DatabaseEventFact{}
	for _, item := range view.Health() {
		fact, ok := model.DatabaseEventFactOf(item)
		if !ok || databaseEventWords[fact.Kind] == "" || view.AsOf().Sub(fact.At) > model.DatabaseEventWindow {
			continue
		}
		facts[item.Resource] = append(facts[item.Resource], fact)
	}
	var out []issues.Finding
	for _, database := range view.Resources() {
		if database.Service != inputRDS || (database.Type != "db-instance" && database.Type != "db-cluster") {
			continue
		}
		failed := databaseFailed(database.State)
		events := facts[database.ARN]
		if !failed && len(events) == 0 {
			continue
		}
		severity := issues.SeverityMedium
		var words, classes []string
		var evidence []issues.Evidence
		var since time.Time
		unproven := false
		for _, fact := range events {
			classes = append(classes, fact.Kind+":"+fact.Class)
			text := "RDS event: " + strings.ReplaceAll(fact.Kind, "_", " ") + " at " + fact.At.UTC().Format(time.RFC3339)
			status := issues.EvidenceProven
			reason := ""
			if fact.Class == model.DatabaseEventUnproven {
				unproven = true
				status, reason = issues.EvidenceNotRead, "cause not proven (CloudTrail not read)"
				words = append(words, databaseEventWords[fact.Kind]+"; cause not proven (CloudTrail not read)")
			} else {
				severity = issues.SeverityHigh
				word := databaseEventWords[fact.Kind]
				if fact.Kind != collect.DBEventLowStorage {
					word += " with no planned cause"
				}
				words = append(words, word)
			}
			evidence = append(evidence, issues.Evidence{Text: text, Status: status, Reason: reason, Source: model.SourceDatabaseEvent, AsOf: view.AsOf()})
			if since.IsZero() || fact.At.Before(since) {
				since = fact.At
			}
		}
		material := issues.Material{"events": strings.Join(classes, ",")}
		if failed {
			severity = issues.SeverityHigh
			words = append(words, "is in status "+database.State)
			material["status"] = database.State
			evidence = append(evidence, issues.Evidence{Text: "Database status: " + database.State, Status: issues.EvidenceProven, Source: inputRDS, AsOf: view.AsOf()})
		}
		if unproven && severity == issues.SeverityMedium {
			evidence = append(evidence, issues.Evidence{Text: "CloudTrail for the hour before could not be read, so whether a user did this is not known",
				Status: issues.EvidenceNotRead, Source: "cloudtrail"})
		}
		sourceType := "db-instance"
		if database.Type == "db-cluster" {
			sourceType = "db-cluster"
		}
		id := database.Attributes[model.AttrID]
		if id == "" {
			id = database.Name
		}
		out = append(out, issues.Finding{
			Owner: database.ARN, Region: database.Region, Severity: severity, Since: since,
			Title:    "Database " + database.Name + " " + joinWords(words),
			Evidence: evidence, Material: material,
			Steps: []issues.Step{issues.CommandStep("Read the database's events of the last day",
				"RDS › Databases › "+id+" › Logs & events",
				"aws rds describe-events --source-type "+sourceType+" --source-identifier {} --duration 1440 --region {}", id, database.Region)},
		})
	}
	return out
}

// joinWords joins "a", "a and b", "a, b and c".
func joinWords(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// ---- EKS cluster insight in error ----

type clusterInsight struct{}

func (clusterInsight) ID() string             { return "eks-insight-error" }
func (clusterInsight) Kind() issues.Kind      { return issues.KindReliability }
func (clusterInsight) Inputs() []issues.Input { return []issues.Input{{Service: inputInsights}} }

// Evaluate raises one issue per EKS cluster insight in error: medium for
// upgrade readiness, high for a misconfiguration. Passing and warning
// insights are not kept by the collector.
func (clusterInsight) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, item := range view.Health() {
		severity, category := issues.SeverityMedium, "upgrade readiness"
		switch item.Source {
		case model.SourceUpgradeInsight:
		case model.SourceConfigInsight:
			severity, category = issues.SeverityHigh, "misconfiguration"
		default:
			continue
		}
		if item.Resource == "" || item.Ref == "" {
			continue
		}
		cluster := lastPart(item.Resource, "/")
		name, _, _ := strings.Cut(item.Summary, ": ")
		evidence := []issues.Evidence{{Text: "EKS insight (" + category + ") in error: " + item.Summary, Status: issues.EvidenceProven,
			Source: item.Source, AsOf: view.AsOf()}}
		for _, resource := range item.Children {
			text := "Affects " + resource
			if strings.HasPrefix(resource, "and ") {
				// The collector's count of the resources past those it lists.
				text = resource
			}
			evidence = append(evidence, issues.Evidence{Text: text, Status: issues.EvidenceProven, Source: item.Source})
		}
		out = append(out, issues.Finding{
			Owner: item.Resource + "/insight/" + item.Ref, Region: item.Region, Severity: severity, Since: item.Since,
			Title: "Cluster " + cluster + ": " + name, Evidence: evidence, Material: issues.Material{"category": category, "insight": name},
			Steps: []issues.Step{issues.CommandStep("Read the insight's recommendation and the resources it found",
				"EKS › Clusters › "+cluster+" › Monitor cluster › Cluster insights",
				"aws eks describe-insight --cluster-name {} --id {} --region {}", cluster, item.Ref, item.Region)},
		})
	}
	return out
}

// ---- runtime or engine version at end of support ----

// Support is where a version stands against AWS's published end of
// support. Unknown means no date is published for it, or our table does
// not know it yet: it is never read as supported, and it raises nothing.
type Support string

// Support states.
const (
	SupportUnknown   Support = "unknown"
	SupportSupported Support = "supported"
	SupportSoon      Support = "soon"
	SupportPast      Support = "past"
)

// supportOf places an end-of-support date against asOf: past, soon (within
// soonWindow) or supported; unknown when no date is known.
func supportOf(ends time.Time, known bool, asOf time.Time) Support {
	switch {
	case !known || ends.IsZero():
		return SupportUnknown
	case !asOf.Before(ends):
		return SupportPast
	case ends.Sub(asOf) <= soonWindow:
		return SupportSoon
	}
	return SupportSupported
}

// severity is the issue severity of a support state; "" raises nothing.
func (support Support) severity() issues.Severity {
	switch support {
	case SupportPast:
		return issues.SeverityHigh
	case SupportSoon:
		return issues.SeverityMedium
	}
	return ""
}

// RuntimeSupport is where a Lambda runtime stands at asOf, by
// LambdaRuntimeDeprecations, and its deprecation date when known.
func RuntimeSupport(runtime string, asOf time.Time) (Support, time.Time) {
	ends, known := LambdaRuntimeDeprecations[runtime]
	return supportOf(ends, known, asOf), ends
}

// EngineSupport is where an engine version stands at asOf by the support
// dates AWS published for its Region (facts), and the matching fact.
func EngineSupport(facts []model.SupportFact, version string, asOf time.Time) (Support, model.SupportFact) {
	fact, known := matchSupport(facts, version)
	return supportOf(fact.StandardEnds, known, asOf), fact
}

func supportTitle(what string, ends time.Time, support Support) string {
	if support == SupportPast {
		return what + " is past end of support (" + ends.UTC().Format("2006-01-02") + ")"
	}
	return what + " reaches end of support on " + ends.UTC().Format("2006-01-02")
}

type runtimeEndOfSupport struct{}

func (runtimeEndOfSupport) ID() string             { return "lambda-runtime-end-of-support" }
func (runtimeEndOfSupport) Kind() issues.Kind      { return issues.KindReliability }
func (runtimeEndOfSupport) Inputs() []issues.Input { return []issues.Input{{Service: inputLambda}} }

// Evaluate finds Lambda functions on a runtime past or within 90 days of
// its deprecation date in LambdaRuntimeDeprecations. A runtime the table
// does not know reads unknown: no issue, and never "supported".
func (runtimeEndOfSupport) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, function := range view.Resources() {
		if function.Service != inputLambda || function.Type != "function" {
			continue
		}
		runtime := function.Attributes[model.AttrRuntime]
		support, ends := RuntimeSupport(runtime, view.AsOf())
		severity := support.severity()
		if severity == "" {
			continue
		}
		out = append(out, issues.Finding{
			Owner: function.ARN, Region: function.Region, Severity: severity,
			Title: supportTitle("Function "+function.Name+" runtime "+runtime, ends, support),
			Evidence: []issues.Evidence{{Text: "Runtime " + runtime + ": AWS deprecates it on " + ends.Format("2006-01-02"),
				Status: issues.EvidenceProven, Source: "lambda runtime table as of " + LambdaRuntimeTableAsOf, AsOf: view.AsOf()}},
			Material: issues.Material{"runtime": runtime, "band": string(support)},
			Steps: []issues.Step{issues.CommandStep("Move the function to a supported runtime and test it",
				"Lambda › Functions › "+function.Name+" › Code › Runtime settings",
				"aws lambda get-function-configuration --function-name {} --region {} --query Runtime", function.ARN, function.Region)},
		})
	}
	return out
}

type engineEndOfSupport struct{}

func (engineEndOfSupport) ID() string        { return "engine-version-end-of-support" }
func (engineEndOfSupport) Kind() issues.Kind { return issues.KindReliability }
func (engineEndOfSupport) Inputs() []issues.Input {
	return []issues.Input{{Service: inputRDS}, {Service: inputEKS}, {Service: inputSupportDates}}
}

// Evaluate finds databases and EKS clusters on a major version AWS stops
// supporting, by the support dates AWS publishes for that Region. A version
// AWS publishes no dates for reads unknown: no issue. Aurora instances are
// judged on their cluster.
func (engineEndOfSupport) Evaluate(view issues.View) []issues.Finding {
	facts := map[string][]model.SupportFact{}
	for _, item := range view.Health() {
		if fact, ok := model.SupportFactOf(item); ok {
			facts[item.Region+"/"+fact.Engine] = append(facts[item.Region+"/"+fact.Engine], fact)
		}
	}
	var out []issues.Finding
	for _, resource := range view.Resources() {
		engine, version, kind := "", "", ""
		switch {
		case resource.Service == inputRDS && resource.Type == "db-cluster",
			resource.Service == inputRDS && resource.Type == "db-instance" && !memberOfCluster(resource):
			engine, version, kind = resource.Attributes[model.AttrEngine], resource.Attributes[model.AttrEngineVersion], "Database"
		case resource.Service == inputEKS && resource.Type == "cluster":
			engine, version, kind = "kubernetes", strings.TrimPrefix(resource.Attributes[model.AttrEngine], "kubernetes "), "Cluster"
		default:
			continue
		}
		support, fact := EngineSupport(facts[resource.Region+"/"+engine], version, view.AsOf())
		severity := support.severity()
		if severity == "" {
			continue
		}
		evidence := []issues.Evidence{{Text: "AWS ends standard support for " + engine + " " + fact.Version + " on " + fact.StandardEnds.Format("2006-01-02"),
			Status: issues.EvidenceProven, Source: inputSupportDates, AsOf: view.AsOf()}}
		if !fact.ExtendedEnds.IsZero() {
			evidence = append(evidence, issues.Evidence{Text: "Paid extended support runs to " + fact.ExtendedEnds.Format("2006-01-02"),
				Status: issues.EvidenceProven, Source: inputSupportDates})
		}
		finding := issues.Finding{
			Owner: resource.ARN, Region: resource.Region, Severity: severity,
			Title:    supportTitle(kind+" "+resource.Name+" on "+engine+" "+version, fact.StandardEnds, support),
			Evidence: evidence, Material: issues.Material{"engine": engine, "version": fact.Version, "band": string(support)},
		}
		if engine == "kubernetes" {
			finding.Steps = []issues.Step{issues.CommandStep("Plan the cluster upgrade; check its upgrade insights first",
				"EKS › Clusters › "+resource.Name+" › Upgrade now",
				"aws eks describe-cluster-versions --cluster-versions {} --region {}", fact.Version, resource.Region)}
		} else {
			finding.Steps = []issues.Step{issues.CommandStep("Plan a major version upgrade of the database",
				"RDS › Databases › "+resource.Name+" › Modify",
				"aws rds describe-db-major-engine-versions --engine {} --major-engine-version {} --region {}", engine, fact.Version, resource.Region)}
		}
		out = append(out, finding)
	}
	return out
}

func memberOfCluster(resource model.Resource) bool {
	for _, relation := range resource.Relations {
		if relation.Type == model.RelationMemberOf {
			return true
		}
	}
	return false
}

// matchSupport finds the support fact of an engine version among the
// facts of its engine: by "X.Y" ("8.0", "1.31", "9.6"), then by "X"
// ("14"), then by an Aurora MySQL version ("8.0.mysql_aurora.3.04.0" is
// also "3").
func matchSupport(facts []model.SupportFact, version string) (model.SupportFact, bool) {
	parts := strings.Split(version, ".")
	var candidates []string
	if len(parts) >= 2 {
		candidates = append(candidates, parts[0]+"."+parts[1])
	}
	if parts[0] != "" {
		candidates = append(candidates, parts[0])
	}
	if _, aurora, ok := strings.Cut(version, "mysql_aurora."); ok {
		candidates = append(candidates, strings.Split(aurora, ".")[0])
	}
	for _, candidate := range candidates {
		for _, fact := range facts {
			if fact.Version == candidate {
				return fact, true
			}
		}
	}
	return model.SupportFact{}, false
}

// ---- certificate expired or expiring and attached ----

type certificateExpiring struct{}

func (certificateExpiring) ID() string        { return "certificate-expiring" }
func (certificateExpiring) Kind() issues.Kind { return issues.KindReliability }
func (certificateExpiring) Inputs() []issues.Input {
	return []issues.Input{{Service: inputCertificates}}
}

// Certificate thresholds.
const (
	certificateUrgent  = 14 * 24 * time.Hour
	certificateWarning = 30 * 24 * time.Hour
)

// Evaluate finds attached certificates that expired or will soon: expired
// is critical, under 14 days high, an imported one under 30 days medium.
// An ACM-managed certificate renews itself, so it opens only when its
// renewal failed or waits for validation, or under 14 days. A certificate
// attached to nothing is not a problem.
func (certificateExpiring) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, certificate := range view.Resources() {
		if certificate.Service != inputCertificates || certificate.Type != "certificate" {
			continue
		}
		users := certificate.Attributes[model.AttrInUseBy]
		if users == "none" {
			continue
		}
		notAfter, err := time.Parse(time.RFC3339, certificate.Attributes[model.AttrNotAfter])
		if err != nil {
			continue
		}
		left := notAfter.Sub(view.AsOf())
		imported := certificate.Attributes[model.AttrCertificateType] == "IMPORTED"
		renewal := certificate.Attributes[model.AttrRenewal]
		stuck := renewal == "FAILED" || renewal == "PENDING_VALIDATION"
		var severity issues.Severity
		band := ""
		switch {
		case left <= 0 || certificate.State == "expired":
			severity, band = issues.SeverityCritical, "expired"
		case left < certificateUrgent:
			severity, band = issues.SeverityHigh, "under 14 days"
		case imported && left < certificateWarning:
			severity, band = issues.SeverityMedium, "under 30 days"
		case !imported && stuck:
			severity, band = issues.SeverityMedium, "renewal "+strings.ToLower(strings.ReplaceAll(renewal, "_", " "))
		default:
			continue
		}
		title := "Certificate " + certificate.Name + " expired on " + notAfter.UTC().Format("2006-01-02")
		if band != "expired" {
			title = "Certificate " + certificate.Name + " expires on " + notAfter.UTC().Format("2006-01-02")
		}
		evidence := []issues.Evidence{{Text: "Expires " + notAfter.UTC().Format(time.RFC3339), Status: issues.EvidenceProven, Source: inputCertificates, AsOf: view.AsOf()}}
		if users != "" {
			listed := strings.Split(users, ",")
			text := "Attached to " + strings.Join(listed, ", ")
			attached := 0
			for _, relation := range certificate.Relations {
				if relation.Type == model.RelationAttachedTo {
					attached++
				}
			}
			if more := attached - len(listed); more > 0 {
				// The collector lists up to model.MaxInUseByListed users and
				// keeps every one as a relation.
				text += ", " + andMore(more, "resource")
			}
			evidence = append(evidence, issues.Evidence{Text: text, Status: issues.EvidenceProven, Source: inputCertificates})
		} else {
			evidence = append(evidence, issues.Evidence{Text: "Attached (ACM lists it in use)", Status: issues.EvidenceProven, Source: inputCertificates})
		}
		if renewal != "" {
			evidence = append(evidence, issues.Evidence{Text: "Renewal status: " + renewal, Status: issues.EvidenceProven, Source: inputCertificates})
		}
		action := "Renew the certificate: ACM renews a DNS-validated certificate once its validation records resolve"
		if imported {
			action = "Import a renewed certificate over this one"
		}
		material := issues.Material{"band": band}
		if stuck {
			material["renewal"] = renewal
		}
		out = append(out, issues.Finding{
			Owner: certificate.ARN, Region: certificate.Region, Severity: severity, Title: title, Evidence: evidence, Material: material,
			Steps: []issues.Step{issues.CommandStep(action, "Certificate Manager › List certificates › "+certificate.Attributes[model.AttrID],
				"aws acm describe-certificate --certificate-arn {} --region {}", certificate.ARN, certificate.Region)},
		})
	}
	return out
}

// ---- quota close to its limit ----

type quotaNearLimit struct{}

func (quotaNearLimit) ID() string        { return "quota-near-limit" }
func (quotaNearLimit) Kind() issues.Kind { return issues.KindReliability }
func (quotaNearLimit) Inputs() []issues.Input {
	return []issues.Input{{Service: inputQuotas}, {Service: inputVPC}}
}

// Evaluate compares each quota whose usage is an inventory count
// (collect.QuotaCounts) with that count in the same Region of the same
// view: 90 % or more is high, 80 % medium. Every other quota needs a
// billed metric and is not assessed by this rule.
func (quotaNearLimit) Evaluate(view issues.View) []issues.Finding {
	used := map[string]int{}
	for _, resource := range view.Resources() {
		// A VPC another account shares in counts against its owner's quota.
		if owner := resource.Attributes[model.AttrOwnerAccount]; owner != "" && owner != view.Account() {
			continue
		}
		used[resource.Region+"/"+resource.Type]++
	}
	counts := map[string]collect.QuotaCount{}
	for _, quota := range collect.QuotaCounts() {
		counts[quota.Service+"/"+quota.Code] = quota
	}
	var out []issues.Finding
	for _, item := range view.Health() {
		fact, ok := model.QuotaFactOf(item)
		if !ok || fact.Value <= 0 {
			continue
		}
		quota, ok := counts[fact.Service+"/"+fact.Code]
		if !ok || view.ReadIn(quota.Unit, item.Region) != issues.ReadOK {
			continue
		}
		usage := used[item.Region+"/"+quota.Type]
		percent := usage * 100 / fact.Value
		var severity issues.Severity
		switch {
		case percent >= 90:
			severity = issues.SeverityHigh
		case percent >= 80:
			severity = issues.SeverityMedium
		default:
			continue
		}
		band := "80"
		if percent >= 90 {
			band = "90"
		}
		owner := model.ARN(model.PartitionForRegion(item.Region), "servicequotas", item.Region, view.Account(), fact.Service+"/"+fact.Code)
		out = append(out, issues.Finding{
			Owner: owner, Region: item.Region, Severity: severity,
			Title: fact.Name + " in " + item.Region + " is at " + strconv.Itoa(percent) + "% of its limit",
			Evidence: []issues.Evidence{{Text: strconv.Itoa(usage) + " of " + strconv.Itoa(fact.Value) + " used", Status: issues.EvidenceProven,
				Source: inputQuotas, AsOf: view.AsOf()}},
			Material: issues.Material{"quota": fact.Service + "/" + fact.Code, "band": band},
			Steps: []issues.Step{issues.CommandStep("Request a higher limit before the next one fails to create",
				"Service Quotas › AWS services › Amazon Virtual Private Cloud (Amazon VPC) › "+fact.Name,
				"aws service-quotas get-service-quota --service-code {} --quota-code {} --region {}", fact.Service, fact.Code, item.Region)},
		})
	}
	return out
}

// ---- stack in a failed state ----

type stackFailed struct{}

func (stackFailed) ID() string             { return "stack-failed" }
func (stackFailed) Kind() issues.Kind      { return issues.KindReliability }
func (stackFailed) Inputs() []issues.Input { return []issues.Input{{Service: inputStacks}} }

// Evaluate finds stacks left in a failed state (medium) and stacks whose
// creation failed and was rolled back, never retried (low). A stack in
// progress, and one whose update rolled back cleanly, is not a problem.
func (stackFailed) Evaluate(view issues.View) []issues.Finding {
	since := map[string]time.Time{}
	for _, item := range view.Health() {
		if item.Source == model.SourceStackStatus && item.Resource != "" {
			since[item.Resource] = item.Since
		}
	}
	var out []issues.Finding
	for _, stack := range view.Resources() {
		if stack.Service != inputStacks || stack.Type != "stack" {
			continue
		}
		var severity issues.Severity
		title := "Stack " + stack.Name + " is in " + strings.ToUpper(stack.State)
		switch {
		case strings.HasSuffix(stack.State, "_failed"):
			severity = issues.SeverityMedium
		case stack.State == "rollback_complete":
			severity, title = issues.SeverityLow, "Stack "+stack.Name+" failed to create and was not retried"
		default:
			continue
		}
		out = append(out, issues.Finding{
			Owner: stack.ARN, Region: stack.Region, Severity: severity, Title: title, Since: since[stack.ARN],
			Evidence: []issues.Evidence{{Text: "Stack status " + strings.ToUpper(stack.State), Status: issues.EvidenceProven, Source: inputStacks, AsOf: view.AsOf()}},
			Material: issues.Material{"status": stack.State},
			Steps: []issues.Step{issues.CommandStep("Read the stack's events for the resource that failed",
				"CloudFormation › Stacks › "+stack.Name+" › Events",
				"aws cloudformation describe-stack-events --stack-name {} --region {} --max-items 20", stack.ARN, stack.Region)},
		})
	}
	return out
}

// andMore says how many items a capped list leaves out: "and 140 more
// resources".
func andMore(count int, noun string) string {
	if count == 1 {
		return "and 1 more " + noun
	}
	return "and " + strconv.Itoa(count) + " more " + noun + "s"
}

func lastPart(value, separator string) string {
	if index := strings.LastIndex(value, separator); index >= 0 {
		return value[index+len(separator):]
	}
	return value
}
