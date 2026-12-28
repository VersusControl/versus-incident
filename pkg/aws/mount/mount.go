// Package mount wires the AWS connector, its collectors, the Changes page
// and FinOps onto one router, over one storage provider and one org scope.
// Every binary that serves the AWS pages calls Mount, so the open-source
// build and a licensed build run the same setup and serve the same routes.
package mount

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gofiber/fiber/v2"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/aws/callcost"
	awscollect "github.com/VersusControl/versus-incident/pkg/aws/collect"
	awscost "github.com/VersusControl/versus-incident/pkg/aws/cost"
	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	awslimit "github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/optin"
	awssettings "github.com/VersusControl/versus-incident/pkg/aws/settings"
	awssnapshot "github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot/alarmsuspect"
	c "github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/controllers"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/finops"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// DefaultDeployment names the deployment's cost signal source.
const DefaultDeployment = "default"

// ErrInvalidCostOptions is a cost adapter that refused its boot options.
var ErrInvalidCostOptions = errors.New("aws cost: invalid options")

// Deps are what the AWS surface needs from the binary that mounts it.
type Deps struct {
	// Store holds every AWS and FinOps record. A licensed build passes its
	// org-scoped provider; the typed stores it must forward are listed in
	// the package documentation of Mount.
	Store storage.Provider
	// Scope is where records are written and read from. The zero value is
	// the open-source default org.
	Scope tenancy.OrgScope
	// Config is the boot configuration. The live configuration, once
	// loaded, wins on every read.
	Config *c.Config
	// Router is the /api group the admin routes mount under.
	Router fiber.Router
	// HTTPClient overrides the AWS transport for every AWS call. Nil keeps
	// the hardened default; only a test build sets it.
	HTTPClient aws.HTTPClient
	// Deployment names the cost signal source; empty is DefaultDeployment.
	Deployment string
	// ChangesLimits returns the Changes window and compare limits, read on
	// every request. Nil is the open-source 24 h for both.
	ChangesLimits func() awssnapshot.ChangesLimits
	// FinOpsOptions returns the licensed FinOps options. Nil is the
	// open-source set: every licensed option off.
	FinOpsOptions func() finops.EditionOptions
	// CostStorageRetentionMonths returns how many months of cost lines are
	// stored, read at every refresh. It decides what the refresh deletes, so
	// a licensed build feeds it from its storage setting whether or not the
	// license is current. Nil is the open-source 13. What the page shows
	// follows FinOpsOptions().RetentionMonths instead.
	CostStorageRetentionMonths func() int
	// Clock is the time the collection cost card reads at. Nil is the
	// wall clock; a test pins it.
	Clock func() time.Time
}

// Mounted is the AWS surface Mount built: the parts the binary starts and
// waits for, and the ones a licensed build extends.
type Mounted struct {
	Settings   *awssettings.Service
	Snapshots  *awssnapshot.Store
	Collectors *awscollect.Scheduler
	Limiter    *awslimit.Manager
	Changes    *awssnapshot.ChangeFeed
	Cost       *awscost.Scheduler
	FinOps     *awscost.Backend
	// Issues evaluates the issue rules after collector writes; nil when
	// the provider has no issue tables.
	Issues *issues.Evaluator
	// IssueActions are the user's writes on issues; nil with Issues.
	IssueActions *issues.Actions
	// Estate answers Overview and Topology from the stores; the agent
	// tools read the same service.
	Estate *estate.Service
	// HTTPClient is the AWS transport override every AWS caller shares.
	HTTPClient aws.HTTPClient

	deployment       string
	finOpsOptions    func() finops.EditionOptions
	storageRetention func() int
	// written is told about every unit write of the snapshot store.
	written *writeHook
	// accountsChanged is told when an account is removed or reads fewer
	// Regions.
	accountsChanged *changeHook
}

