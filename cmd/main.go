package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	_ "github.com/VersusControl/versus-incident/pkg/storage/sqlitedriver"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/agent/act"
	"github.com/VersusControl/versus-incident/pkg/agent/ledger"
	c "github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/controllers"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/oncallstart"
	"github.com/VersusControl/versus-incident/pkg/redisconn"
	"github.com/VersusControl/versus-incident/pkg/report"
	"github.com/VersusControl/versus-incident/pkg/role"
	"github.com/VersusControl/versus-incident/pkg/routes"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/scheduler"
	"github.com/VersusControl/versus-incident/pkg/servicehealth"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/servicetopology"
	"github.com/VersusControl/versus-incident/pkg/signalsources"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/teams"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/redis/go-redis/v9"

	"github.com/VersusControl/versus-incident/pkg/common"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

// configureLogging applies LOG_LEVEL to the leveled logger and writes the
// startup line naming the level in use. It runs before anything else logs.
func configureLogging() {
	lvl := logging.Setup(os.Getenv("LOG_LEVEL"))
	logging.Infof("logging: level=%s", logging.LevelName(lvl))
}

func main() {
	role.Execute(roleRegistry())
}

// roleRegistry lists the roles this binary runs. The role is chosen before
// config, storage or agent setup, so each role builds only its own parts.
func roleRegistry() *role.Registry {
	r := role.NewRegistry()
	r.Register(role.Main, runMain)
	return r
}

