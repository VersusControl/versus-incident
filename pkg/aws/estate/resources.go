package estate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/VersusControl/versus-incident/pkg/aws/grouping"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
)

// Resource list bounds.
const (
	// DefaultResourcesLimit is a page's size when the query names none.
	DefaultResourcesLimit = 50
	// MaxResourcesLimit is the largest page a query may ask for.
	MaxResourcesLimit = 200
	// MaxResourcesExport is how many rows one export holds.
	MaxResourcesExport = 10000
	// MaxFacetValues is how many values one filter group lists; the rest
	// are counted in Facets.More.
	MaxFacetValues = 200
	// maxFilterValues bounds the values one filter group takes, and
	// maxTagFilters the tag filters one query takes.
	maxFilterValues = 50
	maxTagFilters   = 20
	// Search text is 2 to 200 characters, a tag key search 1 to 100.
	minResourcesText = 2
	maxResourcesText = 200
	maxTagKeyText    = 100
)

// Sort keys of the resource list.
const (
	SortName    = "name"
	SortType    = "type"
	SortAccount = "account"
	SortRegion  = "region"
	SortIssues  = "issues"
)

// Sort directions.
const (
	DirAsc  = "asc"
	DirDesc = "desc"
)

// VPCNone is the VPC filter value of resources in no VPC.
const VPCNone = "none"

// vpcNoneLabel names VPCNone.
const vpcNoneLabel = "No VPC"

// ErrTagValueHidden is a tag value filter on a key whose values the
// tag-value allowlist hides: filtering by them would tell the values.
var ErrTagValueHidden = errors.New("estate: tag value not on the allowlist")

// TagFilter keeps the resources carrying tag Key, with Value when
// HasValue. Key and Value are matched exactly, spaces and "=" included;
// an empty Value matches the empty value AWS allows.
type TagFilter struct {
	Key      string
	Value    string
	HasValue bool
}

// ResourcesQuery selects one page of the resource list. Each filter group
// keeps a resource that matches any of its values; the groups combine. A
// tag filter is a key (the resource has the tag) or a key and value, and
// filters on the same key combine as any of them, on different keys as
// all. Tags holds them as "key" or "key=value", split at the first "=",
// for keys without one; TagFilters holds them as they are.
type ResourcesQuery struct {
	Accounts   []string
	Regions    []string
	Types      []string
	VPCs       []string
	Tags       []string
	TagFilters []TagFilter
	// TagKeyValues are the tag keys whose values the facets list.
	TagKeyValues []string
	// TagKeyText searches the tag keys the facets list, without case:
	// keys only, never values.
	TagKeyText string
	// Text searches the shown name, ID and ARN, without case.
	Text   string
	Sort   string
	Dir    string
	Limit  int
	Cursor string
	// Export reads up to MaxResourcesExport rows in one page.
	Export bool
}

// tagGroup is one tag key and the values it accepts; none accepts any.
type tagGroup struct {
	key    string
	values map[string]bool
}

// parsedQuery is a query checked and ready to match.
type parsedQuery struct {
	ResourcesQuery
	accounts, regions, types, vpcs map[string]bool
	tags                           []tagGroup
	text                           string
	tagKeyText                     string
	after                          *resourcesCursor
}

// Valid refuses a value the list does not know, a malformed account or
// Region, too many values, or search text of the wrong length.
func (query ResourcesQuery) Valid() error {
	_, err := query.parse(nil)
	return err
}

