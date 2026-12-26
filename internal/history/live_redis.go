package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/Soypete/twitch-llm-bot/internal/ontology"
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
}

// NewRedisLiveStore returns a LiveStore backed by client, which may be a
// standalone or cluster go-redis client (any redis.UniversalClient). A
// non-positive ttl falls back to the 48h default.
func NewRedisLiveStore(client redis.UniversalClient, ttl time.Duration) *RedisLiveStore {
	if ttl <= 0 {
		ttl = defaultLiveTTL
	}
	return &RedisLiveStore{client: client, ttl: ttl}
}

// newRedisLiveStoreForTest constructs a store from the narrow client interface
// so tests can substitute a fake without implementing redis.UniversalClient.
func newRedisLiveStoreForTest(client redisClient, ttl time.Duration) *RedisLiveStore {
	if ttl <= 0 {
		ttl = defaultLiveTTL
	}
	return &RedisLiveStore{client: client, ttl: ttl}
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
// transactional pipeline (one round trip) so a message is either fully indexed
// or not at all.
func (s *RedisLiveStore) Add(ctx context.Context, msg Message) error {
	msg.User = NormalizeUser(msg.User)
	if msg.ID == "" {
		return fmt.Errorf("message ID is required")
	}
	if msg.Channel == "" {
		return fmt.Errorf("message channel is required")
	}
	if msg.StreamID == "" {
		return fmt.Errorf("message stream ID is required")
	}
	for _, c := range msg.Concepts {
		if _, err := ontology.ParseConceptID(string(c)); err != nil {
			return fmt.Errorf("message %s has an invalid concept ID %q: %w", msg.ID, c, err)
		}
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
// embedding, up to limit. Only this channel's vector set is searched.
func (s *RedisLiveStore) Search(ctx context.Context, channel string, embedding []float32, limit int) ([]Message, error) {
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

	msgs := make([]Message, 0, len(ids))
	for _, id := range ids {
		m, err := s.loadMessage(ctx, channel, id)
		if err != nil {
			if errors.Is(err, errMessageNotFound) {
				continue // expired or missing; skip
			}
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}

// StreamMessages returns all live messages for a stream, oldest first.
func (s *RedisLiveStore) StreamMessages(ctx context.Context, channel, streamID string) ([]Message, error) {
	if streamID == "" {
		return nil, nil
	}

	ids, err := s.client.SMembers(ctx, streamSetKey(channel, streamID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list stream ids: %w", err)
	}

	msgs := make([]Message, 0, len(ids))
	for _, id := range ids {
		m, err := s.loadMessage(ctx, channel, id)
		if err != nil {
			if errors.Is(err, errMessageNotFound) {
				continue
			}
			return nil, err
		}
		msgs = append(msgs, m)
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Time.Before(msgs[j].Time) })
	return msgs, nil
}

// RemoveMessages removes exactly the live messages with the given IDs from
// this stream. It does not re-read the stream, so a message added after the
// caller's snapshot is taken is left untouched.
func (s *RedisLiveStore) RemoveMessages(ctx context.Context, channel, streamID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, msgKey(channel, id))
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
	}

	if err := s.client.Del(ctx, keys...).Err(); err != nil {
		return fmt.Errorf("delete stream messages: %w", err)
	}

	// Drop the stream set key if it is now empty.
	if streamID != "" {
		if remaining, err := s.client.SMembers(ctx, streamSetKey(channel, streamID)).Result(); err == nil && len(remaining) == 0 {
			_ = s.client.Del(ctx, streamSetKey(channel, streamID)).Err()
		}
	}
	return nil
}

// DeleteUser removes all live messages authored by user in this channel,
// matching the username case-insensitively (both sides go through
// NormalizeUser). It returns the number of messages removed.
func (s *RedisLiveStore) DeleteUser(ctx context.Context, channel, user string) (int, error) {
	user = NormalizeUser(user)
	ids, err := s.client.SMembers(ctx, channelSetKey(channel)).Result()
	if err != nil {
		return 0, fmt.Errorf("list channel ids: %w", err)
	}

	removed := 0
	var keys []string
	for _, id := range ids {
		m, err := s.loadMessage(ctx, channel, id)
		if err != nil {
			if errors.Is(err, errMessageNotFound) {
				continue
			}
			return 0, err
		}
		if m.User != user {
			continue
		}
		keys = append(keys, msgKey(channel, id))
		if err := s.client.VRem(ctx, vecKey(channel), id).Err(); err != nil {
			return 0, fmt.Errorf("remove from vector set: %w", err)
		}
		if err := s.client.SRem(ctx, channelSetKey(channel), id).Err(); err != nil {
			return 0, fmt.Errorf("remove from channel set: %w", err)
		}
		if m.StreamID != "" {
			if err := s.client.SRem(ctx, streamSetKey(channel, m.StreamID), id).Err(); err != nil {
				return 0, fmt.Errorf("remove from stream set: %w", err)
			}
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

// loadMessage reads a single message hash. A missing (expired) hash yields an
// error so callers can skip it.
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
		if n, err := strconv.ParseInt(ts, 10, 64); err == nil {
			msg.Time = time.Unix(0, n)
		}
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