// runMain is the server: UI, API, alert intake, agent and scheduler.
func runMain() {
	configureLogging()

	err := c.LoadConfig("config/config.yaml")
	if err != nil {
		log.Fatalf("Failed to load config: %v", utils.SafeErrorText(err))
	}

	cfg := c.GetConfig()

	// Construct the durable storage provider once and inject everywhere
	// that needs to persist (agent catalog/shadow, incident history). Today
	// only the file backend is implemented; redis/database return
	// storage.ErrUnsupported.
	store, err := storage.New(storage.Config{
		Type: cfg.Storage.Type,
		File: storage.FileOptions{
			MaxIncidents:    cfg.Storage.File.MaxIncidents,
			MaxHistoryBytes: cfg.Storage.File.MaxHistoryBytes,
		},
		Redis: storage.RedisOptions{
			Host:               cfg.Storage.Redis.Host,
			Port:               cfg.Storage.Redis.Port,
			Password:           cfg.Storage.Redis.Password,
			DB:                 cfg.Storage.Redis.DB,
			InsecureSkipVerify: cfg.Storage.Redis.InsecureSkipVerify,
			KeyPrefix:          cfg.Storage.Redis.KeyPrefix,
			MaxIncidents:       cfg.Storage.Redis.MaxIncidents,
		},
		Database: storage.DatabaseOptions{
			Driver: cfg.Storage.Database.Driver,
			DSN:    cfg.Storage.Database.DSN,
		},
		Postgres: storage.PostgresOptions{
			DSN:                    cfg.Storage.Postgres.DSN,
			MaxOpenConns:           cfg.Storage.Postgres.MaxOpenConns,
			HistoryReadConcurrency: cfg.Storage.Postgres.HistoryReadConcurrency,
			ObservationHeartbeat:   cfg.Kubernetes.Evidence.ObservationHeartbeat,
			EvidenceRetention:      cfg.Kubernetes.Evidence.Retention,
			EvidenceSaveChunk:      cfg.Kubernetes.Evidence.SaveChunk,
		},
	})
	if err != nil {
		log.Fatalf("Failed to initialize storage: %v", utils.SafeErrorText(err))
	}

	// Make storage available to the incident service (used to persist every
	// alert + record acks).
	services.SetStorage(store)

	// Resolve the HMAC key used to sign and verify acknowledgment-link tokens.
	// Generated once and persisted via storage so every replica signs the same
	// key and links survive restarts. Never logged.
	services.InitAckSigningKey(store, cfg)

	// Wire the incident-report feature (OSS default). The renderer is the
	// pure-Go in-binary PNG card renderer; an enterprise build may swap it
	// via services.SetReportRenderer behind the same core.ReportRenderer
	// seam. Installed unconditionally so report works for webhook incidents
	// even when the AI agent is disabled.
	if renderer, rerr := report.NewRenderer(); rerr != nil {
		log.Printf("report: renderer unavailable: %v", utils.SafeErrorText(rerr))
	} else {
		services.SetReportRenderer(renderer)
	}
	// Reuse the operator-configured redaction rules so every text field on
	// the shared card is scrubbed (defence-in-depth: webhook Content is
	// attacker-influenced). Built here independent of agent.enable.
	reportRedactor, redErrs := agent.NewRedactor(cfg.Agent.Redaction.Enable && cfg.Agent.Redaction.RedactIPs, cfg.Agent.Redaction.ExtraPatterns)
	for _, e := range redErrs {
		log.Printf("report: redactor warning: %v", utils.SafeErrorText(e))
	}
	services.SetReportRedactor(reportRedactor)

	// Initialize the operator-defined teams / members registry on the
	// same storage backend. Nil-tolerant: the controller responds with
	// 503 if construction failed, but a healthy boot wires it in.
	teamsStore, err := teams.NewStore(store)
	if err != nil {
		log.Printf("warn: teams store unavailable: %v", utils.SafeErrorText(err))
		teamsStore = nil
	}
	healthManager := servicehealth.NewManager(store)
	topologyManager := servicetopology.NewManager(agent.BuildDependencyGraph(cfg.Agent.Tools.DescribeDependencies.Services), nil)

	snsPath := ""
	if cfg.Queue.Enable && cfg.Queue.SNS.Enable {
		snsPath = cfg.Queue.SNS.EndpointPath
	}
	// The app comes with panic recovery, the security headers and the request
	// limits mounted. Everything below runs after them.
	app := httpserver.New(httpserver.Options{
		MaxAlertBytes: cfg.Alert.MaxRequestBytes,
		MaxAlerts:     cfg.Alert.MaxAlertsPerRequest,
		AlertTokens:   cfg.Alert.Tokens,
		SNSPath:       snsPath,
		SignedIn:      controllers.SignedIn,
	})

	app.Use(middleware.Logger())

	// Org-injection seam: stamps every request with a resolved
	// org id, defaulting to the single-tenant "default" org. Invisible to
	// OSS users; an external module registers a resolver to enable
	// multi-tenant scoping.
	app.Use(middleware.OrgInjector())

	routes.SetupRoutesWithTopology(app, teamsStore, healthManager, topologyManager)

	// Start queue listeners
	if cfg.Queue.Enable {
		listenerFactory := common.NewListenerFactory(cfg)
		listeners, err := listenerFactory.CreateListeners()
		if err != nil {
			log.Fatalf("Failed to create queue listeners: %v", utils.SafeErrorText(err))
		}

		if cfg.Queue.SNS.Enable {
			// The endpoint is reachable by anyone, and a valid signature only
			// proves the message came from some SNS topic. The topic ARN is
			// what binds it to this deployment, so refuse to expose the route
			// without one rather than accept another account's traffic.
			if cfg.Queue.SNS.TopicARN == "" {
				log.Fatalf("queue.sns.enable is set but queue.sns.topic_arn is empty: set SNS_TOPIC_ARN to the topic this endpoint serves")
			}
			app.Post(cfg.Queue.SNS.EndpointPath, controllers.SNS)
		}

		for _, listener := range listeners {
			go safego.Loop(context.Background(), "queue listener", func() {
				if err := listener.StartListening(controllers.QueueMessage("sqs")); err != nil {
					log.Printf("Listener error: %v", utils.SafeErrorText(err))
				}
			})
		}
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	sharedRedis := openRedis(rootCtx, cfg)
	if cfg.OnCall.Enable || cfg.OnCall.InitializedOnly {
		oncallstart.Start(rootCtx, cfg.OnCall, sharedRedis)
	}
	// Alerts and pages that an earlier run or another replica left.
	services.ResumeSends(store)

	// Start the recurring daily incident-report scheduler. It is independent
	// of agent.enable (the report covers webhook incidents too) and is inert
	// unless an operator turns the daily digest on in the report settings, so a
	// default install starts a single idle ticker and sends nothing.
	services.StartReportScheduler(rootCtx, store)

	// agentDone closes once the worker has finished its shutdown flush. The
	// process must not exit before then: the catalog only reaches storage on its
	// flush interval, so racing it away drops everything learned since the last
	// one.
	var agentDone <-chan struct{}
	toolAvailability := agent.NewToolAvailabilityService(cfg.Agent, store, cfg.Connectors)
	kubernetesService, kubernetesErrors := agent.NewKubernetesRegistry(cfg.Connectors.Kubernetes, tenancy.DefaultOrgScope())
	if err := kubernetesService.SetEvidenceHeartbeat(cfg.Kubernetes.Evidence.ObservationHeartbeat); err != nil {
		log.Fatalf("kubernetes: invalid observation heartbeat")
	}
	for _, kubernetesErr := range kubernetesErrors {
		log.Printf("kubernetes: connector unavailable: %v", utils.SafeErrorText(kubernetesErr))
	}
	constructed := 0
	redactor, _ := agent.NewRedactor(cfg.Agent.Redaction.Enable && cfg.Agent.Redaction.RedactIPs, cfg.Agent.Redaction.ExtraPatterns)
	kubernetesService.SetChangeStorage(store)
	kubernetesService.Each(func(service *kubernetes.Service) {
		constructed++
		service.SetLogStreamContext(rootCtx)
		service.SetScrubber(redactor)
	})
	agent.ConfigureKubernetesBreakLogs(kubernetesService, cfg.Agent.Sources, redactor, tenancy.DefaultOrgScope().Write)
	services.ConfigureKubernetesIssueAlerts(kubernetesService)
	kubernetesService.StartCapture(rootCtx)
	constructionHealth := ""
	if constructed > 0 && constructed < len(kubernetesService.Clusters()) {
		constructionHealth = "partial"
	}
	toolAvailability.BindIntegrationConstruction("kubernetes", constructed > 0, constructionHealth)
	registerToolAvailabilityController(app, toolAvailability, kubernetesService)
	// The AWS connector, its collectors, Changes and FinOps; the agent's AWS
	// tools read through the same settings service, snapshot store and
	// limiter as the admin routes.
	awsSurface := mountAWS(app, store, cfg)
	awsSurface.Start(rootCtx)
	if err := registerActionHistoryService(store); err != nil {
		log.Fatalf("action history: failed to start: %v", utils.SafeErrorText(err))
	}
	if cfg.Agent.Enable {
		// Without Redis the agent keeps its reading positions in memory.
		cat, done, err := startAgent(rootCtx, app, cfg.Agent, cfg.Connectors, cfg.GatewaySecret, store, sharedRedis, toolAvailability, kubernetesService, healthManager)
		if err != nil {
			log.Fatalf("agent: failed to start: %v", utils.SafeErrorText(err))
		}
		agentDone = done
		_ = cat // catalog handle held by goroutine + admin controller
	} else {
		if err := startServiceHealth(healthManager, store, nil, cfg.Agent, nil); err != nil {
			log.Fatalf("service health: failed to start: %v", utils.SafeErrorText(err))
		}
		go safego.Loop(rootCtx, "scheduler", func() { scheduler.NewFromRegistry().Run(rootCtx) })
	}

	// Mount the embedded UI LAST so it sits behind every API route. The
	// SPA fallback inside MountStaticUI defers /api/* and /healthz back
	// to the API handlers (which have already matched).
	controllers.MountStaticUI(app)

	// Trap SIGINT/SIGTERM so the HTTP server stops accepting connections
	// and any background workers (currently just the agent) get a chance to
	// flush state via rootCtx cancellation.
	served := make(chan struct{})
	stopServing := requestStopper(app, requestGrace, served)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	safego.Go("shutdown", func() {
		sig := <-sigCh
		log.Printf("received signal %s, shutting down…", sig)
		rootCancel()
		// Senders that wait for a channel get their answer now, so their
		// requests end in time.
		services.AnswerWaitingSenders()
		stopServing()
	})

	addr := cfg.Host + ":" + strconv.Itoa(cfg.Port)

	printCustomBanner()
	listenErr := httpserver.Listen(app, addr)
	if listenErr != nil {
		log.Printf("the server stopped: %v; check that nothing else uses %s", utils.SafeErrorText(listenErr), addr)
	}
	close(served)

	rootCancel()
	finishWork(stopServing, services.DrainSends, []func(){
		func() {
			if !agent.WaitForShutdownFlush(agentDone, drainGrace) {
				log.Printf("agent: shutdown flush did not finish within %s; learned state may be incomplete", drainGrace)
			}
		},
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), drainGrace)
			defer cancel()
			if err := kubernetesService.CloseContext(ctx); err != nil {
				log.Printf("kubernetes: the connectors did not stop within %s; the latest changes may be missing", drainGrace)
			}
		},
		// The store closes after the drains, so it is never pulled from
		// under an AWS collector that is still finishing a write. The AWS
		// parts share this one drain budget.
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), drainGrace)
			defer cancel()
			awsSurface.Wait(ctx)
		},
	}, store.Close)
	if listenErr != nil {
		os.Exit(1)
	}
}

