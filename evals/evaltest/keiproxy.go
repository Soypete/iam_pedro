package evaltest

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/Soypete/twitch-llm-bot/evals"
	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
	"github.com/haikeilabs/agentware/go/toolspec"
)

const (
	runtimeToken     = "eval-runtime-token"
	servicePrincipal = "pedro-twitch"
	// invalidSession is the daemon code for an identity it opens no session
	// for. The SDK documents it but exports no constant.
	invalidSession = "invalid_session"
)

// decision is one authorize answer of the fake kei-proxy.
type decision struct {
	tool       string
	argsDigest string
	allowed    bool
	traced     bool // the request named its agent run
	delegated  bool // a tool made the call, not the model
}

// keiProxy is a fake kei-proxy runtime socket. The pinned Agentware module
// keeps its own fake in _test.go files, so this one speaks the same routes,
// schemas and error codes. Like the real daemon it rejects unknown fields and
// denies by default: a tool runs only if it is in the registered manifest and
// permitted, in a live session of Pedro's service principal.
type keiProxy struct {
	path      string
	endpoint  string   // model endpoint in the agent's profile
	permitted []string // nil permits every registered tool
	stop      func()

	mu         sync.Mutex
	registered []string
	session    string // the live session; empty when none
	opened     int    // sessions opened so far
	decisions  []decision
}

func startKeiProxy(t testing.TB, endpoint string, permitted []string) *keiProxy {
	t.Helper()
	// macOS caps socket paths near 104 bytes; t.TempDir() is too long.
	dir, err := os.MkdirTemp("", "kei-")
	if err != nil {
		t.Fatalf("make socket directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := &keiProxy{path: filepath.Join(dir, "rt.sock"), endpoint: endpoint, permitted: permitted}
	ln, err := net.Listen("unix", p.path)
	if err != nil {
		t.Fatalf("listen on the fake kei-proxy socket: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/agent-config", p.agentConfig)
	mux.HandleFunc("POST /v1/tools:register", p.register)
	mux.HandleFunc("PUT /v1/session", p.openSession)
	mux.HandleFunc("POST /v1/authorize", p.authorize)
	srv := &http.Server{Handler: requireToken(mux)}
	go func() { _ = srv.Serve(ln) }()
	p.stop = func() { _ = srv.Close() }
	t.Cleanup(p.stop)
	return p
}

func requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+runtimeToken {
			refuse(w, http.StatusUnauthorized, "invalid_runtime_token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *keiProxy) agentConfig(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, map[string]any{
		"schema":     runtimesocket.AgentConfigSchema,
		"connectors": []any{},
		"model_profile": map[string]any{
			"profile_id": "eval-profile", "status": "active", "model": ModelName, "endpoint": p.endpoint,
		},
	})
}

func (p *keiProxy) register(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		refuse(w, http.StatusBadRequest, runtimesocket.InvalidRequest)
		return
	}
	// The SDK's own parser: v4 only, unknown fields rejected.
	manifest, err := toolspec.ParseManifestV4(data)
	if err != nil || len(manifest.Tools) == 0 {
		refuse(w, http.StatusBadRequest, runtimesocket.InvalidRequest)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.registered = nil
	for _, tool := range manifest.Tools {
		p.registered = append(p.registered, tool.Name)
	}
	respond(w, http.StatusOK, map[string]any{})
}

func (p *keiProxy) openSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Schema        string `json:"schema"`
		PrincipalName string `json:"service_principal_name"`
		PrincipalID   string `json:"service_principal_id"`
		User          any    `json:"user"`
		Source        string `json:"source"`
		ExternalID    string `json:"external_id"`
	}
	if err := decodeStrict(r, &body); err != nil || body.Schema != runtimesocket.SessionSchema {
		refuse(w, http.StatusBadRequest, runtimesocket.InvalidRequest)
		return
	}
	// A viewer must never become the Kei identity: only the principal, named
	// alone, gets a session.
	if body.PrincipalName != servicePrincipal || body.PrincipalID != "" ||
		body.User != nil || body.Source != "" || body.ExternalID != "" {
		refuse(w, http.StatusBadRequest, invalidSession)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened++
	p.session = fmt.Sprintf("eval-session-%d", p.opened)
	respond(w, http.StatusCreated, map[string]any{
		"schema": runtimesocket.SessionSchema, "session_id": p.session,
		"features": []string{runtimesocket.TraceFeature},
	})
}

// expireSession ends the live session, as a daemon restart does.
func (p *keiProxy) expireSession() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.session = ""
}

func (p *keiProxy) authorize(w http.ResponseWriter, r *http.Request) {
	// The fields the daemon accepts for a tool the harness runs itself. Only
	// connector tools may send a connector, tool_args or tool_context.
	var body struct {
		Schema          string `json:"schema"`
		Tool            string `json:"tool"`
		Action          string `json:"action"`
		Resource        string `json:"resource"`
		SpanID          string `json:"span_id"`
		ParentSpan      string `json:"parent_span"`
		DelegationDepth int    `json:"delegation_depth"`
		Framework       string `json:"framework"`
		ArgsDigest      string `json:"tool_args_digest"`
		BindingVersion  string `json:"binding_version"`
		Trace           *struct {
			RunID       string `json:"agent_run_id"`
			ParentRunID string `json:"parent_agent_run_id"`
			Linkage     string `json:"linkage"`
		} `json:"trace"`
	}
	if err := decodeStrict(r, &body); err != nil || body.Schema != runtimesocket.AuthorizeRequestSchema || body.Tool == "" {
		refuse(w, http.StatusBadRequest, runtimesocket.InvalidRequest)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session == "" || r.Header.Get(runtimesocket.SessionHeader) != p.session {
		refuse(w, http.StatusNotFound, runtimesocket.SessionNotFound)
		return
	}
	d := decision{
		tool: body.Tool, argsDigest: body.ArgsDigest,
		allowed: slices.Contains(p.registered, body.Tool) && (p.permitted == nil || slices.Contains(p.permitted, body.Tool)),
		traced:  body.Trace != nil && body.Trace.RunID != "",

		delegated: body.DelegationDepth > 0,
	}
	p.decisions = append(p.decisions, d)
	answer := "deny"
	if d.allowed {
		answer = "allow"
	}
	respond(w, http.StatusOK, map[string]any{
		"schema": runtimesocket.AuthorizeResponseSchema, "decision": answer, "policy_id": "eval-policy",
	})
}

// takeDecisions returns the decisions since the last call, in order.
func (p *keiProxy) takeDecisions() []decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	taken := p.decisions
	p.decisions = nil
	return taken
}

// decodeStrict decodes the request body and rejects unknown fields.
func decodeStrict(r *http.Request, v any) error {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return evals.DecodeStrict(data, v)
}

func refuse(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]any{"error": map[string]any{"code": code}})
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
