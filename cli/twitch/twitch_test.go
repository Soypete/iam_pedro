package main

import "testing"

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
