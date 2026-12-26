package history

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// Compactor moves a stream's live messages into the archive at stream end. It
// depends only on the small consumer-side interfaces (LiveSource, ArchiveSink)
// so it is decoupled from the write/search sides of the stores and easy to test.
type Compactor struct {
	live      LiveSource
	archive   ArchiveSink
	summarize Summarizer
	embed     Embedder
}

// NewCompactor returns a Compactor that moves live messages into the archive.
func NewCompactor(live LiveSource, archive ArchiveSink, summarize Summarizer, embed Embedder) *Compactor {
	return &Compactor{live: live, archive: archive, summarize: summarize, embed: embed}
}

// Compact groups the stream's live messages by concept, summarizes each group,
// writes the archive in one transaction, and clears the live messages only
// after the commit succeeds. It is idempotent: running it twice for the same
// stream is safe. A message contributes to every concept it matches; a message
// that matches none is grouped under Uncategorized.
func (c *Compactor) Compact(ctx context.Context, channel, streamID string) error {
	messages, err := c.live.StreamMessages(ctx, channel, streamID)
	if err != nil {
		return fmt.Errorf("load stream messages: %w", err)
	}
	if len(messages) == 0 {
		return nil
	}

	// Snapshot the exact message IDs to remove. A message added after this
	// point (e.g. while we summarize) is not in the snapshot and survives.
	ids := make([]string, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
	}

	groups := groupByConcept(messages)

	summaries := make([]Summary, 0, len(groups))
	for conceptID, group := range groups {
		text, err := c.summarize.Summarize(ctx, conceptID, group)
		if err != nil {
			return fmt.Errorf("summarize %s: %w", conceptID, err)
		}
		emb, err := c.embed.Embed(ctx, text)
		if err != nil {
			return fmt.Errorf("embed %s: %w", conceptID, err)
		}
		summaries = append(summaries, Summary{
			StreamID:     streamID,
			Channel:      channel,
			ConceptID:    conceptID,
			Text:         text,
			Embedding:    emb,
			MessageCount: len(group),
			Users:        distinctUsers(group),
			CreatedAt:    time.Now(),
		})
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].ConceptID < summaries[j].ConceptID })

	session := StreamSession{
		StreamID:     streamID,
		Channel:      channel,
		StartedAt:    earliest(messages),
		EndedAt:      latest(messages),
		MessageCount: len(messages),
	}
	if err := c.archive.WriteSession(ctx, session, summaries); err != nil {
		return fmt.Errorf("write session: %w", err)
	}

	// The archive commit succeeded; only now is it safe to drop the live data.
	// Remove exactly the snapshot IDs so anything added since survives. If the
	// clear fails, the archive is already durable: surface ErrClearAfterCommit
	// so the caller can retry safely (a re-run is a no-op on the archive).
	if err := c.live.RemoveMessages(ctx, channel, streamID, ids); err != nil {
		return fmt.Errorf("remove live messages: %w", fmt.Errorf("%w: %v", ErrClearAfterCommit, err))
	}
	return nil
}

// groupByConcept buckets each message under every concept it matches, or under
// Uncategorized when it matches none.
func groupByConcept(messages []Message) map[ConceptID][]Message {
	groups := make(map[ConceptID][]Message)
	for _, m := range messages {
		if len(m.Concepts) == 0 {
			groups[Uncategorized] = append(groups[Uncategorized], m)
			continue
		}
		for _, c := range m.Concepts {
			groups[c] = append(groups[c], m)
		}
	}
	return groups
}

// distinctUsers returns the sorted unique users in messages.
func distinctUsers(messages []Message) []string {
	seen := make(map[string]struct{}, len(messages))
	for _, m := range messages {
		seen[m.User] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for u := range seen {
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

func earliest(messages []Message) time.Time {
	t := messages[0].Time
	for _, m := range messages[1:] {
		if m.Time.Before(t) {
			t = m.Time
		}
	}
	return t
}

func latest(messages []Message) time.Time {
	t := messages[0].Time
	for _, m := range messages[1:] {
		if m.Time.After(t) {
			t = m.Time
		}
	}
	return t
}
