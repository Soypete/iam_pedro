package evaltest

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/haikeilabs/agentware/go/kei/runtimesocket"
)

const (
	runtimeToken     = "eval-runtime-token"
	servicePrincipal = "pedro-twitch"
	sessionID        = "eval-session"
)

// authorization is one decision the fake kei-proxy made.
type authorization struct {
	tool       string
	argsDigest string
	allowed    bool
}

// keiProxy is a fake kei-proxy runtime socket. The pinned Agentware module
// keeps its own fake in _test.go files, so this one speaks the same routes
// and schemas. Like the real daemon it denies by default: a tool runs only if
// it is in the registered manifest and permitted, in a session opened for
// Pedro's service principal.
type keiProxy struct {
	path      string
	endpoint  string   // model endpoint in the agent's profile
	permitted []string // nil permits every registered tool

	mu         sync.Mutex
	registered []string
	decisions  []authorization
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
	t.Cleanup(func() { _ = srv.Close() })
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
	var manifest struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&manifest); err != nil || len(manifest.Tools) == 0 {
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
	var body map[string]any
	// A viewer must never become the Kei identity, so only the principal
	// gets a session.
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["service_principal_name"] != servicePrincipal {
		refuse(w, http.StatusForbidden, "unexpected_identity")
		return
	}
	respond(w, http.StatusOK, map[string]any{"schema": runtimesocket.SessionSchema, "session_id": sessionID})
}

func (p *keiProxy) authorize(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tool       string `json:"tool"`
		ArgsDigest string `json:"tool_args_digest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Header.Get(runtimesocket.SessionHeader) != sessionID {
		refuse(w, http.StatusBadRequest, runtimesocket.InvalidRequest)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	allowed := slices.Contains(p.registered, body.Tool) &&
		(p.permitted == nil || slices.Contains(p.permitted, body.Tool))
	p.decisions = append(p.decisions, authorization{tool: body.Tool, argsDigest: body.ArgsDigest, allowed: allowed})
	decision := "deny"
	if allowed {
		decision = "allow"
	}
	respond(w, http.StatusOK, map[string]any{
		"schema": runtimesocket.AuthorizeResponseSchema, "decision": decision, "policy_id": "eval-policy",
	})
}

// permits reports whether the proxy allowed tool with exactly these arguments.
func (p *keiProxy) permits(tool, argsDigest string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.decisions, authorization{tool: tool, argsDigest: argsDigest, allowed: true})
}

func refuse(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]any{"error": map[string]any{"code": code}})
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
