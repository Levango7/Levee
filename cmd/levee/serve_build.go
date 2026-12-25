package main

// serve_build.go holds the serve-command assembly: conversation and
// knowledge-base construction, chatops bots, engine options, run-event
// sinks, credential resolvers, the big buildServeServices wiring, server
// options and the cluster-mode store helpers. Split from cmd_serve.go.

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/nexus/levee/internal/alert"
	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/auth"
	"github.com/nexus/levee/internal/authz"
	"github.com/nexus/levee/internal/calendar"
	"github.com/nexus/levee/internal/capability"
	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/chatops"
	"github.com/nexus/levee/internal/cluster"
	"github.com/nexus/levee/internal/config"
	"github.com/nexus/levee/internal/conversation"
	"github.com/nexus/levee/internal/credential"
	"github.com/nexus/levee/internal/diagnosis"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/inventory"
	"github.com/nexus/levee/internal/itsm/jira"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/notify"
	"github.com/nexus/levee/internal/notify/chatopsbridge"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/partition"
	"github.com/nexus/levee/internal/pause"
	"github.com/nexus/levee/internal/push"
	"github.com/nexus/levee/internal/recommend"
	"github.com/nexus/levee/internal/recommend/feedback"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/template"
	"github.com/nexus/levee/internal/wiring"
)

// newServeConvEngine builds the conversation engine for the serve command.
// changeSvc is wired as the recommendation→change bridge, so a confirmed
// recommendation in the REST / IM / web conversation becomes a draft change in
// the standard governance chain instead of a dead end. A nil changeSvc
// (tests) degrades to the honest "nothing submitted" reply. The ai.llm
// config section turns on the recommend engine's hybrid LLM mode; disabled
// (default) the engine runs pure knowledge-base mode, and a construction
// error degrades the same way with a loud warning (the same contract as
// setupServeTracing).
func newServeConvEngine(cfg *config.Config, changeSvc *grpc.ChangeService, kb *recommend.KnowledgeBase, diagEngine *diagnosis.DiagEngine, alertSvc *grpc.AlertService, diagSvc *grpc.DiagnosisService) (*conversation.ConversationEngine, error) {
	recEngine := recommend.NewRecommendEngine(recommend.RecommendEngineConfig{
		LLMClient:     buildServeLLMClient(cfg),
		KnowledgeBase: kb,
		Timeout:       30 * time.Second,
	})
	// The conversation bridge's draft-promotion gate runs the same V14 check
	// `levee compile` runs, so it must judge a plugin's action the same way. A
	// present-but-unreadable registry refuses the boot rather than letting the
	// bridge judge with a narrower classification than the plan path.
	pluginPolicy, policyErr := declaredPluginActionPolicy(context.Background(), cfg)
	if policyErr != nil {
		return nil, policyErr
	}
	engineCfg := conversation.ConversationEngineConfig{
		Recommend:          recEngine,
		ChangeCreator:      grpc.NewConversationChangeCreator(changeSvc),
		Timeout:            60 * time.Second,
		PluginActionPolicy: pluginPolicy,
	}
	// E-6: alert → session → diagnosis → recommendation. The alert lookup
	// supplies labels (diagnosis.TargetFromAlert extracts the target) and the
	// gate is the Diagnose RPC's target→environment check, so a conversation
	// cannot bypass the authorization the Diagnose RPC enforces.
	if diagEngine != nil {
		engineCfg.Diagnose = diagEngine
		if alertSvc != nil {
			engineCfg.AlertLookup = alertSvc
		}
		if diagSvc != nil {
			engineCfg.DiagnoseGate = diagSvc.GateConversationDiagnose
		}
	}
	return conversation.NewConversationEngine(engineCfg), nil
}

// stopServeChatOps stops the started ChatOps bots on server exit; nil-safe
// (no bots configured) and logged rather than propagated — a failed stop at
// shutdown must not mask the shutdown itself.
func stopServeChatOps(mgr *chatops.BotManager) {
	if mgr == nil {
		return
	}
	if err := mgr.StopAll(); err != nil {
		log.Warn("chatops: stop bots failed", "error", err)
	}
}

// buildServeKnowledgeBase constructs the shared knowledge base and attaches
// the effect-learning learner over it. The recommend engine and the learner
// must operate on the SAME catalogue: Learn used to add patterns to a KB the
// engine never saw (serve passed no KnowledgeBase, the engine built a
// private one), so the learning loop was silently open. The learner persists
// under the data dir so learned patterns survive a restart.
func buildServeKnowledgeBase(cfg *config.Config, store state.Store, changeSvc *grpc.ChangeService) (*recommend.KnowledgeBase, *feedback.FeedbackLearner) {
	kb := recommend.NewKnowledgeBaseWithDefaults()
	persistPath := ""
	if cfg != nil {
		persistPath = filepath.Join(cfg.Server.DataDir, "feedback.json")
	}
	// AuditStore is the same WORM store the rest of serve writes to, so a
	// curation decision lands on the same hash chain a run's audit rows do.
	// The snapshot still answers "what was decided"; the chain answers
	// "who decided it, provably" — the half the roadmap left open.
	learner := feedback.NewFeedbackLearner(feedback.FeedbackLearnerConfig{
		KnowledgeBase: kb,
		PersistPath:   persistPath,
		AuditStore:    store,
	})
	if changeSvc != nil {
		changeSvc.SetFeedbackLearner(learner)
	}
	return kb, learner
}

// buildServeLLMClient constructs the LLM client from the ai.llm config
// section, or nil when disabled (the default). A construction error is
// logged and degrades to nil — the callers' AI paths fall back to their
// knowledge-base / rule-based modes, the same contract as
// setupServeTracing. One construction point for every AI consumer (recommend
// hybrid mode, diagnosis reasoning) so they cannot drift apart.
func buildServeLLMClient(cfg *config.Config) recommend.LLMClient {
	if cfg == nil || !cfg.AI.LLM.Enabled {
		return nil
	}
	client, err := recommend.NewLLMClient(recommend.LLMConfig{
		Provider:    cfg.AI.LLM.Provider,
		APIKey:      cfg.AI.LLM.APIKey,
		Model:       cfg.AI.LLM.Model,
		BaseURL:     cfg.AI.LLM.BaseURL,
		MaxTokens:   cfg.AI.LLM.MaxTokens,
		Temperature: cfg.AI.LLM.Temperature,
		Timeout:     cfg.AI.LLM.Timeout,
	})
	if err != nil {
		log.Warn("ai.llm client unavailable; AI paths stay in knowledge-base/rule-based mode", "error", err)
		return nil
	}
	return client
}

