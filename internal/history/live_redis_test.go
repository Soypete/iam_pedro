package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeRedis is an in-memory stand-in for the redisClient interface. It backs
// the non-vector commands with real storage and implements vector search with
// a Go-side cosine, so the LiveStore logic is testable without Redis 8. The
// real VADD/VSIM round-trip is covered by the integration test gated on
// PEDRO_TEST_REDIS_URL.
type fakeRedis struct {
	mu              sync.Mutex
	hashes          map[string]map[string]string
	sets            map[string]map[string]struct{}
	vectors         map[string]map[string][]float64
	expiries        map[string]time.Duration
	hgetErrs        map[string]error
	pipelineExecs   int
	pipelineExecErr error
	delKeys         []string
	scanCalls       []scanCall
	scanErr         error
	vremErrs        map[string]error // VRem error by element
	afterScan       func()           // runs once the SCAN returns its last page
	closed          bool
}

// scanCall records the MATCH pattern and COUNT hint of one SCAN call.
type scanCall struct {
	match string
	count int64
}

// fakeScanPage caps how many keys one fake SCAN call returns, whatever the
// COUNT hint, so tests walk the cursor loop across several pages.
const fakeScanPage = 2

func newFakeRedis() *fakeRedis {
	return &fakeRedis{
		hashes:   make(map[string]map[string]string),
		sets:     make(map[string]map[string]struct{}),
		vectors:  make(map[string]map[string][]float64),
		expiries: make(map[string]time.Duration),
		hgetErrs: make(map[string]error),
	}
}

// setHGetErr makes HGetAll for key return err (models a transient Redis error).
func (f *fakeRedis) setHGetErr(key string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hgetErrs[key] = err
}

// dropHash removes a message hash, simulating TTL expiry.
func (f *fakeRedis) dropHash(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.hashes, key)
}

// evict removes any key, simulating TTL expiry or allkeys-lru eviction.
func (f *fakeRedis) evict(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.hashes, key)
	delete(f.sets, key)
	delete(f.vectors, key)
}

// hashExists reports whether the hash at key exists.
func (f *fakeRedis) hashExists(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.hashes[key]
	return ok
}

// Scan walks every key in sorted order, using the cursor as an offset. MATCH
// uses path.Match, which handles '*' and '\\' escapes like Redis for keys
// without '/'.
func (f *fakeRedis) Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd {
	cmd := f.scan(ctx, cursor, match, count)
	// Fire after the last page only: the fake's cursor is an offset into the
	// sorted keys, so deleting a key mid-scan would shift it, which real SCAN
	// (which returns every key present for the whole scan) does not do.
	if _, next := cmd.Val(); next == 0 && f.afterScan != nil {
		f.afterScan()
	}
	return cmd
}

func (f *fakeRedis) scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scanCalls = append(f.scanCalls, scanCall{match: match, count: count})
	cmd := redis.NewScanCmd(ctx, nil)
	if f.scanErr != nil {
		cmd.SetErr(f.scanErr)
		return cmd
	}
	all := make(map[string]struct{})
	for k := range f.hashes {
		all[k] = struct{}{}
	}
	for k := range f.sets {
		all[k] = struct{}{}
	}
	for k := range f.vectors {
		all[k] = struct{}{}
	}
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	end := int(cursor) + fakeScanPage
	if end > len(keys) {
		end = len(keys)
	}
	var page []string
	for _, k := range keys[cursor:end] {
		if ok, _ := path.Match(match, k); match == "" || ok {
			page = append(page, k)
		}
	}
	next := uint64(end)
	if end == len(keys) {
		next = 0
	}
	cmd.SetVal(page, next)
	return cmd
}

// setHas reports whether member is in the set at key.
func (f *fakeRedis) setHas(key, member string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.sets[key][member]
	return ok
}

// vecHas reports whether element is in the vector set at key.
func (f *fakeRedis) vecHas(key, element string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.vectors[key][element]
	return ok
}

func (f *fakeRedis) HSet(ctx context.Context, key string, values ...interface{}) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hashes[key]
	if !ok {
		h = make(map[string]string)
		f.hashes[key] = h
	}
	for i := 0; i+1 < len(values); i += 2 {
		h[fmt.Sprint(values[i])] = fmt.Sprint(values[i+1])
	}
	cmd := redis.NewIntCmd(ctx, "hset")
	cmd.SetVal(int64(len(values) / 2))
	return cmd
}

func (f *fakeRedis) HGetAll(ctx context.Context, key string) *redis.MapStringStringCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewMapStringStringCmd(ctx, "hgetall")
	if err, ok := f.hgetErrs[key]; ok {
		cmd.SetErr(err)
		return cmd
	}
	cmd.SetVal(f.hashes[key])
	return cmd
}

