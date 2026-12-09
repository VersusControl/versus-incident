package rules

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The identity family: credentials and trusts someone could use against
// the account today. Each finding is judged from AWS's own records: the
// IAM credential report (as of the time IAM generated it), a role's trust
// policy and its last use. A user, root or role is the owner, never a key:
// a key that is rotated changes the issue's material, not its identity.
func identityRules() []issues.Rule {
	return []issues.Rule{oldKeyInUse{}, rootUse{}, consoleWithoutMFA{}, trustChangedBy{}, ciTrustUnpinned{}}
}

// Unit services the identity rules read.
const (
	inputCredentialReport = "credential-report"
	inputIAM              = "iam"
	inputRoleUse          = "role-use"
)

// Identity windows.
const (
	oneDay = 24 * time.Hour
	// keyOldAfter is the age past which an active key in use is an
	// issue.
	keyOldAfter = 365 * oneDay
	// keyInUseWithin is how recent a key's last use makes it in use; a key
	// unused for keyIdleAfter only counts toward hygiene.
	keyInUseWithin = 30 * oneDay
	keyIdleAfter   = 90 * oneDay
	// rootKeyUsedWithin, rootSignInWithin and consoleUsedWithin are how
	// recent a root key's use, a root sign-in and a console user's sign-in
	// must be to count.
	rootKeyUsedWithin = 90 * oneDay
	rootSignInWithin  = 30 * oneDay
	consoleUsedWithin = 90 * oneDay
	// roleUsedWithin is how recent a role's last use makes it used.
	roleUsedWithin = 90 * oneDay
)

// credential is one identity's row of the credential report.
type credential struct {
	record  model.Resource
	subject string
	root    bool
	asOf    time.Time
}

// credentialRows lists the credential report's records, each with the time
// IAM generated the report (the view's as-of time when it is not known).
func credentialRows(view issues.View) []credential {
	var out []credential
	for _, record := range view.Resources() {
		kind := record.Attributes[model.AttrKind]
		if record.Type != model.SettingType || record.Service != inputCredentialReport || kind != "root" && kind != "user" {
			// The record of the last request to generate a report.
			continue
		}
		asOf := checkedAt(record)
		if asOf.IsZero() {
			asOf = view.AsOf()
		}
		out = append(out, credential{record: record, subject: record.Attributes[model.AttrSubject],
			root: record.Attributes[model.AttrKind] == "root", asOf: asOf})
	}
	sort.Slice(out, func(left, right int) bool { return out[left].subject < out[right].subject })
	return out
}

// reportEvidence says when the report was generated, and that it is not
// refreshed when the reader may not ask for a new one.
func (cred credential) reportEvidence() []issues.Evidence {
	out := []issues.Evidence{{Text: "From the IAM credential report generated " + cred.asOf.Format("2006-01-02 15:04 UTC"),
		Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf}}
	switch cred.record.Attributes[model.AttrRefresh] {
	case "denied":
		out = append(out, issues.Evidence{Text: "The report is not refreshed: the reader may not generate a new one",
			Status: issues.EvidenceAssumed, Reason: "add iam:GenerateCredentialReport to keep it current", Source: inputCredentialReport})
	case "off":
		out = append(out, issues.Evidence{Text: "The report is not refreshed: the optional data setting for the credential report is off",
			Status: issues.EvidenceAssumed, Reason: "turn on optional data credential report (with iam:GenerateCredentialReport), or run aws iam generate-credential-report",
			Source: inputCredentialReport})
	}
	return out
}

func (cred credential) keys() []model.AccessKey {
	return model.DecodeAccessKeys(cred.record.Attributes[model.AttrAccessKeys])
}

// passwordUsed is when the identity last signed in with its password; zero
// when never, or IAM does not know.
func (cred credential) passwordUsed() time.Time {
	at, err := time.Parse(time.RFC3339, cred.record.Attributes[model.AttrPasswordUsed])
	if err != nil {
		return time.Time{}
	}
	return at.UTC()
}