// buildServeChatOpsBots constructs and starts the configured webhook bots.
// Validation is fail-closed and names the offending bot: a bot silently
// skipped at boot would look like a working mirror that never delivers.
// Returns a manager with at least one registered, started bot.
func buildServeChatOpsBots(cfg config.ChatOpsConfig) (*chatops.BotManager, error) {
	if len(cfg.Bots) == 0 {
		return nil, fmt.Errorf("notify.chatops.enabled=true requires at least one bot (platform + name + webhook_url)")
	}
	mgr := chatops.NewBotManager()
	for i, b := range cfg.Bots {
		label := b.Name
		if label == "" {
			label = fmt.Sprintf("bots[%d]", i)
		}
		if b.Name == "" || b.WebhookURL == "" {
			return nil, fmt.Errorf("notify.chatops bot %q: name and webhook_url are required", label)
		}
		var (
			bot chatops.Bot
			err error
		)
		// One vocabulary for the platform field: the CLI's --platform and the
		// config path both go through chatops.ParsePlatform, so "lark",
		// "dingding", "dd", "Feishu" and " feishu " mean the same thing on
		// both paths. Before this, the config path switched on the raw
		// string and accepted only three exact spellings — the aliases the
		// CLI had always accepted were unreachable from a config file, and
		// the refusal message listed a hand-written platform list that
		// nothing compared against the adapters.
		platform, perr := chatops.ParsePlatform(b.Platform)
		if perr != nil {
			return nil, fmt.Errorf("notify.chatops bot %q: unknown platform %q (supported: %s)",
				label, b.Platform, strings.Join(chatops.PlatformSpellings(), ", "))
		}
		switch platform {
		case chatops.PlatformSlack:
			bot, err = chatops.NewSlackBot(chatops.SlackConfig{
				Name: b.Name, WebhookURL: b.WebhookURL, Secret: b.Secret, Timeout: b.Timeout,
			}, mgr.Router())
		case chatops.PlatformDingtalk:
			bot, err = chatops.NewDingtalkBot(chatops.DingtalkConfig{
				Name: b.Name, WebhookURL: b.WebhookURL, Secret: b.Secret, Timeout: b.Timeout,
			}, mgr.Router())
		case chatops.PlatformFeishu:
			bot, err = chatops.NewFeishuBot(chatops.FeishuConfig{
				Name: b.Name, WebhookURL: b.WebhookURL, Secret: b.Secret, Timeout: b.Timeout,
			}, mgr.Router())
		default:
			// Unreachable while chatops.SupportedPlatforms() and this switch
			// agree; the guard in cmd/levee/cmd_serve_chatops_test.go walks
			// every supported platform through this function, so adding a
			// platform without a branch here turns that guard red.
			return nil, fmt.Errorf("notify.chatops bot %q: platform %q has no adapter", label, platform)
		}
		if err != nil {
			return nil, fmt.Errorf("notify.chatops bot %q: %w", label, err)
		}
		if err := mgr.Register(bot); err != nil {
			return nil, fmt.Errorf("notify.chatops bot %q: %w", label, err)
		}
	}
	if err := mgr.StartAll(context.Background()); err != nil {
		return nil, fmt.Errorf("notify.chatops: start bots: %w", err)
	}
	return mgr, nil
}

// serveServices bundles the in-process service implementations the daemon
// (gRPC server + REST gateway) shares.
type serveServices struct {
	changeSvc   *grpc.ChangeService
	templateSvc *grpc.TemplateService
	targetSvc   *grpc.TargetService
	auditSvc    *grpc.AuditService
	systemSvc   *grpc.SystemService
	// inventorySvc is built here rather than at its registration site so that
	// "every service the process serves carries the policy" is a property of
	// this one function — and of one test.
	inventorySvc *grpc.InventoryService
	// agentSvc is the agent-registry RPC (see internal/grpc/agent_service.go).
	// It is built here for the same reason as inventorySvc: the policy wiring of
	// every served service is one function's job. Nil means the served store
	// cannot persist agents, and RegisterExtraServices then installs the
	// Unimplemented stub rather than a registry that looks empty.
	agentSvc   pb.AgentServiceServer
	alertSvc   *grpc.AlertService
	diagSvc    *grpc.DiagnosisService
	convSvc    *grpc.ConversationService
	convEngine *conversation.ConversationEngine
	mobileSvc  *approval.MobileApprovalService
	// feedbackLearner owns candidate knowledge; handed back so the REST
	// gateway can expose human curation without constructing a second
	// learner over the same feedback.json.
	feedbackLearner *feedback.FeedbackLearner
	// gateSvc is the ad-hoc gate verification service (POST
	// /gates/verify); nil when the execution engine is not wired.
	gateSvc *grpc.GateService
	// approvalSvc is THE approval service the change service decides over.
	// It is handed back so the ChatOps inbound path records decisions
	// through the same instance — and therefore through the same
	// DecisionObserver fan-out (the room sees "1/2 approved") — instead of
	// a second service over the same store, which would decide without
	// anyone being told.
	approvalSvc *approval.Service
	// authzSvc is the loaded policy authorizer, handed back so runServe can
	// reconcile configured credentials against the registry (it is the only
	// place that sees both).
	authzSvc *authz.Authorizer
	// notifyMgr is the serving notification manager, handed back for the
	// same reason as authzSvc: runServe needs it where buildServeServices
	// cannot reach — the drift scheduler's detector alert sink. Nil unless
	// a notify channel is enabled.
	notifyMgr *notify.NotificationManager
	// chatOpsMgr carries the started ChatOps bots (nil unless
	// notify.chatops.enabled) so runServe's shutdown path can stop them.
	chatOpsMgr *chatops.BotManager
}

// buildEngineServeOptions assembles the wiring.Option set for the execution
// engine. Split out of buildServeServices, whose cyclomatic complexity had
// outgrown the lint budget: the behaviour here is the same code, but an
// enabled-but-unusable notify.webhook channel now comes back as an error so the
// caller can refuse the boot instead of installing a channel that never delivers.
// resolveGatePrometheusURL resolves the Prometheus HTTP base URL
// the slo verification gates query. The explicit CLI flag
// --engine-gate-prometheus wins; when it is empty the
// verify.prometheus_url config key is the fallback. Both empty
// yields the empty string, which keeps slo gates fail-closed.
func resolveGatePrometheusURL(flagURL, configURL string) string {
	if flagURL != "" {
		return flagURL
	}
	return configURL
}

