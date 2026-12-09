package fakeaws

// Cost Explorer, Budgets, Cost Optimization Hub and Compute Optimizer, driven
// by the awsfix cost data sets (the same builders the cost package's unit
// tests use). Nothing here imports product code: amounts are summed in
// micro-units with the same rounding (half away from zero, six decimals) so a
// sum read through the fixture matches the unit fake to the micro.

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/tests/fixtures/awsfix"
)

// Cost scenarios. Each names one awsfix cost data set and a behaviour.
const (
	ScenarioCostNatSpike      = "cost-nat-spike"
	ScenarioCostCredits       = "cost-credits"
	ScenarioCostOneOffFee     = "cost-one-off-fee"
	ScenarioCostOrganization  = "cost-organization"
	ScenarioCostDeniedAccount = "cost-denied-account"
	ScenarioCostThrottled     = "cost-throttled"
	ScenarioCostCapReached    = "cost-cap-reached"
	ScenarioCostUnavailable   = "cost-unavailable"
	// ScenarioCostNatSpikeTwoNATs adds a second NAT gateway behind the
	// inventory app and refuses resource-level cost, so the NAT line cannot
	// be narrowed to one gateway.
	ScenarioCostNatSpikeTwoNATs = "cost-nat-spike-two-nats"
	// ScenarioCostNewUntaggedDB adds an untagged database on Oct 20 after a
	// full September.
	ScenarioCostNewUntaggedDB = "cost-new-untagged-db"

	// CostDeniedAccount is the member account whose cost calls are denied in
	// cost-denied-account.
	CostDeniedAccount = "333333333333"
)

// costScenarioData maps each cost scenario to its awsfix data set (several
// behaviours share one data set).
var costScenarioData = map[string]string{
	ScenarioCostNatSpike:        awsfix.CostNatSpikeName,
	ScenarioCostCredits:         awsfix.SingleAccountName,
	ScenarioCostOneOffFee:       awsfix.OrganizationName,
	ScenarioCostOrganization:    awsfix.OrganizationName,
	ScenarioCostDeniedAccount:   awsfix.OrganizationName,
	ScenarioCostThrottled:       awsfix.CostNatSpikeName,
	ScenarioCostCapReached:      awsfix.LargeOrganizationName,
	ScenarioCostUnavailable:     awsfix.CostNatSpikeName,
	ScenarioCostNatSpikeTwoNATs: awsfix.CostNatSpikeTwoNATsName,
	ScenarioCostNewUntaggedDB:   awsfix.CostNewUntaggedDBName,
}

// costServices are the billing and savings services this file answers.
var costServices = map[string]bool{"ce": true, "budgets": true, "cost-optimization-hub": true, "compute-optimizer": true}

// costFreeActions are Cost Explorer operations the product treats as free.
var costFreeActions = map[string]bool{"ListCostAllocationTags": true}

// CostScenarioData builds the billing world a cost scenario answers from, or
// nil when the scenario is not a cost scenario. Every call returns a fresh
// value.
func CostScenarioData(scenario string) *awsfix.CostScenario {
	name, ok := costScenarioData[scenario]
	if !ok {
		return nil
	}
	data, _ := awsfix.CostScenarioNamed(name)
	return data
}

// costData is a cost data set expanded into daily rows.
type costData struct {
	*awsfix.CostScenario
	rows []costRow
}

type costRow struct {
	day                                                           time.Time
	account, service, usageType, recordType, team, unit, resource string
	cost, qty                                                     int64
}

var (
	costCacheMu sync.Mutex
	costCache   = map[string]*costData{}
)