// within reports whether at is set and no more than window before asOf.
func within(at, asOf time.Time, window time.Duration) bool {
	return !at.IsZero() && asOf.Sub(at) <= window
}

func date(at time.Time) string { return at.UTC().Format("2006-01-02") }

// daysBefore says how long before asOf at was, in days.
func daysBefore(at, asOf time.Time) string {
	days := int(asOf.Sub(at) / oneDay)
	switch {
	case days <= 0:
		return "the same day"
	case days == 1:
		return "1 day earlier"
	}
	return strconv.Itoa(days) + " days earlier"
}

// ---- access key over a year old and in use ----

type oldKeyInUse struct{}

func (oldKeyInUse) ID() string        { return "access-key-old-in-use" }
func (oldKeyInUse) Kind() issues.Kind { return issues.KindSecurity }
func (oldKeyInUse) Inputs() []issues.Input {
	return []issues.Input{{Service: inputCredentialReport}}
}

// Evaluate finds IAM users with an active access key more than a year old
// that was used in the last 30 days: high, one issue per user listing its
// keys. An old key unused for 90 days or more is only counted (the
// hygiene count of its user's issue); an inactive key is not an issue.
// Material is the set of the user's active keys older than a year (slot
// and creation date: a rotated key is a new key), whether or not each was
// used lately; recent use only decides whether the issue exists, and it
// and the keys' ages are volatile.
func (oldKeyInUse) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, cred := range credentialRows(view) {
		if cred.root {
			continue
		}
		var used []model.AccessKey
		var oldKeys []string
		idle := 0
		for _, key := range cred.keys() {
			if !key.Active || cred.asOf.Sub(key.Created) <= keyOldAfter {
				continue
			}
			oldKeys = append(oldKeys, strconv.Itoa(key.Slot)+"@"+date(key.Created))
			switch {
			case within(key.LastUsed, cred.asOf, keyInUseWithin):
				used = append(used, key)
			case key.LastUsed.IsZero() || cred.asOf.Sub(key.LastUsed) >= keyIdleAfter:
				idle++
			}
		}
		if len(used) == 0 {
			continue
		}
		name := cred.record.Name
		evidence := cred.reportEvidence()
		years := 0
		for _, key := range used {
			age := int(cred.asOf.Sub(key.Created) / (365 * oneDay))
			years = max(years, age)
			evidence = append(evidence, issues.Evidence{
				Text: "Access key " + strconv.Itoa(key.Slot) + " was created " + date(key.Created) + " (" + plural(age, "year") + " old) and last used " +
					date(key.LastUsed) + ", " + daysBefore(key.LastUsed, cred.asOf),
				Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf})
		}
		title := "Access key of user " + name + " is over " + plural(years, "year") + " old and still in use"
		if len(used) > 1 {
			title = strconv.Itoa(len(used)) + " access keys of user " + name + " are over a year old and still in use"
		}
		out = append(out, issues.Finding{
			Owner: cred.subject, Severity: issues.SeverityHigh, Title: title, Evidence: evidence,
			Steps: []issues.Step{
				issues.CommandStep("Create a new access key and move what uses the old one to it", "IAM › Users › "+name+" › Security credentials › Access keys",
					"aws iam create-access-key --user-name {}", name),
				issues.CommandStep("Find the old key's ID, then deactivate it and delete it once nothing fails", "IAM › Users › "+name+" › Security credentials › Access keys",
					"aws iam list-access-keys --user-name {}", name),
			},
			Material:     issues.Material{"keys": strings.Join(oldKeys, ",")},
			HygieneCount: idle,
		})
	}
	return out
}

func plural(count int, noun string) string {
	if count == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(count) + " " + noun + "s"
}

// ---- root access key or recent root use ----

type rootUse struct{}

func (rootUse) ID() string             { return "root-access-key-or-use" }
func (rootUse) Kind() issues.Kind      { return issues.KindSecurity }
func (rootUse) Inputs() []issues.Input { return []issues.Input{{Service: inputCredentialReport}} }

