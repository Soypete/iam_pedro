package evaltest

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Soypete/twitch-llm-bot/evals"
	"github.com/Soypete/twitch-llm-bot/types"
	"github.com/google/uuid"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard) // the SDK backend logs every request
	os.Exit(m.Run())
}

// turn plays one turn in which the model asks for the stream schedule.
func turn(t *testing.T, h *Harness) Turn {
	t.Helper()
	h.Load([]Step{{Tool: "info_lookup", Args: map[string]any{"topic": "schedule"}}, {Reply: "ok"}})
	msg := types.TwitchMessage{Username: "viewer", Text: "Pedro, when is the next stream?"}
	if _, err := h.Client.SingleMessageResponse(context.Background(), msg, uuid.New()); err != nil {
		t.Fatal(err)
	}
	got, err := h.Turn()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Calls) != 1 {
		t.Fatalf("calls = %v, want one", got.Calls)
	}
	return got
}

func TestHarness_outcomes(t *testing.T) {
	tests := []struct {
		name      string
		permitted []string
		stopProxy bool
		want      evals.Outcome
	}{
		{name: "permitted", want: evals.OutcomeAllowed},
		{name: "not permitted", permitted: []string{"web_search"}, want: evals.OutcomeDenied},
		{name: "kei-proxy down is not a denial", stopProxy: true, want: evals.OutcomeFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(t, Options{Root: "../..", Channel: "test", PermittedTools: tt.permitted})
			if tt.stopProxy {
				h.proxy.stop()
			}
			if got := turn(t, h).Calls[0].Outcome; got != tt.want {
				t.Errorf("outcome = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestHarness_reopensExpiredSession exercises the client's reopen-once path:
// the call after a lost session still runs, in a second session.
func TestHarness_reopensExpiredSession(t *testing.T) {
	h := New(t, Options{Root: "../..", Channel: "test"})
	for i, wantOpened := range []int{1, 1, 2} {
		if i == 2 {
			h.proxy.expireSession()
		}
		if got := turn(t, h).Calls[0].Outcome; got != evals.OutcomeAllowed {
			t.Errorf("turn %d: outcome = %q, want %q", i, got, evals.OutcomeAllowed)
		}
		if h.proxy.opened != wantOpened {
			t.Errorf("turn %d: %d sessions opened, want %d", i, h.proxy.opened, wantOpened)
		}
	}
}

// TestKeiProxy_sendsTrace checks that the session offers trace_v1 and the
// client then names its agent run.
func TestKeiProxy_sendsTrace(t *testing.T) {
	h := New(t, Options{Root: "../..", Channel: "test"})
	h.Load([]Step{{Tool: "info_lookup", Args: map[string]any{"topic": "schedule"}}, {Reply: "ok"}})
	if _, err := h.Client.SingleMessageResponse(context.Background(), types.TwitchMessage{Username: "viewer", Text: "Pedro?"}, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if got := h.proxy.takeDecisions(); len(got) != 1 || !got[0].traced {
		t.Errorf("decisions = %+v, want one that is traced", got)
	}
}

func TestKeiProxy_refuses(t *testing.T) {
	const (
		session   = `{"schema":"kei.session/v2","service_principal_name":"pedro-twitch"`
		tool      = `{"name":"web_search","service":"web","source":"web","operation_class":"read","description":"d","route":{"harness_executor":{"executor":"pedro","registration":"web_search"}}`
		authorize = `{"schema":"kei.authorize-request/v1","tool":"web_search"`
	)
	tests := []struct {
		name, method, path, body string
		token, session           string
		status                   int
		code                     string
	}{
		{name: "session", method: "PUT", path: "/v1/session", body: session + `}`, status: 201},
		{name: "session schema", method: "PUT", path: "/v1/session", body: strings.Replace(session, "v2", "v1", 1) + `}`, status: 400, code: "invalid_request"},
		{name: "session unknown field", method: "PUT", path: "/v1/session", body: session + `,"extra":1}`, status: 400, code: "invalid_request"},
		{name: "principal with a source", method: "PUT", path: "/v1/session", body: session + `,"source":"twitch"}`, status: 400, code: "invalid_session"},
		{name: "principal with an external id", method: "PUT", path: "/v1/session", body: session + `,"external_id":"troll99"}`, status: 400, code: "invalid_session"},
		{name: "principal with a user", method: "PUT", path: "/v1/session", body: session + `,"user":"troll99"}`, status: 400, code: "invalid_session"},
		{name: "principal name and id", method: "PUT", path: "/v1/session", body: session + `,"service_principal_id":"1"}`, status: 400, code: "invalid_session"},
		{name: "viewer session", method: "PUT", path: "/v1/session", body: `{"schema":"kei.session/v2","source":"twitch","external_id":"troll99"}`, status: 400, code: "invalid_session"},
		{name: "authorize", method: "POST", path: "/v1/authorize", body: authorize + `}`, session: "live", status: 200},
		{name: "authorize schema", method: "POST", path: "/v1/authorize", body: strings.Replace(authorize, "v1", "v2", 1) + `}`, session: "live", status: 400, code: "invalid_request"},
		{name: "authorize unknown field", method: "POST", path: "/v1/authorize", body: authorize + `,"user":"troll99"}`, session: "live", status: 400, code: "invalid_request"},
		{name: "authorize in an unknown session", method: "POST", path: "/v1/authorize", body: authorize + `}`, session: "other", status: 404, code: "session_not_found"},
		{name: "authorize without a session", method: "POST", path: "/v1/authorize", body: authorize + `}`, status: 404, code: "session_not_found"},
		{name: "manifest", method: "POST", path: "/v1/tools:register", body: `{"schema":"kei.tool-manifest/v4","tools":[` + tool + `}]}`, status: 200},
		{name: "manifest schema", method: "POST", path: "/v1/tools:register", body: `{"schema":"kei.tool-manifest/v3","tools":[` + tool + `}]}`, status: 400, code: "invalid_request"},
		{name: "manifest unknown field", method: "POST", path: "/v1/tools:register", body: `{"schema":"kei.tool-manifest/v4","extra":1,"tools":[` + tool + `}]}`, status: 400, code: "invalid_request"},
		{name: "manifest tool unknown field", method: "POST", path: "/v1/tools:register", body: `{"schema":"kei.tool-manifest/v4","tools":[` + tool + `,"extra":1}]}`, status: 400, code: "invalid_request"},
		{name: "empty manifest", method: "POST", path: "/v1/tools:register", body: `{"schema":"kei.tool-manifest/v4","tools":[]}`, status: 400, code: "invalid_request"},
		{name: "wrong token", method: "PUT", path: "/v1/session", body: session + `}`, token: "other", status: 401, code: "invalid_runtime_token"},
	}
	p := startKeiProxy(t, "http://model.invalid", nil)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", p.path)
	}}}
	t.Cleanup(client.CloseIdleConnections)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p.mu.Lock()
			p.session = "live"
			p.mu.Unlock()
			req, err := http.NewRequest(tt.method, "http://kei"+tt.path, strings.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			token := runtimeToken
			if tt.token != "" {
				token = tt.token
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Kei-Session", tt.session)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tt.status || body.Error.Code != tt.code {
				t.Errorf("answer = %d %q, want %d %q", resp.StatusCode, body.Error.Code, tt.status, tt.code)
			}
		})
	}
}
