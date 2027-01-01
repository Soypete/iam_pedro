package keepalive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/logging"
)

// mockAlerter implements the Alerter interface for testing
type mockAlerter struct {
	mu     sync.Mutex
	alerts []string
}

func (m *mockAlerter) SendAlert(ctx context.Context, serviceName string, message string) error {
	m.mu.Lock()
	m.alerts = append(m.alerts, message)
	m.mu.Unlock()
	return nil
}

// snapshot returns a copy of the alerts sent so far.
func (m *mockAlerter) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.alerts...)
}

func TestKeepAliveService_HealthyService(t *testing.T) {
	// Create a test HTTP server that returns 200 OK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	alerter := &mockAlerter{}
	logger := logging.NewLogger("error", nil)

	services := []ServiceConfig{
		{Name: "Test Service", HealthURL: server.URL},
	}

	kas := NewKeepAliveService(services, 100*time.Millisecond, 1*time.Second, alerter, logger)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Run one check cycle
	kas.checkAllServices(ctx)

	// Verify service is healthy
	states := kas.GetServiceStates()
	if len(states) != 1 {
		t.Fatalf("expected 1 service, got %d", len(states))
	}

	state := states["Test Service"]
	if !state.IsHealthy {
		t.Error("expected service to be healthy")
	}
	if state.ConsecutiveFailures != 0 {
		t.Errorf("expected 0 consecutive failures, got %d", state.ConsecutiveFailures)
	}
	if len(alerter.snapshot()) != 0 {
		t.Errorf("expected no alerts, got %d", len(alerter.snapshot()))
	}
}

func TestKeepAliveService_FailingService(t *testing.T) {
	// Create a test HTTP server that returns 500
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	alerter := &mockAlerter{}
	logger := logging.NewLogger("error", nil)

	services := []ServiceConfig{
		{Name: "Failing Service", HealthURL: server.URL},
	}

	kas := NewKeepAliveService(services, 100*time.Millisecond, 1*time.Second, alerter, logger)
	ctx := context.Background()

	// Run check 3 times to trigger alert
	for i := 0; i < 3; i++ {
		kas.checkAllServices(ctx)
	}

	// Wait for goroutine alerts to complete
	time.Sleep(100 * time.Millisecond)

	// Verify service is unhealthy
	states := kas.GetServiceStates()
	state := states["Failing Service"]
	if state.IsHealthy {
		t.Error("expected service to be unhealthy")
	}
	if state.ConsecutiveFailures != 3 {
		t.Errorf("expected 3 consecutive failures, got %d", state.ConsecutiveFailures)
	}

	// Should have sent one alert after 3 failures
	if len(alerter.snapshot()) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerter.snapshot()))
	}
	if alerter.snapshot()[0] != "Service Failing Service is offline after 3 failed health checks" {
		t.Errorf("unexpected alert message: %s", alerter.snapshot()[0])
	}
}

func TestKeepAliveService_ServiceRecovery(t *testing.T) {
	checkCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Each performHealthCheck has maxRetries=3, so each checkAllServices
		// will result in up to 3 requests. We want 3 check cycles to fail,
		// then the 4th to succeed.
		checkCount++
		if checkCount <= 9 { // 3 failed check cycles * 3 retries = 9 failed requests
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	alerter := &mockAlerter{}
	logger := logging.NewLogger("error", nil)

	services := []ServiceConfig{
		{Name: "Recovery Service", HealthURL: server.URL},
	}

	kas := NewKeepAliveService(services, 100*time.Millisecond, 1*time.Second, alerter, logger)
	ctx := context.Background()

	// Fail 3 times
	for i := 0; i < 3; i++ {
		kas.checkAllServices(ctx)
		time.Sleep(10 * time.Millisecond) // Small delay between checks
	}

	// Wait for failure alert goroutine
	time.Sleep(100 * time.Millisecond)

	// Then recover
	kas.checkAllServices(ctx)

	// Wait for recovery alert goroutine
	time.Sleep(100 * time.Millisecond)

	// Should have 2 alerts: failure and recovery
	if len(alerter.snapshot()) != 2 {
		t.Fatalf("expected 2 alerts (failure + recovery), got %d: %v", len(alerter.snapshot()), alerter.snapshot())
	}

	states := kas.GetServiceStates()
	state := states["Recovery Service"]
	if !state.IsHealthy {
		t.Error("expected service to be healthy after recovery")
	}
	if state.ConsecutiveFailures != 0 {
		t.Errorf("expected 0 consecutive failures after recovery, got %d", state.ConsecutiveFailures)
	}
}

// newAuthTestServer serves a healthy /healthz, an auth health endpoint and a
// sign-in link endpoint. linkStatus/linkDelay control the link endpoint.
func newAuthTestServer(t *testing.T, health AuthHealthResponse, linkURL string, linkStatus int, linkDelay time.Duration) (*httptest.Server, *int32) {
	t.Helper()
	var linkCalls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/healthz/auth", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(health)
	})
	mux.HandleFunc("/auth/signin-link", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&linkCalls, 1)
		if linkDelay > 0 {
			time.Sleep(linkDelay)
		}
		if linkStatus != http.StatusOK {
			w.WriteHeader(linkStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"oauth_url": linkURL})
	})
	return httptest.NewServer(mux), &linkCalls
}

