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

	classes := []Class{
		{URI: "sw:Py", Label: "python"},
		{URI: "sw:Rs", Label: "rust"},
		{URI: "sw:Go", Label: "golang"},
	}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Build(context.Background(), classes); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	wantOrder := []string{"sw:Go", "sw:Rs", "sw:Py"}
	for i, want := range wantOrder {
		if results[i].ConceptID != want {
			t.Errorf("expected concept %d to be %q, got %q", i, want, results[i].ConceptID)
		}
	}

	top1, err := idx.Search(context.Background(), "go", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(top1) != 1 {
		t.Fatalf("expected 1 result for topK 1, got %d", len(top1))
	}
	if top1[0].ConceptID != "sw:Go" {
		t.Errorf("expected topK 1 to return sw:Go, got %q", top1[0].ConceptID)
	}
}

func TestIndex_SearchCarriesConceptID(t *testing.T) {
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"Go": {1, 0},
		"go": {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Build(context.Background(), []Class{{URI: "sw:Go", Label: "Go"}}); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].ConceptID != "sw:Go" {
		t.Errorf("expected concept ID sw:Go, got %q", results[0].ConceptID)
	}
	if results[0].Term != "Go" {
		t.Errorf("expected term Go, got %q", results[0].Term)
	}
}

func TestIndex_SearchDedupesByConcept(t *testing.T) {
	// One concept owns three terms. A query that matches all of them must
	// yield a single result for that concept (the best-scoring term).
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"Go":     {1, 0},
		"Golang": {0.8, 0.6},
		"Gopher": {0.5, 0.866},
		"go":     {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	classes := []Class{{URI: "sw:Go", Label: "Go", AltLabels: []string{"Golang", "Gopher"}}}
	if err := idx.Build(context.Background(), classes); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 deduped result, got %d", len(results))
	}
	if results[0].ConceptID != "sw:Go" {
		t.Errorf("expected concept sw:Go, got %q", results[0].ConceptID)
	}
	if results[0].Term != "Go" {
		t.Errorf("expected the highest-scoring term Go, got %q", results[0].Term)
	}
}

func TestIndex_SearchStableOrderOnTies(t *testing.T) {
	// Two concepts with identical scores must be ordered by concept ID.
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"bee": {1, 0},
		"ant": {1, 0},
		"x":   {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	classes := []Class{
		{URI: "sw:B", Label: "bee"},
		{URI: "sw:A", Label: "ant"},
	}
	if err := idx.Build(context.Background(), classes); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "x", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].ConceptID != "sw:A" || results[1].ConceptID != "sw:B" {
		t.Errorf("expected stable order sw:A, sw:B; got %q, %q", results[0].ConceptID, results[1].ConceptID)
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
	classes := []Class{{URI: "sw:A", Label: "a"}, {URI: "sw:B", Label: "b"}}
	if err := idx.Build(context.Background(), classes); err == nil {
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
	classes := []Class{
		{URI: "sw:Go", Label: "golang"},
		{URI: "sw:Py", Label: "python"},
	}
	if err := idx.Build(context.Background(), classes); err != nil {
		t.Fatal(err)
	}

	results, err := idx.Search(context.Background(), "go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Errorf("expected all 2 concepts, got %d", len(results))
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
	if err := idx.Build(context.Background(), []Class{{URI: "sw:Go", Label: "golang"}}); err != nil {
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
		"Gopher": {0, 1},
		"python": {0, 1},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.TermCount(); got != 0 {
		t.Errorf("expected 0 terms before Build, got %d", got)
	}

	classes := []Class{
		{URI: "sw:Go", Label: "golang", AltLabels: []string{"Gopher"}},
		{URI: "sw:Py", Label: "python"},
	}
	if err := idx.Build(context.Background(), classes); err != nil {
		t.Fatal(err)
	}
	// golang + Gopher + python = 3 searchable terms.
	if got := idx.TermCount(); got != 3 {
		t.Errorf("expected 3 terms after Build, got %d", got)
	}
}

func TestIndex_BuildDedupesTermWithinClass(t *testing.T) {
	// A term that is both a prefLabel and an alt label of the same class is
	// embedded once, not twice.
	embedder := &fakeEmbedder{vectors: map[string][]float32{
		"Go": {1, 0},
	}}

	idx, err := NewIndex(embedder)
	if err != nil {
		t.Fatal(err)
	}
	classes := []Class{{URI: "sw:Go", Label: "Go", AltLabels: []string{"Go"}}}
	if err := idx.Build(context.Background(), classes); err != nil {
		t.Fatal(err)
	}
	if got := idx.TermCount(); got != 1 {
		t.Errorf("expected 1 term after within-class dedupe, got %d", got)
	}
}

func TestIndex_EmbedderErrors(t *testing.T) {
	t.Run("Build", func(t *testing.T) {
		idx, err := NewIndex(&fakeEmbedder{vectors: map[string][]float32{}})
		if err != nil {
			t.Fatal(err)
		}
		if err := idx.Build(context.Background(), []Class{{URI: "sw:X", Label: "missing"}}); err == nil {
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
		if err := idx.Build(context.Background(), []Class{{URI: "sw:Go", Label: "golang"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.Search(context.Background(), "missing", 1); err == nil {
			t.Fatal("expected error from Search")
		}
	})
}
