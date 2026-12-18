package collect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The identity units beside the role list: the account's IAM credential
// report (every user's password, MFA and access keys, and the root user's),
// and the last use and administrator policy of the roles another account
// may assume. The report's contents are kept as compact records and never
// logged.
const (
	serviceCredentialReport = "credential-report"
	serviceRoleUse          = "role-use"
)

// RoleUseInterval is how often the roles another account may assume are
// read for their last use and administrator policy. A role counts as used
// over 90 days, so a daily read is enough; a change to a role re-reads it
// sooner through the change feed.
const RoleUseInterval = 24 * time.Hour

// credentialReportMaxAge is how old a credential report may be before the
// reader asks IAM for a new one. IAM refreshes it no faster.
const credentialReportMaxAge = 4 * time.Hour

// Credential report generation. Asking IAM for a new report is optional
// (Options.GenerateCredentialReport) and is remembered in the unit's own
// stored state, so a restart or a second replica neither asks again nor
// retries a denial within the report's cadence.
const (
	// generateDeniedFor is how long a denied request to generate is not
	// asked again: one report cycle, so a permission granted since shows
	// within a cycle.
	generateDeniedFor = credentialReportMaxAge
	// recheckWithin is how long after a request to generate the report is
	// re-read every reportRecheck; past it, IAM is slow and the report
	// follows its normal cadence.
	recheckWithin = 30 * time.Minute
	// reportRecheck is how soon the report is read again after IAM was
	// asked for a new one, or said it is building one.
	reportRecheck = 5 * time.Minute
	// refreshDenied, refreshStarted and refreshOff are the AttrRefresh
	// answers: IAM denied the request, accepted it, or the setting that
	// lets the reader ask is off.
	refreshDenied  = "denied"
	refreshStarted = "started"
	refreshOff     = "off"
)

// requiredReportColumns are the credential report columns the identity
// rules read. A report without any of them is not read.
var requiredReportColumns = []string{
	"user", "arn", "user_creation_time", "password_enabled", "password_last_used", "mfa_active",
	"access_key_1_active", "access_key_1_last_rotated", "access_key_1_last_used_date",
	"access_key_2_active", "access_key_2_last_rotated", "access_key_2_last_used_date",
}

