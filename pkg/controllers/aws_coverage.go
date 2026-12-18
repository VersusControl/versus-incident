package controllers

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

// AWSCoverageScope returns the configured accounts and their Regions, read
// from settings at request time. enabled is false when the AWS connector is
// off.
type AWSCoverageScope func(ctx context.Context) (expected []snapshot.ScopeAccount, enabled bool, err error)

// AWSCoverageController serves the read-only coverage page: what the stored
// reads could not cover and why. It reads stores only, never AWS.
type AWSCoverageController struct {
	store  *snapshot.Store
	scope  AWSCoverageScope
	slowed func(ctx context.Context) []collect.SlowedRead
	// withResources lists the Regions holding a resource in the caller's
	// accounts; nil leaves the Region choices to the coverage read.
	withResources func(ctx context.Context) ([]string, error)
}

// AWSCoverageOption adjusts the coverage controller.
type AWSCoverageOption func(*AWSCoverageController)

// WithSlowedReads lists the reads running slower than their normal
// cadence (quiet Regions, the daily call target), with their real
// interval; nil lists none.
func WithSlowedReads(slowed func(ctx context.Context) []collect.SlowedRead) AWSCoverageOption {
	return func(c *AWSCoverageController) { c.slowed = slowed }
}

// WithRegionsWithResources lists the Regions holding at least one resource
// in the caller's accounts. With it the page's Region choices are those
// Regions and the ones with a gap, not every Region the scope reads.
func WithRegionsWithResources(regions func(ctx context.Context) ([]string, error)) AWSCoverageOption {
	return func(c *AWSCoverageController) { c.withResources = regions }
}

// NewAWSCoverageController builds the controller. A nil store answers with
// enabled=false; a nil scope reads the stored units alone.
func NewAWSCoverageController(store *snapshot.Store, scope AWSCoverageScope, options ...AWSCoverageOption) *AWSCoverageController {
	c := &AWSCoverageController{store: store, scope: scope}
	for _, option := range options {
		option(c)
	}
	return c
}

// Register mounts the coverage route behind the same admin chain as the
// Changes page: the gateway guard and the infrastructure view.
func (c *AWSCoverageController) Register(router fiber.Router) {
	g := router.Group("/admin/aws/coverage", adminGatewayGuard, requireChangesView)
	g.Get("/", c.coverage)
}

var (
	coverageAccountPattern = regexp.MustCompile(`^[0-9]{12}$`)
	coverageRegionPattern  = regexp.MustCompile(`^[a-z]{2}(-gov|-iso[a-z]*)?-[a-z]+-[0-9]$`)
)

// awsCoverageResponse is the coverage answer: the summary card, the three
// lists of gaps by outcome and the answers that are not gaps.
//
// Notes are sources that read in full but kept their last judgement, because
// what the judging rests on is not current. They are not gaps and do not
// count in the summary. Each is
// {"source", "accounts": [...], "kept_from": RFC 3339 time, "because", "note"},
// where because is inventory_not_current or changes_not_read and note says
// it in plain words. The list is empty, never null, when there are none.
type awsCoverageResponse struct {
	Enabled  bool                     `json:"enabled"`
	Summary  snapshot.CoverageSummary `json:"summary"`
	NotRead  []snapshot.CoverageRow   `json:"not_read"`
	Capped   []snapshot.CoverageRow   `json:"capped"`
	OffInAWS []snapshot.CoverageRow   `json:"off_in_aws"`
	Notes    []snapshot.CoverageNote  `json:"notes"`
	NotGaps  snapshot.CoverageNotGaps `json:"not_gaps"`
	// Accounts are the read states of the accounts the scope reads, the
	// same as Overview, Topology and Changes give. Regions are the Region
	// picker's choices: the Regions holding a resource or with a gap (a
	// source not read, capped or partial) in the caller's accounts,
	// whatever the account and Region asked for, and the Region asked
	// for. A Region turned off in AWS is never one. Sorted, never null.
	Accounts []snapshot.CoverageAccount `json:"accounts"`
	Regions  []string                   `json:"regions"`
	// SlowedReads are the reads running slower than their normal cadence,
	// each with its real interval: every read of a quiet Region (and its
	// change poll), and the reads the daily call target stretched. Empty,
	// never null, when none is.
	SlowedReads []collect.SlowedRead `json:"slowed_reads"`
}

