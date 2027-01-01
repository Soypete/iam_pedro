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
			// Fixed style so a 400 is not probed with a second request.
			AuthStyle: oauth2.AuthStyleInParams,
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

// newBlockingTokenServer returns a test token server whose handler blocks
// until release is closed, then answers with the given status and body (a
// standard token JSON on 200). received is closed when the first request
// arrives; the call count is recorded.
func newBlockingTokenServer(t *testing.T, status int, body string) (*httptest.Server, *int32, <-chan struct{}, chan struct{}) {
	t.Helper()
	var calls int32
	received := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			close(received)
		}
		<-release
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
		_, _ = w.Write([]byte(body))
	}))
	return server, &calls, received, release
}

// newScriptedTokenServer returns a test token server that returns the given
// sequence of statuses, one per request, repeating the last once the sequence
// is exhausted. 200 answers with a standard token JSON. It records the number
// of requests received.
func newScriptedTokenServer(t *testing.T, statuses []int) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		i := int(n) - 1
		if i >= len(statuses) {
			i = len(statuses) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statuses[i])
		if statuses[i] == http.StatusOK {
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

// validateResponse is one scripted response for newScriptedValidateServer.
type validateResponse struct {
	status int
	body   string
}

// newScriptedValidateServer returns a validate server that returns the given
// sequence of responses, one per request, repeating the last once the sequence
// is exhausted. It records the number of requests received.
func newScriptedValidateServer(t *testing.T, responses []validateResponse) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		i := int(n) - 1
		if i >= len(responses) {
			i = len(responses) - 1
		}
		resp := responses[i]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
	}))
	return server, &calls
}

// waitFor polls fn every 5 ms until it returns true or the deadline passes.
func waitFor(t *testing.T, deadline time.Duration, fn func() bool) bool {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if fn() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fn()
}

func TestFetchTokenExpiry(t *testing.T) {
	t.Run("200 with expires_in sets the expiry", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"access_token":"test-token","expires_in":14400}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		before := time.Now()
		expiry, err := irc.fetchTokenExpiry(context.Background(), "test-token")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// The expiry is computed from the time taken before the request, so it
		// is at least before+4h and not much more.
		if !expiry.After(before.Add(4 * time.Hour)) {
			t.Errorf("expiry = %v, want after %v", expiry, before.Add(4*time.Hour))
		}
		if expiry.After(before.Add(4 * time.Hour).Add(time.Second)) {
			t.Errorf("expiry = %v, want within 1s of %v", expiry, before.Add(4*time.Hour))
		}
	})

	t.Run("200 with expires_in 0 means no known expiry", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"access_token":"test-token","expires_in":0}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		expiry, err := irc.fetchTokenExpiry(context.Background(), "test-token")
		if !errors.Is(err, errTokenNoExpiry) {
			t.Fatalf("err = %v, want errTokenNoExpiry", err)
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

		_, err := irc.fetchTokenExpiry(context.Background(), "test-token")
		if !errors.Is(err, errTokenNoExpiry) {
			t.Fatalf("err = %v, want errTokenNoExpiry", err)
		}
	})

	t.Run("401 means the token is invalid", func(t *testing.T) {
		server := newValidateServer(t, http.StatusUnauthorized, `{"error":"invalid_token"}`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, err := irc.fetchTokenExpiry(context.Background(), "test-token")
		if !errors.Is(err, errTokenInvalid) {
			t.Fatalf("err = %v, want errTokenInvalid", err)
		}
	})

	t.Run("500 is a temporary failure", func(t *testing.T) {
		server := newValidateServer(t, http.StatusInternalServerError, `oops`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, err := irc.fetchTokenExpiry(context.Background(), "test-token")
		if err == nil {
			t.Fatal("expected an error")
		}
		if errors.Is(err, errTokenInvalid) || errors.Is(err, errTokenNoExpiry) {
			t.Fatalf("err = %v, want a temporary (non-sentinel) error", err)
		}
	})

	t.Run("timeout is a temporary failure", func(t *testing.T) {
		server := newValidateServer(t, http.StatusOK, `{"expires_in":14400}`, 500*time.Millisecond)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:              logger,
			tokenValidateURL:    server.URL + "/oauth2/validate",
			tokenValidateClient: &http.Client{Timeout: 50 * time.Millisecond},
		}

		_, err := irc.fetchTokenExpiry(context.Background(), "test-token")
		if err == nil {
			t.Fatal("expected an error")
		}
		if errors.Is(err, errTokenInvalid) || errors.Is(err, errTokenNoExpiry) {
			t.Fatalf("err = %v, want a temporary (non-sentinel) error", err)
		}
	})

	t.Run("the token is never logged", func(t *testing.T) {
		var buf bytes.Buffer
		server := newValidateServer(t, http.StatusInternalServerError, `oops`, 0)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("debug"), &buf)
		irc := &IRC{logger: logger, tokenValidateURL: server.URL + "/oauth2/validate"}

		_, _ = irc.fetchTokenExpiry(context.Background(), "test-token")

		if strings.Contains(buf.String(), "test-token") {
			t.Errorf("log output contains the token: %q", buf.String())
		}
	})
}

