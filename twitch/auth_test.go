package twitchirc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Soypete/twitch-llm-bot/logging"
	"golang.org/x/oauth2"
)

func TestGenerateStateString(t *testing.T) {
	t.Run("generates non-empty state string", func(t *testing.T) {
		state, err := generateStateString()
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if len(state) == 0 {
			t.Error("expected non-empty state string")
		}
	})

	t.Run("generates unique state strings", func(t *testing.T) {
		state1, _ := generateStateString()
		state2, _ := generateStateString()
		if state1 == state2 {
			t.Error("expected unique state strings")
		}
	})

	t.Run("state string is base64 encoded", func(t *testing.T) {
		state, _ := generateStateString()
		for _, c := range state {
			isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '='
			if !isValid {
				t.Errorf("unexpected character %c in base64 string", c)
			}
		}
	})
}

func TestIRCStruct(t *testing.T) {
	t.Run("IRC has required fields", func(t *testing.T) {
		irc := &IRC{}
		_ = irc.logger
		_ = irc.asyncResponseCh
		_ = irc.tok
		_ = irc.oauthConf
	})
}

// newTestOAuthConf builds an OAuth config whose token endpoint is a test server.
func newTestOAuthConf(tokenURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     "test-client",
		ClientSecret: "test-secret",
		RedirectURL:  "https://localhost:3000/oauth/redirect",
		Endpoint: oauth2.Endpoint{
			AuthURL:  "https://id.twitch.tv/oauth2/authorize",
			TokenURL: tokenURL,
		},
	}
}

// newTokenServer returns a test server that answers token exchange requests.
func newTokenServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "new-access-token",
				"refresh_token": "new-refresh-token",
				"token_type":    "bearer",
				"expires_in":    57600,
			})
			return
		}
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
}

// newCountingTokenServer returns a test token server plus a counter of the
// exchange requests it received.
func newCountingTokenServer(t *testing.T, status int) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "new-access-token",
				"refresh_token": "new-refresh-token",
				"token_type":    "bearer",
				"expires_in":    57600,
			})
			return
		}
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	return server, &calls
}

// stateFromURL extracts the OAuth state parameter from an authorize URL.
func stateFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("failed to parse authorize URL: %v", err)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatal("authorize URL has no state parameter")
	}
	return state
}

func TestSignInLink(t *testing.T) {
	t.Run("returns same URL while pending", func(t *testing.T) {
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf("https://example.invalid/token")}

		url1, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		if url1 == "" {
			t.Fatal("expected non-empty sign-in URL")
		}

		url2, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink (second call): %v", err)
		}
		if url1 != url2 {
			t.Error("expected the same URL while a sign-in is pending")
		}

		irc.authMu.RLock()
		state := irc.oauthState
		irc.authMu.RUnlock()
		if state == "" {
			t.Error("expected the OAuth state to be stored")
		}
		if !strings.Contains(url1, "state="+url.QueryEscape(state)) {
			t.Error("expected the URL to carry the stored state")
		}
	})

	t.Run("starts a new sign-in after the previous one completed", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		url1, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state1 := stateFromURL(t, url1)
		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state1)+"&code=test-code", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("callback status = %d, want %d", w.Code, http.StatusOK)
		}

		url2, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink after completion: %v", err)
		}
		if url2 == url1 {
			t.Error("expected a new URL after the previous sign-in completed")
		}
	})
}