func registerActionHistoryService(store storage.Provider) error {
	scope := tenancy.DefaultOrgScope()
	service, err := act.NewServiceWithScope(store, scope, ledger.NewBlobWriter(store, scope.Write), nil)
	if err != nil {
		return err
	}
	controllers.SetAgentApprovalServiceFactory(func(requestScope tenancy.OrgScope) *act.Service {
		requestScope = requestScope.Normalized()
		if requestScope.Write != scope.Write || len(requestScope.Read) != 1 || requestScope.Read[0] != scope.Write {
			return nil
		}
		return service
	})
	return nil
}

func registerToolAvailabilityController(app *fiber.App, availability *agent.ToolAvailabilityService, services ...*kubernetes.ServiceRegistry) {
	controllers.NewAgentToolsAdminController(availability.Manager, availability.Snapshot).Register(app.Group("/api"))
	registry := kubernetes.NewServiceRegistry(nil)
	if len(services) > 0 {
		registry = services[0]
	}
	controllers.SetChatKubernetesServiceResolver(func(orgID, clusterID string) *kubernetes.Service {
		service, _ := registry.ResolveCluster(orgID, clusterID)
		return service
	})
	controllers.SetChatKubernetesRegistry(registry)
	controllers.NewKubernetesAdminControllerWithRegistry(registry).Register(app.Group("/api"))
}

