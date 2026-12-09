package rules

import (
	"math/bits"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The imported findings family: what AWS's own detection services found,
// judged the way the rest of the rules judge it. A GuardDuty threat finding
// is critical; an Inspector vulnerability with a known exploit counts only
// on a host the internet reaches; an external-access finding counts only
// for a principal nobody labelled; Security Hub's failed controls are a
// hygiene count and never an issue. The services' own times say when a
// problem started, never the time it was read.
func findingRules() []issues.Rule {
	return []issues.Rule{guardDutyFinding{}, exploitedVulnerability{}, externalAccess{}, securityHubControls{}}
}

// Unit services the findings rules read.
const (
	inputGuardDuty      = "guardduty"
	inputInspector      = "inspector"
	inputAccessAnalyzer = "access-analyzer"
	inputSecurityHub    = "security-hub"
)

// Record kinds the findings units store (model.AttrKind).
const (
	findingKindStatus  = "status"
	findingKindFinding = "finding"
	findingKindHygiene = "hygiene"
)

// findings are the stored finding records of one service.
func findings(view issues.View, service string) []model.Resource {
	var out []model.Resource
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Service == service && record.Attributes[model.AttrKind] == findingKindFinding {
			out = append(out, record)
		}
	}
	sort.Slice(out, func(left, right int) bool { return out[left].ARN < out[right].ARN })
	return out
}

// countBand reduces a count to a power-of-two band ("1", "2-3", "4-7"),
// so a count moving within its band is no new material.
func countBand(count int) string {
	if count <= 1 {
		return strconv.Itoa(max(count, 0))
	}
	low := 1 << (bits.Len(uint(count)) - 1)
	return strconv.Itoa(low) + "-" + strconv.Itoa(2*low-1)
}

// seen reads a finding's own first-seen time; zero when it was not given.
func seen(record model.Resource, key string) time.Time {
	at, err := time.Parse(time.RFC3339, record.Attributes[key])
	if err != nil {
		return time.Time{}
	}
	return at.UTC()
}

// earliest is the earliest first-seen time of records.
func earliest(records []model.Resource) time.Time {
	var out time.Time
	for _, record := range records {
		if at := seen(record, model.AttrFirstSeen); !at.IsZero() && (out.IsZero() || at.Before(out)) {
			out = at
		}
	}
	return out
}

// resourceName is the short name of an ARN for a title.
func resourceName(arn string) string {
	name := lastPart(arn, "/")
	if name == arn {
		name = lastPart(arn, ":")
	}
	return name
}

// ---- GuardDuty ----

type guardDutyFinding struct{}

func (guardDutyFinding) ID() string             { return "guardduty-finding" }
func (guardDutyFinding) Kind() issues.Kind      { return issues.KindSecurity }
func (guardDutyFinding) Inputs() []issues.Input { return []issues.Input{{Service: inputGuardDuty}} }

// guardDutyHigh is the severity from which a GuardDuty finding is an issue;
// an attack sequence is one whatever its severity.
const guardDutyHigh = 7.0

// guardDutyCounts reports whether a finding is an issue: severity 7 or
// more, or an attack sequence. The unit reads only findings that are not
// archived, so archiving one in GuardDuty resolves it.
func guardDutyCounts(record model.Resource) bool {
	if attackSequence(record) {
		return true
	}
	severity, err := strconv.ParseFloat(record.Attributes[model.AttrSeverity], 64)
	return err == nil && severity >= guardDutyHigh
}

// attackSequence reports a GuardDuty attack sequence finding.
func attackSequence(record model.Resource) bool {
	return strings.HasPrefix(record.Attributes[model.AttrFindingType], "AttackSequence:")
}

// sequenceSubject names the resource an attack sequence compromised, by
// its kind: "EKS cluster prod", "instance i-0web", "bucket logs".
func sequenceSubject(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) == 6 {
		switch {
		case parts[2] == "eks" && strings.HasPrefix(parts[5], "cluster/"):
			return "EKS cluster " + resourceName(arn)
		case parts[2] == "ec2" && strings.HasPrefix(parts[5], "instance/"):
			return "instance " + resourceName(arn)
		case parts[2] == "s3":
			return "bucket " + parts[5]
		}
	}
	return resourceName(arn)
}

