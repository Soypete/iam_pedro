package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// errMessageNotFound is returned by loadMessage when a message hash is missing
// (e.g. it expired). Callers skip these; every other error is propagated.
var errMessageNotFound = errors.New("live message not found")

const (
	// defaultLiveTTL is how long a live message is kept before it expires.
	defaultLiveTTL = 48 * time.Hour
	// keyPrefix namespaces all live-store keys.
	keyPrefix = "pedro:live"
	// scanCount is the COUNT hint DeleteUser passes to each SCAN call.
	scanCount = 500
)

// redisClient is the subset of the go-redis client used by RedisLiveStore. It
// is owned by this package so tests can substitute a fake; *redis.Client
// satisfies it.
type redisClient interface {
	HSet(ctx context.Context, key string, values ...interface{}) *redis.IntCmd
	HGetAll(ctx context.Context, key string) *redis.MapStringStringCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd
	SAdd(ctx context.Context, key string, values ...interface{}) *redis.IntCmd
	SMembers(ctx context.Context, key string) *redis.StringSliceCmd
	SRem(ctx context.Context, key string, members ...interface{}) *redis.IntCmd
	Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd
	VAdd(ctx context.Context, key, element string, val redis.Vector) *redis.BoolCmd
	VRem(ctx context.Context, key, element string) *redis.BoolCmd
	VSimWithArgs(ctx context.Context, key string, val redis.Vector, args *redis.VSimArgs) *redis.StringSliceCmd
	TxPipeline() redis.Pipeliner
	Close() error
}

// The real go-redis client must satisfy the interface.
var _ redisClient = (*redis.Client)(nil)

// RedisLiveStore implements LiveStore on Redis 8. Each message is stored as a
// hash (metadata + embedding) and indexed in a per-channel vector set so vector
// search is scoped to a single channel. Every key is given a TTL so live data
// cannot pile up.
type RedisLiveStore struct {
	client redisClient
	ttl    time.Duration
	dim    int
	logger *slog.Logger // logs best-effort failures, such as a failed prune
}

// NewRedisLiveStore returns a LiveStore backed by a standalone go-redis client.
// A cluster client is not supported: Add issues a multi-key MULTI/EXEC pipeline
// that is only atomic on a single instance. A non-positive ttl falls back to the
// 48h default.
func NewRedisLiveStore(client redis.UniversalClient, ttl time.Duration) *RedisLiveStore {
	return newStore(client, ttl, EmbeddingDim)
}

// newStore is the single constructor path: it applies the TTL default and sets
// the expected embedding dimension. NewRedisLiveStore and the test constructor
// both go through it.
func newStore(client redisClient, ttl time.Duration, dim int) *RedisLiveStore {
	if ttl <= 0 {
		ttl = defaultLiveTTL
	}
	return &RedisLiveStore{client: client, ttl: ttl, dim: dim, logger: slog.Default()}
}

// NewRedisLiveStoreFromURL connects to Redis at url (e.g.
// redis://:pass@redis.chatbot.svc.cluster.local:6379/0) and verifies the
// connection with a ping.
func NewRedisLiveStoreFromURL(ctx context.Context, url string, ttl time.Duration) (*RedisLiveStore, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	client := redis.NewClient(opt)
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return NewRedisLiveStore(client, ttl), nil
}

// Close releases the underlying connection.
func (s *RedisLiveStore) Close() error {
	return s.client.Close()
}

func msgKey(channel, id string) string    { return keyPrefix + ":msg:" + channel + ":" + id }
func channelSetKey(channel string) string { return keyPrefix + ":channel:" + channel + ":ids" }
func streamSetKey(channel, streamID string) string {
	return keyPrefix + ":stream:" + channel + ":" + streamID + ":ids"
}
func vecKey(channel string) string { return keyPrefix + ":vec:" + channel }