func (f *fakeRedis) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delKeys = append(f.delKeys, keys...)
	var n int64
	for _, k := range keys {
		if _, ok := f.hashes[k]; ok {
			delete(f.hashes, k)
			n++
		}
		if _, ok := f.sets[k]; ok {
			delete(f.sets, k)
			n++
		}
		if _, ok := f.vectors[k]; ok {
			delete(f.vectors, k)
			n++
		}
	}
	cmd := redis.NewIntCmd(ctx, "del")
	cmd.SetVal(n)
	return cmd
}

func (f *fakeRedis) Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewBoolCmd(ctx, "expire")
	_, h := f.hashes[key]
	_, s := f.sets[key]
	_, v := f.vectors[key]
	if h || s || v {
		f.expiries[key] = expiration
		cmd.SetVal(true)
	} else {
		cmd.SetVal(false)
	}
	return cmd
}

func (f *fakeRedis) SAdd(ctx context.Context, key string, values ...interface{}) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sets[key]
	if !ok {
		s = make(map[string]struct{})
		f.sets[key] = s
	}
	var n int64
	for _, v := range values {
		k := fmt.Sprint(v)
		if _, exists := s[k]; !exists {
			s[k] = struct{}{}
			n++
		}
	}
	cmd := redis.NewIntCmd(ctx, "sadd")
	cmd.SetVal(n)
	return cmd
}

func (f *fakeRedis) SMembers(ctx context.Context, key string) *redis.StringSliceCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.sets[key] {
		out = append(out, k)
	}
	cmd := redis.NewStringSliceCmd(ctx, "smembers")
	cmd.SetVal(out)
	return cmd
}

func (f *fakeRedis) SRem(ctx context.Context, key string, members ...interface{}) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	if s, ok := f.sets[key]; ok {
		for _, m := range members {
			k := fmt.Sprint(m)
			if _, exists := s[k]; exists {
				delete(s, k)
				n++
			}
		}
	}
	cmd := redis.NewIntCmd(ctx, "srem")
	cmd.SetVal(n)
	return cmd
}

func (f *fakeRedis) VAdd(ctx context.Context, key, element string, val redis.Vector) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	vs, ok := f.vectors[key]
	if !ok {
		vs = make(map[string][]float64)
		f.vectors[key] = vs
	}
	vs[element] = vectorToFloat64(val)
	cmd := redis.NewBoolCmd(ctx, "vadd")
	cmd.SetVal(true)
	return cmd
}

func (f *fakeRedis) VRem(ctx context.Context, key, element string) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewBoolCmd(ctx, "vrem")
	if err, ok := f.vremErrs[element]; ok {
		cmd.SetErr(err)
		return cmd
	}
	if vs, ok := f.vectors[key]; ok {
		if _, exists := vs[element]; exists {
			delete(vs, element)
			cmd.SetVal(true)
			return cmd
		}
	}
	cmd.SetVal(false)
	return cmd
}

func (f *fakeRedis) VSimWithArgs(ctx context.Context, key string, val redis.Vector, args *redis.VSimArgs) *redis.StringSliceCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	query := vectorToFloat64(val)
	type scoredEntry struct {
		id    string
		score float64
	}
	var scored []scoredEntry
	if vs, ok := f.vectors[key]; ok {
		for id, v := range vs {
			scored = append(scored, scoredEntry{id: id, score: cosineSim(query, v)})
		}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].id < scored[j].id
	})
	count := int(args.Count)
	if count <= 0 || count > len(scored) {
		count = len(scored)
	}
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, scored[i].id)
	}
	cmd := redis.NewStringSliceCmd(ctx, "vsim")
	cmd.SetVal(out)
	return cmd
}

func (f *fakeRedis) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeRedis) TxPipeline() redis.Pipeliner {
	return &fakePipeline{f: f}
}

func (f *fakeRedis) pipelineExecCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pipelineExecs
}

// setPipelineExecErr makes the next (and subsequent) TxPipeline Exec return err,
// modeling a failed MULTI/EXEC round trip.
func (f *fakeRedis) setPipelineExecErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipelineExecErr = err
}

// fakePipeline applies the commands the store queues to the underlying fake
// immediately (there is no server to round-trip to) and counts Exec calls so a
// test can assert a single round trip. It embeds a nil redis.Pipeliner to
// satisfy the interface; only the methods Add uses are overridden.
type fakePipeline struct {
	redis.Pipeliner
	f *fakeRedis
}

func (p *fakePipeline) HSet(ctx context.Context, key string, values ...interface{}) *redis.IntCmd {
	return p.f.HSet(ctx, key, values...)
}

func (p *fakePipeline) Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd {
	return p.f.Expire(ctx, key, expiration)
}

func (p *fakePipeline) SAdd(ctx context.Context, key string, values ...interface{}) *redis.IntCmd {
	return p.f.SAdd(ctx, key, values...)
}

func (p *fakePipeline) VAdd(ctx context.Context, key, element string, val redis.Vector) *redis.BoolCmd {
	return p.f.VAdd(ctx, key, element, val)
}

func (p *fakePipeline) Exec(ctx context.Context) ([]redis.Cmder, error) {
	p.f.mu.Lock()
	p.f.pipelineExecs++
	err := p.f.pipelineExecErr
	p.f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return nil, nil
}

