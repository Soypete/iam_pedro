package twitchirc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/bwmarrin/discordgo"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/twitch"
)

const discordAuthChannel = "pedrogpt"

// pendingSignin tracks a sign-in flow that has been started but not yet
// completed. done is closed exactly once, when the callback finishes (or fails).
type pendingSignin struct {
	authURL string
	done    chan struct{}
	err     error
}

func (irc *IRC) sendDiscordAuthURL(authURL string) {
	token := os.Getenv("DISCORD_SECRET")
	if token == "" {
		irc.logger.Warn("DISCORD_SECRET not set, OAuth URL only in logs", "url", authURL)
		return
	}

	dg, err := discordgo.New("Bot " + token)
	if err != nil {
		irc.logger.Error("failed to create discord session for auth notification", "error", err.Error())
		return
	}
	if err := dg.Open(); err != nil {
		irc.logger.Error("failed to open discord session for auth notification", "error", err.Error())
		return
	}
	defer func() { _ = dg.Close() }()

	var channelID string
	for _, guild := range dg.State.Guilds {
		channels, err := dg.GuildChannels(guild.ID)
		if err != nil {
			continue
		}
		for _, ch := range channels {
			if ch.Name == discordAuthChannel {
				channelID = ch.ID
				break
			}
		}
		if channelID != "" {
			break
		}
	}

	if channelID == "" {
		irc.logger.Error("could not find discord channel for auth notification", "channel", discordAuthChannel)
		return
	}

	msg := fmt.Sprintf("🔒 **Pedro needs Twitch auth!** Click to authorize (log in as the BOT account):\n%s", authURL)
	if _, err := dg.ChannelMessageSend(channelID, msg); err != nil {
		irc.logger.Error("failed to send auth URL to discord", "error", err.Error())
	}
}

// generateStateString generates a secure random string for OAuth2 state parameter.
func generateStateString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// newOAuthConf builds the OAuth config from environment variables.
func (irc *IRC) newOAuthConf() *oauth2.Config {
	redirectHost := os.Getenv("OAUTH_REDIRECT_HOST")
	if redirectHost == "" {
		redirectHost = "localhost:3000"
	}

	return &oauth2.Config{
		ClientID:     os.Getenv("TWITCH_ID"),
		ClientSecret: os.Getenv("TWITCH_SECRET"),
		Scopes:       []string{"chat:read", "chat:edit", "channel:moderate"},
		RedirectURL:  fmt.Sprintf("https://%s/oauth/redirect", redirectHost),
		Endpoint:     twitch.Endpoint,
	}
}

// accessToken returns the current access token, read under the auth lock.
func (irc *IRC) accessToken() string {
	irc.authMu.RLock()
	defer irc.authMu.RUnlock()
	if irc.tok == nil {
		return ""
	}
	return irc.tok.AccessToken
}

// startOrGetPendingSignin returns the pending sign-in, starting a new one if
// none is pending. Starting a sign-in registers the callback server (once),
// generates and stores a new OAuth state, and builds the authorize URL.
// Asking again while a sign-in is pending returns the same pending sign-in.
func (irc *IRC) startOrGetPendingSignin() (*pendingSignin, error) {
	irc.authMu.Lock()
	defer irc.authMu.Unlock()

	if irc.oauthConf == nil {
		irc.oauthConf = irc.newOAuthConf()
	}
	if irc.pendingSignin != nil {
		return irc.pendingSignin, nil
	}

	if irc.startCallbackServer != nil {
		irc.handlerOnce.Do(irc.startCallbackServer)
	}

	state, err := generateStateString()
	if err != nil {
		return nil, fmt.Errorf("failed to generate oauth state: %w", err)
	}
	irc.oauthState = state
	authURL := irc.oauthConf.AuthCodeURL(state, oauth2.AccessTypeOffline)
	pending := &pendingSignin{
		authURL: authURL,
		done:    make(chan struct{}),
	}
	irc.pendingSignin = pending
	return pending, nil
}