// Evaluate finds a root user with an active access key, or that signed in
// recently: an active key used in the last 90 days is critical, an active
// key never or long unused is high, and a root password sign-in in the
// last 30 days is medium. No root key and no sign-in in 30 days is not an
// issue. Material is the class; the last-use times are volatile.
func (rootUse) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, cred := range credentialRows(view) {
		if !cred.root {
			continue
		}
		evidence := cred.reportEvidence()
		class := ""
		severity := issues.SeverityMedium
		for _, key := range cred.keys() {
			if !key.Active {
				continue
			}
			text := "Root access key " + strconv.Itoa(key.Slot) + " is active, created " + date(key.Created) + ", never used"
			if !key.LastUsed.IsZero() {
				text = "Root access key " + strconv.Itoa(key.Slot) + " is active, created " + date(key.Created) + ", last used " + date(key.LastUsed)
			}
			evidence = append(evidence, issues.Evidence{Text: text, Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf})
			switch {
			case within(key.LastUsed, cred.asOf, rootKeyUsedWithin):
				class, severity = "key used", issues.SeverityCritical
			case class == "":
				class, severity = "key unused", issues.SeverityHigh
			}
		}
		if used := cred.passwordUsed(); within(used, cred.asOf, rootSignInWithin) {
			evidence = append(evidence, issues.Evidence{Text: "The root user signed in with its password " + date(used),
				Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf})
			if class == "" {
				class = "signed in"
			}
		}
		if class == "" {
			continue
		}
		mfa := "The root user has an MFA device"
		if cred.record.Attributes[model.AttrMFA] != "yes" {
			mfa = "The root user has no MFA device"
		}
		evidence = append(evidence, issues.Evidence{Text: mfa, Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf})
		title := map[string]string{
			"key used":   "The root user has an access key that was used in the last 90 days",
			"key unused": "The root user has an active access key",
			"signed in":  "The root user signed in in the last 30 days",
		}[class]
		steps := []issues.Step{{Text: "Sign in as the root user and delete its access keys; use an IAM role for the work they did",
			Console: "Account menu › Security credentials › Access keys"}}
		if class == "signed in" {
			steps = []issues.Step{{Text: "Confirm who signed in as root and why; keep root for the tasks only root can do, with MFA",
				Console: "CloudTrail › Event history (filter: User name = root)"}}
		}
		out = append(out, issues.Finding{Owner: cred.subject, Severity: severity, Title: title, Evidence: evidence, Steps: steps,
			Material: issues.Material{"class": class}})
	}
	return out
}

// ---- console user without MFA who signed in ----

type consoleWithoutMFA struct{}

func (consoleWithoutMFA) ID() string        { return "console-user-without-mfa" }
func (consoleWithoutMFA) Kind() issues.Kind { return issues.KindSecurity }
func (consoleWithoutMFA) Inputs() []issues.Input {
	return []issues.Input{{Service: inputCredentialReport}}
}

// Evaluate finds IAM users with a console password and no MFA device who
// signed in with it in the last 90 days: high. A user who never signed in,
// or who has no password (an API-only user), is not an issue. Material is
// the user, by its ARN and creation time: a user deleted and created again
// under the same name is another user.
func (consoleWithoutMFA) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, cred := range credentialRows(view) {
		attributes := cred.record.Attributes
		if cred.root || attributes[model.AttrPassword] != "yes" || attributes[model.AttrMFA] == "yes" {
			continue
		}
		used := cred.passwordUsed()
		if !within(used, cred.asOf, consoleUsedWithin) {
			continue
		}
		name := cred.record.Name
		evidence := append(cred.reportEvidence(),
			issues.Evidence{Text: "User " + name + " has a console password and no MFA device", Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf},
			issues.Evidence{Text: "It last signed in " + date(used) + ", " + daysBefore(used, cred.asOf), Status: issues.EvidenceProven, Source: inputCredentialReport, AsOf: cred.asOf})
		out = append(out, issues.Finding{
			Owner: cred.subject, Severity: issues.SeverityHigh, Title: "Console user " + name + " signs in without MFA", Evidence: evidence,
			Steps: []issues.Step{{Text: "Assign an MFA device to the user, or move the person to your identity provider and remove the password",
				Console: "IAM › Users › " + name + " › Security credentials › Multi-factor authentication"}},
			Material: issues.Material{"user": cred.subject, "created": cred.record.Attributes[model.AttrCreatedAt]},
		})
	}
	return out
}