func TestParseAuthCode(t *testing.T) {
	t.Run("correct state stores the token", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)

		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		irc.authMu.RLock()
		pending := irc.pendingSignin
		refreshTime := irc.tokenRefreshTime
		irc.authMu.RUnlock()
		if pending != nil {
			t.Error("expected the pending sign-in to be cleared")
		}
		if refreshTime.IsZero() {
			t.Error("expected the token refresh time to be set")
		}
	})

	t.Run("wrong state is refused and leaves the pending sign-in alone", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		if _, err := irc.SignInLink(); err != nil {
			t.Fatalf("SignInLink: %v", err)
		}

		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state=not-the-state&code=test-code", nil))

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
		irc.authMu.RLock()
		pending := irc.pendingSignin
		tok := irc.tok
		irc.authMu.RUnlock()
		if pending == nil {
			t.Error("expected the pending sign-in to be left alone")
		}
		if tok != nil {
			t.Error("expected no token to be stored")
		}
	})

	t.Run("reused state is refused", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)
		cbReq := httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil)

		w := httptest.NewRecorder()
		irc.parseAuthCode(w, cbReq)
		if w.Code != http.StatusOK {
			t.Fatalf("first callback status = %d, want %d", w.Code, http.StatusOK)
		}

		w = httptest.NewRecorder()
		irc.parseAuthCode(w, cbReq)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("replayed callback status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("failed exchange is reported to the waiter", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusBadRequest)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)

		irc.authMu.RLock()
		pending := irc.pendingSignin
		irc.authMu.RUnlock()
		if pending == nil {
			t.Fatal("expected a pending sign-in")
		}

		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusInternalServerError)
		}

		select {
		case <-pending.done:
		case <-time.After(2 * time.Second):
			t.Fatal("pending sign-in was not signaled")
		}
		irc.authMu.RLock()
		signErr := pending.err
		tok := irc.tok
		stillPending := irc.pendingSignin
		irc.authMu.RUnlock()
		if signErr == nil {
			t.Error("expected the exchange failure to be reported")
		}
		if tok != nil {
			t.Error("expected no token to be stored after a failed exchange")
		}
		if stillPending != nil {
			t.Error("expected the pending sign-in to be cleared after a failed exchange")
		}
	})

	t.Run("cancel callback leaves the sign-in pending for a retry", func(t *testing.T) {
		tokenServer, calls := newCountingTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)

		irc.authMu.RLock()
		pending := irc.pendingSignin
		irc.authMu.RUnlock()
		if pending == nil {
			t.Fatal("expected a pending sign-in")
		}

		// Cancel: valid state, error=access_denied, no code.
		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&error=access_denied", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("cancel callback status = %d, want %d", w.Code, http.StatusBadRequest)
		}
		if !strings.Contains(w.Body.String(), "Sign-in was not completed") {
			t.Errorf("body = %q, want the not-completed message", w.Body.String())
		}
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("exchanges = %d, want 0", c)
		}
		select {
		case <-pending.done:
			t.Fatal("pending sign-in was completed by the cancel callback")
		case <-time.After(50 * time.Millisecond):
		}
		url2, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink after cancel: %v", err)
		}
		if url2 != authURL {
			t.Error("expected the same URL after a cancelled sign-in")
		}

		// A correct callback with the same state now succeeds.
		w = httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("retry callback status = %d, want %d", w.Code, http.StatusOK)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("exchanges = %d, want 1", c)
		}
	})
}

func TestParseAuthCodeStateHandling(t *testing.T) {
	t.Run("no state after a completed sign-in is refused", func(t *testing.T) {
		tokenServer, calls := newCountingTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)
		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("setup callback status = %d, want %d", w.Code, http.StatusOK)
		}

		w = httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?code=test-code", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("token changed: got %q, want %q", got, "new-access-token")
		}
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("exchanges = %d, want 1 (no extra exchange)", c)
		}
	})

	t.Run("no state when no sign-in was ever started is refused", func(t *testing.T) {
		tokenServer, calls := newCountingTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		w := httptest.NewRecorder()
		irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?code=test-code", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
		if got := irc.accessToken(); got != "" {
			t.Errorf("token = %q, want empty", got)
		}
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("exchanges = %d, want 0", c)
		}
	})

	t.Run("concurrent callbacks with the correct state: exactly one succeeds", func(t *testing.T) {
		tokenServer, calls := newCountingTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)

		const n = 20
		statuses := make([]int, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				w := httptest.NewRecorder()
				irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
					"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))
				statuses[i] = w.Code
			}(i)
		}
		close(start)
		wg.Wait()

		ok := 0
		for i, code := range statuses {
			switch code {
			case http.StatusOK:
				ok++
			case http.StatusBadRequest:
			default:
				t.Errorf("callback %d: status = %d, want %d or %d", i, code, http.StatusOK, http.StatusBadRequest)
			}
		}
		if ok != 1 {
			t.Errorf("successful callbacks = %d, want exactly 1", ok)
		}
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("exchanges = %d, want 1", c)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("token = %q, want %q", got, "new-access-token")
		}
	})
}