// SignInLink returns the URL of the pending sign-in, or starts a new sign-in
// if none is pending. Asking again while a sign-in is pending returns the
// same URL.
func (irc *IRC) SignInLink() (string, error) {
	pending, err := irc.startOrGetPendingSignin()
	if err != nil {
		return "", err
	}
	return pending.authURL, nil
}

// completeSignin records the outcome of a pending sign-in and signals its waiter.
func (irc *IRC) completeSignin(pending *pendingSignin, err error) {
	if pending == nil {
		return
	}
	irc.authMu.Lock()
	pending.err = err
	if irc.pendingSignin == pending {
		irc.pendingSignin = nil
	}
	irc.authMu.Unlock()
	close(pending.done)
}

// parseAuthCode handles the OAuth redirect: it validates the state, exchanges
// the code for a token (10s timeout), stores the token, and signals the
// pending sign-in. A wrong or reused state is refused without touching the
// pending sign-in.
func (irc *IRC) parseAuthCode(w http.ResponseWriter, req *http.Request) {
	err := req.ParseForm()
	if err != nil {
		irc.logger.Error("could not parse oauth query", "error", err.Error())
		http.Error(w, "could not parse query", http.StatusBadRequest)
		return
	}
	receivedState := req.FormValue("state")
	code := req.FormValue("code")

	// Validate and consume the state in one locked section so that at most
	// one callback can ever pass. An empty state is never valid. The state is
	// consumed only when a code is present: a callback with a valid state but
	// no code is a cancel (error=access_denied) and must leave the sign-in
	// pending so the same link can be retried.
	irc.authMu.Lock()
	pending := irc.pendingSignin
	conf := irc.oauthConf
	stateValid := pending != nil &&
		receivedState != "" &&
		irc.oauthState != "" &&
		subtle.ConstantTimeCompare([]byte(receivedState), []byte(irc.oauthState)) == 1
	cancelled := stateValid && code == ""
	if stateValid && code != "" {
		irc.oauthState = ""
	}
	irc.authMu.Unlock()

	if conf == nil {
		irc.logger.Error("oauth config not initialized")
		http.Error(w, "OAuth not configured", http.StatusInternalServerError)
		return
	}
	if cancelled {
		irc.logger.Warn("oauth sign-in was not completed")
		http.Error(w, "Sign-in was not completed. Use the same link to try again.", http.StatusBadRequest)
		return
	}
	if !stateValid {
		irc.logger.Error("invalid oauth state")
		http.Error(w, "Invalid OAuth state", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tok, err := conf.Exchange(ctx, code)
	if err != nil {
		irc.logger.Error("failed to exchange oauth code for token", "error", err.Error())
		irc.completeSignin(pending, fmt.Errorf("failed to get token with auth code: %w", err))
		http.Error(w, "token exchange failed", http.StatusInternalServerError)
		return
	}

	irc.authMu.Lock()
	irc.tok = tok
	irc.tokenRefreshTime = time.Now()
	irc.authMu.Unlock()
	irc.completeSignin(pending, nil)
	irc.logger.Info("token received successfully")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// errRefreshRejected indicates that Twitch rejected the refresh token
// (HTTP 400 or 401 from the token endpoint). The refresh token is unusable.
var errRefreshRejected = errors.New("twitch rejected the token refresh")

// errNoRefreshToken indicates that there is no refresh token to refresh with.
// The token cannot be renewed without a sign-in.
var errNoRefreshToken = errors.New("no refresh token available")

// refreshError converts a token-endpoint error into one that never contains
// the raw response body. oauth2.RetrieveError.Error() prints the body, so it
// is replaced with a status-only error; a 400 or 401 additionally carries the
// errRefreshRejected sentinel. Other errors (network, timeout) are returned
// as-is, as they carry no body.
func refreshError(err error) error {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		return err
	}
	switch re.Response.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized:
		return fmt.Errorf("%w: token endpoint returned status %d", errRefreshRejected, re.Response.StatusCode)
	default:
		return fmt.Errorf("token endpoint returned status %d", re.Response.StatusCode)
	}
}

// tryRefreshToken forces a real refresh of the current access token using the
// stored refresh token. It always performs a network refresh, even when the
// current token has not yet expired, so a token that Twitch rejected before its
// expiry is replaced rather than returned as-is.
//
// Refreshes are serialized with refreshMu. If the current token changed while
// waiting for the lock (another refresh or a sign-in already ran), it returns
// success without a second refresh. The new token is stored only if the current
// token is still the one being refreshed, so a sign-in that finished meanwhile
// is never overwritten. authMu is never held during the HTTP exchange, which is
// bounded by a 10 second timeout. Tokens and raw response bodies are never
// logged, and returned errors never contain the body.
func (irc *IRC) tryRefreshToken(ctx context.Context) error {
	irc.authMu.RLock()
	tok := irc.tok
	conf := irc.oauthConf
	irc.authMu.RUnlock()
	if tok == nil || tok.RefreshToken == "" || conf == nil {
		return errNoRefreshToken
	}

	irc.refreshMu.Lock()
	defer irc.refreshMu.Unlock()

	// If the token changed while we waited for the lock, a refresh or sign-in
	// already handled it; don't do a second refresh.
	irc.authMu.RLock()
	if irc.tok != tok {
		irc.authMu.RUnlock()
		return nil
	}
	irc.authMu.RUnlock()

	// Force a real refresh: pass a token holding only the refresh token so
	// oauth2 cannot return the old (possibly rejected) access token.
	refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ts := conf.TokenSource(refreshCtx, &oauth2.Token{RefreshToken: tok.RefreshToken})
	newTok, err := ts.Token()
	if err != nil {
		irc.logger.Warn("token refresh failed")
		return fmt.Errorf("refresh failed: %w", refreshError(err))
	}

	// Store the new token only if the current token is still the one being
	// refreshed; a sign-in that finished meanwhile must not be overwritten.
	irc.authMu.Lock()
	stored := irc.tok == tok
	if stored {
		irc.tok = newTok
		irc.tokenRefreshTime = time.Now()
	}
	irc.authMu.Unlock()
	if stored {
		irc.logger.Info("token refreshed silently")
	}
	return nil
}

// tokenRefreshLeadTime is how long before the token's expiry the background
// refresh runs. It is longer than keepalive's 1 h warning so a successful
// refresh lands before the warning can fire. Tokens that live 2 h or less are
// refreshed with a lead time capped at half their lifetime, which is shorter
// than the warning window, so they can still warn before they are refreshed.
const tokenRefreshLeadTime = 90 * time.Minute

// defaultTokenRefreshInterval is how often the background refresh loop checks
// the token.
const defaultTokenRefreshInterval = time.Minute

// startBackgroundTokenRefresh starts the background refresh loop in a
// goroutine that lives for the lifetime of ctx. It is started once from
// SetupTwitchIRCWithModeration after AuthTwitch succeeds.
func (irc *IRC) startBackgroundTokenRefresh(ctx context.Context) {
	go irc.runBackgroundTokenRefresh(ctx)
}

// runBackgroundTokenRefresh checks the token on every tick and refreshes it in
// the background shortly before it expires, until ctx is done.
func (irc *IRC) runBackgroundTokenRefresh(ctx context.Context) {
	interval := irc.tokenRefreshInterval
	if interval <= 0 {
		interval = defaultTokenRefreshInterval
	}
	var rejected *oauth2.Token
	for {
		irc.refreshTokenIfDue(ctx, &rejected)
		select {
		case <-ctx.Done():
			irc.logger.Debug("background token refresh loop stopped")
			return
		case <-time.After(interval):
		}
	}
}

// refreshTokenIfDue performs one background refresh when the current token has
// a refresh token, a known expiry, and at most the lead time left to live. The
// lead time is capped at half the token's lifetime so a short-lived token is
// not refreshed in a loop. rejected is the token that last failed with
// errRefreshRejected; it is not retried until irc.tok changes. A temporary
// failure is retried on the next tick. This never starts an interactive
// sign-in.
func (irc *IRC) refreshTokenIfDue(ctx context.Context, rejected **oauth2.Token) {
	irc.authMu.RLock()
	tok := irc.tok
	refreshTime := irc.tokenRefreshTime
	irc.authMu.RUnlock()

	if tok == nil || tok.RefreshToken == "" || tok.Expiry.IsZero() || *rejected == tok {
		return
	}

	lead := tokenRefreshLeadTime
	if lifetime := tok.Expiry.Sub(refreshTime); lifetime > 0 && lead > lifetime/2 {
		lead = lifetime / 2
	}
	if time.Until(tok.Expiry) > lead {
		return
	}

	if err := irc.tryRefreshToken(ctx); err != nil {
		if errors.Is(err, errRefreshRejected) {
			*rejected = tok
			irc.logger.Warn("twitch rejected the refresh token; not retrying until the token changes")
			return
		}
		irc.logger.Warn("background token refresh failed, will retry", "error", err.Error())
	}
}

const defaultTokenValidateURL = "https://id.twitch.tv/oauth2/validate"

// defaultTokenExpiryRetryInterval is how often the background expiry lookup
// retries after a temporary failure.
const defaultTokenExpiryRetryInterval = time.Minute

// Sentinel errors returned by fetchTokenExpiry, checked with errors.Is.
var (
	// errTokenInvalid indicates that Twitch rejected the token (HTTP 401).
	// The token is unusable and must be reported as expired.
	errTokenInvalid = errors.New("twitch token is invalid")
	// errTokenNoExpiry indicates that the token is valid but Twitch did not
	// report a usable expiry (expires_in 0 or missing). This is a final
	// answer, not a temporary failure, so it is not retried.
	errTokenNoExpiry = errors.New("twitch token has no reported expiry")
)

// tokenValidateResponse is the part of the Twitch validate response that
// says how long the token lives.
type tokenValidateResponse struct {
	ExpiresIn *int64 `json:"expires_in"`
}

// fetchTokenExpiry asks Twitch to validate the token and returns its expiry
// time. It takes the reference time internally, before the request, so the
// returned expiry is never later than the token's real expiry.
//
// It returns (expiry, err):
//   - (expiry, nil):            the token is valid and expires at expiry
//   - (zero, errTokenInvalid):  Twitch rejected the token (401)
//   - (zero, errTokenNoExpiry): the token is valid but has no reported expiry
//   - (zero, other):            a temporary failure (network error, timeout,
//     unexpected status, or an undecodable body); safe to retry
//
// A nil tokenValidateClient means a client with a 5 second timeout.
// The token is never logged.
func (irc *IRC) fetchTokenExpiry(ctx context.Context, token string) (time.Time, error) {
	start := time.Now()
	validateURL := irc.tokenValidateURL
	if validateURL == "" {
		validateURL = defaultTokenValidateURL
	}
	client := irc.tokenValidateClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, validateURL, nil)
	if err != nil {
		irc.logger.Warn("failed to build token validate request", "error", err.Error())
		return time.Time{}, fmt.Errorf("build token validate request: %w", err)
	}
	req.Header.Set("Authorization", "OAuth "+token)

	resp, err := client.Do(req)
	if err != nil {
		irc.logger.Warn("failed to validate twitch token", "error", err.Error())
		return time.Time{}, fmt.Errorf("validate twitch token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var body tokenValidateResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			irc.logger.Warn("failed to decode token validate response", "error", err.Error())
			return time.Time{}, fmt.Errorf("decode token validate response: %w", err)
		}
		if body.ExpiresIn == nil || *body.ExpiresIn <= 0 {
			irc.logger.Warn("token validate response has no usable expires_in")
			return time.Time{}, errTokenNoExpiry
		}
		return start.Add(time.Duration(*body.ExpiresIn) * time.Second), nil
	case http.StatusUnauthorized:
		irc.logger.Warn("twitch token is invalid")
		return time.Time{}, errTokenInvalid
	default:
		irc.logger.Warn("token validate returned unexpected status", "status", resp.StatusCode)
		return time.Time{}, fmt.Errorf("token validate returned status %d", resp.StatusCode)
	}
}

