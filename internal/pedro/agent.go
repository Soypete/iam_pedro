// Package pedro builds Pedro's agent stack on Agentware: an LLM backend,
// an inference executor, and an audited tool client whose policy decisions
// are made by Kei through kei-proxy.
package pedro

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/executor"
	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
	"github.com/haikeilabs/agentware/go/kei/toolsync"
	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/reasoning"
	"github.com/haikeilabs/agentware/go/toolformat"
	"github.com/haikeilabs/agentware/go/tools"
	"github.com/haikeilabs/agentware/go/toolspec"
)

// ChannelMetadataKey is the caller-metadata key that carries the Twitch
// channel the agent serves. Channel-scoped tools (history search) read the
// channel from the caller context under this key, never from model
// arguments, so a viewer cannot point a tool at another channel.
const ChannelMetadataKey = "channel"

// Tool manifest registration defaults (see Agent.RegisterTools).
const (
	// DefaultToolRegisterTimeout bounds one registration attempt.
	DefaultToolRegisterTimeout = 10 * time.Second
	// DefaultToolRegisterMinBackoff is the wait after the first failed
	// attempt; it doubles after each failure.
	DefaultToolRegisterMinBackoff = time.Second
	// DefaultToolRegisterMaxBackoff caps the wait between attempts.
	DefaultToolRegisterMaxBackoff = time.Minute
)

// ErrNoToolRegistrar means the agent has SpecTools but no kei-proxy runtime
// socket to register their manifest with, so Kei denies them.
var ErrNoToolRegistrar = errors.New("pedro: spec tools exist but there is no kei-proxy runtime socket to register them with")

// SpecTool is a tool that carries its own Kei tool spec, for example one
// built from a JSON call template. The agent registers it in the trusted
// registry with the spec's metadata and includes the spec in the tool
// manifest it registers with kei-proxy.
type SpecTool interface {
	tools.Tool
	ToolSpec() toolspec.ToolSpec
}

// Chat's error set. Callers should send a short apology for the failures
// IsTurnFailure reports (the viewer caused them or the turn was merely
// slow). ErrBackendUnavailable is NOT a turn failure: it is an
// infrastructure failure to log at Error and count as a failed generation
// (callers may still apologize to the viewer).
var (
	// ErrReasoningParse means the model output could not be parsed by the
	// reasoning adapter. Callers must not surface the raw output when this
	// is returned; they should send a short apology instead.
	ErrReasoningParse = errors.New("pedro: could not parse model reasoning")
	// ErrIterationLimit means the inference loop reached MaxIterations
	// without a final answer.
	ErrIterationLimit = errors.New("pedro: inference reached the iteration limit without a final answer")
	// ErrTurnTimeout means the turn's own TurnTimeout elapsed. Chat
	// returns it wrapped together with context.DeadlineExceeded; an outer
	// cancel (shutdown) is returned as plain context.Canceled instead, so
	// no apology is posted while the bot is going down.
	ErrTurnTimeout = errors.New("pedro: turn timed out")
	// ErrModelOutput means the model's output could not be executed, for
	// example a malformed tool call or a response the SDK could not
	// decode. The model caused it, so the viewer gets a short apology.
	// Transport and status failures are NOT wrapped this way; they come
	// back as ErrBackendUnavailable.
	ErrModelOutput = errors.New("pedro: model output could not be executed")
	// ErrBackendUnavailable means the model backend could not be reached
	// or refused the request (the LLM endpoint is down, the request
	// timed out, the server returned a non-200 status). It is an
	// infrastructure failure, NOT a turn failure: callers log it at
	// Error and count it as a failed generation.
	ErrBackendUnavailable = errors.New("pedro: model backend unavailable")
)

// IsTurnFailure reports whether err is a chat-turn failure the viewer
// caused or that is merely slow: the viewer gets a short apology, not
// silence.
func IsTurnFailure(err error) bool {
	return errors.Is(err, ErrReasoningParse) || errors.Is(err, ErrIterationLimit) ||
		errors.Is(err, ErrTurnTimeout) || errors.Is(err, ErrModelOutput)
}

// DefaultMaxIterations caps the model calls (inference rounds) per chat
// turn; each round is one backend call that may end in tool calls.
const DefaultMaxIterations = 4

// DefaultTurnTimeout bounds one chat turn (inference plus tool calls).
const DefaultTurnTimeout = 30 * time.Second