func TestCallbackServerHandler(t *testing.T) {
	tokenServer := newTokenServer(t, http.StatusOK)
	defer tokenServer.Close()
	logger := logging.NewLogger(logging.LogLevel("error"), nil)
	irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}
	handler := irc.callbackServerHandler()

	t.Run("/oauth/redirect reaches parseAuthCode", func(t *testing.T) {
		authURL, err := irc.SignInLink()
		if err != nil {
			t.Fatalf("SignInLink: %v", err)
		}
		state := stateFromURL(t, authURL)

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
	})

	for _, path := range []string{
		"/healthz",
		"/healthz/auth",
		"/auth/signin-link",
		"/metrics",
		"/debug/pprof/",
	} {
		t.Run("404 for "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusNotFound {
				t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
			}
		})
	}
}

func TestAuthTwitchInteractiveFlow(t *testing.T) {
	tokenServer := newTokenServer(t, http.StatusOK)
	defer tokenServer.Close()
	logger := logging.NewLogger(logging.LogLevel("error"), nil)
	irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}

	t.Setenv("TWITCH_TOKEN", "")
	t.Setenv("TWITCH_REFRESH_TOKEN", "")
	t.Setenv("DISCORD_SECRET", "")

	errCh := make(chan error, 1)
	go func() { errCh <- irc.AuthTwitch(context.Background()) }()

	var authURL string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		irc.authMu.RLock()
		if irc.pendingSignin != nil {
			authURL = irc.pendingSignin.authURL
		}
		irc.authMu.RUnlock()
		if authURL != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if authURL == "" {
		t.Fatal("AuthTwitch did not start a sign-in")
	}

	state := stateFromURL(t, authURL)
	w := httptest.NewRecorder()
	irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
		"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AuthTwitch did not return after the callback")
	}
	if got := irc.accessToken(); got != "new-access-token" {
		t.Errorf("accessToken = %q, want %q", got, "new-access-token")
	}
}

func TestAuthTwitchSignInFailure(t *testing.T) {
	t.Run("failed sign-in before waiting returns an error", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusBadRequest)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:    logger,
			oauthConf: newTestOAuthConf(tokenServer.URL),
			tok:       &oauth2.Token{AccessToken: "old-access-token"},
		}

		t.Setenv("TWITCH_TOKEN", "")
		t.Setenv("TWITCH_REFRESH_TOKEN", "")
		t.Setenv("DISCORD_SECRET", "")

		// The Discord post runs the failing callback synchronously, so the
		// sign-in fails before AuthTwitch starts waiting.
		irc.sendAuthURL = func(authURL string) {
			state := stateFromURL(t, authURL)
			w := httptest.NewRecorder()
			irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
				"/oauth/redirect?state="+url.QueryEscape(state)+"&code=test-code", nil))
			if w.Code != http.StatusInternalServerError {
				t.Errorf("callback status = %d, want %d", w.Code, http.StatusInternalServerError)
			}
		}

		err := irc.AuthTwitch(context.Background())
		if err == nil {
			t.Fatal("AuthTwitch returned nil after a failed sign-in, want an error")
		}
	})

	t.Run("cancelled context stops the wait and returns ctx.Err()", func(t *testing.T) {
		tokenServer := newTokenServer(t, http.StatusOK)
		defer tokenServer.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:    logger,
			oauthConf: newTestOAuthConf(tokenServer.URL),
			tok:       &oauth2.Token{AccessToken: "old-access-token"},
		}

		t.Setenv("TWITCH_TOKEN", "")
		t.Setenv("TWITCH_REFRESH_TOKEN", "")
		t.Setenv("DISCORD_SECRET", "")

		// No callback runs, so the sign-in stays pending.
		irc.sendAuthURL = func(authURL string) {}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- irc.AuthTwitch(ctx) }()

		// Wait until AuthTwitch has started the sign-in and is waiting on it.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			irc.authMu.RLock()
			pending := irc.pendingSignin
			irc.authMu.RUnlock()
			if pending != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		cancel()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("AuthTwitch returned nil after ctx cancel, want ctx.Err()")
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("AuthTwitch error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AuthTwitch did not return after ctx cancel")
		}
	})
}