func loadCostData(scenario string) (*costData, error) {
	name, ok := costScenarioData[scenario]
	if !ok {
		return nil, fmt.Errorf("not a cost scenario")
	}
	costCacheMu.Lock()
	defer costCacheMu.Unlock()
	if data := costCache[name]; data != nil {
		return data, nil
	}
	data := costData{CostScenario: CostScenarioData(scenario)}
	if envOn(EnvCostExtraIncreases) {
		addCostIncreases(data.CostScenario)
	}
	if strings.TrimSpace(os.Getenv(EnvCostLinkedChange)) != "" {
		// Bill the NAT lines to the world's NAT gateway, so resource-level
		// cost names the gateway the linked route change sends traffic to.
		for i := range data.Series {
			if strings.Contains(data.Series[i].UsageType, "NatGateway") && data.Series[i].ResourceID != "" {
				data.Series[i].ResourceID = "nat-0a1b2c3d"
			}
		}
	}
	shiftCostDates(data.CostScenario, time.Now().UTC())
	start, err1 := time.Parse(time.DateOnly, data.Range.Start)
	end, err2 := time.Parse(time.DateOnly, data.Range.End)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("bad range in %s", name)
	}
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		for _, series := range data.Series {
			var step *awsfix.CostStep
			for index := range series.Steps {
				from, err := time.Parse(time.DateOnly, series.Steps[index].From)
				if err == nil && !day.Before(from) {
					step = &series.Steps[index]
				}
			}
			if step == nil {
				continue
			}
			cost, _ := parseCostMicros(step.Cost)
			var qty int64
			if step.Quantity != "" {
				qty, _ = parseCostMicros(step.Quantity)
			}
			if cost == 0 && qty == 0 {
				continue
			}
			data.rows = append(data.rows, costRow{day, series.Account, series.Service, series.UsageType, series.RecordType, series.Team, series.Unit, series.ResourceID, cost, qty})
		}
	}
	costCache[name] = &data
	return &data, nil
}

// EnvCostMonthShift moves the dated changes of a cost scenario this many
// calendar months later (for example 1 moves the Oct 1-Nov 9 changes to
// Nov 1-Dec 9 and bills the first rates from Oct 1), so a browser stack run
// after the data set's dates still sees an open month with full months
// before it. Unset or 0 keeps the data set's own dates.
const EnvCostMonthShift = "FAKEAWS_COST_MONTH_SHIFT"

// EnvCostStepDays moves the dated changes (not the range) this many more
// days, so they fall inside a change history read back a set number of days.
const EnvCostStepDays = "FAKEAWS_COST_STEP_DAYS"

func costMonthShift() int { return envInt(EnvCostMonthShift) }

func costStepDays() int { return envInt(EnvCostStepDays) }

func envInt(name string) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil {
		return 0
	}
	return value
}

// EnvCostExtraIncreases=1 adds three more cost increases to a data set's
// first account, each from another service and with its own cause: two
// more compute instances behind checkout, a database read replica for
// platform, and more data sent out of object storage.
const EnvCostExtraIncreases = "FAKEAWS_COST_EXTRA_INCREASES"