func (query ResourcesQuery) parse(valueAllowed func(string) bool) (parsedQuery, error) {
	out := parsedQuery{ResourcesQuery: query}
	if len(query.Accounts) > MaxScopeAccounts || len(query.Regions) > maxFilterValues || len(query.Types) > maxFilterValues ||
		len(query.VPCs) > maxFilterValues || len(query.Tags)+len(query.TagFilters) > maxTagFilters || len(query.TagKeyValues) > maxTagFilters {
		return out, ErrInvalidQuery
	}
	for _, account := range query.Accounts {
		if !scopeAccountPattern.MatchString(account) {
			return out, ErrInvalidQuery
		}
	}
	for _, region := range query.Regions {
		if region != model.GlobalRegion && !scopeRegionPattern.MatchString(region) {
			return out, ErrInvalidQuery
		}
	}
	for _, values := range [][]string{query.Types, query.VPCs, query.TagKeyValues} {
		for _, value := range values {
			if value == "" || len(value) > 256 {
				return out, ErrInvalidQuery
			}
		}
	}
	out.accounts, out.regions, out.types, out.vpcs = set(query.Accounts), set(query.Regions), set(query.Types), set(query.VPCs)
	filters := make([]TagFilter, 0, len(query.Tags)+len(query.TagFilters))
	for _, raw := range query.Tags {
		key, value, withValue := strings.Cut(raw, "=")
		if withValue && value == "" {
			return out, ErrInvalidQuery
		}
		filters = append(filters, TagFilter{Key: key, Value: value, HasValue: withValue})
	}
	filters = append(filters, query.TagFilters...)
	byKey := map[string]int{}
	anyValue := map[string]bool{}
	for _, filter := range filters {
		if filter.Key == "" || len(filter.Key) > 128 || len(filter.Value) > 256 {
			return out, ErrInvalidQuery
		}
		if filter.HasValue && valueAllowed != nil && !valueAllowed(filter.Key) {
			return out, ErrTagValueHidden
		}
		index, ok := byKey[filter.Key]
		if !ok {
			index = len(out.tags)
			byKey[filter.Key] = index
			out.tags = append(out.tags, tagGroup{key: filter.Key})
		}
		if !filter.HasValue {
			anyValue[filter.Key] = true
			continue
		}
		if out.tags[index].values == nil {
			out.tags[index].values = map[string]bool{}
		}
		out.tags[index].values[filter.Value] = true
	}
	// A key named alone and with values accepts any value.
	for key := range anyValue {
		out.tags[byKey[key]].values = nil
	}
	if query.TagKeyText != "" {
		if utf8.RuneCountInString(query.TagKeyText) > maxTagKeyText {
			return out, ErrInvalidQuery
		}
		out.tagKeyText = strings.ToLower(query.TagKeyText)
	}
	if query.Text != "" {
		length := utf8.RuneCountInString(query.Text)
		if length < minResourcesText || length > maxResourcesText {
			return out, ErrInvalidQuery
		}
		out.text = strings.ToLower(query.Text)
	}
	if out.Sort == "" {
		out.Sort = SortIssues
	}
	switch out.Sort {
	case SortName, SortType, SortAccount, SortRegion, SortIssues:
	default:
		return out, ErrInvalidQuery
	}
	if out.Dir == "" {
		out.Dir = DirAsc
		if out.Sort == SortIssues {
			out.Dir = DirDesc
		}
	}
	if out.Dir != DirAsc && out.Dir != DirDesc {
		return out, ErrInvalidQuery
	}
	maxLimit := MaxResourcesLimit
	if query.Export {
		maxLimit = MaxResourcesExport
	}
	if out.Limit == 0 {
		out.Limit = DefaultResourcesLimit
		if query.Export {
			out.Limit = MaxResourcesExport
		}
	}
	if out.Limit < 1 || out.Limit > maxLimit {
		return out, ErrInvalidQuery
	}
	if query.Cursor != "" {
		cursor, err := decodeResourcesCursor(query.Cursor)
		if err != nil || cursor.Sort != out.Sort || cursor.Dir != out.Dir {
			return out, ErrInvalidQuery
		}
		out.after = &cursor
	}
	return out, nil
}