// guardDutyBand is a finding's severity band: GuardDuty's high (7 to 8.9)
// or critical (9 and over).
func guardDutyBand(record model.Resource) string {
	if severity, err := strconv.ParseFloat(record.Attributes[model.AttrSeverity], 64); err == nil && severity >= 9 {
		return "critical"
	}
	return "high"
}

// Evaluate raises one critical issue per affected resource (the instance,
// cluster, bucket or function GuardDuty names) with a high-severity or
// attack-sequence finding; findings that name no resource are one issue
// per Region on the account. A finding seen again (its count and last-seen
// time move) is the same issue.
func (guardDutyFinding) Evaluate(view issues.View) []issues.Finding {
	byOwner := map[string][]model.Resource{}
	for _, record := range findings(view, inputGuardDuty) {
		if !guardDutyCounts(record) {
			continue
		}
		owner := record.Attributes[model.AttrSubject]
		if owner == "" {
			owner = "guardduty/" + record.Region
		}
		byOwner[owner] = append(byOwner[owner], record)
	}
	owners := make([]string, 0, len(byOwner))
	for owner := range byOwner {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	var out []issues.Finding
	for _, owner := range owners {
		records := byOwner[owner]
		var types, bands []string
		var evidence []issues.Evidence
		for _, record := range records {
			findingType := record.Attributes[model.AttrFindingType]
			if !slices.Contains(types, findingType) {
				types = append(types, findingType)
			}
			if band := guardDutyBand(record); !slices.Contains(bands, band) {
				bands = append(bands, band)
			}
			text := "GuardDuty finding " + findingType + ", severity " + record.Attributes[model.AttrSeverity]
			if first := seen(record, model.AttrFirstSeen); !first.IsZero() {
				text += ", first seen " + date(first)
			}
			evidence = append(evidence, issues.Evidence{Text: text, Status: issues.EvidenceProven, Source: inputGuardDuty,
				AsOf: seen(record, model.AttrLastSeen)})
		}
		sort.Strings(types)
		sort.Strings(bands)
		region := records[0].Region
		on := "the account in " + region
		accountWide := strings.HasPrefix(owner, "guardduty/")
		if !accountWide {
			on = resourceName(owner)
		}
		title := "GuardDuty: " + types[0] + " on " + on
		if len(types) > 1 {
			title = "GuardDuty: " + strconv.Itoa(len(types)) + " threat findings on " + on
		}
		// An attack sequence on the resource it names was filed on the
		// account before the rule read that resource: an issue still open
		// there keeps its key.
		var former string
		if !accountWide && slices.ContainsFunc(records, attackSequence) {
			former = "guardduty/" + region
			if len(types) == 1 {
				title = "GuardDuty: " + sequenceSubject(owner) + " may be compromised (attack sequence)"
			}
		}
		out = append(out, issues.Finding{
			Owner: owner, FormerOwner: former, Region: region, Severity: issues.SeverityCritical, Title: title, Evidence: evidence, Since: earliest(records),
			Steps: []issues.Step{{Text: "Investigate the finding in GuardDuty › Findings (" + region + "); if it is expected, archive it there, " +
				"which resolves this issue"}},
			Material: issues.Material{"types": strings.Join(types, ","), "severity": strings.Join(bands, ",")},
		})
	}
	return out
}

// Notes counts the medium GuardDuty findings, which are hygiene only.
func (guardDutyFinding) Notes(view issues.View) []string {
	count := 0
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Service == inputGuardDuty && record.Attributes[model.AttrKind] == findingKindHygiene {
			if value, err := strconv.Atoi(record.Attributes[model.AttrFindingCount]); err == nil {
				count += value
			}
		}
	}
	if count == 0 {
		return nil
	}
	return []string{strconv.Itoa(count) + " medium GuardDuty findings (severity 4 to 6.9) are counted, not raised"}
}

// ---- Inspector: known-exploited vulnerability on a reachable host ----

type exploitedVulnerability struct{}

func (exploitedVulnerability) ID() string        { return "known-exploited-vulnerability" }
func (exploitedVulnerability) Kind() issues.Kind { return issues.KindSecurity }
func (exploitedVulnerability) Inputs() []issues.Input {
	return []issues.Input{{Service: inputInspector}, {Service: inputEC2}, {Service: inputVPC}, {Service: inputNetworkACLs}}
}

