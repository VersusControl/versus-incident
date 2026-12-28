package controllers

import (
	"bytes"
	"encoding/csv"
	"errors"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// AWSEstateController serves the read-only Overview and Topology pages. It
// parses the request and shapes the answer; the estate service reads the
// stores, never AWS.
type AWSEstateController struct {
	service *estate.Service
}

// NewAWSEstateController builds the controller. A nil service answers
// enabled=false.
func NewAWSEstateController(service *estate.Service) *AWSEstateController {
	return &AWSEstateController{service: service}
}

// Register mounts the Overview and Topology routes behind the same admin
// chain as the coverage page: the gateway guard and the infrastructure
// view.
func (c *AWSEstateController) Register(router fiber.Router) {
	router.Group("/admin/aws/overview", adminGatewayGuard, requireChangesView).Get("/", c.overview)
	topology := router.Group("/admin/aws/topology", adminGatewayGuard, requireChangesView)
	topology.Get("/", c.topology)
	topology.Get("/search", c.search)
	router.Group("/admin/aws/resources", adminGatewayGuard, requireChangesView).Get("/", c.resources)
}

func awsEstateError(ctx *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, estate.ErrTagValueHidden):
		return ctx.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "a tag value filter needs a tag key on the tag-value allowlist",
			"code": "invalid_query"})
	case errors.Is(err, estate.ErrInvalidQuery):
		return ctx.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "level, account, group, ref, hops and lens must be values the topology knows",
			"code": "invalid_query"})
	case errors.Is(err, estate.ErrNotFound):
		return ctx.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "not in the stored reads", "code": "not_found"})
	case errors.Is(err, snapshot.ErrNoStorage):
		return ctx.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "aws inventory storage not ready", "code": "not_ready"})
	}
	return ctx.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "aws estate could not be read", "code": "internal"})
}

func (c *AWSEstateController) overview(ctx *fiber.Ctx) error {
	if c.service == nil {
		return ctx.JSON(fiber.Map{"enabled": false})
	}
	scope, err := estateScope(ctx)
	if err != nil {
		return awsEstateError(ctx, err)
	}
	view, err := c.service.Overview(ctx.UserContext(), scope)
	if err != nil {
		return awsEstateError(ctx, err)
	}
	return ctx.JSON(view)
}

func (c *AWSEstateController) topology(ctx *fiber.Ctx) error {
	if c.service == nil {
		return ctx.JSON(fiber.Map{"enabled": false})
	}
	scope, err := estateScope(ctx)
	if err != nil {
		return awsEstateError(ctx, err)
	}
	query := estate.TopologyQuery{
		Level: strings.Clone(ctx.Query("level")), Group: strings.Clone(ctx.Query("group")), Ref: strings.Clone(ctx.Query("ref")),
		Accounts: scope.Accounts, Region: scope.Region,
	}
	if len(scope.Accounts) == 1 {
		query.Account = scope.Accounts[0]
	}
	if text := ctx.Query("hops"); text != "" {
		hops, err := strconv.Atoi(text)
		if err != nil || hops < 1 {
			return awsEstateError(ctx, estate.ErrInvalidQuery)
		}
		query.Hops = hops
	}
	if text := ctx.Query("lens"); text != "" {
		for lens := range strings.SplitSeq(text, ",") {
			if lens = strings.TrimSpace(lens); lens != "" {
				query.Lenses = append(query.Lenses, strings.Clone(lens))
			}
		}
		if len(query.Lenses) > 4 {
			return awsEstateError(ctx, estate.ErrInvalidQuery)
		}
	}
	view, err := c.service.Topology(ctx.UserContext(), query)
	if err != nil {
		return awsEstateError(ctx, err)
	}
	return ctx.JSON(view)
}

// estateScope reads the scope bar: account, repeated or comma-separated,
// and region.
func estateScope(ctx *fiber.Ctx) (estate.Scope, error) {
	scope := estate.Scope{Region: strings.Clone(ctx.Query("region"))}
	seen := map[string]bool{}
	for _, value := range ctx.Context().QueryArgs().PeekMulti("account") {
		for account := range strings.SplitSeq(string(value), ",") {
			if account = strings.TrimSpace(account); account != "" && !seen[account] {
				seen[account] = true
				scope.Accounts = append(scope.Accounts, account)
			}
		}
	}
	return scope, scope.Valid()
}

func (c *AWSEstateController) search(ctx *fiber.Ctx) error {
	if c.service == nil {
		return ctx.JSON(fiber.Map{"enabled": false})
	}
	scope, err := estateScope(ctx)
	if err != nil {
		return awsEstateError(ctx, err)
	}
	result, err := c.service.Search(ctx.UserContext(), estate.SearchQuery{Text: strings.Clone(ctx.Query("q")), Scope: scope})
	if err != nil {
		return awsEstateError(ctx, err)
	}
	return ctx.JSON(result)
}

// queryValues reads a repeatable query parameter, each value also split
// on commas when split is set, without blanks or repeats.
func queryValues(ctx *fiber.Ctx, name string, split bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range ctx.Context().QueryArgs().PeekMulti(name) {
		values := []string{string(raw)}
		if split {
			values = strings.Split(string(raw), ",")
		}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" && !seen[value] {
				seen[value] = true
				out = append(out, value)
			}
		}
	}
	return out
}