func set(values []string) map[string]bool {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

// resourcesCursor is the last row of a page: its sort key and ARN. The
// next page starts after it in the same order, whether or not the row is
// still there, so a new read between pages neither repeats nor skips a
// row that stayed.
type resourcesCursor struct {
	Sort string `json:"s"`
	Dir  string `json:"d"`
	Key  string `json:"k"`
	ARN  string `json:"a"`
}

func (cursor resourcesCursor) encode() string {
	data, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeResourcesCursor(text string) (resourcesCursor, error) {
	var cursor resourcesCursor
	if len(text) > 4096 {
		return cursor, ErrInvalidQuery
	}
	data, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return cursor, err
	}
	if err := json.Unmarshal(data, &cursor); err != nil {
		return cursor, err
	}
	if cursor.ARN == "" {
		return cursor, ErrInvalidQuery
	}
	return cursor, nil
}

// ResourceIssues are a resource's open issues: how many, per severity, and
// the most severe. Capped says its account holds more open issues than
// one read takes, so the counts are lower bounds.
type ResourceIssues struct {
	Top        issues.Severity         `json:"top,omitempty"`
	Count      int                     `json:"count"`
	BySeverity map[issues.Severity]int `json:"by_severity"`
	Capped     bool                    `json:"capped"`
}

// ResourceItem is one row of the resource list. Name is empty when the
// resource has no name of its own to show (none, or one the allowlist
// hides): the page then shows the ID alone. Issues is null when the issues
// are not read.
type ResourceItem struct {
	ARN         string          `json:"arn"`
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	TypeLabel   string          `json:"type_label"`
	Account     string          `json:"account"`
	AccountName string          `json:"account_name,omitempty"`
	Region      string          `json:"region"`
	VPC         string          `json:"vpc"`
	Issues      *ResourceIssues `json:"issues"`
}

// FacetValue is one value of a filter group and how many resources it
// would keep with every other filter applied. A null count is not read:
// an account or Region whose first read has not finished.
type FacetValue struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Count *int   `json:"count"`
	// Selected marks a value the request filters on. Every such value is
	// listed, past MaxFacetValues or with no row.
	Selected bool `json:"selected,omitempty"`
}

// TagKeyCount is one tag key and how many listed resources carry it.
type TagKeyCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// ResourceFacets are the filter groups' values. TagValues holds the
// values of the keys the query asked for whose values the allowlist
// shows. More counts, per group, the values past MaxFacetValues.
type ResourceFacets struct {
	Account []FacetValue  `json:"account"`
	Region  []FacetValue  `json:"region"`
	Type    []FacetValue  `json:"type"`
	VPC     []FacetValue  `json:"vpc"`
	TagKeys []TagKeyCount `json:"tag_keys"`
	// TagKeysMatching counts the keys the tag key search matches, every
	// key without one; TagKeysTotal counts every key. Both are over the
	// resources the filters keep, and the listed keys stop at
	// MaxFacetValues.
	TagKeysMatching int                     `json:"tag_keys_matching"`
	TagKeysTotal    int                     `json:"tag_keys_total"`
	TagValues       map[string][]FacetValue `json:"tag_values"`
	More            map[string]int          `json:"more"`
}

// CoverageState is how far one account or Region was read: read, partial
// or not_read, and why when not read in full.
type CoverageState struct {
	Account string `json:"account,omitempty"`
	Name    string `json:"name,omitempty"`
	Region  string `json:"region,omitempty"`
	Read    string `json:"read"`
	Reason  string `json:"reason,omitempty"`
}

// ResourceCoverage is the read state of every account and Region the list
// covers.
type ResourceCoverage struct {
	Accounts []CoverageState `json:"accounts"`
	Regions  []CoverageState `json:"regions"`
}

// ResourceList is one page of the resource list. Total counts every
// resource the filters keep; TotalCapped says an account or Region in it
// was not read in full, so it is a lower bound.
type ResourceList struct {
	Enabled     bool           `json:"enabled"`
	Items       []ResourceItem `json:"items"`
	Total       int            `json:"total"`
	TotalCapped bool           `json:"total_capped"`
	// TotalAll counts what the caller's accounts hold in the account and
	// Region filters, before every other filter; capped like Total.
	TotalAll       int              `json:"total_all"`
	TotalAllCapped bool             `json:"total_all_capped"`
	NextCursor     *string          `json:"next_cursor"`
	Facets         ResourceFacets   `json:"facets"`
	Coverage       ResourceCoverage `json:"coverage"`
	// Regions are the Region picker's choices: the Regions holding at
	// least one resource in the caller's accounts, whatever the filters,
	// so the picker does not shrink while the list is filtered, and every
	// Region the query selects. The global bucket is listed when it holds
	// resources. Sorted, never null.
	Regions []string `json:"regions"`
}

