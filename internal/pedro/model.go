package pedro

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/haikeilabs/agentware/go/executor"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
)

const (
	// DefaultModelRefreshInterval is how often WatchModel re-reads the Kei
	// model profile.
	DefaultModelRefreshInterval = 5 * time.Minute
	// modelReadTimeout bounds one profile read, so a stalled kei-proxy
	// cannot hold up startup for long.
	modelReadTimeout = 5 * time.Second
	// profileStatusActive is the only profile status Pedro uses.
	profileStatusActive = "active"
)

// ErrNoModelProfile means Kei answered, but the agent has no usable model
// profile: none is assigned, it is not active, or it names no model or no
// usable endpoint.
var ErrNoModelProfile = errors.New("pedro: no usable kei model profile")

// ModelConfig is the model Pedro talks to.
type ModelConfig struct {
	// Model is the model name sent to the backend.
	Model string
	// Endpoint is the OpenAI-compatible base URL.
	Endpoint string
}

// ModelSource says which model and endpoint to use.
type ModelSource interface {
	// Name identifies the source in logs.
	Name() string
	// ModelConfig returns a complete config or an error. Errors must be
	// safe to log: no credentials and no raw endpoint.
	ModelConfig(ctx context.Context) (ModelConfig, error)
}

// EnvModelSource is the static model configuration: the -model flag or
// MODEL, and LLAMA_CPP_PATH.
type EnvModelSource struct {
	Model    string
	Endpoint string
}

// Name implements ModelSource.
func (EnvModelSource) Name() string { return "env" }

// ModelConfig implements ModelSource.
func (s EnvModelSource) ModelConfig(context.Context) (ModelConfig, error) {
	if s.Endpoint == "" {
		return ModelConfig{}, errors.New("pedro: ModelEndpoint is required")
	}
	if s.Model == "" {
		return ModelConfig{}, errors.New("pedro: ModelName is required")
	}
	return ModelConfig(s), nil
}

// AgentConfigReader reads the agent's Kei configuration.
// *runtimesocket.Client satisfies it.
type AgentConfigReader interface {
	AgentConfig(ctx context.Context) (*runtimesocket.AgentConfig, error)
}

// KeiModelSource is the model profile assigned to Pedro's agent in Kei, read
// from kei-proxy (GET /v1/agent-config).
type KeiModelSource struct {
	Reader AgentConfigReader
}

// Name implements ModelSource.
func (KeiModelSource) Name() string { return "kei_model_profile" }

// ModelConfig implements ModelSource. An answer without a usable profile is
// ErrNoModelProfile; any other error means kei-proxy could not be read.
func (s KeiModelSource) ModelConfig(ctx context.Context) (ModelConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, modelReadTimeout)
	defer cancel()
	cfg, err := s.Reader.AgentConfig(ctx)
	if err != nil {
		return ModelConfig{}, fmt.Errorf("pedro: read kei agent config: %w", err)
	}
	profile := cfg.ModelProfile
	if profile == nil {
		return ModelConfig{}, fmt.Errorf("%w: none is assigned to the agent", ErrNoModelProfile)
	}
	if profile.Status != profileStatusActive {
		return ModelConfig{}, fmt.Errorf("%w: profile %q has status %q", ErrNoModelProfile, profile.ProfileID, profile.Status)
	}
	model := strings.TrimSpace(profile.Model)
	if model == "" {
		return ModelConfig{}, fmt.Errorf("%w: profile %q names no model", ErrNoModelProfile, profile.ProfileID)
	}
	endpoint := OpenAIBaseURL(profile.Endpoint)
	if !plainHTTPURL(endpoint) {
		return ModelConfig{}, fmt.Errorf("%w: the endpoint of profile %q is not a plain http(s) URL", ErrNoModelProfile, profile.ProfileID)
	}
	return ModelConfig{Model: model, Endpoint: endpoint}, nil
}

// OpenAIBaseURL returns endpoint as an OpenAI-compatible base URL: trimmed,
// without trailing slashes, and with "/v1" appended when missing. Empty
// stays empty.
func OpenAIBaseURL(endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if base == "" || strings.HasSuffix(base, "/v1") {
		return base
	}
	return base + "/v1"
}