func TestLookupTokenExpiryRetry(t *testing.T) {
	t.Run("temporary failure then success sets the expiry", func(t *testing.T) {
		server, calls := newScriptedValidateServer(t, []validateResponse{
			{status: http.StatusInternalServerError, body: "oops"},
			{status: http.StatusOK, body: `{"expires_in":14400}`},
		})
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:                   logger,
			tokenValidateURL:         server.URL + "/oauth2/validate",
			tokenExpiryRetryInterval: 10 * time.Millisecond,
		}
		tok := &oauth2.Token{AccessToken: "test-token"}
		irc.authMu.Lock()
		irc.tok = tok
		irc.authMu.Unlock()

		done := irc.lookupTokenExpiry(context.Background(), tok)
		if !waitFor(t, 2*time.Second, func() bool {
			irc.authMu.RLock()
			defer irc.authMu.RUnlock()
			return irc.tok != nil && !irc.tok.Expiry.IsZero()
		}) {
			t.Fatal("expected the expiry to be set after a retry")
		}
		<-done
		if got := atomic.LoadInt32(calls); got != 2 {
			t.Errorf("requests = %d, want 2 (500 then 200)", got)
		}
	})

	t.Run("token replaced mid-retry is not overwritten", func(t *testing.T) {
		server, _ := newScriptedValidateServer(t, []validateResponse{
			{status: http.StatusInternalServerError, body: "oops"},
		})
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:                   logger,
			tokenValidateURL:         server.URL + "/oauth2/validate",
			tokenExpiryRetryInterval: 10 * time.Millisecond,
		}
		oldTok := &oauth2.Token{AccessToken: "old-token"}
		irc.authMu.Lock()
		irc.tok = oldTok
		irc.authMu.Unlock()

		done := irc.lookupTokenExpiry(context.Background(), oldTok)

		// Let the first (failing) lookup happen, then replace the token.
		time.Sleep(20 * time.Millisecond)
		newTok := &oauth2.Token{AccessToken: "new-token", Expiry: time.Now().Add(time.Hour)}
		irc.authMu.Lock()
		irc.tok = newTok
		irc.authMu.Unlock()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("lookup did not stop after the token was replaced")
		}

		irc.authMu.RLock()
		cur := irc.tok
		irc.authMu.RUnlock()
		if cur != newTok {
			t.Error("expected the current token to be the replacement, not the looked-up one")
		}
		if cur.Expiry.IsZero() {
			t.Error("expected the replacement token's expiry to be untouched")
		}
	})

	t.Run("context cancel stops the lookup", func(t *testing.T) {
		server, calls := newScriptedValidateServer(t, []validateResponse{
			{status: http.StatusInternalServerError, body: "oops"},
		})
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:                   logger,
			tokenValidateURL:         server.URL + "/oauth2/validate",
			tokenExpiryRetryInterval: 10 * time.Millisecond,
		}
		tok := &oauth2.Token{AccessToken: "test-token"}
		irc.authMu.Lock()
		irc.tok = tok
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := irc.lookupTokenExpiry(ctx, tok)

		// Let a couple of retries happen, then cancel.
		time.Sleep(30 * time.Millisecond)
		before := atomic.LoadInt32(calls)
		cancel()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("lookup did not stop after context cancel")
		}

		// Give an in-flight request a moment, then confirm no further requests.
		time.Sleep(30 * time.Millisecond)
		if after := atomic.LoadInt32(calls); after > before+1 {
			t.Errorf("expected no further requests after cancel, got %d (was %d)", after, before)
		}
	})

	t.Run("expires_in 0 makes exactly one request", func(t *testing.T) {
		server, calls := newScriptedValidateServer(t, []validateResponse{
			{status: http.StatusOK, body: `{"expires_in":0}`},
		})
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{
			logger:                   logger,
			tokenValidateURL:         server.URL + "/oauth2/validate",
			tokenExpiryRetryInterval: 10 * time.Millisecond,
		}
		tok := &oauth2.Token{AccessToken: "test-token"}
		irc.authMu.Lock()
		irc.tok = tok
		irc.authMu.Unlock()

		done := irc.lookupTokenExpiry(context.Background(), tok)
		<-done

		// Wait a bit to ensure no retry happens.
		time.Sleep(50 * time.Millisecond)
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Errorf("requests = %d, want exactly 1 (expires_in 0 is final)", got)
		}
		irc.authMu.RLock()
		expiry := irc.tok.Expiry
		irc.authMu.RUnlock()
		if !expiry.IsZero() {
			t.Errorf("expected no expiry to be set, got %v", expiry)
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

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := irc.AuthTwitch(ctx); err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
		if got := irc.accessToken(); got != "test-token" {
			t.Errorf("accessToken = %q, want %q", got, "test-token")
		}
		// The expiry is filled in by the background lookup.
		if !waitFor(t, 2*time.Second, func() bool {
			irc.authMu.RLock()
			defer irc.authMu.RUnlock()
			return irc.tok != nil && !irc.tok.Expiry.IsZero()
		}) {
			t.Fatal("expected the token expiry to be set")
		}
		irc.authMu.RLock()
		expiry := irc.tok.Expiry
		irc.authMu.RUnlock()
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

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := irc.AuthTwitch(ctx); err != nil {
			t.Fatalf("startup behaviour must stay the same: %v", err)
		}
		if got := irc.accessToken(); got != "test-token" {
			t.Errorf("accessToken = %q, want %q", got, "test-token")
		}
		if !waitFor(t, 2*time.Second, func() bool {
			return irc.GetAuthHealth().IsExpired
		}) {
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

		// The lookup keeps retrying on a temporary failure; cancel stops it.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := irc.AuthTwitch(ctx); err != nil {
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

func TestTryRefreshToken(t *testing.T) {
	t.Run("future-expiry token gets a new access token with exactly 1 call", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL)}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		}
		irc.authMu.Unlock()

		if err := irc.tryRefreshToken(context.Background()); err != nil {
			t.Fatalf("tryRefreshToken: %v", err)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("refresh calls = %d, want 1", c)
		}
	})

	t.Run("AuthTwitch with TWITCH_TOKEN and TWITCH_REFRESH_TOKEN makes 1 real refresh", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL)}

		t.Setenv("TWITCH_TOKEN", "env-access-token")
		t.Setenv("TWITCH_REFRESH_TOKEN", "env-refresh-token")

		if err := irc.AuthTwitch(context.Background()); err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("refresh calls = %d, want 1", c)
		}
	})

	for _, tc := range []struct {
		name     string
		status   int
		rejected bool
	}{
		{name: "400 returns errRefreshRejected and keeps the old token", status: http.StatusBadRequest, rejected: true},
		{name: "500 does not return errRefreshRejected and keeps the old token", status: http.StatusInternalServerError, rejected: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"error":"invalid_grant","error_description":"secret-body-marker"}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			var buf bytes.Buffer
			logger := logging.NewLogger(logging.LogLevel("debug"), &buf)
			irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL)}
			irc.authMu.Lock()
			irc.tok = &oauth2.Token{AccessToken: "old-access-token", RefreshToken: "old-refresh-token"}
			irc.authMu.Unlock()

			err := irc.tryRefreshToken(context.Background())
			if err == nil {
				t.Fatal("expected an error")
			}
			if errors.Is(err, errRefreshRejected) != tc.rejected {
				t.Errorf("errors.Is(err, errRefreshRejected) = %v, want %v (err = %v)", errors.Is(err, errRefreshRejected), tc.rejected, err)
			}
			if got := irc.accessToken(); got != "old-access-token" {
				t.Errorf("accessToken = %q, want the old token kept", got)
			}
			for _, s := range []string{"old-access-token", "old-refresh-token", "secret-body-marker", body} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error contains %q: %q", s, err.Error())
				}
				if strings.Contains(buf.String(), s) {
					t.Errorf("log contains %q: %q", s, buf.String())
				}
			}
		})
	}

	t.Run("token replaced mid-refresh is kept", func(t *testing.T) {
		server, _, received, release := newBlockingTokenServer(t, http.StatusOK, "")
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL)}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "old-access-token", RefreshToken: "old-refresh-token"}
		irc.authMu.Unlock()

		errCh := make(chan error, 1)
		go func() { errCh <- irc.tryRefreshToken(context.Background()) }()

		select {
		case <-received:
		case <-time.After(2 * time.Second):
			t.Fatal("server did not receive the refresh request")
		}

		replacement := &oauth2.Token{AccessToken: "replacement-token", RefreshToken: "replacement-refresh"}
		irc.authMu.Lock()
		irc.tok = replacement
		irc.authMu.Unlock()

		close(release)
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("tryRefreshToken: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("tryRefreshToken did not return")
		}

		irc.authMu.RLock()
		cur := irc.tok
		irc.authMu.RUnlock()
		if cur != replacement {
			t.Error("expected the replacement token to be kept, not the refreshed one")
		}
	})

	t.Run("two concurrent refreshes make 1 call in total", func(t *testing.T) {
		server, calls, received, release := newBlockingTokenServer(t, http.StatusOK, "")
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL)}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "old-access-token", RefreshToken: "old-refresh-token"}
		irc.authMu.Unlock()

		err1 := make(chan error, 1)
		go func() { err1 <- irc.tryRefreshToken(context.Background()) }()

		select {
		case <-received:
		case <-time.After(2 * time.Second):
			t.Fatal("server did not receive the first refresh request")
		}

		err2 := make(chan error, 1)
		go func() { err2 <- irc.tryRefreshToken(context.Background()) }()

		time.Sleep(100 * time.Millisecond)
		close(release)

		for i, ch := range []chan error{err1, err2} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("refresh %d: %v", i+1, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("refresh %d did not return", i+1)
			}
		}

		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("refresh calls = %d, want 1", c)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
	})
}

