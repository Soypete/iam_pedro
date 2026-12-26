package ontology

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Embedder generates vector embeddings for text. GenerateBatch returns
// exactly one vector per text, in the same order.
type Embedder interface {
	Generate(ctx context.Context, text string) ([]float32, error)
	GenerateBatch(ctx context.Context, texts []string) ([][]float32, error)
}

// entry is one searchable term bound to the concept (class) that owns it.
type entry struct {
	term      string
	conceptID string
	vector    []float32
}

// Index ranks search terms by the cosine similarity of their embeddings.
// Every term is bound to the concept URI of the class that owns it, so search
// results carry a concept ID and can be de-duplicated by concept.
type Index struct {
	entries   []entry
	dimension int
	embedder  Embedder
}

// NewIndex returns an Index that uses embedder to generate vectors.
func NewIndex(embedder Embedder) (*Index, error) {
	if embedder == nil {
		return nil, errors.New("embedder cannot be nil")
	}
	return &Index{
		embedder: embedder,
	}, nil
}

// Build embeds every label and alt label of each class and stores their
// vectors for searching. Classes are processed in a stable (URI-sorted) order
// and a term is de-duplicated within its owning class.
func (i *Index) Build(ctx context.Context, classes []Class) error {
	if len(classes) == 0 {
		i.entries = nil
		i.dimension = 0
		return nil
	}

	sorted := make([]Class, len(classes))
	copy(sorted, classes)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].URI < sorted[b].URI })

	var terms []string
	var termConcept []string
	for _, c := range sorted {
		seen := make(map[string]bool)
		for _, term := range classTerms(c) {
			if seen[term] {
				continue
			}
			seen[term] = true
			terms = append(terms, term)
			termConcept = append(termConcept, c.URI)
		}
	}

	if len(terms) == 0 {
		i.entries = nil
		i.dimension = 0
		return nil
	}

	vectors, err := i.embedder.GenerateBatch(ctx, terms)
	if err != nil {
		return err
	}
	if len(vectors) != len(terms) {
		return fmt.Errorf("embedder returned %d vectors for %d terms", len(vectors), len(terms))
	}

	i.entries = make([]entry, len(terms))
	for j := range terms {
		i.entries[j] = entry{
			term:      terms[j],
			conceptID: termConcept[j],
			vector:    vectors[j],
		}
	}
	i.dimension = len(vectors[0])

	return nil
}

// classTerms returns a class's prefLabel followed by its alt labels.
func classTerms(c Class) []string {
	var terms []string
	if c.Label != "" {
		terms = append(terms, c.Label)
	}
	terms = append(terms, c.AltLabels...)
	return terms
}

// Search returns up to topK concepts ranked by the best similarity of any of
// their terms to the query. Terms that belong to the same concept are collapsed
// into a single result (the highest-scoring term wins), so a concept is returned
// at most once. Ties are broken by concept ID for a stable order.
func (i *Index) Search(ctx context.Context, query string, topK int) ([]SearchResult, error) {
	if topK < 0 {
		topK = 0
	}

	queryVec, err := i.embedder.Generate(ctx, query)
	if err != nil {
		return nil, err
	}

	type scored struct {
		term      string
		conceptID string
		score     float64
	}

	bestByConcept := make(map[string]scored)
	var order []string
	for _, e := range i.entries {
		sim := float64(cosineSimilarity(queryVec, e.vector))
		cur, ok := bestByConcept[e.conceptID]
		if !ok {
			bestByConcept[e.conceptID] = scored{term: e.term, conceptID: e.conceptID, score: sim}
			order = append(order, e.conceptID)
			continue
		}
		if sim > cur.score {
			bestByConcept[e.conceptID] = scored{term: e.term, conceptID: e.conceptID, score: sim}
		}
	}

	results := make([]SearchResult, 0, len(order))
	for _, id := range order {
		s := bestByConcept[id]
		results = append(results, SearchResult{Term: s.term, ConceptID: s.conceptID, Score: s.score})
	}

	sort.SliceStable(results, func(a, b int) bool {
		if results[a].Score != results[b].Score {
			return results[a].Score > results[b].Score
		}
		return results[a].ConceptID < results[b].ConceptID
	})

	if topK > len(results) {
		topK = len(results)
	}
	return results[:topK], nil
}

func cosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}

	var dotProduct float64
	var normA, normB float64

	for i := range a {
		dotProduct += float64(a[i] * b[i])
		normA += float64(a[i] * a[i])
		normB += float64(b[i] * b[i])
	}

	if normA == 0 || normB == 0 {
		return 0
	}

	return float32(dotProduct / (math.Sqrt(normA) * math.Sqrt(normB)))
}

// SearchResult is a concept ranked by the best similarity of any of its terms
// to the query. ConceptID is the owning class URI (e.g. sw:Go).
type SearchResult struct {
	Term      string
	ConceptID string
	Score     float64
}

// TermCount returns the number of searchable terms in the index.
func (i *Index) TermCount() int {
	return len(i.entries)
}