// Config configures an Agent.
type Config struct {
	// SocketPath is the kei-proxy runtime socket. Empty means the
	// KEI_RUNTIME_SOCKET_PATH environment variable. Required unless Backend
	// is set: the model comes only from the agent's Kei model profile, read
	// over this socket.
	SocketPath string
	// ServicePrincipal is the name of the Kei service principal Pedro runs
	// as. Empty means the KEI_SERVICE_PRINCIPAL_NAME environment variable.
	// The resolved name is used once, for both the kei-proxy socket
	// session and the default Subject. A service principal requires a
	// socket, and KEI_SERVICE_PRINCIPAL_ID must be unset (New fails if it
	// is set, alone or together with a name).
	ServicePrincipal string
	// Subject is Pedro's Kei identity for policy and audit. Empty means
	// the resolved service principal name, else "pedro". Never set it to a
	// chat viewer's name: the viewer is metadata, not the caller.
	Subject string
	// Source is the harness source recorded on audit records.
	// Defaults to "twitch".
	Source string
	// KeiTimeout bounds one authorize call. Zero means the SDK default.
	KeiTimeout time.Duration
	// MaxIterations caps the model calls (inference rounds) per chat turn;
	// each round is one backend call that may end in tool calls. Zero means
	// DefaultMaxIterations.
	MaxIterations int
	// TurnTimeout bounds one chat turn (inference plus tool calls).
	// Zero means DefaultTurnTimeout.
	TurnTimeout time.Duration
	// Reasoning tunes the reasoning adapter. nil means the default, which
	// enables ImplicitOpen: qwen3.x emits a close think tag without the
	// opening one, and that output must be stripped, not fail closed. A
	// non-nil value is used exactly as given.
	Reasoning *reasoning.Options
	// Tools are registered with the agent and offered to the model. A
	// SpecTool is registered with its own spec and its spec is sent to
	// kei-proxy in the tool manifest; a GovernedTool is registered with its
	// KeiScope.
	Tools []tools.Tool
	// Channel is the Twitch channel this agent serves. Chat puts it in the
	// caller metadata under ChannelMetadataKey for channel-scoped tools.
	Channel string
	// ToolRegisterTimeout bounds one RegisterTools attempt. Zero means
	// DefaultToolRegisterTimeout.
	ToolRegisterTimeout time.Duration
	// ToolRegisterMinBackoff and ToolRegisterMaxBackoff bound the wait
	// between RegisterTools attempts. Zero means the defaults.
	ToolRegisterMinBackoff time.Duration
	ToolRegisterMaxBackoff time.Duration
	// Logger is used by the Kei evaluator. Defaults to slog.Default().
	Logger *slog.Logger
	// Auditor receives tool-call audit records. Zero means a slog-backed
	// auditor that logs records and retains nothing; tests pass
	// middleware.NewInMemoryAuditor().
	Auditor middleware.Auditor

	// Backend, when set, is used as-is: no model source is read and
	// WatchModel does nothing. Intended for tests.
	Backend llm.Backend
	// KeiClient, when set, is used as-is as the Kei authorization client.
	// Intended for tests: the real registry and Kei proxy evaluator are
	// still built, so the trusted-registry check still applies.
	KeiClient evaluator.Client
	// ToolRegistrar, when set, receives the SpecTool manifest instead of
	// the kei-proxy runtime socket. Intended for tests.
	ToolRegistrar toolsync.Registrar

	// modelRetryWait replaces modelStartRetryWait in tests.
	modelRetryWait time.Duration
}

// Agent is Pedro's agent stack: a backend, an inference executor, and an
// audited tool client governed by Kei.
type Agent struct {
	// active is the model the next turn uses; see model.go.
	active       atomic.Pointer[activeModel]
	socket       *runtimesocket.Client                   // the model profile is read over it
	buildModel   func(modelConfig) (*activeModel, error) // nil with an injected Backend
	modelRecheck chan struct{}

	reasoning   *reasoning.Adapter
	subject     string
	source      string
	channel     string
	turnTimeout time.Duration
	logger      *slog.Logger

	// Tool manifest registration (RegisterTools).
	registrar       toolsync.Registrar
	specs           []toolspec.ToolSpec
	registerTimeout time.Duration
	minBackoff      time.Duration
	maxBackoff      time.Duration
}