func iamClient(c *call) (*iam.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("iam", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return iam.NewFromConfig(c.env.config(c.endpointRegion), func(options *iam.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// reportAsk is the unit's stored record of its last request to generate
// the report: what IAM answered and when.
type reportAsk struct {
	answer string
	at     time.Time
}

// generateMarker is the ARN of the record that keeps the last request.
func (c *call) generateMarker() string {
	return model.ARN(c.partition, "iam", "", c.unit.Account, "credential-report") + "#generate"
}

// lastAsk reads the stored record of the last request to generate.
func lastAsk(stored map[string]model.Resource, marker string) reportAsk {
	record, ok := stored[marker]
	if !ok {
		return reportAsk{}
	}
	at, _ := time.Parse(time.RFC3339, record.Attributes[model.AttrCheckedAt])
	return reportAsk{answer: record.Attributes[model.AttrRefresh], at: at.UTC()}
}

// askRecord is the stored record of a request to generate.
func (c *call) askRecord(ask reportAsk) model.Resource {
	record := c.newResource(c.generateMarker(), model.SettingType, "credential report request", "")
	record.Attributes = map[string]string{model.AttrSubject: strings.TrimSuffix(c.generateMarker(), "#generate"), model.AttrKind: "generate",
		model.AttrRefresh: ask.answer, model.AttrCheckedAt: ask.at.UTC().Format(time.RFC3339)}
	return record
}

// recheckAfter reads the report again soon when the reader asked IAM for
// it in the last recheckWithin; after that, or when it did not ask, the
// report follows its cadence.
func (c *call) recheckAfter(ask reportAsk) {
	if ask.answer == refreshStarted && c.now.Sub(ask.at) < recheckWithin {
		c.recheck = reportRecheck
	}
}

// generate asks IAM for a new credential report unless the setting is
// off, IAM denied it within generateDeniedFor (one report cycle, 4 h), or
// it was asked within the report's cadence. It returns the request to
// keep.
func (c *call) generate(ctx context.Context, api *iam.Client, last reportAsk) reportAsk {
	switch {
	case !c.generateReports:
		return reportAsk{answer: refreshOff}
	case last.answer == refreshDenied && c.now.Sub(last.at) < generateDeniedFor:
		return last
	case last.answer == refreshStarted && c.now.Sub(last.at) < credentialReportMaxAge:
		return last
	}
	_, err := api.GenerateCredentialReport(ctx, &iam.GenerateCredentialReportInput{})
	switch {
	case err == nil:
		return reportAsk{answer: refreshStarted, at: c.now}
	case errorCode(err) == CodeDenied:
		return reportAsk{answer: refreshDenied, at: c.now}
	}
	// A passing failure: asked again on the next run.
	return last
}

// collectCredentialReport reads the account's IAM credential report into
// one record per identity, beside the record of the last request to
// generate one.
//
//   - A report is read as of its own generation time. One older than
//     credentialReportMaxAge is kept and, when the reader may ask, a new
//     one is asked for and read again within minutes.
//   - No report yet (or an expired one): when the reader may ask, it asks
//     and reads again within minutes, "not read yet"; when it may not
//     (the setting is off, or IAM denied it), the read is denied on
//     GenerateCredentialReport, so the rules read "not assessed, add
//     iam:GenerateCredentialReport".
//   - A report being generated, or one that can't be read as IAM writes
//     it, is "not read yet": the last records are kept and nothing
//     resolves.
//
// GetCredentialReport itself denied fails the unit, as any denied read.
func collectCredentialReport(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := iamClient(c)
	if err != nil {
		return out, err
	}
	stored := c.storedSettings(ctx)
	marker := c.generateMarker()
	last := lastAsk(stored, marker)
	keep := func(ask reportAsk) {
		if ask.answer == refreshDenied || ask.answer == refreshStarted {
			out.resources = append(out.resources, unchangedAnswer(c.askRecord(ask), stored))
		}
	}
	notYet := func(operation string) {
		// The last records stay, so the page still shows them as of their
		// report; the gap leaves the rules not assessed.
		for arn, record := range stored {
			if arn != marker && record.Attributes[model.AttrKind] != "generate" {
				out.resources = append(out.resources, record)
			}
		}
		out.gaps = append(out.gaps, model.Gap{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service,
			Reason: model.GapNotChecked, Operation: operation})
	}
	report, err := api.GetCredentialReport(ctx, &iam.GetCredentialReportInput{})
	switch code := apiErrorCode(err); {
	case err == nil:
	case code == "ReportInProgress":
		keep(last)
		notYet("GetCredentialReport")
		c.recheckAfter(last)
		return out, nil
	case code == "ReportNotPresent" || code == "ReportExpired":
		ask := c.generate(ctx, api, last)
		keep(ask)
		if ask.answer == refreshStarted {
			notYet("GetCredentialReport")
			c.recheckAfter(ask)
			return out, nil
		}
		if ask.answer == refreshDenied || ask.answer == refreshOff {
			// Nothing to read and the reader may not ask for it: the fix
			// names the optional permission and setting. With the setting
			// off nothing was asked, so nothing was denied.
			reason := model.GapDenied
			if ask.answer == refreshOff {
				reason = model.GapOptionalOff
			}
			out.gaps = append(out.gaps, model.Gap{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service,
				Reason: reason, Operation: "GenerateCredentialReport"})
			return out, nil
		}
		notYet("GetCredentialReport")
		return out, nil
	default:
		return out, err
	}
	generated := aws.ToTime(report.GeneratedTime).UTC()
	ask := last
	refresh := ""
	if generated.IsZero() || c.now.Sub(generated) >= credentialReportMaxAge {
		ask = c.generate(ctx, api, last)
		switch ask.answer {
		case refreshStarted:
			c.recheckAfter(ask)
		case refreshDenied, refreshOff:
			refresh = ask.answer
		}
	}
	records, ok := c.credentialRecords(report.Content, generated, refresh)
	if !ok {
		keep(ask)
		notYet("GetCredentialReport")
		return out, nil
	}
	keep(ask)
	out.resources = append(out.resources, records...)
	return out, nil
}

// credentialRecords turns the report's CSV into one record per identity:
// its password and when it was last used, its MFA, and its access keys.
// ok is false when the report can't be read as IAM writes it: a column the
// rules read is missing, a row is cut short, or the root user's row is
// not there.
func (c *call) credentialRecords(content []byte, generated time.Time, refresh string) ([]model.Resource, bool) {
	reader := csv.NewReader(bytes.NewReader(content))
	rows, err := reader.ReadAll()
	if err != nil || len(rows) < 2 {
		return nil, false
	}
	column := map[string]int{}
	for index, name := range rows[0] {
		column[strings.TrimSpace(name)] = index
	}
	for _, name := range requiredReportColumns {
		if _, ok := column[name]; !ok {
			return nil, false
		}
	}
	cell := func(row []string, name string) string { return strings.TrimSpace(row[column[name]]) }
	var out []model.Resource
	sawRoot := false
	for _, row := range rows[1:] {
		user, arn := cell(row, "user"), cell(row, "arn")
		if user == "" || !strings.HasPrefix(arn, "arn:") {
			return nil, false
		}
		root := user == "<root_account>"
		sawRoot = sawRoot || root
		name := user
		if root {
			name = "root"
		}
		record := c.newResource(arn+"#credentials", model.SettingType, name, "")
		record.Attributes = map[string]string{model.AttrSubject: arn, model.AttrMFA: yesNo(cell(row, "mfa_active") == "true")}
		if root {
			record.Attributes[model.AttrKind] = "root"
		} else {
			record.Attributes[model.AttrKind] = "user"
			record.Attributes[model.AttrPassword] = yesNo(cell(row, "password_enabled") == "true")
		}
		if !generated.IsZero() {
			record.Attributes[model.AttrCheckedAt] = generated.Format(time.RFC3339)
		}
		if created := reportTime(cell(row, "user_creation_time")); !created.IsZero() {
			record.Attributes[model.AttrCreatedAt] = created.Format(time.RFC3339)
		}
		if used := reportTime(cell(row, "password_last_used")); !used.IsZero() {
			record.Attributes[model.AttrPasswordUsed] = used.Format(time.RFC3339)
		}
		var keys []model.AccessKey
		for slot, prefix := range []string{"access_key_1_", "access_key_2_"} {
			created := reportTime(cell(row, prefix+"last_rotated"))
			if created.IsZero() {
				continue
			}
			keys = append(keys, model.AccessKey{Slot: slot + 1, Active: cell(row, prefix+"active") == "true", Created: created,
				LastUsed: reportTime(cell(row, prefix+"last_used_date"))})
		}
		if len(keys) > 0 {
			record.Attributes[model.AttrAccessKeys] = model.EncodeAccessKeys(keys)
		}
		if refresh != "" {
			record.Attributes[model.AttrRefresh] = refresh
		}
		out = append(out, record)
	}
	if !sawRoot {
		return nil, false
	}
	return out, true
}

// reportTime reads a credential report time cell; "N/A", "no_information"
// and "not_supported" are no time.
func reportTime(value string) time.Time {
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return at.UTC()
}

// adminPolicy is the AWS managed policy that grants every action.
const adminPolicy = "arn:aws:iam::aws:policy/AdministratorAccess"

// maxRoleUseReads is the most roles one run reads the last use of, and the
// most it judges the admin verdict of; the identity budget usually stops
// the verdicts sooner.
const maxRoleUseReads = 50

// adminPending is a role's admin verdict (model.AttrAdmin) before its
// policies were read: the role's last use was read first and its
// policies wait for a run with budget left. It is not a refusal.
const adminPending = "pending"

// roleAdminWindow names, among the unit's rotations, the one the admin
// verdicts are read in, apart from the last use rotation.
const roleAdminWindow = serviceRoleUse + "#admin"

// collectRoleUse lists the account's roles and, for each role whose trust
// lets in another account (or any account), reads when it was last used
// (GetRole) and whether it is an administrator (roleAdmin), keeping one
// record per role. Roles trusted only within the account, by AWS services
// or by identity providers are not read.
//
// Last use comes first: a run reads the last use of at most
// maxRoleUseReads roles, one call each, rotating (see rotation.go): roles a
// stored change to their trust or policies touched first, then the ones
// never answered, then the window. The budget left then goes to admin
// verdicts, in a rotation of their own over the roles with a record:
// touched roles first, then the ones whose verdict is pending, then the
// window. A role whose verdict was not read this run keeps its last one,
// or "pending" when it has none or a change touched it since; a role not
// read keeps its last answer.
func collectRoleUse(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := iamClient(c)
	if err != nil {
		return out, err
	}
	names := map[string]string{}
	var keys []string
	var marker *string
	for {
		page, err := api.ListRoles(ctx, &iam.ListRolesInput{MaxItems: aws.Int32(1000), Marker: marker})
		if err != nil {
			return out, err
		}
		for _, role := range page.Roles {
			arn, name := aws.ToString(role.Arn), aws.ToString(role.RoleName)
			if arn == "" || names[arn] != "" || !trustsAnotherAccount(aws.ToString(role.AssumeRolePolicyDocument), c.unit.Account) {
				continue
			}
			names[arn] = name
			keys = append(keys, arn)
		}
		if marker = page.Marker; !page.IsTruncated || aws.ToString(marker) == "" {
			break
		}
	}
	sort.Strings(keys)
	stored := c.storedSettings(ctx)
	denial := c.getRoleDenial()
	if held, ok := stored[denial]; ok && c.now.Sub(checkedAtOf(held)) < RoleUseInterval {
		// IAM refused GetRole within this cycle: no role is asked again
		// until the next one, and the rule stays not assessed.
		return c.roleUseDenied(keys, stored, held), nil
	}
	touchedBy := c.changedSince(ctx, serviceRoleUse, eventIn("UpdateAssumeRolePolicy", "AttachRolePolicy", "DetachRolePolicy", "CreateRole",
		"PutRolePolicy", "DeleteRolePolicy"))
	// A role a change touched that an earlier run left unread is carried
	// in either window: it counts as touched until it is read, so neither
	// its stored verdict nor its cached inline verdict is trusted.
	carried := map[string]bool{}
	for _, window := range []string{serviceRoleUse, roleAdminWindow} {
		for _, key := range c.env.meter.windowPending(window) {
			carried[key] = true
		}
	}
	touched := func(key string) bool { return carried[key] || touchedBy.touches(key, names[key]) }
	plan := c.planRotation(serviceRoleUse, keys, touchedBy, touched, answeredKeys(keys, stored, "#use"), maxRoleUseReads)
	fresh := map[string]model.Resource{}
	read := 0
	for _, index := range plan.order {
		if !c.budgetAllows(1) {
			break
		}
		arn := keys[index]
		// A call that fails leaves its answer empty, with the call named.
		record := c.settingRecord(arn, "#use", names[arn])
		c.listed("GetRole")
		detail, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(names[arn])})
		if errorCode(err) == CodeCapped {
			break
		}
		if errorCode(err) == CodeDenied {
			c.rotationDone(plan, read)
			if c.logf != nil {
				c.logf("aws collect: account=%s service=%s cannot read when roles were last used (GetRole forbidden); "+
					"add iam:GetRole to the Versus read role; it is tried again in a day", c.unit.Account, serviceRoleUse)
			}
			return c.roleUseDenied(keys, stored, c.settingRecord(denial, "", "role use denied")), nil
		}
		var notRead []string
		if err != nil || detail.Role == nil {
			out.gaps = append(out.gaps, c.detailGap("GetRole", err))
			notRead = append(notRead, "GetRole")
		} else {
			record.Attributes[model.AttrLastUsed] = lastUsedDay(detail.Role.RoleLastUsed)
		}
		prior, hasPrior := stored[arn+"#use"]
		notRead = append(notRead, carryVerdict(record, prior, hasPrior && !touched(arn))...)
		setNotRead(record, notRead)
		read++
		fresh[arn] = record
	}
	c.rotationDone(plan, read)

	// The admin verdicts, with the budget the last use reads left.
	current := func(arn string) (model.Resource, bool) {
		if record, ok := fresh[arn]; ok {
			return record, true
		}
		record, ok := stored[arn+"#use"]
		return record, ok
	}
	var judgeable []string
	judged := map[string]bool{}
	for _, arn := range keys {
		record, ok := current(arn)
		if !ok {
			continue
		}
		judgeable = append(judgeable, arn)
		if record.Attributes[model.AttrAdmin] != adminPending {
			judged[arn] = true
		}
	}
	verdicts := c.policyVerdicts(stored)
	adminPlan := c.planRotation(roleAdminWindow, judgeable, touchedBy, touched, judged, maxRoleUseReads)
	adminRead := 0
	for _, index := range adminPlan.order {
		// A verdict takes at least two calls, the attached and the inline
		// policy lists.
		if !c.budgetAllows(2) {
			break
		}
		arn := judgeable[index]
		verdict, failed, err := c.roleAdmin(ctx, api, names[arn], stored[arn+"#use"], touched(arn), verdicts)
		if errorCode(err) == CodeCapped {
			break
		}
		held, _ := current(arn)
		record := held
		record.Attributes = maps.Clone(held.Attributes)
		var notRead []string
		if slices.Contains(model.NotReadOperations(held), "GetRole") {
			notRead = append(notRead, "GetRole")
		}
		clearVerdict(record)
		for _, failure := range failed {
			// Each operation is named as written, so the read policy check
			// finds the action every gap asks for.
			switch failure.operation {
			case "ListAttachedRolePolicies":
				out.gaps = append(out.gaps, c.detailGap("ListAttachedRolePolicies", failure.err))
			case "GetPolicy":
				out.gaps = append(out.gaps, c.detailGap("GetPolicy", failure.err))
			case "GetPolicyVersion":
				out.gaps = append(out.gaps, c.detailGap("GetPolicyVersion", failure.err))
			case "ListRolePolicies":
				out.gaps = append(out.gaps, c.detailGap("ListRolePolicies", failure.err))
			case "GetRolePolicy":
				out.gaps = append(out.gaps, c.detailGap("GetRolePolicy", failure.err))
			}
			if !slices.Contains(notRead, failure.operation) {
				notRead = append(notRead, failure.operation)
			}
		}
		if verdict.inlineNames != "" && verdict.inlineAdmin != "" {
			record.Attributes[model.AttrInlinePolicies] = verdict.inlineNames
			record.Attributes[model.AttrInlineAdmin] = verdict.inlineAdmin
		}
		if verdict.admin != "" {
			record.Attributes[model.AttrAdmin] = verdict.admin
		}
		setNotRead(record, notRead)
		adminRead++
		fresh[arn] = record
	}
	c.rotationDone(adminPlan, adminRead)
	for arn, record := range fresh {
		fresh[arn] = unchangedAnswer(record, stored)
	}
	// The inline policy a person put on a user or role, read once after
	// the event, for its verdict only.
	inline, failures := c.inlineVerdicts(ctx, api, stored)
	for _, failure := range failures {
		switch failure.operation {
		case "GetUserPolicy":
			out.gaps = append(out.gaps, c.detailGap("GetUserPolicy", failure.err))
		case "GetRolePolicy":
			out.gaps = append(out.gaps, c.detailGap("GetRolePolicy", failure.err))
		}
	}
	var short bool
	out.resources, short = keepAnswers(plan, read, keys, "#use", fresh, stored)
	out.resources = append(out.resources, verdicts.records(c, stored)...)
	out.resources = append(out.resources, inline...)
	if short {
		out.gaps = append(out.gaps, c.capGap("GetRole", len(out.resources), len(keys)))
	}
	return out, nil
}

// carryVerdict puts a role's stored admin verdict on a fresh last use
// record when keep is set (a stored record no change touched since), and
// returns the policy reads that verdict could not make; otherwise the
// verdict is pending.
func carryVerdict(record, prior model.Resource, keep bool) []string {
	if !keep || prior.Attributes[model.AttrAdmin] == adminPending {
		record.Attributes[model.AttrAdmin] = adminPending
		return nil
	}
	for _, key := range []string{model.AttrAdmin, model.AttrInlinePolicies, model.AttrInlineAdmin} {
		if value := prior.Attributes[key]; value != "" {
			record.Attributes[key] = value
		}
	}
	var failed []string
	for _, operation := range model.NotReadOperations(prior) {
		if operation != "GetRole" {
			failed = append(failed, operation)
		}
	}
	return failed
}

// clearVerdict removes a record's admin verdict before a new one is set.
func clearVerdict(record model.Resource) {
	for _, key := range []string{model.AttrAdmin, model.AttrInlinePolicies, model.AttrInlineAdmin, model.AttrNotRead} {
		delete(record.Attributes, key)
	}
}

// setNotRead names a record's failed reads, or none.
func setNotRead(record model.Resource, operations []string) {
	if len(operations) == 0 {
		delete(record.Attributes, model.AttrNotRead)
		return
	}
	record.Attributes[model.AttrNotRead] = strings.Join(operations, ",")
}

// getRoleDenial is the ARN of the record that keeps IAM's last refusal of
// GetRole, so a restart or a second replica doesn't ask again within the
// role use cycle.
func (c *call) getRoleDenial() string {
	return model.ARN(c.partition, "iam", "", c.unit.Account, serviceRoleUse) + "#getrole-denied"
}

// roleUseDenied is a role use read that stops at a refused GetRole: every
// role keeps the answer a past read stored, the refusal is kept, and the
// read is denied on GetRole, so the rule reads "not assessed, add
// iam:GetRole".
func (c *call) roleUseDenied(keys []string, stored map[string]model.Resource, denial model.Resource) result {
	var out result
	for _, key := range keys {
		if record, ok := stored[key+"#use"]; ok {
			out.resources = append(out.resources, record)
		}
	}
	out.resources = append(out.resources, denial)
	out.gaps = append(out.gaps, model.Gap{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service,
		Reason: model.GapDenied, Operation: "GetRole"})
	return out
}

// checkedAtOf is when a setting record was checked; zero when it can't
// be read.
func checkedAtOf(record model.Resource) time.Time {
	at, _ := time.Parse(time.RFC3339, record.Attributes[model.AttrCheckedAt])
	return at.UTC()
}

// lastUsedDay is a role's last use, kept to the day: the rule judges 90
// days, and an hourly time would make every read a new answer. "never"
// when IAM has no last use.
func lastUsedDay(used *iamtypes.RoleLastUsed) string {
	if used == nil || used.LastUsedDate == nil {
		return "never"
	}
	return used.LastUsedDate.UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
}

// roleAdmin judges whether a role is an administrator: the
// AdministratorAccess managed policy is attached, or an attached
// customer-managed policy (its default version) or an inline policy allows
// every action on every resource. The documents are reduced in memory to
// that verdict and never kept. It answers "yes" as soon as one policy
// proves it, "no" when every policy was read and none does, and "" (not
// known) when a read failed and none of the policies read proves it; the
// failed calls are returned, in order, for the unit to name. err is set
// only when the run's budget stopped the read: the role is read again on
// a later run.
//
// Verdicts are reused rather than read again. A customer managed policy's
// verdict is kept per policy and default version (verdicts): GetPolicy
// says which version is the default, once per policy per run, and the
// document is read only when that version is new. A role's inline verdict
// is kept on its record with the set of inline policy names it judged
// (prior): the documents are read again only when the names differ, or a
// stored change touched the role (touched), since a policy rewritten under
// the same name is a PutRolePolicy event on the role.
func (c *call) roleAdmin(ctx context.Context, api *iam.Client, name string, prior model.Resource, touched bool, verdicts *policyVerdicts) (judged roleVerdict, failures []policyReadFailure, err error) {
	failed := func(operation string, err error) {
		failures = append(failures, policyReadFailure{operation: operation, err: err})
	}
	admin := roleVerdict{admin: "yes"}
	var customer []string
	var marker *string
	for listed := false; !listed; {
		if !c.budgetAllows(1) {
			return roleVerdict{}, nil, errCallBudget
		}
		c.listed("ListAttachedRolePolicies")
		page, err := api.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(name), Marker: marker})
		if errorCode(err) == CodeCapped {
			return roleVerdict{}, nil, err
		}
		if err != nil {
			failed("ListAttachedRolePolicies", err)
			break
		}
		for _, policy := range page.AttachedPolicies {
			arn := aws.ToString(policy.PolicyArn)
			if arn == adminPolicy {
				return admin, nil, nil
			}
			if !awsManagedPolicy(arn) {
				customer = append(customer, arn)
			}
		}
		marker = page.Marker
		listed = !page.IsTruncated || aws.ToString(marker) == ""
	}
	for _, arn := range customer {
		verdict := verdicts.byARN[arn]
		if verdict == nil || !verdict.current {
			if !c.budgetAllows(1) {
				return roleVerdict{}, nil, errCallBudget
			}
			c.listed("GetPolicy")
			policy, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
			if errorCode(err) == CodeCapped {
				return roleVerdict{}, nil, err
			}
			if err != nil || policy.Policy == nil || aws.ToString(policy.Policy.DefaultVersionId) == "" {
				failed("GetPolicy", err)
				continue
			}
			version := aws.ToString(policy.Policy.DefaultVersionId)
			if verdict == nil || verdict.version != version {
				if !c.budgetAllows(1) {
					return roleVerdict{}, nil, errCallBudget
				}
				c.listed("GetPolicyVersion")
				document, err := api.GetPolicyVersion(ctx, &iam.GetPolicyVersionInput{PolicyArn: aws.String(arn), VersionId: aws.String(version)})
				if errorCode(err) == CodeCapped {
					return roleVerdict{}, nil, err
				}
				if err != nil || document.PolicyVersion == nil {
					failed("GetPolicyVersion", err)
					continue
				}
				grants, ok := grantsEverything(aws.ToString(document.PolicyVersion.Document))
				if !ok {
					failed("GetPolicyVersion", nil)
					continue
				}
				verdict = &policyVerdict{name: aws.ToString(policy.Policy.PolicyName), version: version, admin: yesNo(grants)}
				verdicts.byARN[arn] = verdict
			}
			verdict.current, verdict.used = true, true
		}
		verdict.used = true
		if verdict.admin == "yes" {
			return admin, nil, nil
		}
	}
	var inline []string
	marker = nil
	inlineListed := true
	for listed := false; !listed; {
		if !c.budgetAllows(1) {
			return roleVerdict{}, nil, errCallBudget
		}
		c.listed("ListRolePolicies")
		page, err := api.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: aws.String(name), Marker: marker})
		if errorCode(err) == CodeCapped {
			return roleVerdict{}, nil, err
		}
		if err != nil {
			failed("ListRolePolicies", err)
			inlineListed = false
			break
		}
		inline = append(inline, page.PolicyNames...)
		marker = page.Marker
		listed = !page.IsTruncated || aws.ToString(marker) == ""
	}
	if inlineListed {
		names := inlineNamesDigest(inline)
		inlineAdmin := ""
		cached := prior.Attributes[model.AttrInlineAdmin]
		switch {
		case len(inline) == 0:
			inlineAdmin = "no"
		case !touched && prior.Attributes[model.AttrInlinePolicies] == names && (cached == "yes" || cached == "no"):
			inlineAdmin = cached
		default:
			inlineAdmin = "no"
			for _, policyName := range inline {
				if !c.budgetAllows(1) {
					return roleVerdict{}, nil, errCallBudget
				}
				c.listed("GetRolePolicy")
				document, err := api.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String(policyName)})
				if errorCode(err) == CodeCapped {
					return roleVerdict{}, nil, err
				}
				if err != nil {
					failed("GetRolePolicy", err)
					inlineAdmin = ""
					continue
				}
				grants, ok := grantsEverything(aws.ToString(document.PolicyDocument))
				if !ok {
					failed("GetRolePolicy", nil)
					inlineAdmin = ""
					continue
				}
				if grants {
					inlineAdmin = "yes"
					break
				}
			}
		}
		if inlineAdmin == "yes" {
			return roleVerdict{admin: "yes", inlineNames: names, inlineAdmin: "yes"}, nil, nil
		}
		judged.inlineNames, judged.inlineAdmin = names, inlineAdmin
	}
	if len(failures) > 0 {
		return judged, failures, nil
	}
	judged.admin = "no"
	return judged, nil, nil
}

