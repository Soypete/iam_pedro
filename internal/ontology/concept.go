package ontology

import (
	"errors"
	"strings"
)

// ConceptID identifies an ontology concept in its canonical prefixed-name form
// (e.g. "sw:Go"). It is defined here, in the stabler ontology package, so both
// the loader and the history stores share one validated type.
type ConceptID string

// ErrInvalidConceptID is returned by ParseConceptID when a value is not in the
// canonical "prefix:local" form.
var ErrInvalidConceptID = errors.New("invalid concept ID")

// ParseConceptID validates s as a canonical concept ID: a non-empty prefix, a
// single colon, and a non-empty local part (e.g. "sw:Go"). Surrounding
// whitespace and angle brackets are trimmed before the check, so "<sw:Go>" and
// "  sw:Go  " both parse to sw:Go.
func ParseConceptID(s string) (ConceptID, error) {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "<>")
	s = strings.TrimSpace(s)
	i := strings.IndexByte(s, ':')
	if i <= 0 || i != strings.LastIndexByte(s, ':') {
		return "", ErrInvalidConceptID
	}
	if len(s) <= i+1 {
		return "", ErrInvalidConceptID
	}
	return ConceptID(s), nil
}