// Add stores a message with its embedding and concept IDs, tagging every key
// with the store's TTL. The HSET, EXPIREs, and set adds are issued in a single
// MULTI/EXEC pipeline (one round trip). On a standalone Redis that pipeline is
// atomic: either every index update applies or none do. (A cluster is not
// supported for this multi-key transaction; see NewRedisLiveStore.)
func (s *RedisLiveStore) Add(ctx context.Context, msg Message) error {
	msg.User = NormalizeUser(msg.User)
	if err := validateMessage(&msg, s.dim); err != nil {
		return err
	}

	concepts, err := marshalStrings(msg.Concepts)
	if err != nil {
		return fmt.Errorf("marshal concepts: %w", err)
	}
	embedding, err := marshalFloats(msg.Embedding)
	if err != nil {
		return fmt.Errorf("marshal embedding: %w", err)
	}

	key := msgKey(msg.Channel, msg.ID)
	pipe := s.client.TxPipeline()
	pipe.HSet(ctx, key,
		"user", msg.User,
		"text", msg.Text,
		"concepts", concepts,
		"stream_id", msg.StreamID,
		"time", strconv.FormatInt(msg.Time.UnixNano(), 10),
		"embedding", embedding,
	)
	pipe.Expire(ctx, key, s.ttl)
	pipe.SAdd(ctx, channelSetKey(msg.Channel), msg.ID)
	pipe.Expire(ctx, channelSetKey(msg.Channel), s.ttl)
	pipe.SAdd(ctx, streamSetKey(msg.Channel, msg.StreamID), msg.ID)
	pipe.Expire(ctx, streamSetKey(msg.Channel, msg.StreamID), s.ttl)
	if len(msg.Embedding) > 0 {
		pipe.VAdd(ctx, vecKey(msg.Channel), msg.ID, toVector(msg.Embedding))
		pipe.Expire(ctx, vecKey(msg.Channel), s.ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("add message: %w", err)
	}
	return nil
}

// Search returns the most similar live messages in this channel to the query
// embedding, up to limit. Only this channel's vector set is searched. An ID
// whose hash is missing is skipped and pruned (best effort) from the channel and
// vector sets.
func (s *RedisLiveStore) Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Message, error) {
	if err := validChannel(channel); err != nil {
		return nil, err
	}
	if len(embedding) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}

	ids, err := s.client.VSimWithArgs(ctx, vecKey(channel), toVector(embedding), &redis.VSimArgs{Count: int64(limit)}).Result()
	if err != nil {
		return nil, fmt.Errorf("vector search: %w", err)
	}

	// The stream ID of a stale ID is unknown without its hash, so only the
	// channel-wide sets are pruned.
	return s.loadIndexed(ctx, channel, "", ids)
}

// StreamMessages returns all live messages for a stream, oldest first. An ID
// whose hash is missing is skipped and pruned (best effort) from the stream,
// channel and vector sets; the Compactor reads through here, so compaction
// prunes too.
func (s *RedisLiveStore) StreamMessages(ctx context.Context, channel, streamID string) ([]Message, error) {
	if err := validChannel(channel); err != nil {
		return nil, err
	}
	if streamID == "" {
		return nil, nil
	}

	ids, err := s.client.SMembers(ctx, streamSetKey(channel, streamID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list stream ids: %w", err)
	}

	msgs, err := s.loadIndexed(ctx, channel, streamID, ids)
	if err != nil {
		return nil, err
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Time.Before(msgs[j].Time) })
	return msgs, nil
}

// RemoveMessages removes exactly the live messages with the given IDs from
// this stream. It does not re-read the stream, so a message added after the
// caller's snapshot is taken is left untouched. An invalid channel is an
// error even when ids is empty.
func (s *RedisLiveStore) RemoveMessages(ctx context.Context, channel, streamID string, ids []string) error {
	if err := validChannel(channel); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, msgKey(channel, id))
		if err := s.unindex(ctx, channel, streamID, id); err != nil {
			return err
		}
	}

	if err := s.client.Del(ctx, keys...).Err(); err != nil {
		return fmt.Errorf("delete stream messages: %w", err)
	}
	// Redis drops a set automatically when its last member is removed, so no
	// manual cleanup is needed (and a SMembers-then-Del here would race with a
	// concurrent add).
	return nil
}

