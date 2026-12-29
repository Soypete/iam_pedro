package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	aw "github.com/haikeilabs/agentware/go/tools"
	"gopkg.in/yaml.v3"
)

// GitHubReadName is the GitHub read template's name.
const GitHubReadName = "github_read"

// GitHub read limits.
const (
	// DefaultGitHubAPI is the public GitHub REST API. No token is sent.
	DefaultGitHubAPI = "https://api.github.com"
	// DefaultGitHubTimeout bounds one GitHub request.
	DefaultGitHubTimeout = 5 * time.Second
	// DefaultGitHubMaxBody caps how much of a GitHub response is read.
	DefaultGitHubMaxBody = 512 << 10
	// DefaultGitHubOutputRunes caps the text returned to the model.
	DefaultGitHubOutputRunes = 4096
	// DefaultGitHubItems is how many pulls, issues or commits are listed.
	DefaultGitHubItems = 5
	// githubUserAgent is a generic client name; GitHub requires one.
	githubUserAgent = "pedro-twitch-bot"
)

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// GitHubAllowlist is the set of public repositories github_read may read,
// from configs/tools/github-allowlist.yaml. Empty denies every repository.
type GitHubAllowlist struct {
	repos map[string]bool
}

// LoadGitHubAllowlist reads the allowlist file. Each entry must be
// "owner/name"; matching is case-insensitive. An empty path is an empty
// allowlist (deny every repository), not an error.
func LoadGitHubAllowlist(path string) (*GitHubAllowlist, error) {
	if strings.TrimSpace(path) == "" {
		return NewGitHubAllowlist()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("github allowlist: %w", err)
	}
	var file struct {
		Repos []string `yaml:"repos"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("github allowlist: %s: %w", path, err)
	}
	return NewGitHubAllowlist(file.Repos...)
}

// NewGitHubAllowlist builds an allowlist from "owner/name" entries.
func NewGitHubAllowlist(repos ...string) (*GitHubAllowlist, error) {
	a := &GitHubAllowlist{repos: map[string]bool{}}
	for _, r := range repos {
		r = strings.TrimSpace(r)
		if !validRepo(r) {
			return nil, fmt.Errorf("github allowlist: %q is not owner/name", r)
		}
		a.repos[strings.ToLower(r)] = true
	}
	return a, nil
}

// Allows reports whether repo is on the allowlist.
func (a *GitHubAllowlist) Allows(repo string) bool {
	return a != nil && a.repos[strings.ToLower(repo)]
}

// Len is the number of allowed repositories.
func (a *GitHubAllowlist) Len() int {
	if a == nil {
		return 0
	}
	return len(a.repos)
}

func validRepo(r string) bool {
	return repoPattern.MatchString(r) && !strings.Contains(r, "..")
}

// GitHubReadConfig configures the GitHub read tool.
type GitHubReadConfig struct {
	Allowlist *GitHubAllowlist
	// BaseURL is the API root. Empty means DefaultGitHubAPI.
	BaseURL string
	// Timeout bounds one request. Zero means DefaultGitHubTimeout.
	Timeout time.Duration
	// MaxBody caps the bytes read from one response. Zero means
	// DefaultGitHubMaxBody.
	MaxBody int64
}

// githubRead reads public, allowlisted repositories through the
// unauthenticated GitHub REST API. It is read-only: GET requests only, and
// no credential is ever sent.
type githubRead struct {
	allow    *GitHubAllowlist
	base     *url.URL
	client   *http.Client
	maxBody  int64
	maxRunes int
	items    int
}

// NewGitHubRead binds the github_read template.
func NewGitHubRead(c *Catalog, cfg GitHubReadConfig) (pedro.SpecTool, error) {
	if cfg.Allowlist == nil {
		return nil, errors.New("tools: github read needs an allowlist (it may be empty)")
	}
	raw := cfg.BaseURL
	if raw == "" {
		raw = DefaultGitHubAPI
	}
	base, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("tools: github base URL %q is invalid", raw)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultGitHubTimeout
	}
	maxBody := cfg.MaxBody
	if maxBody <= 0 {
		maxBody = DefaultGitHubMaxBody
	}
	client := &http.Client{
		Timeout: timeout,
		// Follow a renamed-repo redirect only on the API host.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != base.Host {
				return errors.New("redirect off the GitHub API host")
			}
			return nil
		},
	}
	return c.Bind(GitHubReadName, &githubRead{
		allow:    cfg.Allowlist,
		base:     base,
		client:   client,
		maxBody:  maxBody,
		maxRunes: DefaultGitHubOutputRunes,
		items:    DefaultGitHubItems,
	})
}

type ghItem struct {
	Number int    `json:"number,omitempty"`
	Title  string `json:"title,omitempty"`
	State  string `json:"state,omitempty"`
	URL    string `json:"url,omitempty"`
	Author string `json:"author,omitempty"`
	SHA    string `json:"sha,omitempty"`
	Date   string `json:"date,omitempty"`
}

type ghOut struct {
	Repo   string   `json:"repo"`
	Kind   string   `json:"kind"`
	Readme string   `json:"readme,omitempty"`
	Items  []ghItem `json:"items,omitempty"`
}

// Execute reads args["kind"] from args["repo"]. A repository that is not
// on the allowlist is refused before any request is made.
func (g *githubRead) Execute(ctx context.Context, args map[string]any) (*aw.Result, error) {
	repo := stringArg(args, "repo")
	if !validRepo(repo) {
		return fail("repo must be owner/name"), nil
	}
	if !g.allow.Allows(repo) {
		return fail("repository is not on the allowlist"), nil
	}
	kind := stringArg(args, "kind")
	out := ghOut{Repo: repo, Kind: kind}
	var err error
	switch kind {
	case "readme":
		out.Readme, err = g.readme(ctx, repo)
	case "pulls":
		out.Items, err = g.issues(ctx, repo, "pulls", false)
	case "issues":
		out.Items, err = g.issues(ctx, repo, "issues", true)
	case "commits":
		out.Items, err = g.commits(ctx, repo)
	default:
		return fail("kind must be readme, pulls, issues or commits"), nil
	}
	if err != nil {
		return fail(err.Error()), nil
	}
	g.capItems(&out)
	b, err := json.Marshal(out)
	if err != nil {
		return fail("encode github result"), nil
	}
	return &aw.Result{Success: true, Output: string(b)}, nil
}

// capItems keeps the listed items within the output cap.
func (g *githubRead) capItems(out *ghOut) {
	used := len([]rune(out.Readme))
	for i, it := range out.Items {
		used += len([]rune(it.Title)) + len([]rune(it.URL)) + len([]rune(it.Author)) + len(it.SHA) + len(it.Date)
		if used > g.maxRunes {
			out.Items = out.Items[:i]
			return
		}
	}
}

func (g *githubRead) get(ctx context.Context, path, query, accept string) ([]byte, error) {
	u := *g.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build github request: %w", err)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", githubUserAgent)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, g.maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read github response: %w", err)
	}
	if int64(len(body)) > g.maxBody {
		return nil, errors.New("github response too large")
	}
	return body, nil
}

func (g *githubRead) readme(ctx context.Context, repo string) (string, error) {
	body, err := g.get(ctx, "/repos/"+repo+"/readme", "", "application/vnd.github.raw+json")
	if err != nil {
		return "", err
	}
	return ai.TruncateRunes(strings.ToValidUTF8(string(body), ""), g.maxRunes), nil
}

func (g *githubRead) issues(ctx context.Context, repo, endpoint string, skipPulls bool) ([]ghItem, error) {
	// Ask for a few extra issues: the issues endpoint also lists PRs.
	perPage := g.items
	if skipPulls {
		perPage = g.items * 3
	}
	q := url.Values{"state": {"open"}, "per_page": {fmt.Sprint(perPage)}}
	body, err := g.get(ctx, "/repos/"+repo+"/"+endpoint, q.Encode(), "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		State       string          `json:"state"`
		HTMLURL     string          `json:"html_url"`
		PullRequest json.RawMessage `json:"pull_request"`
		User        struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse github %s: %w", endpoint, err)
	}
	var items []ghItem
	for _, r := range raw {
		if skipPulls && len(r.PullRequest) > 0 {
			continue
		}
		items = append(items, ghItem{
			Number: r.Number,
			Title:  ai.TruncateRunes(r.Title, 200),
			State:  r.State,
			URL:    ai.TruncateRunes(r.HTMLURL, 200),
			Author: ai.TruncateRunes(r.User.Login, 64),
		})
		if len(items) == g.items {
			break
		}
	}
	return items, nil
}

func (g *githubRead) commits(ctx context.Context, repo string) ([]ghItem, error) {
	q := url.Values{"per_page": {fmt.Sprint(g.items)}}
	body, err := g.get(ctx, "/repos/"+repo+"/commits", q.Encode(), "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	var raw []struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
		Commit  struct {
			Message string `json:"message"`
			Author  struct {
				Name string `json:"name"`
				Date string `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse github commits: %w", err)
	}
	var items []ghItem
	for i, r := range raw {
		if i == g.items {
			break
		}
		title, _, _ := strings.Cut(r.Commit.Message, "\n")
		sha := r.SHA
		if len(sha) > 12 {
			sha = sha[:12]
		}
		items = append(items, ghItem{
			SHA:    sha,
			Title:  ai.TruncateRunes(title, 200),
			URL:    ai.TruncateRunes(r.HTMLURL, 200),
			Author: ai.TruncateRunes(r.Commit.Author.Name, 64),
			Date:   ai.TruncateRunes(r.Commit.Author.Date, 32),
		})
	}
	return items, nil
}