// addCostIncreases appends the EnvCostExtraIncreases lines. Their dates are
// the data sets' own (October 2026), so a month shift moves them too. With
// EnvCostEndToday on, each starts its own number of days before today
// instead (compute 6, object storage 5, database 4), with a larger step, so
// all three show as increases on any run date.
func addCostIncreases(data *awsfix.CostScenario) {
	if len(data.Series) == 0 {
		return
	}
	account := data.Series[0].Account
	line := func(service, usage, team, unit string, steps ...awsfix.CostStep) awsfix.CostSeries {
		return awsfix.CostSeries{Account: account, Service: service, UsageType: usage, RecordType: "Usage", Team: team, Unit: unit, Steps: steps}
	}
	compute, database, storage := "2026-10-27", "2026-10-29", "2026-10-26"
	computeCost, databaseCost, storageCost := "24.48", "49.92", "13.5"
	if end, err := time.Parse(time.DateOnly, data.Range.End); err == nil && envOn(EnvCostEndToday) {
		// shiftCostDates moves these by (today - end) + EnvCostStepDays, so
		// end - k - stepDays lands k days before today.
		before := func(k int) string { return end.AddDate(0, 0, -k-costStepDays()).Format(time.DateOnly) }
		compute, storage, database = before(6), before(5), before(4)
		computeCost, databaseCost, storageCost = "32.64", "62.4", "36"
	}
	data.Series = append(data.Series,
		line("Amazon Elastic Compute Cloud - Compute", "USE1-BoxUsage:c6i.2xlarge", "checkout", "Hrs",
			awsfix.CostStep{From: "2026-10-01", Cost: "8.16", Quantity: "24"}, awsfix.CostStep{From: compute, Cost: computeCost, Quantity: "72"}),
		line("Amazon Relational Database Service", "USE1-InstanceUsage:db.r6g.2xlarge", "platform", "Hrs",
			awsfix.CostStep{From: "2026-10-01", Cost: "24.96", Quantity: "24"}, awsfix.CostStep{From: database, Cost: databaseCost, Quantity: "48"}),
		line("Amazon Simple Storage Service", "USE1-DataTransfer-Out-Bytes", "platform", "GB",
			awsfix.CostStep{From: "2026-10-01", Cost: "4.5", Quantity: "50"}, awsfix.CostStep{From: storage, Cost: storageCost, Quantity: "150"}),
	)
}

// EnvCostLinkedChange names a cost scenario (for example cost-credits) whose
// NAT increase gets the change that started it: a console change by a
// person, the day before the NAT step, sending the world VPC's default
// route through the NAT gateway (ReplaceRoute on the world route table,
// us-east-1), and the NAT lines are billed to that gateway (nat-0a1b2c3d).
// The step date follows EnvCostMonthShift and EnvCostStepDays. Unset, the
// world serves no such change.
const EnvCostLinkedChange = "FAKEAWS_COST_LINKED_CHANGE"

// costLinkedChange is the EnvCostLinkedChange event for the world account
// and Region, if any.
func costLinkedChange(w world) []trailEvent {
	scenario := strings.TrimSpace(os.Getenv(EnvCostLinkedChange))
	if scenario == "" || w.region != "us-east-1" {
		return nil
	}
	data := CostScenarioData(scenario)
	if data == nil {
		return nil
	}
	shiftCostDates(data, w.now)
	var stepDay time.Time
	for _, line := range data.Series {
		if !strings.Contains(line.UsageType, "NatGateway") || len(line.Steps) < 2 {
			continue
		}
		stepDay, _ = time.Parse(time.DateOnly, line.Steps[len(line.Steps)-1].From)
	}
	if stepDay.IsZero() {
		return nil
	}
	at := stepDay.Add(-7*time.Hour - 42*time.Minute)
	if !at.Before(w.now) {
		return nil
	}
	return []trailEvent{{id: "00000000-0000-0000-0000-0000000000c7", name: "ReplaceRoute", source: "ec2.amazonaws.com", at: at,
		resources: []string{"rtb-0a1b2c3d"},
		document: map[string]any{
			"userIdentity":      map[string]any{"type": "IAMUser", "arn": "arn:aws:iam::" + w.account + ":user/priya.natarajan", "userName": "priya.natarajan"},
			"userAgent":         "AWS Internal",
			"requestParameters": map[string]any{"routeTableId": "rtb-0a1b2c3d", "destinationCidrBlock": "0.0.0.0/0", "natGatewayId": "nat-0a1b2c3d"},
		}}}
}

// EnvCostEndToday=1 moves a cost scenario so its last billed day is the day
// before now, whatever the date (instead of EnvCostMonthShift, which it
// overrides): the steps keep their distance to the end, so a rerun on another
// day sees the same picture. EnvCostStepDays still moves the steps on top.
const EnvCostEndToday = "FAKEAWS_COST_END_TODAY"