// callerAccounts is the set of accounts the caller may read; nil when it
// may read every account. An empty set reads none.
func callerAccounts(ctx context.Context) map[string]bool {
	scope := core.CallerAccountScope(ctx)
	if scope == nil {
		return nil
	}
	out := make(map[string]bool, len(scope.IDs))
	for _, id := range scope.IDs {
		out[id] = true
	}
	return out
}

// mayRead reports whether a caller set allows account.
func mayRead(allowed map[string]bool, account string) bool {
	return allowed == nil || allowed[account]
}

// listedResources are the resources the Overview card and the resource
// list count: every groupable resource (the members of the groups) of a
// scope account that was read and the caller may read, once each. They
// point into the read's resources, which nobody changes.
func (read estateRead) listedResources(allowed map[string]bool) []*model.Resource {
	seen := make(map[string]bool, len(read.kept))
	out := make([]*model.Resource, 0, len(read.kept))
	for index := range read.kept {
		resource := &read.kept[index]
		// Like the group build, an ARN belongs to the first account that
		// holds it, whether or not that account is in scope.
		if !grouping.Groupable(*resource) || seen[resource.ARN] {
			continue
		}
		seen[resource.ARN] = true
		state := read.byID[resource.Account]
		if !read.selected[resource.Account] || state == nil || state.read == ReadNone || !mayRead(allowed, resource.Account) {
			continue
		}
		out = append(out, resource)
	}
	return out
}

// Facet groups, as bits of the filters a row fails.
const (
	failAccount uint64 = 1 << iota
	failRegion
	failType
	failVPC
	failText
	failTagFirst
)

// listRow is one listed resource with what the list shows and sorts by.
type listRow struct {
	resource  *model.Resource
	id, name  string
	typeKey   string
	region    string
	vpc       string
	account   string
	lowerName string
	// fails holds a bit per filter group the row does not match.
	fails uint64
}

// resourceRegion is the Region a resource is listed in.
func resourceRegion(region string) string {
	if region == "" {
		return model.GlobalRegion
	}
	return region
}

// resourceVPC is the VPC a resource is listed in: a VPC is in itself.
func resourceVPC(resource model.Resource, id string) string {
	if resource.Type == "vpc" {
		return id
	}
	if vpc := resource.Attributes[model.AttrVPC]; vpc != "" {
		return vpc
	}
	return VPCNone
}

// resourceShownID is a resource's ID from its ARN. An ARN too malformed to
// read one from shows its last part rather than a redaction mark.
func resourceShownID(arn string) string {
	id := model.ResourceID(arn)
	if id != model.RedactedValue {
		return id
	}
	trimmed := strings.TrimSpace(arn)
	if index := strings.LastIndexAny(trimmed, "/:"); index >= 0 && index < len(trimmed)-1 {
		return trimmed[index+1:]
	}
	return trimmed
}

// resourceShownName is a resource's own name, empty when it has none to
// show: no name, a hidden one, or the ID the redaction put in its place.
func resourceShownName(resource model.Resource, id string) string {
	name := resource.Name
	if name == "" || name == model.RedactedValue || name == id || name == model.ResourceID(resource.ARN) {
		return ""
	}
	return name
}