// maxVulnerabilitiesListed bounds the vulnerability IDs an issue names.
const maxVulnerabilitiesListed = 10

// reachable is the strongest internet path to any port of an instance:
// through a rule that opens every port, or one that opens some, over each
// of its interfaces with a public address.
func reachable(net network, items []candidate) path {
	best := path{}
	for _, item := range items {
		if found := net.best(item, 0, true); found.proof > best.proof {
			best = found
		}
		for _, arn := range item.groups {
			group, ok := net.groups[arn]
			if !ok {
				continue
			}
			for _, rule := range group.Rules {
				if rule.Egress || rule.AllPorts() {
					continue
				}
				if found := net.best(item, rule.FromPort, false); found.proof > best.proof {
					best = found
				}
			}
		}
	}
	return best
}

// Evaluate raises an issue for each EC2 instance with an Inspector
// vulnerability that has a known exploit and an internet path to any port
// the exposure rules prove, and for each Lambda function with one and a
// URL that takes calls with no authentication. High; critical when
// Inspector rates one critical and the path is proven. A path not fully
// proven is medium. An unreachable host, or an image, counts as hygiene
// only (Notes). A resource a wave-one exposure rule already raises (a
// function URL anyone can call) keeps that one issue, with the
// vulnerabilities as its evidence.
func (exploitedVulnerability) Evaluate(view issues.View) []issues.Finding {
	byResource := map[string][]model.Resource{}
	for _, record := range findings(view, inputInspector) {
		if record.Attributes[model.AttrExploit] != "yes" || record.Attributes[model.AttrSubject] == "" {
			continue
		}
		subject := record.Attributes[model.AttrSubject]
		byResource[subject] = append(byResource[subject], record)
	}
	if len(byResource) == 0 {
		return nil
	}
	owned := exposureOwners(view)
	net := newNetwork(view)
	byInstance := map[string][]candidate{}
	for _, item := range candidates(view) {
		if owner := attachedInstance(item.resource); owner != "" {
			byInstance[owner] = append(byInstance[owner], item)
		}
	}
	openURL := map[string]bool{}
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Service == inputFunctionURLs && record.Attributes[model.AttrAuth] == "NONE" {
			openURL[record.Attributes[model.AttrSubject]] = true
		}
	}
	resources := make([]string, 0, len(byResource))
	for resource := range byResource {
		resources = append(resources, resource)
	}
	sort.Strings(resources)
	var out []issues.Finding
	for _, resource := range resources {
		records := byResource[resource]
		if owned[resource] {
			// A wave-one exposure issue (a function URL anyone can call)
			// owns the resource and carries the finding as evidence.
			continue
		}
		var evidence []issues.Evidence
		reach := ""
		proven := false
		switch records[0].Attributes[model.AttrResourceType] {
		case "AWS_EC2_INSTANCE":
			found := reachable(net, byInstance[resource])
			if found.proof == proofNone {
				continue
			}
			for _, step := range found.links {
				evidence = append(evidence, step.evidence())
			}
			if rule := found.opened.rule; rule != nil && found.opened.group != "" {
				// The path is its own issue, owned by the group and port
				// (close the port); this one is the host's (patch it).
				text := "Reachable through security group " + found.opened.group + " on " + portWords(*rule)
				if !rule.AllPorts() && slices.Contains(sensitivePorts(), rule.FromPort) {
					text += ", raised as the internet path issue of " + found.opened.group + " port " + strconv.Itoa(rule.FromPort)
				}
				evidence = append(evidence, issues.Evidence{Text: text, Status: issues.EvidenceProven, Source: inputVPC})
			}
			reach, proven = found.proof.word(), found.proof == proofProven
		case "AWS_LAMBDA_FUNCTION":
			if !openURL[resource] {
				continue
			}
			evidence = append(evidence, issues.Evidence{Text: "Its function URL takes calls with no authentication", Status: issues.EvidenceProven,
				Source: inputFunctionURLs})
			reach, proven = proofProven.word(), true
		default:
			continue
		}
		var ids []string
		critical := false
		for _, record := range records {
			if id := record.Attributes[model.AttrFindingType]; !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
			critical = critical || record.Attributes[model.AttrSeverity] == "CRITICAL"
		}
		sort.Strings(ids)
		listed := ids[:min(len(ids), maxVulnerabilitiesListed)]
		evidence = append([]issues.Evidence{{Text: "Inspector: " + strings.Join(listed, ", ") + " with a known exploit", Status: issues.EvidenceProven,
			Source: inputInspector}}, evidence...)
		severity := issues.SeverityHigh
		switch {
		case !proven:
			severity = issues.SeverityMedium
		case critical:
			severity = issues.SeverityCritical
		}
		title := resourceName(resource) + " has " + strconv.Itoa(len(ids)) + " vulnerabilities with a known exploit and is reachable from the internet"
		if len(ids) == 1 {
			title = resourceName(resource) + " has " + ids[0] + ", which has a known exploit, and is reachable from the internet"
		}
		if !proven {
			title += " (not fully proven)"
		}
		out = append(out, issues.Finding{
			Owner: resource, Region: records[0].Region, Severity: severity, Title: title, Evidence: evidence, Since: earliest(records),
			Steps:    []issues.Step{{Text: "Patch or rebuild it with the fixed packages Inspector names, or close its internet path"}},
			Material: issues.Material{"vulnerabilities": countBand(len(ids)), "critical": strconv.FormatBool(critical), "reach": reach},
		})
	}
	return out
}