func (f *fakeRedis) ttlFor(key string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.expiries[key]
}

func vectorToFloat64(val redis.Vector) []float64 {
	if vv, ok := val.(*redis.VectorValues); ok {
		return vv.Val
	}
	return nil
}

func cosineSim(a, b []float64) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// testEmbeddingDim is the embedding dimension the test store expects; the test
// vectors are small (2-dim) so vector-search ordering is easy to reason about.
const testEmbeddingDim = 2

// newRedisLiveStoreForTest constructs a store from the narrow client interface
// so tests can substitute a fake without implementing redis.UniversalClient. It
// expects testEmbeddingDim-dimensional embeddings.
func newRedisLiveStoreForTest(client redisClient, ttl time.Duration) *RedisLiveStore {
	return newStore(client, ttl, testEmbeddingDim)
}

func testMsg(id, user, stream string, embedding []float32, at time.Time) Message {
	return Message{
		ID:        id,
		Channel:   "soypetetech",
		StreamID:  stream,
		User:      user,
		Text:      "hello " + id,
		Concepts:  []ConceptID{"sw:Go"},
		Embedding: embedding,
		Time:      at,
	}
}

func TestRedisLiveStore_AddStoresMessage(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	msg := testMsg("m1", "alice", "s1", []float32{1, 0}, time.Now())
	if err := store.Add(ctx, msg); err != nil {
		t.Fatalf("Add: %v", err)
	}

	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 message, got %d", len(got))
	}
	if got[0].ID != "m1" || got[0].User != "alice" || got[0].Text != "hello m1" {
		t.Errorf("unexpected message: %+v", got[0])
	}
	if len(got[0].Concepts) != 1 || got[0].Concepts[0] != "sw:Go" {
		t.Errorf("expected concepts [sw:Go], got %v", got[0].Concepts)
	}
	if len(got[0].Embedding) != 2 || got[0].Embedding[0] != 1 || got[0].Embedding[1] != 0 {
		t.Errorf("expected embedding [1 0], got %v", got[0].Embedding)
	}

	// Every key the message touched must carry the configured TTL.
	for _, key := range []string{
		msgKey("soypetetech", "m1"),
		channelSetKey("soypetetech"),
		streamSetKey("soypetetech", "s1"),
		vecKey("soypetetech"),
	} {
		if f.ttlFor(key) != time.Hour {
			t.Errorf("expected 1h TTL on %s, got %v", key, f.ttlFor(key))
		}
	}
}

// TestRedisLiveStore_AddStoresCanonicalConceptID verifies a non-canonical
// concept ID is stored in its canonical form (angle brackets trimmed).
func TestRedisLiveStore_AddStoresCanonicalConceptID(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	msg := testMsg("m1", "alice", "s1", []float32{1, 0}, time.Now())
	msg.Concepts = []ConceptID{"<sw:Go>"}
	if err := store.Add(ctx, msg); err != nil {
		t.Fatalf("Add: %v", err)
	}
	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if len(got) != 1 || len(got[0].Concepts) != 1 || got[0].Concepts[0] != "sw:Go" {
		t.Errorf("expected concepts [sw:Go], got %v", got[0].Concepts)
	}
}

func TestRedisLiveStore_AddValidation(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, Message{Channel: "c"}); err == nil {
		t.Error("expected error for empty ID")
	}
	if err := store.Add(ctx, Message{ID: "m1"}); err == nil {
		t.Error("expected error for empty channel")
	}
	if err := store.Add(ctx, Message{ID: "m1", Channel: "c"}); err == nil {
		t.Error("expected error for empty stream ID")
	}
	if err := store.Add(ctx, Message{ID: "m1", Channel: "c", StreamID: "s1", Concepts: []ConceptID{"Go"}}); err == nil {
		t.Error("expected error for a concept ID without a prefix:local form")
	}
	if err := store.Add(ctx, Message{ID: "m1", Channel: "c", StreamID: "s1", Embedding: []float32{1, 0, 0}}); err == nil {
		t.Error("expected error for a 3-dim embedding (this store expects 2)")
	}
	// A rejected message must not be stored: the last full-key candidate
	// (m1/c/s1) was rejected for its concept ID, so that stream is empty.
	got, err := store.StreamMessages(ctx, "c", "s1")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected no stored messages after rejection, got %d", len(got))
	}
}

func TestRedisLiveStore_AddUsesPipeline(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	msg := testMsg("m1", "alice", "s1", []float32{1, 0}, time.Now())
	if err := store.Add(ctx, msg); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// All the HSET/EXPIRE/SADD/VADD writes must go through a single
	// transactional pipeline (one round trip).
	if got := f.pipelineExecCount(); got != 1 {
		t.Errorf("expected exactly 1 pipeline Exec, got %d", got)
	}
	// The message and its indexes must be present.
	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if len(got) != 1 || got[0].ID != "m1" {
		t.Errorf("expected the message to be stored, got %+v", got)
	}
}

