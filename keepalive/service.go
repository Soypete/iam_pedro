package keepalive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/Soypete/twitch-llm-bot/logging"
	"golang.org/x/sync/errgroup"
)

// ServiceConfig represents configuration for a service to monitor
type ServiceConfig struct {
	Name          string
	HealthURL     string
	AuthHealthURL string // Optional: URL to check auth token health (e.g., /healthz/auth)
}

// AuthHealthResponse represents the response from /healthz/auth endpoint
type AuthHealthResponse struct {
	HasToken         bool      `json:"has_token"`
	LastRefreshTime  time.Time `json:"last_refresh_time"`
	ExpirationTime   time.Time `json:"expiration_time"`
	IsExpired        bool      `json:"is_expired"`
	HoursUntilExpiry float64   `json:"hours_until_expiry"`
}

// authExpiryWarningWindow is how far ahead of expiry the keepalive warns
// that a token will expire. It must stay shorter than tokenRefreshLeadTime
// in twitch/auth.go so a successful background refresh lands before the
// warning can fire.
const authExpiryWarningWindow = time.Hour

// ServiceState tracks the state of a monitored service
type ServiceState struct {
	Name                string
	HealthURL           string
	AuthHealthURL       string
	LastCheckTime       time.Time
	LastAlertTime       time.Time
	LastAuthAlertTime   time.Time // Track when we last alerted about auth expiry
	ConsecutiveFailures int
	IsHealthy           bool
	AuthHealth          *AuthHealthResponse
	mu                  sync.RWMutex
}

// KeepAliveService monitors multiple services and alerts on failures
type KeepAliveService struct {
	services         map[string]*ServiceState
	checkInterval    time.Duration
	alertInterval    time.Duration
	httpClient       *http.Client
	signinLinkClient *http.Client
	alerter          Alerter
	logger           *logging.Logger
	mu               sync.RWMutex
}

// Alerter defines the interface for sending alerts
type Alerter interface {
	SendAlert(ctx context.Context, serviceName string, message string) error
}

// NewKeepAliveService creates a new keepalive service
func NewKeepAliveService(
	services []ServiceConfig,
	checkInterval time.Duration,
	alertInterval time.Duration,
	alerter Alerter,
	logger *logging.Logger,
) *KeepAliveService {
	kas := &KeepAliveService{
		services:      make(map[string]*ServiceState),
		checkInterval: checkInterval,
		alertInterval: alertInterval,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		signinLinkClient: &http.Client{
			Timeout: 5 * time.Second,
		},
		alerter: alerter,
		logger:  logger,
	}

	for _, svc := range services {
		kas.services[svc.Name] = &ServiceState{
			Name:                svc.Name,
			HealthURL:           svc.HealthURL,
			AuthHealthURL:       svc.AuthHealthURL,
			LastCheckTime:       time.Time{},
			LastAlertTime:       time.Time{},
			LastAuthAlertTime:   time.Time{},
			ConsecutiveFailures: 0,
			IsHealthy:           true,
			AuthHealth:          nil,
		}
	}

	return kas
}

// Start begins the monitoring loop
func (kas *KeepAliveService) Start(ctx context.Context) error {
	ticker := time.NewTicker(kas.checkInterval)
	defer ticker.Stop()

	// Do an initial check immediately and log results
	kas.checkAllServices(ctx)
	kas.logServiceStates("initial")

	for {
		select {
		case <-ctx.Done():
			kas.logger.Info("KeepAlive service shutting down")
			return ctx.Err()
		case <-ticker.C:
			kas.checkAllServices(ctx)
			kas.logServiceStates("periodic")
		}
	}
}

// checkAllServices checks all monitored services in parallel
func (kas *KeepAliveService) checkAllServices(ctx context.Context) {
	kas.mu.RLock()
	services := make([]*ServiceState, 0, len(kas.services))
	for _, svc := range kas.services {
		services = append(services, svc)
	}
	kas.mu.RUnlock()

	// Check all services in parallel using errgroup
	var eg errgroup.Group
	for _, svc := range services {
		svc := svc // capture loop variable
		eg.Go(func() error {
			kas.checkService(ctx, svc)
			return nil
		})
	}

	// Wait for all checks to complete
	// We ignore errors since checkService doesn't return errors,
	// it handles failures internally
	_ = eg.Wait()
}

