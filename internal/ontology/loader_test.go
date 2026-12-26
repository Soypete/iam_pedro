package ontology

import (
	"errors"
	"strings"
	"testing"
)

func TestLoader_LoadTTL(t *testing.T) {
	loader := NewLoader()

	err := loader.LoadTwitchTopics()
	if err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	classes := loader.GetClasses()
	if len(classes) == 0 {
		t.Fatal("expected classes, got none")
	}

	found := false
	for _, c := range classes {
		if c.Label == "Go" {
			found = true
			if len(c.AltLabels) != 2 {
				t.Errorf("expected 2 alt labels for Go, got %d", len(c.AltLabels))
			}
		}
	}
	if !found {
		t.Error("expected to find Go class")
	}
}

func TestLoadTTL_MatchesEmbeddedTopics(t *testing.T) {
	fileLoader := NewLoader()
	if err := fileLoader.LoadTTL("twitch_topics.ttl"); err != nil {
		t.Fatalf("failed to load TTL from file: %v", err)
	}

	embeddedLoader := NewLoader()
	if err := embeddedLoader.LoadTwitchTopics(); err != nil {
		t.Fatalf("failed to load embedded topics: %v", err)
	}

	fileClasses := fileLoader.GetClasses()
	embeddedClasses := embeddedLoader.GetClasses()
	if len(fileClasses) != len(embeddedClasses) {
		t.Errorf("expected %d classes from file, got %d", len(embeddedClasses), len(fileClasses))
	}
}

func TestLoader_GetSearchTerms(t *testing.T) {
	loader := NewLoader()

	err := loader.LoadTwitchTopics()
	if err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	terms := loader.GetSearchTerms()
	if len(terms) == 0 {
		t.Fatal("expected search terms, got none")
	}

	found := false
	for _, term := range terms {
		if term == "Go" || term == "Golang" || term == "Gopher" {
			found = true
		}
	}
	if !found {
		t.Error("expected to find Go-related terms")
	}
}

func TestLoader_GetClassByLabel(t *testing.T) {
	loader := NewLoader()

	err := loader.LoadTwitchTopics()
	if err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	class := loader.GetClassByLabel("Go")
	if class == nil {
		t.Fatal("expected to find Go class")
	}

	if class.Label != "Go" {
		t.Errorf("expected label 'Go', got '%s'", class.Label)
	}

	notFound := loader.GetClassByLabel("NonExistent")
	if notFound != nil {
		t.Error("expected nil for non-existent class")
	}
}

func TestLoader_GetClassByLabelAltLabel(t *testing.T) {
	loader := NewLoader()
	if err := loader.LoadTwitchTopics(); err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	// "Golang" is an alt label of the Go class, not its prefLabel.
	byAlt := loader.GetClassByLabel("Golang")
	if byAlt == nil {
		t.Fatal("expected GetClassByLabel to resolve alt label Golang")
	}
	if byAlt.URI != "sw:Go" {
		t.Errorf("expected Golang to map to sw:Go, got %q", byAlt.URI)
	}

	byPref := loader.GetClassByLabel("Go")
	if byPref == nil {
		t.Fatal("expected to find Go class by prefLabel")
	}
	if byPref.URI != byAlt.URI {
		t.Errorf("expected prefLabel and altLabel to resolve to the same class, got %q and %q", byPref.URI, byAlt.URI)
	}
}

func TestLoader_GetClassesStableOrder(t *testing.T) {
	loader := NewLoader()
	if err := loader.LoadTwitchTopics(); err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	classes := loader.GetClasses()
	if len(classes) == 0 {
		t.Fatal("expected classes")
	}
	for i := 1; i < len(classes); i++ {
		if classes[i-1].URI > classes[i].URI {
			t.Errorf("classes not sorted by URI at index %d: %q > %q", i, classes[i-1].URI, classes[i].URI)
		}
	}
}

func TestLoader_GetSearchTermsStableOrder(t *testing.T) {
	loader := NewLoader()
	if err := loader.LoadTwitchTopics(); err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	terms := loader.GetSearchTerms()
	if len(terms) == 0 {
		t.Fatal("expected search terms")
	}
	for i := 1; i < len(terms); i++ {
		if terms[i-1] > terms[i] {
			t.Errorf("terms not sorted at index %d: %q > %q", i, terms[i-1], terms[i])
		}
	}
}

func TestLoader_FileNotFound(t *testing.T) {
	loader := NewLoader()
	err := loader.LoadTTL("nonexistent.ttl")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
}