func linkCallCount(calls *int32) int32 { return atomic.LoadInt32(calls) }

func newAuthTestService(t *testing.T, serverURL string) (*KeepAliveService, *ServiceState, *mockAlerter) {
	t.Helper()
	alerter := &mockAlerter{}
	logger := logging.NewLogger("error", nil)
	kas := NewKeepAliveService([]ServiceConfig{
		{Name: "twitch", HealthURL: serverURL + "/healthz", AuthHealthURL: serverURL + "/healthz/auth"},
	}, 100*time.Millisecond, time.Hour, alerter, logger)
	return kas, kas.services["twitch"], alerter
}

const validSignInLink = "https://id.twitch.tv/oauth2/authorize?client_id=abc&state=xyz"

func TestCheckAuthHealth_ExpiredAlertIncludesLink(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-13 * time.Hour),
		ExpirationTime:   time.Now().Add(-time.Hour),
		IsExpired:        true,
		HoursUntilExpiry: -1,
	}
	server, linkCalls := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerter.snapshot()))
	}
	if !strings.Contains(alerter.snapshot()[0], validSignInLink) {
		t.Errorf("expected the expired alert to include the sign-in link, got %q", alerter.snapshot()[0])
	}
	if got := linkCallCount(linkCalls); got != 1 {
		t.Errorf("expected 1 sign-in link request, got %d", got)
	}
}

func TestCheckAuthHealth_ExpiringSoonAlertIncludesLink(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-11 * time.Hour),
		ExpirationTime:   time.Now().Add(time.Hour),
		IsExpired:        false,
		HoursUntilExpiry: 1,
	}
	server, linkCalls := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerter.snapshot()))
	}
	if !strings.Contains(alerter.snapshot()[0], validSignInLink) {
		t.Errorf("expected the expiring-soon alert to include the sign-in link, got %q", alerter.snapshot()[0])
	}
	if got := linkCallCount(linkCalls); got != 1 {
		t.Errorf("expected 1 sign-in link request, got %d", got)
	}
}

func TestCheckAuthHealth_NoWarningWhenTokenFresh(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-time.Hour),
		ExpirationTime:   time.Now().Add(4 * time.Hour),
		IsExpired:        false,
		HoursUntilExpiry: 4,
	}
	server, linkCalls := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 0 {
		t.Fatalf("expected no alert for a token with 4 hours left, got %d", len(alerter.snapshot()))
	}
	if got := linkCallCount(linkCalls); got != 0 {
		t.Errorf("expected no sign-in link request, got %d", got)
	}
}

func TestCheckAuthHealth_WarningWhenUnderAnHour(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-time.Hour),
		ExpirationTime:   time.Now().Add(30 * time.Minute),
		IsExpired:        false,
		HoursUntilExpiry: 0.5,
	}
	server, linkCalls := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 1 {
		t.Fatalf("expected 1 warning for a token with 30 minutes left, got %d", len(alerter.snapshot()))
	}
	if !strings.Contains(alerter.snapshot()[0], "will expire in 30 minutes") {
		t.Errorf("expected the warning to show minutes, got %q", alerter.snapshot()[0])
	}
	if !strings.Contains(alerter.snapshot()[0], "It was not renewed automatically. Someone needs to sign in again.") {
		t.Errorf("expected the warning to say it was not renewed automatically, got %q", alerter.snapshot()[0])
	}
	if strings.Contains(alerter.snapshot()[0], "Please refresh the token.") {
		t.Errorf("expected the old refresh instruction to be gone, got %q", alerter.snapshot()[0])
	}
	if got := linkCallCount(linkCalls); got != 1 {
		t.Errorf("expected 1 sign-in link request, got %d", got)
	}
}