// ---- role that trusts an unknown account ----

type unknownAccountTrust struct{}

func (unknownAccountTrust) ID() string        { return "role-trusts-unknown-account" }
func (unknownAccountTrust) Kind() issues.Kind { return issues.KindSecurity }
func (unknownAccountTrust) Inputs() []issues.Input {
	return []issues.Input{{Service: inputIAM}, {Service: inputRoleUse}}
}

// ReadsLabels: without the account labels the rule is not assessed, so a
// failed label read neither opens nor resolves a trust issue.
func (unknownAccountTrust) ReadsLabels() bool { return true }

// anyAccount stands for a trust that lets in every AWS account.
const anyAccount = "any AWS account"

// maxTrustCommandSteps is how many roles get their own command step on a
// trust issue; the rest are named in its evidence.
const maxTrustCommandSteps = 5

// accountTrust is one unknown account a role lets in, with the principals
// of the role's trust policy that name it.
type accountTrust struct {
	account    string
	principals []string
	// unjudged is set when a condition on the principal, in a form not
	// judged here, may narrow the trust: it is not fully proven.
	unjudged bool
}

// trustingRole is one role that lets an unknown account in.
type trustingRole struct {
	role       model.Resource
	principals []string
	unjudged   bool
}

// Evaluate finds the accounts the topology labels unknown (or every
// account) that roles of the reading account let in: one finding per
// unknown account, listing the roles that trust it. The worst role ranks
// it: an administrator (AdministratorAccess attached, or an attached or
// inline policy allowing every action on every resource) used in the last
// 90 days is high; one of the two is medium; neither is low. An account that
// is connected, the organization's management account, or labelled known
// by a user or as an AWS service is not unknown, nor is a trust on a whole
// organization, an AWS service, an identity provider, a deleted principal
// or the account itself. Without the account labels nothing is judged (the
// rule is not assessed). A role whose policies could not all be read is
// not counted an administrator unless one that was read proves it, and its
// evidence says which permission to add. Material is the unknown account, the set of roles that trust it and
// whether any of them is an administrator; when a role was last used stays
// out of it.
func (unknownAccountTrust) Evaluate(view issues.View) []issues.Finding {
	if _, ok := view.AccountLabel(view.Account()); !ok {
		return nil
	}
	use := map[string]model.Resource{}
	for _, record := range view.Resources() {
		if record.Type == model.SettingType && record.Service == inputRoleUse {
			use[record.Attributes[model.AttrSubject]] = record
		}
	}
	byAccount := map[string][]trustingRole{}
	for _, role := range view.Resources() {
		if role.Service != inputIAM || role.Type != "role" {
			continue
		}
		for _, trust := range unknownTrusts(view, role) {
			byAccount[trust.account] = append(byAccount[trust.account], trustingRole{role: role, principals: trust.principals, unjudged: trust.unjudged})
		}
	}
	accounts := make([]string, 0, len(byAccount))
	for account := range byAccount {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	out := make([]issues.Finding, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, trustFinding(view, account, byAccount[account], use))
	}
	return out
}