// newValidateServer returns a test server that answers token validate
// requests with the given status and body, checking the Authorization header.
func newValidateServer(t *testing.T, status int, body string, delay time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "OAuth test-token" {
			t.Errorf("Authorization = %q, want %q", got, "OAuth test-token")
		}
		if r.URL.Path != "/oauth2/validate" {
			t.Errorf("path = %q, want /oauth2/validate", r.URL.Path)
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestFetchTokenExpiry(t *testing.T) {
	start := time.Now()

	t.Run("200 with expires_in sets the expiry from the start time", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"access_token":"test-token","expires_in":14400}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		expiry, invalid, ok := irc.fetchTokenExpiry(context.Background(), start, "test-token")
		if !ok || invalid {
			t.Fatalf("ok = %v, invalid = %v, want a valid token", ok, invalid)
		}
		want := start.Add(4 * time.Hour)
		if diff := expiry.Sub(want); diff < -time.Second || diff > time.Second {
			t.Errorf("expiry = %v, want ~%v", expiry, want)
		}
	})

	t.Run("200 with expires_in 0 means no known expiry", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"access_token":"test-token","expires_in":0}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		expiry, invalid, ok := irc.fetchTokenExpiry(context.Background(), start, "test-token")
		if ok || invalid {
			t.Fatalf("ok = %v, invalid = %v, want unknown and not invalid", ok, invalid)
		}
		if !expiry.IsZero() {
			t.Errorf("expiry = %v, want zero", expiry)
		}
	})

	t.Run("200 without expires_in means no known expiry", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"access_token":"test-token"}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, invalid, ok := irc.fetchTokenExpiry(context.Background(), start, "test-token")
		if ok || invalid {
			t.Fatalf("ok = %v, invalid = %v, want unknown and not invalid", ok, invalid)
		}
	})

	t.Run("401 means the token is invalid", func(t *testing.T) {
		server := newValidateServer(t, http.StatusUnauthorized, `{"error":"invalid_token"}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, invalid, ok := irc.fetchTokenExpiry(context.Background(), start, "test-token")
		if !ok || !invalid {
			t.Fatalf("ok = %v, invalid = %v, want an invalid token", ok, invalid)
		}
	})

	t.Run("500 means the expiry is unknown", func(t *testing.T) {
		server := newValidateServer(t, http.StatusInternalServerError, `oops`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, invalid, ok := irc.fetchTokenExpiry(context.Background(), start, "test-token")
		if ok || invalid {
			t.Fatalf("ok = %v, invalid = %v, want unknown and not invalid", ok, invalid)
		}
	})

	t.Run("timeout means the expiry is unknown", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"expires_in":14400}`, 500*time.Millisecond)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:              logger,
			tokenValidateURL:    server.URL + "/oauth2/validate",
			tokenValidateClient: &http.Client{Timeout: 50 * time.Millisecond},
		}

		_, invalid, ok := irc.fetchTokenExpiry(context.Background(), start, "test-token")
		if ok || invalid {
			t.Fatalf("ok = %v, invalid = %v, want unknown and not invalid", ok, invalid)
		}
	})

	t.Run("the token is never logged", func(t *testing.T) {
		var buf bytes.Buffer
		server := newValidateServer(t, http.StatusInternalServerError, `oops`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("debug"), &buf)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, _, _ = irc.fetchTokenExpiry(context.Background(), start, "test-token")

		if strings.Contains(buf.String(), "test-token") {
			t.Errorf("log output contains the token: %q", buf.String())
		}
	})
}

