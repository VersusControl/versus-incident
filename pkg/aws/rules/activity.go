package rules

import (
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The activity family: what people (or callers nobody can name) did in the
// account, from the change feed, judged against the state the collectors
// read. State decides: a detection service off now, a key pending deletion
// now, a login profile or a trust still there. The feed adds who and when.
// Its first read holds up to 14 days of history, which the first-read
// episode folds into one summary.
func activityRules() []issues.Rule {
	return []issues.Rule{detectionOff{}, persistenceByPerson{}, keyPendingDeletion{}, probing{}}
}

// Unit services the activity rules read.
const (
	inputCloudTrail = "cloudtrail"
	inputTrails     = "trails"
	inputConfig     = "config"
	inputKMS        = "kms"
)

// readerKind is the AttrKind of the record naming the role Versus reads
// the account through.
const readerKind = "reader"

// actedBy is who made a change, in words: "a person (arn)", "a pipeline
// (arn)", "an unknown actor".
func actedBy(change model.Change) string {
	who := map[model.ActorClass]string{model.ActorPerson: "a person", model.ActorPipeline: "a pipeline",
		model.ActorAWSService: "an AWS service"}[change.Actor.Class]
	if who == "" {
		who = "an unknown actor"
	}
	if change.Actor.PrincipalARN != "" {
		who += " (" + change.Actor.PrincipalARN + ")"
	}
	return who
}

// byPersonOrUnknown reports a change a person or a caller nobody can name
// made.
func byPersonOrUnknown(change model.Change) bool {
	return change.Actor.Class == model.ActorPerson || change.Actor.Class == model.ActorUnknown || change.Actor.Class == ""
}

// latest is the newest successful change named in names that touches one
// of keys (a resource ARN or a field value); ok is false when none does.
func latest(changes []model.Change, names []string, keys ...string) (model.Change, bool) {
	var found model.Change
	ok := false
	for _, change := range changes {
		if change.ErrorCode != "" || !eventNamed(change, names) || !touchesAny(change, keys) {
			continue
		}
		if !ok || change.Time.After(found.Time) {
			found, ok = change, true
		}
	}
	return found, ok
}

func eventNamed(change model.Change, names []string) bool {
	for _, name := range names {
		if strings.HasPrefix(change.EventName, name) {
			return true
		}
	}
	return false
}

// touchesAny reports whether a change names one of keys; no keys matches
// every change.
func touchesAny(change model.Change, keys []string) bool {
	if len(keys) == 0 {
		return true
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		for _, list := range [][]string{change.Resources, change.Unresolved} {
			for _, value := range list {
				if value == key {
					return true
				}
			}
		}
		for _, value := range change.Fields {
			if value == key {
				return true
			}
		}
	}
	return false
}

// ---- Rule: logging or detection switched off ----

type detectionOff struct{}

func (detectionOff) ID() string        { return "detection-off" }
func (detectionOff) Kind() issues.Kind { return issues.KindSecurity }
func (detectionOff) Inputs() []issues.Input {
	return []issues.Input{{Service: inputTrails}, {Service: inputGuardDuty}, {Service: inputAccessAnalyzer}, {Service: inputConfig}}
}

// JudgesOff: a service off in AWS is one this rule reads as never turned
// on (coverage), or as switched off when it was on before; it never
// leaves the other detection resources unjudged.
func (detectionOff) JudgesOff() bool { return true }

// offCase is one detection resource read off now.
type offCase struct {
	owner, region, what string
	events              []string
	keys                []string
	seenOn              bool
}

// Evaluate raises a critical issue for each trail, GuardDuty detector,
// IAM Access Analyzer, Security Hub or Config recorder that reads off now
// and was on before: read on earlier, or switched off by an event in the
// feed. A service never on is "off in AWS" coverage, not this rule. A
// state that could not be read never opens it, and a trail stopped and
// started again reads on. The feed event names who and when; with none,
// the actor is unknown. Kept critical whatever the actor (a pipeline
// tearing down a trail is still a loss of detection), except AWS acting
// for itself.
func (detectionOff) Evaluate(view issues.View) []issues.Finding {
	var cases []offCase
	for _, record := range view.Resources() {
		switch {
		case record.Service == inputTrails && record.Type == model.TrailType && record.Attributes[model.AttrLogging] == "no" &&
			record.Attributes[model.AttrOwnerAccount] == "":
			// A trail is the trail of the Region in its ARN, its home,
			// whichever Region's read saw it: its events are recorded there.
			cases = append(cases, offCase{owner: record.ARN, region: arnRegionOr(record.ARN, record.Region), what: "Logging stopped on trail " + record.Name,
				events: []string{"StopLogging", "DeleteTrail"}, keys: []string{record.ARN, record.Name}, seenOn: record.Attributes[model.AttrSeenOn] == "yes"})
		case record.Service == inputConfig && record.Type == "configuration-recorder" && (record.State == "stopped" || record.State == "deleted"):
			cases = append(cases, offCase{owner: record.ARN, region: record.Region, what: "AWS Config recorder " + record.Name + " " + record.State,
				events: []string{"StopConfigurationRecorder", "DeleteConfigurationRecorder"}, keys: []string{record.ARN, record.Name},
				seenOn: record.Attributes[model.AttrSeenOn] == "yes"})
		case record.Type == model.SettingType && record.Attributes[model.AttrKind] == findingKindStatus && record.State == "off":
			service := map[string][2]string{
				inputGuardDuty:      {"GuardDuty", "DeleteDetector,UpdateDetector"},
				inputAccessAnalyzer: {"IAM Access Analyzer", "DeleteAnalyzer"},
				inputSecurityHub:    {"Security Hub", "DisableSecurityHub"},
			}[record.Service]
			if service[0] == "" {
				continue
			}
			cases = append(cases, offCase{owner: record.Service + "/" + record.Region, region: record.Region, what: service[0] + " turned off in " + record.Region,
				events: strings.Split(service[1], ","), seenOn: record.Attributes[model.AttrSeenOn] == "yes"})
		}
	}
	changes := view.Changes()
	var out []issues.Finding
	for _, item := range cases {
		// Only an event of the resource's own account and Region speaks
		// for it: a recorder or trail of the same name elsewhere is
		// another resource. UpdateDetector switches a detector off only
		// when it says enable=false.
		var regional []model.Change
		for _, change := range changes {
			if change.Region != item.region || (change.Account != "" && change.Account != view.Account()) {
				continue
			}
			if change.EventName == "UpdateDetector" && change.Fields["enable"] != "false" {
				continue
			}
			regional = append(regional, change)
		}
		event, found := latest(regional, item.events, item.keys...)
		if found && event.Actor.Class == model.ActorAWSService {
			continue
		}
		if !item.seenOn && !found {
			// Never read on and no event switched it off: a service never
			// turned on, which is coverage, not this rule.
			continue
		}
		evidence := []issues.Evidence{{Text: item.what + " now", Status: issues.EvidenceProven, Source: inputTrails}}
		var since time.Time
		if found {
			since = event.Time
			evidence = append(evidence, issues.Evidence{Text: "Switched off by " + actedBy(event) + " at " + event.Time.UTC().Format(time.RFC3339),
				Status: issues.EvidenceProven, Source: inputCloudTrail})
		} else {
			evidence = append(evidence, issues.Evidence{Text: "It was on before; no change in the feed names who switched it off (an unknown actor)",
				Status: issues.EvidenceAssumed, Reason: "the change feed holds no event for it", Source: inputCloudTrail})
		}
		out = append(out, issues.Finding{
			Owner: item.owner, Region: item.region, Severity: issues.SeverityCritical, Title: item.what, Evidence: evidence, Since: since,
			Steps:    []issues.Step{{Text: "Turn it back on, and find out who switched it off and why; if it is meant to be off, reject this issue with the reason"}},
			Material: issues.Material{"resource": item.owner, "state": "off"},
		})
	}
	sort.Slice(out, func(left, right int) bool { return out[left].Owner < out[right].Owner })
	return out
}

// ---- Rule: persistence by a person ----

type persistenceByPerson struct{}

func (persistenceByPerson) ID() string        { return "persistence-by-person" }
func (persistenceByPerson) Kind() issues.Kind { return issues.KindSecurity }
func (persistenceByPerson) Inputs() []issues.Input {
	return []issues.Input{{Service: inputCloudTrail}, {Service: inputRoleUse}}
}

// ReadsLabels: a trust is judged by the accounts' labels.
func (persistenceByPerson) ReadsLabels() bool { return true }

// administratorAccess is the AWS managed policy that grants everything.
const administratorAccess = "arn:aws:iam::aws:policy/AdministratorAccess"

// Evaluate raises a high issue on the principal a person (or a caller
// nobody can name) gave a way back in: a console password or an access
// key for another user, a role trust that now lets in an unknown account,
// or administrator rights. Pipelines, workloads and AWS acting for itself
// are not issues, nor is a user acting on itself. It resolves when the
// identity read shows the password, key, trust or rights gone, or when the
// event leaves the feed's 14 days and the state cannot prove it.
func (persistenceByPerson) Evaluate(view issues.View) []issues.Finding {
	// Records by the principal's ARN and by its key, so a principal whose
	// ARN the feed masked (an email-named user) still matches.
	credentials := map[string]model.Resource{}
	roleUse := map[string]model.Resource{}
	inline := map[string]model.Resource{}
	for _, record := range view.Resources() {
		subject := record.Attributes[model.AttrSubject]
		var into map[string]model.Resource
		switch {
		case record.Service == inputCredentialReport:
			into = credentials
		case record.Service == inputRoleUse && record.Type == model.SettingType && record.Attributes[model.AttrKind] == inlineAdminKind:
			// By the event each verdict answers: a principal may hold
			// several, one per policy.
			inline[record.Attributes[model.AttrFindingID]] = record
			continue
		case record.Service == inputRoleUse && record.Type == model.SettingType:
			into = roleUse
		default:
			continue
		}
		into[subject] = record
		if key := model.PrincipalKey(subject); key != "" {
			into[key] = record
		}
	}
	type found struct {
		action, display string
		change          model.Change
	}
	byPrincipal := map[string]found{}
	if !view.ChangesRead() {
		// Not read: nothing is judged. A capped read holds the newest
		// events, so what it shows still opens; the evaluator keeps what
		// it does not show.
		return nil
	}
	for _, change := range view.Changes() {
		if change.ErrorCode != "" || !byPersonOrUnknown(change) {
			continue
		}
		target, display := changeTarget(change)
		if target == "" {
			continue
		}
		action := ""
		switch change.EventName {
		case "CreateLoginProfile", "UpdateLoginProfile":
			target = strings.TrimPrefix(target, "principal-key/")
			if !actsOnItself(change, target) && !actsOnItself(change, "principal-key/"+target) {
				if record, ok := credentials[target]; !ok || record.Attributes[model.AttrPassword] != "no" {
					action = "console password"
				}
			}
		case "CreateAccessKey":
			target = strings.TrimPrefix(target, "principal-key/")
			if !actsOnItself(change, target) && !actsOnItself(change, "principal-key/"+target) {
				if record, ok := credentials[target]; !ok || hasActiveKey(record) {
					action = "access key"
				}
			}
		case "AttachUserPolicy", "AttachRolePolicy":
			if change.Fields["policy"] == administratorAccess && roleUse[target].Attributes[model.AttrAdmin] != "no" {
				action = "administrator"
			}
		case "PutUserPolicy", "PutRolePolicy":
			// The touched principal's inline policy is read after the
			// event (the role use unit); only its verdict is kept.
			if record, ok := inline[change.ID]; ok && record.Attributes[model.AttrAdmin] == "yes" {
				action = "administrator"
			}
		}
		if action == "" {
			continue
		}
		if !strings.HasPrefix(target, "arn:") && !strings.HasPrefix(target, "principal-key/") {
			target = "principal-key/" + target
		}
		if held, ok := byPrincipal[target]; !ok || change.Time.After(held.change.Time) {
			byPrincipal[target] = found{action: action, change: change, display: display}
		}
	}
	targets := make([]string, 0, len(byPrincipal))
	for target := range byPrincipal {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	words := map[string]string{"console password": "was given a console password", "access key": "was given an access key",
		"administrator": "was given administrator rights"}
	var out []issues.Finding
	for _, target := range targets {
		item := byPrincipal[target]
		out = append(out, issues.Finding{
			Owner: target, Region: model.GlobalRegion, Severity: issues.SeverityHigh,
			Title: resourceName(item.display) + " " + words[item.action] + " by " + actedBy(item.change),
			Evidence: []issues.Evidence{{Text: item.change.Summary + " by " + actedBy(item.change) + " at " + item.change.Time.UTC().Format(time.RFC3339),
				Status: issues.EvidenceProven, Source: inputCloudTrail}},
			Since: item.change.Time,
			Steps: []issues.Step{{Text: "Check with whoever made the change; if it was not meant, remove the " + item.action +
				" and look for other changes by the same principal"}},
			Material: issues.Material{"principal": target, "action": item.action},
		})
	}
	return out
}

// inlineAdminKind is the AttrKind of the record that keeps the admin
// verdict of an inline policy a person changed.
const inlineAdminKind = "inline-admin"

// changeTarget is the principal a change acts on: its ARN, or, when the
// feed masked it, "principal-key/<key>" (never the email); display is
// what a title shows.
func changeTarget(change model.Change) (target, display string) {
	if len(change.Resources) > 0 {
		return change.Resources[0], change.Resources[0]
	}
	if len(change.MaskedKeys) > 0 && len(change.Unresolved) > 0 {
		return "principal-key/" + change.MaskedKeys[0], change.Unresolved[0]
	}
	return "", ""
}

// actsOnItself reports a user changing its own password or keys.
func actsOnItself(change model.Change, target string) bool {
	if change.Actor.Key == "" {
		// A masked actor without a key is matched to nobody.
		return change.Actor.PrincipalARN != "" && !strings.Contains(change.Actor.PrincipalARN, changes.MaskedEmail) && change.Actor.PrincipalARN == target
	}
	return change.Actor.Key == model.PrincipalKey(target) || "principal-key/"+change.Actor.Key == target
}

func hasActiveKey(record model.Resource) bool {
	for _, key := range model.DecodeAccessKeys(record.Attributes[model.AttrAccessKeys]) {
		if key.Active {
			return true
		}
	}
	return false
}

// ---- Rule: key scheduled for deletion ----

type keyPendingDeletion struct{}

func (keyPendingDeletion) ID() string             { return "kms-key-pending-deletion" }
func (keyPendingDeletion) Kind() issues.Kind      { return issues.KindReliability }
func (keyPendingDeletion) Inputs() []issues.Input { return []issues.Input{{Service: inputKMS}} }

// Evaluate raises an issue on each customer managed KMS key pending
// deletion: high, critical when a volume, bucket or database read in the
// account is encrypted with it. AWS managed keys are never raised; a key
// cancelled (enabled or disabled) or gone resolves.
func (keyPendingDeletion) Evaluate(view issues.View) []issues.Finding {
	users := map[string][]string{}
	for _, record := range view.Resources() {
		if key := record.Attributes[model.AttrKMSKey]; key != "" {
			users[key] = append(users[key], record.Name)
		}
		// The volumes in use the key's Region read for it when it went
		// pending deletion.
		if record.Service == inputKMS && record.Type == "key" && record.Attributes[model.AttrInUseBy] != "" {
			for _, volume := range strings.Split(record.Attributes[model.AttrInUseBy], ",") {
				if !slices.Contains(users[record.ARN], volume) {
					users[record.ARN] = append(users[record.ARN], volume)
				}
			}
		}
	}
	changes := view.Changes()
	var out []issues.Finding
	for _, key := range view.Resources() {
		if key.Service != inputKMS || key.Type != "key" || key.Attributes[model.AttrKeyManager] != "CUSTOMER" ||
			key.Attributes[model.AttrKeyState] != "PendingDeletion" {
			continue
		}
		evidence := []issues.Evidence{{Text: "Key " + key.Name + " is pending deletion", Status: issues.EvidenceProven, Source: inputKMS}}
		severity := issues.SeverityHigh
		inUse := len(users[key.ARN]) > 0
		if inUse {
			severity = issues.SeverityCritical
			sort.Strings(users[key.ARN])
			evidence = append(evidence, issues.Evidence{Text: "It encrypts " + strings.Join(users[key.ARN], ", ") + ": once deleted, their data cannot be read",
				Status: issues.EvidenceProven, Source: inputKMS})
		}
		if slices.Contains(model.NotReadOperations(key), "DescribeVolumes") {
			// The Region has more volumes than were read: the rest may use
			// the key too, so this never reads as "not in use".
			evidence = append(evidence, issues.Evidence{Text: "In use: unknown beyond " + groupedCount(model.MaxKeyVolumesRead) + " volumes in " + key.Region,
				Status: issues.EvidenceNotRead, Source: inputKMS})
		}
		var since time.Time
		if event, ok := latest(changes, []string{"ScheduleKeyDeletion"}, key.ARN); ok {
			since = event.Time
			evidence = append(evidence, issues.Evidence{Text: "Scheduled by " + actedBy(event) + " at " + event.Time.UTC().Format(time.RFC3339),
				Status: issues.EvidenceProven, Source: inputCloudTrail})
		}
		out = append(out, issues.Finding{
			Owner: key.ARN, Region: key.Region, Severity: severity, Title: "KMS key " + key.Name + " is scheduled for deletion", Evidence: evidence, Since: since,
			Steps: []issues.Step{issues.CommandStep("If the key is still needed, cancel its deletion", "KMS › Customer managed keys › "+key.Name+" › Key actions",
				"aws kms cancel-key-deletion --key-id {} --region {}", key.ARN, key.Region)},
			// In use is not material: coming into use raises the issue to
			// critical, which reopens a rejected one; attach and detach
			// churn below that changes nothing.
			Material: issues.Material{"state": "pending_deletion"},
		})
	}
	return out
}

// roleByName names an IAM role by its account and name, without its path:
// the identity Versus reads with names its role without the path the
// trail's events carry. Any other principal keeps its ARN.
func roleByName(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[2] != "iam" || !strings.HasPrefix(parts[5], "role/") {
		return arn
	}
	return parts[4] + ":role/" + parts[5][strings.LastIndex(parts[5], "/")+1:]
}

// groupedCount writes a count with thousands separators: 2000 is "2,000".
func groupedCount(count int) string {
	digits := strconv.Itoa(count)
	for index := len(digits) - 3; index > 0; index -= 3 {
		digits = digits[:index] + "," + digits[index:]
	}
	return digits
}

// ---- Rule: probing ----

type probing struct{}

func (probing) ID() string             { return "probing" }
func (probing) Kind() issues.Kind      { return issues.KindSecurity }
func (probing) Inputs() []issues.Input { return []issues.Input{{Service: inputCloudTrail}} }

// ReadsLabels: a principal from an account nobody labelled ranks higher.
func (probing) ReadsLabels() bool { return true }

// CountsFailures: a capped read of denied attempts is assessed in part.
func (probing) CountsFailures() bool { return true }

// Probing thresholds: a burst is probeCalls denied write calls across
// probeNames API names within probeWindow, from one principal, in the last
// probeKeep.
const (
	probeCalls  = snapshot.DeniedBurstCalls
	probeNames  = snapshot.DeniedBurstAPIs
	probeWindow = snapshot.DeniedBurstWindow
	probeKeep   = 24 * time.Hour
)

// deniedCall reports an error code AWS answers a call the caller may not
// make with.
func deniedCall(code string) bool { return storage.AWSDeniedErrorCode(code) }

// Evaluate raises an issue on each principal with a burst of denied write
// calls whose last call is within the last day: medium, high when the
// principal belongs to an account nobody labelled. Calls group by the
// principal's key, so two email-named users never merge. Versus's own
// reader (its role, or the identity it reads with) and AWS acting for
// itself are never raised. The band is the burst's peak; the issue
// resolves a day after the burst's last call.
//
// A burst is a window of one hour, [t, t+1h), holding at least probeCalls
// denied write calls to at least probeNames APIs; the issue reports the
// qualifying window with the most calls (snapshot.BestDeniedWindow). The
// feed keeps only the first few failed attempts (its keep) per caller,
// error, API and hour as rows, and counts every one per minute: a caller's
// calls in a minute are its count, or with none its rows. The count is a
// lower bound, said "at least", when the rows were capped to the newest,
// the callers or the caller's minutes were capped, the feed skipped a
// stretch, or the rows were thinned in an hour no count holds in full; the
// thresholds judge that lower bound.
func (probing) Evaluate(view issues.View) []issues.Finding {
	if !view.ChangesRead() {
		return nil
	}
	capped := view.FailedChangesCapped()
	reader := ""
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Attributes[model.AttrKind] == readerKind {
			reader = record.Attributes[model.AttrSubject]
		}
	}
	readerKey := model.PrincipalKey(reader)
	readerRole := roleByName(reader)
	skip := func(principal, key string, class model.ActorClass, at time.Time) bool {
		return key == "" || class == model.ActorAWSService ||
			(reader != "" && (principal == reader || (readerKey != "" && key == readerKey) || roleByName(principal) == readerRole)) ||
			view.AsOf().Sub(at) > probeKeep+probeWindow
	}
	byPrincipal := map[string]*deniedCalls{}
	callsOf := func(key, principal string) *deniedCalls {
		if byPrincipal[key] == nil {
			byPrincipal[key] = &deniedCalls{principal: principal, rows: map[minuteCell]int64{}, counts: map[minuteCell]int64{},
				groups: map[snapshot.ThinnedGroup]bool{}}
		}
		return byPrincipal[key]
	}
	for _, change := range view.Changes() {
		principal := change.Actor.PrincipalARN
		key := change.Actor.Key
		if key == "" && !strings.Contains(principal, changes.MaskedEmail) {
			// Only an unmasked principal is keyed here, by its ARN when no
			// secret is loaded; a masked actor with no key is skipped, as
			// its masked ARN names more than one person.
			if key = model.PrincipalKey(principal); key == "" {
				key = principal
			}
		}
		if !deniedCall(change.ErrorCode) || skip(principal, key, change.Actor.Class, change.Time) {
			continue
		}
		calls := callsOf(key, principal)
		calls.principal = principal
		calls.rowPoints = append(calls.rowPoints, snapshot.DeniedPoint{At: change.Time, API: change.EventName, Calls: 1})
		calls.rows[minuteCell{change.EventName, change.Time.UTC().Truncate(time.Minute)}]++
		calls.seen(change.Time)
		calls.groups[snapshot.ThinnedGroupOf(change)] = true
	}
	counts, countsComplete := view.DeniedCounts()
	// Groups the feed thinned past their keep that no count holds in full:
	// a masked caller counted with no keyed hash shares its count, so its
	// calls past the keep are never known.
	uncounted := snapshot.UncountedGroups(view.Changes(), counts, countsComplete, view.FailureKeep())
	skipped := view.FailedChangesSkipped()
	// The per-minute counts of each caller that could make a burst, read
	// per caller so no other caller's calls push it out.
	minutes, callersComplete, minutesCapped := view.DeniedMinutes()
	for _, minute := range minutes {
		// A masked principal names more than one person: its counts are a
		// caller's own only under its keyed hash; with none they cannot be
		// told apart, so only its rows count.
		masked := strings.Contains(minute.Principal, changes.MaskedEmail)
		if masked && minute.Key == "" {
			continue
		}
		key := minute.Key
		if !masked {
			if key = model.PrincipalKey(minute.Principal); key == "" {
				key = minute.Principal
			}
		}
		if skip(minute.Principal, key, minute.ActorClass, minute.Minute) {
			continue
		}
		calls := callsOf(key, minute.Principal)
		calls.counts[minuteCell{minute.EventName, minute.Minute.UTC()}] += minute.Calls
		calls.minutesCapped = calls.minutesCapped || minutesCapped[snapshot.DeniedCallerID{Principal: minute.Principal, Key: minute.Key}]
		calls.seen(minute.Minute)
	}
	// A caller whose minutes were capped, perhaps to none once the read's
	// budget was spent, is a lower bound from its rows alone.
	for id := range minutesCapped {
		key := id.Key
		if !strings.Contains(id.Principal, changes.MaskedEmail) {
			if key = model.PrincipalKey(id.Principal); key == "" {
				key = id.Principal
			}
		}
		if calls := byPrincipal[key]; calls != nil {
			calls.minutesCapped = true
		}
	}
	keys := make([]string, 0, len(byPrincipal))
	for key := range byPrincipal {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []issues.Finding
	for _, key := range keys {
		calls := byPrincipal[key]
		thinned := false
		for group := range calls.groups {
			thinned = thinned || uncounted[group]
		}
		window, ok := snapshot.BestDeniedWindow(calls.points(), probeCalls, probeNames, view.AsOf().Add(-probeKeep))
		if !ok {
			continue
		}
		burst, names := window.Calls, window.APIs
		principal := calls.principal
		owner := principal
		if strings.Contains(principal, changes.MaskedEmail) {
			owner = "principal-key/" + key
		}
		severity := issues.SeverityMedium
		account := accountOf(principal)
		unknown := false
		if account != "" && account != view.Account() {
			if label, _ := view.AccountLabel(account); label.Label == graph.LabelUnknown {
				severity, unknown = issues.SeverityHigh, true
			}
		}
		count := groupedCount(int(burst))
		if capped || thinned || skipped || !callersComplete || calls.minutesCapped {
			count = "At least " + count
		}
		evidence := []issues.Evidence{{Text: count + " denied write calls within an hour across " + strconv.Itoa(len(names)) + " APIs: " +
			strings.Join(names[:min(len(names), 10)], ", "), Status: issues.EvidenceProven, Source: inputCloudTrail}}
		if capped {
			evidence = append(evidence, issues.Evidence{Text: "Only the newest " + groupedCount(snapshot.RuleFailureCap) + " denied calls of the last " +
				strconv.Itoa(int(snapshot.RuleFailureWindow/time.Hour)) + " hours were read; older ones are not counted",
				Status: issues.EvidenceNotRead, Source: inputCloudTrail})
		}
		if thinned {
			keep := view.FailureKeep()
			if keep <= 0 {
				keep = storage.DefaultAWSChangeFailureKeep
			}
			evidence = append(evidence, issues.Evidence{Text: "The change feed keeps " + strconv.Itoa(keep) +
				" denied calls per caller, API, error and hour and holds no count for the rest of some hours; those are not counted",
				Status: issues.EvidenceNotRead, Source: inputCloudTrail})
		}
		if !callersComplete {
			evidence = append(evidence, issues.Evidence{Text: "Not every caller's denied calls were read (at most " + groupedCount(snapshot.RuleDeniedCallerCap) +
				" callers, the busiest first); calls of the others are not counted", Status: issues.EvidenceNotRead, Source: inputCloudTrail})
		}
		if calls.minutesCapped {
			evidence = append(evidence, issues.Evidence{Text: "Only this caller's newest " + groupedCount(snapshot.RuleDeniedMinuteCap) +
				" counted minutes per API were read; older ones are not counted", Status: issues.EvidenceNotRead, Source: inputCloudTrail})
		}
		if skipped {
			evidence = append(evidence, issues.Evidence{Text: "The change feed skipped a stretch of the last " +
				strconv.Itoa(int(snapshot.RuleFailureWindow/time.Hour)) + " hours; calls in it are not counted",
				Status: issues.EvidenceNotRead, Source: inputCloudTrail})
		}
		if unknown {
			evidence = append(evidence, issues.Evidence{Text: "The caller belongs to unknown account " + account, Status: issues.EvidenceProven, Source: inputCloudTrail})
		}
		out = append(out, issues.Finding{
			Owner: owner, Region: model.GlobalRegion, Severity: severity, Title: resourceName(principal) + " made a burst of denied calls",
			Evidence: evidence, Since: calls.first,
			Steps:    []issues.Step{{Text: "Find out who uses this principal and why it tries calls it may not make; revoke its credentials if no one does"}},
			Material: issues.Material{"principal": owner, "band": countBand(int(burst))},
		})
	}
	return out
}

// HoldBound keeps, on a partial read of denied attempts, the stored band
// when it is higher than the one read: the count read is a lower bound,
// so a lower band is no drop. A higher band stands.
func (probing) HoldBound(finding issues.Finding, storedDigest string) (issues.Finding, bool) {
	low, _, _ := strings.Cut(finding.Material["band"], "-")
	current, err := strconv.Atoi(low)
	if err != nil {
		return finding, false
	}
	for bit := 0; bit < 62; bit++ {
		band := 1 << bit
		if band <= current {
			continue
		}
		material := maps.Clone(finding.Material)
		material["band"] = countBand(band)
		if material.Digest() == storedDigest {
			finding.Material = material
			return finding, true
		}
	}
	return finding, false
}

// minuteCell is one principal's denied calls to one API in one minute.
type minuteCell struct {
	api    string
	minute time.Time
}

// deniedCalls is one principal's denied calls: its rows, one point each,
// and the feed's per-minute counts.
type deniedCalls struct {
	principal string
	rowPoints []snapshot.DeniedPoint
	rows      map[minuteCell]int64
	counts    map[minuteCell]int64
	first     time.Time
	// groups are the thinning groups its rows belong to.
	groups map[snapshot.ThinnedGroup]bool
	// minutesCapped is set when the store capped this caller's counted
	// minutes.
	minutesCapped bool
}

func (calls *deniedCalls) seen(at time.Time) {
	if calls.first.IsZero() || at.Before(calls.first) {
		calls.first = at
	}
}

// points is the principal's calls as the window judges them: a counted
// minute per API at the minute's start (a count holds every call of its
// minute, rows included, so a call is never counted twice), and each row
// at its own time where no count holds its minute.
func (calls *deniedCalls) points() []snapshot.DeniedPoint {
	out := make([]snapshot.DeniedPoint, 0, len(calls.counts)+len(calls.rowPoints))
	for cell, number := range calls.counts {
		out = append(out, snapshot.DeniedPoint{At: cell.minute, API: cell.api, Calls: max(number, calls.rows[cell])})
	}
	for _, point := range calls.rowPoints {
		if _, counted := calls.counts[minuteCell{point.API, point.At.UTC().Truncate(time.Minute)}]; !counted {
			out = append(out, point)
		}
	}
	return out
}

// trustChangedBy is the unknown-account trust rule whose issues also say
// when a person (or a caller nobody can name) changed the trust policy of
// one of their roles: "Changed by …", one severity step up while the event
// is in the feed. It never opens an issue of its own: with no trust issue
// for the role, the change raises nothing.
type trustChangedBy struct{ unknownAccountTrust }

func (rule trustChangedBy) Evaluate(view issues.View) []issues.Finding {
	out := rule.unknownAccountTrust.Evaluate(view)
	if !view.ChangesRead() {
		// The stored issue keeps the raise an unread feed cannot show; a
		// capped read raises from the newest events it holds.
		return out
	}
	for index := range out {
		roles := strings.Split(out[index].Material["roles"], ",")
		var found model.Change
		ok := false
		for _, change := range view.Changes() {
			if change.EventName != "UpdateAssumeRolePolicy" || change.ErrorCode != "" || !byPersonOrUnknown(change) || !touchesAny(change, roles) {
				continue
			}
			if !ok || change.Time.After(found.Time) {
				found, ok = change, true
			}
		}
		if !ok {
			continue
		}
		out[index].Evidence = append(out[index].Evidence, issues.Evidence{Text: "Trust changed by " + actedBy(found) + " at " +
			found.Time.UTC().Format(time.RFC3339) + " (" + found.Summary + ")", Status: issues.EvidenceProven, Source: inputCloudTrail, AsOf: found.Time.UTC(), Raise: true})
		out[index].Severity = oneStepUp(out[index].Severity)
	}
	return out
}

// arnRegionOr is the Region field of an ARN, or fallback when it has none.
func arnRegionOr(arn, fallback string) string {
	if parts := strings.SplitN(arn, ":", 6); len(parts) == 6 && parts[3] != "" {
		return parts[3]
	}
	return fallback
}