// Notes counts the known-exploited vulnerabilities on hosts the internet
// does not reach and on images: hygiene only.
func (rule exploitedVulnerability) Notes(view issues.View) []string {
	// Raised here, or held as evidence by a wave-one issue.
	raised := exposureOwners(view)
	for _, finding := range rule.Evaluate(view) {
		raised[finding.Owner] = true
	}
	count := 0
	for _, record := range findings(view, inputInspector) {
		if record.Attributes[model.AttrExploit] == "yes" && !raised[record.Attributes[model.AttrSubject]] {
			count++
		}
	}
	// Images are counted, not read one by one; a count the read's budget
	// stopped is a lower bound.
	atLeast := false
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Service == inputInspector && record.Attributes[model.AttrKind] == findingKindHygiene {
			if value, err := strconv.Atoi(record.Attributes[model.AttrFindingCount]); err == nil {
				count += value
			}
			atLeast = atLeast || record.Attributes[model.AttrNotRead] != ""
		}
	}
	if count == 0 {
		return nil
	}
	line := strconv.Itoa(count) + " Inspector findings with a known exploit are on images or hosts the internet does not reach: counted, not raised"
	if atLeast {
		line = "At least " + line
	}
	return []string{line}
}

// ---- IAM Access Analyzer: external access ----

type externalAccess struct{}

func (externalAccess) ID() string             { return "external-access" }
func (externalAccess) Kind() issues.Kind      { return issues.KindSecurity }
func (externalAccess) Inputs() []issues.Input { return []issues.Input{{Service: inputAccessAnalyzer}} }

// ReadsLabels: an account is judged by its label, as the trust rule does.
func (externalAccess) ReadsLabels() bool { return true }

// conditionalWho is the principal of an external-access finding that lets
// in "*" under a condition other than an organization's.
const conditionalWho = "anyone matching a condition (not fully proven)"

// outsidePrincipal is who an external-access finding lets in, in words, and
// whether it is anyone; "" when it is not an issue (the account itself, a
// labelled account, an organization, a service).
func outsidePrincipal(view issues.View, record model.Resource) (who string, anyone bool) {
	switch record.Attributes[model.AttrPrincipalClass] {
	case "any":
		return "anyone (*)", true
	case "conditional":
		// "*" narrowed by a condition Access Analyzer does not call public
		// (a source VPC or address): not proven open to anyone.
		return conditionalWho, false
	case "account":
		account := record.Attributes[model.AttrPrincipalAccount]
		if account == "" || account == view.Account() {
			return "", false
		}
		if label, _ := view.AccountLabel(account); label.Label != graph.LabelUnknown {
			return "", false
		}
		return "unknown account " + account, false
	}
	return "", false
}

