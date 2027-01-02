// conveyord is the control-plane daemon: orchestrator, task queue, and
// HTTP API (component-runtime). The durable pipeline worker runs in-process;
// implementation and review execution are claimed over MCP. The
// dashboard SPA embeds here so API and UI ship as one binary (component-runtime).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/envfile"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// conveyordFlags holds the daemon's flag values. registerDaemonFlags is the
// one definition of the daemon flag set, shared by main and the setup
// playbook's command-existence test (req-agent-guided-setup AC-5.3).
type conveyordFlags struct {
	addr, configPath, debugAddr                                       *string
	pollGitHub, workerRetryDelay, workerRetryMaximum, shutdownTimeout *time.Duration
	debugAllowRemote                                                  *bool
}

func registerDaemonFlags(flags *flag.FlagSet) conveyordFlags {
	return conveyordFlags{
		addr:               flags.String("addr", "127.0.0.1:8080", "listen address"),
		configPath:         flags.String("config", "conveyor.yaml", "path to deployment config"),
		pollGitHub:         flags.Duration("poll-github", 0, "poll interval for conveyor:ready issues (0 disables)"),
		workerRetryDelay:   flags.Duration("worker-retry-delay", workorder.DefaultReleaseRetryDelay, "initial automatic retry delay after a failed or stalled release"),
		workerRetryMaximum: flags.Duration("worker-retry-max", workorder.DefaultReleaseRetryMaximum, "maximum automatic retry delay after a failed or stalled release"),
		shutdownTimeout:    flags.Duration("shutdown-timeout", defaultConveyordShutdownTimeout, "total graceful shutdown budget"),
		debugAddr:          flags.String(debugAddrFlag, "", "opt-in net/http/pprof listen address (loopback only unless -"+debugAllowRemoteFlag+"; empty disables)"),
		debugAllowRemote:   flags.Bool(debugAllowRemoteFlag, false, "allow -"+debugAddrFlag+" to bind a non-loopback address"),
	}
}

// readDeploymentToken reads the deployment token and registers it for
// redaction before anything can store it. A bare 64-character hex token matches
// no credential pattern, because artifact IDs and digests have that shape, so
// exact matching is what removes it. The value stays in process memory only, and
// an unset token refuses start-up before any registration
// (req-security-boundaries REQ-3; component-identity-membership invariants 45, 46).
func readDeploymentToken(getenv func(string) string) (string, error) {
	apiToken := getenv("CONVEYOR_API_TOKEN")
	if apiToken == "" {
		return "", errors.New("CONVEYOR_API_TOKEN is required for authenticated task creation")
	}
	redact.RegisterSecret(apiToken, time.Time{})
	return apiToken, nil
}

// resolveConveyordMailSender reads the mail settings from the process
// environment, builds the one shared sender, and logs exactly one status
// line: "mail delivery: disabled" or "mail delivery: provider=<provider>
// from=<from>". The line and every error name no API key, user name, or
// password. Disabled mail returns a nil Sender interface.
func resolveConveyordMailSender(logf func(string, ...any)) (mailer.Sender, error) {
	cfg, err := config.MailConfigFromEnvironment()
	if err != nil {
		return nil, err
	}
	sender, err := mailer.New(cfg)
	if err != nil {
		return nil, err
	}
	logf("%s", cfg.String())
	return sender, nil
}