func buildEngineServeOptions(cfg *config.Config, store state.Store,
	credResolver *serveCredentialResolver, execGuard *cluster.ExecutionGuard,
	approvalSvc *approval.Service, notifyMgr *notify.NotificationManager) ([]wiring.Option, error) {
	var opts []wiring.Option
	if credResolver != nil {
		opts = append(opts, wiring.WithCredentialResolver(credResolver))
		log.Info("execution engine enabled with credential resolution for target channels")
	} else {
		log.Warn("execution engine enabled WITHOUT LEVEE_MASTER_PASSWORD: channels will dial targets without credentials")
	}
	if serveOptEngineMaxParallel > 0 {
		opts = append(opts, wiring.WithMaxParallelRuns(serveOptEngineMaxParallel))
	}
	// lock.ttl bounds a held target lock; the per-run runner renews the
	// lease at TTL/3, so the TTL is the crash-safety bound, not the hold
	// duration. The config default (5m) matches the engine's previous
	// hardcoded DefaultLockTTL, so wiring it changes no default behaviour.
	opts = append(opts, wiring.WithLockTTL(cfg.Lock.TTL))
	gatePrometheusURL := resolveGatePrometheusURL(serveOptEngineGatePrometheus, cfg.Verify.PrometheusURL)
	if gatePrometheusURL != "" {
		opts = append(opts, wiring.WithGatePrometheusURL(gatePrometheusURL))
		log.Info("execution engine slo gates will query Prometheus", "url", gatePrometheusURL)
	} else {
		log.Info("execution engine slo gates have no Prometheus URL: declared slo gates fail closed")
	}
	// Plugin gates (second execution surface): resolve declared plugin names
	// against the deployment's registry. A missing registry file means no
	// plugin checks can run; declared plugin gates fail closed at plan time
	// with the resolver present but empty (the resolver itself returns the
	// named reason at check time).
	opts = append(opts, wiring.WithGatePluginResolver(pluginGateResolverFromRegistry(cfg)))
	registryExists, registryErr := pluginRegistryExists(cfg)
	if registryErr != nil {
		return nil, fmt.Errorf("serve: plugin gate registry: %w", registryErr)
	}
	if !registryExists {
		log.Warn("execution engine plugin gates have no registry: declared plugin gates will fail at check time with the registry reason", "registry", pluginRegistryPath(cfg))
	} else {
		log.Info("execution engine plugin gates will resolve plugin names against the registry", "registry", pluginRegistryPath(cfg))
	}
	if serveOptEngineSnapshotDir != "" {
		opts = append(opts, wiring.WithSnapshotDir(serveOptEngineSnapshotDir))
		log.Info("execution engine snapshot capture enabled; strategy-snapshot steps capture target files pre-apply and restore on rollback", "dir", serveOptEngineSnapshotDir)
	} else {
		log.Warn("execution engine snapshot dir not set; plans declaring strategy-snapshot will be rejected before apply")
	}
	// Outbound notification transport for rollback grading (notify.webhook).
	// The manager is built by buildServeServices to keep one object shared
	// with the run lifecycle mirror; with no channel configured it is nil and
	// newRunNotifySink stays nil — the honest no-transport path.
	if notifyMgr != nil {
		opts = append(opts, wiring.WithNotificationManager(notifyMgr))
	}
	// The change calendar rides on the same database handle as the run
	// records: `levee calendar freeze` writes to the database its own
	// configuration names, and the gates in internal/wiring read the handle
	// opened here. Failing to open it is logged as the hole it leaves,
	// because a server that plans happily while its operator believes
	// freezes are enforced is worse than one that says it cannot check.
	// buildServeServices has no request context, so this uses a background
	// one: two reads at process start, nothing to cancel.
	calCtx := context.Background()
	if cal, calErr := calendarFor(calCtx, store); calErr != nil {
		log.Warn("serve: change calendar UNAVAILABLE — freeze periods will not block plan or apply",
			"error", calErr)
	} else {
		opts = append(opts, wiring.WithChangeCalendar(cal))
		log.Info("serve: change calendar wired — freeze periods refuse plan and apply for covered targets",
			"driver", state.StoreDriver(store), "location", cfg.Database.StoreLocation())
		// An empty table is not evidence that nobody declared a freeze: the
		// CLI writes to whatever database *its* --config names, so a
		// mismatched config leaves this server enforcing nothing while an
		// operator holds a list of freeze periods. Say so at startup instead
		// of letting the gate look enforced.
		if windows, lerr := cal.ListWindows(calCtx, calendar.WindowFilter{}); lerr == nil && len(windows) == 0 {
			log.Warn("serve: change calendar has no windows in this database — a freeze created by `levee calendar freeze` "+
				"under a different --config lands in another database and will not be enforced here",
				"location", cfg.Database.StoreLocation())
		}
	}
	if execGuard != nil {
		// Cluster mode: executions are fenced by run_execution leases.
		// Begin failure refuses the run outright (no invisible
		// takeover candidates) and losing the lease mid-flight stops
		// the executor without rolling back.
		opts = append(opts,
			wiring.WithExecutionGuard(clusterExecGuardAdapter{g: execGuard}, serveOptNodeID),
			wiring.WithExecLeaseTTL(serveOptClusterExecLeaseTTL))
	}
	// Human gates get a transport. Without one the engine refuses to plan or run
	// any workflow declaring `human` (fail-closed), so installing it here is what
	// makes such workflows usable at all. The decision surface is `levee gate
	// approve|reject <run> <gate>`, whose record is isolated from the change
	// approval chain (see approval.GateApprover).
	if approvalSvc != nil {
		opts = append(opts, wiring.WithGateApprover(approval.NewGateApprover(approvalSvc)))
	}
	// Installed module plugins' action classification joins the plan-time
	// irreversibility gate: a declared destructive action is refused unless the
	// workflow lists the pair in allow_irreversible, and an unclassified action
	// is judged irreversible — the same judgement a built-in `pkg.remove` gets.
	// Read from the registry (a stable install-time fact), never by executing a
	// plugin; a present-but-unreadable registry refuses the boot rather than
	// quietly judging plugin steps reversible.
	pluginPolicy, policyErr := declaredPluginActionPolicy(context.Background(), cfg)
	if policyErr != nil {
		return nil, policyErr
	}
	if !pluginPolicy.IsEmpty() {
		opts = append(opts, wiring.WithPluginActionPolicy(pluginPolicy))
		log.Info("serve: plugin action classification wired into the plan-time irreversibility gate",
			"destructive", len(pluginPolicy.Destructive()),
			"reversible", len(pluginPolicy.Reversible()),
			"modules", len(pluginPolicy.Modules()))
	}
	// executor.* knobs: three-tier new-connection throttling plus the
	// in-batch concurrency default/ceiling. The limiter's acquire wait
	// is unbounded (timeout 0) so back-pressure, not rejection, is the
	// failure mode; the caller's ctx still bounds the wait.
	opts = append(opts, wiring.WithExecutorTuning(
		channel.NewLimiter(
			cfg.Executor.RateLimit.Global,
			cfg.Executor.RateLimit.PerChannel,
			cfg.Executor.RateLimit.PerTarget,
			0,
		),
		cfg.Executor.DefaultConcurrency,
		cfg.Executor.MaxConcurrency))
	// executor.connect_timeout / executor.exec_timeout bound one
	// dial and one module execution respectively. Zero leaves
	// that context unbounded (the pre-wiring behaviour).
	opts = append(opts, wiring.WithExecutorTimeouts(
		cfg.Executor.ConnectTimeout,
		cfg.Executor.ExecTimeout))
	return opts, nil
}

// loadAlertSources reads alert-sources.yaml and announces whether ingress
// identity is configured. A missing file is the normal unconfigured state (no
// error); a malformed one is a startup error. Kept out of buildServeServices,
// whose cyclomatic complexity is already at the lint budget.
func loadAlertSources(dataDir string) (*alert.SourceRegistry, error) {
	sources, err := alert.LoadSources(dataDir)
	if err != nil {
		return nil, fmt.Errorf("load alert sources: %w", err)
	}
	if sources.Configured() {
		log.Info("alert ingress identity enabled: ReceiveAlert requires a registered per-source credential",
			"sources", len(sources.Names()))
	}
	return sources, nil
}

// installRunEventSinks wires the run lifecycle funnel's consumers: the chat
// room projection and the full webhook mirror. Either may be nil, and
// CombineRunEventSinks returns nil when both are, which leaves the decorator
// inert (the pre-funnel behaviour). Kept out of buildServeServices, whose
// cyclomatic complexity is already at the lint budget.
func installRunEventSinks(runEvents *wiring.RunEventStore, chatOpsBridge *chatopsbridge.ApprovalBridge, notifyMgr *notify.NotificationManager) {
	var sinks []wiring.RunEventSink
	if chatOpsBridge != nil {
		sinks = append(sinks, chatOpsBridge.OnRunTransition)
	}
	if notifyMgr != nil {
		sinks = append(sinks, notify.NewRunLifecycleMirror(notifyMgr, webhookChannelName).OnTransition)
		log.Info("webhook run lifecycle mirror enabled", "channel", webhookChannelName)
	}
	runEvents.SetSink(wiring.CombineRunEventSinks(sinks...))
}

// announceApprovalExpiry fans one settled approval expiry out to every mirror
// and leaves the trace row on the run timeline. The nil checks live here rather
// than inline in buildServeServices: that function sits on its cyclomatic
// budget (gocyclo fails above 30) and each mirror costs a branch.
func announceApprovalExpiry(ctx context.Context, store state.Store, chatOps *chatopsbridge.ApprovalBridge, itsm *jira.ApprovalBridge, a *approval.Approval) {
	if chatOps != nil {
		chatOps.OnApprovalExpired(a)
	}
	// The Jira mirror gets the same moment: an ITSM record that still shows an
	// open approval issue after the timeout has passed is a lie the room does
	// not tell.
	if itsm != nil {
		itsm.OnApprovalExpired(a)
	}
	// The sweeper writes through the non-tenant store; carry the owning tenant
	// so a tenant-scoped trace listing still sees the expiry row. The domain
	// Approval does not carry TenantID, so read it from the run it belongs to.
	tenantID := ""
	if run, err := store.GetRun(ctx, a.RunID); err == nil && run != nil {
		tenantID = run.TenantID
	}
	if err := store.CreateTrace(ctx, &state.Trace{
		ID:        newID("trc-"),
		RunID:     a.RunID,
		Event:     "approval_expired",
		Actor:     "approval-sweeper",
		Timestamp: time.Now().UTC(),
		TenantID:  tenantID,
	}); err != nil {
		log.Warn("approval expiry: trace write failed", "approval_id", a.ID, "error", err)
	}
}