// shiftCostDates applies EnvCostEndToday or EnvCostMonthShift, and
// EnvCostStepDays, to a scenario's dates.
func shiftCostDates(data *awsfix.CostScenario, now time.Time) {
	months, days, stepDays := costMonthShift(), 0, costStepDays()
	if envOn(EnvCostEndToday) {
		end, err := time.Parse(time.DateOnly, data.Range.End)
		if err == nil {
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			months, days = 0, int(today.Sub(end).Hours()/24)
		}
	}
	if months != 0 || days != 0 || stepDays != 0 {
		shiftCostMonths(data, months, days, stepDays)
	}
}

// shiftCostMonths moves the scenario's end and its estimated-from day by
// months and days, and every step start after the first day by months and
// days plus stepDays.
func shiftCostMonths(data *awsfix.CostScenario, months, days, stepDays int) {
	shift := func(day string, extra int) string {
		t, err := time.Parse(time.DateOnly, day)
		if err != nil {
			return day
		}
		return t.AddDate(0, months, days+extra).Format(time.DateOnly)
	}
	move := func(day string) string { return shift(day, 0) }
	// The range keeps its first day, so the history grows by the shift: a
	// line that billed from the first day bills from it still, at its first
	// rate, and the months before the moved steps are whole.
	first := data.Range.Start
	data.Range.End = move(data.Range.End)
	if data.PartialFrom != "" {
		data.PartialFrom = move(data.PartialFrom)
	}
	for i := range data.Series {
		for j := range data.Series[i].Steps {
			if data.Series[i].Steps[j].From != first {
				data.Series[i].Steps[j].From = shift(data.Series[i].Steps[j].From, stepDays)
			}
		}
	}
}

// parseCostMicros parses a decimal amount into millionths, rounding half away
// from zero like the product does.
func parseCostMicros(raw string) (int64, error) {
	value := strings.TrimSpace(raw)
	negative := strings.HasPrefix(value, "-")
	value = strings.TrimPrefix(strings.TrimPrefix(value, "-"), "+")
	whole, fraction, _ := strings.Cut(value, ".")
	digits := whole + fraction
	number, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return 0, fmt.Errorf("bad amount %q", raw)
	}
	shift := 6 - len(fraction)
	ten := big.NewInt(10)
	if shift >= 0 {
		number.Mul(number, new(big.Int).Exp(ten, big.NewInt(int64(shift)), nil))
	} else {
		divisor := new(big.Int).Exp(ten, big.NewInt(int64(-shift)), nil)
		quotient, remainder := new(big.Int).QuoRem(number, divisor, new(big.Int))
		if remainder.Lsh(remainder, 1).Cmp(divisor) >= 0 {
			quotient.Add(quotient, big.NewInt(1))
		}
		number = quotient
	}
	if negative {
		number.Neg(number)
	}
	return number.Int64(), nil
}

func formatCostMicros(micros int64) string {
	negative := micros < 0
	if negative {
		micros = -micros
	}
	out := strconv.FormatInt(micros/1_000_000, 10) + "." + fmt.Sprintf("%06d", micros%1_000_000)
	if negative {
		return "-" + out
	}
	return out
}

// costCounters are the billing calls the fixture answered.
type costCounters struct {
	paid  int64
	free  int64
	calls map[string]int64
}

// PaidCostRequests is how many paid Cost Explorer requests reached the
// fixture (every Cost Explorer operation except the free tag listing).
func (s *Server) PaidCostRequests() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cost.paid
}

// CostCalls is the number of answered billing requests per service:Action.
func (s *Server) CostCalls() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int64, len(s.cost.calls))
	for key, value := range s.cost.calls {
		out[key] = value
	}
	return out
}

// SetCostThrottled makes every Cost Explorer request answer
// LimitExceededException (on by default in cost-throttled).
func (s *Server) SetCostThrottled(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.costThrottled = on
}

func (s *Server) costThrottledNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.costThrottled
}

func (s *Server) countCost(request awsRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cost.calls == nil {
		s.cost.calls = map[string]int64{}
	}
	s.cost.calls[request.operation()]++
	if request.service == "ce" {
		if costFreeActions[request.action] {
			s.cost.free++
		} else {
			s.cost.paid++
		}
	}
}