// startAgent constructs the worker, starts it in a goroutine, and registers
// admin routes on the fiber app. It returns the catalog so the caller can
// hold a reference (and so future hot-reload code has a handle to it), plus a
// channel that closes when the worker has finished its shutdown flush.
func startAgent(ctx context.Context, app *fiber.App, cfg c.AgentConfig, connectors c.ConnectorsConfig, gatewaySecret string, store storage.Provider, rdb redis.UniversalClient, toolAvailability *agent.ToolAvailabilityService, kubernetesService *kubernetes.ServiceRegistry, healthManager *servicehealth.Manager) (*agent.Catalog, <-chan struct{}, error) {
	// On the Postgres backend, install the typed signal-table
	// catalog store so the log catalog reads/writes the explicit
	// vs_patterns/vs_logs/vs_services tables (searchable, indexed) instead of
	// the whole-blob "patterns" path. Selected ONCE at boot by backend type —
	// only the Postgres provider satisfies storage.SQLAccessor; the file
	// backend (nil store) keeps the inline patterns.json whole-blob path
	// byte-for-byte unchanged. OSS is single-instance, so instance_index = 0.
	// Must run BEFORE LoadCatalog so the boot read routes through the store.
	var pgCatalog agent.CatalogStore
	if acc, ok := store.(storage.SQLAccessor); ok {
		pgCatalog = agent.NewPostgresCatalogStore(acc.DB(), storage.DefaultOrgID, 0)
		agent.SetCatalogStore(pgCatalog)
		log.Printf("agent: postgres typed catalog store installed (instance 0)")
	}

	catalog, err := agent.LoadCatalog(store)
	if err != nil {
		log.Printf("agent: catalog load warning: %v (starting fresh)", utils.SafeErrorText(err))
	}
	log.Printf("agent: catalog loaded patterns=%d", catalog.Len())

	// Shadow log: only meaningful when running in shadow mode, but we always
	// load it so a mode switch (e.g. operator flips agent.mode=shadow at
	// runtime) doesn't lose history.
	shadowLog, err := agent.LoadShadowLog(store, 0)
	if err != nil {
		log.Printf("agent: shadow log load warning: %v (starting fresh)", utils.SafeErrorText(err))
	}
	if cfg.Mode == "shadow" {
		log.Printf("agent: shadow log loaded events=%d", shadowLog.Len())
	}

	// Detect log: per-call audit trail (pattern + prompt + raw response
	// + finding) for the UI. Always loaded so a mode switch keeps history.
	detectLog, err := agent.LoadDetectLog(store, 0)
	if err != nil {
		log.Printf("agent: detect log load warning: %v (starting fresh)", utils.SafeErrorText(err))
	}
	if cfg.Mode == "detect" {
		log.Printf("agent: detect log loaded events=%d", detectLog.Len())
	}

	miner := agent.NewMiner(cfg.Miner.SimilarityThreshold, cfg.Miner.TreeDepth, cfg.Miner.MaxChildren)
	for _, p := range catalog.All() {
		miner.AddCluster(p.ID, p.Template, p.Count)
	}

	redactor, redactErrs := agent.NewRedactor(cfg.Redaction.Enable && cfg.Redaction.RedactIPs, cfg.Redaction.ExtraPatterns)
	for _, e := range redactErrs {
		log.Printf("agent: redactor warning: %v", utils.SafeErrorText(e))
	}

	// Thread the pipeline redactor onto the typed catalog store so the
	// learned samples ring is re-scrubbed at the storage boundary on Persist
	// (defence in depth), symmetric with the enterprise intel store. No-op on
	// the file backend (pgCatalog == nil) — the ring is left unchanged there.
	if setter, ok := pgCatalog.(interface{ SetSampleScrubber(core.Scrubber) }); ok {
		setter.SetSampleScrubber(redactor)
	}

	matcher, regexErrs := agent.NewRegexMatcher(cfg.Regex)
	for _, e := range regexErrs {
		log.Printf("agent: regex warning: %v", utils.SafeErrorText(e))
	}

	serviceMatcher, svcErrs := agent.NewServiceMatcher(cfg.ServicePatterns)
	for _, e := range svcErrs {
		log.Printf("agent: service_patterns warning: %v", utils.SafeErrorText(e))
	}

	// Manual-attribution override store (Service-Override seam). It backs the
	// service-override admin endpoints AND is installed as the process-wide
	// resolver so a stored correction re-labels future log signals (and, when
	// the enterprise metric/trace brains are linked, their signals too). OSS
	// ships this working store so logs override needs no enterprise module.
	overrideStore, err := agent.LoadServiceOverrideStore(store)
	if err != nil {
		log.Printf("agent: service-override load warning: %v (starting fresh)", utils.SafeErrorText(err))
	}
	agent.SetServiceOverride(overrideStore)

	sources, sourceErrs := agent.BuildSources(cfg)
	for _, e := range sourceErrs {
		log.Printf("agent: source warning: %v", utils.SafeErrorText(e))
	}
	if len(sources) == 0 {
		log.Printf("agent: no enabled sources configured; starting idle (admin endpoints active, no log polling)")
	}

	cursors := agent.NewCursorStore(rdb)

	// The poll cursor is only half of a tailing source's position; the other
	// half is the set of ids it has already delivered inside the window it
	// re-reads. Persist both against the same backend, or a restart replays
	// that window. Without Redis the sets stay in-process, exactly as the
	// cursors do.
	if n := signalsources.AttachTailDedupBackend(sources, signalsources.NewRedisTailDedupBackend(rdb)); n > 0 {
		log.Printf("agent: tailing dedup sets persisted through Redis for %d source(s)", n)
	}

	aiBundle := agent.BuildAIsWithKubernetes(cfg, catalog, store, nil, kubernetesService, connectors)
	toolAvailability.BindLiveSnapshot(aiBundle.ToolSnapshot)
	if aiBundle.Detect != nil {
		log.Printf("agent: AI SRE enabled provider=%s model=%s rate_limit=%d/hr",
			aiBundle.Detect.Name(), cfg.AI.Model, cfg.AI.MaxCallsPerHour)
	}
	if aiBundle.Analyze != nil {
		services.SetAnalyzeAgent(aiBundle.Analyze)
	}

	worker, err := agent.NewWorker(agent.WorkerOptions{
		Cfg:                      cfg,
		Sources:                  sources,
		Cursors:                  cursors,
		Redactor:                 redactor,
		Matcher:                  matcher,
		Miner:                    miner,
		Catalog:                  catalog,
		Shadow:                   shadowLog,
		Detect:                   detectLog,
		Services:                 serviceMatcher,
		AI:                       aiBundle,
		Emitter:                  services.CreateIncidentFromFinding,
		ContinueDetectionEpisode: services.ContinueDetectionEpisode,
		HealthRecorder:           healthManager,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := startServiceHealth(healthManager, store, catalog, cfg, sources); err != nil {
		return nil, nil, err
	}

	agentDone := agent.StartWorker(ctx, worker)

	// Admin endpoints (require GATEWAY_SECRET).
	if gatewaySecret == "" {
		return nil, nil, fmt.Errorf("agent: gateway_secret is not configured — /api/agent/* admin endpoints require a secret")
	}
	api := app.Group("/api")
	// The worker parses PollInterval with a 30s default (agent.parseDurationOr);
	// mirror that here so the readiness ETA rate matches the real tick cadence.
	pollInterval, err := time.ParseDuration(cfg.PollInterval)
	if err != nil || pollInterval <= 0 {
		pollInterval = 30 * time.Second
	}
	controllers.NewAgentController(catalog, miner, shadowLog, detectLog, overrideStore, aiBundle.Runbooks != nil).
		SetCursorStore(cursors).
		SetSources(sources).
		SetCatalogConfig(cfg.Catalog, pollInterval).
		Register(api)
	controllers.NewRunbookAdminController(aiBundle.Runbooks).Register(api)
	controllers.SetChatServiceFactory(aiBundle.ChatService)
	controllers.SetAgentApprovalServiceFactory(aiBundle.ActionService)

	return catalog, agentDone, nil
}

func startServiceHealth(manager *servicehealth.Manager, store storage.Provider, catalog *agent.Catalog, cfg c.AgentConfig, sources []core.SignalSource) error {
	serviceReader := func() []servicehealth.ServiceMetadata { return nil }
	patternReader := func() []servicehealth.PatternMetadata { return nil }
	if catalog != nil {
		serviceReader = func() []servicehealth.ServiceMetadata {
			all := catalog.AllServices()
			out := make([]servicehealth.ServiceMetadata, 0, len(all))
			for name, info := range all {
				out = append(out, servicehealth.ServiceMetadata{OrgID: info.OrgID, Name: name})
			}
			return out
		}
		patternReader = func() []servicehealth.PatternMetadata {
			all := catalog.All()
			out := make([]servicehealth.PatternMetadata, 0, len(all))
			for _, pattern := range all {
				out = append(out, servicehealth.PatternMetadata{OrgID: pattern.OrgID, Service: pattern.Service, LastSeen: pattern.LastSeen})
			}
			return out
		}
	}
	sourceIDs := serviceHealthLogSourceIDs(cfg, sources)
	runtime := servicehealth.NewRuntime(servicehealth.RuntimeOptions{Manager: manager, Store: store, Services: serviceReader, Patterns: patternReader, SourceIDs: sourceIDs})
	if err := scheduler.Register(runtime.Job); err != nil {
		return fmt.Errorf("register service health collector: %w", err)
	}
	return nil
}

func serviceHealthLogSourceIDs(cfg c.AgentConfig, sources []core.SignalSource) []string {
	sourceIDs := make([]string, 0, len(sources))
	for _, source := range sources {
		for _, configured := range cfg.Sources {
			if configured.Enable && signalsources.MatchesConfiguredName(source.Name(), configured.Name) && signalsources.KindOf(configured.Type) == signalsources.KindLogs {
				sourceIDs = append(sourceIDs, source.Name())
				break
			}
		}
	}
	return sourceIDs
}

func printCustomBanner() {
	cfg := c.GetConfig()

	// Prefer the operator-supplied public_host (e.g. https://versus.example.com)
	// for the URLs we surface. Fall back to host:port for plain local dev.
	base := strings.TrimRight(cfg.PublicHost, "/")
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", cfg.Host, cfg.Port)
	}

	log.Printf(`

V       V   EEEEE   RRRRR   SSSSS   U       U   SSSSS
V       V   E       R   R   S       U       U   S    
V       V   EEEEE   RRRRR   SSSSS   U       U   SSSSS
 V V V V    E       R  R         S  U       U        S
   V V      EEEEE   R   R   SSSSS    UUUUUUU    SSSSS

┌───────────────────────────────────────────────────┐
│                Versus Incident v1                 │
│       (bound on host %s and port %d)       │
└───────────────────────────────────────────────────┘

Dashboard UI   -> %s/
Health check   -> %s/healthz
`, cfg.Host, cfg.Port,
		base, base)
}

// redisIOTimeout limits one Redis read or write. A call retries three times, so
// a Redis that accepts connections but never answers holds an alert for about
// four times this long. The library's own default is longer.
const redisIOTimeout = 3 * time.Second

// openRedis opens the Redis client that on-call and the agent share, or returns
// nil when neither needs one or none is configured. A Redis that is down does
// not stop the start: the client connects by itself when Redis answers.
func openRedis(ctx context.Context, cfg *c.Config) redis.UniversalClient {
	if !cfg.OnCall.Enable && !cfg.OnCall.InitializedOnly && !cfg.Agent.Enable || cfg.Redis.Host == "" {
		return nil
	}
	client := newRedisClient(cfg.Redis)
	redisconn.Watch(ctx, client, net.JoinHostPort(cfg.Redis.Host, strconv.Itoa(cfg.Redis.Port)))
	return client
}

// newRedisClient builds the Redis client both subsystems share. It reuses
// handlerRedisOptions for the addr/password/TLS settings, then returns either a
// single-node client (the default) or a cluster-aware client when the operator
// opts in via redis.cluster / REDIS_CLUSTER. Both concrete types satisfy
// redis.UniversalClient, so callers thread the interface and single-key
// Get/Set follow MOVED/ASK redirects transparently in cluster mode.
func newRedisClient(rc c.RedisConfig) redis.UniversalClient {
	opts := handlerRedisOptions(rc)
	if rc.ClusterEnabled() {
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:        []string{opts.Addr},
			Password:     opts.Password,
			TLSConfig:    opts.TLSConfig,
			ReadTimeout:  opts.ReadTimeout,
			WriteTimeout: opts.WriteTimeout,
		})
	}
	return redis.NewClient(opts)
}

