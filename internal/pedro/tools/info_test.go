package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadInfo_repoFiles(t *testing.T) {
	topics, err := LoadInfo(filepath.Join(repoConfigs, "info"))
	if err != nil {
		t.Fatalf("LoadInfo(configs/info) error = %v", err)
	}
	if _, err := NewInfoLookup(repoCatalog(t), topics); err != nil {
		t.Fatalf("NewInfoLookup() error = %v (template enum and info files must agree)", err)
	}
}

func writeInfo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadInfo_rejects(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{name: "topic mismatch", body: "topic: other\nfacts: []\n", wantErr: "match the file name"},
		{name: "unknown field", body: "topic: links\nbogus: 1\n", wantErr: "bogus"},
		{name: "no key", body: "topic: links\nfacts:\n  - value: x\n    source: s\n", wantErr: "no key"},
		{name: "no value or todo", body: "topic: links\nfacts:\n  - key: a\n", wantErr: "value or a todo"},
		{name: "value and todo", body: "topic: links\nfacts:\n  - key: a\n    value: x\n    source: s\n    todo: y\n", wantErr: "both"},
		{name: "no source", body: "topic: links\nfacts:\n  - key: a\n    value: x\n", wantErr: "source"},
		{name: "duplicate key", body: "topic: links\nfacts:\n  - key: a\n    todo: x\n  - key: a\n    todo: y\n", wantErr: "duplicate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadInfo(writeInfo(t, map[string]string{"links.yaml": tt.body}))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadInfo() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestNewInfoLookup_enumMustMatchFiles(t *testing.T) {
	topics := map[string]InfoTopic{"links": {Topic: "links"}}
	if _, err := NewInfoLookup(repoCatalog(t), topics); err == nil {
		t.Fatal("NewInfoLookup() error = nil with missing topics")
	}
}

func TestInfoLookup_Execute(t *testing.T) {
	topics := map[string]InfoTopic{
		"links":    {Topic: "links", Facts: []InfoFact{{Key: "youtube", Value: "https://youtube.com/@soypetetech", Source: "faq"}, {Key: "forge", Todo: "owner: confirm"}}},
		"podcast":  {Topic: "podcast", Facts: []InfoFact{{Key: "name", Todo: "owner: name"}}},
		"projects": {Topic: "projects"},
		"schedule": {Topic: "schedule"},
	}
	tool, err := NewInfoLookup(repoCatalog(t), topics)
	if err != nil {
		t.Fatalf("NewInfoLookup() error = %v", err)
	}
	tests := []struct {
		name      string
		args      map[string]any
		wantOK    bool
		wantKeys  []string
		wantNote  bool
		wantValid []string
		forbidden string
	}{
		{name: "topic", args: map[string]any{"topic": "links"}, wantOK: true, wantKeys: []string{"youtube"}, forbidden: "owner"},
		{name: "one key", args: map[string]any{"topic": "links", "key": "youtube"}, wantOK: true, wantKeys: []string{"youtube"}},
		{name: "todo key is a gap", args: map[string]any{"topic": "links", "key": "forge"}, wantOK: true, wantNote: true, forbidden: "owner"},
		{name: "unknown key lists the recorded keys", args: map[string]any{"topic": "links", "key": "tiktok"}, wantOK: true, wantNote: true, wantValid: []string{"youtube"}, forbidden: "forge"},
		{name: "all todo", args: map[string]any{"topic": "podcast"}, wantOK: true, wantNote: true, forbidden: "owner"},
		{name: "unknown topic", args: map[string]any{"topic": "secrets"}},
		{name: "no topic", args: map[string]any{}},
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
			var out infoOut
			if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
				t.Fatalf("output is not JSON: %v", err)
			}
			var keys []string
			for _, f := range out.Facts {
				keys = append(keys, f.Key)
			}
			if strings.Join(keys, ",") != strings.Join(tt.wantKeys, ",") {
				t.Errorf("keys = %v, want %v", keys, tt.wantKeys)
			}
			if strings.Join(out.Keys, ",") != strings.Join(tt.wantValid, ",") {
				t.Errorf("valid keys = %v, want %v", out.Keys, tt.wantValid)
			}
			if (out.Note != "") != tt.wantNote {
				t.Errorf("note = %q, want note %v", out.Note, tt.wantNote)
			}
			if tt.forbidden != "" && strings.Contains(res.Output, tt.forbidden) {
				t.Errorf("output leaks a todo: %s", res.Output)
			}
		})
	}
}
