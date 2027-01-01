package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoadGitHubAllowlist_repoFileIsEmpty(t *testing.T) {
	a, err := LoadGitHubAllowlist(filepath.Join(repoConfigs, "tools", "github-allowlist.yaml"))
	if err != nil {
		t.Fatalf("LoadGitHubAllowlist() error = %v", err)
	}
	if a.Len() != 0 {
		t.Fatalf("repo allowlist has %d repos; it must ship empty (deny all)", a.Len())
	}
}

func TestLoadGitHubAllowlist(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
		allows  string
	}{
		{name: "entries", body: "repos:\n  - Soypete/iam_pedro\n", allows: "soypete/IAM_PEDRO"},
		{name: "bad entry", body: "repos:\n  - not-a-repo\n", wantErr: true},
		{name: "dot dot", body: "repos:\n  - a/..\n", wantErr: true},
		{name: "bad yaml", body: "repos: [", wantErr: true},
		{name: "typo key", body: "repo:\n  - Soypete/iam_pedro\n", wantErr: true},
		{name: "empty file", body: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "allow.yaml")
			if err := os.WriteFile(p, []byte(tt.body), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := LoadGitHubAllowlist(p)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.allows != "" && !a.Allows(tt.allows) {
				t.Errorf("Allows(%q) = false", tt.allows)
			}
		})
	}
	if a, err := LoadGitHubAllowlist(""); err != nil || a.Len() != 0 {
		t.Errorf("empty path: allowlist len %d, error %v; want an empty allowlist", a.Len(), err)
	}
	if _, err := LoadGitHubAllowlist(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: error = nil")
	}
}