// checkService checks a single service and handles alerting
func (kas *KeepAliveService) checkService(ctx context.Context, state *ServiceState) {
	state.mu.Lock()
	state.LastCheckTime = time.Now()
	state.mu.Unlock()

	healthy := kas.performHealthCheck(ctx, state.HealthURL)

	// If AuthHealthURL is configured, check auth token health
	if state.AuthHealthURL != "" {
		kas.checkAuthHealth(ctx, state)
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	if healthy {
		if !state.IsHealthy {
			// Service recovered
			kas.logger.Info("service recovered",
				"service", state.Name,
				"after_failures", state.ConsecutiveFailures)

			// Send recovery alert
			recoveryMsg := fmt.Sprintf("Service %s has recovered after %d failed checks",
				state.Name, state.ConsecutiveFailures)
			go func() {
				if err := kas.alerter.SendAlert(ctx, state.Name, recoveryMsg); err != nil {
					kas.logger.Error("failed to send recovery alert", "error", err.Error())
				}
			}()
		}
		state.IsHealthy = true
		state.ConsecutiveFailures = 0
	} else {
		state.ConsecutiveFailures++
		state.IsHealthy = false

		kas.logger.Warn("service health check failed",
			"service", state.Name,
			"consecutive_failures", state.ConsecutiveFailures,
			"url", state.HealthURL)

		// Alert after 3 consecutive failures
		if state.ConsecutiveFailures == 3 {
			msg := fmt.Sprintf("Service %s is offline after 3 failed health checks", state.Name)
			go func() {
				if err := kas.alerter.SendAlert(ctx, state.Name, msg); err != nil {
					kas.logger.Error("failed to send initial alert", "error", err.Error())
				}
			}()
			state.LastAlertTime = time.Now()
		} else if state.ConsecutiveFailures > 3 {
			// Alert once per hour after the initial alert
			if time.Since(state.LastAlertTime) >= kas.alertInterval {
				msg := fmt.Sprintf("Service %s is still offline (consecutive failures: %d)",
					state.Name, state.ConsecutiveFailures)
				go func() {
					if err := kas.alerter.SendAlert(ctx, state.Name, msg); err != nil {
						kas.logger.Error("failed to send repeat alert", "error", err.Error())
					}
				}()
				state.LastAlertTime = time.Now()
			}
		}
	}
}

// performHealthCheck performs the actual HTTP health check with exponential backoff
func (kas *KeepAliveService) performHealthCheck(ctx context.Context, url string) bool {
	backoffDuration := 1 * time.Second

	attempt := 0
	for range 3 {
		// Exponential backoff: 1s, 2s, 4s
		time.Sleep(backoffDuration)
		backoffDuration *= 2

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			kas.logger.Error("failed to create health check request",
				"error", err.Error(),
				"url", url,
				"attempt", attempt+1)
			continue
		}

		resp, err := kas.httpClient.Do(req)
		if err != nil {
			kas.logger.Debug("health check request failed",
				"error", err.Error(),
				"url", url,
				"attempt", attempt+1)
			continue
		}

		if err := resp.Body.Close(); err != nil {
			kas.logger.Debug("failed to close response body", "error", err.Error())
		}

		if resp.StatusCode == http.StatusOK {
			return true
		}

		kas.logger.Debug("health check returned non-OK status",
			"status", resp.StatusCode,
			"url", url,
			"attempt", attempt+1)
	}

	return false
}

// checkAuthHealth checks the auth token health and alerts if expiring soon or expired
func (kas *KeepAliveService) checkAuthHealth(ctx context.Context, state *ServiceState) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, state.AuthHealthURL, nil)
	if err != nil {
		kas.logger.Error("failed to create auth health check request",
			"error", err.Error(),
			"url", state.AuthHealthURL)
		return
	}

	resp, err := kas.httpClient.Do(req)
	if err != nil {
		kas.logger.Debug("auth health check request failed",
			"error", err.Error(),
			"url", state.AuthHealthURL)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		kas.logger.Debug("auth health check returned non-OK status",
			"status", resp.StatusCode,
			"url", state.AuthHealthURL)
		return
	}

	var authHealth AuthHealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&authHealth); err != nil {
		kas.logger.Error("failed to decode auth health response",
			"error", err.Error(),
			"url", state.AuthHealthURL)
		return
	}

	state.mu.Lock()
	state.AuthHealth = &authHealth
	state.mu.Unlock()

	// Alert if token is expired
	if authHealth.IsExpired {
		state.mu.Lock()
		// Only alert once per hour
		shouldAlert := time.Since(state.LastAuthAlertTime) >= kas.alertInterval
		state.mu.Unlock()
		if shouldAlert {
			msg := fmt.Sprintf("⚠️ Auth token for %s has EXPIRED! Last refreshed: %s. It was not renewed automatically. Someone needs to sign in again.",
				state.Name,
				authHealth.LastRefreshTime.Format(time.RFC3339))
			msg = kas.withSignInLink(ctx, state, msg)
			go func() {
				if err := kas.alerter.SendAlert(ctx, state.Name, msg); err != nil {
					kas.logger.Error("failed to send auth expiry alert", "error", err.Error())
				}
			}()
			state.mu.Lock()
			state.LastAuthAlertTime = time.Now()
			state.mu.Unlock()
		}
		return
	}

	// Alert if the token will expire within the warning window. An unknown
	// expiry reports 0 hours and is not expired, so it never alerts here.
	if authHealth.HoursUntilExpiry > 0 && authHealth.HoursUntilExpiry <= authExpiryWarningWindow.Hours() {
		state.mu.Lock()
		// Only alert once per hour
		shouldAlert := time.Since(state.LastAuthAlertTime) >= kas.alertInterval
		state.mu.Unlock()
		if shouldAlert {
			minutes := int(authHealth.HoursUntilExpiry*60 + 0.5)
			msg := fmt.Sprintf("⚠️ Auth token for %s will expire in %d minutes (at %s). It was not renewed automatically. Someone needs to sign in again.",
				state.Name,
				minutes,
				authHealth.ExpirationTime.Format(time.RFC3339))
			msg = kas.withSignInLink(ctx, state, msg)
			go func() {
				if err := kas.alerter.SendAlert(ctx, state.Name, msg); err != nil {
					kas.logger.Error("failed to send auth expiry warning", "error", err.Error())
				}
			}()
			state.mu.Lock()
			state.LastAuthAlertTime = time.Now()
			state.mu.Unlock()
		}
	}
}