func TestCheckAuthHealth_UnknownExpiryNoAlert(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now(),
		IsExpired:        false,
		HoursUntilExpiry: 0,
	}
	server, linkCalls := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 0 {
		t.Fatalf("expected no alert for an unknown expiry, got %d", len(alerter.snapshot()))
	}
	if got := linkCallCount(linkCalls); got != 0 {
		t.Errorf("expected no sign-in link request, got %d", got)
	}
}

func TestCheckAuthHealth_LinkEndpointErrorSendsAlertWithoutLink(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-13 * time.Hour),
		ExpirationTime:   time.Now().Add(-time.Hour),
		IsExpired:        true,
		HoursUntilExpiry: -1,
	}
	server, _ := newAuthTestServer(t, health, validSignInLink, http.StatusInternalServerError, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerter.snapshot()))
	}
	want := fmt.Sprintf("⚠️ Auth token for %s has EXPIRED! Last refreshed: %s. It was not renewed automatically. Someone needs to sign in again.",
		"twitch", health.LastRefreshTime.Format(time.RFC3339))
	if alerter.snapshot()[0] != want {
		t.Errorf("expected the alert without a link to read exactly %q, got %q", want, alerter.snapshot()[0])
	}
}

func TestCheckAuthHealth_LinkEndpointTimeoutSendsAlertWithoutLink(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-13 * time.Hour),
		ExpirationTime:   time.Now().Add(-time.Hour),
		IsExpired:        true,
		HoursUntilExpiry: -1,
	}
	server, _ := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 500*time.Millisecond)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)
	kas.signinLinkClient = &http.Client{Timeout: 50 * time.Millisecond}

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerter.snapshot()))
	}
	if strings.Contains(alerter.snapshot()[0], "id.twitch.tv") {
		t.Errorf("expected no link after a timeout, got %q", alerter.snapshot()[0])
	}
}

func TestCheckAuthHealth_WrongHostLinkRejected(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-13 * time.Hour),
		ExpirationTime:   time.Now().Add(-time.Hour),
		IsExpired:        true,
		HoursUntilExpiry: -1,
	}
	for name, link := range map[string]string{
		"https on the wrong host": "https://evil.example.com/oauth2/authorize?state=xyz",
		"http on id.twitch.tv":    "http://id.twitch.tv/oauth2/authorize?state=xyz",
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newAuthTestServer(t, health, link, http.StatusOK, 0)
			defer server.Close()
			kas, state, alerter := newAuthTestService(t, server.URL)

			kas.checkAuthHealth(context.Background(), state)
			time.Sleep(100 * time.Millisecond)

			if len(alerter.snapshot()) != 1 {
				t.Fatalf("expected 1 alert, got %d", len(alerter.snapshot()))
			}
			if strings.Contains(alerter.snapshot()[0], link) {
				t.Errorf("expected the rejected link %q not to appear in the alert, got %q", link, alerter.snapshot()[0])
			}
		})
	}
}

func TestCheckAuthHealth_NoLinkFetchWhenNoAlert(t *testing.T) {
	health := AuthHealthResponse{
		HasToken:         true,
		LastRefreshTime:  time.Now().Add(-13 * time.Hour),
		ExpirationTime:   time.Now().Add(-time.Hour),
		IsExpired:        true,
		HoursUntilExpiry: -1,
	}
	server, linkCalls := newAuthTestServer(t, health, validSignInLink, http.StatusOK, 0)
	defer server.Close()
	kas, state, alerter := newAuthTestService(t, server.URL)

	state.mu.Lock()
	state.LastAuthAlertTime = time.Now()
	state.mu.Unlock()

	kas.checkAuthHealth(context.Background(), state)
	time.Sleep(100 * time.Millisecond)

	if len(alerter.snapshot()) != 0 {
		t.Fatalf("expected no alert, got %d", len(alerter.snapshot()))
	}
	if got := linkCallCount(linkCalls); got != 0 {
		t.Errorf("expected no sign-in link request when no alert is sent, got %d", got)
	}
}

func TestSignInLinkURL(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{
			name: "keeps scheme and host, uses the fixed path",
			in:   "http://pedro-twitch:6060/healthz/auth",
			want: "http://pedro-twitch:6060/auth/signin-link",
		},
		{
			name: "https scheme",
			in:   "https://pedro-twitch:6060/healthz/auth",
			want: "https://pedro-twitch:6060/auth/signin-link",
		},
		{
			name: "drops the query",
			in:   "http://pedro-twitch:6060/healthz/auth?probe=1",
			want: "http://pedro-twitch:6060/auth/signin-link",
		},
		{
			name:    "no scheme or host",
			in:      "not-a-url",
			wantErr: true,
		},
		{
			name:    "empty",
			in:      "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := signinLinkURL(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("signinLinkURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