func (c *AWSCoverageController) coverage(ctx *fiber.Ctx) error {
	if c.store == nil {
		return ctx.JSON(fiber.Map{"enabled": false})
	}
	scope := snapshot.CoverageScope{
		Account: strings.Clone(ctx.Query("account")),
		Region:  strings.Clone(ctx.Query("region")),
	}
	if scope.Account != "" && !coverageAccountPattern.MatchString(scope.Account) {
		return ctx.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "account must be a 12-digit AWS account ID"})
	}
	if scope.Region != "" && !coverageRegionPattern.MatchString(scope.Region) {
		return ctx.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "region must be an AWS Region name"})
	}
	if c.scope != nil {
		expected, enabled, err := c.scope(ctx.UserContext())
		if err != nil {
			return ctx.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "aws settings could not be read"})
		}
		if !enabled {
			return ctx.JSON(fiber.Map{"enabled": false})
		}
		scope.Expected, scope.ExpectedKnown = expected, true
	}
	view, err := c.store.Coverage(ctx.UserContext(), scope)
	if err != nil {
		if errors.Is(err, snapshot.ErrNoStorage) {
			return ctx.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "aws inventory storage not ready"})
		}
		return ctx.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "aws coverage could not be read"})
	}
	notes := view.Notes
	if notes == nil {
		notes = []snapshot.CoverageNote{}
	}
	slowed := []collect.SlowedRead{}
	if c.slowed != nil {
		for _, read := range c.slowed(ctx.UserContext()) {
			if (scope.Account == "" || read.Account == scope.Account) && (scope.Region == "" || read.Region == "" || read.Region == scope.Region) {
				slowed = append(slowed, read)
			}
		}
	}
	regions := view.Regions
	if c.withResources != nil {
		if regions, err = c.regionChoices(ctx.UserContext(), scope); err != nil {
			return ctx.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "aws coverage could not be read"})
		}
	}
	return ctx.JSON(awsCoverageResponse{
		Enabled: true, Summary: view.Summary, NotRead: view.NotRead, Capped: view.Capped, OffInAWS: view.OffInAWS, Notes: notes,
		NotGaps: view.NotGaps, Accounts: view.Accounts, Regions: regions, SlowedReads: slowed,
	})
}

// regionChoices are the named Regions the page has something to show
// for: a resource, or a gap of the Region's own in an account the caller
// may read. A source read once per account (AWS Health, the credential
// report) is not a gap of any one Region, so it adds none. The account
// and Region asked for do not narrow them; the Region asked for is added.
// The global bucket is never offered: the page refuses it as a Region. When
// the resources cannot be read the choices are the gaps and the Region
// asked for, so the page still answers.
func (c *AWSCoverageController) regionChoices(ctx context.Context, scope snapshot.CoverageScope) ([]string, error) {
	set := map[string]bool{}
	withResources, err := c.withResources(ctx)
	if err != nil {
		logging.Debugf("aws coverage: Regions with resources could not be read, offering Regions with gaps only: %s", utils.RedactSecrets(err.Error()))
	}
	for _, region := range withResources {
		if coverageRegionPattern.MatchString(region) {
			set[region] = true
		}
	}
	expected := scope.Expected
	if allowed := core.CallerAccountScope(ctx); allowed != nil {
		expected = nil
		for _, entry := range scope.Expected {
			if slices.Contains(allowed.IDs, entry.Account) {
				expected = append(expected, entry)
			}
		}
	}
	withGaps, err := c.store.RegionsWithOwnGaps(ctx, expected)
	if err != nil {
		return nil, err
	}
	for _, region := range withGaps {
		set[region] = true
	}
	if scope.Region != "" {
		set[scope.Region] = true
	}
	out := make([]string, 0, len(set))
	for region := range set {
		out = append(out, region)
	}
	sort.Strings(out)
	return out, nil
}