// withSignInLink appends a sign-in link to an auth alert message. It is only
// called when an alert is really being sent. If anything fails, the message
// is returned unchanged.
func (kas *KeepAliveService) withSignInLink(ctx context.Context, state *ServiceState, msg string) string {
	link := kas.fetchSignInLink(ctx, state)
	if link == "" {
		return msg
	}
	return fmt.Sprintf("%s\n\n🔗 Sign in as the BOT account: %s", msg, link)
}

// signinLinkURL builds the sign-in link endpoint URL from the auth health
// URL, keeping its scheme and host and using the fixed /auth/signin-link
// path. The sign-in link endpoint lives outside the /healthz* prefix the
// ingress exposes, so it cannot be derived by appending to AuthHealthURL.
// Any query or fragment on AuthHealthURL is dropped.
func signinLinkURL(authHealthURL string) (string, error) {
	u, err := url.Parse(authHealthURL)
	if err != nil {
		return "", err
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("auth health URL has no scheme or host")
	}
	u.Path = "/auth/signin-link"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// fetchSignInLink POSTs to the bot's sign-in link endpoint and returns the
// OAuth URL. The URL is accepted only if it is https on id.twitch.tv.
// Any failure returns "".
func (kas *KeepAliveService) fetchSignInLink(ctx context.Context, state *ServiceState) string {
	linkURL, err := signinLinkURL(state.AuthHealthURL)
	if err != nil {
		kas.logger.Warn("failed to build sign-in link URL", "error", err.Error())
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, linkURL, nil)
	if err != nil {
		kas.logger.Warn("failed to create sign-in link request", "error", err.Error())
		return ""
	}

	resp, err := kas.signinLinkClient.Do(req)
	if err != nil {
		kas.logger.Warn("failed to fetch sign-in link", "error", err.Error())
		return ""
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		kas.logger.Warn("sign-in link endpoint returned non-OK status", "status", resp.StatusCode)
		return ""
	}

	var linkResp struct {
		OAuthURL string `json:"oauth_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&linkResp); err != nil {
		kas.logger.Warn("failed to decode sign-in link response", "error", err.Error())
		return ""
	}

	u, err := url.Parse(linkResp.OAuthURL)
	if err != nil || u.Scheme != "https" || u.Host != "id.twitch.tv" {
		kas.logger.Warn("rejecting sign-in link: not an https id.twitch.tv URL")
		return ""
	}
	return linkResp.OAuthURL
}

// ServiceStateSnapshot is a snapshot of a service state without locks
type ServiceStateSnapshot struct {
	Name                string
	HealthURL           string
	LastCheckTime       time.Time
	LastAlertTime       time.Time
	ConsecutiveFailures int
	IsHealthy           bool
}

// GetServiceStates returns the current state of all services
func (kas *KeepAliveService) GetServiceStates() map[string]ServiceStateSnapshot {
	kas.mu.RLock()
	defer kas.mu.RUnlock()

	states := make(map[string]ServiceStateSnapshot)
	for name, svc := range kas.services {
		svc.mu.RLock()
		states[name] = ServiceStateSnapshot{
			Name:                svc.Name,
			HealthURL:           svc.HealthURL,
			LastCheckTime:       svc.LastCheckTime,
			LastAlertTime:       svc.LastAlertTime,
			ConsecutiveFailures: svc.ConsecutiveFailures,
			IsHealthy:           svc.IsHealthy,
		}
		svc.mu.RUnlock()
	}
	return states
}

// logServiceStates logs the current state of all services
func (kas *KeepAliveService) logServiceStates(checkType string) {
	states := kas.GetServiceStates()
	for name, state := range states {
		if state.IsHealthy {
			kas.logger.Info("service health check passed",
				"check_type", checkType,
				"service", name,
				"url", state.HealthURL)
		} else {
			kas.logger.Warn("service health check failed",
				"check_type", checkType,
				"service", name,
				"url", state.HealthURL,
				"consecutive_failures", state.ConsecutiveFailures)
		}
	}
}