// buildServeServices constructs the in-process service implementations,
// mirroring the CLI code paths. Split out of runServe; behaviour unchanged.
// execGuard is non-nil only in cluster mode: it attaches the execution
// fencing to the engine so cluster-mode executions register leases and
// every write is epoch-checked.
// ctx drives the background loops this function starts (the approval expiry
// sweeper); it is serve's lifecycle context so a shutdown also stops them.
// buildServeCredentialResolver wires the encrypted credential store behind
// LEVEE_MASTER_PASSWORD, extracted from buildServeServices for the gocyclo gate
// (same extraction round as loadTargetOwnershipRegistry). Its three-branch
// shape (no password / store failed / ok) is one concern with three log
// outcomes, and each outcome is an operator-facing sentence rather than a
// decision the caller acts on: nil simply means "probe unauthenticated", which
// is the documented serve-mode limitation.
func buildServeCredentialResolver(store state.Store, encryption string) *serveCredentialResolver {
	mp := os.Getenv("LEVEE_MASTER_PASSWORD")
	if mp == "" {
		log.Info("LEVEE_MASTER_PASSWORD not set; target checks will probe without credentials " +
			"(no resolver configured)")
		return nil
	}
	credStore, err := credential.NewCredentialStoreWithAlgorithm(store, mp, encryption)
	if err != nil {
		log.Warn("credential store unavailable; target checks will probe without credentials",
			"error", err)
		return nil
	}
	log.Info("target checks will resolve stored credentials for probes")
	return &serveCredentialResolver{store: credStore}
}

// loadTargetOwnershipRegistry reads the platform-side host-ownership facts
// (target-ownership.yaml), extracted from buildServeServices for the same
// reason #190 pulled buildServeServices' complexity back under the gocyclo
// gate: the loading-and-log block is one concern with its own error shape, and
// inlining it here put the function back over 30.
//
// Missing file is normal (labels-only behaviour); a broken one refuses startup,
// like the matrix and policies. A configured registry is announced with its
// size so an operator can see the fact source took effect.
func loadTargetOwnershipRegistry(cfg *config.Config, store state.Store) (*inventory.OwnershipRegistry, error) {
	reg, err := inventory.LoadOwnership(cfg.Server.DataDir)
	if err != nil {
		return nil, fmt.Errorf("load target ownership: %w", err)
	}
	if reg.Configured() {
		log.Info("target ownership registry loaded", "hosts", len(reg.Hostnames()))
		// The audit keeps the registry from drifting away from the rows it
		// governs: policy resolves the REGISTRY, but the console's target
		// table still SHOWS labels — a row saying "dev" under a registry fact
		// of "prod" is a lie the operator can see. One WARN per conflict, or
		// one aggregate line when there are many.
		if rows, lerr := store.ListTargets(context.Background(), state.TargetFilter{}); lerr == nil {
			conflicts := inventory.LabelConflicts(reg, rows)
			switch len(conflicts) {
			case 0:
				log.Info("target ownership registry consistent with inventory labels")
			case 1:
				c := conflicts[0]
				log.Warn("target ownership registry conflicts with inventory label (policy uses the registry; relabel the row or fix the file)",
					"host", c.Hostname, "registry_env", c.RegistryEnv, "label_env", c.LabelEnv)
			default:
				hosts := make([]string, 0, len(conflicts))
				for _, c := range conflicts {
					hosts = append(hosts, c.Hostname+"("+c.LabelEnv+"->"+c.RegistryEnv+")")
				}
				log.Warn("target ownership registry conflicts with inventory labels (policy uses the registry; relabel the rows or fix the file)",
					"count", len(conflicts), "hosts", hosts)
			}
		}
	}
	return reg, nil
}

// armSystemPartition wires the disconnect-policy probe into the status surface
// (disconnect policy Q3). It is a function of its own so buildServeServices
// does not grow another branch — that function already sits at the
// cyclomatic-complexity ceiling, and the guard that keeps it there is a
// signal, not an obstacle to route around silently.
func armSystemPartition(systemSvc *grpc.SystemService, checker *partition.Checker) {
	if checker == nil {
		return
	}
	systemSvc.WithPartitionChecker(checker)
}