// plainHTTPURL reports whether raw is an http(s) URL with a host and no
// user info, query or fragment. The SDK backend logs its base URL, so an
// endpoint that could carry a credential is refused.
func plainHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// loggableEndpoint is endpoint reduced to scheme, host and path.
func loggableEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "(unparseable)"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// activeModel is one model config and the executor built for it. It is
// immutable: a model change stores a new one, and a turn keeps the one it
// started with.
type activeModel struct {
	config ModelConfig
	source string
	exec   executor.Executor
}

// startupModel picks the model to start with: the Kei profile, else env.
// profile is nil when no kei-proxy socket is configured. It fails only when
// neither source has a config.
func startupModel(ctx context.Context, profile, env ModelSource, logger *slog.Logger) (ModelConfig, string, error) {
	if profile != nil {
		cfg, err := profile.ModelConfig(ctx)
		if err == nil {
			metrics.ModelProfileRefreshCount.Add(1)
			logModel(logger, "pedro: model selected", cfg, profile.Name())
			return cfg, profile.Name(), nil
		}
		logger.Warn("pedro: kei model profile unavailable, falling back to MODEL and LLAMA_CPP_PATH", "error", err.Error())
	} else {
		logger.Info("pedro: no kei-proxy runtime socket, using MODEL and LLAMA_CPP_PATH")
	}
	cfg, err := env.ModelConfig(ctx)
	if err != nil {
		return ModelConfig{}, "", err
	}
	metrics.ModelEnvFallbackCount.Add(1)
	logModel(logger, "pedro: model selected", cfg, env.Name())
	return cfg, env.Name(), nil
}

func logModel(logger *slog.Logger, msg string, cfg ModelConfig, source string, extra ...any) {
	logger.Info(msg, append([]any{"source", source, "model", cfg.Model, "endpoint", loggableEndpoint(cfg.Endpoint)}, extra...)...)
}

// ModelName is the model the next chat turn will use. It can change while
// WatchModel runs.
func (a *Agent) ModelName() string { return a.active.Load().config.Model }

// WatchModel keeps the model in step with the Kei model profile until ctx is
// done. It re-reads the profile every interval (zero or less means
// DefaultModelRefreshInterval) and after a turn that failed with
// ErrBackendUnavailable. A changed model or endpoint applies from the next
// turn; a turn in progress keeps its backend. When the profile cannot be
// read or is no longer usable, the current model stays. It returns at once
// when the agent has no kei-proxy runtime socket. Run it once, in its own
// goroutine.
func (a *Agent) WatchModel(ctx context.Context, interval time.Duration) {
	if a.profile == nil {
		return
	}
	ticker := time.NewTicker(positiveOr(interval, DefaultModelRefreshInterval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.modelRecheck:
		}
		a.refreshModel(ctx)
	}
}

// requestModelRecheck asks WatchModel to re-read the profile now. It never
// blocks; requests made while one is pending are merged.
func (a *Agent) requestModelRecheck() {
	select {
	case a.modelRecheck <- struct{}{}:
	default:
	}
}

// refreshModel re-reads the profile once and swaps the active model if it
// changed. Only WatchModel's goroutine calls it, so there is one writer.
func (a *Agent) refreshModel(ctx context.Context) {
	current := a.active.Load()
	cfg, err := a.profile.ModelConfig(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger.Warn("pedro: kei model profile not refreshed, keeping the current model",
				"source", current.source, "model", current.config.Model, "error", err.Error())
		}
		return
	}
	metrics.ModelProfileRefreshCount.Add(1)
	if cfg == current.config && a.profile.Name() == current.source {
		return
	}
	next, err := a.buildModel(cfg, a.profile.Name())
	if err != nil {
		a.logger.Error("pedro: could not build a backend for the new model, keeping the current one", "error", err.Error())
		return
	}
	a.active.Store(next)
	logModel(a.logger, "pedro: model changed, used from the next turn", cfg, next.source,
		"previous_source", current.source, "previous_model", current.config.Model,
		"previous_endpoint", loggableEndpoint(current.config.Endpoint))
}
