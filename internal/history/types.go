// Package history provides Pedro's chat memory: a live store of recent
// messages (Redis) and a durable archive of compacted, per-concept summaries
// (Postgres), both tagged with ontology concept IDs. A Compactor moves a
// stream's live messages into the archive at stream end.
package history

import (
	"fmt"
	"slices"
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

// invalidChannelChars are the characters a channel name may not contain: ':'
// separates the parts of a live-store key, and the rest are Redis glob syntax.
// Either would let a per-channel SCAN MATCH reach another channel's keys (a
// scan for channel "a" would match channel "a:b"). Twitch logins are
// [a-z0-9_], so no real channel is rejected.
const invalidChannelChars = ":*?[]\\"

// validChannel reports an error for an empty channel name or one containing
// any of invalidChannelChars. Every live-store entry point that takes a
// channel checks it, so a channel's keys never overlap another's.
func validChannel(channel string) error {
	if channel == "" {
		return fmt.Errorf("channel is required")
	}
	if i := strings.IndexAny(channel, invalidChannelChars); i >= 0 {
		return fmt.Errorf("channel %q contains %q, which is not allowed", channel, channel[i])
	}
	return nil
}

// validateMessage checks that msg is well-formed for storage: it has an ID, a
// valid channel (see validChannel), and a stream ID; a non-empty embedding of exactly dim dimensions (an
// empty embedding is allowed and stored unsearchable, matching the archive);
// and concept IDs that are all non-empty and valid. On success it rewrites
// msg.Concepts with the canonical form, but on a clone (slices.Clone), so the
// caller's original slice is left untouched.
func validateMessage(msg *Message, dim int) error {
	if msg.ID == "" {
		return fmt.Errorf("message ID is required")
	}
	if err := validChannel(msg.Channel); err != nil {
		return fmt.Errorf("message %s: %w", msg.ID, err)
	}
	if msg.StreamID == "" {
		return fmt.Errorf("message stream ID is required")
	}
	if len(msg.Embedding) > 0 && len(msg.Embedding) != dim {
		return fmt.Errorf("message %s has a %d-dim embedding, want %d", msg.ID, len(msg.Embedding), dim)
	}
	// Parse each concept ID and store its canonical form on a clone, so
	// "<sw:Go>" and "  sw:Go  " are stored as sw:Go without mutating the
	// caller's slice. An empty or malformed ID is rejected.
	msg.Concepts = slices.Clone(msg.Concepts)
	for i, c := range msg.Concepts {
		parsed, err := ontology.ParseConceptID(string(c))
		if err != nil {
			return fmt.Errorf("message %s has an invalid concept ID %q: %w", msg.ID, c, err)
		}
		msg.Concepts[i] = parsed
	}
	return nil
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