// New builds an Agent from cfg. The model comes only from the agent's Kei
// model profile; WatchModel keeps it current. New reads the profile, with a
// few short retries, and fails when there is no kei-proxy socket
// (ErrNoModelSocket), no active profile (ErrNoActiveProfile) or the read
// keeps failing. When kei-proxy becomes unreachable later, every tool call
// is denied but Chat still works without tools. New does not register the SpecTool manifest with
// kei-proxy: the caller does that with RegisterTools, and until it succeeds
// Kei denies those tools as unregistered.
func New(cfg Config, opts ...Option) (*Agent, error) {
	for _, opt := range opts {
		if opt.apply != nil {
			opt.apply(&cfg)
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	source := cfg.Source
	if source == "" {
		source = "twitch"
	}
	maxIterations := cfg.MaxIterations
	if maxIterations <= 0 {
		maxIterations = DefaultMaxIterations
	}
	turnTimeout := cfg.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = DefaultTurnTimeout
	}
	// Resolve the service principal once: Config first, then the
	// environment. It is the identity for the kei-proxy socket session and
	// the default subject; it never looks like a Twitch user. Pedro needs
	// the principal's *name* (it is the default subject), so an ID alone
	// is rejected, as is a name and an ID together.
	servicePrincipal := strings.TrimSpace(cfg.ServicePrincipal)
	if servicePrincipal == "" {
		servicePrincipal = strings.TrimSpace(os.Getenv(runtimesocket.ServicePrincipalNameEnv))
	}
	principalID := strings.TrimSpace(os.Getenv(runtimesocket.ServicePrincipalIDEnv))
	switch {
	case servicePrincipal != "" && principalID != "":
		return nil, errors.New("pedro: a service principal name and " + runtimesocket.ServicePrincipalIDEnv + " are both set; set only the name")
	case servicePrincipal == "" && principalID != "":
		return nil, errors.New("pedro: " + runtimesocket.ServicePrincipalIDEnv + " alone is not enough: Pedro's subject needs a service principal name, set " + runtimesocket.ServicePrincipalNameEnv)
	}
	if cfg.Backend == nil && configuredSocketPath(cfg) == "" {
		return nil, ErrNoModelSocket
	}
	subject := strings.TrimSpace(cfg.Subject)
	if subject == "" {
		if servicePrincipal != "" {
			subject = servicePrincipal
		} else {
			subject = "pedro"
		}
	}
	reasoningOpts := reasoning.Options{ImplicitOpen: true}
	if cfg.Reasoning != nil {
		reasoningOpts = *cfg.Reasoning
	}
	reasoner := reasoning.New(reasoningOpts)

	registry := tools.NewToolRegistry()
	var specs []toolspec.ToolSpec
	for _, t := range cfg.Tools {
		if st, ok := t.(SpecTool); ok {
			spec := st.ToolSpec()
			if spec.Name != t.Name() {
				return nil, fmt.Errorf("pedro: tool %q carries a spec named %q", t.Name(), spec.Name)
			}
			registry.Register(t, registrationFromSpec(spec))
			specs = append(specs, spec)
			continue
		}
		if gt, ok := t.(tools.GovernedTool); ok {
			scope := gt.KeiScope()
			registry.Register(t, tools.KeiToolRegistration{
				Service:              scope.Service,
				Source:               scope.Source,
				OperationClass:       scope.OperationClass,
				RequiredCapabilities: scope.RequiredCapabilities,
				ResourceTypes:        scope.ResourceTypes,
			})
			continue
		}
		registry.Register(t)
	}

	registrar := cfg.ToolRegistrar
	var socket *runtimesocket.Client // nil without a kei-proxy socket
	var client evaluator.Client
	if cfg.KeiClient != nil {
		client = cfg.KeiClient
		if path := configuredSocketPath(cfg); path != "" {
			socket = &runtimesocket.Client{SocketPath: path, Timeout: cfg.KeiTimeout}
		}
	} else {
		var principal *runtimesocket.ServicePrincipalIdentity
		if servicePrincipal != "" {
			principal = &runtimesocket.ServicePrincipalIdentity{Name: servicePrincipal}
		}
		authClient, err := runtimesocket.SelectAuthorizationClient(source, runtimesocket.SelectOptions{
			SocketPath:       cfg.SocketPath,
			ServicePrincipal: principal,
			Timeout:          cfg.KeiTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("pedro: select kei authorization client: %w", err)
		}
		switch ac := authClient.(type) {
		case *runtimesocket.AuthorizationClient:
			socket = ac.Socket
			if registrar == nil && socket != nil {
				registrar = toolsync.SocketRegistrar{Client: socket}
			}
			cfg.Logger.Info("pedro: kei authorization via kei-proxy runtime socket", "socket", configuredSocketPath(cfg))
		default:
			cfg.Logger.Warn("pedro: kei authorization via the deprecated kei-proxy subprocess; run the kei-proxy daemon and set KEI_RUNTIME_SOCKET_PATH")
		}
		client = authClient
	}
	// Every tool call is authorized by Kei, in tests and in production;
	// the only seam is the client.
	policy := evaluator.NewKeiProxyEvaluator(client,
		evaluator.WithToolRegistry(registry),
		evaluator.WithLogger(cfg.Logger))

	auditor := cfg.Auditor
	if auditor == nil {
		auditor = recordOnlyAuditor{record: slogAuditor{logger: cfg.Logger}.Record}
	}

	toolClient := middleware.NewAuditedToolClient(source, tools.NewRegistryExecutor(registry).Execute).
		WithPolicy(policy).
		WithAuditor(auditor)

	newExecutor := func(backend llm.Backend) executor.Executor {
		// Tag backend errors so an outage stays an infrastructure failure.
		backend = backendTagger{inner: backend}
		return executor.NewInferenceExecutor(executor.InferenceExecutorConfig{
			Backend:  backend,
			Registry: registry,
			// The model only ever sees a generic "tool unavailable" for any
			// failed tool result; the detail stays in the audit record and
			// the logs. A tool can run other tools, but only through the
			// same governed client.
			ToolExec: delegatingExecutor{
				inner:      genericFailExecutor{inner: toolClient, logger: cfg.Logger},
				delegation: Delegation{tools: toolClient, model: backend, reasoning: reasoner},
			},
			Formatter:     toolformat.GetFormatter(backend.ModelName()),
			MaxIterations: maxIterations,
		})
	}

	agent := &Agent{
		modelRecheck:    make(chan struct{}, 1),
		reasoning:       reasoner,
		subject:         subject,
		source:          source,
		channel:         strings.TrimSpace(cfg.Channel),
		turnTimeout:     turnTimeout,
		logger:          cfg.Logger,
		registrar:       registrar,
		specs:           specs,
		registerTimeout: positiveOr(cfg.ToolRegisterTimeout, DefaultToolRegisterTimeout),
		minBackoff:      positiveOr(cfg.ToolRegisterMinBackoff, DefaultToolRegisterMinBackoff),
		maxBackoff:      positiveOr(cfg.ToolRegisterMaxBackoff, DefaultToolRegisterMaxBackoff),
	}
	if cfg.Backend != nil {
		agent.active.Store(&activeModel{
			config: modelConfig{Model: cfg.Backend.ModelName()},
			exec:   newExecutor(cfg.Backend),
		})
		return agent, nil
	}

	agent.buildModel = func(mc modelConfig) (*activeModel, error) {
		backend, err := llm.NewBackend(llm.Config{BaseURL: mc.Endpoint, Model: mc.Model})
		if err != nil {
			return nil, fmt.Errorf("pedro: create llm backend: %w", err)
		}
		return &activeModel{config: mc, exec: newExecutor(backend)}, nil
	}
	agent.socket = socket
	startConfig, err := startupModel(context.Background(), socket, positiveOr(cfg.modelRetryWait, modelStartRetryWait), cfg.Logger)
	if err != nil {
		return nil, err
	}
	active, err := agent.buildModel(startConfig)
	if err != nil {
		return nil, err
	}
	agent.active.Store(active)
	return agent, nil
}

// configuredSocketPath is the kei-proxy runtime socket Pedro was given:
// cfg.SocketPath, else KEI_RUNTIME_SOCKET_PATH. Empty means none.
func configuredSocketPath(cfg Config) string {
	if cfg.SocketPath != "" {
		return cfg.SocketPath
	}
	return os.Getenv(runtimesocket.SocketPathEnv)
}

// Option adjusts a Config before New builds the agent. Options let a
// caller that does not own the Config (cli/twitch, through
// twitchchat.SetupWithStreamConfig) supply the tools and channel. The set
// is closed: only WithTools and WithChannel exist, so no entry point can
// use an Option to replace Pedro's Kei client, subject, tool registrar or
// auditor.
type Option struct {
	apply func(*Config)
}

// WithTools replaces Config.Tools.
func WithTools(t ...tools.Tool) Option {
	return Option{apply: func(c *Config) { c.Tools = t }}
}

// WithChannel sets Config.Channel.
func WithChannel(channel string) Option {
	return Option{apply: func(c *Config) { c.Channel = channel }}
}

// ChatRequest is one chat turn for the agent. Pedro's Kei identity (the
// subject and source) comes from the agent's Config, never from the
// request: the viewer is metadata, not the caller.
type ChatRequest struct {
	// SystemPrompt is Pedro's system prompt for this turn.
	SystemPrompt string
	// UserMessage is the current chat message.
	UserMessage string
	// History is the prior conversation (user and assistant messages).
	History []llm.Message
	// SessionID identifies this turn for policy and audit correlation.
	SessionID string
	// Viewer is the chat viewer who sent the message; recorded as audit
	// metadata only.
	Viewer string
}

// Chat runs the inference loop for one turn and returns the model's final
// reply with reasoning stripped, so reasoning never reaches chat. One turn
// is bounded by the agent's TurnTimeout. While there is no active Kei model
// profile it returns ErrChatPaused and calls no model.
func (a *Agent) Chat(ctx context.Context, req ChatRequest) (string, error) {
	// Loaded once: a model change applies from the next turn, never mid-turn.
	model := a.active.Load()
	if model.paused {
		a.requestModelRecheck() // resume sooner than the next interval
		return "", ErrChatPaused
	}

	ctx, cancel := context.WithTimeout(ctx, a.turnTimeout)
	defer cancel()

	// Pedro's Kei identity is the subject from Config; the viewer is
	// metadata only, so a chat viewer can never become the caller.
	metadata := map[string]string{}
	if req.Viewer != "" {
		metadata["viewer"] = req.Viewer
	}
	if a.channel != "" {
		metadata[ChannelMetadataKey] = a.channel
	}
	if len(metadata) == 0 {
		metadata = nil
	}
	caller := middleware.CallerContext{
		UserID:    a.subject,
		Source:    a.source,
		SessionID: req.SessionID,
		Metadata:  metadata,
	}

	result, err := model.exec.Execute(ctx, executor.ExecuteRequest{
		SystemPrompt: req.SystemPrompt,
		UserMessage:  req.UserMessage,
		History:      req.History,
		CallerCtx:    caller,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", turnError(ctx)
		}
		if errors.Is(err, ErrBackendUnavailable) {
			// The endpoint may have moved: re-read the model profile now.
			a.requestModelRecheck()
			return "", err
		}
		return "", fmt.Errorf("%w: %w", ErrModelOutput, err)
	}
	switch result.TerminationReason {
	case executor.TerminationComplete:
	case executor.TerminationCanceled:
		return "", turnError(ctx)
	case executor.TerminationMaxIterations:
		return "", ErrIterationLimit
	default:
		return "", fmt.Errorf("pedro: unknown termination reason %q", result.TerminationReason)
	}

	clean, err := a.reasoning.Strip(result.FinalResponse)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrReasoningParse, err)
	}
	return clean, nil
}

