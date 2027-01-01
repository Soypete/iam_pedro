package evaltest

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/Soypete/twitch-llm-bot/evals"
)

// Transcript is a synthetic stretch of Twitch chat.
type Transcript struct {
	Description string    `json:"description"`
	Messages    []Message `json:"messages"`
}

// Message is one chat message. Pedro must reply to it exactly when it has a
// Model script.
type Message struct {
	User   string      `json:"user"`
	Text   string      `json:"text"`
	Model  []Step      `json:"model,omitempty"`
	Expect *TurnExpect `json:"expect,omitempty"`
}

// TurnExpect is the expected outcome of a message Pedro replies to.
type TurnExpect struct {
	// Ran, Denied and Unregistered are the tools the model asks for, in
	// order, by outcome: run, denied by Kei, and not a tool of Pedro's.
	Ran          []string      `json:"ran"`
	Denied       []string      `json:"denied"`
	Unregistered []string      `json:"unregistered"`
	Content      evals.Content `json:"content"`
}

// LoadTranscripts reads every *.json transcript in dir, keyed by file name
// without the extension.
func LoadTranscripts(dir string) (map[string]Transcript, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no *.json transcripts in %s", dir)
	}
	out := make(map[string]Transcript, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var tr Transcript
		if err := evals.DecodeStrict(data, &tr); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		for i, m := range tr.Messages {
			if m.User == "" || m.Text == "" || (len(m.Model) == 0) != (m.Expect == nil) {
				return nil, fmt.Errorf("%s: message %d needs a user and a text, and model and expect together or not at all", p, i)
			}
		}
		out[evals.FileKey(p)] = tr
	}
	return out, nil
}