// Mount builds the AWS connector, its collectors, the Changes feed and the
// FinOps cost refresh, registers every /api/admin/aws route on deps.Router,
// and binds the agent's AWS, Changes and FinOps tools. Nothing starts until
// Start.
//
// deps.Store is discovered for these optional capabilities; a provider that
// lacks one degrades that feature exactly as the file backend does:
// storage.AWSInventoryStore, storage.AWSChangeFeedStore,
// storage.AWSUnitHistoryStore, storage.AWSAccountLabelStore,
// storage.AWSGroupCorrectionStore, storage.AWSCallCountStore (the call
// ledger), storage.AWSIssueStore (the issues), storage.AWSRetentionSweeper,
// storage.FinOpsStore, storage.FinOpsSavingDecisionStore,
// storage.FinOpsSavingDecisionSubjects, storage.FinOpsRollupStore,
// storage.SessionLocker (the change-pair, cost refresh and issue
// evaluation locks),
// storage.SessionLockVerifier and storage.BlobCAS. The Changes preferences
// are a blob under settings/aws-changes-preferences/.
func Mount(deps Deps) (*Mounted, error) {
	if deps.Store == nil || deps.Config == nil || deps.Router == nil {
		return nil, errors.New("aws mount: store, config and router are required")
	}
	if deps.Scope.Write == "" {
		deps.Scope = tenancy.DefaultOrgScope()
	}
	deps.Scope = deps.Scope.Normalized()
	if deps.Deployment == "" {
		deps.Deployment = DefaultDeployment
	}
	mounted := mountConnector(deps)
	mounted.deployment = deps.Deployment
	mounted.finOpsOptions = deps.FinOpsOptions
	mounted.storageRetention = deps.CostStorageRetentionMonths
	agent.ConfigureAWS(func() *awssettings.Service { return mounted.Settings })
	mounted.Changes = mountChanges(deps, mounted)
	mountCoverage(deps, mounted)
	mountAccountLabels(deps)
	mountGroupCorrections(deps, mounted)
	mountCollectionCost(deps, mounted)
	mountIssues(deps, mounted)
	mountEstate(deps, mounted)
	cost, backend, err := mountFinOps(deps, mounted)
	if err != nil {
		return nil, err
	}
	mounted.Cost, mounted.FinOps = cost, backend
	return mounted, nil
}

// Start runs the settings health loop, the collectors and the cost refresh
// until ctx ends.
func (m *Mounted) Start(ctx context.Context) {
	m.Settings.Start(ctx)
	m.Collectors.Start(ctx)
	m.Cost.Start(ctx)
	if m.Issues != nil {
		m.Issues.Start(ctx)
	}
}

// Wait waits, after the context given to Start ended, for the collectors,
// the cost refresh and the issue evaluation to stop, so storage is not closed
// under a write. All three share the one deadline of ctx: the caller passes
// its shutdown budget, and Wait never holds shutdown past it. It logs
// whichever did not stop in time.
func (m *Mounted) Wait(ctx context.Context) {
	type part struct {
		stopped <-chan struct{}
		warning string
	}
	parts := []part{
		{m.Collectors.Stopped(), "aws collect: collectors did not stop before the shutdown deadline; the last collection may be incomplete"},
		{m.Cost.Stopped(), "aws cost: refresh did not stop before the shutdown deadline; the last cost refresh may be incomplete"},
	}
	if m.Issues != nil {
		parts = append(parts, part{m.Issues.Stopped(), "aws issues: evaluation did not stop before the shutdown deadline; the issue list may miss the last evaluation"})
	}
	for _, p := range parts {
		if !waitForStop(ctx, p.stopped) {
			logging.Warnf("%s", p.warning)
		}
	}
}

// FinOpsOptions returns the FinOps options in force: the licensed build's,
// or the open-source set.
func (m *Mounted) FinOpsOptions() finops.EditionOptions {
	if m == nil || m.finOpsOptions == nil {
		return finops.DefaultEditionOptions()
	}
	return m.finOpsOptions().Effective()
}