// Evaluate raises one issue per resource IAM Access Analyzer finds shared
// with anyone (high) or with an account nobody labelled (medium). A
// resource a wave-one exposure rule already raises keeps that one issue:
// the finding is evidence there instead.
func (externalAccess) Evaluate(view issues.View) []issues.Finding {
	owned := exposureOwners(view)
	byResource := map[string][]model.Resource{}
	for _, record := range findings(view, inputAccessAnalyzer) {
		resource := record.Attributes[model.AttrSubject]
		if resource == "" || owned[resource] {
			continue
		}
		if who, _ := outsidePrincipal(view, record); who == "" {
			continue
		}
		byResource[resource] = append(byResource[resource], record)
	}
	resources := make([]string, 0, len(byResource))
	for resource := range byResource {
		resources = append(resources, resource)
	}
	sort.Strings(resources)
	var out []issues.Finding
	for _, resource := range resources {
		records := byResource[resource]
		var whos []string
		var evidence []issues.Evidence
		anyone := false
		for _, record := range records {
			who, any := outsidePrincipal(view, record)
			anyone = anyone || any
			if slices.Contains(whos, who) {
				continue
			}
			whos = append(whos, who)
			found := issues.Evidence{Text: "IAM Access Analyzer: " + record.Attributes[model.AttrResourceType] + " shared with " + who,
				Status: issues.EvidenceProven, Source: inputAccessAnalyzer}
			if who == conditionalWho {
				found.Status, found.Reason = issues.EvidenceAssumed, "a condition (a source VPC or address) may narrow it; it is not judged"
			}
			evidence = append(evidence, found)
		}
		sort.Strings(whos)
		severity, principal := issues.SeverityMedium, strings.Join(whos, ",")
		if anyone {
			severity, principal = issues.SeverityHigh, "any"
		}
		out = append(out, issues.Finding{
			Owner: resource, Region: records[0].Region, Severity: severity, Title: resourceName(resource) + " is shared with " + strings.Join(whos, " and "),
			Evidence: evidence, Since: earliest(records),
			Steps: []issues.Step{{Text: "Remove the outside principal from the resource's policy, or label the account in Versus if you know it " +
				"(Settings › AWS › Accounts)"}},
			Material: issues.Material{"principal": principal},
		})
	}
	return out
}

// exposureOwners are the resources a wave-one exposure or trust rule
// already raises an issue on: an external-access finding on them is
// evidence there, never a second issue.
func exposureOwners(view issues.View) map[string]bool {
	out := map[string]bool{}
	for _, rule := range exposureRules() {
		for _, finding := range rule.Evaluate(view) {
			out[finding.Owner] = true
		}
	}
	for _, finding := range (unknownAccountTrust{}).Evaluate(view) {
		for _, role := range strings.Split(finding.Material["roles"], ",") {
			out[role] = true
		}
	}
	return out
}

// importedEvidence is what IAM Access Analyzer and Inspector say about one
// resource a wave-one rule raised: one line per outside principal, and the
// vulnerabilities with a known exploit, for the evidence of that issue.
// Nothing it adds is material.
func importedEvidence(view issues.View, resource string) []issues.Evidence {
	var out []issues.Evidence
	var vulnerabilities []string
	for _, record := range findings(view, inputInspector) {
		if record.Attributes[model.AttrSubject] == resource && record.Attributes[model.AttrExploit] == "yes" &&
			!slices.Contains(vulnerabilities, record.Attributes[model.AttrFindingType]) {
			vulnerabilities = append(vulnerabilities, record.Attributes[model.AttrFindingType])
		}
	}
	if len(vulnerabilities) > 0 {
		sort.Strings(vulnerabilities)
		out = append(out, issues.Evidence{Text: "Inspector also finds " + strings.Join(vulnerabilities[:min(len(vulnerabilities), maxVulnerabilitiesListed)], ", ") +
			" with a known exploit", Status: issues.EvidenceProven, Source: inputInspector})
	}
	var whos []string
	for _, record := range findings(view, inputAccessAnalyzer) {
		if record.Attributes[model.AttrSubject] != resource {
			continue
		}
		who, _ := outsidePrincipal(view, record)
		if who == "" || slices.Contains(whos, who) {
			continue
		}
		whos = append(whos, who)
		out = append(out, issues.Evidence{Text: "IAM Access Analyzer also finds it shared with " + who, Status: issues.EvidenceProven,
			Source: inputAccessAnalyzer})
	}
	return out
}