// runRefreshLoop starts the background refresh loop in a goroutine and
// returns a channel that is closed when the loop stops.
func runRefreshLoop(t *testing.T, irc *IRC, ctx context.Context) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		irc.runBackgroundTokenRefresh(ctx)
		close(done)
	}()
	return done
}

// stopRefreshLoop cancels ctx and waits for the loop to stop.
func stopRefreshLoop(t *testing.T, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh loop did not stop after ctx cancel")
	}
}

func TestBackgroundTokenRefresh(t *testing.T) {
	const tick = 10 * time.Millisecond

	t.Run("interactive-style token inside the lead time is refreshed once", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(30 * time.Minute),
		}
		irc.tokenRefreshTime = time.Now().Add(-3*time.Hour - 30*time.Minute)
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)

		if !waitFor(t, 2*time.Second, func() bool { return atomic.LoadInt32(calls) == 1 }) {
			t.Fatalf("refresh calls = %d, want 1", atomic.LoadInt32(calls))
		}
		// The refreshed token has a 16 h lifetime, so it is not due again.
		time.Sleep(100 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("refresh calls = %d, want exactly 1", c)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		health := irc.GetAuthHealth()
		if health.IsExpired {
			t.Error("expected the refreshed token to report not expired")
		}
		if health.LastRefreshTime.IsZero() {
			t.Error("expected the refresh time to be set")
		}
		if !health.ExpirationTime.After(time.Now().Add(15 * time.Hour)) {
			t.Errorf("ExpirationTime = %v, want about 16 h from now", health.ExpirationTime)
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("already expired token with a refresh token is refreshed", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(-time.Minute),
		}
		irc.tokenRefreshTime = time.Now().Add(-4 * time.Hour)
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)

		if !waitFor(t, 2*time.Second, func() bool { return atomic.LoadInt32(calls) == 1 }) {
			t.Fatalf("refresh calls = %d, want 1", atomic.LoadInt32(calls))
		}
		time.Sleep(50 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("refresh calls = %d, want exactly 1", c)
		}
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("token with lots of time left makes 0 calls", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(4 * time.Hour),
		}
		irc.tokenRefreshTime = time.Now()
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)
		time.Sleep(100 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("refresh calls = %d, want 0", c)
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("no refresh token makes 0 calls", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "old-access-token", Expiry: time.Now().Add(30 * time.Minute)}
		irc.tokenRefreshTime = time.Now().Add(-3*time.Hour - 30*time.Minute)
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)
		time.Sleep(100 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("refresh calls = %d, want 0", c)
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("unknown (zero) expiry makes 0 calls", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "old-access-token", RefreshToken: "old-refresh-token"}
		irc.tokenRefreshTime = time.Now()
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)
		time.Sleep(100 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("refresh calls = %d, want 0", c)
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("400 makes exactly 1 call over several ticks, then a replaced token is tried again", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusBadRequest)
		defer server.Close()
		var buf bytes.Buffer
		logger := logging.NewLogger(logging.LogLevel("debug"), &buf)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(30 * time.Minute),
		}
		irc.tokenRefreshTime = time.Now().Add(-3*time.Hour - 30*time.Minute)
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)

		// Several ticks pass; the rejected token is not retried.
		time.Sleep(100 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Fatalf("refresh calls = %d, want exactly 1 over several ticks", c)
		}

		// A replaced token is tried again.
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "other-access-token",
			RefreshToken: "other-refresh-token",
			Expiry:       time.Now().Add(30 * time.Minute),
		}
		irc.authMu.Unlock()

		if !waitFor(t, 2*time.Second, func() bool { return atomic.LoadInt32(calls) == 2 }) {
			t.Fatalf("refresh calls = %d, want 2 after the token was replaced", atomic.LoadInt32(calls))
		}
		time.Sleep(50 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 2 {
			t.Errorf("refresh calls = %d, want exactly 2", c)
		}

		stopRefreshLoop(t, cancel, done)
		// The loop is stopped, so the log buffer can be read safely.
		if n := strings.Count(buf.String(), "rejected the refresh token"); n != 2 {
			t.Errorf("rejection warnings = %d, want 2 (one per rejected token)", n)
		}
	})

	t.Run("500 is retried until it works", func(t *testing.T) {
		server, calls := newScriptedTokenServer(t, []int{
			http.StatusInternalServerError,
			http.StatusInternalServerError,
			http.StatusOK,
		})
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(30 * time.Minute),
		}
		irc.tokenRefreshTime = time.Now().Add(-3*time.Hour - 30*time.Minute)
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)

		// Wait for the successful refresh to be stored, not just received:
		// the counter increments when the request arrives.
		if !waitFor(t, 2*time.Second, func() bool { return irc.accessToken() == "new-access-token" }) {
			t.Fatalf("accessToken = %q, want %q (calls = %d)", irc.accessToken(), "new-access-token", atomic.LoadInt32(calls))
		}
		if c := atomic.LoadInt32(calls); c != 3 {
			t.Errorf("refresh calls = %d, want 3 (500, 500, 200)", c)
		}
		time.Sleep(50 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 3 {
			t.Errorf("refresh calls = %d, want exactly 3", c)
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("short-lived token is not refreshed in a loop", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		// 100 ms lifetime: the lead time is capped at half of it (50 ms), so
		// the refresh happens only once the token is down to 50 ms, and the
		// refreshed token (16 h) is not due again.
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(100 * time.Millisecond),
		}
		irc.tokenRefreshTime = time.Now()
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)
		time.Sleep(300 * time.Millisecond)
		if c := atomic.LoadInt32(calls); c != 1 {
			t.Errorf("refresh calls = %d, want exactly 1", c)
		}
		stopRefreshLoop(t, cancel, done)
	})

	t.Run("ctx cancel stops the loop", func(t *testing.T) {
		server, _ := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(server.URL), tokenRefreshInterval: tick}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{
			AccessToken:  "old-access-token",
			RefreshToken: "old-refresh-token",
			Expiry:       time.Now().Add(4 * time.Hour),
		}
		irc.tokenRefreshTime = time.Now()
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := runRefreshLoop(t, irc, ctx)

		select {
		case <-done:
			t.Fatal("loop stopped before ctx cancel")
		case <-time.After(50 * time.Millisecond):
		}
		stopRefreshLoop(t, cancel, done)
	})
}