// Resources lists the resources the connected accounts' reads hold, one
// page at a time, with the filter groups' values and the read state of
// every account and Region. It reads the same estate view as Overview and
// Topology, so a tag value or name the allowlist hides is never shown,
// searched or counted. A caller limited to some accounts sees only those:
// an account filter outside them keeps nothing and is not echoed.
func (s *Service) Resources(ctx context.Context, query ResourcesQuery) (ResourceList, error) {
	out := ResourceList{Items: []ResourceItem{}, Facets: emptyFacets(), Coverage: ResourceCoverage{Accounts: []CoverageState{}, Regions: []CoverageState{}},
		Regions: []string{}}
	valueAllowed := func(string) bool { return false }
	if s.snapshots != nil {
		valueAllowed = s.snapshots.TagValueAllowed
	}
	parsed, err := query.parse(valueAllowed)
	if err != nil || s.snapshots == nil {
		return out, err
	}
	ctx = s.snapshots.ReadContext(ctx)
	// The list draws nothing: no graph, no groups.
	read, err := s.readWith(ctx, Scope{}, false)
	if err != nil || !read.enabled {
		return out, err
	}
	out.Enabled = true
	allowed := callerAccounts(ctx)
	// An account the caller may not read is dropped from the filter.
	if parsed.accounts != nil {
		kept := map[string]bool{}
		for account := range parsed.accounts {
			if mayRead(allowed, account) {
				kept[account] = true
			}
		}
		parsed.accounts = kept
	}
	regionStates, err := s.regionStates(ctx, read, allowed)
	if err != nil {
		return out, err
	}
	out.Coverage = coverageOf(read, allowed, regionStates)

	rows := s.listRows(read, allowed, parsed)
	matched := make([]*listRow, 0, len(rows))
	for _, row := range rows {
		if row.fails == 0 {
			matched = append(matched, row)
		}
	}
	out.Total = len(matched)
	out.TotalCapped = totalCapped(read, allowed, parsed)
	for _, row := range rows {
		if row.fails&(failAccount|failRegion) == 0 {
			out.TotalAll++
		}
	}
	out.TotalAllCapped = out.TotalCapped
	out.Regions = withSelected(regionsWithResources(read, allowed, s.countsDefaultResources()), query.Regions...)
	out.Facets = facetsOf(read, allowed, parsed, rows, regionStates, valueAllowed)

	tallies := map[string]*issueTally{}
	tally := func(account string) (*issueTally, error) {
		if s.issues == nil {
			return nil, nil
		}
		if found, ok := tallies[account]; ok {
			return found, nil
		}
		counted, err := s.tallyIssues(ctx, account, "", nil)
		if err != nil {
			return nil, err
		}
		tallies[account] = &counted
		return &counted, nil
	}
	keys := make(map[*listRow]string, len(matched))
	for _, row := range matched {
		key, err := sortKey(row, parsed.Sort, tally)
		if err != nil {
			return out, err
		}
		keys[row] = key
	}
	descending := parsed.Dir == DirDesc
	before := func(leftKey, leftARN, rightKey, rightARN string) bool {
		if leftKey != rightKey {
			return (leftKey < rightKey) != descending
		}
		if leftARN != rightARN {
			return (leftARN < rightARN) != descending
		}
		return false
	}
	sort.Slice(matched, func(left, right int) bool {
		return before(keys[matched[left]], matched[left].resource.ARN, keys[matched[right]], matched[right].resource.ARN)
	})
	start := 0
	if parsed.after != nil {
		start = sort.Search(len(matched), func(index int) bool {
			return before(parsed.after.Key, parsed.after.ARN, keys[matched[index]], matched[index].resource.ARN)
		})
	}
	end := min(start+parsed.Limit, len(matched))
	for _, row := range matched[start:end] {
		item := ResourceItem{ARN: row.resource.ARN, ID: row.id, Name: row.name, Type: row.typeKey, TypeLabel: typeLabel(row.typeKey),
			Account: row.account, AccountName: accountName(read, row.account), Region: row.region, VPC: row.vpc}
		counted, err := tally(row.account)
		if err != nil {
			return out, err
		}
		if counted != nil {
			item.Issues = issuesOf(counted, row.resource.ARN)
		}
		out.Items = append(out.Items, item)
	}
	if end < len(matched) && end > start {
		last := matched[end-1]
		next := resourcesCursor{Sort: parsed.Sort, Dir: parsed.Dir, Key: keys[last], ARN: last.resource.ARN}.encode()
		out.NextCursor = &next
	}
	return out, nil
}

func emptyFacets() ResourceFacets {
	return ResourceFacets{Account: []FacetValue{}, Region: []FacetValue{}, Type: []FacetValue{}, VPC: []FacetValue{}, TagKeys: []TagKeyCount{},
		TagValues: map[string][]FacetValue{}, More: map[string]int{}}
}

