package ontology

import (
	"context"
	"errors"
	"testing"

	"github.com/Soypete/twitch-llm-bot/faq"
)

// The FAQ embedding service must keep satisfying Embedder.
var _ Embedder = (*faq.EmbeddingService)(nil)

type fakeEmbedder struct {
	vectors map[string][]float32
}

func (f *fakeEmbedder) Generate(ctx context.Context, text string) ([]float32, error) {
	vec, ok := f.vectors[text]
	if !ok {
		return nil, errors.New("no vector for " + text)
	}
	return vec, nil
}

func (f *fakeEmbedder) GenerateBatch(ctx context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, 0, len(texts))
	for _, text := range texts {
		vec, ok := f.vectors[text]
		if !ok {
			return nil, errors.New("no vector for " + text)
		}
		vectors = append(vectors, vec)
	}
	return vectors, nil
}

func TestNewIndex_NilEmbedder(t *testing.T) {
	idx, err := NewIndex(nil)
	if err == nil {
		t.Fatal("expected error for nil embedder")
	}
	if idx != nil {
		t.Error("expected nil index for nil embedder")
	}
	if err.Error() != "embedder cannot be nil" {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestIndex_SearchRanksClosestFirst(t *testing.T) {
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"python": {0, 1},
		"rust":   {1, 1},
		"golang": {1, 0},
		"go":     {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Build(context.Background(), []string{"python", "rust", "golang"}); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	wantOrder := []string{"golang", "rust", "python"}
	for i, want := range wantOrder {
		if results[i].Term != want {
			t.Errorf("expected term %d to be %q, got %q", i, want, results[i].Term)
		}
	}

	top1, err := idx.Search(context.Background(), "go", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(top1) != 1 {
		t.Fatalf("expected 1 result for topK 1, got %d", len(top1))
	}
	if top1[0].Term != "golang" {
		t.Errorf("expected topK 1 to return golang, got %q", top1[0].Term)
	}
}

type shortEmbedder struct{}

func (s *shortEmbedder) Generate(ctx context.Context, text string) ([]float32, error) {
	return []float32{1, 0}, nil
}

func (s *shortEmbedder) GenerateBatch(ctx context.Context, texts []string) ([][]float32, error) {
	return [][]float32{{1, 0}}, nil
}

func TestIndex_BuildVectorCountMismatch(t *testing.T) {
	idx, err := NewIndex(&shortEmbedder{})
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Build(context.Background(), []string{"a", "b"}); err == nil {
		t.Fatal("expected error when embedder returns fewer vectors than terms")
	}
}

func TestIndex_SearchTopKLargerThanTerms(t *testing.T) {
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"golang": {1, 0},
		"python": {0, 1},
		"go":     {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Build(context.Background(), []string{"golang", "python"}); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Errorf("expected all 2 terms, got %d", len(results))
	}
}

func TestIndex_SearchNegativeTopK(t *testing.T) {
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"golang": {1, 0},
		"go":     {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Build(context.Background(), []string{"golang"}); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results for negative topK, got %d", len(results))
	}
}

func TestIndex_SearchEmptyIndex(t *testing.T) {
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"go": {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results from empty index, got %d", len(results))
	}
}

func TestIndex_TermCount(t *testing.T) {
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"golang": {1, 0},
		"python": {0, 1},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.TermCount(); got != 0 {
		t.Errorf("expected 0 terms before Build, got %d", got)
	}

	if err := idx.Build(context.Background(), []string{"golang", "python"}); err != nil {
		t.Fatal(err)
	}
	if got := idx.TermCount(); got != 2 {
		t.Errorf("expected 2 terms after Build, got %d", got)
	}
}

func TestIndex_EmbedderErrors(t *testing.T) {
	t.Run("Build", func(t *testing.T) {
		idx, err := NewIndex(&fakeEmbedder{vectors: map[string][]float32{}})
		if err != nil {
			t.Fatal(err)
		}
		if err := idx.Build(context.Background(), []string{"missing"}); err == nil {
			t.Fatal("expected error from Build")
		}
	})

	t.Run("Search", func(t *testing.T) {
		embedder := &fakeEmbedder{vectors: map[string][]float32{
			"golang": {1, 0},
		}}
		idx, err := NewIndex(embedder)
		if err != nil {
			t.Fatal(err)
		}
		if err := idx.Build(context.Background(), []string{"golang"}); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.Search(context.Background(), "missing", 1); err == nil {
			t.Fatal("expected error from Search")
		}
	})
}