// importedSeverity is how the imported findings rank one resource a
// wave-one rule already proves exposed: a known exploit is high (critical
// when Inspector rates it critical), as on any reachable host; access for
// anyone is high, for an account nobody labelled medium. "" when they say
// nothing about it.
func importedSeverity(view issues.View, resource string) issues.Severity {
	var out issues.Severity
	raise := func(severity issues.Severity) {
		if severity.Rank() > out.Rank() {
			out = severity
		}
	}
	for _, record := range findings(view, inputInspector) {
		if record.Attributes[model.AttrSubject] != resource || record.Attributes[model.AttrExploit] != "yes" {
			continue
		}
		raise(issues.SeverityHigh)
		if record.Attributes[model.AttrSeverity] == "CRITICAL" {
			raise(issues.SeverityCritical)
		}
	}
	for _, record := range findings(view, inputAccessAnalyzer) {
		if record.Attributes[model.AttrSubject] != resource {
			continue
		}
		switch who, anyone := outsidePrincipal(view, record); {
		case anyone:
			raise(issues.SeverityHigh)
		case who != "":
			raise(issues.SeverityMedium)
		}
	}
	return out
}

// withImported is a wave-one rule whose issues also carry what IAM Access
// Analyzer and Inspector say about the same resource: one issue per
// resource, whichever services see it, at the higher of the wave-one
// severity and the one the imported findings give.
type withImported struct{ issues.Rule }

func (rule withImported) Evaluate(view issues.View) []issues.Finding {
	out := rule.Rule.Evaluate(view)
	var behind map[string][]string
	for index := range out {
		owner := out[index].Owner
		out[index].Evidence = append(out[index].Evidence, importedEvidence(view, owner)...)
		imported := importedSeverity(view, owner)
		if group, _, ok := strings.Cut(owner, "#port/"); ok {
			// An internet path issue: the hosts behind its group with a
			// known-exploited vulnerability are their own issues; this
			// one names them and ranks with them.
			if behind == nil {
				behind = hostsBehind(view)
			}
			for _, instance := range behind[group] {
				if severity := importedSeverity(view, instance); severity != "" {
					out[index].Evidence = append(out[index].Evidence, issues.Evidence{Text: "A host behind it, " + resourceName(instance) +
						", has a vulnerability with a known exploit (raised on the host)", Status: issues.EvidenceProven, Source: inputInspector})
					if severity.Rank() > imported.Rank() {
						imported = severity
					}
				}
			}
		}
		if imported.Rank() > out[index].Severity.Rank() {
			out[index].Severity = imported
		}
		// A person (or a caller nobody can name) made the change that
		// opened it: said, and one step higher while the event is in the
		// feed. Never a second issue.
		if opened, ok := openedBy(view, owner); ok {
			out[index].Evidence = append(out[index].Evidence, issues.Evidence{Text: "Opened by " + actedBy(opened) + " at " +
				opened.Time.UTC().Format(time.RFC3339) + " (" + opened.Summary + ")", Status: issues.EvidenceProven, Source: inputCloudTrail, AsOf: opened.Time.UTC(), Raise: true})
			out[index].Severity = oneStepUp(out[index].Severity)
		}
	}
	return out
}

// openedBy is the newest successful change by a person or an unknown
// caller that opened owner the way its issue says (for an internet path
// issue, its security group on that port). A change is credited only when
// its event says it opened access: a rule from the whole internet over
// the issue's port, sharing with everyone, a function permission for "*",
// the bucket's public access block removed. A policy rewrite, whose
// document is not kept, is never credited.
func openedBy(view issues.View, owner string) (model.Change, bool) {
	if !view.ChangesRead() {
		// The stored issue keeps the raise an unread feed cannot show; a
		// capped read credits the newest events it holds.
		return model.Change{}, false
	}
	key, portText, isPath := strings.Cut(owner, "#port/")
	var found model.Change
	ok := false
	for _, change := range view.Changes() {
		if change.ErrorCode != "" || !byPersonOrUnknown(change) || !namesResource(change, key) || !opened(change, isPath, portText) {
			continue
		}
		if !ok || change.Time.After(found.Time) {
			found, ok = change, true
		}
	}
	return found, ok
}