func buildServeServices(ctx context.Context, store state.Store, runEvents *wiring.RunEventStore,
	cfg *config.Config, execGuard *cluster.ExecutionGuard) (serveServices, error) {
	// The run lifecycle funnel arrives pre-built (runServe constructs it
	// before the background loops so the takeover loop crosses the same
	// seam; see the rationale there). Every service below receives the
	// store the caller passed, which is already funnel-wrapped, so
	// whatever writes a run status (apply, retry, takeover, pause, CLI) —
	// the transition crosses one seam. The sink is installed later, once
	// the ChatOps bridge exists (a nil sink drops events: the decorator is
	// inert until then, and in deployments without chatops entirely).
	// Credential store first: the engine (when enabled) and target probing
	// share the encrypted store backed by LEVEE_MASTER_PASSWORD. Without it
	// the resolver stays nil (disabled): CheckTarget probes unauthenticated
	// and engine channels dial targets without credentials. Documented
	// limitation: serve mode has no other master-password source today —
	// there is no --master-password flag or keyfile mechanism to wire instead.
	credResolver := buildServeCredentialResolver(store, cfg.Credential.Encryption)

	// Approval service over the same store: PlanChange kicks off the
	// approval chain (R4 risk-tiered routing; see ChangeService.
	// kickoffApproval) and ApproveChange/RejectChange then find real
	// pending records. Before this wiring those RPCs only ever saw
	// manually seeded rows. Built before the engine because the engine's
	// human-gate transport reads the same service. Its DecisionGuard is
	// installed further down, where the policy authorizer is loaded —
	// until then votes are roster-judged only (the historical posture).
	approvalSvc := approval.NewService(newApprovalStoreAdapter(store))

	// ChatOps bots (notify.chatops.*, disabled by default) are built BEFORE the
	// engine because the gate-verdict broadcast is an engine construction
	// option, not a post-hoc setter: a verdict only ever arrives during a run,
	// and "which sink is installed" is fixed when the runner is constructed per
	// change. Building here also keeps one object for both mirrors — the same
	// bridge projects approval lifecycle events (installed below, once
	// changeSvc exists) and gate verdicts (passed into the engine opts).
	//
	// Disabled installs nothing and leaves both nil, which every consumer below
	// treats as "announce nothing" — see chatopsbridge.OnGateVerdict's guards.
	var chatOpsMgr *chatops.BotManager
	var chatOpsBridge *chatopsbridge.ApprovalBridge
	if cfg.Notify.ChatOps.Enabled {
		mgr, cerr := buildServeChatOpsBots(cfg.Notify.ChatOps)
		if cerr != nil {
			return serveServices{}, cerr
		}
		chatOpsMgr, chatOpsBridge = mgr, chatopsbridge.NewApprovalBridge(mgr)
	}

	// Outbound notification transport (notify.webhook) is built here rather
	// than inside the engine options: two consumers need the same manager —
	// the engine's rollback grader and the run lifecycle mirror below. An
	// enabled-but-unusable webhook refuses the boot (same rule as
	// notify.chatops.*); disabled leaves it nil.
	notifyMgr, notifyErr := buildServeNotifyManager(cfg.Notify)
	if notifyErr != nil {
		return serveServices{}, notifyErr
	}

	// Notifier plugins (the plugin system's first engine consumption
	// point): every ENABLED plugin of type "notify" in the registry joins
	// the same manager, so run lifecycle, drift alerts and rollback grades
	// reach operator-installed channels exactly as they reach the webhook.
	// The registry file being absent is the unconfigured state; a present
	// but unusable channel refuses the boot, same as the webhook.
	// Plugin execution surfaces active at boot: enabled notifier plugins join
	// the notification manager (run lifecycle, drift alerts and rollback
	// grades reach operator-installed channels exactly as they reach the
	// webhook), and enabled module plugins join the process-wide executor, so
	// a step whose `module:` names the plugin dispatches to it. One call
	// because this function's cyclomatic budget is already spent. Absent
	// registry = unconfigured; a present-but-unusable plugin refuses the boot.
	notifyMgr, pnErr := installPluginExecutionSurfaces(ctx, cfg, notifyMgr)
	if pnErr != nil {
		return serveServices{}, pnErr
	}

	// Execution engine (--engine-enabled, off by default). When wired, the
	// ChangeService gains real plan generation (persisted plan artifacts)
	// and apply execution via internal/wiring; when nil, ApplyChange keeps
	// refusing with FailedPrecondition ("status-only mode") instead of
	// pretending to execute.
	var engine *grpc.EngineAdapter
	var eng *wiring.Engine
	if serveOptEngineEnabled {
		opts, optsErr := buildEngineServeOptions(cfg, store, credResolver, execGuard, approvalSvc, notifyMgr)
		if optsErr != nil {
			return serveServices{}, optsErr
		}
		if chatOpsBridge != nil {
			opts = append(opts, wiring.WithGateObserver(chatOpsBridge.OnGateVerdict))
		}
		eng = wiring.NewEngine(store, opts...)
		engine = eng.Adapter()
		log.Info("serve: execution engine wired (--engine-enabled); PlanChange generates persisted plans and ApplyChange executes approved changes")
	} else {
		// The wording matters: "Plan/approve remain fully functional"
		// described a deployment where plan returns an EMPTY plan and
		// approve answers 412, so the console's plan button looks broken
		// rather than disabled. Say what works and what does not.
		log.Info("serve: execution engine NOT wired (--engine-enabled=false): read paths (changes, details, audit log, ticket, inventory) work; " +
			"plan has no engine to generate an execution plan and approve therefore cannot start — start with --engine-enabled for the full plan→approve→apply path")
		warnNotifyTransportWithoutEngine(cfg)
	}

	// Outbound ITSM Jira mirror (notify.jira.*): decision comments and
	// kickoff issues keep the org's change record where ITSM lives.
	// Disabled (the default) keeps everything a no-op; enabled requires
	// url/project/token, else wiring fails loudly.
	jiraBridge := jira.NewApprovalBridge(cfg.Notify.Jira)
	if cfg.Notify.Jira.Enabled {
		if cfg.Notify.Jira.URL == "" || cfg.Notify.Jira.ProjectKey == "" || cfg.Notify.Jira.APIToken == "" {
			return serveServices{}, fmt.Errorf("notify.jira.enabled=true requires url, project_key and api_token (or LEVEE_NOTIFY_JIRA_API_TOKEN)")
		}
		approvalSvc.WithDecisionObserver(jiraBridge.OnDecision)
		log.Info("jira approval mirror enabled",
			"url", cfg.Notify.Jira.URL, "project", cfg.Notify.Jira.ProjectKey)
	}

	changeSvc := grpc.NewChangeService(store, engine, approvalSvc, nil)
	// Disconnect policy (docs/design-disconnect-policy.md): Q1 = A 全拒 for new
	// apply/approval, Q3 = the read-only whitelist carries a partition marker.
	// Both are wired only for the driver the policy is about: a partitioned node
	// is a node that lost the shared database, which is the PostgreSQL cluster
	// store. Single-node SQLite has no database to lose — its store is a local
	// file — so it gains no checker and behaves exactly as before.
	//
	// Underlying() unwraps the multi-tenant decorator: the Pinger lives on the
	// concrete store, and a tenant wrapper must not hide it (the same reason
	// StoreDriver unwraps before naming the driver).
	var partitionChecker *partition.Checker
	if state.StoreDriver(store) == state.DriverPostgres {
		if p, ok := state.Underlying(store).(partition.Pinger); ok {
			partitionChecker = partition.NewChecker(p, partition.DefaultTimeout)
			changeSvc.WithPartitionChecker(partitionChecker)
			log.Info("disconnect policy armed: new apply/approval fail closed while the database is unreachable")
		} else {
			log.Warn("cluster store does not answer a liveness probe; disconnect policy NOT armed")
		}
	}
	if jiraBridge != nil {
		changeSvc.WithApprovalCreateObserver(jiraBridge.OnApprovalCreated)
	}

	// ChatOps approval mirror: approval lifecycle events are projected onto
	// Slack / DingTalk / Feishu webhook bots, so approvers see the ask where
	// they already work. The bots themselves were built above (the engine
	// needed one of their hooks at construction time); this is where the two
	// service-side observers attach, because changeSvc did not exist yet.
	// Disabled (the default) installs nothing. The observer slots are fan-out,
	// so this composes with the Jira mirror instead of displacing it. Bots are
	// started by buildServeChatOpsBots (their event channels drop events while
	// unstarted) and stopped by runServe's shutdown path via the manager carried
	// back in serveServices.
	if chatOpsBridge != nil {
		approvalSvc.WithDecisionObserver(chatOpsBridge.OnDecision)
		changeSvc.WithApprovalCreateObserver(chatOpsBridge.OnApprovalCreated)
		log.Info("chatops approval mirror enabled", "bots", chatOpsMgr.Names())
	}

	// Run lifecycle fan-out: the chat room gets the three named moments
	// (chatOpsBridge), the webhook mirror gets the full stream including the
	// intermediate hops the room stays silent on.
	installRunEventSinks(runEvents, chatOpsBridge, notifyMgr)

	// Approval expiry sweep: the driver CheckExpiry never had (see
	// internal/approval/expiry.go). Every sweep settles timed-out pending
	// approvals durably, then announces them (chat card + a trace row on
	// the run timeline, so the console shows WHY a change stopped moving).
	// Runs regardless of chatops: expiry is governance, the card is a
	// courtesy. The interval comes from approval.expiry_sweep_interval
	// (<= 0 disables the sweep entirely, documented in the config).
	//
	// Tenant note: the sweep is a trusted cross-tenant background loop with no
	// request tenant. The serving store (store) is tenant-wrapped when
	// tenant.enabled is on, and its Resolver fails closed without a request
	// tenant — a sweeper over it fails every tick and expires nothing. Like the
	// takeover/dispatch loops, background work runs over runEvents (the funnel,
	// NOT the tenancy wrapper).
	sweepApprovalSvc := approval.NewService(newApprovalStoreAdapter(runEvents))
	expirySweeper := approval.NewExpirySweeper(sweepApprovalSvc, cfg.Approval.ExpirySweepInterval,
		func(ctx context.Context, expired []approval.Approval) {
			for _, a := range expired {
				announceApprovalExpiry(ctx, runEvents, chatOpsBridge, jiraBridge, &a)
			}
		})
	go expirySweeper.Run(ctx)

	// Audit retention sweep: audit.retention_days was a declared
	// but unconsumed knob (d11). The sweeper exports audit rows
	// older than the floor to an append-only JSONL archive under
	// <dataDir>/audit-archive/ and records a retention_archive
	// action. It never deletes live rows: the audit table is WORM
	// and hash-chained, and the tender's M-02 requirement is a
	// retention FLOOR (>= 6 months) that retaining every row
	// satisfies. The interval comes from audit.retention_sweep_interval
	// (<= 0 disables the sweep entirely). Same tenant rule as above: the
	// retention window is a platform policy across every tenant, so it runs
	// over the non-tenant store.
	retentionSweeper := audit.NewRetentionSweeper(runEvents,
		filepath.Join(cfg.Server.DataDir, "audit-archive", "audit-archive.jsonl"),
		cfg.Audit.RetentionDays, cfg.Audit.RetentionSweepInterval)
	go retentionSweeper.Run(ctx)

	// The three-tier approval timeouts become the kickoff record's real
	// expiry: standard → standard_timeout, high → high_timeout, emergency →
	// emergency_supplement (the config comments' documented semantics, now
	// enforceable through the sweeper above). Without this resolver the
	// kickoff keeps its legacy hardcoded 24h (see ChangeService).
	changeSvc.WithApprovalExpiryResolver(approvalExpiryResolverFromConfig(cfg))

	// OpsMesh platform integration (opsmesh.*): the outcome of ALERT-DRIVEN
	// fixes is reported back so the platform can close its alert and train
	// its recommendation engine (docs/opsmesh-integration-design.md §6.2).
	// Disabled (the default) installs nothing; enabled requires base_url,
	// else the boot fails loudly.
	if cfg.OpsMesh.Enabled {
		if cfg.OpsMesh.BaseURL == "" {
			return serveServices{}, fmt.Errorf("opsmesh.enabled=true requires base_url")
		}
		var httpClient *http.Client
		if cfg.OpsMesh.Timeout > 0 {
			httpClient = &http.Client{Timeout: cfg.OpsMesh.Timeout}
		}
		changeSvc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
			BaseURL:    cfg.OpsMesh.BaseURL,
			APIKey:     cfg.OpsMesh.APIKey,
			HTTPClient: httpClient,
		}))
		log.Info("opsmesh result reporting enabled", "base_url", cfg.OpsMesh.BaseURL)
	}

	// Bulk pause/resume authorization. The API used to bypass whatever
	// grant list `levee pause all` honours, so configuring permissions
	// changed nothing over the wire. With no grants configured the actions
	// stay open on purpose — bulk pause is an incident mitigation, and
	// losing it to a config key nobody ever wrote would trade a governance
	// gap for an outage — but the posture is announced, because a silent
	// gap is exactly what made this a finding.
	if len(cfg.Permission.BulkGrants) > 0 {
		bulkAuth := pause.NewSimplePermissionChecker(cfg.Permission.BulkGrants)
		bulkAuth.SetDenyRecorder(pause.NewDenialAuditRecorder(store))
		changeSvc.WithBulkPauseAuthorizer(bulkAuth)
		log.Info("bulk pause/resume authorization enabled",
			"granted_actors", len(cfg.Permission.BulkGrants))
	} else {
		log.Warn("bulk pause/resume authorization is NOT configured: every authenticated caller may pause or resume ALL changes; set permission.bulk_grants to restrict",
			"permissions", pause.PermissionPauseAll+"/"+pause.PermissionResumeAll)
	}
	// Change-scoped policy authorisation (plan / apply / rollback / approve /
	// reject) plus the fleet surfaces (inventory, template library, audit
	// trail, system) — see internal/grpc/resource_authz.go for the posture each
	// RPC gets. Different posture from the bulk grant list above: a policy that
	// exists but cannot be parsed stops startup, because silently degrading to
	// "not enforced" would leave an operator believing a policy is active. An
	// absent policy is not an error — it is announced instead.
	authzSvc, err := authz.Load(cfg.Server.DataDir, cfg.Permission.DefaultEnv)
	if err != nil {
		return serveServices{}, fmt.Errorf("load authorization policy: %w", err)
	}
	// SA-007: a refusal is persisted, not only returned. Without this the
	// authorizer still refuses correctly — and the refusal exists nowhere but
	// in the client's error message, which the client may simply drop. Same
	// recorder the bulk pause checker above installs, so both paths write the
	// same audit row; installed here because this is the one place the serving
	// process builds the authorizer (cmd/levee/serve_authz_recorder_test.go
	// pins that this line stays next to the Load call).
	authzSvc = authzSvc.WithDenialRecorder(audit.NewDenialRecorder(store))
	changeSvc.WithAuthorizer(authzSvc)
	// Same registry, same recorder, now on the votes themselves: every
	// approval cast directly against approvalSvc (mobile deep links, and
	// the gRPC path whose own RPC-level check this duplicates as defence in
	// depth) is judged in the change's environment. Unenforced (no matrix)
	// changes nothing: the guard's Decide reports Enforced=false and the
	// vote proceeds.
	approvalSvc.WithDecisionGuard(&grpc.ApprovalDecisionGuard{
		Auth:  authzSvc,
		Store: store,
	})
	if authzSvc.Enforced() {
		log.Info("authorization enabled: change and fleet RPCs enforce the permission matrix",
			"registered_subjects", len(authzSvc.Registered()),
			"default_env", cfg.Permission.DefaultEnv)
	} else {
		log.Warn("authorization is NOT configured: every authenticated caller may apply changes, rewrite inventory and read the audit trail; write permissions.yaml (see `levee team add`) to enforce policy")
	}

	// Ingress identity for alerts (alert-sources.yaml): which monitor may speak,
	// and which environment its alerts belong to. A missing file is the normal
	// unconfigured state — ReceiveAlert keeps its historical
	// authentication-only posture — while a malformed one stops startup rather
	// than silently dropping the credential requirement (same rule as the matrix
	// and policies above).
	alertSources, err := loadAlertSources(cfg.Server.DataDir)
	if err != nil {
		return serveServices{}, err
	}

	// The template service serves the FILE library the CLI writes to. It used
	// to be built with a nil library, which left it with an empty in-memory
	// registry filled only by CreateTemplate RPCs: `levee template create` (the
	// command people actually use) writes files, so a remote list would have
	// answered "no templates" to an operator who had several. Opening the same
	// directory the CLI opens is what makes the remote answer mean the same
	// thing as the local one.
	tmplLib, err := template.NewTemplateLibrary(templateDir(cfg))
	if err != nil {
		return serveServices{}, fmt.Errorf("open template library: %w", err)
	}
	templateSvc := grpc.NewTemplateService(store, tmplLib).WithAuthorizer(authzSvc)
	changeSvc.WithTemplateService(templateSvc)
	targetSvc := grpc.NewTargetService(store, nil).WithAuthorizer(authzSvc)
	if credResolver != nil {
		// Credential-aware probing: CheckTarget probes targets with their
		// stored credentials instead of unauthenticated.
		targetSvc.WithCredentialResolver(credResolver)
	}
	auditSvc := grpc.NewAuditService(store).WithAuthorizer(authzSvc)
	inventorySvc := grpc.NewInventoryService(store).WithAuthorizer(authzSvc)
	systemSvc := grpc.NewSystemService(
		store, cfg, optConfigPath,
		version, commitHash, buildTime, goVersion, time.Now(),
	).WithAuthorizer(authzSvc)
	// Q3: the status surface answers during a partition, but it must carry the
	// marker — a health check that reports zero active runs while the platform
	// cannot see its own runs is a false all-clear.
	armSystemPartition(systemSvc, partitionChecker)
	// The agent registry is the one served store that is deliberately NOT
	// tenant-scoped: an agent record describes a process, not a customer's
	// change, and `agents` has no tenant column. Reading it through the tenant
	// wrapper would make `levee agent list --remote` answer differently
	// depending on whether tenancy happens to be enabled — the way the calendar
	// gate once silently stopped working.
	agentSvc := serveAgentRegistry(slog.Default(), state.Underlying(store), authzSvc)
	// Alert ingestion stays stand-alone here (the AlertService keeps its own
	// bounded ring); run `levee alert serve` for the full gateway with
	// Prometheus/custom adapters. Diagnosis and conversation get real engines
	// so the corresponding RPCs are functional in serve mode instead of
	// returning Unimplemented.
	alertSvc := grpc.NewAlertService(nil, slog.Default()).
		WithAuthorizer(authzSvc).
		WithAlertSources(alertSources)
	diagEngine, diagErr := newServeDiagEngine(cfg)
	if diagErr != nil {
		log.Warn("diagnosis engine unavailable; Diagnose RPC will report Unimplemented", "error", diagErr)
	}
	// The resolver deliberately reads the TENANT-WRAPPED store, unlike
	// agentSvc above: a host outside this caller's tenant resolves to
	// "not known" and Diagnose is refused, which is the safe answer. Handing it
	// `state.Underlying(store)` would resolve the real environment instead — and
	// a caller holding `apply` in dev could then diagnose another tenant's host,
	// because the matrix knows nothing about tenancy and nothing downstream
	// re-checks it. The cost is a refusal message that says the inventory does
	// not know the host when the narrower truth is that it is not yours.
	ownershipReg, oerr := loadTargetOwnershipRegistry(cfg, store)
	if oerr != nil {
		return serveServices{}, oerr
	}
	diagSvc := grpc.NewDiagnosisService(diagEngine, slog.Default()).
		WithAuthorizer(authzSvc).
		WithTargetEnvResolver(grpc.TargetEnvResolver(store, ownershipReg))
	// The WRITE side of the same facts. Reading policy already prefers the
	// registry (the resolver above); without this, a write could still assert an
	// environment the platform says is false, and the gate would judge the
	// claim instead of the machine. Wired here rather than at the construction
	// sites above so the load has exactly one value handed to every consumer —
	// cmd/levee/cmd_serve_ownership_test.go pins that the resolver gets the
	// loader's value, and the same variable feeds these two calls.
	targetSvc.WithOwnershipRegistry(ownershipReg)
	inventorySvc.WithOwnershipRegistry(ownershipReg)
	// Multi-turn LLM reasoning on top of the rule-based diagnosis, when the
	// ai.llm section is enabled. Split out of this function (whose cyclomatic
	// complexity sits at the lint budget) — see installServeDiagnosisReasoner.
	installServeDiagnosisReasoner(diagSvc, cfg)
	kb, feedbackLearner := buildServeKnowledgeBase(cfg, runEvents, changeSvc)
	convEngine, convErr := newServeConvEngine(cfg, changeSvc, kb, diagEngine, alertSvc, diagSvc)
	if convErr != nil {
		return serveServices{}, convErr
	}
	convSvc := grpc.NewConversationService(convEngine, slog.Default()).WithAuthorizer(authzSvc)

	// Mobile approval: wire the deeplink approve/reject endpoints so the
	// REST gateway's /changes/deeplink/* routes work out of the box. The
	// service reuses approvalSvc, so deep-link votes pass the same
	// DecisionGuard (policy matrix) as every other vote when one is loaded.
	mobileSvc, servePushMgr := installServeMobileApproval(approvalSvc, cfg.Server.DataDir)
	wireServeMobileApprovalPush(ctx, changeSvc, mobileSvc, servePushMgr)

	// Ad-hoc gate verification (POST /gates/verify): only meaningful
	// with a live engine (channel dialing + Prometheus URL). Without
	// the engine the gateway leaves the route unmounted (404) — cmd
	// checks against remote targets would have no honest transport.
	var gateSvc *grpc.GateService
	if eng != nil {
		// A cmd check executes a command on a remote host with the
		// platform's stored credentials: it carries the apply
		// permission on the target's environment, like the engine's
		// own dial. Without an authorizer the endpoint keeps the
		// deployment-wide no-policy default every other service uses.
		gateSvc = grpc.NewGateService(store, eng.Dial, resolveGatePrometheusURL(serveOptEngineGatePrometheus, cfg.Verify.PrometheusURL)).
			WithAuthorizer(authzSvc)
	}
	return serveServices{
		changeSvc: changeSvc, templateSvc: templateSvc, targetSvc: targetSvc,
		auditSvc: auditSvc, systemSvc: systemSvc, alertSvc: alertSvc,
		inventorySvc: inventorySvc, agentSvc: agentSvc,
		diagSvc: diagSvc, convSvc: convSvc, convEngine: convEngine, mobileSvc: mobileSvc,
		feedbackLearner: feedbackLearner,
		gateSvc:         gateSvc, authzSvc: authzSvc, chatOpsMgr: chatOpsMgr,
		approvalSvc: approvalSvc, notifyMgr: notifyMgr,
	}, nil
}