// turnError maps a finished turn context to an error. A turn timeout is
// ErrTurnTimeout (the viewer gets an apology); an outer cancel (shutdown)
// is returned as-is so no apology is posted while the bot is going down.
func turnError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrTurnTimeout, context.DeadlineExceeded)
	}
	return ctx.Err()
}

// registrationFromSpec builds the trusted registry entry for a SpecTool from
// its spec, so the registry and the manifest sent to kei-proxy agree.
func registrationFromSpec(spec toolspec.ToolSpec) tools.KeiToolRegistration {
	reg := tools.KeiToolRegistration{
		Service:              spec.Service,
		Source:               spec.Source,
		OperationClass:       spec.OperationClass,
		RequiredCapabilities: spec.RequiredCapabilities,
		Plan:                 spec.Plan,
	}
	for _, rt := range spec.ResourceTypes {
		reg.ResourceTypes = append(reg.ResourceTypes, tools.KeiResourceType{Type: rt.Type, ParentType: rt.ParentType})
	}
	if spec.Route != nil {
		if h := spec.Route.HarnessExecutor; h != nil {
			reg.Route.HarnessExecutor = &tools.HarnessExecutorRoute{Executor: h.Executor, Registration: h.Registration}
		}
		if c := spec.Route.ConnectorBinding; c != nil {
			reg.Route.ConnectorBinding = &tools.ConnectorBindingRoute{AgentID: c.AgentID, ConnectorID: c.ConnectorID}
		}
	}
	return reg
}