// trustFinding is the finding on one unknown account and the roles that
// let it in.
func trustFinding(view issues.View, account string, roles []trustingRole, use map[string]model.Resource) issues.Finding {
	sort.Slice(roles, func(left, right int) bool { return roles[left].role.ARN < roles[right].role.ARN })
	severity := issues.SeverityLow
	anyAdmin := false
	var evidence []issues.Evidence
	if account != anyAccount {
		evidence = append(evidence, issues.Evidence{Text: "No connected or labelled account matches " + account, Status: issues.EvidenceProven, Source: inputIAM})
	}
	arns := make([]string, 0, len(roles))
	for _, trusting := range roles {
		role := trusting.role
		arns = append(arns, role.ARN)
		admin, used, standing := roleStanding(use[role.ARN], view.AsOf())
		anyAdmin = anyAdmin || admin
		rank := issues.SeverityLow
		switch {
		case admin && used:
			rank = issues.SeverityHigh
		case admin || used:
			rank = issues.SeverityMedium
		}
		if rank.Rank() > severity.Rank() {
			severity = rank
		}
		lets := issues.Evidence{Text: "Role " + role.Name + " lets in " + strings.Join(trusting.principals, ", "),
			Status: issues.EvidenceProven, Source: inputIAM}
		if trusting.unjudged {
			lets.Status, lets.Reason = issues.EvidenceAssumed, "a condition on who may assume it may narrow this; not fully proven"
		}
		evidence = append(evidence, lets)
		if external := externalIDFor(role, trusting.principals); len(external) > 0 {
			evidence = append(evidence, issues.Evidence{Text: "Role " + role.Name + ": ExternalId required for " + strings.Join(external, ", "),
				Status: issues.EvidenceProven, Source: inputIAM})
		}
		for _, fact := range standing {
			fact.Text = "Role " + role.Name + ": " + fact.Text
			evidence = append(evidence, fact)
		}
	}
	var title string
	switch {
	case len(roles) == 1 && account == anyAccount:
		title = "Role " + roles[0].role.Name + " trusts any AWS account"
	case len(roles) == 1:
		title = "Role " + roles[0].role.Name + " trusts unknown account " + account
	case account == anyAccount:
		title = strconv.Itoa(len(roles)) + " roles trust any AWS account"
	default:
		title = strconv.Itoa(len(roles)) + " roles trust unknown account " + account
	}
	var steps []issues.Step
	if account != anyAccount {
		steps = append(steps, issues.Step{Text: "If you know the account, label it in Versus (Settings › AWS › Accounts); the issue then resolves"})
	}
	for index, trusting := range roles {
		if index == maxTrustCommandSteps {
			steps = append(steps, issues.Step{Text: "Do the same for the other " + strconv.Itoa(len(roles)-index) + " roles named in the evidence"})
			break
		}
		name := trusting.role.Name
		steps = append(steps, issues.CommandStep("Otherwise remove the account from the trust policy of role "+name, "IAM › Roles › "+name+" › Trust relationships",
			"aws iam get-role --role-name {} --query Role.AssumeRolePolicyDocument", name))
	}
	return issues.Finding{
		Owner: account, Severity: severity, Title: title, Evidence: evidence, Steps: steps,
		Material: issues.Material{"account": account, "roles": strings.Join(arns, ","), "admin": strconv.FormatBool(anyAdmin)},
	}
}

// unknownTrusts lists the unknown accounts a role's trust lets in, sorted,
// each with the principals that name it.
func unknownTrusts(view issues.View, role model.Resource) []accountTrust {
	byAccount := map[string][]string{}
	// An open trust is unjudged only when every statement opening it is.
	anyProven, anyUnjudged := false, false
	for _, relation := range role.Relations {
		if relation.Type != model.RelationTrusts {
			continue
		}
		target := relation.Target
		if target == model.AnyPrincipal {
			byAccount[anyAccount] = appendOnce(byAccount[anyAccount], "any AWS account (*)")
			if relation.Access == model.AccessConditional {
				anyUnjudged = true
			} else {
				anyProven = true
			}
			continue
		}
		if strings.HasPrefix(target, model.OrgTargetPrefix) || strings.Contains(target, ":oidc-provider/") || strings.Contains(target, ":saml-provider/") {
			continue
		}
		account := accountOf(target)
		if account == "" || account == view.Account() {
			// A deleted principal's ID, a provider named by host, or the
			// account itself.
			continue
		}
		if label, _ := view.AccountLabel(account); label.Label != graph.LabelUnknown {
			continue
		}
		byAccount[account] = appendOnce(byAccount[account], target)
	}
	out := make([]accountTrust, 0, len(byAccount))
	for account, principals := range byAccount {
		sort.Strings(principals)
		out = append(out, accountTrust{account: account, principals: principals, unjudged: account == anyAccount && anyUnjudged && !anyProven})
	}
	sort.Slice(out, func(left, right int) bool { return out[left].account < out[right].account })
	return out
}