// CostStorageRetentionMonths is how many months of cost lines the refresh
// keeps: the licensed build's storage setting, or the open-source 13.
func (m *Mounted) CostStorageRetentionMonths() int {
	if m == nil || m.storageRetention == nil {
		return finops.DefaultCostRetentionMonths
	}
	return max(m.storageRetention(), finops.DefaultCostRetentionMonths)
}

// costVisibleMonths is how many months reads reach: the edition's
// retention, which follows the license.
func (m *Mounted) costVisibleMonths() int { return m.FinOpsOptions().RetentionMonths }

// waitForStop waits for done or the end of ctx, whichever comes first, and
// reports whether done closed.
func waitForStop(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// liveAWS reads the live connector config, falling back to the boot config
// before the global one is loaded.
func liveAWS(boot *c.Config) func() c.AWSConnectorConfig {
	return func() c.AWSConnectorConfig {
		if live := c.GetConfigOrNil(); live != nil {
			return live.Connectors.AWS
		}
		return boot.Connectors.AWS
	}
}

// mountConnector mounts the AWS connector's admin surface and builds the
// snapshot store and collectors behind it. The probes and the collectors
// share one limiter.
func mountConnector(deps Deps) *Mounted {
	cfg, store, scope := deps.Config, deps.Store, deps.Scope
	// Principals masked for display are matched on a keyed hash; the key
	// is the deployment's own, made once.
	keys := &principalKeyLoader{store: store, warnf: logging.Warnf, debugf: logging.Debugf}
	keys.ensure()
	limiter := awslimit.NewManager(cfg.Connectors.AWS.Budgets.MaxRequestsPerSecond)
	// One Region opt-in status per account, shared by the health check and
	// the collectors, so the account is not read twice.
	regionStatus := optin.NewResolver()
	current := liveAWS(cfg)
	if warning := cfg.Connectors.AWS.Collect.HistoryHorizonWarning(); warning != "" && cfg.Connectors.AWS.Enable {
		log.Printf("aws collect: %s", warning)
	}
	var service *awssettings.Service
	written := &writeHook{}
	accountsChanged := &changeHook{}
	regionSettings := awssettings.NewStore(store, scope)
	snapshots := awssnapshot.New(store, scope, awssnapshot.WithAfterWrite(written.notify), awssnapshot.WithConnectedAccounts(func(ctx context.Context) (map[string]bool, bool) {
		// What an inherited organization keeps for an account that is no
		// longer connected stays hidden; an unknown list hides nothing.
		if service == nil {
			return nil, false
		}
		return service.ConnectedAccountSet(ctx)
	}), awssnapshot.WithRegionScope(func(context.Context) ([]awssnapshot.ScopeAccount, bool, error) {
		// The change list's Settings scope, so the change reads behind
		// suspects drop the Regions Settings found not enabled as the
		// change list does.
		conn := current()
		if service == nil || !conn.Enable {
			return nil, false, nil
		}
		return changeScope((&Mounted{Settings: service}).accounts(regionSettings), scope.Write, conn)
	}), awssnapshot.WithTagAllowlist(func() []string {
		// The same effective allowlist the collectors redact with at write.
		if service == nil {
			return awssettings.DefaultTagValueAllowlist()
		}
		return service.TagValueAllowlist()
	}), awssnapshot.WithOptions(func() awssnapshot.Options {
		connector := current()
		return awssnapshot.Options{
			MaxGenerations: connector.Collect.MaxGenerations(),
			GenerationsFor: func(service string) int {
				switch awscollect.KindOf(service) {
				case awscollect.KindHealth:
					return connector.Collect.HealthMaxGenerations()
				case awscollect.KindInventory:
					return connector.Collect.InventoryMaxGenerations()
				}
				return connector.Collect.MaxGenerations()
			},
			MaxAge:          connector.Collect.MaxAge(),
			ChangeRetention: connector.Collect.ChangeRetention(),
			AppSources:      connector.Applications.EffectiveSources(),
			FailureKeep:     connector.Collect.ChangeFailureKeep(),
		}
	}))
	ledger, hasLedger := storage.AWSCallCountsOf(store)
	collectorOptions := []awscollect.Option{}
	if hasLedger {
		// The ledger is evidence of cost, not part of the read: a write
		// that fails is skipped and the next run writes its own hour.
		collectorOptions = append(collectorOptions, awscollect.WithCallLedger(func(ctx context.Context, counts []storage.AWSCallCount) error {
			return ledger.AddAWSCallCounts(ctx, scope, counts)
		}))
	}
	collector := awscollect.New(snapshots, limiter, append(collectorOptions,
		awscollect.WithHTTPClient(deps.HTTPClient),
		awscollect.WithRegionStatus(regionStatus),
		awscollect.WithLogger(log.Printf),
		awscollect.WithAccountHealth(collectAccountHealth(awssettings.NewStore(store, scope), scope.Write)),
		awscollect.WithOptions(func() awscollect.Options {
			collect := current().Collect
			return awscollect.Options{
				TagAllowlist: service.TagValueAllowlist(),
				// Generating the credential report is optional data.
				GenerateCredentialReport: current().OptionalData.CredentialReport,
				// Security Hub's failed controls are optional data too.
				SecurityHub:      current().OptionalData.SecurityHub,
				AppTagKeys:       current().Applications.EffectiveTagKeys(),
				ChangeLookback:   collect.ChangeLookback(),
				ChangeOverlap:    collect.ChangeOverlap(),
				HealthInterval:   collect.HealthInterval(),
				ChangesInterval:  collect.ChangesInterval(),
				ChangePageBudget: collect.Changes.PageBudget,
				RoutineEvents:    collect.ChangeRoutineEvents(),
				FailureKeep:      collect.ChangeFailureKeep(),
				CallBudgets:      current().Budgets.CycleBudgets(),
			}
		}),
	)...)
	schedulerOptions := []awscollect.SchedulerOption{
		awscollect.WithAccounts(func(ctx context.Context) ([]string, error) {
			// A secret that failed to load is tried again each cycle.
			keys.ensure()
			return service.AccountIDs(ctx)
		}),
	}
	if hasLedger {
		schedulerOptions = append(schedulerOptions, awscollect.WithCallTarget(
			func() int { return current().Budgets.DailyCallTarget() },
			func(ctx context.Context, since time.Time) (map[string]int64, error) {
				return callcost.SteadyTotals(ctx, ledger, scope, since.Add(24*time.Hour))
			}),
			awscollect.WithCallHistory(func(ctx context.Context, since time.Time) (map[string]awscollect.CallHistory, error) {
				return callcost.History(ctx, ledger, scope, since.Add(24*time.Hour))
			}),
			awscollect.WithSteadyWindow(func(ctx context.Context, from, to time.Time) (map[string]int64, error) {
				return callcost.SteadyBetween(ctx, ledger, scope, from, to)
			}),
			awscollect.WithCallWindow(func(ctx context.Context, from, to time.Time) (map[string]int64, error) {
				return callcost.CallsBetween(ctx, ledger, scope, from, to)
			}, func(ctx context.Context, account string) (time.Time, bool, error) {
				return callcost.FirstRecord(ctx, ledger, scope, account, time.Now())
			}))
	}
	scheduler := awscollect.NewScheduler(collector,
		func(ctx context.Context) []awscollect.Target {
			targets := service.CollectTargets(ctx)
			out := make([]awscollect.Target, 0, len(targets))
			for _, target := range targets {
				out = append(out, awscollect.Target{AccountID: target.AccountID, Regions: target.Regions, Credentials: target.Credentials,
					ReaderRole: target.ReaderRole})
			}
			return out
		},
		func() awscollect.Intervals { return CollectIntervals(current().Collect) },
		func() bool {
			connector := current()
			return connector.Enable && connector.Collect.Enable
		},
		schedulerOptions...,
	)
	service = awssettings.NewService(
		awssettings.NewStore(store, scope),
		awssettings.WithConfig(func() c.AWSConnectorConfig { return current() }),
		awssettings.WithLimiter(limiter),
		awssettings.WithRegionStatus(regionStatus),
		awssettings.WithAIInfo(awssettings.AIInfo{Enabled: cfg.Agent.AI.Enable, Provider: cfg.Agent.AI.Provider, Model: cfg.Agent.AI.Model}),
		awssettings.WithSnapshots(snapshots),
		awssettings.WithAccountAdded(scheduler.Trigger),
		awssettings.WithAccountsChanged(accountsChanged.notify),
		awssettings.WithHTTPClient(deps.HTTPClient),
	)
	controllers.NewAWSSettingsController(service).Register(deps.Router)
	return &Mounted{Settings: service, Snapshots: snapshots, Collectors: scheduler, Limiter: limiter, HTTPClient: deps.HTTPClient,
		written: written, accountsChanged: accountsChanged}
}

// accounts is where the request-path scopes read the account list: the
// settings service's listing, kept until the account revision changes.
func (m *Mounted) accounts(store *awssettings.Store) accountSource {
	source := accountSource{store: store}
	if m != nil && m.Settings != nil {
		settings := m.Settings
		source.stored = func() ([]awssettings.AccountRecord, error) { return settings.StoredAccounts(context.Background()) }
	}
	return source
}

// CollectIntervals maps the collector block onto the scheduler's
// cadences.
func CollectIntervals(collect c.AWSCollectConfig) awscollect.Intervals {
	return awscollect.Intervals{
		Inventory:        collect.InventoryInterval(),
		Health:           collect.HealthInterval(),
		Changes:          collect.ChangesInterval(),
		HealthHot:        collect.HealthHotInterval(),
		Identity:         collect.IdentityInterval(),
		Policies:         collect.PoliciesInterval(),
		Trails:           collect.TrailsInterval(),
		RegionsOff:       collect.RegionsOffInterval(),
		CredentialReport: collect.CredentialReportInterval(),
		Findings:         collect.FindingsInterval(),
	}
}

// mountCollectionCost mounts the Settings collection cost card over the
// call ledger and the snapshot store. The connected accounts come from
// settings at request time; nothing calls AWS. A provider without the
// ledger answers with no calls and the estimates it can still give.
func mountCollectionCost(deps Deps, mounted *Mounted) {
	current := liveAWS(deps.Config)
	settingsStore := awssettings.NewStore(deps.Store, deps.Scope)
	ledger, _ := storage.AWSCallCountsOf(deps.Store)
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	controllers.NewAWSCollectionCostController(func(context.Context) (callcost.Inputs, bool, error) {
		conn := current()
		if !conn.Enable || mounted.Snapshots == nil {
			return callcost.Inputs{}, false, nil
		}
		expected, _, err := coverageScope(mounted.accounts(settingsStore), deps.Scope.Write, conn, clock)
		if err != nil {
			return callcost.Inputs{}, true, err
		}
		accounts := make([]string, 0, len(expected))
		for _, account := range expected {
			accounts = append(accounts, account.Account)
		}
		return callcost.Inputs{
			Ledger: ledger, Scope: deps.Scope, Snapshots: mounted.Snapshots, Accounts: accounts,
			Budgets: conn.Budgets.CycleBudgets(), CallsPerDay: conn.Budgets.DailyCallTarget(), Now: clock(),
			Stretched:         mounted.Collectors.Stretched,
			Plans:             mounted.Collectors.Plans,
			LedgerFailedSince: mounted.Collectors.Collector().LedgerFailedSince,
			DailyBudgets:      mounted.Collectors.DailyBudgets,
		}, true, nil
	}).Register(deps.Router)
}

// mountChanges mounts the read-only Changes page over the snapshot store.
// The expected scope is the configured accounts and regions, read from
// settings at request time, so a region added a moment ago shows as not yet
// read rather than as quiet.
func mountChanges(deps Deps, mounted *Mounted) *awssnapshot.ChangeFeed {
	current := liveAWS(deps.Config)
	scope := deps.Scope
	settingsStore := awssettings.NewStore(deps.Store, scope)
	feed := awssnapshot.NewChangeFeed(mounted.Snapshots,
		awssnapshot.WithSuspectEngine(alarmsuspect.New(mounted.Snapshots)),
		awssnapshot.WithScope(func(context.Context) ([]awssnapshot.ScopeAccount, bool, error) {
			conn := current()
			if !conn.Enable {
				return nil, true, nil
			}
			return changeScope(mounted.accounts(settingsStore), scope.Write, conn)
		}),
		awssnapshot.WithFeedOptions(func() awssnapshot.FeedOptions {
			collect := current().Collect
			return awssnapshot.FeedOptions{
				Lookback:    collect.ChangeLookback(),
				Overlap:     collect.ChangeOverlap(),
				Interval:    collect.ChangesInterval(),
				BurstWindow: collect.ChangeBurstWindow(),
				BurstMin:    collect.ChangeBurstMin(),
				ReadCap:     collect.ChangeReadCap(),
			}
		}),
		awssnapshot.WithChangesLimits(deps.ChangesLimits),
		// The answer's coverage block reads the coverage page's scope, so
		// Changes counts accounts and Regions as the other AWS pages do.
		awssnapshot.WithCoverageScope(func(context.Context) ([]awssnapshot.ScopeAccount, bool, error) {
			conn := current()
			if !conn.Enable {
				return nil, false, nil
			}
			expected, _, err := coverageScope(mounted.accounts(settingsStore), scope.Write, conn, time.Now)
			return expected, true, err
		}),
	)
	controllers.NewAWSChangesController(feed).WithPreferences(awssnapshot.NewChangePreferenceStore(deps.Store)).Register(deps.Router)
	// The agent's get_aws_changes tool and the recent_changes feed answer
	// from the same change list as the page.
	agent.ConfigureAWSChanges(changeListFor(current, feed))
	return feed
}

// mountCoverage mounts the read-only coverage route over the snapshot
// store. The expected accounts and their Regions come from settings at
// request time, by the same Region rule the collectors read with.
func mountCoverage(deps Deps, mounted *Mounted) {
	current := liveAWS(deps.Config)
	settingsStore := awssettings.NewStore(deps.Store, deps.Scope)
	controllers.NewAWSCoverageController(mounted.Snapshots, func(context.Context) ([]awssnapshot.ScopeAccount, bool, error) {
		conn := current()
		if !conn.Enable {
			return nil, false, nil
		}
		expected, _, err := coverageScope(mounted.accounts(settingsStore), deps.Scope.Write, conn, time.Now)
		return expected, true, err
	}, controllers.WithSlowedReads(func(ctx context.Context) []awscollect.SlowedRead {
		if mounted.Collectors == nil {
			return nil
		}
		return mounted.Collectors.SlowedReads(ctx)
	}), controllers.WithRegionsWithResources(func(ctx context.Context) ([]string, error) {
		// The estate service is mounted after this route; it is read at
		// request time.
		if mounted.Estate == nil {
			return []string{}, nil
		}
		return mounted.Estate.RegionsWithResources(ctx)
	})).Register(deps.Router)
}

// mountEstate mounts the Overview and Topology routes over one estate
// service. It reads the same coverage scope as the coverage page, the
// issues the Issues page reads, and the Changes feed; nothing calls AWS.
func mountEstate(deps Deps, mounted *Mounted) {
	current := liveAWS(deps.Config)
	settingsStore := awssettings.NewStore(deps.Store, deps.Scope)
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	options := []estate.Option{estate.WithIssues(mounted.IssueActions), estate.WithChangeFeed(mounted.Changes), estate.WithClock(clock),
		estate.WithDefaultResourcesCounted(func() bool { return current().Collect.CountDefaultResources })}
	if labels, ok := storage.AWSAccountLabelsOf(deps.Store); ok {
		options = append(options, estate.WithAccountLabels(labels))
	}
	if corrections, ok := storage.AWSGroupCorrectionsOf(deps.Store); ok {
		options = append(options, estate.WithGroupCorrections(corrections))
	}
	mounted.Estate = estate.New(mounted.Snapshots, deps.Scope, func(context.Context) ([]awssnapshot.ScopeAccount, bool, error) {
		conn := current()
		if !conn.Enable {
			return nil, false, nil
		}
		expected, _, err := coverageScope(mounted.accounts(settingsStore), deps.Scope.Write, conn, clock)
		return expected, true, err
	}, options...)
	controllers.NewAWSEstateController(mounted.Estate).Register(deps.Router)
}

// mountAccountLabels mounts the account label routes over the provider's
// label store. A provider without one answers reads with enabled=false.
func mountAccountLabels(deps Deps) {
	var store storage.AWSAccountLabelStore
	if labels, ok := storage.AWSAccountLabelsOf(deps.Store); ok {
		store = labels
	}
	controllers.NewAWSAccountLabelsController(store, deps.Scope).Register(deps.Router)
}

// mountGroupCorrections mounts the group correction routes over the
// provider's correction store. Each correction's status is read by
// grouping the stored inventory of the connected accounts; nothing calls
// AWS. A provider without the store answers reads with enabled=false.
func mountGroupCorrections(deps Deps, mounted *Mounted) {
	var store storage.AWSGroupCorrectionStore
	if corrections, ok := storage.AWSGroupCorrectionsOf(deps.Store); ok {
		store = corrections
	}
	current := liveAWS(deps.Config)
	settingsStore := awssettings.NewStore(deps.Store, deps.Scope)
	inventory := func(ctx context.Context) ([]model.Resource, []string, bool, error) {
		conn := current()
		if !conn.Enable || mounted.Snapshots == nil {
			return nil, nil, false, nil
		}
		expected, _, err := coverageScope(mounted.accounts(settingsStore), deps.Scope.Write, conn, time.Now)
		if err != nil {
			return nil, nil, false, err
		}
		accounts := make([]string, 0, len(expected))
		for _, account := range expected {
			accounts = append(accounts, account.Account)
		}
		result, err := mounted.Snapshots.Resources(ctx, awssnapshot.Query{})
		if err != nil {
			return nil, nil, false, err
		}
		return result.Resources, accounts, true, nil
	}
	controllers.NewAWSGroupCorrectionsController(store, deps.Scope, inventory).Register(deps.Router)
}

// CostOptions maps the connector configuration onto one cost refresh's
// options. Cost calls share the connector's limiter, inventory and AWS
// transport, so a test build redirects them with every other AWS call;
// otherwise the cost adapter keeps its hardened default client.
func (m *Mounted) CostOptions(conn c.AWSConnectorConfig, targets []awscost.Target, allowlist []string) awscost.Options {
	deployment := m.deployment
	if deployment == "" {
		deployment = DefaultDeployment
	}
	opts := awscost.FromConfig(conn, targets, allowlist, deployment)
	opts.Limiter = m.Limiter
	opts.Inventory = m.Snapshots
	opts.RetentionMonths = m.CostStorageRetentionMonths
	opts.VisibleMonths = m.costVisibleMonths
	if m.HTTPClient != nil {
		opts.HTTPClient = m.HTTPClient
	}
	return opts
}

// mountFinOps mounts the FinOps routes, binds the read-only FinOps agent
// tools and builds the once-a-day cost refresh. Cost is read only when the
// AWS connector and its Cost Explorer opt-in are both on; otherwise the
// routes answer enabled=false and nothing calls AWS. New increases go
// through the existing alert path once each.
func mountFinOps(deps Deps, connector *Mounted) (*awscost.Scheduler, *awscost.Backend, error) {
	current := liveAWS(deps.Config)
	store, scope := deps.Store, deps.Scope
	adapter, err := awscost.New(store, scope, awscost.Options{Deployment: deps.Deployment, Limiter: connector.Limiter,
		Enabled: func() bool { return false }, DisabledReason: awscost.ReasonCostDataOff,
		RetentionMonths: connector.CostStorageRetentionMonths, VisibleMonths: connector.costVisibleMonths})
	if err != nil {
		return nil, nil, ErrInvalidCostOptions
	}
	// Deleting an account deletes the cost data it paid for.
	connector.Settings.SetPayerRemover(adapter)
	var backend *awscost.Backend
	prepare := func(ctx context.Context) error {
		conn := current()
		// Read before the accounts: an account deleted between this read and
		// the update keeps its removal, because this snapshot's revision is
		// then not newer than the one the deletion recorded. An unreadable
		// revision reads as zero, which revives no removed account.
		revision, err := connector.Settings.AccountsRevision(ctx)
		if err != nil {
			log.Printf("aws cost: account settings revision unreadable; removed accounts stay out of collection")
		}
		// The accounts are read after the revision too, also with cost data
		// off, so a pending cost purge can tell an account added again from
		// one still removed.
		var accounts []string
		if ids, err := connector.Settings.AccountIDs(ctx); err == nil {
			accounts = append([]string{}, ids...)
		}
		var targets []awscost.Target
		if conn.CostDataEnabled() {
			for _, target := range connector.Settings.CostTargets(ctx) {
				targets = append(targets, awscost.Target{AccountID: target.AccountID, Credentials: target.Credentials,
					Cause: target.Cause, Since: target.Since})
			}
		}
		opts := connector.CostOptions(conn, targets, connector.Settings.TagValueAllowlist())
		opts.SettingsRevision = revision
		opts.SettingsAccounts = accounts
		// Resource-level cost for the services with an open increase.
		opts.ResourceServices = func() []string { return backend.OpenIncreaseServices(context.Background()) }
		return adapter.Update(opts)
	}
	backend = awscost.NewBackend(adapter, awscost.NewStore(store, scope), current)
	controllers.NewAWSFinOpsController(backend).Register(deps.Router)
	agent.ConfigureFinOps(backend.Reader)
	signals := awscost.NewSignalSource(deps.Deployment, awscost.ServiceFunc(backend.Service), nil)
	sink := func(ctx context.Context, sig core.Signal) error {
		return services.CreateIncidentFromFinOpsSignal(ctx, scope.Write, sig)
	}
	scheduler := awscost.NewScheduler(adapter,
		func() (bool, int, int, *time.Location) {
			conn := current()
			refresh := conn.FinOps.Effective()
			hour, minute := refresh.RefreshClock()
			return conn.CostDataEnabled(), hour, minute, refresh.Location()
		},
		prepare,
		awscost.WithLogger(log.Printf),
		awscost.WithAfterRefresh(func(ctx context.Context, _ awscost.RefreshResult) {
			if _, err := awscost.PumpAlerts(ctx, signals, sink); err != nil {
				log.Printf("aws cost: increase or budget alerts not sent; retried after the next refresh")
			}
			// Saving decisions follow the savings the refreshed data
			// produces; syncing here keeps page reads free of writes.
			if err := backend.Service().SyncSavingDecisions(ctx); err != nil {
				log.Printf("aws cost: saving decisions not synced; retried after the next refresh")
			}
		}),
	)
	return scheduler, backend, nil
}