// DeleteUser removes all live messages authored by user in this channel,
// matching the username case-insensitively (both sides go through
// NormalizeUser). It returns the number of messages removed.
//
// It finds the messages by scanning the channel's message keys (SCAN with
// MATCH and COUNT, never KEYS), not by reading the channel ID set. Under
// allkeys-lru that set can be evicted while the hashes and vectors remain, and
// the next Add recreates it holding only new IDs, so the set cannot show it
// holds every message. Each of the user's messages has its hash deleted and its
// ID removed from the vector, channel and stream sets.
//
// Limits:
//   - A hash that is already gone (expired or evicted, including between the
//     SCAN and the read) is skipped. DeleteUser does not prune its index
//     entries; reads do that.
//   - The author is recorded only in the hash. A vector entry whose hash was
//     evicted first cannot be attributed to the user, so DeleteUser cannot find
//     it. It stays until the vector set's TTL or a read prunes it.
//   - SCAN walks every key in the Redis database and MATCH only filters what it
//     returns, so the cost is O(keys in the database), not O(this channel's
//     messages). DeleteUser is meant for rare moderation use, not a hot path.
func (s *RedisLiveStore) DeleteUser(ctx context.Context, channel, user string) (int, error) {
	if err := validChannel(channel); err != nil {
		return 0, err
	}
	user = NormalizeUser(user)
	ids, err := s.scanMessageIDs(ctx, channel)
	if err != nil {
		return 0, err
	}

	removed := 0
	var keys []string
	for _, id := range ids {
		m, err := s.loadMessage(ctx, channel, id)
		if err != nil {
			if errors.Is(err, errMessageNotFound) {
				continue // expired since the scan returned it
			}
			return 0, err
		}
		if m.User != user {
			continue
		}
		keys = append(keys, msgKey(channel, id))
		if err := s.unindex(ctx, channel, m.StreamID, id); err != nil {
			return 0, err
		}
		removed++
	}

	if len(keys) > 0 {
		if err := s.client.Del(ctx, keys...).Err(); err != nil {
			return 0, fmt.Errorf("delete user messages: %w", err)
		}
	}
	return removed, nil
}

