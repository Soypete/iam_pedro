package twitchirc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/logging"
	"golang.org/x/oauth2"
)

func TestGetAuthHealth(t *testing.T) {
	tests := []struct {
		name             string
		token            *oauth2.Token
		tokenRefreshTime time.Time
		wantHasToken     bool
		wantIsExpired    bool
	}{
		{
			name: "valid token not expired",
			token: &oauth2.Token{
				AccessToken: "test-token",
			},
			tokenRefreshTime: time.Now().Add(-6 * time.Hour), // 6 hours ago
			wantHasToken:     true,
			wantIsExpired:    false,
		},
		{
			name: "token expired",
			token: &oauth2.Token{
				AccessToken: "test-token",
			},
			tokenRefreshTime: time.Now().Add(-13 * time.Hour), // 13 hours ago
			wantHasToken:     true,
			wantIsExpired:    true,
		},
		{
			name:             "no token",
			token:            nil,
			tokenRefreshTime: time.Time{},
			wantHasToken:     false,
			wantIsExpired:    true,
		},
		{
			name: "empty token",
			token: &oauth2.Token{
				AccessToken: "",
			},
			tokenRefreshTime: time.Now(),
			wantHasToken:     false,
			wantIsExpired:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := logging.NewLogger(logging.LogLevel("error"), nil)
			irc := &IRC{
				tok:              tt.token,
				tokenRefreshTime: tt.tokenRefreshTime,
				logger:           logger,
			}

			health := irc.GetAuthHealth()

			if health.HasToken != tt.wantHasToken {
				t.Errorf("HasToken = %v, want %v", health.HasToken, tt.wantHasToken)
			}

			if health.IsExpired != tt.wantIsExpired {
				t.Errorf("IsExpired = %v, want %v", health.IsExpired, tt.wantIsExpired)
			}

			// Verify expiration time is correctly calculated
			expectedExpiry := tt.tokenRefreshTime.Add(tokenExpiryDuration)
			if !health.ExpirationTime.Equal(expectedExpiry) {
				t.Errorf("ExpirationTime = %v, want %v", health.ExpirationTime, expectedExpiry)
			}
		})
	}
}

func TestAuthHealthHandler(t *testing.T) {
	tests := []struct {
		name               string
		method             string
		token              *oauth2.Token
		tokenRefreshTime   time.Time
		wantStatus         int
		wantHasToken       bool
		wantIsExpired      bool
		checkHoursUntilExp bool
	}{
		{
			name:   "GET request with valid token",
			method: http.MethodGet,
			token: &oauth2.Token{
				AccessToken: "test-token",
			},
			tokenRefreshTime:   time.Now().Add(-2 * time.Hour),
			wantStatus:         http.StatusOK,
			wantHasToken:       true,
			wantIsExpired:      false,
			checkHoursUntilExp: true,
		},
		{
			name:   "GET request with expired token",
			method: http.MethodGet,
			token: &oauth2.Token{
				AccessToken: "test-token",
			},
			tokenRefreshTime:   time.Now().Add(-13 * time.Hour),
			wantStatus:         http.StatusOK,
			wantHasToken:       true,
			wantIsExpired:      true,
			checkHoursUntilExp: false,
		},
		{
			name:             "POST request should fail",
			method:           http.MethodPost,
			token:            &oauth2.Token{AccessToken: "test-token"},
			tokenRefreshTime: time.Now(),
			wantStatus:       http.StatusMethodNotAllowed,
		},
		{
			name:             "PUT request should fail",
			method:           http.MethodPut,
			token:            &oauth2.Token{AccessToken: "test-token"},
			tokenRefreshTime: time.Now(),
			wantStatus:       http.StatusMethodNotAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := logging.NewLogger(logging.LogLevel("error"), nil)
			irc := &IRC{
				tok:              tt.token,
				tokenRefreshTime: tt.tokenRefreshTime,
				logger:           logger,
			}

			req := httptest.NewRequest(tt.method, "/healthz/auth", nil)
			w := httptest.NewRecorder()

			handler := irc.AuthHealthHandler()
			handler(w, req)

			resp := w.Result()
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != tt.wantStatus {
				t.Errorf("Status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}

			// Only check JSON response for successful GET requests
			if tt.method == http.MethodGet && tt.wantStatus == http.StatusOK {
				var health AuthHealthResponse
				if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
					t.Fatalf("Failed to decode response: %v", err)
				}

				if health.HasToken != tt.wantHasToken {
					t.Errorf("HasToken = %v, want %v", health.HasToken, tt.wantHasToken)
				}

				if health.IsExpired != tt.wantIsExpired {
					t.Errorf("IsExpired = %v, want %v", health.IsExpired, tt.wantIsExpired)
				}

				if tt.checkHoursUntilExp && health.HoursUntilExpiry <= 0 {
					t.Errorf("HoursUntilExpiry should be positive, got %f", health.HoursUntilExpiry)
				}

				// Verify content type
				contentType := resp.Header.Get("Content-Type")
				if contentType != "application/json" {
					t.Errorf("Content-Type = %s, want application/json", contentType)
				}
			}
		})
	}
}