// writeCostOperation answers a billing request in a cost scenario.
func (s *Server) writeCostOperation(writer http.ResponseWriter, request awsRequest) bool {
	if !costServices[request.service] || costScenarioData[request.scenario] == "" {
		return false
	}
	s.countCost(request)
	data, err := loadCostData(request.scenario)
	if err != nil {
		writeErrorFor(writer, request, http.StatusInternalServerError, "InternalFailure", "fixture data unavailable")
		return true
	}
	caller := request.account.ID
	own := standaloneAccount(data.CostScenario)
	switch {
	case request.scenario == ScenarioCostDeniedAccount && caller == CostDeniedAccount:
		writeErrorFor(writer, request, http.StatusBadRequest, "AccessDeniedException",
			"User: arn:aws:sts::"+caller+":assumed-role/versus-reader is not authorized to perform: "+request.operation())
		return true
	case request.scenario == ScenarioCostUnavailable && request.service == "ce":
		writeErrorFor(writer, request, http.StatusBadRequest, "AccessDeniedException", "User not enabled for cost explorer access")
		return true
	case request.scenario == ScenarioCostNatSpikeTwoNATs && request.action == "GetCostAndUsageWithResources":
		writeErrorFor(writer, request, http.StatusBadRequest, "AccessDeniedException",
			"User: arn:aws:sts::"+caller+":assumed-role/versus-reader is not authorized to perform: ce:GetCostAndUsageWithResources")
		return true
	case request.service == "ce" && s.costThrottledNow():
		writeErrorFor(writer, request, http.StatusBadRequest, "LimitExceededException", "Rate exceeded")
		return true
	}

	switch request.service + ":" + request.action {
	case "ce:GetCostForecast":
		writeJSONBody(writer, mustJSON(map[string]any{
			"Total": map[string]string{"Amount": data.Forecast.Mean, "Unit": data.Currency},
			"ForecastResultsByTime": []map[string]string{{"MeanValue": data.Forecast.Mean,
				"PredictionIntervalLowerBound": data.Forecast.Low, "PredictionIntervalUpperBound": data.Forecast.High}},
		}))
	case "ce:GetSavingsPlansCoverage":
		writeJSONBody(writer, mustJSON(map[string]any{"SavingsPlansCoverages": []map[string]any{{
			"Coverage": map[string]string{"SpendCoveredBySavingsPlans": data.Coverage.Covered, "TotalCost": data.Coverage.Total},
		}}}))
	case "ce:ListCostAllocationTags":
		status := "Inactive"
		if data.TagActive {
			status = "Active"
		}
		writeJSONBody(writer, mustJSON(map[string]any{"CostAllocationTags": []map[string]string{{"TagKey": "team", "Type": "UserDefined", "Status": status}}}))
	case "ce:GetCostAndUsage", "ce:GetCostAndUsageWithResources":
		writeJSONBody(writer, mustJSON(s.costAndUsage(data, request, caller, own)))
	case "budgets:DescribeBudgets":
		budgets := []awsfix.Budget{}
		for _, budget := range data.Budgets {
			budget.FilterExpression = expressionAs(budget.FilterExpression, own, caller)
			budgets = append(budgets, budget)
		}
		writeJSONBody(writer, mustJSON(map[string]any{"Budgets": budgets}))
	case "cost-optimization-hub:ListRecommendations":
		items := []awsfix.HubRecommendation{}
		for _, item := range data.Recommendations {
			item.AccountID = accountAs(item.AccountID, own, caller)
			items = append(items, item)
		}
		writeBody(writer, "application/x-amz-json-1.0", http.StatusOK, mustJSON(map[string]any{"items": items}))
	case "compute-optimizer:GetEC2InstanceRecommendations":
		recommendations := []any{}
		for _, item := range data.ComputeOptimizer {
			recommendations = append(recommendations, map[string]any{
				"accountId": accountAs(item.Account, own, caller), "instanceArn": item.InstanceARN, "instanceName": item.Name,
				"currentInstanceType": item.Current, "finding": item.Finding,
				"recommendationOptions": []any{map[string]any{"instanceType": item.Target, "rank": 1,
					"savingsOpportunity": map[string]any{"estimatedMonthlySavings": map[string]any{"currency": "USD", "value": item.Monthly}}}},
			})
		}
		writeCBORBody(writer, http.StatusOK, map[string]any{"instanceRecommendations": recommendations})
	default:
		writeErrorFor(writer, request, http.StatusBadRequest, "UnknownOperationException", "Unsupported billing operation")
	}
	return true
}