// wireServeMobileApprovalPush attaches the "an approval chain was just
// created — tell the approvers" fan-out to the change service. It lives here
// rather than inside installServeMobileApproval because the moment belongs to
// ChangeService.kickoffApproval, not to the service that merely holds the
// push manager: wiring the manager and never calling it was A-3's gap.
//
// No-op when push is not configured. The mobile service would otherwise log
// "push disabled" on every approval instead of once at startup, and a
// deployment without credentials has nothing to notify with.
//
// Extracted from buildServeServices, which sits on its gocyclo budget.
func wireServeMobileApprovalPush(ctx context.Context, changeSvc *grpc.ChangeService, mobileSvc *approval.MobileApprovalService, pushMgr *push.PushManager) {
	if pushMgr == nil {
		return
	}
	changeSvc.WithApprovalCreateObserver(func(a *approval.Approval) {
		_ = mobileSvc.NotifyApprovalRequest(ctx, a)
	})
	log.Info("serve: mobile approval push wired (approval kickoff → approvers' registered devices)")
}

// reconcileCredentialsWithRegistry reports configured credentials whose subject
// the registry does not know. Split out of runServe (which sits at the gocyclo
// threshold) and kept next to the other composition-root helpers.
//
// The check exists because such a caller is silently unusable once a matrix is
// configured: every governance action it attempts will be denied, and finding
// that out from the first ticket is too late. The reverse direction — a
// registered subject no credential can authenticate — is not checkable at
// startup, because SSO identities are not enumerable there.
func reconcileCredentialsWithRegistry(a *authz.Authorizer, namedTokens []grpc.TokenIdentity) {
	if a == nil || !a.Enforced() {
		return
	}
	for _, ti := range namedTokens {
		if !a.Knows(ti.Subject) {
			log.Warn("named token authenticates a subject the registry does not know: governance actions by this caller will be denied until `levee user add` registers it",
				"subject", ti.Subject)
		}
	}
}

