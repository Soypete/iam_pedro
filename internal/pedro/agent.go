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
	"time"

	"github.com/haikeilabs/agentware/go/executor"
	"github.com/haikeilabs/agentware/go/kei/evaluator"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
	"github.com/haikeilabs/agentware/go/llm"
	"github.com/haikeilabs/agentware/go/middleware"
	"github.com/haikeilabs/agentware/go/reasoning"
	"github.com/haikeilabs/agentware/go/toolformat"
	"github.com/haikeilabs/agentware/go/tools"
)

// Chat's error set. Callers should send a short apology for
// ErrReasoningParse, ErrIterationLimit, context.Canceled and
// context.DeadlineExceeded (the turn ran out of time); anything else is
// an infrastructure failure to log and alert on.
var (
	// ErrReasoningParse means the model output could not be parsed by the
	// reasoning adapter. Callers must not surface the raw output when this
	// is returned; they should send a short apology instead.
	ErrReasoningParse = errors.New("pedro: could not parse model reasoning")
	// ErrIterationLimit means the inference loop reached MaxIterations
	// without a final answer.
	ErrIterationLimit = errors.New("pedro: inference reached the iteration limit without a final answer")
)

// DefaultMaxIterations caps tool-call rounds per chat turn.
const DefaultMaxIterations = 4

// DefaultTurnTimeout bounds one chat turn (inference plus tool calls).
const DefaultTurnTimeout = 30 * time.Second

// Config configures an Agent.
type Config struct {
	// ModelEndpoint is the base URL of an OpenAI-compatible endpoint
	// (LLAMA_CPP_PATH). Required unless Backend is set.
	ModelEndpoint string
	// ModelName is the model loaded on the endpoint. Required unless
	// Backend is set.
	ModelName string
	// SocketPath is the kei-proxy runtime socket. Empty means the
	// KEI_RUNTIME_SOCKET_PATH environment variable.
	SocketPath string
	// ServicePrincipal is the name of the Kei service principal Pedro runs
	// as. Empty means the KEI_SERVICE_PRINCIPAL_NAME environment variable.
	// The resolved name is used once, for both the kei-proxy socket
	// session and the default Subject. A service principal requires a
	// socket.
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
	// MaxIterations caps tool-call rounds per chat turn.
	// Zero means DefaultMaxIterations.
	MaxIterations int
	// TurnTimeout bounds one chat turn (inference plus tool calls).
	// Zero means DefaultTurnTimeout.
	TurnTimeout time.Duration
	// Reasoning tunes the reasoning adapter. Zero means the default, which
	// enables ImplicitOpen: qwen3.x emits a close think tag without the
	// opening one, and that output must be stripped, not fail closed.
	Reasoning reasoning.Options
	// Tools are registered with the agent and offered to the model.
	Tools []tools.Tool
	// Logger is used by the Kei evaluator. Defaults to slog.Default().
	Logger *slog.Logger
	// Auditor receives tool-call audit records. Zero means a slog-backed
	// auditor that logs records and retains nothing; tests pass
	// middleware.NewInMemoryAuditor().
	Auditor middleware.Auditor

	// Backend, when set, is used as-is instead of building one from
	// ModelEndpoint and ModelName. Intended for tests.
	Backend llm.Backend
	// KeiClient, when set, is used as-is as the Kei authorization client.
	// Intended for tests: the real registry and Kei proxy evaluator are
	// still built, so the trusted-registry check still applies.
	KeiClient evaluator.Client
}

// Agent is Pedro's agent stack: a backend, an inference executor, and an
// audited tool client governed by Kei.
type Agent struct {
	exec        executor.Executor
	toolClient  *middleware.AuditedToolClient
	reasoning   *reasoning.Adapter
	subject     string
	source      string
	turnTimeout time.Duration
	logger      *slog.Logger
}