// tokenIsCurrent reports whether tok is still the IRC's current token.
func (irc *IRC) tokenIsCurrent(tok *oauth2.Token) bool {
	irc.authMu.RLock()
	defer irc.authMu.RUnlock()
	return irc.tok == tok
}

// storeTokenExpiry sets the expiry on tok, but only if tok is still the IRC's
// current token. It replaces irc.tok with a copy rather than mutating the
// shared token.
func (irc *IRC) storeTokenExpiry(tok *oauth2.Token, expiry time.Time) {
	irc.authMu.Lock()
	defer irc.authMu.Unlock()
	if irc.tok != tok {
		return
	}
	updated := *tok
	updated.Expiry = expiry
	irc.tok = &updated
}

// lookupTokenExpiry starts a background goroutine that looks up tok's expiry
// from Twitch, retrying on temporary failures. It does not delay startup and
// never holds authMu during the HTTP call. The goroutine stops on success, on
// an invalid token (marked expired), on a token with no reported expiry, when
// ctx is done, or when tok is no longer the current token. It returns a
// channel that is closed when the goroutine finishes.
func (irc *IRC) lookupTokenExpiry(ctx context.Context, tok *oauth2.Token) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		interval := irc.tokenExpiryRetryInterval
		if interval <= 0 {
			interval = defaultTokenExpiryRetryInterval
		}
		for {
			if !irc.tokenIsCurrent(tok) {
				return
			}
			expiry, err := irc.fetchTokenExpiry(ctx, tok.AccessToken)
			switch {
			case err == nil:
				irc.storeTokenExpiry(tok, expiry)
				return
			case errors.Is(err, errTokenInvalid):
				irc.storeTokenExpiry(tok, time.Now())
				return
			case errors.Is(err, errTokenNoExpiry):
				return
			default:
				select {
				case <-ctx.Done():
					return
				case <-time.After(interval):
				}
			}
		}
	}()
	return done
}