// ErrToolsRejected wraps a tool manifest registration error that retrying
// cannot fix. It covers local failures (a manifest that does not encode,
// an invalid client configuration) as well as kei-proxy refusing the
// manifest or the runtime token.
var ErrToolsRejected = errors.New("pedro: tool manifest cannot be registered")

// permanentProxyCodes are the kei-proxy error codes that retrying cannot
// fix. The pinned runtimesocket error keeps the daemon code but not the
// HTTP status, so any other code (an overloaded or still-starting
// kei-proxy, for example) is retried.
var permanentProxyCodes = map[string]bool{
	runtimesocket.InvalidRequest: true, // the manifest was refused as undecodable
	"invalid_runtime_token":      true,
}

// RegisterTools sends the SpecTool manifest to kei-proxy, retrying
// transient failures (kei-proxy unreachable or timing out) with
// exponential backoff until kei-proxy accepts it or ctx is done. A
// permanent error (see ErrToolsRejected) is returned at once, not retried.
// Call it once after New with a context that is cancelled on shutdown;
// Chat works while it retries, and Kei denies the spec tools until it
// succeeds.
//
// It registers once: after a kei-proxy restart the manifest is not sent
// again (periodic re-sync is a follow-up). It never sends an empty
// manifest (a replace-mode sync would unregister every tool): with no
// spec tools it returns nil at once. With spec tools but no kei-proxy
// runtime socket it returns ErrNoToolRegistrar without logging it: the
// caller logs the returned error once. Every attempt is counted
// in metrics.ToolRegistrationSuccessCount or ToolRegistrationFailCount.
func (a *Agent) RegisterTools(ctx context.Context) error {
	if len(a.specs) == 0 {
		return nil
	}
	if a.registrar == nil {
		metrics.ToolRegistrationFailCount.Add(1)
		return ErrNoToolRegistrar
	}
	if _, err := toolspec.MarshalManifestV4(a.specs, toolspec.SyncModeReplace); err != nil {
		metrics.ToolRegistrationFailCount.Add(1)
		return fmt.Errorf("%w: %w", ErrToolsRejected, err)
	}
	delay := a.minBackoff
	for attempt := 1; ; attempt++ {
		err := a.sendManifest(ctx)
		if err == nil {
			metrics.ToolRegistrationSuccessCount.Add(1)
			a.logger.Info("pedro: tool manifest registered with kei-proxy", "tools", len(a.specs), "attempt", attempt)
			return nil
		}
		metrics.ToolRegistrationFailCount.Add(1)
		if permanentRegisterError(err) {
			return fmt.Errorf("%w: %w", ErrToolsRejected, err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("pedro: tool manifest not registered after %d attempts: %w (last error: %w)", attempt, ctx.Err(), err)
		}
		a.logger.Warn("pedro: tool manifest registration failed; Kei denies these tools until it succeeds",
			"tools", len(a.specs), "attempt", attempt, "retry_in", delay.String(), "error", err.Error())
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("pedro: tool manifest not registered after %d attempts: %w (last error: %w)", attempt, ctx.Err(), err)
		case <-timer.C:
		}
		delay = min(delay*2, a.maxBackoff)
	}
}

// permanentRegisterError reports whether retrying err cannot help: the
// manifest or the client configuration is invalid, kei-proxy did not
// acknowledge a v4 manifest, the runtime token is missing, or kei-proxy
// refused it with a code in permanentProxyCodes. Any other proxy error, an
// unreachable socket or a timeout is transient.
func permanentRegisterError(err error) bool {
	for _, perm := range []error{
		toolsync.ErrInvalidManifest, toolsync.ErrEmptyManifest, toolsync.ErrNotAcknowledged, toolsync.ErrInvalidConfig,
		runtimesocket.ErrInvalidSession, runtimesocket.ErrInvalidIdentity, runtimesocket.ErrUnsupportedPlatform,
	} {
		if errors.Is(err, perm) {
			return true
		}
	}
	var se *runtimesocket.Error
	if errors.As(err, &se) {
		switch se.Class {
		case evaluator.ReasonMissingToken:
			return true
		case evaluator.ReasonProxyError:
			return permanentProxyCodes[se.Code]
		}
	}
	return false
}

// sendManifest makes one registration attempt, bounded by registerTimeout.
func (a *Agent) sendManifest(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, a.registerTimeout)
	defer cancel()
	return a.registrar.Send(ctx, a.specs)
}

func positiveOr(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}