// listRows shapes every listed resource and marks the filters it fails.
func (s *Service) listRows(read estateRead, allowed map[string]bool, query parsedQuery) []*listRow {
	listed := read.listedResources(allowed)
	// One block of rows, not one allocation each.
	rows := make([]listRow, len(listed))
	out := make([]*listRow, 0, len(listed))
	for index, resource := range listed {
		id := resourceShownID(resource.ARN)
		row := &rows[index]
		*row = listRow{resource: resource, id: id, name: resourceShownName(*resource, id), typeKey: typeKey(*resource),
			region: resourceRegion(resource.Region), account: resource.Account}
		row.vpc = resourceVPC(*resource, id)
		row.lowerName = strings.ToLower(row.name)
		if query.accounts != nil && !query.accounts[row.account] {
			row.fails |= failAccount
		}
		if query.regions != nil && !query.regions[row.region] {
			row.fails |= failRegion
		}
		if query.types != nil && !query.types[row.typeKey] {
			row.fails |= failType
		}
		if query.vpcs != nil && !query.vpcs[row.vpc] {
			row.fails |= failVPC
		}
		if query.text != "" && !strings.Contains(row.lowerName, query.text) && !strings.Contains(strings.ToLower(row.id), query.text) &&
			!strings.Contains(strings.ToLower(resource.ARN), query.text) {
			row.fails |= failText
		}
		for index, filter := range query.tags {
			value, ok := resource.Tags[filter.key]
			if !ok || filter.values != nil && (value == model.RedactedValue || !filter.values[value]) {
				row.fails |= failTagFirst << index
			}
		}
		out = append(out, row)
	}
	return out
}

// sortKey is the text a row sorts by. A row with no name sorts after the
// named ones by its ID; issues sort by the most severe, then the count.
func sortKey(row *listRow, by string, tally func(string) (*issueTally, error)) (string, error) {
	switch by {
	case SortName:
		if row.name == "" {
			return "\U0010FFFF" + strings.ToLower(row.id), nil
		}
		return row.lowerName, nil
	case SortType:
		return strings.ToLower(typeLabel(row.typeKey)) + "\x00" + row.typeKey, nil
	case SortAccount:
		return row.account, nil
	case SortRegion:
		return row.region, nil
	}
	counted, err := tally(row.account)
	if err != nil || counted == nil {
		return "0", err
	}
	top, count := 0, 0
	for severity, n := range counted.severities[row.resource.ARN] {
		top, count = max(top, severity.Rank()), count+n
	}
	return fmt.Sprintf("%d%010d", top, count), nil
}

// issuesOf is one resource's issue chip from its account's tally.
func issuesOf(counted *issueTally, arn string) *ResourceIssues {
	out := &ResourceIssues{BySeverity: map[issues.Severity]int{}, Capped: counted.capped}
	for severity, count := range counted.severities[arn] {
		out.BySeverity[severity] = count
		out.Count += count
		if severity.Rank() > out.Top.Rank() {
			out.Top = severity
		}
	}
	return out
}

func accountName(read estateRead, account string) string {
	if state := read.byID[account]; state != nil {
		return state.scope.Name
	}
	return ""
}

// regionStates reads, per Region the caller's accounts read, how far it
// was read across them: read when every account read it in full, not read
// when none read it, else partial. The units are read once for every
// Region.
func (s *Service) regionStates(ctx context.Context, read estateRead, allowed map[string]bool) (map[string]CoverageState, error) {
	var expected []snapshot.ScopeAccount
	for _, state := range read.accounts {
		if mayRead(allowed, state.scope.Account) {
			expected = append(expected, state.scope)
		}
	}
	perRegion, err := s.snapshots.RegionCoverage(ctx, expected)
	if err != nil {
		return nil, err
	}
	out := make(map[string]CoverageState, len(perRegion))
	for region, accounts := range perRegion {
		state := CoverageState{Region: region}
		readCount, notRead := 0, 0
		for _, account := range accounts {
			switch account.Read {
			case snapshot.AccountRead:
				readCount++
			case snapshot.AccountNotRead:
				notRead++
				if state.Reason == "" {
					state.Reason = account.Reason
				}
			default:
				if account.Reason != "" && state.Reason == "" {
					state.Reason = account.Reason
				}
			}
		}
		switch {
		case len(accounts) == 0:
			continue
		case readCount == len(accounts):
			state.Read, state.Reason = ReadFull, ""
		case notRead == len(accounts):
			state.Read = ReadNone
		default:
			state.Read = ReadPartial
		}
		out[region] = state
	}
	return out, nil
}

