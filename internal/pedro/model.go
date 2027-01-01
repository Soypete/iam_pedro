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
	// modelStartAttempts and modelStartRetryWait bound the profile reads at
	// startup: kei-proxy runs beside Pedro and may still be starting.
	modelStartAttempts  = 3
	modelStartRetryWait = 2 * time.Second
	// profileStatusActive is the only profile status Pedro uses.
	profileStatusActive = "active"
)

// Errors of New when it cannot get a model. There is no other source for the
// chat model.
var (
	// ErrNoModelSocket means no kei-proxy runtime socket is configured.
	ErrNoModelSocket = errors.New("pedro: no kei-proxy runtime socket to read the model profile from: set " + runtimesocket.SocketPathEnv)
	// ErrNoActiveProfile means Kei answered that the agent has no active
	// model profile: none is assigned, or the assigned one is not active.
	ErrNoActiveProfile = errors.New("pedro: no active kei model profile")
)

// ErrChatPaused is returned by Chat, without calling a model, while the
// agent has no active Kei model profile.
var ErrChatPaused = errors.New("pedro: chat is paused: no active kei model profile")

// modelConfig is the model Pedro talks to.
type modelConfig struct {
	// Model is the model name sent to the backend.
	Model string
	// Endpoint is the OpenAI-compatible base URL.
	Endpoint string
}

// readProfile reads the model profile assigned to Pedro's agent from
// kei-proxy (GET /v1/agent-config) once. An unassigned or inactive profile
// is ErrNoActiveProfile; any other error means the profile could not be read
// or is incomplete, and counts as a failed read. Errors are safe to log: no
// credentials and no raw endpoint.
func readProfile(ctx context.Context, socket *runtimesocket.Client) (modelConfig, error) {
	readCtx, cancel := context.WithTimeout(ctx, modelReadTimeout)
	defer cancel()
	var cfg modelConfig
	agentConfig, err := socket.AgentConfig(readCtx)
	if err != nil {
		err = fmt.Errorf("pedro: read kei agent config: %w", err)
	} else {
		cfg, err = profileModel(agentConfig.ModelProfile)
	}
	switch {
	case err == nil:
		metrics.ModelProfileRefreshCount.Add(1)
	case errors.Is(err, ErrNoActiveProfile): // Kei's answer, not a failed read
	case ctx.Err() == nil: // a shutdown is not a failed read
		metrics.ModelProfileRefreshFailCount.Add(1)
	}
	return cfg, err
}

// profileModel is the model and endpoint an active profile names.
func profileModel(profile *runtimesocket.AgentModelProfile) (modelConfig, error) {
	if profile == nil {
		return modelConfig{}, fmt.Errorf("%w: none is assigned to the agent", ErrNoActiveProfile)
	}
	if profile.Status != profileStatusActive {
		return modelConfig{}, fmt.Errorf("%w: profile %q has status %q", ErrNoActiveProfile, profile.ProfileID, profile.Status)
	}
	model := strings.TrimSpace(profile.Model)
	if model == "" {
		return modelConfig{}, fmt.Errorf("pedro: kei model profile %q names no model", profile.ProfileID)
	}
	endpoint := OpenAIBaseURL(profile.Endpoint)
	if !plainHTTPURL(endpoint) {
		return modelConfig{}, fmt.Errorf("pedro: the endpoint of kei model profile %q is not a plain http(s) URL", profile.ProfileID)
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

// loggableEndpoint is endpoint reduced to scheme, host and path, so it
// cannot put a credential in the logs.
func loggableEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "(unparseable)"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// activeModel is one model config, the executor built for it, and whether
// chat is paused. It is immutable: a change stores a new one, and a turn
// keeps the one it started with.
type activeModel struct {
	config modelConfig
	exec   executor.Executor
	// paused means the profile is no longer active. config is then the last
	// active one.
	paused bool
}

// startupModel reads the profile, retrying a failed read after wait.
// ErrNoActiveProfile is Kei's answer, not a failed read, so it is returned
// at once.
func startupModel(ctx context.Context, socket *runtimesocket.Client, wait time.Duration, logger *slog.Logger) (modelConfig, error) {
	for attempt := 1; ; attempt++ {
		cfg, err := readProfile(ctx, socket)
		if err == nil {
			logger.Info("pedro: model selected from the kei model profile", "model", cfg.Model, "endpoint", loggableEndpoint(cfg.Endpoint))
			return cfg, nil
		}
		if errors.Is(err, ErrNoActiveProfile) || attempt == modelStartAttempts {
			return modelConfig{}, fmt.Errorf("pedro: no model at startup after %d attempt(s): %w", attempt, err)
		}
		logger.Warn("pedro: kei model profile not read, retrying", "attempt", attempt, "retry_in", wait.String(), "error", err.Error())
		select {
		case <-ctx.Done():
			return modelConfig{}, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// ModelName is the model the next chat turn will use, or the last one used
// while chat is paused. It can change while WatchModel runs.
func (a *Agent) ModelName() string { return a.active.Load().config.Model }

// WatchModel keeps the model in step with the Kei model profile until ctx is
// done. It re-reads the profile every interval (zero or less means
// DefaultModelRefreshInterval) and, at most once per modelRecheckGap, after
// a turn that failed with ErrBackendUnavailable or ErrChatPaused.
//
//   - A changed model or endpoint applies from the next turn; a turn in
//     progress keeps its backend.
//   - When the profile is unassigned or not active, Chat is paused
//     (ErrChatPaused) until a profile is active again.
//   - When the profile cannot be read or is incomplete, nothing changes.
//
// Run it once, in its own goroutine. It returns at once when Config.Backend
// was injected.
func (a *Agent) WatchModel(ctx context.Context, interval time.Duration) {
	if a.buildModel == nil {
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

// refreshModel re-reads the profile once and updates the active model. Only
// WatchModel's goroutine calls it, so there is one writer.
func (a *Agent) refreshModel(ctx context.Context) {
	current := a.active.Load()
	cfg, err := readProfile(ctx, a.socket)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return
	case errors.Is(err, ErrNoActiveProfile):
		if !current.paused { // logged once per state change
			next := *current
			next.paused = true
			a.active.Store(&next)
			metrics.ChatPausedNoActiveProfile.Set(1)
			a.logger.Warn("pedro: chat paused until a kei model profile is active", "last_model", current.config.Model, "reason", err.Error())
		}
		return
	default:
		a.logger.Warn("pedro: kei model profile not refreshed, nothing changes",
			"model", current.config.Model, "chat_paused", current.paused, "error", err.Error())
		return
	}
	changed := cfg != current.config
	if !changed && !current.paused {
		return
	}
	next := *current
	next.paused = false
	if changed {
		built, err := a.buildModel(cfg)
		if err != nil {
			a.logger.Error("pedro: could not build a backend for the new model, nothing changes", "error", err.Error())
			return
		}
		next = *built
	}
	a.active.Store(&next)
	if current.paused {
		metrics.ChatPausedNoActiveProfile.Set(0)
		a.logger.Warn("pedro: chat resumed: a kei model profile is active", "model", cfg.Model, "endpoint", loggableEndpoint(cfg.Endpoint))
	}
	if changed {
		metrics.ModelSwapCount.Add(1)
		a.logger.Info("pedro: model changed, used from the next turn",
			"model", cfg.Model, "endpoint", loggableEndpoint(cfg.Endpoint),
			"previous_model", current.config.Model, "previous_endpoint", loggableEndpoint(current.config.Endpoint))
	}
}