func main() {
	if handled, err := runServiceVerb(context.Background(), os.Args[1:], os.Stdout, os.Stderr); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	log.SetOutput(newDaemonLogRouter(os.Stdout, os.Stderr))
	if err := envfile.LoadDefault(); err != nil {
		log.Fatalf("load local environment: %v", err)
	}
	daemonFlags := registerDaemonFlags(flag.CommandLine)
	addr, configPath, pollGitHub := daemonFlags.addr, daemonFlags.configPath, daemonFlags.pollGitHub
	workerRetryDelay, workerRetryMaximum := daemonFlags.workerRetryDelay, daemonFlags.workerRetryMaximum
	shutdownTimeoutFlag, debugAddrValue, debugAllowRemote := daemonFlags.shutdownTimeout, daemonFlags.debugAddr, daemonFlags.debugAllowRemote
	flag.Parse()
	listenAddr, listenAddrSource, err := resolveConveyordListenAddress(*addr, flagWasSet(flag.CommandLine, "addr"), os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	shutdownTimeout, shutdownTimeoutSource, err := resolveConveyordShutdownTimeout(*shutdownTimeoutFlag, flagWasSet(flag.CommandLine, "shutdown-timeout"), os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	debugAddr, debugAddrSource, err := resolveConveyordDebugAddress(*debugAddrValue, flagWasSet(flag.CommandLine, debugAddrFlag), *debugAllowRemote, os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	if *workerRetryDelay <= 0 || *workerRetryMaximum < *workerRetryDelay {
		log.Fatal("worker retry delay must be positive and worker retry max must be at least the initial delay")
	}
	// Mail settings are checked before the deployment and store start, so a
	// bad mail setting stops conveyord at once (req-outbound-email AC-1.1 to
	// AC-1.4, AC-4.1; component-email-delivery invariants 2 and 3).
	mailSender, err := resolveConveyordMailSender(log.Printf)
	if err != nil {
		log.Fatal(err)
	}

	deployment, err := config.LoadDeployment(*configPath, log.Printf)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	logControlPlaneModelOverrides(log.Printf)
	cfg := deployment
	packBundle, err := loadConveyordPack(deployment)
	if err != nil {
		log.Fatalf("load Phase 3 pack: %v", err)
	}
	planningRole, err := packBundle.PlanningRole()
	if err != nil {
		log.Fatalf("load planning role: %v", err)
	}
	apiToken, err := readDeploymentToken(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	llmEnvironment, err := resolveConveyordLLMEnvironment(os.Getenv, log.Printf)
	if err != nil {
		log.Fatal(err)
	}
	gitHubAppKey, err := resolveConveyordGitHubAppKey(os.Getenv, log.Printf)
	if err != nil {
		log.Fatal(err)
	}
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancelService := context.WithCancel(context.Background())
	defer cancelService()
	// Startup, bootstrap, reconciliation, and every background loop derive
	// from the service context, so they record the explicit system actor. The
	// HTTP base context stays independent: a request records only its
	// credential-derived actor (component-persistence, Actor context).
	ctx = store.WithActor(ctx, store.SystemActor())
	httpBaseCtx, cancelHTTP := context.WithCancel(context.Background())
	defer cancelHTTP()

	st, dbStats, err := backend.OpenWithStats(ctx, deployment.Database)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	if deployment.Database.Backend == "singlestore" {
		log.Printf("using durable SingleStore store with the event log")
	} else {
		log.Printf("using durable PostgreSQL store with the event log")
	}
	if dbStats.Pool != nil {
		// Read from the opened pool, so a pool_max_conns override shows.
		log.Printf("database pool max_conns=%d (effective)", dbStats.Pool().MaxConns)
	}
	logStoreCompression(dbStats, log.Printf)
	if gitHubAppKey != nil {
		st.ConfigureGitHubAppKeyEncryptionKey(gitHubAppKey)
	}
	if _, bootstrapErr := st.BootstrapIdentity(ctx, config.FirstOperatorIdentityFromEnvironment(), apiToken); bootstrapErr != nil {
		st.Close()
		log.Fatalf("bootstrap deployment identity: %v", bootstrapErr)
	}
	if deployment.Workspace != "" {
		cfg, err = loadDefaultWorkspace(ctx, st, deployment, *configPath, log.Printf)
		if err != nil {
			st.Close()
			log.Fatal(err)
		}
	} else {
		log.Printf("no bootstrap workspace configured; first-run workspace creation is available")
	}
	closeStore := st.Close
	closeStore = sync.OnceFunc(closeStore)
	// Call the latest callback: startup wraps it once the pool statistics
	// worker runs.
	defer func() { closeStore() }()
	agent := &inprocess.OpenAI{APIKey: llmEnvironment.APIKey, BaseURL: llmEnvironment.BaseURL}
	agent.RedactionSecrets = st
	d := dispatch.New(st, cfg, agent)
	d.Pack = packBundle
	d.PublicURL = config.InvitationDeliveryFromEnvironment().PublicURL
	// The email_send worker uses the same sender as the HTTP server; nil
	// when mail is disabled (component-email-delivery invariant 8).
	d.MailSender = mailSender
	// Operator notifications route committed events after their writes
	// return and flush scheduled digests. With mail disabled the service
	// routes nothing and reads nothing (component-operator-notifications
	// invariants 11, 13, and 14; req-operator-notifications AC-2.4). The
	// hook and the recipient check are installed before any queue worker
	// starts.
	notifier := newNotificationService(st, mailSender != nil, config.InvitationDeliveryFromEnvironment().PublicURL, d.LiveTrustedAuthors)
	d.Notifications = notifier
	d.CheckEmailRecipient = notifier.CheckRecipient
	taskops.InstallWatch(notifier.WatchTasks)
	// Companion wakeup events record after their writes commit, beside the
	// notification watch, and their signed deliveries run as durable
	// companion_webhook_delivery jobs. Neither adds a timer, so an idle
	// daemon runs no Companion statement (component-companions invariants
	// 7 and 8; req-companion-connections AC-4.4).
	companionHooks, companionDeliverer := newCompanionRuntime(st, time.Now, log.Printf)
	d.Companions, d.CompanionWebhooks = companionHooks, companionDeliverer
	taskops.InstallCompanionWatch(companionHooks.Watch)
	var queueRuntime shutdownQueue
	var validateWorkspaceQueue func(string, *config.Config) error
	var checkWorkspaceRestore func(string, []byte) error
	// workspaces starts and stops the background work of each workspace.
	workspaces := (&workspaceLifecycle{
		ctx: ctx, state: st, logf: log.Printf,
		repair: func(ctx context.Context, workspaceID string) {
			repairWorkspaceHistories(ctx, st, []string{workspaceID}, historyCorrectionTimeout, log.Printf)
		},
	}).prepare()
	workspaces.newChecks = func() *dispatch.StartupChecks {
		return &dispatch.StartupChecks{Dispatcher: d, Store: st, Logf: log.Printf}
	}
	d.ArchivedWorkspaceOf, notifier.Open = workspaces.archivedOf, workspaces.open
	// The subscription precedes the first read of the workspaces, so a change
	// in between raises a notice that the watcher reads later.
	workspaceNotices := st.Changes().SubscribeAll(changes.Workspace)
	// Automatic fixes start with each workspace and after each committed change of
	// a report or a task.
	fixes := newAutoFixRunner(st.Changes(), log.Printf)
	var reviewRecovery atomic.Pointer[workorder.Service]
	if st.IsDurable() {
		d.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
			return st.RuntimeConfig(ctx, deployment)
		}
		// One peer check serves the whole daemon on a backend without change
		// notification; the runtime, streams, and await_review keep no peer
		// timer and wake on the notices it republishes (component-runtime,
		// Peers; feature-quiet-idle-runtime, Peers). It is selected before the
		// workspaces are read, so a peer's change after that read is noticed.
		peerCheck := changes.SelectPeerCheck(ctx, deployment.Runtime.Peers, st, st.Changes(), logqueue.PeerTailInterval, log.Printf)
		live, workspaceConfigs, listErr := workspaces.startupWorkspaces(ctx, d.ConfigProvider)
		if listErr != nil {
			log.Fatal(listErr)
		}
		workspaceIDs := make([]string, 0, len(live))
		for _, item := range live {
			workspaceIDs = append(workspaceIDs, item.ID)
		}
		rescueAfter, rescueErr := dispatch.QueueRescueThreshold(workspaceConfigs)
		if rescueErr != nil {
			log.Fatalf("validate queue rescue threshold: %v", rescueErr)
		}
		log.Printf("queue stuck-job rescue threshold %s", rescueAfter)
		queueShutdown := &dispatch.ShutdownMarker{}
		hostname, _ := os.Hostname()
		// The order clock handler's review-round recovery pass reads the
		// work-order service once step 9 installs it (component-runtime,
		// Daemon startup order).
		d.AutomaticReviewRecovery = func(ctx context.Context, now time.Time) (int, error) {
			service := reviewRecovery.Load()
			if service == nil {
				return 0, nil
			}
			return service.SweepAutomaticReviewRecovery(ctx, now)
		}
		runtime := logqueue.NewRuntime(st.Log(), logqueue.Options{
			Workspaces: workspaceIDs, RescueStuckAfter: rescueAfter, WorkerID: hostname, Logf: log.Printf,
			Changes: st.Changes(), Deadlines: dispatch.StoreDeadlines(st), Admit: workspaces.open, AdmitClock: workspaces.accept,
		})
		workspaces.runtime = runtime
		workspaces.settings = func(ctx context.Context, workspace string) error {
			workspaceConfig, configErr := st.RuntimeConfig(store.WithWorkspace(ctx, workspace), deployment)
			if configErr != nil {
				return configErr
			}
			return dispatch.ValidateQueueRescueThreshold(workspace, workspaceConfig, rescueAfter)
		}
		for _, registration := range d.Registrations(queueShutdown) {
			runtime.Register(registration)
		}
		// The drift-repair start-up checks run before the runtime starts, so
		// no alarm fire or worker here repairs drift a check must report
		// (component-runtime, Start-up checks and background loops).
		workspaces.adopt(live)
		workspaces.startupRepairs()

		// The peer check's first statement runs before the runtime's first
		// catch-up and before the server serves, so every first read follows
		// the marks it holds; a failure is logged and the next check retries.
		if peerCheck != nil {
			_ = peerCheck.Check(ctx)
		}
		if startErr := runtime.Start(context.Background()); startErr != nil {
			log.Fatalf("start queue runtime: %v", startErr)
		}
		if peerCheck != nil {
			go peerCheck.Run(ctx)
		}
		validateWorkspaceQueue = func(workspace string, candidate *config.Config) error {
			// Creation asks before it stores the workspace, so it validates the
			// candidate and starts nothing. The watcher starts the workspace
			// from its stored state.
			return dispatch.ValidateQueueRescueThreshold(workspace, candidate, rescueAfter)
		}
		checkWorkspaceRestore = restoredSettingsCheck(deployment, rescueAfter)
		queueRuntime = dispatch.NewMarkedRuntime(runtime, queueShutdown)
		log.Printf("durable pipeline worker active; implementation/review available over MCP")
	} else {
		go d.Run(ctx)
	}
	srv := httpapi.NewServer(st)
	srv.Credentials = st
	srv.Memberships = st
	srv.IdentityProvisioner = st
	srv.CallerIdentities = st
	srv.OwnProfiles = st
	srv.PersonalTokens = st
	srv.WorkspaceGitHubApps = st
	srv.InvitationSessions = st
	srv.Release = releaseinfo.Version
	srv.Repos = cfg.RepoNames()
	srv.Workspace = cfg.Workspace
	srv.WorkspaceInfo = httpapi.NewWorkspaceInfo(cfg)
	srv.Deployment = deployment
	srv.InvitationDelivery = config.InvitationDeliveryFromEnvironment()
	srv.MailSender = mailSender
	srv.Notifier = notifier
	srv.BearerToken = apiToken
	srv.OnCreate = d.Enqueue
	srv.GenerateTaskTitle = d.GenerateTaskTitle
	srv.OnIntervention = d.HandleIntervention
	srv.OnApproveCratePlan = d.ApproveCratePlan
	srv.OnMerge = d.MergeApprovedTask
	srv.OnGateMerge = d.MergeAtGate
	srv.OnRecordApproval = d.RecordApproval
	srv.OnRiskTierRaised = d.SyncReviewPolicyStatusAfterAct
	srv.OnWaiveAuthorApproval = d.WaiveAuthorApproval
	srv.OnMergeReadiness = d.ReadMergeReadiness
	srv.OnReadKitChanges = d.ReadVerificationKitChanges
	srv.OnApproveKitChanges = d.ApproveVerificationKitChanges
	srv.OnRejectKitChanges = d.RejectVerificationKitChanges
	srv.OnConflictFix = d.DispatchConflictFix
	workOrders := &workorder.Service{Store: st, Dispatcher: d, Pack: packBundle, ConfigProvider: func(ctx context.Context) (*config.Config, error) {
		if st.IsDurable() {
			return st.RuntimeConfig(ctx, deployment)
		}
		return cfg, nil
	}}
	workOrders.WorkspaceGitHubApps = st
	workOrders.PublicURL = srv.InvitationDelivery.PublicURL
	d.WorkspaceGitHubApps = st
	workOrders.RedactionSecrets = st
	srv.WorkOrders = workOrders
	configureForum(srv.Forum, st, companionHooks.Emitter, log.Printf)
	installForumNotifications(srv.Forum, notifier)
	srv.Planning = &planning.Service{
		Store: st, Agent: agent, ConfigProvider: workOrders.ConfigProvider,
		Prompt: planningRole, Notifier: notifier,
	}
	if err := srv.Planning.CleanupSnapshots(ctx, cfg); err != nil {
		log.Fatalf("clean planning snapshots: %v", err)
	}
	{
		repositories := make(map[string]struct{}, len(cfg.Monitor.Repositories))
		for _, repository := range cfg.Monitor.Repositories {
			repositories[repository] = struct{}{}
		}
		srv.Monitor = &monitor.Service{
			Store: st, Intake: srv.CreateMonitorTask,
			WorkspaceID: cfg.Workspace, Enabled: cfg.Monitor.Enabled,
			Repositories: repositories,
			ResolveScope: func(ctx context.Context) (string, bool, map[string]struct{}, error) {
				current, configErr := workOrders.ConfigProvider(ctx)
				if configErr != nil {
					return "", false, nil, configErr
				}
				scoped := make(map[string]struct{}, len(current.Monitor.Repositories))
				for _, repository := range current.Monitor.Repositories {
					scoped[repository] = struct{}{}
				}
				return current.Workspace, current.Monitor.Enabled, scoped, nil
			},
		}
		srv.Monitor.RedactionSecrets = st
		srv.Monitor.NotifyDrift = func(ctx context.Context, drift monitor.Drift) {
			notifier.Notify(ctx, notifications.DriftEvent(drift.WorkspaceID, drift.ID, drift.Repository))
		}
		d.ObserveDesignMerge = func(ctx context.Context, observation monitor.Observation, taskID string) error {
			_, err := srv.Monitor.ProcessDesignMerge(ctx, observation, taskID)
			return err
		}
	}
	workOrders.RetryDelay, workOrders.RetryMaximum = *workerRetryDelay, *workerRetryMaximum
	// Every workspace's deadline alarm fires once with the review-round
	// recovery sweep in place (component-runtime, Daemon startup order).
	reviewRecovery.Store(workOrders)
	st.Changes().Publish(changes.Notice{Kind: changes.Deadline, At: time.Now().UTC()})
	if st.IsDurable() {
		srv.Workspaces = st
		srv.EnsureWorkspaceQueues, srv.CheckWorkspaceRestore = validateWorkspaceQueue, checkWorkspaceRestore
		srv.ConfigStore = st
		srv.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
			return st.RuntimeConfig(ctx, deployment)
		}
	}

	// GitHub observation while running: webhook deliveries for every
	// workspace, the timed fallback for a workspace without webhook
	// delivery, and timed issue intake only with -poll-github. No monitor
	// loop runs (component-runtime, Start-up checks and background loops;
	// req-quiet-idle-runtime AC-3.1, AC-3.5, AC-3.7).
	listWorkspaceIDs := func(context.Context) ([]string, error) {
		if cfg.Workspace == "" {
			return nil, nil
		}
		return []string{cfg.Workspace}, nil
	}
	monitorPolls := &monitorPoller{Store: st, Dispatcher: d, Service: srv.Monitor, Config: workOrders.ConfigProvider}
	gitHubFallback := newGitHubFallback(st, d, listWorkspaceIDs, monitorPolls, log.Printf)
	webhookApplier := newGitHubWebhookApplier(st, d, monitorPolls.PushedRef, monitorPolls.ChecksCompleted, srv.FeedbackDeploymentReports(), gitHubFallback.WebhookDelivered, log.Printf)
	gitHubFallback.Accept = workspaces.accept
	webhookApplier.Start(ctx)
	srv.GitHubWebhooks = st
	srv.GitHubWebhookApplier = webhookApplier
	srv.GitHubSilenceFallback = gitHubFallback.SilenceActive
	if st.IsDurable() {
		gitHubFallback.Manage(ctx)
		workspaces.fallback = gitHubFallback
		workspaces.started = fixes.wake
		go fixes.run(ctx, func(ctx context.Context, workspace string) (next time.Time, err error) {
			err = workspaces.background(ctx, workspace, func(ctx context.Context) error {
				next, err = srv.RunAutomaticFixes(ctx, time.Now().UTC())
				return err
			})
			return next, err
		})
		// The workspaces converge at start and on each workspace notice, which
		// a creation, an archive, and a restore raise, including a peer's. The
		// start-up GitHub reads run once. No repair pass runs on a timer
		// (component-runtime, Start-up checks and background loops).
		startWorkspaceRegistrationWatcher(ctx, workspaceRegistrationWatcher{
			notices: workspaceNotices, list: workspaces.list, converge: workspaces.converge,
			recheck: workspaces.recheck, logf: log.Printf,
		})
		workspaces.startupReads()
		startIssueIntakePoll(ctx, *pollGitHub, workspaces.polled, workspaces.pollIssues(d.PollOnce), nil, log.Printf)
	} else {
		fixes.close()
		workspaceNotices.Close()
		fallbackWorkspaces, _ := listWorkspaceIDs(ctx)
		gitHubFallback.Start(ctx, fallbackWorkspaces)
		startIssueIntakePoll(ctx, *pollGitHub, listWorkspaceIDs, d.PollOnce, nil, log.Printf)
	}

	if dbStats.Pool != nil || dbStats.Reads != nil {
		// The wrapped close stops and joins the worker, then logs the final
		// snapshot immediately before the store closes. Both durable backends
		// report pool and read statistics (component-runtime).
		ticker := time.NewTicker(poolStatsInterval)
		poolLogger := startPoolStatsLogger(ctx, dbStats, ticker.C, ticker.Stop, log.Printf)
		closeStore = sync.OnceFunc(poolLogger.closeWith(closeStore))
	}

	httpSrv := &http.Server{
		Addr: listenAddr, Handler: srv.Handler(),
		BaseContext: func(net.Listener) context.Context { return httpBaseCtx },
	}
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	debugServer, err := startConveyordDebugServer(debugAddr, debugAddrSource, net.Listen, log.Printf)
	if err != nil {
		log.Fatal(err)
	}
	shutdownDone := make(chan struct{})
	go func() {
		<-signalCtx.Done()
		conveyordShutdown{
			Timeout: shutdownTimeout, HTTP: httpSrv, Debug: debugServer, Queue: queueRuntime,
			CancelHTTP: cancelHTTP, CancelService: cancelService, CloseStore: closeStore, Logf: log.Printf,
		}.Run()
		close(shutdownDone)
	}()

	log.Printf("conveyord listening on %s from %s (workspace %s, %d repo(s)); shutdown timeout %s from %s", listenAddr, listenAddrSource, cfg.Workspace, len(cfg.Repos), shutdownTimeout, shutdownTimeoutSource)
	if err := httpSrv.Serve(listener); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	<-shutdownDone
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(current *flag.Flag) {
		if current.Name == name {
			set = true
		}
	})
	return set
}

func resolveConveyordListenAddress(flagAddr string, flagExplicit bool, getenv func(string) string) (string, string, error) {
	if flagExplicit {
		return flagAddr, "flag", nil
	}
	if value := getenv("CONVEYOR_LISTEN_ADDR"); value != "" {
		if _, _, err := net.SplitHostPort(value); err != nil {
			return "", "", fmt.Errorf("invalid CONVEYOR_LISTEN_ADDR %q: expected host:port: %w", value, err)
		}
		return value, "CONVEYOR_LISTEN_ADDR", nil
	}
	if value := getenv("PORT"); value != "" {
		port, err := strconv.ParseUint(value, 10, 16)
		if err != nil || port == 0 {
			return "", "", fmt.Errorf("invalid PORT %q: expected a decimal port from 1 to 65535", value)
		}
		return net.JoinHostPort("0.0.0.0", value), "PORT", nil
	}
	return flagAddr, "default", nil
}

func loadConveyordPack(deployment *config.Config) (*pack.Bundle, error) {
	return pack.Load(deployment.PackDir)
}

// logControlPlaneModelOverrides reports each active process-level model
// override with the in-process consumers it can reach. A line names an active
// variable, not the effective model: stage-specific overrides take precedence
// over the general one (component-runtime; component-triage).
func logControlPlaneModelOverrides(logf func(string, ...any)) {
	for _, override := range config.ActiveControlPlaneModelOverrides() {
		logf("control-plane model override active: %s=%s (%s)", override.Variable, override.Model, controlPlaneModelOverrideScope(override.Variable))
	}
}

func controlPlaneModelOverrideScope(variable string) string {
	switch variable {
	case config.TriageModelEnv:
		return "applies to triage and title generation"
	case config.PlanningModelEnv:
		return "applies to planning"
	case config.ControlPlaneModelEnv:
		return "fallback for in-process stages, title generation, and planning without a stage-specific override"
	default:
		return "in-process control-plane model"
	}
}

func resolveConveyordLLMEnvironment(getenv func(string) string, warnf func(string, ...any)) (config.LLMEnvironment, error) {
	environment := config.ResolveLLMEnvironment(getenv, warnf)
	if strings.TrimSpace(environment.APIKey) == "" {
		return config.LLMEnvironment{}, fmt.Errorf("CONVEYOR_LLM_API_KEY is required for in-process triage and spec stages (CONVEYOR_API_KEY is a deprecated fallback)")
	}
	return environment, nil
}

// resolveConveyordGitHubAppKey resolves the GitHub App key encryption key
// before the store opens (DEC-59 clause 2; req-delivery-and-forge AC-1.11).
// Conflicting canonical and deprecated values are fatal. A missing or
// malformed key stays nonfatal: the daemon logs that App key encryption is
// unavailable and returns no key, so App connection and use refuse until an
// operator configures it.
func resolveConveyordGitHubAppKey(getenv func(string) string, logf func(string, ...any)) ([]byte, error) {
	key, err := config.GitHubAppKeyEncryptionKeyFromEnvironment(getenv, logf)
	if errors.Is(err, config.ErrGitHubAppKeyEncryptionKeyConflict) {
		return nil, err
	}
	if err != nil {
		logf("GitHub App key encryption unavailable until configured: %v", err)
		return nil, nil
	}
	return key, nil
}

// DEC-59: production monitor polling resolves the same workspace app identity
// as dispatch and work-order reads, before constructing GitHubSource.
func workspaceMonitorGitHubRunner(ctx context.Context, st githubtrigger.AppStore, workspace, repo string, client *githubtrigger.AppClient) (func(context.Context, ...string) ([]byte, error), error) {
	token, err := client.RepositoryToken(ctx, st, workspace, repo)
	if err != nil {
		return nil, err
	}
	return githubtrigger.RESTRunner(token, githubtrigger.AppIdentity(workspace)), nil
}

// configureForum completes the Forum service that httpapi.NewServer built
// over the backend: live authorization, the work-order reads of a claim
// post, the stored redaction secrets, and the Companion emitter that records
// forum.thread_created and forum.comment_created after a post commits. It
// adds no job and no timer, and it leaves AfterForumPost to
// installForumNotifications (component-forum, State and failure;
// component-companions invariants 7 and 8).
func configureForum(service *forum.Service, st store.Backend, emitter forum.Emitter, logf func(string, ...any)) {
	if service == nil {
		return
	}
	service.Authorizer = st
	service.Companions = st
	service.WorkOrders = st
	service.Secrets = st
	service.Emitter = emitter
	service.Logf = logf
}

// installForumNotifications installs the operator notification hook on the
// Forum service: after each fresh post commits, the router records the
// automatic thread subscriptions, with mail disabled too, and routes the
// post under the forum category (component-operator-notifications v5
// invariants 11, 18, and 19; req-operator-notifications AC-6.1, AC-6.2).
// The hook is separate from the Companion wakeup and adds no job, timer, or
// poll of its own.
func installForumNotifications(service *forum.Service, router *notifications.Router) {
	if service == nil || router == nil {
		return
	}
	service.AfterForumPost = forumNotificationHook(router)
}

// forumNotificationHook copies the Forum service's committed post into the
// router's own value, so the notification package imports no Forum code.
func forumNotificationHook(router *notifications.Router) func(context.Context, forum.CommittedPost) {
	return func(ctx context.Context, post forum.CommittedPost) {
		router.AfterForumPost(ctx, notifications.ForumPost{
			Kind: post.Kind, WorkspaceID: post.WorkspaceID, ThreadID: post.ThreadID, CommentID: post.CommentID,
			ThreadTitle: post.ThreadTitle, Actor: post.Actor, Author: post.Author,
			MentionedUserIDs: slices.Clone(post.MentionedUserIDs),
		})
	}
}

// newCompanionRuntime wires the Companion event emitter, its post-commit
// hooks, and its webhook deliverer to the store and its event log.
func newCompanionRuntime(st store.Backend, now func() time.Time, logf func(string, ...any)) (*companions.Hooks, *companions.Deliverer) {
	emitter := &companions.Emitter{Store: st, Enqueue: companions.LogEnqueuer(st.Log(), now), Now: now, Logf: logf}
	return &companions.Hooks{Emitter: emitter, Store: st, Now: now}, &companions.Deliverer{Store: st, Now: now, Logf: logf}
}

// newNotificationService wires the notification service to the store, the
// event log, and the store's next-action and subject reads.
func newNotificationService(st store.Backend, mailEnabled bool, publicURL string, trusted notifications.TrustedAuthors) *notifications.Router {
	now := func() time.Time { return time.Now().UTC() }
	tasks := notifications.StoreTaskStates(st, trusted)
	return &notifications.Router{
		Store: st, ForumSubscriptions: st, Identities: st, MailEnabled: mailEnabled, PublicURL: publicURL,
		Enqueue: func(ctx context.Context, workspace, kind, key string, args any, maxAttempts int, at, scheduledAt time.Time) (bool, error) {
			return logqueue.EnqueueAt(ctx, st.Log(), workspace, kind, key, args, maxAttempts, at, scheduledAt)
		},
		Tasks: tasks,
		Subjects: notifications.StoreSubjects(st, notifications.StoreTaskOccurrence(tasks, now), func(ctx context.Context, driftID string) (bool, error) {
			open, err := st.ListUnresolvedDrift(ctx)
			if err != nil {
				return false, err
			}
			for _, drift := range open {
				if drift.ID == driftID {
					return true, nil
				}
			}
			return false, nil
		}),
		Now:  now,
		Logf: log.Printf,
	}
}

// historyCorrectionTimeout bounds each start-up repair of one workspace: the
// archive repair, and then the history check. Both wait for locks before the
// daemon serves, so a lock that never clears must end as a logged failure
// instead of a daemon that never starts.
const historyCorrectionTimeout = 60 * time.Second

type workspaceHistoryRepairer interface {
	CloseArchivedSystemDesignDrift(context.Context) error
	RecordLifecycleHistoryCorrections(context.Context) (int, error)
}

// repairWorkspaceHistories runs the start-up repairs of each workspace. A
// failure is logged and the next repair or workspace still runs, because the
// next start tries again and a damaged history must not stop the daemon. Each
// repair has a deadline of its own that starts when it does, so a repair that
// used all its time takes none from the next one. The history check reads only
// what the last start did not check, and its deadline covers all of its parts.
func repairWorkspaceHistories(ctx context.Context, st workspaceHistoryRepairer, workspaceIDs []string, timeout time.Duration, logf func(string, ...any)) {
	for _, workspaceID := range workspaceIDs {
		repairCtx := store.WithWorkspace(store.WithActor(ctx, store.SystemActor("startup-check")), workspaceID)
		archiveCtx, cancel := context.WithTimeout(repairCtx, timeout)
		err := st.CloseArchivedSystemDesignDrift(archiveCtx)
		cancel()
		if err != nil {
			logf("close archived system design drift workspace=%s: %v", workspaceID, err)
		}
		correctionCtx, cancel := context.WithTimeout(repairCtx, timeout)
		written, err := store.ResumeLifecycleHistoryCorrections(correctionCtx, st, store.LifecycleAuditOptions{})
		cancel()
		if err != nil {
			// A store error can name the task of a damaged event, and that ID
			// can hold any text.
			message, _ := redact.New(nil).Redact(err.Error())
			logf("record task history corrections workspace=%s: %s", workspaceID, message)
		}
		// The check commits in parts, so one that failed can have written some.
		if written > 0 {
			logf("recorded %d task history correction(s) workspace=%s", written, workspaceID)
		}
	}
}
