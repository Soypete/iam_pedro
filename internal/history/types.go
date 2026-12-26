// Package history provides Pedro's chat memory: a live store of recent
// messages (Redis) and a durable archive of compacted, per-concept summaries
// (Postgres), both tagged with ontology concept IDs. A Compactor moves a
// stream's live messages into the archive at stream end.
package history

import (
	"strings"
	"time"

	"github.com/Soypete/twitch-llm-bot/internal/ontology"
)

// NormalizeUser is the single username-normalization policy: lowercase and
// trim. Every user is stored normalized (Add and Summary.Users) and every
// DeleteUser normalizes its input, so matching is exact and case-insensitive.
func NormalizeUser(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// ConceptID is an ontology concept in its canonical prefixed-name form
// (e.g. "sw:Go"). It is the ontology package's validated type, so a value can
// only be produced through ontology.ParseConceptID.
type ConceptID = ontology.ConceptID

// EmbeddingDim is the dimension of every stored embedding
// (nomic-embed-text-v1.5). WriteSession rejects non-empty embeddings of any
// other length before touching the database.
const EmbeddingDim = 768

// Uncategorized is the concept ID used for messages that matched no ontology
// concept, so they are still grouped and summarized rather than dropped. It is
// a non-empty, reserved ID so it is distinguishable from an invalid (empty)
// concept ID, which WriteSession rejects.
const Uncategorized ConceptID = "pedro:Uncategorized"

// Message is a single live chat message.
type Message struct {
	ID        string      // unique message ID (e.g. a UUID)
	Channel   string      // Twitch channel the message was sent in (e.g. "soypetetech")
	StreamID  string      // identifies the stream session the message belongs to
	User      string      // username of the sender
	Text      string      // message text
	Concepts  []ConceptID // ontology concept IDs (e.g. sw:Go); empty means none
	Embedding []float32   // embedding of Text
	Time      time.Time   // when the message was sent
}

// StreamSession is the metadata for a compacted stream.
type StreamSession struct {
	StreamID     string // unique stream ID
	Channel      string // Twitch channel
	StartedAt    time.Time
	EndedAt      time.Time
	MessageCount int // number of live messages compacted
}

// Summary is a compacted, per-concept summary of a stream's messages.
type Summary struct {
	StreamID     string    // stream this summary belongs to
	Channel      string    // Twitch channel
	ConceptID    ConceptID // the concept this summary is about (Uncategorized if none)
	Text         string    // the summary text
	Embedding    []float32 // embedding of Text
	MessageCount int       // how many messages were in this group
	Users        []string  // distinct users who contributed to this group
	CreatedAt    time.Time
}
