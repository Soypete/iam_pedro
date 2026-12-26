// Package ontology provides SKOS thesaurus parsing and cosine-similarity
// indexing for topic classification.
//
// The Loader parses TTL (Turtle) files containing skos:Concept definitions
// and GetSearchTerms lists their labels (including alternatives).
// Index.Build embeds those terms and Index.Search ranks them by cosine
// similarity. Class.URI is the prefixed name (sw:Go) or the IRI without
// angle brackets.
//
// The default ontology is the embedded twitch_topics.ttl (~25
// programming/tech topics), loaded via LoadTwitchTopics.
package ontology

import (
	"bufio"
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

//go:embed twitch_topics.ttl
var twitchTopicsTTL []byte

// Class is a single skos:Concept or owl:Class entry from a TTL file.
type Class struct {
	URI        string
	Label      string
	AltLabels  []string
	Definition string
	SubClassOf string
}

// Loader parses SKOS TTL into an index of classes keyed by URI.
type Loader struct {
	classes map[string]Class
}

// NewLoader returns a Loader with an empty class index.
func NewLoader() *Loader {
	return &Loader{
		classes: make(map[string]Class),
	}
}

// CanonicalConceptID normalizes a concept identifier to Pedro's canonical
// prefixed-name form (e.g. "sw:Go") by trimming surrounding angle brackets and
// whitespace. It returns "" for an empty value so callers can reject it. The
// prefixed-name form is the current choice; how full IRIs reduce to a canonical
// prefix is an open owner decision.
func CanonicalConceptID(uri string) string {
	s := strings.TrimSpace(uri)
	s = strings.Trim(s, "<>")
	return strings.TrimSpace(s)
}

// LoadTTL opens the TTL file at filepath and loads it via Load.
func (l *Loader) LoadTTL(filepath string) error {
	file, err := os.Open(filepath)
	if err != nil {
		return fmt.Errorf("failed to open ontology file: %w", err)
	}
	defer func() { _ = file.Close() }()

	return l.Load(file)
}

// Load parses SKOS TTL from r and adds the classes to the loader.
func (l *Loader) Load(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	var currentURI string
	var currentClass Class

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		if strings.Contains(line, "a skos:Concept") || strings.Contains(line, "a owl:Class") {
			parts := strings.Fields(line)
			if len(parts) >= 1 {
				currentURI = CanonicalConceptID(parts[0])
				currentClass = Class{URI: currentURI}
			}
			continue
		}

		if currentURI != "" && strings.Contains(line, "skos:prefLabel") {
			label := l.extractLabel(line)
			currentClass.Label = label
		}

		if currentURI != "" && strings.Contains(line, "skos:altLabel") {
			altLabel := l.extractLabel(line)
			if altLabel != "" {
				currentClass.AltLabels = append(currentClass.AltLabels, altLabel)
			}
		}

		if currentURI != "" && strings.Contains(line, "skos:definition") {
			def := l.extractLabel(line)
			currentClass.Definition = def
		}

		if currentURI != "" && strings.Contains(line, "rdfs:subClassOf") {
			subClassOf := l.extractURI(line)
			currentClass.SubClassOf = subClassOf
		}

		if currentURI != "" && (line == "." || strings.HasSuffix(line, " .")) {
			if currentClass.Label != "" {
				l.classes[currentURI] = currentClass
			}
			currentURI = ""
			currentClass = Class{}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error scanning ontology: %w", err)
	}

	return nil
}

// LoadTwitchTopics loads the embedded default ontology, twitch_topics.ttl.
func (l *Loader) LoadTwitchTopics() error {
	return l.Load(bytes.NewReader(twitchTopicsTTL))
}

func (l *Loader) extractLabel(line string) string {
	start := strings.Index(line, "\"")
	if start == -1 {
		return ""
	}
	end := strings.Index(line[start+1:], "\"")
	if end == -1 {
		return ""
	}
	return line[start+1 : start+1+end]
}

// extractURI returns the token right after rdfs:subClassOf, with any
// trailing ";" or "." trimmed and surrounding "<" and ">" removed.
func (l *Loader) extractURI(line string) string {
	parts := strings.Fields(line)
	for i, part := range parts {
		if part != "rdfs:subClassOf" || i+1 >= len(parts) {
			continue
		}
		token := parts[i+1]
		token = strings.TrimSuffix(token, ";")
		token = strings.TrimSuffix(token, ".")
		return strings.Trim(token, "<>")
	}
	return ""
}

// GetClasses returns all loaded classes in a stable order (sorted by URI).
func (l *Loader) GetClasses() []Class {
	classes := make([]Class, 0, len(l.classes))
	for _, c := range l.classes {
		classes = append(classes, c)
	}
	sort.Slice(classes, func(i, j int) bool { return classes[i].URI < classes[j].URI })
	return classes
}

// GetSearchTerms returns the unique labels and alt labels of all classes in a
// stable (sorted) order.
func (l *Loader) GetSearchTerms() []string {
	var terms []string
	seen := make(map[string]bool)

	for _, c := range l.classes {
		if c.Label != "" && !seen[c.Label] {
			terms = append(terms, c.Label)
			seen[c.Label] = true
		}
		for _, alt := range c.AltLabels {
			if !seen[alt] {
				terms = append(terms, alt)
				seen[alt] = true
			}
		}
	}

	sort.Strings(terms)
	return terms
}

// ParseTTL loads the TTL file at filepath and returns its classes.
func ParseTTL(filepath string) ([]Class, error) {
	loader := NewLoader()
	if err := loader.LoadTTL(filepath); err != nil {
		return nil, err
	}
	return loader.GetClasses(), nil
}

// GetClassByLabel returns the class whose prefLabel or any alt label matches
// label, or nil. Matching alt labels lets a hit on, e.g. "Golang" resolve to
// the sw:Go class.
func (l *Loader) GetClassByLabel(label string) *Class {
	for _, c := range l.GetClasses() {
		if c.Label == label {
			cc := c
			return &cc
		}
		for _, alt := range c.AltLabels {
			if alt == label {
				cc := c
				return &cc
			}
		}
	}
	return nil
}