func handlerRedisOptions(rc c.RedisConfig) *redis.Options {
	redisOptions := &redis.Options{
		Addr:         rc.Host + ":" + strconv.Itoa(rc.Port),
		Password:     rc.Password,
		DB:           rc.DB,
		ReadTimeout:  redisIOTimeout,
		WriteTimeout: redisIOTimeout,
	}

	if !rc.TLSEnabled() {
		// Plaintext Redis (e.g. a local/dev redis:7-alpine): dial without
		// TLS by leaving TLSConfig nil. Make the downgrade auditable.
		log.Println("WARNING: Redis TLS disabled (plaintext connection) — intended for dev/local only")
		return redisOptions
	}

	if rc.InsecureSkipVerify {
		// Configure TLS
		redisOptions.TLSConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
	} else {
		// Load system CA pool by default
		rootCAs, _ := x509.SystemCertPool()
		if rootCAs == nil {
			rootCAs = x509.NewCertPool()
		}

		// Add custom CA if provided (optional)
		if caCertPath := os.Getenv("REDIS_CA_CERT"); caCertPath != "" {
			caCert, err := os.ReadFile(caCertPath)
			if err != nil {
				log.Fatal("Failed to read CA cert:", utils.SafeErrorText(err))
			}
			if ok := rootCAs.AppendCertsFromPEM(caCert); !ok {
				log.Fatal("Failed to append CA cert")
			}
		}

		// Configure TLS
		redisOptions.TLSConfig = &tls.Config{
			RootCAs:    rootCAs,
			MinVersion: tls.VersionTLS12, // Enforce modern TLS
		}
	}

	return redisOptions
}