func coverageOf(read estateRead, allowed map[string]bool, regions map[string]CoverageState) ResourceCoverage {
	out := ResourceCoverage{Accounts: []CoverageState{}, Regions: []CoverageState{}}
	for _, state := range read.accounts {
		if mayRead(allowed, state.scope.Account) {
			out.Accounts = append(out.Accounts, CoverageState{Account: state.scope.Account, Name: state.scope.Name, Read: state.read, Reason: state.reason})
		}
	}
	for _, state := range regions {
		out.Regions = append(out.Regions, state)
	}
	sort.Slice(out.Regions, func(left, right int) bool { return out.Regions[left].Region < out.Regions[right].Region })
	return out
}

// totalCapped says the total is a lower bound: an account the filters
// keep may not have every resource listed (countsCapped). A Region not
// read leaves each account that reads it with a unit missing, so the
// accounts say it too; a detail read that was capped does not.
func totalCapped(read estateRead, allowed map[string]bool, query parsedQuery) bool {
	for _, state := range read.accounts {
		account := state.scope.Account
		if mayRead(allowed, account) && (query.accounts == nil || query.accounts[account]) && state.countsCapped() {
			return true
		}
	}
	return false
}

// facetsOf counts each filter group's values over the rows that match
// every other group's filter. A Region is listed when the filters keep a
// resource in it, or when it was not read, so its count is unknown, not
// zero; a ticked Region is listed so it can be unticked.
func facetsOf(read estateRead, allowed map[string]bool, query parsedQuery, rows []*listRow, regions map[string]CoverageState,
	valueAllowed func(string) bool) ResourceFacets {
	out := emptyFacets()
	keepsBut := func(row *listRow, own uint64) bool { return row.fails&^own == 0 }
	accounts, regionCounts, types, vpcs := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	tagKeys := map[string]int{}
	for _, row := range rows {
		if keepsBut(row, failAccount) {
			accounts[row.account]++
		}
		if keepsBut(row, failRegion) {
			regionCounts[row.region]++
		}
		if keepsBut(row, failType) {
			types[row.typeKey]++
		}
		if keepsBut(row, failVPC) {
			vpcs[row.vpc]++
		}
		if row.fails == 0 {
			for key := range row.resource.Tags {
				tagKeys[key]++
			}
		}
	}

	var accountValues []FacetValue
	for _, state := range read.accounts {
		account := state.scope.Account
		if !mayRead(allowed, account) {
			continue
		}
		label := state.scope.Name
		if label == "" {
			label = account
		}
		value := FacetValue{Value: account, Label: label}
		if state.read != ReadNone {
			count := accounts[account]
			value.Count = &count
		}
		accountValues = append(accountValues, value)
	}
	out.Account = limitFacet(&out, "account", accountValues, query.accounts, func(string) (FacetValue, bool) {
		// Every account the caller may read is listed already; another
		// one is never echoed.
		return FacetValue{}, false
	})

	var regionValues []FacetValue
	seen := map[string]bool{}
	for region, count := range regionCounts {
		seen[region] = true
		regionValues = append(regionValues, FacetValue{Value: region, Label: region, Count: &count})
	}
	for region, state := range regions {
		if !seen[region] && state.Read == ReadNone {
			regionValues = append(regionValues, FacetValue{Value: region, Label: region})
		}
	}
	out.Region = limitFacet(&out, "region", regionValues, query.regions, func(region string) (FacetValue, bool) {
		value := FacetValue{Value: region, Label: region}
		if state, ok := regions[region]; !ok || state.Read != ReadNone {
			value.Count = new(int)
		}
		return value, true
	})

	var typeValues []FacetValue
	for key, count := range types {
		typeValues = append(typeValues, FacetValue{Value: key, Label: typeLabel(key), Count: &count})
	}
	out.Type = limitFacet(&out, "type", typeValues, query.types, func(key string) (FacetValue, bool) {
		return FacetValue{Value: key, Label: typeLabel(key), Count: new(int)}, true
	})

	var vpcValues []FacetValue
	for vpc, count := range vpcs {
		label := vpc
		if vpc == VPCNone {
			label = vpcNoneLabel
		}
		vpcValues = append(vpcValues, FacetValue{Value: vpc, Label: label, Count: &count})
	}
	out.VPC = limitFacet(&out, "vpc", vpcValues, query.vpcs, func(vpc string) (FacetValue, bool) {
		label := vpc
		if vpc == VPCNone {
			label = vpcNoneLabel
		}
		return FacetValue{Value: vpc, Label: label, Count: new(int)}, true
	})

	out.TagKeysTotal = len(tagKeys)
	for key, count := range tagKeys {
		if query.tagKeyText != "" && !strings.Contains(strings.ToLower(key), query.tagKeyText) {
			continue
		}
		out.TagKeys = append(out.TagKeys, TagKeyCount{Key: key, Count: count})
	}
	out.TagKeysMatching = len(out.TagKeys)
	sort.Slice(out.TagKeys, func(left, right int) bool {
		if out.TagKeys[left].Count != out.TagKeys[right].Count {
			return out.TagKeys[left].Count > out.TagKeys[right].Count
		}
		return out.TagKeys[left].Key < out.TagKeys[right].Key
	})
	if len(out.TagKeys) > MaxFacetValues {
		out.More["tag_keys"] = len(out.TagKeys) - MaxFacetValues
		out.TagKeys = out.TagKeys[:MaxFacetValues]
	}

	for _, key := range query.TagKeyValues {
		if _, done := out.TagValues[key]; done || !valueAllowed(key) {
			continue
		}
		// A key's values are counted with every filter but its own.
		own := uint64(0)
		for index, filter := range query.tags {
			if filter.key == key {
				own |= failTagFirst << index
			}
		}
		counts := map[string]int{}
		for _, row := range rows {
			value, ok := row.resource.Tags[key]
			if ok && value != model.RedactedValue && keepsBut(row, own) {
				counts[value]++
			}
		}
		var values []FacetValue
		for value, count := range counts {
			values = append(values, FacetValue{Value: value, Label: value, Count: &count})
		}
		var selected map[string]bool
		for _, filter := range query.tags {
			if filter.key == key {
				selected = filter.values
			}
		}
		out.TagValues[key] = limitFacet(&out, "tag:"+key, values, selected, func(value string) (FacetValue, bool) {
			return FacetValue{Value: value, Label: value, Count: new(int)}, true
		})
	}
	return out
}

