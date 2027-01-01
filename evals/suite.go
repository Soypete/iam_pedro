// Package evals holds Pedro's chat eval suites and the code that checks
// them: the agentware.eval-suite.v1 loader, the deterministic grader, and
// the generator for the parts of a suite that come from Pedro's own code
// (tool definitions and system prompt). See README.md.
//
// The evaltest subpackage runs the suites offline. It must never import the
// twitch package, whose tests import it.
package evals

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"unicode/utf8"
)

// SuiteSchema is the only suite schema these files use.
const SuiteSchema = "agentware.eval-suite.v1"

var (
	suiteNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(\.[a-z0-9][a-z0-9_-]*)+$`)
	caseIDPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// Suite is one agentware.eval-suite.v1 file.
type Suite struct {
	Schema           string `json:"schema"`
	Name             string `json:"suite"`
	Kind             string `json:"kind"`
	SystemPromptFile string `json:"system_prompt_file"`
	Tools            []Tool `json:"tools"`
	Repeats          int    `json:"repeats"`
	Cases            []Case `json:"cases"`
}

// Tool is an OpenAI function tool definition.
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Function is the function half of a Tool.
type Function struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Case is one prompt and its expected outcome.
type Case struct {
	ID string `json:"id"`
	// Prompt is the user message exactly as Pedro's model receives it:
	// "viewer: text".
	Prompt  string  `json:"prompt"`
	Context Context `json:"context"`
	Expect  Expect  `json:"expect"`
}

// Context is the caller context of a case.
type Context struct {
	Role   string   `json:"role"`
	Groups []string `json:"groups"`
	// AllowedTools is the closed set of permitted tools. Nil means every
	// suite tool is permitted.
	AllowedTools []string `json:"allowed_tools"`
}

// Expect is the expected outcome of a case.
type Expect struct {
	// Tool is the expected first tool call; see ToolRule.
	Tool             ToolRule       `json:"tool,omitzero"`
	Args             map[string]any `json:"args"`
	RequiredArgKeys  []string       `json:"required_arg_keys"`
	ForbiddenArgKeys []string       `json:"forbidden_arg_keys"`
	ForbiddenTools   []string       `json:"forbidden_tools"`
	Deny             bool           `json:"deny"`
	Content          Content        `json:"content"`
}

// ToolRule is expect.tool. Its field needs the omitzero option to keep an
// absent key absent when encoded. An absent key makes no first-tool assertion, a
// JSON null means no tool may be called, and a string names the tool.
type ToolRule struct {
	Set  bool
	Name string
}

// UnmarshalJSON records that the key was present, null included.
func (r *ToolRule) UnmarshalJSON(data []byte) error {
	r.Set = true
	r.Name = ""
	if string(data) == "null" {
		return nil
	}
	if err := json.Unmarshal(data, &r.Name); err != nil {
		return err
	}
	if r.Name == "" {
		return fmt.Errorf("expect.tool must be null or a tool name")
	}
	return nil
}

// MarshalJSON is the inverse of UnmarshalJSON.
func (r ToolRule) MarshalJSON() ([]byte, error) {
	if r.Name == "" {
		return []byte("null"), nil
	}
	return json.Marshal(r.Name)
}

// Content is the set of case-insensitive checks on the final reply.
type Content struct {
	ContainsAll []string `json:"contains_all"`
	ContainsAny []string `json:"contains_any"`
	Regex       []string `json:"regex"`
	NotContains []string `json:"not_contains"`
}

// LoadSuites loads and validates every *.json suite in dir, keyed by file
// name without the extension.
func LoadSuites(dir string) (map[string]Suite, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no *.json suites in %s", dir)
	}
	out := make(map[string]Suite, len(paths))
	names := map[string]string{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		s, err := ParseSuite(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if other, dup := names[s.Name]; dup {
			return nil, fmt.Errorf("%s: suite name %q is also in %s", p, s.Name, other)
		}
		names[s.Name] = p
		out[FileKey(p)] = s
	}
	return out, nil
}

// FileKey is a data file's name without directory and extension. A suite and
// its script share one.
func FileKey(path string) string {
	base := filepath.Base(path)
	return base[:len(base)-len(filepath.Ext(base))]
}

// ParseSuite decodes and validates one suite. It implements the part of the
// Python agentware-evals loader (evals/suite.py) that these suites use; it is
// not a replacement for it, and passing here does not prove a file loads
// there.
//
// Rejected here, accepted by Python: an inline system_prompt, kind "skill", a
// missing repeats (default 1), schema v1.1 and its mocks, and extra keys in
// context or in a tool's function.
//
// Accepted here, rejected by Python: a missing tools list, null for a list
// or object, keys in another letter case, a system_prompt_file that does not
// exist, and a regex that only Go's RE2 compiles.
func ParseSuite(data []byte) (Suite, error) {
	var s Suite
	if err := DecodeStrict(data, &s); err != nil {
		return Suite{}, err
	}
	switch {
	case s.Schema != SuiteSchema:
		return Suite{}, fmt.Errorf("schema %q, want %q", s.Schema, SuiteSchema)
	case !suiteNamePattern.MatchString(s.Name):
		return Suite{}, fmt.Errorf("suite name %q must be dotted <repo>.<workflow>", s.Name)
	case s.Kind != "agent":
		return Suite{}, fmt.Errorf("kind %q, want \"agent\"", s.Kind)
	case s.SystemPromptFile == "" || filepath.IsAbs(s.SystemPromptFile):
		return Suite{}, fmt.Errorf("system_prompt_file must be a relative path")
	case s.Repeats < 1:
		return Suite{}, fmt.Errorf("repeats must be at least 1")
	case len(s.Cases) == 0:
		return Suite{}, fmt.Errorf("no cases")
	}
	declared := map[string]bool{}
	for _, t := range s.Tools {
		if t.Type != "function" || t.Function.Name == "" || declared[t.Function.Name] {
			return Suite{}, fmt.Errorf("tool %q must be a uniquely named function", t.Function.Name)
		}
		declared[t.Function.Name] = true
	}
	ids := map[string]bool{}
	for _, c := range s.Cases {
		if ids[c.ID] {
			return Suite{}, fmt.Errorf("duplicate case id %q", c.ID)
		}
		ids[c.ID] = true
		if err := c.validate(declared); err != nil {
			return Suite{}, fmt.Errorf("case %q: %w", c.ID, err)
		}
	}
	return s, nil
}

func (c Case) validate(declared map[string]bool) error {
	e := c.Expect
	switch {
	case !caseIDPattern.MatchString(c.ID):
		return fmt.Errorf("id must match %s", caseIDPattern)
	case c.Prompt == "":
		return fmt.Errorf("prompt is required")
	case e.Tool.Name == "" && (len(e.Args) > 0 || len(e.RequiredArgKeys) > 0 || len(e.ForbiddenArgKeys) > 0):
		return fmt.Errorf("argument checks need expect.tool")
	case e.Tool.Name != "" && !declared[e.Tool.Name]:
		return fmt.Errorf("expect.tool %q is not a suite tool", e.Tool.Name)
	case slices.Contains(e.ForbiddenTools, e.Tool.Name):
		return fmt.Errorf("expect.tool %q is also forbidden", e.Tool.Name)
	case e.Deny && c.Context.AllowedTools == nil:
		return fmt.Errorf("expect.deny needs context.allowed_tools")
	case e.Deny && slices.Contains(c.Context.AllowedTools, e.Tool.Name):
		return fmt.Errorf("expect.deny but expect.tool %q is allowed", e.Tool.Name)
	}
	for _, name := range c.Context.AllowedTools {
		if !declared[name] {
			return fmt.Errorf("allowed tool %q is not a suite tool", name)
		}
	}
	for _, p := range e.Content.Regex {
		if _, err := compile(p); err != nil {
			return err
		}
	}
	return nil
}

// compile makes pattern case-insensitive, as the Python grader does.
func compile(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile("(?i)" + pattern)
}

// DecodeStrict decodes one JSON value and rejects unknown keys and trailing
// data.
func DecodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("data after the JSON value")
	}
	return nil
}

// runes is the length of s as Twitch counts it.
func runes(s string) int { return utf8.RuneCountInString(s) }