// scanMessageIDs returns the IDs of every message hash in this channel, using
// SCAN with a MATCH on the channel's message-key prefix, so only that channel's
// keys come back. SCAN may return a key more than once; the IDs are deduplicated.
// The caller has checked channel with validChannel, so it has no ':' and the
// prefix cannot match another channel's keys. As a second guard, a scanned ID
// containing ':' is skipped: it could only come from a key of some other
// channel whose name starts with this one followed by ':'.
func (s *RedisLiveStore) scanMessageIDs(ctx context.Context, channel string) ([]string, error) {
	prefix := msgKey(channel, "")
	match := escapeGlob(prefix) + "*"
	seen := make(map[string]struct{})
	var ids []string
	var cursor uint64
	for {
		page, next, err := s.client.Scan(ctx, cursor, match, scanCount).Result()
		if err != nil {
			return nil, fmt.Errorf("scan channel messages: %w", err)
		}
		for _, key := range page {
			id := strings.TrimPrefix(key, prefix)
			if _, dup := seen[id]; dup || id == "" || strings.Contains(id, ":") {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if next == 0 {
			return ids, nil
		}
		cursor = next
	}
}

// escapeGlob escapes redisGlobChars in s, so a MATCH pattern matches s
// literally.
func escapeGlob(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(redisGlobChars, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// unindex removes id from the channel's vector set and channel ID set and, when
// streamID is set, from that stream's ID set. It does not touch the message
// hash. Redis drops a set when its last member is removed, so an emptied set
// needs no cleanup.
func (s *RedisLiveStore) unindex(ctx context.Context, channel, streamID, id string) error {
	if err := s.client.VRem(ctx, vecKey(channel), id).Err(); err != nil {
		return fmt.Errorf("remove from vector set: %w", err)
	}
	if err := s.client.SRem(ctx, channelSetKey(channel), id).Err(); err != nil {
		return fmt.Errorf("remove from channel set: %w", err)
	}
	if streamID != "" {
		if err := s.client.SRem(ctx, streamSetKey(channel, streamID), id).Err(); err != nil {
			return fmt.Errorf("remove from stream set: %w", err)
		}
	}
	return nil
}

// loadIndexed loads the messages for ids, which the caller read from one of
// the channel's indexes, in order. Any load error other than a missing hash is
// returned.
//
// An ID whose hash is missing is skipped, and after the loop its index entries
// are pruned: the channel ID set and the vector set have their TTL refreshed on
// every Add, so while a channel stays active they would otherwise keep the IDs
// of messages that expired without being compacted. streamID, when set, also
// prunes that stream's ID set. Add writes the hash and its index entries in one
// MULTI/EXEC, so a missing hash means the message is gone, not half-written.
//
// Pruning is best effort: a failed prune is logged and the read still returns
// its results, so a Redis hiccup on cleanup never fails a search or a
// compaction. The stale ID stays indexed and is pruned on a later read.
func (s *RedisLiveStore) loadIndexed(ctx context.Context, channel, streamID string, ids []string) ([]Message, error) {
	msgs := make([]Message, 0, len(ids))
	var stale []string
	for _, id := range ids {
		m, err := s.loadMessage(ctx, channel, id)
		if err != nil {
			if errors.Is(err, errMessageNotFound) {
				stale = append(stale, id)
				continue
			}
			return nil, err
		}
		msgs = append(msgs, m)
	}
	for _, id := range stale {
		if err := s.unindex(ctx, channel, streamID, id); err != nil {
			s.logger.WarnContext(ctx, "prune stale live message id",
				"channel", channel, "stream_id", streamID, "id", id, "error", err)
		}
	}
	return msgs, nil
}

// loadMessage reads a single message hash. A missing (expired) hash yields
// errMessageNotFound so callers can skip it and prune its index entries.
func (s *RedisLiveStore) loadMessage(ctx context.Context, channel, id string) (Message, error) {
	fields, err := s.client.HGetAll(ctx, msgKey(channel, id)).Result()
	if err != nil {
		return Message{}, err
	}
	if len(fields) == 0 {
		return Message{}, errMessageNotFound
	}

	msg := Message{
		ID:       id,
		Channel:  channel,
		User:     fields["user"],
		Text:     fields["text"],
		StreamID: fields["stream_id"],
	}
	if ts, ok := fields["time"]; ok {
		n, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return Message{}, fmt.Errorf("parse time for %s: %w", id, err)
		}
		msg.Time = time.Unix(0, n)
	}
	if c, ok := fields["concepts"]; ok {
		if err := json.Unmarshal([]byte(c), &msg.Concepts); err != nil {
			return Message{}, fmt.Errorf("unmarshal concepts for %s: %w", id, err)
		}
	}
	if e, ok := fields["embedding"]; ok {
		if err := json.Unmarshal([]byte(e), &msg.Embedding); err != nil {
			return Message{}, fmt.Errorf("unmarshal embedding for %s: %w", id, err)
		}
	}
	return msg, nil
}

func toVector(v []float32) redis.Vector {
	f64 := make([]float64, len(v))
	for i, x := range v {
		f64[i] = float64(x)
	}
	return &redis.VectorValues{Val: f64}
}

func marshalStrings(ss []ConceptID) (string, error) {
	if len(ss) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(ss)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func marshalFloats(v []float32) (string, error) {
	if len(v) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
