package main

import (
	"strings"
	"testing"
)

func TestCheckEnvModel(t *testing.T) {
	tests := []struct {
		name            string
		model, llmPath  string
		moderation, faq bool
		wantErr         string
	}{
		{name: "neither feature needs env"},
		{name: "moderation without model", llmPath: "http://llm", moderation: true, wantErr: "with moderation on"},
		{name: "FAQ without model", llmPath: "http://llm", faq: true, wantErr: "with FAQ on"},
		{name: "both without endpoint", model: "m", moderation: true, faq: true, wantErr: "with moderation and FAQ on"},
		{name: "blank model is missing", model: " ", llmPath: "http://llm", faq: true, wantErr: "with FAQ on"},
		{name: "both set", model: "m", llmPath: "http://llm", moderation: true, faq: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkEnvModel(tt.model, tt.llmPath, tt.moderation, tt.faq)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkEnvModel() error = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("checkEnvModel() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestHistoryEmbeddingsURL(t *testing.T) {
	tests := []struct {
		name, history, embeddings, want string
	}{
		{name: "neither set: off"},
		{name: "history URL wins", history: "http://emb:8081/v1", embeddings: "http://other:9000", want: "http://emb:8081/v1"},
		{name: "defaults to EMBEDDINGS_PATH", embeddings: "http://emb:8081", want: "http://emb:8081/v1"},
		{name: "appends /v1 to the history URL", history: "http://emb:8081/", want: "http://emb:8081/v1"},
		{name: "keeps an existing /v1", embeddings: "http://emb:8081/v1/", want: "http://emb:8081/v1"},
		{name: "blank is unset", history: "  ", embeddings: "http://emb:8081", want: "http://emb:8081/v1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := historyEmbeddingsURL(tt.history, tt.embeddings); got != tt.want {
				t.Errorf("historyEmbeddingsURL(%q, %q) = %q, want %q", tt.history, tt.embeddings, got, tt.want)
			}
		})
	}
}
