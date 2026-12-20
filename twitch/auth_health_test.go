package twitchirc

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/logging"
	"golang.org/x/oauth2"
)

func TestGetAuthHealth(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name             string
		token            *oauth2.Token
		tokenRefreshTime time.Time
		wantHasToken     bool
		wantIsExpired    bool
		wantExpiry       time.Time
		wantHours        float64 // checked with a 0.05 h tolerance
	}{
		{
			name: "token expiring in 4 hours is not expired",
			token: &oauth2.Token{
				AccessToken: "test-token",
				Expiry:      now.Add(4 * time.Hour),
			},
			tokenRefreshTime: now.Add(-time.Hour),
			wantHasToken:     true,
			wantIsExpired:    false,
			wantExpiry:       now.Add(4 * time.Hour),
			wantHours:        4,
		},
		{
			name: "token with 30 minutes left is not expired",
			token: &oauth2.Token{
				AccessToken: "test-token",
				Expiry:      now.Add(30 * time.Minute),
			},
			tokenRefreshTime: now.Add(-time.Hour),
			wantHasToken:     true,
			wantIsExpired:    false,
			wantExpiry:       now.Add(30 * time.Minute),
			wantHours:        0.5,
		},
		{
			name: "token past its expiry is expired",
			token: &oauth2.Token{
				AccessToken: "test-token",
				Expiry:      now.Add(-time.Hour),
			},
			tokenRefreshTime: now.Add(-13 * time.Hour),
			wantHasToken:     true,
			wantIsExpired:    true,
			wantExpiry:       now.Add(-time.Hour),
			wantHours:        -1,
		},
		{
			name: "token with unknown expiry is not expired and has no hours",
			token: &oauth2.Token{
				AccessToken: "test-token",
			},
			tokenRefreshTime: now,
			wantHasToken:     true,
			wantIsExpired:    false,
			wantExpiry:       time.Time{},
			wantHours:        0,
		},
		{
			name:             "no token is expired",
			token:            nil,
			tokenRefreshTime: time.Time{},
			wantHasToken:     false,
			wantIsExpired:    true,
			wantExpiry:       time.Time{},
			wantHours:        0,
		},
		{
			name: "empty token is not expired",
			token: &oauth2.Token{
				AccessToken: "",
			},
			tokenRefreshTime: now,
			wantHasToken:     false,
			wantIsExpired:    false,
			wantExpiry:       time.Time{},
			wantHours:        0,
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

			if !health.ExpirationTime.Equal(tt.wantExpiry) {
				t.Errorf("ExpirationTime = %v, want %v", health.ExpirationTime, tt.wantExpiry)
			}

			if tt.wantHours >= 0 && math.Abs(health.HoursUntilExpiry-tt.wantHours) > 0.05 {
				t.Errorf("HoursUntilExpiry = %v, want ~%v", health.HoursUntilExpiry, tt.wantHours)
			}
		})
	}
}

func TestGetAuthHealth_LoginRejectedToken(t *testing.T) {
	now := time.Now()
	logger := logging.NewLogger(logging.LogLevel("error"), nil)

	t.Run("a token rejected by IRC login is expired", func(t *testing.T) {
		irc := &IRC{
			tok:                &oauth2.Token{AccessToken: "rejected-token"},
			loginRejectedToken: "rejected-token",
			logger:             logger,
		}
		if !irc.GetAuthHealth().IsExpired {
			t.Error("expected a login-rejected token to be reported expired")
		}
	})

	t.Run("a login-rejected token with a future expiry is still expired", func(t *testing.T) {
		irc := &IRC{
			tok: &oauth2.Token{
				AccessToken: "rejected-token",
				Expiry:      now.Add(2 * time.Hour),
			},
			loginRejectedToken: "rejected-token",
			logger:             logger,
		}
		if !irc.GetAuthHealth().IsExpired {
			t.Error("expected a login-rejected token to be reported expired despite a future expiry")
		}
	})

	t.Run("replacing the token clears the expired flag", func(t *testing.T) {
		irc := &IRC{
			tok:                &oauth2.Token{AccessToken: "rejected-token"},
			loginRejectedToken: "rejected-token",
			logger:             logger,
		}
		if !irc.GetAuthHealth().IsExpired {
			t.Fatal("expected the login-rejected token to be reported expired")
		}
		irc.tok = &oauth2.Token{AccessToken: "new-token", Expiry: now.Add(4 * time.Hour)}
		if health := irc.GetAuthHealth(); health.IsExpired {
			t.Error("expected the replaced token to be reported not expired")
		}
	})

	t.Run("a token whose refresh was rejected is not expired", func(t *testing.T) {
		// A rejected refresh does not set loginRejectedToken, so a token
		// with a future expiry stays healthy.
		irc := &IRC{
			tok: &oauth2.Token{
				AccessToken: "test-token",
				Expiry:      now.Add(2 * time.Hour),
			},
			logger: logger,
		}
		if health := irc.GetAuthHealth(); health.IsExpired {
			t.Error("expected a token with a future expiry to be reported not expired")
		}
	})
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
				Expiry:      time.Now().Add(2 * time.Hour),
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
				Expiry:      time.Now().Add(-time.Hour),
			},
			tokenRefreshTime:   time.Now().Add(-13 * time.Hour),
			wantStatus:         http.StatusOK,
			wantHasToken:       true,
			wantIsExpired:      true,
			checkHoursUntilExp: false,
		},
		{
			name:   "GET request with unknown expiry is not expired",
			method: http.MethodGet,
			token: &oauth2.Token{
				AccessToken: "test-token",
			},
			tokenRefreshTime:   time.Now(),
			wantStatus:         http.StatusOK,
			wantHasToken:       true,
			wantIsExpired:      false,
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
			Expiry:      time.Now().Add(4 * time.Hour),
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
		handler(w, httptest.NewRequest(http.MethodGet, "/auth/signin-link", nil))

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
		handler(w, httptest.NewRequest(http.MethodPost, "/auth/signin-link", nil))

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
		handler(w, httptest.NewRequest(http.MethodPost, "/auth/signin-link", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("first POST status = %d, want %d", w.Code, http.StatusOK)
		}

		w = httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/auth/signin-link", nil))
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
		handler(w, httptest.NewRequest(http.MethodPost, "/auth/signin-link", nil))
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
