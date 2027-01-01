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
	// modelRecheckGap is the least time between two re-reads asked for by
	// failed turns, so an outage does not poll kei-proxy on every message.
	modelRecheckGap = 30 * time.Second
	// profileStatusActive is the only profile status Pedro uses.
	profileStatusActive = "active"
)

// errNoModelProfile means Kei answered, but the agent has no usable model
// profile: none is assigned, it is not active, or it names no model or no
// usable endpoint.
var errNoModelProfile = errors.New("pedro: no usable kei model profile")

// modelConfig is the model Pedro talks to.
type modelConfig struct {
	// Model is the model name sent to the backend.
	Model string
	// Endpoint is the OpenAI-compatible base URL.
	Endpoint string
}

// modelSource says which model and endpoint to use.
type modelSource interface {
	// name identifies the source in logs.
	name() string
	// read returns a complete config or an error. Errors must be
	// safe to log: no credentials and no raw endpoint.
	read(ctx context.Context) (modelConfig, error)
}

// envModelSource is the static model configuration: the -model flag or
// MODEL, and LLAMA_CPP_PATH.
type envModelSource struct {
	Model    string
	Endpoint string
}

func (envModelSource) name() string { return "env" }

func (s envModelSource) read(context.Context) (modelConfig, error) {
	if s.Endpoint == "" {
		return modelConfig{}, errors.New("pedro: ModelEndpoint is required (LLAMA_CPP_PATH)")
	}
	if s.Model == "" {
		return modelConfig{}, errors.New("pedro: ModelName is required (-model or MODEL)")
	}
	return modelConfig(s), nil
}

// agentConfigReader reads the agent's Kei configuration.
// *runtimesocket.Client satisfies it.
type agentConfigReader interface {
	AgentConfig(ctx context.Context) (*runtimesocket.AgentConfig, error)
}

// keiModelSource is the model profile assigned to Pedro's agent in Kei, read
// from kei-proxy (GET /v1/agent-config).
type keiModelSource struct {
	Reader agentConfigReader
}

func (keiModelSource) name() string { return "kei_model_profile" }

// read returns the profile. An answer without a usable profile is
// errNoModelProfile; any other error means kei-proxy could not be read.
func (s keiModelSource) read(ctx context.Context) (modelConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, modelReadTimeout)
	defer cancel()
	cfg, err := s.Reader.AgentConfig(ctx)
	if err != nil {
		return modelConfig{}, fmt.Errorf("pedro: read kei agent config: %w", err)
	}
	profile := cfg.ModelProfile
	if profile == nil {
		return modelConfig{}, fmt.Errorf("%w: none is assigned to the agent", errNoModelProfile)
	}
	if profile.Status != profileStatusActive {
		return modelConfig{}, fmt.Errorf("%w: profile %q has status %q", errNoModelProfile, profile.ProfileID, profile.Status)
	}
	model := strings.TrimSpace(profile.Model)
	if model == "" {
		return modelConfig{}, fmt.Errorf("%w: profile %q names no model", errNoModelProfile, profile.ProfileID)
	}
	endpoint := OpenAIBaseURL(profile.Endpoint)
	if !plainHTTPURL(endpoint) {
		return modelConfig{}, fmt.Errorf("%w: the endpoint of profile %q is not a plain http(s) URL", errNoModelProfile, profile.ProfileID)
	}
	return modelConfig{Model: model, Endpoint: endpoint}, nil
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

// LoggableEndpoint is endpoint reduced to scheme, host and path, so it
// cannot put a credential in the logs.
func LoggableEndpoint(endpoint string) string {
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
	config modelConfig
	source string
	exec   executor.Executor
}

// startupModel picks the model to start with: the Kei profile, else env.
// profile is nil when no kei-proxy socket is configured. It fails only when
// neither source has a config.
func startupModel(ctx context.Context, profile, env modelSource, logger *slog.Logger) (modelConfig, string, error) {
	var profileErr error
	if profile != nil {
		cfg, err := readProfile(ctx, profile)
		if err == nil {
			logModel(logger, "pedro: model selected", cfg, profile.name())
			return cfg, profile.name(), nil
		}
		profileErr = err
		logger.Warn("pedro: kei model profile unavailable, falling back to MODEL and LLAMA_CPP_PATH", "error", err.Error())
	} else {
		logger.Info("pedro: no kei-proxy runtime socket, using MODEL and LLAMA_CPP_PATH")
	}
	cfg, err := env.read(ctx)
	if err != nil {
		if profileErr != nil {
			err = fmt.Errorf("%w (kei model profile: %w)", err, profileErr)
		}
		return modelConfig{}, "", err
	}
	metrics.ModelEnvFallbackCount.Add(1)
	logModel(logger, "pedro: model selected", cfg, env.name())
	return cfg, env.name(), nil
}

// readProfile reads the profile once and counts the outcome.
func readProfile(ctx context.Context, profile modelSource) (modelConfig, error) {
	cfg, err := profile.read(ctx)
	switch {
	case err == nil:
		metrics.ModelProfileRefreshCount.Add(1)
	case ctx.Err() == nil: // a shutdown is not a failed read
		metrics.ModelProfileRefreshFailCount.Add(1)
	}
	return cfg, err
}

func logModel(logger *slog.Logger, msg string, cfg modelConfig, source string, extra ...any) {
	logger.Info(msg, append([]any{"source", source, "model", cfg.Model, "endpoint", LoggableEndpoint(cfg.Endpoint)}, extra...)...)
}

// ModelName is the model the next chat turn will use. It can change while
// WatchModel runs.
func (a *Agent) ModelName() string { return a.active.Load().config.Model }

// WatchModel keeps the model in step with the Kei model profile until ctx is
// done. It re-reads the profile every interval (zero or less means
// DefaultModelRefreshInterval) and after a turn that failed with
// ErrBackendUnavailable (at most once per modelRecheckGap). A changed model
// or endpoint applies from the next turn; a turn in progress keeps its
// backend. When the profile cannot be read or is no longer usable, the
// current model stays. It returns at once when the agent has no kei-proxy
// runtime socket. Run it once, in its own goroutine.
func (a *Agent) WatchModel(ctx context.Context, interval time.Duration) {
	if a.profile == nil {
		return
	}
	ticker := time.NewTicker(positiveOr(interval, DefaultModelRefreshInterval))
	defer ticker.Stop()
	var lastRecheck time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.modelRecheck:
			// Dropped, not delayed: the next failed turn asks again.
			if time.Since(lastRecheck) < modelRecheckGap {
				continue
			}
			lastRecheck = time.Now()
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
	cfg, err := readProfile(ctx, a.profile)
	if err != nil {
		if ctx.Err() == nil {
			a.logger.Warn("pedro: kei model profile not refreshed, keeping the current model",
				"source", current.source, "model", current.config.Model, "error", err.Error())
		}
		return
	}
	if cfg == current.config && a.profile.name() == current.source {
		return
	}
	next, err := a.buildModel(cfg, a.profile.name())
	if err != nil {
		a.logger.Error("pedro: could not build a backend for the new model, keeping the current one", "error", err.Error())
		return
	}
	a.active.Store(next)
	if cfg != current.config { // not when only the source changed
		metrics.ModelSwapCount.Add(1)
	}
	logModel(a.logger, "pedro: model changed, used from the next turn", cfg, next.source,
		"previous_source", current.source, "previous_model", current.config.Model,
		"previous_endpoint", LoggableEndpoint(current.config.Endpoint))
}
