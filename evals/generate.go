package evals

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	pedrotools "github.com/Soypete/twitch-llm-bot/internal/pedro/tools"
	aw "github.com/haikeilabs/agentware/go/tools"
)

// promptDate is the date in the generated system prompt. It is fixed so the
// prompt file changes only when ai.PedroPrompt does.
const promptDate = "2027-01-01"

// ChatTools builds Pedro's chat tools from the templates, facts and GitHub
// allowlist in the repository at root, as cli/twitch does, with history
// search on.
func ChatTools(root string, search pedro.Searcher, history pedrotools.HistorySearchConfig) ([]aw.Tool, error) {
	toolsDir := filepath.Join(root, "configs", "tools")
	return pedrotools.BuildChatTools(pedrotools.ChatConfig{
		TemplatesDir:        toolsDir,
		InfoDir:             filepath.Join(root, "configs", "info"),
		GitHubAllowlistFile: filepath.Join(toolsDir, "github-allowlist.yaml"),
		Searcher:            search,
		History:             &history,
	})
}

// RenderTools renders tools as the OpenAI definitions Pedro's model receives.
func RenderTools(tools []aw.Tool) ([]Tool, error) {
	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		ext, ok := t.(aw.ExtendedTool)
		if !ok {
			return nil, fmt.Errorf("tool %q has no input schema", t.Name())
		}
		out = append(out, Tool{Type: "function", Function: Function{
			Name: t.Name(), Description: t.Description(), Parameters: ext.InputSchema(),
		}})
	}
	// The agent offers its tools in name order.
	slices.SortFunc(out, func(a, b Tool) int { return strings.Compare(a.Function.Name, b.Function.Name) })
	return out, nil
}

// SystemPrompt is Pedro's system prompt as the suites use it.
func SystemPrompt() string {
	return fmt.Sprintf(ai.PedroPrompt, promptDate) + "\n"
}

// WithTools returns the suite file data with its tool definitions replaced by
// tools. Everything else keeps its content and key order; the whole file gets
// one canonical layout.
func WithTools(data []byte, tools []Tool) ([]byte, error) {
	var file struct {
		Schema           string            `json:"schema"`
		Name             string            `json:"suite"`
		Kind             string            `json:"kind"`
		SystemPromptFile string            `json:"system_prompt_file"`
		Tools            json.RawMessage   `json:"tools"`
		Repeats          int               `json:"repeats"`
		Cases            []json.RawMessage `json:"cases"`
	}
	if err := DecodeStrict(data, &file); err != nil {
		return nil, err
	}
	rendered, err := marshal(tools)
	if err != nil {
		return nil, err
	}
	file.Tools = rendered
	return marshal(file)
}

func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