// New builds an Agent from cfg. When Kei (kei-proxy) is unreachable, every
// tool call is denied but Chat still works without tools.
func New(cfg Config) (*Agent, error) {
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
	// the default subject; it never looks like a Twitch user.
	servicePrincipal := cfg.ServicePrincipal
	if servicePrincipal == "" {
		servicePrincipal = os.Getenv(runtimesocket.ServicePrincipalNameEnv)
	}
	subject := cfg.Subject
	if subject == "" {
		if servicePrincipal != "" {
			subject = servicePrincipal
		} else {
			subject = "pedro"
		}
	}
	reasoningOpts := cfg.Reasoning
	if isZeroReasoningOptions(reasoningOpts) {
		// qwen3.x (the pedrogpt default) emits a close think tag without
		// the opening one; strip it instead of failing closed.
		reasoningOpts = reasoning.Options{ImplicitOpen: true}
	}

	var backend llm.Backend
	if cfg.Backend != nil {
		backend = cfg.Backend
	} else {
		if cfg.ModelEndpoint == "" {
			return nil, errors.New("pedro: ModelEndpoint is required")
		}
		if cfg.ModelName == "" {
			return nil, errors.New("pedro: ModelName is required")
		}
		b, err := llm.NewBackend(llm.Config{BaseURL: cfg.ModelEndpoint, Model: cfg.ModelName})
		if err != nil {
			return nil, fmt.Errorf("pedro: create llm backend: %w", err)
		}
		backend = b
	}

	registry := tools.NewToolRegistry()
	for _, t := range cfg.Tools {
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

	var client evaluator.Client
	if cfg.KeiClient != nil {
		client = cfg.KeiClient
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
		switch authClient.(type) {
		case *runtimesocket.AuthorizationClient:
			socketPath := cfg.SocketPath
			if socketPath == "" {
				socketPath = os.Getenv(runtimesocket.SocketPathEnv)
			}
			cfg.Logger.Info("pedro: kei authorization via kei-proxy runtime socket", "socket", socketPath)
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
		auditor = slogAuditor{logger: cfg.Logger}
	}

	toolClient := middleware.NewAuditedToolClient(source, tools.NewRegistryExecutor(registry).Execute).
		WithPolicy(policy).
		WithAuditor(auditor)

	exec := executor.NewInferenceExecutor(executor.InferenceExecutorConfig{
		Backend:  backend,
		Registry: registry,
		// The model only ever sees a generic "tool unavailable" for any
		// failed tool result; the detail stays in the audit record and
		// the logs.
		ToolExec:      genericFailExecutor{inner: toolClient, logger: cfg.Logger},
		Formatter:     toolformat.GetFormatter(backend.ModelName()),
		MaxIterations: maxIterations,
	})

	return &Agent{
		exec:        exec,
		toolClient:  toolClient,
		reasoning:   reasoning.New(reasoningOpts),
		subject:     subject,
		source:      source,
		turnTimeout: turnTimeout,
		logger:      cfg.Logger,
	}, nil
}

// isZeroReasoningOptions reports whether o is the zero value. The Options
// struct holds a func field, so it cannot be compared with ==.
func isZeroReasoningOptions(o reasoning.Options) bool {
	return o.MaxReasoningBytes == 0 && o.MaxNodes == 0 && o.MaxDepth == 0 &&
		o.MaxSummaryChars == 0 && o.Clock == nil && !o.ImplicitOpen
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
// is bounded by the agent's TurnTimeout.
func (a *Agent) Chat(ctx context.Context, req ChatRequest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, a.turnTimeout)
	defer cancel()

	// Pedro's Kei identity is the subject from Config; the viewer is
	// metadata only, so a chat viewer can never become the caller.
	var metadata map[string]string
	if req.Viewer != "" {
		metadata = map[string]string{"viewer": req.Viewer}
	}
	caller := middleware.CallerContext{
		UserID:    a.subject,
		Source:    a.source,
		SessionID: req.SessionID,
		Metadata:  metadata,
	}

	result, err := a.exec.Execute(ctx, executor.ExecuteRequest{
		SystemPrompt: req.SystemPrompt,
		UserMessage:  req.UserMessage,
		History:      req.History,
		CallerCtx:    caller,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// The turn's context ended (canceled or timed out); wrap it
			// so errors.Is(err, context.Canceled/DeadlineExceeded) works.
			return "", fmt.Errorf("pedro: inference canceled: %w", ctxErr)
		}
		return "", fmt.Errorf("pedro: inference failed: %w", err)
	}
	switch result.TerminationReason {
	case executor.TerminationComplete:
	case executor.TerminationCanceled:
		return "", fmt.Errorf("pedro: inference canceled: %w", ctx.Err())
	case executor.TerminationMaxIterations:
		return "", ErrIterationLimit
	case executor.TerminationError:
		return "", errors.New("pedro: inference terminated with an error")
	default:
		return "", fmt.Errorf("pedro: unknown termination reason %q", result.TerminationReason)
	}

	clean, err := a.reasoning.Strip(result.FinalResponse)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrReasoningParse, err)
	}
	return clean, nil
}

// AuditRecords returns the audit records captured by the tool client.
func (a *Agent) AuditRecords(filter middleware.AuditFilter) []middleware.AuditRecord {
	return a.toolClient.Records(filter)
}
