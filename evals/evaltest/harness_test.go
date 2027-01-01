package evaltest

import (
	"testing"

	"github.com/Soypete/twitch-llm-bot/evals"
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