// standaloneAccount is the one account of a single-account data set, or ""
// for an Organization data set. Real Cost Explorer answers a standalone
// account's cost to whoever that account is, so the fixture serves these lines
// as the calling account's own: the data set's account ID is only a
// placeholder.
func standaloneAccount(data *awsfix.CostScenario) string {
	if len(data.Names) != 1 {
		return ""
	}
	for id, name := range data.Names {
		if name == "Management" {
			return ""
		}
		for _, series := range data.Series {
			if series.Account != id {
				return ""
			}
		}
		return id
	}
	return ""
}

// accountAs reads the standalone data set's account as the caller.
func accountAs(id, own, caller string) string {
	if own != "" && id == own {
		return caller
	}
	return id
}

// expressionAs copies a budget filter with the standalone account's
// LINKED_ACCOUNT values read as the caller.
func expressionAs(expression *awsfix.Expression, own, caller string) *awsfix.Expression {
	if expression == nil || own == "" {
		return expression
	}
	out := *expression
	if out.Dimensions != nil && out.Dimensions.Key == "LINKED_ACCOUNT" {
		values := make([]string, len(out.Dimensions.Values))
		for index, value := range out.Dimensions.Values {
			values[index] = accountAs(value, own, caller)
		}
		out.Dimensions = &awsfix.KeyValues{Key: out.Dimensions.Key, Values: values}
	}
	if out.Or != nil {
		out.Or = make([]awsfix.Expression, len(expression.Or))
		for index := range expression.Or {
			out.Or[index] = *expressionAs(&expression.Or[index], own, caller)
		}
	}
	return &out
}

type costFilter struct {
	And        []costFilter
	Dimensions *struct {
		Key    string
		Values []string
	}
}

func (filter *costFilter) match(row costRow) bool {
	if filter == nil {
		return true
	}
	for index := range filter.And {
		if !filter.And[index].match(row) {
			return false
		}
	}
	if dimensions := filter.Dimensions; dimensions != nil {
		value := costDimension(row, dimensions.Key)
		for _, want := range dimensions.Values {
			if value == want {
				return true
			}
		}
		return false
	}
	return true
}

func costDimension(row costRow, key string) string {
	switch key {
	case "LINKED_ACCOUNT":
		return row.account
	case "SERVICE":
		return row.service
	case "USAGE_TYPE":
		return row.usageType
	case "RECORD_TYPE":
		return row.recordType
	case "RESOURCE_ID":
		return row.resource
	}
	return ""
}