func TestAuthHealthResponse200Status(t *testing.T) {
	logger := logging.NewLogger(logging.LogLevel("error"), nil)
	irc := &IRC{
		tok: &oauth2.Token{
			AccessToken: "valid-token",
		},
		tokenRefreshTime: time.Now(),
		logger:           logger,
	}

	req := httptest.NewRequest(http.MethodGet, "/healthz/auth", nil)
	w := httptest.NewRecorder()

	handler := irc.AuthHealthHandler()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", w.Code)
	}

	var response AuthHealthResponse
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	// Verify the payload structure
	if !response.HasToken {
		t.Error("Expected HasToken to be true")
	}

	if response.LastRefreshTime.IsZero() {
		t.Error("LastRefreshTime should not be zero")
	}

	if response.ExpirationTime.IsZero() {
		t.Error("ExpirationTime should not be zero")
	}
}

func TestSignInLinkHandler(t *testing.T) {
	newTestIRC := func(t *testing.T) *IRC {
		t.Helper()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		return &IRC{logger: logger, oauthConf: newTestOAuthConf("https://example.invalid/token")}
	}

	t.Run("GET is refused with an Allow header", func(t *testing.T) {
		irc := newTestIRC(t)
		handler := irc.SignInLinkHandler()

		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, "/healthz/auth/signin-link", nil))

		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
		}
		if allow := w.Header().Get("Allow"); allow != http.MethodPost {
			t.Errorf("Allow = %q, want %q", allow, http.MethodPost)
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
	})

	t.Run("POST returns the sign-in URL", func(t *testing.T) {
		irc := newTestIRC(t)
		handler := irc.SignInLinkHandler()

		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/healthz/auth/signin-link", nil))

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		var resp SignInLinkResponse
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if resp.OAuthURL == "" {
			t.Error("expected a non-empty oauth_url")
		}
	})

	t.Run("second POST within a minute is rate limited", func(t *testing.T) {
		irc := newTestIRC(t)
		handler := irc.SignInLinkHandler()

		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/healthz/auth/signin-link", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("first POST status = %d, want %d", w.Code, http.StatusOK)
		}

		w = httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/healthz/auth/signin-link", nil))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("second POST status = %d, want %d", w.Code, http.StatusTooManyRequests)
		}
		if ra := w.Header().Get("Retry-After"); ra == "" {
			t.Error("expected a Retry-After header on rate limit")
		}
	})

	t.Run("same URL while pending", func(t *testing.T) {
		irc := newTestIRC(t)
		handler := irc.SignInLinkHandler()

		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/healthz/auth/signin-link", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		var resp SignInLinkResponse
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}

		direct, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		if direct != resp.OAuthURL {
			t.Error("expected the same URL while a sign-in is pending")
		}
	})
}

func TestAuthHealthResponseFailure(t *testing.T) {
	logger := logging.NewLogger(logging.LogLevel("error"), nil)
	irc := &IRC{
		tok:              nil, // No token
		tokenRefreshTime: time.Time{},
		logger:           logger,
	}

	req := httptest.NewRequest(http.MethodGet, "/healthz/auth", nil)
	w := httptest.NewRecorder()

	handler := irc.AuthHealthHandler()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status 200 even with no token, got %d", w.Code)
	}

	var response AuthHealthResponse
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if response.HasToken {
		t.Error("Expected HasToken to be false when no token present")
	}

	if response.IsExpired != true {
		t.Error("Expected IsExpired to be true when no token present")
	}
}