// TestRedisLiveStore_AddPipelineExecFails ensures Add surfaces a failed
// MULTI/EXEC round trip instead of reporting success.
func TestRedisLiveStore_AddPipelineExecFails(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	f.setPipelineExecErr(errors.New("redis: connection reset"))
	err := store.Add(ctx, testMsg("m1", "alice", "s1", []float32{1, 0}, time.Now()))
	if err == nil {
		t.Fatal("expected Add to fail when the pipeline Exec fails")
	}
	if !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("expected the Exec error to be surfaced, got %v", err)
	}
}

func TestRedisLiveStore_StreamMessagesOrdered(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	base := time.Now()
	// Insert out of order.
	if err := store.Add(ctx, testMsg("c", "u", "s1", nil, base.Add(2*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("a", "u", "s1", nil, base)); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("b", "u", "s1", nil, base.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}

	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("expected %d messages, got %d", len(want), len(got))
	}
	for i, w := range want {
		if got[i].ID != w {
			t.Errorf("expected message %d to be %q, got %q", i, w, got[i].ID)
		}
	}
}

func TestRedisLiveStore_RemoveMessages(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("m1", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("m2", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("m3", "u", "s2", []float32{1, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}

	// Remove only m1; m2 (same stream) and m3 (other stream) must survive.
	if err := store.RemoveMessages(ctx, "soypetetech", "s1", []string{"m1"}); err != nil {
		t.Fatalf("RemoveMessages: %v", err)
	}

	if got, _ := store.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 1 || got[0].ID != "m2" {
		t.Errorf("expected only m2 in s1, got %+v", got)
	}
	if got, _ := store.StreamMessages(ctx, "soypetetech", "s2"); len(got) != 1 || got[0].ID != "m3" {
		t.Errorf("expected m3 in s2, got %+v", got)
	}
	// The removed message must no longer be searchable.
	got, err := store.Search(ctx, "soypetetech", []float32{1, 0}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.ID == "m1" {
			t.Error("removed message m1 should not be searchable")
		}
	}
}

// TestRedisLiveStore_RemoveMessagesNeverDeletesStreamSetKey guards the old
// SMembers-then-Del race: emptying a stream must not Del the stream-set key
// (Redis drops empty sets itself), so a concurrent add cannot be wiped.
func TestRedisLiveStore_RemoveMessagesNeverDeletesStreamSetKey(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("only", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	// Remove the sole message, which empties the stream set.
	if err := store.RemoveMessages(ctx, "soypetetech", "s1", []string{"only"}); err != nil {
		t.Fatalf("RemoveMessages: %v", err)
	}

	for _, k := range f.delKeys {
		if k == streamSetKey("soypetetech", "s1") {
			t.Fatalf("RemoveMessages must not Del the stream-set key %q (race with a concurrent add)", k)
		}
	}
}

// TestRedisLiveStore_RemoveMessagesKeepsLateAdd proves the snapshot semantics:
// a message added after the ID list was captured is not removed.
func TestRedisLiveStore_RemoveMessagesKeepsLateAdd(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("m1", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	// Snapshot the IDs, then add a late message (as the Compactor would see a
	// new chat message arrive mid-summarize).
	snapshot := []string{"m1"}
	if err := store.Add(ctx, testMsg("late", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveMessages(ctx, "soypetetech", "s1", snapshot); err != nil {
		t.Fatalf("RemoveMessages: %v", err)
	}

	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "late" {
		t.Errorf("expected only the late message to survive, got %+v", got)
	}
}

func TestRedisLiveStore_DeleteUser(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("a1", "alice", "s1", nil, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("a2", "alice", "s1", nil, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("b1", "bob", "s1", nil, time.Now())); err != nil {
		t.Fatal(err)
	}

	// "ALICE" must match the stored (normalized) "alice" and remove both of
	// her messages.
	removed, err := store.DeleteUser(ctx, "soypetetech", "ALICE")
	if err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if removed != 2 {
		t.Errorf("expected 2 messages removed, got %d", removed)
	}

	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "b1" {
		t.Errorf("expected only bob's message to remain, got %+v", got)
	}
}

// TestRedisLiveStore_DeleteUserAfterChannelSetEvicted: with allkeys-lru the
// channel ID set can be evicted while message hashes and vectors remain.
// DeleteUser must still find and delete the user's live messages, and only in
// the one channel.
func TestRedisLiveStore_DeleteUserAfterChannelSetEvicted(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	for _, m := range []Message{
		testMsg("a1", "alice", "s1", []float32{1, 0}, time.Now()),
		testMsg("a2", "alice", "s2", []float32{0, 1}, time.Now()),
		testMsg("a3", "alice", "s2", nil, time.Now()),
		testMsg("b1", "bob", "s1", []float32{1, 1}, time.Now()),
	} {
		if err := store.Add(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	other := testMsg("o1", "alice", "s9", []float32{1, 0}, time.Now())
	other.Channel = "otherchannel"
	if err := store.Add(ctx, other); err != nil {
		t.Fatal(err)
	}
	f.evict(channelSetKey("soypetetech"))

	removed, err := store.DeleteUser(ctx, "soypetetech", "Alice")
	if err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if removed != 3 {
		t.Errorf("expected 3 messages removed, got %d", removed)
	}
	for _, c := range []struct{ id, stream string }{{"a1", "s1"}, {"a2", "s2"}, {"a3", "s2"}} {
		if f.hashExists(msgKey("soypetetech", c.id)) {
			t.Errorf("hash for %s must be deleted", c.id)
		}
		assertPruned(t, f, "soypetetech", c.stream, c.id)
	}
	if !f.hashExists(msgKey("soypetetech", "b1")) || !f.vecHas(vecKey("soypetetech"), "b1") {
		t.Error("bob's message must survive")
	}
	if !f.hashExists(msgKey("otherchannel", "o1")) || !f.vecHas(vecKey("otherchannel"), "o1") {
		t.Error("alice's message in another channel must survive")
	}

	wantMatch := "pedro:live:msg:soypetetech:*"
	if len(f.scanCalls) < 2 {
		t.Fatalf("expected the SCAN cursor loop to take several pages, got %d calls", len(f.scanCalls))
	}
	for _, c := range f.scanCalls {
		if c.match != wantMatch || c.count != scanCount {
			t.Errorf("expected SCAN MATCH %q COUNT %d, got %+v", wantMatch, scanCount, c)
		}
	}
}

// TestRedisLiveStore_DeleteUserAfterChannelSetRecreated: an evicted channel
// set is recreated by the next Add and then holds only new IDs. DeleteUser must
// still delete the user's older messages.
func TestRedisLiveStore_DeleteUserAfterChannelSetRecreated(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("a1", "alice", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.evict(channelSetKey("soypetetech"))
	if err := store.Add(ctx, testMsg("a2", "alice", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}

	removed, err := store.DeleteUser(ctx, "soypetetech", "alice")
	if err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if removed != 2 {
		t.Errorf("expected 2 messages removed, got %d", removed)
	}
	if got, _ := store.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 0 {
		t.Errorf("expected no live messages left, got %+v", got)
	}
	if f.vecHas(vecKey("soypetetech"), "a1") || f.vecHas(vecKey("soypetetech"), "a2") {
		t.Error("alice's vectors must be removed")
	}
}

// TestRedisLiveStore_DeleteUserHashGoneAfterScan: a hash SCAN returned can
// expire before DeleteUser reads it. DeleteUser skips it without error, does
// not count it, and still deletes the user's other messages.
func TestRedisLiveStore_DeleteUserHashGoneAfterScan(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("a1", "alice", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("a2", "alice", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.afterScan = func() { f.dropHash(msgKey("soypetetech", "a1")) }

	removed, err := store.DeleteUser(ctx, "soypetetech", "alice")
	if err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if removed != 1 {
		t.Errorf("expected 1 message removed (a1 expired after the scan), got %d", removed)
	}
	if f.hashExists(msgKey("soypetetech", "a2")) {
		t.Error("a2 must be deleted")
	}
	// DeleteUser skips a gone hash without pruning it; reads prune.
	if !f.setHas(channelSetKey("soypetetech"), "a1") {
		t.Error("DeleteUser is documented not to prune a hash that is already gone")
	}
}

// TestRedisLiveStore_DeleteUserRetryAfterPartialFailure: a failure partway
// through returns 0 and may leave some messages unindexed but not deleted. A
// retry finds them by their hashes and completes the deletion.
func TestRedisLiveStore_DeleteUserRetryAfterPartialFailure(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("a1", "alice", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("a2", "alice", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.vremErrs = map[string]error{"a2": errors.New("connection reset")}

	removed, err := store.DeleteUser(ctx, "soypetetech", "alice")
	if err == nil {
		t.Fatal("expected the VRem error to be returned")
	}
	if removed != 0 {
		t.Errorf("expected 0 on error, got %d", removed)
	}

	f.vremErrs = nil
	removed, err = store.DeleteUser(ctx, "soypetetech", "alice")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if removed != 2 {
		t.Errorf("expected the retry to remove both messages, got %d", removed)
	}
	for _, id := range []string{"a1", "a2"} {
		if f.hashExists(msgKey("soypetetech", id)) {
			t.Errorf("hash for %s must be deleted after the retry", id)
		}
		assertPruned(t, f, "soypetetech", "s1", id)
	}
}

// TestRedisLiveStore_DeleteUserScanError ensures a failed SCAN is returned,
// not reported as zero messages removed.
func TestRedisLiveStore_DeleteUserScanError(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("a1", "alice", "s1", nil, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.scanErr = errors.New("connection reset")
	if _, err := store.DeleteUser(ctx, "soypetetech", "alice"); err == nil {
		t.Fatal("expected the SCAN error to be returned")
	}
	if !f.hashExists(msgKey("soypetetech", "a1")) {
		t.Error("nothing should be deleted when the scan fails")
	}
}

// TestRedisLiveStore_DeleteUserStaysInChannel: a SCAN for channel "a" matches
// keys of a channel "a:b". Such a channel can't be stored (validChannel rejects
// ':'), but if its keys exist, DeleteUser("a", ...) must still leave them alone.
func TestRedisLiveStore_DeleteUserStaysInChannel(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	m := testMsg("x", "alice", "s1", []float32{1, 0}, time.Now())
	m.Channel = "a"
	if err := store.Add(ctx, m); err != nil {
		t.Fatal(err)
	}
	// Write channel "a:b"'s message directly: Add would reject the name.
	foreign := msgKey("a:b", "x")
	f.HSet(ctx, foreign, "user", "alice", "stream_id", "s1")
	f.VAdd(ctx, vecKey("a:b"), "x", toVector([]float32{1, 0}))

	removed, err := store.DeleteUser(ctx, "a", "alice")
	if err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if removed != 1 {
		t.Errorf("expected 1 message removed, got %d", removed)
	}
	if f.hashExists(msgKey("a", "x")) {
		t.Error("channel a's message must be deleted")
	}
	if !f.hashExists(foreign) || !f.vecHas(vecKey("a:b"), "x") {
		t.Error("channel a:b's message must survive DeleteUser on channel a")
	}
}

// TestRedisLiveStore_RejectsInvalidChannel: every entry point that takes a
// channel rejects an empty name, ':' and the glob characters.
func TestRedisLiveStore_RejectsInvalidChannel(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	for _, ch := range []string{"", "a:b", "a*", "a?", "a[b", "a]", `a\b`} {
		m := testMsg("m1", "u", "s1", []float32{1, 0}, time.Now())
		m.Channel = ch
		if err := store.Add(ctx, m); err == nil {
			t.Errorf("Add: expected an error for channel %q", ch)
		}
		if _, err := store.Search(ctx, ch, []float32{1, 0}, 5); err == nil {
			t.Errorf("Search: expected an error for channel %q", ch)
		}
		if _, err := store.StreamMessages(ctx, ch, "s1"); err == nil {
			t.Errorf("StreamMessages: expected an error for channel %q", ch)
		}
		if _, err := store.DeleteUser(ctx, ch, "u"); err == nil {
			t.Errorf("DeleteUser: expected an error for channel %q", ch)
		}
		// The channel is checked before the empty-IDs early return.
		if err := store.RemoveMessages(ctx, ch, "s1", nil); err == nil {
			t.Errorf("RemoveMessages (no IDs): expected an error for channel %q", ch)
		}
		if err := store.RemoveMessages(ctx, ch, "s1", []string{"m1"}); err == nil {
			t.Errorf("RemoveMessages: expected an error for channel %q", ch)
		}
		if _, err := store.StreamMessages(ctx, ch, "s1"); !errors.Is(err, ErrInvalidChannel) {
			t.Errorf("expected ErrInvalidChannel for channel %q, got %v", ch, err)
		}
		if err := store.Add(ctx, m); !errors.Is(err, ErrInvalidChannel) {
			t.Errorf("Add: expected ErrInvalidChannel for channel %q, got %v", ch, err)
		}
	}
	if len(f.scanCalls) != 0 {
		t.Errorf("an invalid channel must be rejected before any SCAN, got %d calls", len(f.scanCalls))
	}
	if err := validChannel("soypetetech_2"); err != nil {
		t.Errorf("a Twitch login must be valid: %v", err)
	}
}

// TestRedisLiveStore_AddRejectsInvalidID: a message ID is a key segment, so it
// follows the channel rule. Otherwise Add would store "x:y" and DeleteUser,
// which skips scanned IDs containing ':', could never delete it.
func TestRedisLiveStore_AddRejectsInvalidID(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	for _, id := range []string{"x:y", "x*", "x?", "x[", "x]", `x\y`} {
		if err := store.Add(ctx, testMsg(id, "u", "s1", []float32{1, 0}, time.Now())); err == nil {
			t.Errorf("Add: expected an error for message ID %q", id)
		}
	}
	if got, _ := store.StreamMessages(ctx, "soypetetech", "s1"); len(got) != 0 {
		t.Errorf("no message with an invalid ID may be stored, got %+v", got)
	}
	if err := store.Add(ctx, testMsg("3f2b9c1e-uuid_ok", "u", "s1", nil, time.Now())); err != nil {
		t.Errorf("a UUID-style ID must be accepted: %v", err)
	}
}

func TestEscapeGlob(t *testing.T) {
	if got, want := escapeGlob(`a*b?c[d]e\f`), `a\*b\?c\[d\]e\\f`; got != want {
		t.Errorf("escapeGlob = %q, want %q", got, want)
	}
	if got := escapeGlob("soypetetech"); got != "soypetetech" {
		t.Errorf("escapeGlob changed a plain name: %q", got)
	}
}

func TestRedisLiveStore_Search(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("A", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("B", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("C", "u", "s1", []float32{1, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}

	got, err := store.Search(ctx, "soypetetech", []float32{1, 0}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 results, got %d", len(got))
	}
	if got[0].ID != "A" || got[1].ID != "C" {
		t.Errorf("expected order A, C; got %s, %s", got[0].ID, got[1].ID)
	}
}

func TestRedisLiveStore_SearchEmptyEmbedding(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	got, err := store.Search(context.Background(), "soypetetech", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("expected no results for empty embedding, got %d", len(got))
	}
}

// TestRedisLiveStore_PropagatesTransientError ensures a non-not-found error
// from loading a hash is propagated, not silently skipped.
func TestRedisLiveStore_PropagatesTransientError(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("m1", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.setHGetErr(msgKey("soypetetech", "m1"), errors.New("connection reset"))

	if _, err := store.StreamMessages(ctx, "soypetetech", "s1"); err == nil {
		t.Error("expected transient error to be propagated from StreamMessages")
	}
	if _, err := store.Search(ctx, "soypetetech", []float32{1, 0}, 10); err == nil {
		t.Error("expected transient error to be propagated from Search")
	}
	if _, err := store.DeleteUser(ctx, "soypetetech", "u"); err == nil {
		t.Error("expected transient error to be propagated from DeleteUser")
	}
}

// TestRedisLiveStore_SkipsMissingMessage ensures a missing (expired) hash is
// skipped, not treated as an error.
func TestRedisLiveStore_SkipsMissingMessage(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("m1", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	// Expire the hash but leave it in the stream set.
	f.dropHash(msgKey("soypetetech", "m1"))

	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("expected missing message to be skipped, got error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected no messages, got %d", len(got))
	}
}

// assertPruned fails the test if id is still indexed in the channel ID set or
// the vector set (and, when streamID is set, the stream ID set).
func assertPruned(t *testing.T, f *fakeRedis, channel, streamID, id string) {
	t.Helper()
	if f.setHas(channelSetKey(channel), id) {
		t.Errorf("stale ID %q still in the channel ID set", id)
	}
	if f.vecHas(vecKey(channel), id) {
		t.Errorf("stale ID %q still in the vector set", id)
	}
	if streamID != "" && f.setHas(streamSetKey(channel, streamID), id) {
		t.Errorf("stale ID %q still in the stream ID set", id)
	}
}

// TestRedisLiveStore_SearchPrunesStaleID: the channel and vector sets get their
// TTL refreshed on every Add, so an ID whose hash expired stays in them while
// the channel is active. Search must skip it and remove it from both sets.
func TestRedisLiveStore_SearchPrunesStaleID(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("old", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("new", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.dropHash(msgKey("soypetetech", "old"))

	got, err := store.Search(ctx, "soypetetech", []float32{1, 0}, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].ID != "new" {
		t.Errorf("expected only the live message, got %+v", got)
	}
	assertPruned(t, f, "soypetetech", "", "old")
	if !f.setHas(channelSetKey("soypetetech"), "new") || !f.vecHas(vecKey("soypetetech"), "new") {
		t.Error("the live message must stay indexed")
	}
}

// TestRedisLiveStore_StreamMessagesPrunesStaleID: reading a stream skips a
// missing hash and removes its ID from the channel, vector and stream sets.
func TestRedisLiveStore_StreamMessagesPrunesStaleID(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("old", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("new", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.dropHash(msgKey("soypetetech", "old"))

	got, err := store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if len(got) != 1 || got[0].ID != "new" {
		t.Errorf("expected only the live message, got %+v", got)
	}
	assertPruned(t, f, "soypetetech", "s1", "old")
}

// TestRedisLiveStore_CompactPrunesStaleID: compaction reads the stream through
// StreamMessages, so a stale ID is pruned and only live messages are archived.
func TestRedisLiveStore_CompactPrunesStaleID(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("old", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("new", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.dropHash(msgKey("soypetetech", "old"))

	archive := &fakeArchive{}
	c := NewCompactor(store, archive, &fakeSummarizer{text: "s"}, &fakeEmbedder{vec: []float32{1, 0}})
	if err := c.Compact(ctx, "soypetetech", "s1"); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if len(archive.sessions) != 1 || archive.sessions[0].MessageCount != 1 {
		t.Fatalf("expected one session with 1 message, got %+v", archive.sessions)
	}
	assertPruned(t, f, "soypetetech", "s1", "old")
	assertPruned(t, f, "soypetetech", "s1", "new") // cleared after commit
}

// TestRedisLiveStore_ReadsSurvivePruneFailure: pruning a stale ID is best
// effort. If the prune write fails, Search, StreamMessages and compaction still
// return their results, and the failure is logged.
func TestRedisLiveStore_ReadsSurvivePruneFailure(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, time.Hour)
	var logs bytes.Buffer
	store.logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()

	if err := store.Add(ctx, testMsg("old", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, testMsg("new", "u", "s1", []float32{0, 1}, time.Now())); err != nil {
		t.Fatal(err)
	}
	f.dropHash(msgKey("soypetetech", "old"))
	f.vremErrs = map[string]error{"old": errors.New("connection reset")}

	got, err := store.Search(ctx, "soypetetech", []float32{1, 0}, 10)
	if err != nil {
		t.Fatalf("Search must not fail on a prune error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "new" {
		t.Errorf("Search: expected only the live message, got %+v", got)
	}
	got, err = store.StreamMessages(ctx, "soypetetech", "s1")
	if err != nil {
		t.Fatalf("StreamMessages must not fail on a prune error: %v", err)
	}
	if len(got) != 1 || got[0].ID != "new" {
		t.Errorf("StreamMessages: expected only the live message, got %+v", got)
	}

	archive := &fakeArchive{}
	c := NewCompactor(store, archive, &fakeSummarizer{text: "s"}, &fakeEmbedder{vec: []float32{1, 0}})
	if err := c.Compact(ctx, "soypetetech", "s1"); err != nil {
		t.Fatalf("Compact must not fail on a prune error: %v", err)
	}
	if len(archive.sessions) != 1 || archive.sessions[0].MessageCount != 1 {
		t.Errorf("expected one session with 1 message, got %+v", archive.sessions)
	}

	if !strings.Contains(logs.String(), "prune stale") || !strings.Contains(logs.String(), "connection reset") {
		t.Errorf("expected the prune failure to be logged, got %q", logs.String())
	}
	if !f.setHas(channelSetKey("soypetetech"), "old") {
		t.Error("the failed prune leaves the stale ID for a later read")
	}
}

func TestRedisLiveStore_DefaultTTL(t *testing.T) {
	f := newFakeRedis()
	store := newRedisLiveStoreForTest(f, 0) // falls back to default
	if err := store.Add(context.Background(), testMsg("m1", "u", "s1", []float32{1, 0}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := f.ttlFor(msgKey("soypetetech", "m1")); got != defaultLiveTTL {
		t.Errorf("expected default TTL %v, got %v", defaultLiveTTL, got)
	}
}

// TestRedisLiveStore_RealRedis exercises the real VADD/VSIM round-trip against
// a live Redis 8. It is skipped unless PEDRO_TEST_REDIS_URL is set.
func TestRedisLiveStore_RealRedis(t *testing.T) {
	url := os.Getenv("PEDRO_TEST_REDIS_URL")
	if url == "" {
		t.Skip("PEDRO_TEST_REDIS_URL not set; skipping real Redis vector search test")
	}

	ctx := context.Background()
	store, err := NewRedisLiveStoreFromURL(ctx, url, time.Hour)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = store.Close() }()

	channel := "pedro-test"
	streamID := "pedro-test-stream"

	// Clean any leftovers from a previous run.
	if err := removeAllLive(t, store, ctx, channel, streamID); err != nil {
		t.Fatalf("clear: %v", err)
	}

	if err := store.Add(ctx, Message{
		ID: "r1", Channel: channel, StreamID: streamID, User: "alice",
		Text: "golang", Concepts: []ConceptID{"sw:Go"}, Embedding: unitVec(EmbeddingDim, 0), Time: time.Now(),
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := store.Add(ctx, Message{
		ID: "r2", Channel: channel, StreamID: streamID, User: "bob",
		Text: "python", Concepts: []ConceptID{"sw:Py"}, Embedding: unitVec(EmbeddingDim, 1), Time: time.Now(),
	}); err != nil {
		t.Fatalf("add: %v", err)
	}

	got, err := store.Search(ctx, channel, unitVec(EmbeddingDim, 0), 1)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) != 1 || got[0].ID != "r1" {
		t.Errorf("expected top result r1, got %+v", got)
	}

	// Drop the channel ID set, as allkeys-lru eviction would: DeleteUser must
	// still find alice's message through SCAN.
	if err := store.client.Del(ctx, channelSetKey(channel)).Err(); err != nil {
		t.Fatalf("drop channel set: %v", err)
	}
	removed, err := store.DeleteUser(ctx, channel, "alice")
	if err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if removed != 1 {
		t.Errorf("expected 1 message removed, got %d", removed)
	}
	remaining, err := store.StreamMessages(ctx, channel, streamID)
	if err != nil {
		t.Fatalf("stream messages: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != "r2" {
		t.Errorf("expected only r2 to remain, got %+v", remaining)
	}

	if err := removeAllLive(t, store, ctx, channel, streamID); err != nil {
		t.Fatalf("final clear: %v", err)
	}
}

// unitVec returns a dim-dimensional vector with a 1 at index i. The real store
// expects EmbeddingDim-dimensional embeddings.
func unitVec(dim, i int) []float32 {
	v := make([]float32, dim)
	v[i] = 1
	return v
}

// removeAllLive removes every live message currently in the stream, using the
// snapshot-then-remove flow the store exposes.
func removeAllLive(t *testing.T, store LiveStore, ctx context.Context, channel, streamID string) error {
	t.Helper()
	msgs, err := store.StreamMessages(ctx, channel, streamID)
	if err != nil {
		return err
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return store.RemoveMessages(ctx, channel, streamID, ids)
}