// roleVerdict is a role's admin verdict ("yes", "no", "" when not known)
// and, when its inline policies were judged, the digest of their names and
// their own verdict, kept on the role's record for the next run.
type roleVerdict struct {
	admin       string
	inlineNames string
	inlineAdmin string
}

// inlineNamesDigest names a set of inline policy names in a short, fixed
// form: the names are not kept, only whether the set changed.
func inlineNamesDigest(names []string) string {
	sorted := slices.Clone(names)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// policyVerdict is one customer managed policy's admin verdict at its
// default version. current is set once GetPolicy confirmed the version in
// this run, used once a role read this run is attached to it.
type policyVerdict struct {
	name, version, admin string
	current, used        bool
}

// policyVerdicts are the customer managed policies' verdicts by ARN,
// stored as their own records ("<policy ARN>#admin") so they survive a
// restart. Only the verdict and the version it was judged at are kept.
type policyVerdicts struct {
	byARN map[string]*policyVerdict
}

// policyVerdictKeep is how long a verdict no role read since has used is
// kept: past it, the policy is read again when a role next needs it.
const policyVerdictKeep = 30 * 24 * time.Hour

// policyVerdicts loads the stored verdicts.
func (c *call) policyVerdicts(stored map[string]model.Resource) *policyVerdicts {
	out := &policyVerdicts{byARN: map[string]*policyVerdict{}}
	for key, record := range stored {
		arn, ok := strings.CutSuffix(key, "#admin")
		if !ok || record.Attributes[model.AttrPolicyVersion] == "" {
			continue
		}
		if admin := record.Attributes[model.AttrAdmin]; admin == "yes" || admin == "no" {
			out.byARN[arn] = &policyVerdict{name: record.Name, version: record.Attributes[model.AttrPolicyVersion], admin: admin}
		}
	}
	return out
}

// records are the verdict records to commit: every verdict a role read in
// this run used, and the stored ones still recent enough to keep.
func (verdicts *policyVerdicts) records(c *call, stored map[string]model.Resource) []model.Resource {
	arns := make([]string, 0, len(verdicts.byARN))
	for arn := range verdicts.byARN {
		arns = append(arns, arn)
	}
	sort.Strings(arns)
	var out []model.Resource
	for _, arn := range arns {
		verdict := verdicts.byARN[arn]
		held, kept := stored[arn+"#admin"]
		if !verdict.used && (!kept || c.now.Sub(checkedAtOf(held)) > policyVerdictKeep) {
			continue
		}
		record := c.settingRecord(arn, "#admin", verdict.name)
		record.Attributes[model.AttrPolicyVersion] = verdict.version
		record.Attributes[model.AttrAdmin] = verdict.admin
		out = append(out, unchangedAnswer(record, stored))
	}
	return out
}

// policyReadFailure is one policy read that failed while judging a role.
type policyReadFailure struct {
	operation string
	err       error
}

// budgetAllows reports whether the run's call budget has room for calls
// more requests. A run without a budget always has.
func (c *call) budgetAllows(calls int) bool {
	if c.env.meter == nil || c.env.meter.budget <= 0 {
		return true
	}
	made, _, _, _ := c.env.meter.counts()
	return made+calls <= c.env.meter.budget
}

// awsManagedPolicy reports whether a policy ARN is one AWS manages
// (arn:<partition>:iam::aws:policy/...). Only AdministratorAccess among
// them makes a role an administrator here.
func awsManagedPolicy(arn string) bool {
	parts := strings.SplitN(arn, ":", 6)
	return len(parts) == 6 && parts[4] == "aws"
}

// grantsEverything reports whether a permissions policy allows every
// action ("*" or "*:*") on every resource ("*") in one statement. Deny
// statements, NotAction, NotResource and conditions are not weighed: an
// Allow of everything on everything counts as administrator. ok is false
// when the document can't be read.
func grantsEverything(document string) (grants, ok bool) {
	parsed, ok := parsePolicy(document)
	if !ok {
		return false, false
	}
	for _, statement := range parsed.Statement {
		if !strings.EqualFold(statement.Effect, "Allow") {
			continue
		}
		if (slices.Contains(statement.Action, "*") || slices.Contains(statement.Action, "*:*")) && slices.Contains(statement.Resource, "*") {
			return true, true
		}
	}
	return false, true
}

// trustsAnotherAccount reports whether a trust policy lets in an account
// other than owner: an account, a role or user in another account, or
// anyone. An organization, a deleted principal's ID and an identity
// provider are not another account.
func trustsAnotherAccount(document, owner string) bool {
	for _, grant := range reducePolicy(document, owner, "", assumeActions) {
		principal := grant.principal
		if principal == model.AnyPrincipal {
			return true
		}
		if account := principalAccount(principal); accountIDPattern.MatchString(account) && account != owner {
			return true
		}
	}
	return false
}

// externalIDPrincipals lists, sorted, the principals a trust policy lets in
// only with an ExternalId. The ExternalId values are never read out.
func externalIDPrincipals(document, owner string) []string {
	parsed, ok := parsePolicy(document)
	if !ok {
		return nil
	}
	var out []string
	for _, statement := range parsed.Statement {
		if !strings.EqualFold(statement.Effect, "Allow") || len(statement.NotPrincipal) > 0 || !assumeActions(statement.Action) {
			continue
		}
		if !conditionHasKey(statement.Condition, "sts:externalid") {
			continue
		}
		for _, principal := range statementPrincipals(statement.Principal) {
			if principal != owner {
				out = appendNew(out, principal)
			}
		}
	}
	sort.Strings(out)
	return out
}

// conditionHasKey reports whether a narrowing operator of conditions
// names key (lower case).
func conditionHasKey(conditions map[string]json.RawMessage, key string) bool {
	for operator, block := range conditions {
		if !narrowingOperator(operator) {
			continue
		}
		var keys map[string]json.RawMessage
		if json.Unmarshal(block, &keys) != nil {
			continue
		}
		for name := range keys {
			if strings.ToLower(name) == key {
				return true
			}
		}
	}
	return false
}

// CI providers a web identity trust may name, and how its subject is
// narrowed.
const (
	ProviderGitHub    = "github"
	ProviderGitLab    = "gitlab"
	ProviderTerraform = "terraform"
	ProviderOther     = "other"

	PinningPinned    = "pinned"
	PinningWildcard  = "repository wildcard"
	PinningNoSubject = "no subject condition"
	// PinningNever is a trust whose subject condition no token of the
	// provider can match: it lets nobody in.
	PinningNever      = "never matches"
	maxSubjectPattern = 128
)

// CITrust is how a role's web identity trust narrows a CI provider's
// token: the provider, how the subject is pinned, and the subject pattern
// that leaves it unpinned.
type CITrust struct {
	Provider string
	Pinning  string
	Subject  string
	// Unrecognised is set when another statement of the trust names an
	// OIDC provider the rules do not recognise.
	Unrecognised bool
}

// notCIHosts are web identity providers that are not CI systems: Amazon
// Cognito and the consumer sign-ins. EKS cluster issuers are matched by
// their host.
var notCIHosts = map[string]bool{
	"cognito-identity.amazonaws.com": true,
	"accounts.google.com":            true,
	"graph.facebook.com":             true,
	"www.amazon.com":                 true,
}

// ciTrustOf reads how a role's trust policy narrows the tokens of the CI
// providers it trusts through web identity. ok is false when it trusts no
// CI provider. Each statement is judged by its own provider; the weakest
// statement of a provider the rules know is kept (no subject condition,
// then a wildcard over the repository, then pinned), and Unrecognised says
// whether another statement names a provider they do not know.
//
// A subject condition narrows only under a positive operator (StringEquals,
// StringLike, their IgnoreCase forms, alone or under ForAnyValue); a
// negated, IfExists or ForAllValues operator narrows nothing. Conditions
// are ANDed, so one operator that pins the subject pins the statement. A
// value pins the repository when, under a Like operator, its repository
// part holds no wildcard; under an Equals operator every value is exact.
func ciTrustOf(document string) (CITrust, bool) {
	parsed, ok := parsePolicy(document)
	if !ok {
		return CITrust{}, false
	}
	var found []CITrust
	for _, statement := range parsed.Statement {
		if !strings.EqualFold(statement.Effect, "Allow") || len(statement.NotPrincipal) > 0 || !webIdentityAction(statement.Action) {
			continue
		}
		for _, host := range oidcHosts(statement.Principal) {
			found = append(found, statementCITrust(host, statement.Condition))
		}
	}
	if len(found) == 0 {
		return CITrust{}, false
	}
	sort.SliceStable(found, func(left, right int) bool { return ciRank(found[left]) > ciRank(found[right]) })
	worst := found[0]
	if worst.Provider != ProviderOther {
		for _, trust := range found[1:] {
			worst.Unrecognised = worst.Unrecognised || trust.Provider == ProviderOther
		}
	}
	return worst, true
}

// ciRank orders trusts weakest first: a known provider before another,
// then no subject condition, a wildcard, and pinned.
func ciRank(trust CITrust) int {
	rank := 0
	if trust.Provider != ProviderOther {
		rank += 10
	}
	switch trust.Pinning {
	case PinningNoSubject:
		rank += 2
	case PinningWildcard:
		rank++
	}
	return rank
}

func webIdentityAction(actions []string) bool {
	for _, action := range actions {
		lower := strings.ToLower(action)
		if lower == "*" || lower == "sts:*" || lower == "sts:assumerolewithwebidentity" {
			return true
		}
	}
	return false
}

// oidcHosts lists the web identity providers a statement's Federated
// principal names, by host and path ("token.actions.githubusercontent.com"),
// leaving out SAML providers, EKS cluster issuers and providers that are
// not CI systems.
func oidcHosts(raw json.RawMessage) []string {
	var byType map[string]stringList
	if json.Unmarshal(raw, &byType) != nil {
		return nil
	}
	var out []string
	for kind, values := range byType {
		if !strings.EqualFold(kind, "Federated") {
			continue
		}
		for _, value := range values {
			host := strings.ToLower(strings.TrimSpace(value))
			if strings.HasPrefix(host, "arn:") {
				_, provider, ok := strings.Cut(host, ":oidc-provider/")
				if !ok {
					continue
				}
				host = provider
			}
			host = strings.TrimPrefix(host, "https://")
			name, _, _ := strings.Cut(host, "/")
			if host == "" || notCIHosts[host] || strings.HasPrefix(name, "oidc.eks.") && strings.HasSuffix(name, ".amazonaws.com") {
				continue
			}
			out = appendNew(out, host)
		}
	}
	sort.Strings(out)
	return out
}

// subjectCondition is one operator's values for a provider's sub key.
type subjectCondition struct {
	like   bool
	values []string
}

// statementCITrust judges one statement's conditions for one provider.
func statementCITrust(host string, conditions map[string]json.RawMessage) CITrust {
	var subjects []subjectCondition
	var all []string
	for operator, block := range conditions {
		lower := strings.ToLower(operator)
		var keys map[string]json.RawMessage
		if json.Unmarshal(block, &keys) != nil {
			continue
		}
		for key, raw := range keys {
			if strings.ToLower(key) != host+":sub" {
				continue
			}
			var values stringList
			if json.Unmarshal(raw, &values) != nil || len(values) == 0 {
				continue
			}
			all = append(all, values...)
			if !narrowingOperator(operator) || strings.Contains(lower, "arn") {
				continue
			}
			subjects = append(subjects, subjectCondition{like: strings.Contains(lower, "like"), values: values})
		}
	}
	provider := providerOf(host, all)
	if len(subjects) == 0 {
		return CITrust{Provider: provider, Pinning: PinningNoSubject}
	}
	// Conditions are ANDed: one that pins the subject pins the statement.
	sort.SliceStable(subjects, func(left, right int) bool { return !subjects[left].like && subjects[right].like })
	unpinned := ""
	for _, subject := range subjects {
		loose, matchable := "", 0
		for _, value := range subject.values {
			if subject.like && neverMatches(provider, value) {
				// No token can match it: it widens nothing.
				continue
			}
			matchable++
			if subject.like && !pinsRepository(provider, value) {
				loose = value
				break
			}
		}
		if matchable == 0 {
			// Conditions are ANDed: one no token matches lets nobody in.
			return CITrust{Provider: provider, Pinning: PinningNever, Subject: clip(subject.values[0], maxSubjectPattern)}
		}
		if loose == "" {
			return CITrust{Provider: provider, Pinning: PinningPinned}
		}
		if unpinned == "" {
			unpinned = loose
		}
	}
	return CITrust{Provider: provider, Pinning: PinningWildcard, Subject: clip(unpinned, maxSubjectPattern)}
}

// providerOf names the CI provider of an OIDC host. A self-hosted GitLab
// or Terraform Enterprise is known by the subject it issues.
func providerOf(host string, subjects []string) string {
	switch {
	case strings.HasPrefix(host, "token.actions.githubusercontent.com"):
		return ProviderGitHub
	case host == "gitlab.com":
		return ProviderGitLab
	case host == "app.terraform.io":
		return ProviderTerraform
	}
	for _, subject := range subjects {
		switch {
		case strings.HasPrefix(subject, "project_path:"):
			return ProviderGitLab
		case strings.HasPrefix(subject, "organization:") && strings.Contains(subject, ":workspace:"):
			return ProviderTerraform
		}
	}
	return ProviderOther
}

func hasWildcard(value string) bool { return strings.ContainsAny(value, "*?") }

// neverMatches reports whether a Like subject value can match no token of
// the provider. A GitHub subject is "repo:<owner>/<name>:<context>", where
// neither the owner nor the name holds a "/" or a ":", so a value whose
// fixed start after "repo:" holds a second "/" before any ":" (as
// "repo:org/name/*") matches no repository at all.
func neverMatches(provider, value string) bool {
	if provider != ProviderGitHub {
		return false
	}
	rest, ok := strings.CutPrefix(value, "repo:")
	if !ok {
		return false
	}
	if at := strings.IndexAny(rest, "*?"); at >= 0 {
		rest = rest[:at]
	}
	repository, _, _ := strings.Cut(rest, ":")
	return strings.Count(repository, "/") >= 2
}

// pinsRepository reports whether a Like subject value pins one repository
// (GitHub "repo:org/name:...", GitLab "project_path:group/project:...") or
// one workspace (Terraform "organization:org:project:p:workspace:w:...").
// A value with no wildcard at all is exact.
func pinsRepository(provider, value string) bool {
	if !hasWildcard(value) {
		return true
	}
	switch provider {
	case ProviderGitHub:
		rest, ok := strings.CutPrefix(value, "repo:")
		if !ok {
			return false
		}
		repository, _, _ := strings.Cut(rest, ":")
		owner, name, ok := strings.Cut(repository, "/")
		return ok && owner != "" && name != "" && !hasWildcard(owner) && !hasWildcard(name)
	case ProviderGitLab:
		rest, ok := strings.CutPrefix(value, "project_path:")
		if !ok {
			return false
		}
		path, _, _ := strings.Cut(rest, ":")
		return strings.Contains(path, "/") && !hasWildcard(path)
	case ProviderTerraform:
		parts := strings.Split(value, ":")
		fields := map[string]string{}
		for index := 0; index+1 < len(parts); index += 2 {
			fields[parts[index]] = parts[index+1]
		}
		organization, workspace := fields["organization"], fields["workspace"]
		return organization != "" && workspace != "" && !hasWildcard(organization) && !hasWildcard(workspace)
	}
	return false
}

// roleTrustAttributes sets the trust facts a role's rules read beside its
// relations: the principals it lets in only with an ExternalId, and how it
// narrows a CI provider's tokens.
func roleTrustAttributes(resource *model.Resource, document, owner string) {
	if principals := externalIDPrincipals(document, owner); len(principals) > 0 {
		resource.Attributes[model.AttrExternalIDFor] = strings.Join(principals, ",")
	}
	if trust, ok := ciTrustOf(document); ok {
		resource.Attributes[model.AttrCIProvider] = trust.Provider
		resource.Attributes[model.AttrCIPinning] = trust.Pinning
		if trust.Subject != "" {
			resource.Attributes[model.AttrCISubject] = trust.Subject
		}
		if trust.Unrecognised {
			resource.Attributes[model.AttrCIUnrecognised] = "yes"
		}
	}
}

// inlineAdminKind is the AttrKind of an inline policy verdict record.
const inlineAdminKind = "inline-admin"

// inlineWindow names the rotation that remembers how far the inline
// policy events were read.
const inlineWindow = serviceRoleUse + "#inline"

// inlineVerdictKeep is how long a verdict is kept: as long as the change
// feed keeps the event it answers.
const inlineVerdictKeep = 14 * 24 * time.Hour

// inlineVerdicts reads, for each PutUserPolicy or PutRolePolicy a person
// (or a caller nobody can name) made since the last run, the inline policy
// it put, and keeps only whether it allows every action on every resource,
// with the event's ID. One read per event, under the identity budget; an
// event the budget leaves is read on the next run. A user or role whose
// name the feed masked is not read. The verdicts read before, within the
// feed's 14 days, are kept.
func (c *call) inlineVerdicts(ctx context.Context, api *iam.Client, stored map[string]model.Resource) ([]model.Resource, []policyReadFailure) {
	var out []model.Resource
	var failures []policyReadFailure
	read := map[string]bool{}
	events := c.changedSince(ctx, inlineWindow, func(change model.Change) bool {
		return change.ErrorCode == "" && (change.EventName == "PutUserPolicy" || change.EventName == "PutRolePolicy") &&
			(change.Actor.Class == model.ActorPerson || change.Actor.Class == model.ActorUnknown || change.Actor.Class == "") &&
			len(change.Resources) > 0 && change.Fields["policy"] != ""
	})
	through := events.through
	// The newest event of each principal and policy is the one its verdict
	// answers, so the issue names the event that last wrote the policy.
	newest := map[string]string{}
	for _, change := range events.matched {
		newest[change.Resources[0]+"#"+inlineAdminKind+"/"+change.Fields["policy"]] = change.ID
	}
	for _, change := range events.matched {
		target := change.Resources[0]
		policy := change.Fields["policy"]
		// One record per principal and policy: a later policy on the same
		// principal never replaces an earlier one's verdict.
		suffix := "#" + inlineAdminKind + "/" + policy
		if newest[target+suffix] != change.ID {
			continue
		}
		if held, ok := stored[target+suffix]; ok && held.Attributes[model.AttrFindingID] == change.ID {
			continue
		}
		if !c.budgetAllows(1) {
			// Read on the next run, from this event on.
			through = change.Time
			break
		}
		name := lastSegment(target, "/")
		var document string
		var err error
		operation := "GetRolePolicy"
		if strings.Contains(target, ":user/") {
			operation = "GetUserPolicy"
			c.listed("GetUserPolicy")
			var answer *iam.GetUserPolicyOutput
			if answer, err = api.GetUserPolicy(ctx, &iam.GetUserPolicyInput{UserName: aws.String(name), PolicyName: aws.String(policy)}); err == nil {
				document = aws.ToString(answer.PolicyDocument)
			}
		} else {
			c.listed("GetRolePolicy")
			var answer *iam.GetRolePolicyOutput
			if answer, err = api.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String(policy)}); err == nil {
				document = aws.ToString(answer.PolicyDocument)
			}
		}
		if errorCode(err) == CodeCapped {
			through = change.Time
			break
		}
		if err != nil {
			if !c.notSet(err) {
				failures = append(failures, policyReadFailure{operation: operation, err: err})
			}
			continue
		}
		grants, ok := grantsEverything(document)
		if !ok {
			continue
		}
		record := c.settingRecord(target, suffix, name)
		record.Attributes[model.AttrKind] = inlineAdminKind
		record.Attributes[model.AttrAdmin] = yesNo(grants)
		record.Attributes[model.AttrFindingID] = change.ID
		out = append(out, record)
		read[record.ARN] = true
	}
	c.env.meter.windowRead(inlineWindow, 0, 0, 1, through, nil)
	for arn, held := range stored {
		if held.Attributes[model.AttrKind] == inlineAdminKind && !read[arn] && c.now.Sub(checkedAtOf(held)) < inlineVerdictKeep {
			out = append(out, held)
		}
	}
	return out, failures
}