// buildServeServerOpts assembles the gRPC server options (services, auth,
// TLS) and returns the TLS config alongside them — runServe inspects it for
// the plaintext-traffic warning. Split out of runServe; behaviour unchanged.
func buildServeServerOpts(svcs serveServices, token string, namedTokens []grpc.TokenIdentity, oidcVerifier *auth.Verifier, rateLimiter *rate.Limiter) ([]grpc.Option, *tls.Config, error) {
	serverOpts := []grpc.Option{
		grpc.WithListenAddr(serveOptAddr),
		grpc.WithChangeService(svcs.changeSvc),
		grpc.WithTemplateService(svcs.templateSvc),
		grpc.WithTargetService(svcs.targetSvc),
		grpc.WithAuditService(svcs.auditSvc),
		grpc.WithSystemService(svcs.systemSvc),
	}
	if token != "" {
		serverOpts = append(serverOpts, grpc.WithAuthToken(token))
	}
	if len(namedTokens) > 0 {
		serverOpts = append(serverOpts, grpc.WithAuthTokens(namedTokens))
	}
	// Nil/disabled verifier is a no-op option: AuthTokens.OIDC stays
	// disabled and only static tokens are accepted.
	serverOpts = append(serverOpts, grpc.WithAuthVerifier(oidcVerifier))
	tlsCfg, tlsReloader, err := loadReloadableTLSConfig(serveOptTLSCert, serveOptTLSKey)
	if tlsReloader != nil {
		tlsReloader.Start(serveOptTLSReloadInterval)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("load tls: %w", err)
	}
	if tlsCfg != nil {
		serverOpts = append(serverOpts, grpc.WithTLS(tlsCfg))
	}
	// Native gRPC port rate limiting, wired after the options
	// above: the composition root passes the SAME token bucket
	// the REST gateway draws from, so --rate-limit is one
	// process-wide budget (0 = defaults, negative = disabled).
	// This closes the bypass where a direct :9090 client
	// skipped the gateway's rate limit.
	serverOpts = append(serverOpts, grpc.WithRateLimiter(rateLimiter))
	return serverOpts, tlsCfg, nil
}

// clusterExecGuardAdapter bridges the cluster package's concrete
// ExecutionGuard to the wiring layer's interface. The wiring layer
// cannot import internal/cluster (it sits below the composition root),
// so the bridge lives here where both sides are already imported. The
// lease it returns re-exposes Owns/Heartbeat/End; the wiring layer's
// SentinelAdapter (applied inside WithExecutionGuard) maps the cluster
// fence errors onto the engine sentinel chain.
type clusterExecGuardAdapter struct{ g *cluster.ExecutionGuard }

func (a clusterExecGuardAdapter) Begin(ctx context.Context, runID string) (wiring.ExecutionLease, error) {
	lease, err := a.g.Register(ctx, runID, serveOptNodeID, serveOptClusterExecLeaseTTL)
	if err != nil {
		return nil, err
	}
	return a.g.LeaseGuard(lease, serveOptClusterExecLeaseTTL), nil
}

// pgStoreDB extracts the *sql.DB from the cluster-mode store. Returns
// nil for the single-node SQLite store (fencing is cluster-only).
func pgStoreDB(store state.Store) *sql.DB {
	// serve 把漏斗装饰器（RunEventStore）传给 startTakeoverAndFencing，
	// 直接断言 *state.PGStore 会落空——围栏与接管循环拿到 nil db，
	// 每次 sweep 都报 "cluster: expired executions: nil db"。沿 Unwrapper
	// 缝走到最内层才是真后端（与 StoreDriver/calendarFor 同一走法）。
	if pg, ok := state.Underlying(store).(*state.PGStore); ok {
		return pg.DB()
	}
	return nil
}