func TestCosineSimilarity(t *testing.T) {
	tests := []struct {
		name     string
		a        []float32
		b        []float32
		expected float32
	}{
		{
			name:     "identical vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{1, 0, 0},
			expected: 1.0,
		},
		{
			name:     "orthogonal vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{0, 1, 0},
			expected: 0.0,
		},
		{
			name:     "opposite vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{-1, 0, 0},
			expected: -1.0,
		},
		{
			name:     "3d vectors",
			a:        []float32{1, 2, 3},
			b:        []float32{4, 5, 6},
			expected: 0.974,
		},
		{
			name:     "different length vectors",
			a:        []float32{1, 0, 0},
			b:        []float32{1, 0},
			expected: 0.0,
		},
		{
			name:     "zero vector",
			a:        []float32{0, 0, 0},
			b:        []float32{1, 2, 3},
			expected: 0.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cosineSimilarity(tt.a, tt.b)
			if tt.expected == 0 {
				if result != 0 {
					t.Errorf("expected 0, got %f", result)
				}
			} else {
				diff := result - tt.expected
				if diff < 0 {
					diff = -diff
				}
				if diff > 0.01 {
					t.Errorf("expected ~%f, got %f", tt.expected, result)
				}
			}
		})
	}
}

func TestLoader_SubClassOf(t *testing.T) {
	tests := []struct {
		name       string
		subClassOf string
		want       string
	}{
		{
			name:       "prefixed name with semicolon",
			subClassOf: "rdfs:subClassOf sw:Parent ;",
			want:       "sw:Parent",
		},
		{
			name:       "angle-bracket IRI with semicolon",
			subClassOf: "rdfs:subClassOf <http://example.org/X> ;",
			want:       "http://example.org/X",
		},
		{
			name:       "prefixed name with period",
			subClassOf: "rdfs:subClassOf owl:Thing .",
			want:       "owl:Thing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ttl := "sw:Child a skos:Concept ;\n" +
				"    skos:prefLabel \"Child\" ;\n" +
				"    " + tt.subClassOf + "\n" +
				"    .\n"

			loader := NewLoader()
			if err := loader.Load(strings.NewReader(ttl)); err != nil {
				t.Fatalf("failed to load TTL: %v", err)
			}

			classes := loader.GetClasses()
			if len(classes) != 1 {
				t.Fatalf("expected 1 class, got %d", len(classes))
			}
			if classes[0].SubClassOf != tt.want {
				t.Errorf("expected SubClassOf %q, got %q", tt.want, classes[0].SubClassOf)
			}
		})
	}
}

func TestLoader_SubClassOfAngleBracketIRI(t *testing.T) {
	ttl := "<http://example.org/P> a skos:Concept ;\n" +
		"    skos:prefLabel \"Parent\" ;\n" +
		"    .\n" +
		"<http://example.org/C> a skos:Concept ;\n" +
		"    skos:prefLabel \"Child\" ;\n" +
		"    rdfs:subClassOf <http://example.org/P> ;\n" +
		"    .\n"

	loader := NewLoader()
	if err := loader.Load(strings.NewReader(ttl)); err != nil {
		t.Fatalf("failed to load TTL: %v", err)
	}

	parent := loader.GetClassByLabel("Parent")
	if parent == nil {
		t.Fatal("expected to find Parent class")
	}
	child := loader.GetClassByLabel("Child")
	if child == nil {
		t.Fatal("expected to find Child class")
	}
	if child.SubClassOf != parent.URI {
		t.Errorf("expected child SubClassOf %q, got %q", parent.URI, child.SubClassOf)
	}
}

func TestParseConceptID(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{"prefixed name", "sw:Go", "sw:Go"},
		{"trims angle brackets", "<sw:Go>", "sw:Go"},
		{"trims whitespace", "  sw:Go  ", "sw:Go"},
		{"brackets and whitespace", " < pedro:Uncategorized > ", "pedro:Uncategorized"},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseConceptID(tt.in)
			if err != nil {
				t.Fatalf("ParseConceptID(%q) unexpected error: %v", tt.in, err)
			}
			if string(got) != tt.want {
				t.Errorf("ParseConceptID(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}

	invalid := []string{
		"empty",
		"only whitespace",
		"no colon",
		"colon first",
		"colon last",
		"two colons",
		"only brackets",
	}
	for _, in := range invalid {
		t.Run("invalid:"+in, func(t *testing.T) {
			if _, err := ParseConceptID(in); !errors.Is(err, ErrInvalidConceptID) {
				t.Errorf("ParseConceptID(%q) = err %v, want ErrInvalidConceptID", in, err)
			}
		})
	}
}

func TestLoader_RejectsInvalidConceptURI(t *testing.T) {
	ttl := "Go a skos:Concept ;\n" +
		"    skos:prefLabel \"Go\" ;\n" +
		"    .\n"
	loader := NewLoader()
	if err := loader.Load(strings.NewReader(ttl)); err == nil {
		t.Fatal("expected error for a concept URI with no prefix:local form")
	}
}