// exactValues reads a repeatable query parameter as sent: tag keys and
// values may hold commas, "=" and spaces at either end, so nothing is
// split or trimmed. An empty value is refused.
func exactValues(ctx *fiber.Ctx, name string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range ctx.Context().QueryArgs().PeekMulti(name) {
		value := string(raw)
		if value == "" {
			return nil, estate.ErrInvalidQuery
		}
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out, nil
}

// tagValueSeparator parts a tag_value parameter's key from its value. AWS
// allows no tab in a tag key or value, so the split is never ambiguous.
const tagValueSeparator = "\t"

// resourceTagFilters reads the tag filters, each repeatable and exact:
//
//   - tag=<key> or tag=<key>=<value>, split at the first "=", for keys
//     without "=";
//   - tag_key=<key>: the resource carries the key, any key;
//   - tag_value=<key><TAB><value> (the tab sent as %09): the key holds the
//     value, any key; nothing after the tab is the empty value AWS allows.
func resourceTagFilters(ctx *fiber.Ctx, query *estate.ResourcesQuery) error {
	var err error
	if query.Tags, err = exactValues(ctx, "tag"); err != nil {
		return err
	}
	keys, err := exactValues(ctx, "tag_key")
	if err != nil {
		return err
	}
	for _, key := range keys {
		query.TagFilters = append(query.TagFilters, estate.TagFilter{Key: key})
	}
	pairs, err := exactValues(ctx, "tag_value")
	if err != nil {
		return err
	}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, tagValueSeparator)
		if !ok || key == "" {
			return estate.ErrInvalidQuery
		}
		query.TagFilters = append(query.TagFilters, estate.TagFilter{Key: key, Value: value, HasValue: true})
	}
	query.TagKeyValues, err = exactValues(ctx, "tag_key_values")
	return err
}

// resourcesQuery reads the resource list's filters, sort and page.
func resourcesQuery(ctx *fiber.Ctx) (estate.ResourcesQuery, error) {
	query := estate.ResourcesQuery{
		Accounts: queryValues(ctx, "account", true), Regions: queryValues(ctx, "region", true),
		Types: queryValues(ctx, "type", true), VPCs: queryValues(ctx, "vpc", true),
		TagKeyText: strings.TrimSpace(strings.Clone(ctx.Query("tag_key_q"))),
		Text:       strings.TrimSpace(strings.Clone(ctx.Query("q"))), Sort: strings.Clone(ctx.Query("sort")), Dir: strings.Clone(ctx.Query("dir")),
		Cursor: strings.Clone(ctx.Query("cursor")), Export: ctx.Query("format") == "csv",
	}
	if err := resourceTagFilters(ctx, &query); err != nil {
		return query, err
	}
	if format := ctx.Query("format"); format != "" && format != "csv" && format != "json" {
		return query, estate.ErrInvalidQuery
	}
	if text := ctx.Query("limit"); text != "" {
		limit, err := strconv.Atoi(text)
		if err != nil || limit < 1 {
			return query, estate.ErrInvalidQuery
		}
		query.Limit = limit
	}
	if query.Export {
		// An export holds every page of the filters, from the first.
		query.Limit, query.Cursor = estate.MaxResourcesExport, ""
	}
	return query, query.Valid()
}

// answerBadResourceFilters refuses filters, a sort or a page of the resource
// list that the list does not offer, such as a page the list no longer holds.
var answerBadResourceFilters = refusal{fiber.StatusBadRequest, "invalid_query",
	"These filters or this page of the resource list are not valid. Clear the filters, or reload the list."}

func (c *AWSEstateController) resources(ctx *fiber.Ctx) error {
	if c.service == nil {
		return ctx.JSON(fiber.Map{"enabled": false})
	}
	query, err := resourcesQuery(ctx)
	if err == nil {
		var list estate.ResourceList
		if list, err = c.service.Resources(ctx.UserContext(), query); err == nil {
			if !query.Export || !list.Enabled {
				return ctx.JSON(list)
			}
			return writeResourcesCSV(ctx, list)
		}
	}
	if errors.Is(err, estate.ErrInvalidQuery) {
		return answerBadResourceFilters.send(ctx)
	}
	return awsEstateError(ctx, err)
}

// writeResourcesCSV writes the rows the filters keep, at most
// MaxResourcesExport of them; a last line says so when there are more.
// Values are as the list shows them, the hidden ones hidden.
func writeResourcesCSV(ctx *fiber.Ctx, list estate.ResourceList) error {
	rows := [][]string{{"name", "id", "type", "account", "account_name", "region", "vpc", "issues_top", "issues_open", "issues_capped", "arn"}}
	for _, item := range list.Items {
		top, open, capped := "", "", ""
		if item.Issues != nil {
			top, open, capped = csvText(string(item.Issues.Top)), strconv.Itoa(item.Issues.Count), strconv.FormatBool(item.Issues.Capped)
		}
		rows = append(rows, []string{csvText(item.Name), csvText(item.ID), csvText(item.TypeLabel), csvText(item.Account), csvText(item.AccountName),
			csvText(item.Region), csvText(item.VPC), top, open, capped, csvText(item.ARN)})
	}
	if list.Total > len(list.Items) {
		note := "first " + groupThousands(len(list.Items)) + " of " + groupThousands(list.Total) + " resources"
		if list.TotalCapped {
			note = "first " + groupThousands(len(list.Items)) + " of more than " + groupThousands(list.Total) + " resources"
		}
		rows = append(rows, []string{note})
	}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	if err := writer.WriteAll(rows); err != nil {
		return awsEstateError(ctx, err)
	}
	ctx.Set(fiber.HeaderContentType, "text/csv; charset=utf-8")
	ctx.Set(fiber.HeaderContentDisposition, `attachment; filename="aws-resources.csv"`)
	ctx.Set(fiber.HeaderCacheControl, "no-store")
	return ctx.Send(buf.Bytes())
}

// groupThousands writes a count with comma thousands: 48,210.
func groupThousands(n int) string {
	text := strconv.Itoa(n)
	var out strings.Builder
	for index, digit := range text {
		if index > 0 && (len(text)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	return out.String()
}