// tokenReplacedSinceConnect reports whether the current access token differs
// from the token the IRC client was built with. An empty connectedToken means
// the IRC never connected, so nothing was replaced.
func (irc *IRC) tokenReplacedSinceConnect() bool {
	irc.authMu.RLock()
	defer irc.authMu.RUnlock()
	if irc.connectedToken == "" {
		return false
	}
	current := ""
	if irc.tok != nil {
		current = irc.tok.AccessToken
	}
	return irc.connectedToken != current
}

// defaultRefreshRetryBase is the first backoff delay when a token refresh
// fails temporarily in the re-auth path.
const defaultRefreshRetryBase = time.Second

// maxRefreshRetryDelay caps the backoff delay in the re-auth path.
const maxRefreshRetryDelay = time.Minute

// refreshUntilUsable retries tryRefreshToken with exponential backoff (base
// refreshRetryBase, default 1 s, doubling, capped at 1 min) until the refresh
// succeeds, the refresh token is rejected (errRefreshRejected), no refresh
// token is available (errNoRefreshToken), the token was replaced since the
// IRC connected (nil), or ctx is done (ctx.Err()). Before each attempt it
// re-checks that the token was not replaced, since a sign-in or the
// background refresh loop may have replaced it meanwhile.
func (irc *IRC) refreshUntilUsable(ctx context.Context) error {
	base := irc.refreshRetryBase
	if base <= 0 {
		base = defaultRefreshRetryBase
	}
	delay := base
	for {
		if irc.tokenReplacedSinceConnect() {
			irc.logger.Info("token replaced since the IRC connected; skipping refresh")
			return nil
		}
		err := irc.tryRefreshToken(ctx)
		if err == nil {
			return nil
		}
		if errors.Is(err, errRefreshRejected) || errors.Is(err, errNoRefreshToken) {
			return err
		}
		irc.logger.Warn("token refresh failed, retrying", "error", err.Error(), "retry_in", delay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
		if delay > maxRefreshRetryDelay {
			delay = maxRefreshRetryDelay
		}
	}
}

// AuthTwitch uses oauth2 protocol to retrieve oauth2 token for twitch IRC.
// Priority: TWITCH_REFRESH_TOKEN (silent refresh) → TWITCH_TOKEN (direct) → full OAuth flow.
// Safe to call multiple times; the HTTP handler is registered only once.
func (irc *IRC) AuthTwitch(ctx context.Context) error {
	irc.authMu.Lock()
	if irc.oauthConf == nil {
		irc.oauthConf = irc.newOAuthConf()
	}
	existingTok := irc.tok
	irc.authMu.Unlock()

	tokenStr := os.Getenv("TWITCH_TOKEN")
	refreshStr := os.Getenv("TWITCH_REFRESH_TOKEN")

	// If we already have a token, this is a re-auth call (e.g. after "login authentication failed").
	// Skip env var paths — they'd just load the same expired token again.
	if existingTok != nil {
		irc.logger.Info("re-auth: existing token invalid")
		// Check and record under one lock: if the token was replaced after
		// the IRC connected (a background refresh or a sign-in), reconnect
		// with the newer token instead of treating it as rejected.
		// Otherwise the token the IRC connected with was rejected by login;
		// record the value just compared so the health endpoint reports it
		// as expired.
		irc.authMu.Lock()
		reconnect := false
		if irc.connectedToken != "" {
			current := ""
			if irc.tok != nil {
				current = irc.tok.AccessToken
			}
			if irc.connectedToken != current {
				reconnect = true
			} else if irc.tok != nil {
				irc.loginRejectedToken = current
			}
		}
		irc.authMu.Unlock()
		if reconnect {
			irc.logger.Info("re-auth: token changed since the IRC connected; reconnecting with the newer token")
			return nil
		}
		err := irc.refreshUntilUsable(ctx)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errRefreshRejected), errors.Is(err, errNoRefreshToken):
			irc.logger.Warn("token cannot be refreshed, falling through to interactive OAuth", "error", err.Error())
		default:
			return err
		}
	} else {
		// First-time auth: try env vars.
		// If a refresh token is available, try silent refresh first.
		if refreshStr != "" {
			irc.logger.Info("attempting silent token refresh using TWITCH_REFRESH_TOKEN")
			irc.authMu.Lock()
			irc.tok = &oauth2.Token{
				AccessToken:  tokenStr,
				RefreshToken: refreshStr,
			}
			irc.authMu.Unlock()
			if err := irc.tryRefreshToken(ctx); err == nil {
				return nil
			}
			irc.logger.Warn("silent refresh failed, falling back to other auth methods")
		}

		// Fall back to direct access token from environment.
		if tokenStr != "" && tokenStr != "null" && tokenStr != "placeholder" {
			irc.logger.Info("using TWITCH_TOKEN from environment")
			tok := &oauth2.Token{AccessToken: tokenStr}
			irc.authMu.Lock()
			irc.tok = tok
			irc.tokenRefreshTime = time.Now()
			irc.authMu.Unlock()
			// The env token carries no expiry of its own. Look up how long it
			// lives in the background so startup is not delayed; the token has
			// an unknown expiry until the lookup succeeds.
			irc.lookupTokenExpiry(ctx, tok)
			return nil
		}
	}

	// No env-based token available — run interactive OAuth flow.
	irc.logger.Info("initiating interactive OAuth flow")

	pending, err := irc.startOrGetPendingSignin()
	if err != nil {
		return err
	}
	send := irc.sendAuthURL
	if send == nil {
		send = irc.sendDiscordAuthURL
	}
	send(pending.authURL)

	select {
	case <-pending.done:
	case <-ctx.Done():
		return ctx.Err()
	}

	if pending.err != nil {
		return pending.err
	}
	irc.logger.Info("token received successfully")
	return nil
}
