// Command gateway is the AI Gateway service.
//
// It serves the health probes, the Prometheus /metrics and the service-token API
// (POST /internal/v1/embeddings and /internal/v1/chat/completions, and GET
// /internal/v1/generations/lookup) on the internal listener (:8081), and the
// OpenAI-compatible public listener (:8080, gateway.yaml). The public listener authenticates
// application API keys and serves POST /v1/chat/completions, as JSON or as an SSE stream. At
// startup it also loads the model catalog, builds the provider adapters and resolves the
// models of the internal operations, so a bad config fails at once. Two background loops
// settle expired budget reservations and delete expired generation records.
//
// `gateway issue-key` creates a dev API key instead (issuekey.go), `gateway key
// list|revoke|quota` lists and revokes keys and sets their request quota (key.go), and
// `gateway budget set|show` sets and shows budget limits (budget.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/budget"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/health"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/ollama"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/sweep"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/telemetry"
)

const (
	readinessTimeout = time.Second
	shutdownTimeout  = 5 * time.Second
	// internalShutdownTimeout is the minimum window given to the internal listener after
	// the public drain finishes, so an active /metrics scrape or probe can complete.
	internalShutdownTimeout = 2 * time.Second
	// reservationMargin is added to GATEWAY_MAX_DEADLINE for the TTL of a budget
	// reservation: every attempt ends by its request's deadline, and its usage row follows
	// within seconds, so the reaper never settles the reservation of a live attempt.
	reservationMargin = 60 * time.Second
	// Expired generation records are deleted this often (spec §10), in batches of
	// generationCleanupBatch. They already count as absent, so the cleanup only frees space.
	generationCleanupInterval = 10 * time.Minute
	generationCleanupBatch    = 100
	// Route patterns; also used as the bounded route labels in metrics.
	chatRoute         = "POST /v1/chat/completions"
	embeddingsRoute   = "POST /internal/v1/embeddings"
	internalChatRoute = "POST /internal/v1/chat/completions"
	lookupRoute       = "GET /internal/v1/generations/lookup"
	// claudeAlias is the alias of the embedded Claude entry (catalog/anthropic.json), whose
	// model GATEWAY_ANTHROPIC_MODEL replaces.
	claudeAlias = "claude"
	// autoAlias is the rule that withAnthropic adds with the embedded Claude entry: local
	// default-chat for a short request, claude for a long one (spec §6.5, rule mode).
	autoAlias = "auto"
)