// openServeStore opens the backend store for serve mode. In cluster mode it
// requires --pg-dsn/--node-id/--node-addr, opens PostgreSQL, joins and
// starts the cluster manager; otherwise it opens the store the configuration
// names (SQLite by default, PostgreSQL under database.driver = postgres).
// The caller owns both returned resources (store.Close, clusterMgr.Stop).
//
// Non-cluster mode refuses an explicit --pg-dsn rather than ignoring it. The
// flag is how a cluster node points at shared storage; a server started with
// it but without --cluster would run un-coordinated against that same database
// — no leases, no fencing, two nodes able to execute one run — which is a worse
// outcome than a startup error that names the missing flag.
func openServeStore(ctx context.Context, cfg *config.Config) (state.Store, *cluster.ClusterManager, error) {
	if !serveOptCluster {
		if serveOptPGDSN != "" {
			return nil, nil, errors.New("--pg-dsn was given without --cluster: cluster storage needs " +
				"cluster coordination. Add --cluster (with --node-id and --node-addr), or point the " +
				"configuration at PostgreSQL with database.driver = postgres and database.dsn for a " +
				"deliberate single-node PostgreSQL deployment")
		}
		// Same shape as the --pg-dsn refusal above: a capability declaration is a
		// fact about cluster membership, and there is no cluster_nodes row for a
		// single-node server to put it in. Silently dropping the flag would leave
		// an operator believing the node had declared something.
		if len(serveOptNodeCapabilities) > 0 {
			return nil, nil, fmt.Errorf("--node-capabilities was given without --cluster: %v. "+
				"Capabilities are declared into the cluster registry; add --cluster, or drop the flag",
				serveOptNodeCapabilities)
		}
		if len(serveOptNodeRegions) > 0 {
			return nil, nil, fmt.Errorf("--node-regions was given without --cluster: %v. "+
				"Regions constrain cross-node dispatch, which only exists in cluster mode; add --cluster, or drop the flag",
				serveOptNodeRegions)
		}
		store, err := openStoreFromConfig(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		log.Info("single-node mode", "driver", state.StoreDriver(store),
			"location", cfg.Database.StoreLocation())
		return store, nil, nil
	}
	if serveOptPGDSN == "" {
		return nil, nil, errors.New("--cluster requires --pg-dsn")
	}
	if cfg.Database.DSN != "" && serveOptPGDSN != cfg.Database.DSN {
		return nil, nil, fmt.Errorf("--cluster: --pg-dsn and database.dsn name two different PostgreSQL servers (%s vs %s); the change calendar and the plan/apply path must read one database, so set them equal or drop database.dsn",
			state.RedactDSN(serveOptPGDSN), cfg.Database.StoreLocation())
	}
	if serveOptNodeID == "" || serveOptNodeAddr == "" {
		return nil, nil, errors.New("--cluster requires --node-id and --node-addr")
	}
	// Built before the database is opened: a declaration this package cannot
	// store must fail the start without having connected anywhere.
	self, err := clusterNodeForServe()
	if err != nil {
		return nil, nil, err
	}
	pgStore, err := state.NewPGStore(ctx, serveOptPGDSN, state.PGPoolConfig{
		MaxOpenConns:    cfg.Database.MaxOpenConns,
		MaxIdleConns:    cfg.Database.MaxIdleConns,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open postgres store: %w", err)
	}
	store := state.Store(pgStore)
	clusterMgr := cluster.NewClusterManager(pgStore.DB(), cluster.ManagerConfig{
		SelfID: serveOptNodeID,
	})
	if err := clusterMgr.Join(self); err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("join cluster: %w", err)
	}
	if err := clusterMgr.Start(ctx); err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("start cluster manager: %w", err)
	}
	// The declaration is printed at startup because it is the only place an
	// operator learns what the registry recorded: a flag that reached no row, or
	// reached it in a different shape than typed, is otherwise invisible until
	// somebody filters on it and gets nothing.
	log.Info("cluster mode enabled", "node_id", serveOptNodeID, "node_addr", serveOptNodeAddr,
		"role", serveOptNodeRole, "capabilities", self.Capabilities)
	log.Info("cluster coordination: shared storage, membership, locking; in-flight changes are fenced (run_execution leases) and the takeover loop settles crashed executors' runs to interrupted")
	return store, clusterMgr, nil
}

// clusterNodeForServe builds the registry record this process joins with, from
// the cluster flags.
//
// It is a function rather than an inline literal for two reasons. The first is
// that the capability list has to be normalised before it reaches the column,
// and an invalid name must refuse the start instead of writing a row no reader
// can parse (the registry rejects such a value too; doing it here means the
// operator hears from the command that named the flag). The second is that the
// mapping from flags to record then has one addressable place, so the wiring
// tests in serve_cluster_node_test.go can assert what a given set of flags
// declares without needing a PostgreSQL to join against.
func clusterNodeForServe() (cluster.Node, error) {
	// Regions are validated separately so a malformed region names the flag the
	// operator actually typed: they share one column, but they are two flags.
	tokens := make([]string, 0, len(serveOptNodeCapabilities)+len(serveOptNodeRegions))
	tokens = append(tokens, serveOptNodeCapabilities...)
	for _, r := range serveOptNodeRegions {
		if _, err := capability.Normalize([]string{capability.RegionPrefix + r}); err != nil {
			return cluster.Node{}, fmt.Errorf("--node-regions: %w", err)
		}
		tokens = append(tokens, capability.RegionPrefix+r)
	}
	caps, err := capability.Normalize(tokens)
	if err != nil {
		return cluster.Node{}, fmt.Errorf("--node-capabilities: %w", err)
	}
	return cluster.Node{
		ID:           serveOptNodeID,
		Address:      serveOptNodeAddr,
		Status:       cluster.StatusActive,
		Role:         cluster.NodeRole(serveOptNodeRole),
		Capabilities: caps,
	}, nil
}

// serveCredentialResolver adapts the encrypted credential store to the
// grpc.CredentialResolver interface used by TargetService.CheckTarget. It
// expands a stored credential reference (the credential NAME, e.g. the value
// passed as target credential_ref) into transport credentials for probing.
//
// Stored plaintexts follow one of two conventions:
//  1. a JSON object mirroring channel.CredentialRef (username / password /
//     key_path / key_passphrase) — the structured form;
//  2. any other plaintext is treated as a bare password or API token.
//
// Plaintext bytes are zeroed after decoding; the returned CredentialRef is a
// private copy.
type serveCredentialResolver struct {
	store *credential.CredentialStore
}

// ResolveTargetCredential implements grpc.CredentialResolver.
func (r *serveCredentialResolver) ResolveTargetCredential(ctx context.Context, ref string) (*channel.CredentialRef, error) {
	// The callback form owns the plaintext's lifetime (SA-011): the buffer is
	// wiped when this closure returns, by RetrieveInto itself, instead of by a
	// defer in this function that a later edit could drop or reorder.
	var out *channel.CredentialRef
	err := r.store.RetrieveInto(ctx, ref, func(plaintext []byte) error {
		var cred channel.CredentialRef
		if err := json.Unmarshal(plaintext, &cred); err == nil && (cred.Username != "" || cred.Password != "" || cred.KeyPath != "" || cred.KeyPassphrase != "") {
			out = &cred
			return nil
		}
		// SA-011 known residue: channel.CredentialRef.Password is a string, and
		// Go strings cannot be zeroed, so this conversion leaves one copy of the
		// secret behind for the bare-password convention. Erasing it requires
		// changing CredentialRef to []byte across ssh/winrm/grpc, which was
		// scoped out of the hardening round by design; tracked as a known
		// residual in the SA-011 ledger row, not as a fixed issue.
		out = &channel.CredentialRef{Password: string(plaintext)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// compile-time guard: ensure the pb package is referenced so that future
// service additions surface as a build error here rather than silently
// producing a server that only serves a subset of the API.
var _ pb.ChangeServiceServer = (*grpc.ChangeService)(nil)