func TestAuthTwitchEnvToken(t *testing.T) {
	t.Run("valid token gets its expiry from validate", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"access_token":"test-token","expires_in":14400}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		t.Setenv("TWITCH_TOKEN", "test-token")
		t.Setenv("TWITCH_REFRESH_TOKEN", "")

		if err := irc.AuthTwitch(context.Background()); err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
		if got := irc.accessToken(); got != "test-token" {
			t.Errorf("accessToken = %q, want %q", got, "test-token")
		}
		irc.authMu.RLock()
		expiry := irc.tok.Expiry
		irc.authMu.RUnlock()
		if expiry.IsZero() {
			t.Fatal("expected the token expiry to be set")
		}
		if !expiry.After(time.Now().Add(3 * time.Hour)) {
			t.Errorf("expiry = %v, want about 4 hours from now", expiry)
		}
	})

	t.Run("401 marks the token as expired without failing startup", func(t *testing.T) {
		server := newValidateServer(t, http.StatusUnauthorized, `{"error":"invalid_token"}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		t.Setenv("TWITCH_TOKEN", "test-token")
		t.Setenv("TWITCH_REFRESH_TOKEN", "")

		if err := irc.AuthTwitch(context.Background()); err != nil {
			t.Fatalf("startup behaviour must stay the same: %v", err)
		}
		if got := irc.accessToken(); got != "test-token" {
			t.Errorf("accessToken = %q, want %q", got, "test-token")
		}
		health := irc.GetAuthHealth()
		if !health.IsExpired {
			t.Error("expected the rejected token to be reported expired")
		}
	})

	t.Run("validate failure leaves the expiry unknown", func(t *testing.T) {
		server := newValidateServer(t, http.StatusInternalServerError, `oops`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		t.Setenv("TWITCH_TOKEN", "test-token")
		t.Setenv("TWITCH_REFRESH_TOKEN", "")

		if err := irc.AuthTwitch(context.Background()); err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
		health := irc.GetAuthHealth()
		if health.IsExpired {
			t.Error("expected an unknown expiry to be reported not expired")
		}
		if health.HoursUntilExpiry != 0 {
			t.Errorf("HoursUntilExpiry = %v, want 0", health.HoursUntilExpiry)
		}
	})
}

func TestSignInFlowNeverLogsSecrets(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.NewLogger(logging.LogLevel("debug"), &buf)
	tokenServer := newTokenServer(t, http.StatusOK)
	defer tokenServer.Close()
	irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(tokenServer.URL)}
	t.Setenv("DISCORD_SECRET", "")

	authURL, err := irc.SignInLink()
	if err != nil {
		t.Fatalf("SignInLink: %v", err)
	}
	state := stateFromURL(t, authURL)

	// Wrong state exercises the "invalid oauth state" error log.
	w := httptest.NewRecorder()
	irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
		"/oauth/redirect?state=not-the-state&code=secret-code", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("wrong-state callback status = %d, want %d", w.Code, http.StatusBadRequest)
	}

	// Correct state exercises the success path.
	w = httptest.NewRecorder()
	irc.parseAuthCode(w, httptest.NewRequest(http.MethodGet,
		"/oauth/redirect?state="+url.QueryEscape(state)+"&code=secret-code", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("callback status = %d, want %d", w.Code, http.StatusOK)
	}

	// The Discord send is not exercised here: with DISCORD_SECRET unset the
	// real sendDiscordAuthURL intentionally logs the OAuth URL (the only way
	// to get the link locally), so that line is out of this secret-leak check.

	logged := buf.String()
	for _, secret := range []string{authURL, state, "secret-code", "new-access-token", "new-refresh-token"} {
		if strings.Contains(logged, secret) {
			t.Errorf("log output contains secret %q", secret)
		}
	}
}
