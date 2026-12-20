package twitchirc

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// AuthHealthResponse represents the JSON response for the auth health check endpoint
type AuthHealthResponse struct {
	HasToken         bool      `json:"has_token"`
	LastRefreshTime  time.Time `json:"last_refresh_time"`
	ExpirationTime   time.Time `json:"expiration_time"`
	IsExpired        bool      `json:"is_expired"`
	HoursUntilExpiry float64   `json:"hours_until_expiry"`
}

// GetAuthHealth returns the current auth token health status. The expiry is
// the token's real expiry. A token with an unknown (zero) expiry reports
// is_expired: false and hours_until_expiry: 0 so that no expiry alert fires,
// unless the token was rejected by an IRC login: a token that IRC login
// rejected is reported is_expired: true even before its (possibly unknown)
// expiry. That flag clears by itself once irc.tok changes. Neither the
// connected token nor the login-rejected token is ever logged.
func (irc *IRC) GetAuthHealth() AuthHealthResponse {
	irc.authMu.RLock()
	tok := irc.tok
	refreshTime := irc.tokenRefreshTime
	rejectedToken := irc.loginRejectedToken
	irc.authMu.RUnlock()

	hasToken := tok != nil && tok.AccessToken != ""

	var expirationTime time.Time
	var hoursUntilExpiry float64
	var isExpired bool
	switch {
	case tok == nil:
		isExpired = true
	case hasToken && !tok.Expiry.IsZero():
		expirationTime = tok.Expiry
		hoursUntilExpiry = time.Until(expirationTime).Hours()
		isExpired = time.Now().After(expirationTime)
	}
	if !isExpired && hasToken && rejectedToken != "" && tok.AccessToken == rejectedToken {
		isExpired = true
	}

	return AuthHealthResponse{
		HasToken:         hasToken,
		LastRefreshTime:  refreshTime,
		ExpirationTime:   expirationTime,
		IsExpired:        isExpired,
		HoursUntilExpiry: hoursUntilExpiry,
	}
}

// SignInLinkResponse is the JSON response for the sign-in link endpoint.
type SignInLinkResponse struct {
	OAuthURL string `json:"oauth_url"`
}

const signinLinkRateLimit = time.Minute

// SignInLinkHandler returns an HTTP handler for the sign-in link endpoint.
// It accepts only POST, allows at most one successful request per minute,
// and returns the pending sign-in URL, starting a sign-in if none is pending.
func (irc *IRC) SignInLinkHandler() http.HandlerFunc {
	var mu sync.Mutex
	var lastSuccess time.Time
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		mu.Lock()
		now := time.Now()
		if !lastSuccess.IsZero() && now.Sub(lastSuccess) < signinLinkRateLimit {
			retryAfter := int(time.Until(lastSuccess.Add(signinLinkRateLimit)).Seconds()) + 1
			mu.Unlock()
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
			return
		}
		authURL, err := irc.SignInLink()
		if err != nil {
			mu.Unlock()
			irc.logger.Error("failed to start twitch sign-in", "error", err.Error())
			http.Error(w, "Failed to start sign-in", http.StatusInternalServerError)
			return
		}
		lastSuccess = now
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(SignInLinkResponse{OAuthURL: authURL}); err != nil {
			irc.logger.Error("failed to encode sign-in link response", "error", err.Error())
		}
	}
}

// AuthHealthHandler returns an HTTP handler for the auth health check endpoint
func (irc *IRC) AuthHealthHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		health := irc.GetAuthHealth()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		if err := json.NewEncoder(w).Encode(health); err != nil {
			irc.logger.Error("failed to encode auth health response", "error", err.Error())
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
	}
}