// costAndUsage aggregates the rows the caller may see the way Cost Explorer
// does. A management account (named "Management" in the data set) sees every
// account; any other caller sees only its own lines. Every day of the open
// month, by the fixture clock, is marked Estimated, like real AWS. A
// standalone data set's lines (own) are served as the caller's.
func (s *Server) costAndUsage(data *costData, request awsRequest, caller, own string) map[string]any {
	var input struct {
		TimePeriod    struct{ Start, End string }
		GroupBy       []struct{ Type, Key string }
		Filter        *costFilter
		NextPageToken *string
	}
	_ = json.Unmarshal(request.body, &input)
	start, _ := time.Parse(time.DateOnly, input.TimePeriod.Start)
	end, _ := time.Parse(time.DateOnly, input.TimePeriod.End)
	resources := request.action == "GetCostAndUsageWithResources"
	management := data.Names[caller] == "Management"
	now := s.clock().UTC()
	openMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	type aggregate struct {
		keys      []string
		cost, qty int64
		unit      string
	}
	byDay := map[time.Time]map[string]*aggregate{}
	accounts := map[string]bool{}
	for _, row := range data.rows {
		row.account = accountAs(row.account, own, caller)
		if row.day.Before(start) || !row.day.Before(end) || !input.Filter.match(row) {
			continue
		}
		if !management && row.account != caller {
			continue
		}
		if resources && row.resource == "" {
			continue
		}
		var keys []string
		for _, group := range input.GroupBy {
			if group.Type == "TAG" {
				keys = append(keys, group.Key+"$"+row.team)
			} else {
				keys = append(keys, costDimension(row, group.Key))
			}
			if group.Key == "LINKED_ACCOUNT" {
				accounts[row.account] = true
			}
		}
		key := strings.Join(keys, "\x00")
		if byDay[row.day] == nil {
			byDay[row.day] = map[string]*aggregate{}
		}
		entry := byDay[row.day][key]
		if entry == nil {
			entry = &aggregate{keys: keys}
			byDay[row.day][key] = entry
		}
		entry.cost += row.cost
		entry.qty += row.qty
		switch {
		case entry.unit == "":
			entry.unit = row.unit
		case entry.unit != row.unit:
			entry.unit = "N/A"
		}
	}
	type flat struct {
		day   time.Time
		group map[string]any
	}
	var all []flat
	var days []time.Time
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		days = append(days, day)
		keys := make([]string, 0, len(byDay[day]))
		for key := range byDay[day] {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			entry := byDay[day][key]
			unit := entry.unit
			if unit == "" {
				unit = "N/A"
			}
			all = append(all, flat{day, map[string]any{"Keys": entry.keys, "Metrics": map[string]any{
				"NetAmortizedCost": map[string]string{"Amount": formatCostMicros(entry.cost), "Unit": data.Currency},
				"UsageQuantity":    map[string]string{"Amount": formatCostMicros(entry.qty), "Unit": unit},
			}}})
		}
	}
	offset := 0
	if input.NextPageToken != nil {
		offset, _ = strconv.Atoi(*input.NextPageToken)
	}
	if offset > len(all) {
		offset = len(all)
	}
	page := all[offset:]
	next := ""
	if data.PageGroups > 0 && len(page) > data.PageGroups {
		page = page[:data.PageGroups]
		next = strconv.Itoa(offset + data.PageGroups)
	}
	groups := map[time.Time][]map[string]any{}
	for _, item := range page {
		groups[item.day] = append(groups[item.day], item.group)
	}
	results := []map[string]any{}
	for _, day := range days {
		if offset > 0 && len(groups[day]) == 0 {
			continue
		}
		dayGroups := groups[day]
		if dayGroups == nil {
			dayGroups = []map[string]any{}
		}
		results = append(results, map[string]any{
			"TimePeriod": map[string]string{"Start": day.Format(time.DateOnly), "End": day.AddDate(0, 0, 1).Format(time.DateOnly)},
			"Groups":     dayGroups,
			"Total":      map[string]any{},
			"Estimated":  !day.Before(openMonth),
		})
	}
	ids := make([]string, 0, len(accounts))
	for id := range accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	attributes := []map[string]any{}
	for _, id := range ids {
		name := data.Names[id]
		if own != "" && id == caller {
			name = data.Names[own]
		}
		if name != "" {
			attributes = append(attributes, map[string]any{"Value": id, "Attributes": map[string]string{"description": name}})
		}
	}
	out := map[string]any{"ResultsByTime": results, "DimensionValueAttributes": attributes, "GroupDefinitions": input.GroupBy}
	if next != "" {
		out["NextPageToken"] = next
	}
	return out
}