// githubServer fakes the GitHub API and counts requests.
func githubServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("a credential was sent to GitHub")
		}
		if r.Header.Get("User-Agent") == "" {
			t.Error("no User-Agent")
		}
		switch r.URL.Path {
		case "/repos/Soypete/iam_pedro/readme":
			_, _ = w.Write([]byte("# Pedro\n" + strings.Repeat("r", DefaultGitHubOutputRunes*2)))
		case "/repos/Soypete/iam_pedro/pulls":
			_, _ = w.Write([]byte(`[{"number":1,"title":"tools","state":"open","html_url":"https://github.com/Soypete/iam_pedro/pull/1","user":{"login":"soypete"}}]`))
		case "/repos/Soypete/iam_pedro/issues":
			_, _ = w.Write([]byte(`[{"number":2,"title":"a pr","pull_request":{}},{"number":3,"title":"a bug","state":"open","user":{"login":"v"}}]`))
		case "/repos/Soypete/iam_pedro/commits":
			_, _ = w.Write([]byte(`[{"sha":"0123456789abcdef","commit":{"message":"feat: x\n\nbody","author":{"name":"P","date":"2026-12-28T00:00:00Z"}}}]`))
		case "/repos/Soypete/big/readme":
			_, _ = w.Write([]byte(strings.Repeat("b", 32<<10)))
		case "/repos/Soypete/slow/readme":
			time.Sleep(200 * time.Millisecond)
		case "/repos/Soypete/away/readme":
			http.Redirect(w, r, "https://example.com/elsewhere", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An empty allowlist (the shipped default) denies every repository and
// makes no request.
func TestGitHubRead_emptyAllowlistDenies(t *testing.T) {
	var hits atomic.Int32
	srv := githubServer(t, &hits)
	empty, _ := NewGitHubAllowlist()
	tool, err := NewGitHubRead(repoCatalog(t), GitHubReadConfig{Allowlist: empty, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewGitHubRead() error = %v", err)
	}
	for _, kind := range []string{"readme", "pulls", "issues", "commits"} {
		res, err := tool.Execute(context.Background(), map[string]any{"repo": "Soypete/iam_pedro", "kind": kind})
		if err != nil || res.Success {
			t.Errorf("%s: Execute() = %+v, %v; want a denial", kind, res, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("GitHub got %d requests; an empty allowlist must make none", hits.Load())
	}
}

func TestGitHubRead_Execute(t *testing.T) {
	var hits atomic.Int32
	srv := githubServer(t, &hits)
	allow, _ := NewGitHubAllowlist("Soypete/iam_pedro", "Soypete/big", "Soypete/slow", "Soypete/away", "Soypete/missing")
	tool, err := NewGitHubRead(repoCatalog(t), GitHubReadConfig{
		Allowlist: allow, BaseURL: srv.URL, Timeout: 50 * time.Millisecond, MaxBody: 16 << 10,
	})
	if err != nil {
		t.Fatalf("NewGitHubRead() error = %v", err)
	}
	tests := []struct {
		name      string
		args      map[string]any
		wantOK    bool
		wantItems int
		check     func(t *testing.T, out ghOut)
	}{
		{name: "readme capped", args: map[string]any{"repo": "Soypete/iam_pedro", "kind": "readme"}, wantOK: true, check: func(t *testing.T, out ghOut) {
			if !strings.HasPrefix(out.Readme, "# Pedro") || len([]rune(out.Readme)) > DefaultGitHubOutputRunes {
				t.Errorf("readme = %d runes", len([]rune(out.Readme)))
			}
		}},
		{name: "pulls", args: map[string]any{"repo": "Soypete/iam_pedro", "kind": "pulls"}, wantOK: true, wantItems: 1},
		{name: "issues skip pull requests", args: map[string]any{"repo": "Soypete/iam_pedro", "kind": "issues"}, wantOK: true, wantItems: 1, check: func(t *testing.T, out ghOut) {
			if out.Items[0].Number != 3 {
				t.Errorf("issue = %d, want 3", out.Items[0].Number)
			}
		}},
		{name: "allowlist matches any case (fake API is case-sensitive)", args: map[string]any{"repo": "soypete/IAM_PEDRO", "kind": "commits"}, wantOK: false},
		{name: "commits exact case", args: map[string]any{"repo": "Soypete/iam_pedro", "kind": "commits"}, wantOK: true, wantItems: 1, check: func(t *testing.T, out ghOut) {
			if out.Items[0].SHA != "0123456789ab" || out.Items[0].Title != "feat: x" {
				t.Errorf("commit = %+v", out.Items[0])
			}
		}},
		{name: "body too large", args: map[string]any{"repo": "Soypete/big", "kind": "readme"}},
		{name: "timeout", args: map[string]any{"repo": "Soypete/slow", "kind": "readme"}},
		{name: "redirect off host", args: map[string]any{"repo": "Soypete/away", "kind": "readme"}},
		{name: "not found", args: map[string]any{"repo": "Soypete/missing", "kind": "readme"}},
		{name: "not allowlisted", args: map[string]any{"repo": "golang/go", "kind": "readme"}},
		{name: "bad repo", args: map[string]any{"repo": "../../etc", "kind": "readme"}},
		{name: "bad kind", args: map[string]any{"repo": "Soypete/iam_pedro", "kind": "write"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := tool.Execute(context.Background(), tt.args)
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if res.Success != tt.wantOK {
				t.Fatalf("Success = %v, want %v (%+v)", res.Success, tt.wantOK, res)
			}
			if !tt.wantOK {
				return
			}
			var out ghOut
			if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
				t.Fatalf("output is not JSON: %v", err)
			}
			if len(out.Items) != tt.wantItems {
				t.Errorf("items = %d, want %d", len(out.Items), tt.wantItems)
			}
			if tt.check != nil {
				tt.check(t, out)
			}
		})
	}
}

func TestNewGitHubRead_config(t *testing.T) {
	c := repoCatalog(t)
	if _, err := NewGitHubRead(c, GitHubReadConfig{}); err == nil {
		t.Error("no allowlist: error = nil")
	}
	empty, _ := NewGitHubAllowlist()
	if _, err := NewGitHubRead(c, GitHubReadConfig{Allowlist: empty, BaseURL: "::"}); err == nil {
		t.Error("bad base URL: error = nil")
	}
}