func appendOnce(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

// accountOf is the account a trust target names: a bare account ID, or
// the account of an ARN. "" for anything else.
func accountOf(target string) string {
	if accountPattern(target) {
		return target
	}
	if parts := strings.SplitN(target, ":", 6); len(parts) == 6 && parts[0] == "arn" && accountPattern(parts[4]) {
		return parts[4]
	}
	return ""
}

func accountPattern(value string) bool {
	if len(value) != 12 {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// externalIDFor lists the given principals whose trust requires an
// ExternalId. Only that it is required is known; its value is never kept.
func externalIDFor(role model.Resource, principals []string) []string {
	required := strings.Split(role.Attributes[model.AttrExternalIDFor], ",")
	var out []string
	for _, principal := range principals {
		if slices.Contains(required, principal) {
			out = append(out, principal)
		}
	}
	return out
}

// roleStanding reads a role's use record: whether it is an administrator,
// whether it was used in roleUsedWithin of asOf, and the evidence. A fact
// that was not read counts as no, marked assumed.
func roleStanding(record model.Resource, asOf time.Time) (admin, used bool, evidence []issues.Evidence) {
	notRead := issues.Evidence{Status: issues.EvidenceAssumed, Reason: "not read for this role", Source: inputRoleUse}
	switch record.Attributes[model.AttrAdmin] {
	case "yes":
		admin = true
		evidence = append(evidence, issues.Evidence{Text: "It is an administrator: AdministratorAccess or a policy allowing every action on every resource",
			Status: issues.EvidenceProven, Source: inputRoleUse})
	case "no":
		evidence = append(evidence, issues.Evidence{Text: "No attached or inline policy allows every action on every resource",
			Status: issues.EvidenceProven, Source: inputRoleUse})
	case "pending":
		// The last use was read first; the policies are read on a later
		// run with budget left. Nothing was refused.
		evidence = append(evidence, issues.Evidence{Text: "Whether it is an administrator is not known yet",
			Status: issues.EvidenceAssumed, Reason: "admin check pending, read on a later run", Source: inputRoleUse})
	default:
		unknown := notRead
		unknown.Text = "Whether it is an administrator is not known"
		if fix := adminFix(record); len(fix) > 0 {
			unknown.Reason = "not assessed, add " + strings.Join(fix, ", ")
		}
		evidence = append(evidence, unknown)
	}
	switch last := record.Attributes[model.AttrLastUsed]; {
	case last == "never":
		evidence = append(evidence, issues.Evidence{Text: "It was never used", Status: issues.EvidenceProven, Source: inputRoleUse, AsOf: checkedAt(record)})
	case last != "":
		at, err := time.Parse(time.RFC3339, last)
		if err != nil {
			break
		}
		used = within(at, asOf, roleUsedWithin)
		evidence = append(evidence, issues.Evidence{Text: "It was last used " + date(at), Status: issues.EvidenceProven, Source: inputRoleUse, AsOf: checkedAt(record)})
	default:
		notRead.Text = "When it was last used is not known"
		evidence = append(evidence, notRead)
	}
	return admin, used, evidence
}

// adminFix is the IAM actions that would let the admin verdict of a role
// be read: those of the policy reads its record names as not read.
func adminFix(record model.Resource) []string {
	var fix []string
	for _, operation := range strings.Split(record.Attributes[model.AttrNotRead], ",") {
		if operation == "" || operation == "GetRole" {
			continue
		}
		for _, action := range catalog.FixFor(inputRoleUse, operation) {
			if !slices.Contains(fix, action) {
				fix = append(fix, action)
			}
		}
	}
	sort.Strings(fix)
	return fix
}

// ---- CI role whose trust doesn't pin the repository ----

type ciTrustUnpinned struct{}

func (ciTrustUnpinned) ID() string             { return "ci-trust-unpinned" }
func (ciTrustUnpinned) Kind() issues.Kind      { return issues.KindSecurity }
func (ciTrustUnpinned) Inputs() []issues.Input { return []issues.Input{{Service: inputIAM}} }

// Notes counts the roles a CI system may assume through an OIDC provider
// the rule does not recognise: they are not judged, and the coverage says
// so.
func (ciTrustUnpinned) Notes(view issues.View) []string {
	count, never := 0, 0
	for _, role := range view.Resources() {
		if role.Service != inputIAM || role.Type != "role" {
			continue
		}
		if role.Attributes[model.AttrCIProvider] == "other" || role.Attributes[model.AttrCIUnrecognised] == "yes" {
			count++
		}
		if role.Attributes[model.AttrCIPinning] == "never matches" {
			never++
		}
	}
	var out []string
	switch count {
	case 0:
	case 1:
		out = append(out, "1 CI role uses an unrecognised OIDC provider and is not judged")
	default:
		out = append(out, strconv.Itoa(count)+" CI roles use an unrecognised OIDC provider and are not judged")
	}
	switch never {
	case 0:
	case 1:
		out = append(out, "1 CI role trusts a subject no token can match, so no repository can assume it")
	default:
		out = append(out, strconv.Itoa(never)+" CI roles trust a subject no token can match, so no repository can assume them")
	}
	return out
}

// ciProviders are the CI providers whose token subjects the rule reads.
// Any other OIDC provider is not judged.
var ciProviders = map[string]string{"github": "GitHub", "gitlab": "GitLab", "terraform": "Terraform Cloud"}

// Evaluate finds roles a CI provider (GitHub Actions, GitLab, Terraform
// Cloud) may assume through web identity whose trust doesn't pin one
// repository (or workspace): a wildcard over the repository part of the
// token's subject, or no subject condition at all (an audience alone pins
// nothing). High: any repository of the provider, or of the organization,
// can assume the role. Material is the provider and the unpinned form.
func (ciTrustUnpinned) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, role := range view.Resources() {
		if role.Service != inputIAM || role.Type != "role" {
			continue
		}
		provider, pinning := role.Attributes[model.AttrCIProvider], role.Attributes[model.AttrCIPinning]
		label, known := ciProviders[provider]
		if !known || pinning == "" || pinning == "pinned" || pinning == "never matches" {
			continue
		}
		subject := role.Attributes[model.AttrCISubject]
		title := "Role " + role.Name + " lets any " + label + " repository assume it"
		condition := "The trust has no condition on the token's subject; an audience condition alone pins nothing"
		if pinning == "repository wildcard" {
			title = "Role " + role.Name + " lets every " + label + " repository matching " + subject + " assume it"
			condition = "The trust's subject condition " + subject + " has a wildcard over the repository"
		}
		out = append(out, issues.Finding{
			Owner: role.ARN, Severity: issues.SeverityHigh, Title: title,
			Evidence: []issues.Evidence{
				{Text: "The role trusts " + label + " tokens through web identity", Status: issues.EvidenceProven, Source: inputIAM},
				{Text: condition, Status: issues.EvidenceProven, Source: inputIAM},
			},
			Steps: []issues.Step{issues.CommandStep("Pin the subject condition to one repository and a branch or environment, such as "+example(provider),
				"IAM › Roles › "+role.Name+" › Trust relationships",
				"aws iam get-role --role-name {} --query Role.AssumeRolePolicyDocument", role.Name)},
			Material: issues.Material{"provider": provider, "pinning": pinning},
		})
	}
	return out
}

func example(provider string) string {
	switch provider {
	case "gitlab":
		return "project_path:group/project:ref_type:branch:ref:main"
	case "terraform":
		return "organization:org:project:project:workspace:workspace:run_phase:apply"
	}
	return "repo:org/repository:environment:production"
}
