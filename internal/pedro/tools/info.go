package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	aw "github.com/haikeilabs/agentware/go/tools"
	"gopkg.in/yaml.v3"
)

// InfoLookupName is the info lookup template's name.
const InfoLookupName = "info_lookup"

// DefaultInfoOutputRunes caps the facts returned by one lookup.
const DefaultInfoOutputRunes = 2048

// unknownKey is the note for a key the topic does not have; the result
// lists the keys it does have so the model can ask again.
const unknownKey = "unknown key; use one of keys"

// notRecorded is what the model gets when a topic or key has no recorded
// value, so it says it does not know instead of inventing a fact.
const notRecorded = "not recorded yet; say you do not know"

// InfoFact is one fact in a configs/info file. A fact with a Todo and no
// Value is a gap the owner has to fill; it is never returned.
type InfoFact struct {
	Key    string `yaml:"key"`
	Value  string `yaml:"value"`
	Source string `yaml:"source"`
	Todo   string `yaml:"todo"`
}

// InfoTopic is one configs/info/<topic>.yaml file.
type InfoTopic struct {
	Topic       string     `yaml:"topic"`
	Description string     `yaml:"description"`
	Facts       []InfoFact `yaml:"facts"`
}

// LoadInfo reads every *.yaml file in dir. Each file's topic must match its
// file name; each fact needs a key and either a value (with its source) or
// a todo.
func LoadInfo(dir string) (map[string]InfoTopic, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("info: list %s: %w", dir, err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("info: no *.yaml files in %s", dir)
	}
	topics := make(map[string]InfoTopic, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("info: %w", err)
		}
		var t InfoTopic
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&t); err != nil {
			return nil, fmt.Errorf("info: %s: %w", p, err)
		}
		if want := strings.TrimSuffix(filepath.Base(p), ".yaml"); t.Topic != want {
			return nil, fmt.Errorf("info: %s: topic %q must match the file name %q", p, t.Topic, want)
		}
		keys := map[string]bool{}
		for i, f := range t.Facts {
			switch {
			case f.Key == "":
				return nil, fmt.Errorf("info: %s: fact %d has no key", p, i)
			case keys[f.Key]:
				return nil, fmt.Errorf("info: %s: duplicate key %q", p, f.Key)
			case f.Value == "" && f.Todo == "":
				return nil, fmt.Errorf("info: %s: fact %q needs a value or a todo", p, f.Key)
			case f.Value != "" && f.Todo != "":
				return nil, fmt.Errorf("info: %s: fact %q has both a value and a todo", p, f.Key)
			case f.Value != "" && f.Source == "":
				return nil, fmt.Errorf("info: %s: fact %q needs a source", p, f.Key)
			}
			keys[f.Key] = true
		}
		topics[t.Topic] = t
	}
	return topics, nil
}

// infoLookup answers questions from the configs/info facts. It is
// read-only: it only reads facts loaded at startup.
type infoLookup struct {
	topics   map[string]InfoTopic
	maxRunes int
}

// NewInfoLookup binds the info_lookup template to the facts in topics. The
// template's topic enum must list exactly the loaded topics.
func NewInfoLookup(c *Catalog, topics map[string]InfoTopic) (pedro.SpecTool, error) {
	spec, ok := c.Spec(InfoLookupName)
	if !ok {
		return nil, fmt.Errorf("tools: no template named %q", InfoLookupName)
	}
	enum, err := topicEnum(spec.Parameters, "topic")
	if err != nil {
		return nil, err
	}
	loaded := make([]string, 0, len(topics))
	for name := range topics {
		loaded = append(loaded, name)
	}
	sort.Strings(loaded)
	if !slices.Equal(enum, loaded) {
		return nil, fmt.Errorf("tools: info_lookup topic enum %v does not match the info files %v", enum, loaded)
	}
	return c.Bind(InfoLookupName, &infoLookup{topics: topics, maxRunes: DefaultInfoOutputRunes})
}

// topicEnum is the sorted enum of the topic parameter named param.
func topicEnum(params map[string]any, param string) ([]string, error) {
	props, _ := params["properties"].(map[string]any)
	topic, _ := props[param].(map[string]any)
	raw, ok := topic["enum"].([]any)
	if !ok {
		return nil, fmt.Errorf("tools: template parameter %q needs a topic enum", param)
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("tools: the enum of template parameter %q must be strings", param)
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

type infoFactOut struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type infoOut struct {
	Topic string        `json:"topic"`
	Facts []infoFactOut `json:"facts,omitempty"`
	Note  string        `json:"note,omitempty"`
	// Keys lists the topic's recorded keys when the requested key is
	// unknown.
	Keys []string `json:"keys,omitempty"`
}

// Execute returns the recorded facts for args["topic"], or the single fact
// args["key"]. Gaps (todo facts) are never returned. An unknown key gets
// the topic's recorded keys back instead of facts.
func (l *infoLookup) Execute(_ context.Context, args map[string]any) (*aw.Result, error) {
	name := stringArg(args, "topic")
	if name == "" {
		return fail("topic is required"), nil
	}
	topic, ok := l.topics[name]
	if !ok {
		return fail("unknown topic"), nil
	}
	key := stringArg(args, "key")
	out := infoOut{Topic: name}
	if key != "" && !slices.ContainsFunc(topic.Facts, func(f InfoFact) bool { return f.Key == key }) {
		out.Note = unknownKey
		for _, f := range topic.Facts {
			if f.Value != "" {
				out.Keys = append(out.Keys, f.Key)
			}
		}
		return jsonResult(out), nil
	}
	budget := newRuneBudget(l.maxRunes)
	for _, f := range topic.Facts {
		if f.Value == "" || (key != "" && f.Key != key) {
			continue
		}
		value := ai.TruncateRunes(f.Value, l.maxRunes)
		if !budget.take(f.Key, value) {
			break
		}
		out.Facts = append(out.Facts, infoFactOut{Key: f.Key, Value: value})
	}
	if len(out.Facts) == 0 {
		out.Note = notRecorded
	}
	return jsonResult(out), nil
}