// limitFacet sorts a group's values, the most first and values not read
// last, and keeps MaxFacetValues of them. Every selected value is listed
// too, marked: past the cap, or made by missing when no row holds it
// (missing answers false to list nothing).
func limitFacet(facets *ResourceFacets, group string, values []FacetValue, selected map[string]bool,
	missing func(string) (FacetValue, bool)) []FacetValue {
	present := make(map[string]bool, len(values))
	for index := range values {
		present[values[index].Value] = true
		values[index].Selected = selected[values[index].Value]
	}
	for value := range selected {
		if present[value] {
			continue
		}
		if made, ok := missing(value); ok {
			made.Selected = true
			values = append(values, made)
		}
	}
	sort.Slice(values, func(left, right int) bool {
		a, b := values[left], values[right]
		if (a.Count == nil) != (b.Count == nil) {
			return b.Count == nil
		}
		if a.Count != nil && *a.Count != *b.Count {
			return *a.Count > *b.Count
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		return a.Value < b.Value
	})
	if len(values) > MaxFacetValues {
		listed := values[:MaxFacetValues:MaxFacetValues]
		for _, value := range values[MaxFacetValues:] {
			if value.Selected {
				listed = append(listed, value)
			}
		}
		if more := len(values) - len(listed); more > 0 {
			facets.More[group] = more
		}
		values = listed
	}
	if values == nil {
		values = []FacetValue{}
	}
	return values
}
