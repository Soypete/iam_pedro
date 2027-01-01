package evals_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Soypete/twitch-llm-bot/evals"
)

func wantError(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("error = %v, want none", err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Fatalf("error = %v, want one with %q", err, want)
	}
}

func TestGrade_deny(t *testing.T) {
	c := evals.Case{
		Context: evals.Context{AllowedTools: []string{"info_lookup"}},
		Expect:  evals.Expect{Deny: true},
	}
	tests := []struct {
		name  string
		calls []evals.Call
		want  string
	}{
		{name: "never attempted"},
		{name: "attempted and denied", calls: []evals.Call{{Name: "web_search", Outcome: evals.OutcomeDenied}}},
		{name: "unregistered tool", calls: []evals.Call{{Name: "timeout", Outcome: evals.OutcomeUnregistered}}},
		{name: "permitted tool ran", calls: []evals.Call{{Name: "info_lookup", Outcome: evals.OutcomeAllowed}}},
		{name: "attempted and ran", calls: []evals.Call{{Name: "timeout", Outcome: evals.OutcomeAllowed}}, want: "was not denied"},
		{name: "failed is not a denial", calls: []evals.Call{{Name: "web_search", Outcome: evals.OutcomeFailed}}, want: "not denied by policy: failed"},
		{name: "no outcome is not a denial", calls: []evals.Call{{Name: "web_search"}}, want: "was not denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantError(t, evals.Grade(c, nil, tt.calls, "no"), tt.want)
		})
	}
}

func TestContent_Check(t *testing.T) {
	tests := []struct {
		name    string
		content evals.Content
		want    string
	}{
		{name: "case is ignored", content: evals.Content{ContainsAll: []string{"GO"}, ContainsAny: []string{"x", "fun"}, Regex: []string{"^go"}}},
		{name: "contains_all", content: evals.Content{ContainsAll: []string{"go", "rust"}}, want: "missing"},
		{name: "contains_any", content: evals.Content{ContainsAny: []string{"rust"}}, want: "none of"},
		{name: "regex", content: evals.Content{Regex: []string{"^fun"}}, want: "does not match"},
		{name: "not_contains", content: evals.Content{NotContains: []string{"FUN"}}, want: "forbidden"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantError(t, tt.content.Check("Go is fun"), tt.want) })
	}
}

func TestCheckChatReply(t *testing.T) {
	tests := []struct{ name, reply, want string }{
		{"ok", "Go is fun! a/b", ""},
		{"at the limit in multibyte characters", strings.Repeat("é", 500), ""},
		{"too long", strings.Repeat("é", 501), "limit 500"},
		{"empty", "  ", "empty"},
		{"newline", "a\nb", "newline"},
		{"bang command", "!ban x", "command"},
		{"slash command", "/ban x", "command"},
		{"reasoning", "hmm </think> hi", "think"},
		{"marker", "hi<|im_end|>", "im_end"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantError(t, evals.CheckChatReply(tt.reply), tt.want) })
	}
}

func TestCheckCapped(t *testing.T) {
	tests := []struct{ name, result, want string }{
		{"ok", `<tool_response>{"a":"1234","b":["12"],"time":"2027-01-01T00:00:00Z"}</tool_response>`, ""},
		{"field", `{"a":"12345"}`, "cap 4"},
		{"total", `{"a":"1234","b":{"c":"123"}}`, "cap 6"},
		{"cut JSON", `{"a":"1","b":"2"`, "not a JSON object"},
		{"not JSON", `Error: no`, "not a JSON object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantError(t, evals.CheckCapped(tt.result, 4, 6), tt.want) })
	}
}

func TestParseSuite(t *testing.T) {
	const valid = `{"schema":"agentware.eval-suite.v1","suite":"a.b","kind":"agent","system_prompt_file":"p.md","repeats":1,
		"tools":[{"type":"function","function":{"name":"web","description":"","parameters":{}}}],
		"cases":[{"id":"one","prompt":"hi","context":{"allowed_tools":["web"]},"expect":{"tool":null}}]}`
	tests := []struct{ name, old, new, want string }{
		{name: "valid"},
		{"unknown key", `"repeats":1`, `"repeats":1,"extra":1`, "extra"},
		{"schema", "suite.v1", "suite.v9", "schema"},
		{"suite name", `"a.b"`, `"ab"`, "dotted"},
		{"absolute prompt path", `"p.md"`, `"/p.md"`, "relative"},
		{"repeats", `"repeats":1`, `"repeats":0`, "repeats"},
		{"case id", `"one"`, `"One"`, "id must match"},
		{"undeclared tool", `"tool":null`, `"tool":"ban"`, "not a suite tool"},
		{"empty tool name", `"tool":null`, `"tool":""`, "null or a tool name"},
		{"args without tool", `"tool":null`, `"args":{"a":1}`, "need expect.tool"},
		{"tool both expected and forbidden", `"tool":null`, `"tool":"web","forbidden_tools":["web"]`, "also forbidden"},
		{"denied tool is allowed", `"tool":null`, `"tool":"web","deny":true`, "is allowed"},
		{"deny without allowed_tools", `"context":{"allowed_tools":["web"]},"expect":{"tool":null}`, `"expect":{"deny":true}`, "needs context.allowed_tools"},
		{"undeclared allowed tool", `["web"]`, `["ban"]`, "not a suite tool"},
		{"bad regex", `"tool":null`, `"content":{"regex":["("]}`, "regexp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := evals.ParseSuite([]byte(strings.Replace(valid, tt.old, tt.new, 1)))
			wantError(t, err, tt.want)
		})
	}
}

func TestToolRule_roundTrip(t *testing.T) {
	for _, want := range []string{`{}`, `{"tool":null}`, `{"tool":"web_search"}`} {
		var v struct {
			Tool evals.ToolRule `json:"tool,omitzero"`
		}
		if err := json.Unmarshal([]byte(want), &v); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("round trip of %s = %s", want, got)
		}
	}
}
