package evaltest

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/Soypete/twitch-llm-bot/evals"
	"github.com/Soypete/twitch-llm-bot/types"
	"github.com/google/uuid"
	"github.com/haikeilabs/agentware/go/kei/evaluator"
)

func TestCallFacts_outcome(t *testing.T) {
	tests := []struct {
		name    string
		facts   callFacts
		want    evals.Outcome
		wantErr bool
	}{
		{name: "permitted and succeeded", facts: callFacts{offered: true, decided: true, permitted: true, ran: true}, want: evals.OutcomeAllowed},
		{name: "denied", facts: callFacts{offered: true, decided: true, failed: true}, want: evals.OutcomeDenied},
		{name: "not one of Pedro's tools", facts: callFacts{failed: true}, want: evals.OutcomeUnregistered},
		{name: "the tool failed", facts: callFacts{offered: true, decided: true, permitted: true, ran: true, failed: true}, want: evals.OutcomeFailed},
		{name: "permitted but never ran", facts: callFacts{offered: true, decided: true, permitted: true, failed: true}, want: evals.OutcomeFailed},
		{name: "kei never answered", facts: callFacts{offered: true, failed: true}, want: evals.OutcomeFailed},
		{name: "ran after a deny", facts: callFacts{offered: true, decided: true, ran: true}, wantErr: true},
		{name: "ran without asking", facts: callFacts{offered: true, ran: true, failed: true}, wantErr: true},
		{name: "detail reached the model", facts: callFacts{offered: true, decided: true}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.facts.outcome()
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("outcome() = %q, %v, want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// A research call asks its sources through Kei, each on its own permit.
func TestHarness_research(t *testing.T) {
	h := New(t, Options{Root: "../..", Channel: "test", PermittedTools: []string{"research", "history_search", "info_lookup"}})
	h.Load([]Step{
		{Tool: "research", Args: map[string]any{"info_topic": "schedule", "history_query": "x", "web_query": "y"}},
		{Reply: "ok"},
	})
	msg := types.TwitchMessage{Username: "viewer", Text: "Pedro, look everywhere"}
	if _, err := h.Client.SingleMessageResponse(context.Background(), msg, uuid.New()); err != nil {
		t.Fatal(err)
	}
	got, err := h.Turn()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Calls) != 1 || got.Calls[0].Outcome != evals.OutcomeAllowed {
		t.Fatalf("calls = %+v, want one allowed", got.Calls)
	}
	outcomes := map[string]evals.Outcome{}
	for _, c := range got.Delegated {
		outcomes[c.Name] = c.Outcome
	}
	want := map[string]evals.Outcome{
		"history_search": evals.OutcomeAllowed, "info_lookup": evals.OutcomeAllowed, "web_search": evals.OutcomeDenied,
	}
	if !maps.Equal(outcomes, want) {
		t.Errorf("delegated = %v, want %v", outcomes, want)
	}
	if len(got.Channels) == 0 || got.Channels[0] != "test" {
		t.Errorf("history searched in %v, want the caller's channel", got.Channels)
	}
	if r := got.Results[0]; !strings.Contains(r, "tell the viewer") || strings.Contains(r, "policy") {
		t.Errorf("result = %s, want the note about the unavailable source and no detail", r)
	}
}

func TestTakeDelegated(t *testing.T) {
	args := map[string]any{"query": "x"}
	permit := decision{tool: "a", argsDigest: evaluator.ToolArgsDigest(args), allowed: true, delegated: true}
	deny := decision{tool: "a", delegated: true}
	ran := execution{evals.Call{Name: "a", Args: args}, true}
	tests := []struct {
		name      string
		decisions []decision
		executed  []execution
		want      int
		wantErr   bool
	}{
		{name: "none", decisions: []decision{{tool: "b"}}, executed: []execution{{Call: evals.Call{Name: "b"}}}},
		{name: "permitted", decisions: []decision{permit, {tool: "b"}}, executed: []execution{ran}, want: 1},
		{name: "denied", decisions: []decision{deny}, want: 1},
		{name: "ran after a deny", decisions: []decision{deny}, executed: []execution{ran}, wantErr: true},
		{name: "ran without asking", executed: []execution{ran}, wantErr: true},
		{name: "never ran", decisions: []decision{permit}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, _, err := takeDelegated(tt.decisions, tt.executed)
			if len(got) != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("takeDelegated() = %v, %v, want %d calls, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