// listenFunc opens the listener; tests pass one that needs no port.
type listenFunc func(ctx context.Context, addr string) (net.Listener, error)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if len(os.Args) > 1 && os.Args[1] == issueKeyCommand {
		if err := issueKey(context.Background(), os.Args[2:], os.Getenv, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "issue-key:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == budgetCommand {
		if err := budgetCmd(context.Background(), os.Args[2:], os.Getenv, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "budget:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == keyCommand {
		if err := keyCmd(context.Background(), os.Args[2:], os.Getenv, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "key:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Getenv, logger, listenTCP); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func listenTCP(ctx context.Context, addr string) (net.Listener, error) {
	return new(net.ListenConfig).Listen(ctx, "tcp", addr) //nolint:wrapcheck // run wraps it
}

// newProviders loads the model catalog, adds the Claude entries when the Claude API key is
// set, builds the chat registry and its router, and selects the active embedding adapter
// for LLM_PROVIDER.
func newProviders(cfg config.Config, logger *slog.Logger) (*routing.Router, provider.EmbeddingProvider, error) {
	cat, err := catalog.Load(cfg.LLMProvider, cfg.ModelCatalog)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // catalog errors name the file
	}
	cat, err = withAnthropic(cat, cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := checkBudgetLimits(cat, cfg); err != nil {
		return nil, nil, err
	}
	ollamaAdapter := ollama.New(cfg.OllamaBaseURL, nil)
	mockAdapter := mock.New(cfg.MockChunkDelay)
	adapters := map[string]provider.ChatProvider{
		catalog.ProviderOllama: ollamaAdapter,
		catalog.ProviderMock:   mockAdapter,
	}
	if cfg.AnthropicAPIKey != "" {
		adapters[catalog.ProviderAnthropic] = anthropic.New(cfg.AnthropicBaseURL, cfg.AnthropicAPIKey, nil)
	}
	reg, err := provider.NewRegistry(cat, adapters)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // already prefixed
	}
	for _, e := range cat.Models {
		logger.Info("model", "alias", e.Alias, "provider", e.Provider, "provider_model", e.ProviderModel)
		if e.Provider == catalog.ProviderMock {
			// Spec §6.1: the mock is for development and tests, and is clearly marked in logs.
			logger.Warn("mock provider active: answers are fake", "alias", e.Alias)
		}
		if e.Fallback != "" {
			logger.Info("fallback", "alias", e.Alias, "fallback", e.Fallback)
		}
	}
	for _, rule := range cat.Rules {
		logger.Info("rule", "alias", rule.Alias, "local", rule.Local, "cloud", rule.Cloud,
			"threshold_chars", cfg.RoutingThresholdChars)
	}
	if cfg.AnthropicAPIKey != "" {
		// The host only, never the key. A URL with credentials cannot leak: Host has none.
		host := ""
		if u, err := url.Parse(cfg.AnthropicBaseURL); err == nil {
			host = u.Host
		}
		logger.Info("anthropic", "base_url_host", host)
		if strings.TrimRight(cfg.AnthropicBaseURL, "/") != config.DefaultAnthropicBaseURL {
			// Spec §6.1: a mock or another server in place of the Claude API is visible in logs.
			logger.Warn("anthropic base URL overridden", "base_url_host", host)
		}
	}
	var embedder provider.EmbeddingProvider = ollamaAdapter
	if cfg.LLMProvider == catalog.ProviderMock {
		embedder = mockAdapter
	}
	logger.Info("embeddings", "provider", cfg.LLMProvider, "model", cfg.EmbeddingModel,
		"dimensions", cfg.EmbeddingDimensions, "max_batch_size", cfg.EmbeddingMaxBatchSize)
	return routing.New(cat, reg, cfg.RoutingThresholdChars), embedder, nil
}

// withAnthropic applies GATEWAY_ANTHROPIC_API_KEY to the loaded catalog. With the key, the
// embedded claude entry (its model replaced by GATEWAY_ANTHROPIC_MODEL, when set) is added,
// unless the catalog has anthropic entries of its own; a duplicate alias is an error. With
// it comes the rule auto (local default-chat, cloud claude) when the catalog has a local
// default-chat and no alias auto; a custom catalog with its own anthropic entries gets no
// rule, it defines its own. No fallback is ever added: a fallback to a cloud model is
// opt-in through the catalog. Without the key, an anthropic entry is an error that names
// the variable and the aliases, so the gateway stops before anything listens.
func withAnthropic(cat catalog.Catalog, cfg config.Config) (catalog.Catalog, error) {
	if cfg.AnthropicAPIKey == "" {
		var aliases []string
		for _, e := range cat.Models {
			if e.Provider == catalog.ProviderAnthropic {
				aliases = append(aliases, e.Alias)
			}
		}
		if len(aliases) > 0 {
			return catalog.Catalog{}, fmt.Errorf("GATEWAY_ANTHROPIC_API_KEY is not set, but the catalog has %s models: %s",
				catalog.ProviderAnthropic, strings.Join(aliases, ", "))
		}
		return cat, nil
	}
	if cat.HasProvider(catalog.ProviderAnthropic) {
		return cat, nil
	}
	entries, err := catalog.AnthropicEntries()
	if err != nil {
		return catalog.Catalog{}, err //nolint:wrapcheck // catalog errors name the file
	}
	if cfg.AnthropicModel != "" {
		for i := range entries {
			if entries[i].Alias == claudeAlias {
				entries[i].ProviderModel = cfg.AnthropicModel
			}
		}
	}
	out, err := cat.With(entries...)
	if err != nil {
		return catalog.Catalog{}, err //nolint:wrapcheck // already prefixed
	}
	// claude is the embedded entry here: a catalog alias claude would have failed With.
	defaultChat, ok := out.Lookup(config.DefaultChatModel)
	_, autoModel := out.Lookup(autoAlias)
	_, autoRule := out.LookupRule(autoAlias)
	if !ok || defaultChat.Cloud() || autoModel || autoRule {
		return out, nil
	}
	//nolint:wrapcheck // already prefixed
	return out.WithRules(catalog.Rule{Alias: autoAlias, Local: config.DefaultChatModel, Cloud: claudeAlias})
}

// checkBudgetLimits fails when the catalog has a cloud model and the default workspace or
// site budget has neither a USD nor a token limit: a paid provider with no limit is a
// configuration error (spec §6.4). A workspace or site with limits of its own (`gateway
// budget set`) does not lift it: every new one starts with the defaults.
func checkBudgetLimits(cat catalog.Catalog, cfg config.Config) error {
	if !cat.HasCloud() {
		return nil
	}
	var errs []error
	if cfg.BudgetWorkspace.Unset() {
		errs = append(errs, errors.New("GATEWAY_BUDGET_WORKSPACE_USD and GATEWAY_BUDGET_WORKSPACE_TOKENS are both off, "+
			"but the catalog has cloud models: set at least one workspace budget limit"))
	}
	if cfg.BudgetSite.Unset() {
		errs = append(errs, errors.New("GATEWAY_BUDGET_SITE_USD and GATEWAY_BUDGET_SITE_TOKENS are both off, "+
			"but the catalog has cloud models: set at least one site budget limit"))
	}
	return errors.Join(errs...)
}

// internalChatConfig checks the models of condense and generate against the router under
// the internal data policy (GATEWAY_INTERNAL_*). Each alias must be a model or a rule, and
// must keep at least one candidate for a short and for a long request, since a rule picks
// by length. An error names the variable and says whether the alias is unknown or the
// policy allows none of its models.
func internalChatConfig(cfg config.Config, models internalapi.Router) (internalapi.ChatConfig, error) {
	long := []provider.Message{{Role: provider.RoleUser, Content: strings.Repeat("x", cfg.RoutingThresholdChars+1)}}
	check := func(name, alias string) error {
		for _, msgs := range [][]provider.Message{nil, long} {
			_, err := models.Candidates(alias, msgs, cfg.InternalPolicy)
			switch {
			case err == nil:
			case errors.Is(err, provider.ErrUnknownModel):
				return fmt.Errorf("%s: %q is not a model or rule of the catalog: %w", name, alias, err)
			case errors.Is(err, routing.ErrNotAllowed):
				return fmt.Errorf("%s: the internal data policy (GATEWAY_INTERNAL_LOCAL_ONLY, "+
					"GATEWAY_INTERNAL_ALLOWED_PROVIDERS) allows none of the models of %q: %w", name, alias, err)
			default:
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	}
	if err := errors.Join(
		check("GATEWAY_CONDENSE_MODEL", cfg.CondenseModel),
		check("GATEWAY_GENERATE_MODEL", cfg.GenerateModel),
	); err != nil {
		return internalapi.ChatConfig{}, err
	}
	return internalapi.ChatConfig{
		Router: models, Policy: cfg.InternalPolicy,
		CondenseModel: cfg.CondenseModel, GenerateModel: cfg.GenerateModel, MaxDeadline: cfg.MaxDeadline,
	}, nil
}

// checkEmbedderPolicy fails when GATEWAY_INTERNAL_ALLOWED_PROVIDERS is set and leaves out
// the embedder's provider (LLM_PROVIDER). Embeddings never fall back, since another model's
// vectors do not match the index, so there is no other model to use: the gateway does not
// start, like internalChatConfig. The embedder is local (Ollama or the mock), so
// GATEWAY_INTERNAL_LOCAL_ONLY needs no check.
func checkEmbedderPolicy(cfg config.Config) error {
	allowed := cfg.InternalPolicy.AllowedProviders
	if allowed == nil || slices.Contains(allowed, cfg.LLMProvider) {
		return nil
	}
	return fmt.Errorf("GATEWAY_INTERNAL_ALLOWED_PROVIDERS (%s) does not allow the embedding provider "+
		"LLM_PROVIDER=%s: embeddings never fall back to another provider",
		cfg.InternalPolicy.ProvidersName(), cfg.LLMProvider)
}

// The metrics export the breaker state and refusals.
var _ retry.Observer = (*metrics.Metrics)(nil)

// newRetrier builds the retry runner of the provider calls and its circuit breakers
// (GATEWAY_RETRY_*, GATEWAY_ATTEMPT_TIMEOUT, GATEWAY_MIN_ATTEMPT_TIME, GATEWAY_BREAKER_*).
func newRetrier(cfg config.Config, m *metrics.Metrics, logger *slog.Logger) *retry.Runner {
	logger.Info("retries", "max_attempts", cfg.RetryMaxAttempts, "attempt_timeout", cfg.AttemptTimeout.String(),
		"breaker_failures", cfg.BreakerFailures, "breaker_open_duration", cfg.BreakerOpenDuration.String())
	return retry.New(retry.Policy{
		MaxAttempts:    cfg.RetryMaxAttempts,
		BaseDelay:      cfg.RetryBaseDelay,
		MaxDelay:       cfg.RetryMaxDelay,
		AttemptTimeout: cfg.AttemptTimeout,
		MinAttemptTime: cfg.MinAttemptTime,
	}, retry.NewBreakers(cfg.BreakerFailures, cfg.BreakerOpenDuration, m, logger))
}

// run serves the probes until SIGTERM or SIGINT, then shuts down gracefully.
func run(getenv func(string) string, logger *slog.Logger, listen listenFunc) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// Built before anything listens, so a bad catalog fails at once.
	models, embedder, err := newProviders(cfg, logger)
	if err != nil {
		return fmt.Errorf("models: %w", err)
	}
	chatCfg, err := internalChatConfig(cfg, models)
	if err != nil {
		return fmt.Errorf("models: %w", err)
	}
	if err := checkEmbedderPolicy(cfg); err != nil {
		return fmt.Errorf("models: %w", err)
	}
	logger.Info("internal chat", "condense_model", cfg.CondenseModel, "generate_model", cfg.GenerateModel)
	logger.Info("internal data policy", "local_only", cfg.InternalPolicy.LocalOnly,
		"allowed_providers", cfg.InternalPolicy.ProvidersName())
	if cfg.ServiceToken == "" {
		logger.Warn("GATEWAY_SERVICE_TOKEN is not set: /internal/v1/* will reject all requests")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	shutdownTracing, err := telemetry.Setup(ctx, getenv, "gateway", logger)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	// Runs after the servers have stopped, so the spans of the last requests are flushed.
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		if err := shutdownTracing(flushCtx); err != nil {
			logger.Warn("tracing shutdown", "error", err)
		}
	}()

	// Open does not connect, so the gateway starts while PostgreSQL is down; the readiness
	// probe reports it.
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	// Deferred after the tracing flush, so it runs first: once the servers have stopped,
	// no request needs a connection.
	defer db.Close()

	internalLn, err := listen(ctx, cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	publicLn, err := listen(ctx, cfg.PublicAddr)
	if err != nil {
		_ = internalLn.Close()
		return fmt.Errorf("listen: %w", err)
	}
	logger.Info("listening", "addr", internalLn.Addr().String(), "public_addr", publicLn.Addr().String())

	var (
		dialer       net.Dialer
		shuttingDown atomic.Bool
		draining     atomic.Bool
	)
	m := metrics.New()
	// One runner and one set of breakers for the three provider-calling routes, so a
	// provider model's breaker counts the failures of all of them.
	retrier := newRetrier(cfg, m, logger)
	// Cloud attempts reserve in the workspace budget, and those of an internal chat call with
	// X-Site-ID also in the site's; the store settles each reservation with the attempt's
	// usage row (spec §6.4).
	reservationTTL := cfg.MaxDeadline + reservationMargin
	logger.Info("budgets", "workspace_usd", limitName(cfg.BudgetWorkspace.USD),
		"workspace_tokens", tokensName(cfg.BudgetWorkspace.Tokens),
		"indexing_usd", limitName(cfg.BudgetIndexing.USD), "indexing_tokens", tokensName(cfg.BudgetIndexing.Tokens),
		"site_usd", limitName(cfg.BudgetSite.USD), "site_tokens", tokensName(cfg.BudgetSite.Tokens),
		"reservation_ttl", reservationTTL.String(), "reaper_interval", cfg.BudgetReaperInterval.String())
	logger.Info("key quota", "default_requests_per_minute", cfg.KeyRequestsPerMinute)
	// The reaper settles the reservations of killed requests, and the cleanup deletes expired
	// generation records; they only log while PostgreSQL is down. They stop with ctx, the
	// signal context, so the drain does not wait for them: their transactions are short, and
	// one cut off rolls back and runs again later. The deferred stop runs before db.Close
	// (deferred earlier), which would otherwise wait for their connections.
	sweepCtx, stopSweeps := context.WithCancel(ctx)
	var sweeps sync.WaitGroup
	sweeps.Go(func() { budget.RunReaper(sweepCtx, db, cfg.BudgetReaperInterval, logger) })
	sweeps.Go(func() {
		sweep.Run(sweepCtx, sweep.Job{
			Interval: generationCleanupInterval,
			Batch:    generationCleanupBatch,
			Do:       db.DeleteExpiredGenerations,
			DoneMsg:  "expired generation records deleted",
			ErrorMsg: "expired generation records not deleted",
			Logger:   logger,
		})
	})
	defer func() {
		stopSweeps()
		sweeps.Wait()
	}()
	internalRoutes := map[string]http.Handler{
		embeddingsRoute: internalapi.NewEmbeddings(embedder, internalapi.EmbeddingConfig{
			ProviderName: cfg.LLMProvider,
			Model:        cfg.EmbeddingModel,
			Dimensions:   cfg.EmbeddingDimensions,
			MaxBatchSize: cfg.EmbeddingMaxBatchSize,
			MaxDeadline:  cfg.MaxDeadline,
		}, db, m, logger).WithRetry(retrier),
		internalChatRoute: internalapi.NewChat(chatCfg, db, m, logger).WithRetry(retrier).
			WithBudget(db, cfg.BudgetWorkspace, reservationTTL).WithSiteBudget(cfg.BudgetSite).WithGenerations(db),
		lookupRoute: internalapi.NewLookup(db, cfg.MaxDeadline, logger),
	}
	internalSrv := newServer(internalHandlerWithDrain(
		health.TCPCheck(cfg.PostgresAddr, dialer.DialContext), internalRoutes, cfg.ServiceToken, m,
		shuttingDown.Load, draining.Load),
		logger)
	chat := chatapi.New(models, db, m, cfg.MaxDeadline, logger).WithRetry(retrier).
		WithBudget(db, cfg.BudgetWorkspace, reservationTTL)
	// Only the chat handler is behind the quota, so a 404 or 405 takes nothing from it.
	publicSrv := newServer(closeWhenShuttingDown(shuttingDown.Load,
		publicHandler(db, auth.Quota(db, cfg.KeyRequestsPerMinute, logger)(chat), m, logger)), logger)
	servers := []*http.Server{internalSrv, publicSrv}
	serveErr := make(chan error, len(servers))
	for i, ln := range []net.Listener{internalLn, publicLn} {
		go func() { serveErr <- servers[i].Serve(ln) }()
	}

	select {
	case err := <-serveErr:
		return errors.Join(fmt.Errorf("serve: %w", err), closeAll(servers))
	case <-ctx.Done():
	}
	// Readiness fails from here on, while /metrics keeps answering through the drain.
	shuttingDown.Store(true)
	// Restore the default handling, so a second signal kills the process at once.
	stop()
	logger.Info("shutting down", "delay", cfg.ShutdownDelay.String())

	// A chat request may run up to MaxDeadline, then writes its reply or the rest of its
	// stream (at most 2s past its deadline) and its usage row (at most 2s); a keyed generate
	// stores its result with the row first and replies second, also after its client has
	// left. Cutting it off would drop the row of a call the provider may bill, so drain for
	// that long.
	// The grace period (Compose stop_grace_period, Kubernetes
	// terminationGracePeriodSeconds) must stay above the sum of the pause (ShutdownDelay),
	// the drain, internalShutdownTimeout and the trace flush.
	drain := cfg.MaxDeadline + shutdownTimeout
	// Not cancelled by ctx: ctx is the signal context, already done when shutdown starts.
	// A second signal kills the process instead (the default handling is restored above).
	pause := func() { time.Sleep(cfg.ShutdownDelay) }
	if err := shutdownServers(ctx, gatewayServers{internal: internalSrv, public: publicSrv, draining: &draining}, pause, drain); err != nil {
		return err
	}
	for range servers {
		if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
	}
	logger.Info("stopped")
	return nil
}

// limitName is a USD limit for the log: "off" when unset.
func limitName(usd string) string {
	if usd == "" {
		return config.BudgetOff
	}
	return usd
}

// tokensName is a token limit for the log: "off" when unset.
func tokensName(tokens *int64) string {
	if tokens == nil {
		return config.BudgetOff
	}
	return strconv.FormatInt(*tokens, 10)
}

// gatewayServers names the two servers, so shutdownServers cannot get them swapped: both
// are *http.Server, and a swap would bring back the order LGW-42 fixed. draining, if set,
// is flipped to true once pause returns so /internal/v1/* stops accepting new requests
// while the public listener drains and /metrics stays up.
type gatewayServers struct {
	internal, public *http.Server
	draining         *atomic.Bool
}

// shutdownServers calls pause and waits for it to return, drains the public server for up
// to drain, then shuts the internal one down. pause is a function, not a duration, so
// tests can end it themselves instead of racing a timer. The caller has already made
// readiness fail. During the pause both listeners keep accepting and serving, so on
// Kubernetes the pod leaves the Service endpoints before its public listener closes, and
// clients routed to it meanwhile are not refused (LGW-45). Once the pause ends, draining
// is set so /internal/v1/* rejects new requests with 503 retryable instead of accepting
// late calls with no drain budget left, while the internal listener stays up so Prometheus
// keeps scraping /metrics until the public drain ends (LGW-42). Counts from the last
// scrape interval before the end may still be missed. On a failure it closes both servers
// at once.
func shutdownServers(ctx context.Context, s gatewayServers, pause func(), drain time.Duration) error {
	internal, public := s.internal, s.public
	pause()
	if s.draining != nil {
		s.draining.Store(true)
	}
	drainDeadline := time.Now().Add(drain)
	drainCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), drainDeadline)
	defer cancel()
	if err := public.Shutdown(drainCtx); err != nil {
		return errors.Join(fmt.Errorf("shutdown public: %w", err), closeAll([]*http.Server{internal, public}))
	}
	// Give internal at least internalShutdownTimeout (for an active /metrics scrape after
	// a full public drain) and up to the remaining drain budget (for an in-flight
	// /internal/v1/* request when the public listener was idle).
	internalBudget := max(time.Until(drainDeadline), internalShutdownTimeout)
	internalCtx, cancelInternal := context.WithTimeout(context.WithoutCancel(ctx), internalBudget)
	defer cancelInternal()
	if err := internal.Shutdown(internalCtx); err != nil {
		return errors.Join(fmt.Errorf("shutdown internal: %w", err), closeAll([]*http.Server{internal, public}))
	}
	return nil
}

// internalHandler serves the probes and /metrics without internal v1 routes (used by tests).
func internalHandler(postgres health.Check, m *metrics.Metrics, shuttingDown func() bool) http.Handler {
	return internalHandlerWithDrain(postgres, nil, "", m, shuttingDown, nil)
}

// internalHandlerWithAPI serves the internal listener without drain rejection (used by tests).
func internalHandlerWithAPI(postgres health.Check, routes map[string]http.Handler, serviceToken string,
	m *metrics.Metrics, shuttingDown func() bool,
) http.Handler {
	return internalHandlerWithDrain(postgres, routes, serviceToken, m, shuttingDown, nil)
}

// internalHandlerWithDrain serves the internal listener: unauthenticated probes and /metrics
// (ADR-011: metrics are never on the public listener), plus the /internal/v1/* routes
// (route pattern to handler; none when empty) authenticated by serviceToken. Readiness
// fails once shuttingDown reports true; once draining reports true, new /internal/v1/*
// requests are rejected with 503 retryable while probes and /metrics keep answering.
func internalHandlerWithDrain(postgres health.Check, routes map[string]http.Handler, serviceToken string,
	m *metrics.Metrics, shuttingDown, draining func() bool,
) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	if len(routes) > 0 {
		v1Mux := http.NewServeMux()
		for pattern, h := range routes {
			v1Mux.Handle(pattern, h)
		}
		v1 := http.Handler(v1Mux)
		if draining != nil {
			v1 = rejectWhenDraining(draining, v1)
		}
		v1 = internalapi.Arrival(requestid.Middleware(auth.ServiceTokenMiddleware(serviceToken)(v1)))
		v1 = m.Middleware(metrics.Routes(v1Mux, slices.Collect(maps.Keys(routes))...), v1)
		v1 = closeWhenShuttingDown(shuttingDown, v1)
		mux.Handle("/internal/v1/", v1)
	}
	mux.Handle("/", health.Handler(postgres, readinessTimeout, shuttingDown))
	return health.Traced(mux)
}

// rejectWhenDraining refuses new internal API requests once the public drain has started,
// so a late call is not accepted with almost no drain budget left. Because nothing was
// sent to a provider, the 503 is retryable on another ready pod.
func rejectWhenDraining(draining func() bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if draining() {
			apierror.Write(w, r, http.StatusServiceUnavailable, apierror.Error{
				Message:   "The gateway is shutting down",
				Type:      apierror.TypeAPI,
				Code:      apierror.CodeProviderUnavailable,
				Retryable: true,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// publicHandler serves the OpenAI-compatible listener. /internal/* is always 404 (even
// without auth, so a leaked service token cannot be used from outside). Every other
// request needs an API key; chat serves POST /v1/chat/completions, and any other route is
// 404. Every request, including a 401 or 404, is counted in m.
//
// The listener is public, so an incoming traceparent is linked, not joined: a client must
// not pick our trace IDs or sampling decision (as in go-api).
func publicHandler(keys auth.KeyLookup, chat http.Handler, m *metrics.Metrics, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(chatRoute, chat)
	authed := auth.Middleware(keys, logger)(mux)
	noInternal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal" || strings.HasPrefix(r.URL.Path, "/internal/") {
			http.NotFound(w, r)
			return
		}
		authed.ServeHTTP(w, r)
	})
	h := chatapi.Arrival(requestid.Middleware(noInternal))
	h = m.Middleware(metrics.Routes(mux, chatRoute), h)
	return otelhttp.NewHandler(h, "gateway-public",
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }))
}

// closeWhenShuttingDown adds "Connection: close" to the response of every request received
// once shuttingDown reports true, so the server closes the connection after that reply
// (LGW-45). On Kubernetes, connections opened before the pod left the Service endpoints
// keep reaching it; without this, a client could send its next request on one just as
// Shutdown closes it, and get a reset. The flag is read when the request arrives, so a
// request already in flight at SIGTERM keeps its connection alive. Such a connection, like
// one that stays idle for the whole pause, can still race Shutdown; only a client retry
// covers that.
func closeWhenShuttingDown(shuttingDown func() bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shuttingDown() {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}

// newServer returns an http.Server for h whose internal errors go to logger. There is no
// WriteTimeout on purpose: SSE responses stay open (LGW-37).
func newServer(h http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

// closeAll closes every server at once, without waiting for in-flight requests.
func closeAll(servers []*http.Server) error {
	var errs []error
	for _, srv := range servers {
		if err := srv.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