// opened reports whether a change opened access, by its event and fields.
func opened(change model.Change, isPath bool, portText string) bool {
	fields := change.Fields
	switch {
	case change.EventName == "AuthorizeSecurityGroupIngress":
		if !isPath || (fields["cidr_class"] != changes.CIDRInternet && fields["cidr6_class"] != changes.CIDRInternet) {
			return false
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			// "all": a rule of every port.
			return fields["from_port"] == "" || fields["from_port"] == "-1" || fields["from_port"] == "0" && fields["to_port"] == "65535"
		}
		from, fromErr := strconv.Atoi(fields["from_port"])
		to, toErr := strconv.Atoi(fields["to_port"])
		if fromErr != nil || toErr != nil {
			// No ports: a rule of every protocol and port.
			return fields["from_port"] == "" && fields["to_port"] == ""
		}
		return from == -1 || from <= port && port <= to
	case change.EventName == "DeleteBucketPublicAccessBlock":
		return !isPath
	case change.EventName == "ModifySnapshotAttribute", change.EventName == "ModifyImageAttribute":
		return !isPath && fields["group"] == "all"
	case strings.HasPrefix(change.EventName, "AddPermission"):
		return !isPath && fields["principal"] == "*"
	}
	return false
}

// namesResource reports whether a change names the resource: its ARN, or
// the ID the ARN ends with (a snapshot or image ARN carries no account,
// the change's does).
func namesResource(change model.Change, arn string) bool {
	if touchesAny(change, []string{arn}) {
		return true
	}
	for _, resource := range change.Resources {
		if id := lastPart(resource, "/"); id != "" && strings.HasSuffix(arn, "/"+id) {
			return true
		}
	}
	return false
}

// oneStepUp is the next severity up; critical stays critical.
func oneStepUp(severity issues.Severity) issues.Severity { return severity.OneStepUp() }

// hostsBehind are, by security group ARN, the instances whose interfaces
// with a public address the group guards.
func hostsBehind(view issues.View) map[string][]string {
	out := map[string][]string{}
	for _, item := range candidates(view) {
		instance := attachedInstance(item.resource)
		if instance == "" {
			continue
		}
		for _, group := range item.groups {
			if !slices.Contains(out[group], instance) {
				out[group] = append(out[group], instance)
			}
		}
	}
	return out
}

// ---- Security Hub controls: hygiene only ----

type securityHubControls struct{}

func (securityHubControls) ID() string        { return "security-hub-controls" }
func (securityHubControls) Kind() issues.Kind { return issues.KindSecurity }
func (securityHubControls) Inputs() []issues.Input {
	return []issues.Input{{Service: inputSecurityHub}}
}

// Evaluate raises nothing: Security Hub's checklist is the account's
// hygiene count (Notes), never an issue, an alert or an open count.
func (securityHubControls) Evaluate(issues.View) []issues.Finding { return nil }

// maxControlsListed bounds the control IDs the note names.
const maxControlsListed = 10

// Notes says how many controls fail on how many resources, naming the
// controls, or that the controls are not read because optional data is
// off.
func (securityHubControls) Notes(view issues.View) []string {
	off := false
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Service == inputSecurityHub && record.Attributes[model.AttrKind] == findingKindStatus &&
			record.State == "optional_off" {
			off = true
		}
	}
	controls := map[string]int{}
	records := findings(view, inputSecurityHub)
	for _, record := range records {
		controls[record.Attributes[model.AttrFindingType]]++
	}
	if len(controls) == 0 {
		if off {
			return []string{"Security Hub controls are not read: turn on optional data security hub to count them"}
		}
		return nil
	}
	ids := make([]string, 0, len(controls))
	for id := range controls {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	listed := strings.Join(ids[:min(len(ids), maxControlsListed)], ", ")
	if len(ids) > maxControlsListed {
		listed += " and " + strconv.Itoa(len(ids)-maxControlsListed) + " more"
	}
	return []string{strconv.Itoa(len(ids)) + " Security Hub controls fail on " + strconv.Itoa(len(records)) + " resources (" + listed + "): counted, not raised"}
}