// authTwitchWithTimeout runs AuthTwitch in a goroutine and returns its error,
// failing the test if it does not return within 2 s.
func authTwitchWithTimeout(t *testing.T, irc *IRC, ctx context.Context) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- irc.AuthTwitch(ctx) }()
	select {
	case err := <-errCh:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("AuthTwitch did not return")
		return nil
	}
}

// assertNoSignin fails the test if a sign-in is pending.
func assertNoSignin(t *testing.T, irc *IRC) {
	t.Helper()
	irc.authMu.RLock()
	pending := irc.pendingSignin
	irc.authMu.RUnlock()
	if pending != nil {
		t.Error("expected no sign-in to be started")
	}
}

// waitForSignin fails the test if no sign-in is pending within 2 s.
func waitForSignin(t *testing.T, irc *IRC) {
	t.Helper()
	if !waitFor(t, 2*time.Second, func() bool {
		irc.authMu.RLock()
		defer irc.authMu.RUnlock()
		return irc.pendingSignin != nil
	}) {
		t.Fatal("expected an interactive sign-in to start")
	}
}

func TestAuthTwitchReAuth(t *testing.T) {
	// newReAuthIRC builds an IRC that connected with old-access-token and
	// whose token endpoint is the given server.
	newReAuthIRC := func(t *testing.T, serverURL string, base time.Duration) *IRC {
		t.Helper()
		logger := logging.NewLogger(logging.LogLevel("error"), nil)
		irc := &IRC{logger: logger, oauthConf: newTestOAuthConf(serverURL), refreshRetryBase: base}
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "old-access-token", RefreshToken: "old-refresh-token"}
		irc.connectedToken = "old-access-token"
		irc.authMu.Unlock()
		return irc
	}

	t.Run("token replaced since connect returns nil without a refresh", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusInternalServerError)
		defer server.Close()
		irc := newReAuthIRC(t, server.URL, 10*time.Millisecond)
		t.Setenv("DISCORD_SECRET", "")

		// A background refresh replaces the token after the connect.
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "newer-token", RefreshToken: "newer-refresh-token"}
		irc.authMu.Unlock()

		if err := authTwitchWithTimeout(t, irc, context.Background()); err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("refresh calls = %d, want 0", c)
		}
		assertNoSignin(t, irc)
		if got := irc.accessToken(); got != "newer-token" {
			t.Errorf("accessToken = %q, want the replacement kept", got)
		}
	})

	t.Run("temporary failures are retried until the refresh succeeds", func(t *testing.T) {
		server, calls := newScriptedTokenServer(t, []int{
			http.StatusInternalServerError,
			http.StatusInternalServerError,
			http.StatusOK,
		})
		defer server.Close()
		irc := newReAuthIRC(t, server.URL, 10*time.Millisecond)
		t.Setenv("DISCORD_SECRET", "")

		if err := authTwitchWithTimeout(t, irc, context.Background()); err != nil {
			t.Fatalf("AuthTwitch: %v", err)
		}
		if c := atomic.LoadInt32(calls); c != 3 {
			t.Errorf("refresh calls = %d, want 3 (500, 500, 200)", c)
		}
		assertNoSignin(t, irc)
		if got := irc.accessToken(); got != "new-access-token" {
			t.Errorf("accessToken = %q, want %q", got, "new-access-token")
		}
		irc.authMu.RLock()
		rejected := irc.loginRejectedToken
		irc.authMu.RUnlock()
		if rejected != "old-access-token" {
			t.Errorf("loginRejectedToken = %q, want %q", rejected, "old-access-token")
		}
		if health := irc.GetAuthHealth(); health.IsExpired {
			t.Error("expected the refreshed token to be reported not expired")
		}
	})

	t.Run("rejected refresh token starts an interactive sign-in", func(t *testing.T) {
		server, _ := newCountingTokenServer(t, http.StatusBadRequest)
		defer server.Close()
		irc := newReAuthIRC(t, server.URL, 10*time.Millisecond)
		t.Setenv("DISCORD_SECRET", "")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- irc.AuthTwitch(ctx) }()

		waitForSignin(t, irc)
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("AuthTwitch error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AuthTwitch did not return after ctx cancel")
		}
	})

	t.Run("no refresh token starts an interactive sign-in", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusOK)
		defer server.Close()
		irc := newReAuthIRC(t, server.URL, 10*time.Millisecond)
		t.Setenv("DISCORD_SECRET", "")
		irc.authMu.Lock()
		irc.tok = &oauth2.Token{AccessToken: "old-access-token"}
		irc.authMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- irc.AuthTwitch(ctx) }()

		waitForSignin(t, irc)
		if c := atomic.LoadInt32(calls); c != 0 {
			t.Errorf("refresh calls = %d, want 0", c)
		}
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("AuthTwitch error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AuthTwitch did not return after ctx cancel")
		}
	})

	t.Run("token replaced during backoff returns nil and keeps the replacement", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusInternalServerError)
		defer server.Close()
		irc := newReAuthIRC(t, server.URL, 50*time.Millisecond)
		t.Setenv("DISCORD_SECRET", "")

		errCh := make(chan error, 1)
		go func() { errCh <- irc.AuthTwitch(context.Background()) }()

		// Let the first (failing) refresh happen, then replace the token.
		if !waitFor(t, 2*time.Second, func() bool { return atomic.LoadInt32(calls) >= 1 }) {
			t.Fatal("expected the first refresh attempt")
		}
		replacement := &oauth2.Token{AccessToken: "replacement-token", RefreshToken: "replacement-refresh"}
		irc.authMu.Lock()
		irc.tok = replacement
		irc.authMu.Unlock()

		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("AuthTwitch: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AuthTwitch did not return after the token was replaced")
		}
		irc.authMu.RLock()
		cur := irc.tok
		irc.authMu.RUnlock()
		if cur != replacement {
			t.Error("expected the replacement token to be kept")
		}
		assertNoSignin(t, irc)
	})

	t.Run("ctx cancel during backoff returns promptly", func(t *testing.T) {
		server, calls := newCountingTokenServer(t, http.StatusInternalServerError)
		defer server.Close()
		irc := newReAuthIRC(t, server.URL, 50*time.Millisecond)
		t.Setenv("DISCORD_SECRET", "")

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- irc.AuthTwitch(ctx) }()

		if !waitFor(t, 2*time.Second, func() bool { return atomic.LoadInt32(calls) >= 1 }) {
			t.Fatal("expected the first refresh attempt")
		}
		start := time.Now()
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("AuthTwitch error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AuthTwitch did not return after ctx cancel")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("AuthTwitch took %v to return after cancel, want promptly", elapsed)
		}
	})
}
