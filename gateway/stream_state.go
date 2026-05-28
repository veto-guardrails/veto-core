package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Streaming-check state. The gateway is stateless across requests except
// for this per-stream scratch in Redis. SPEC §3.5.2 / §3.5.4.
//
// State lifecycle:
//   - first chunk creates the state with TTL streamTTL
//   - every subsequent chunk reads state, mutates window + full buffer,
//     writes state back with TTL refreshed
//   - `final=true` chunk emits metering + deletes state
//   - background sweeper reaps state idle longer than streamIdleTimeout
//     (covers client drops / adapter crashes), synthesizes an EOF
//     metering event so billing isn't lost
//
// The window (`Window` field) is the sliding scratch the fast-lane
// regex/secret scanner runs over each chunk — its size bounds the largest
// pattern that can match across a chunk boundary. The full buffer
// (`FullBuf`) is the assembled assistant response the slow-lane AI
// classifier runs on at EOF. Both are capped (window by tier config,
// full buffer by streamFullCapBytes) so a runaway stream can't grow
// Redis memory without bound.
const (
	streamKeyPrefix = "veto:stream:"

	// streamTTL — Redis TTL refreshed on every chunk write. Past this with
	// no chunk, Redis evicts the key on its own. The sweeper uses a shorter
	// idle threshold so orphan metering events fire before TTL silently
	// drops the count.
	streamTTL = 60 * time.Second

	// streamIdleTimeout — sweeper threshold for "this stream's adapter
	// went away". Must be < streamTTL so the sweeper acts before Redis
	// evicts the key (which would lose the synthetic-EOF metering event).
	streamIdleTimeout = 30 * time.Second

	// streamSweepInterval — how often the sweeper goroutine scans for
	// orphans. Lower = faster billing recovery on drops; higher = less
	// Redis SCAN overhead.
	streamSweepInterval = 10 * time.Second

	// Window size is expressed in tokens in the SPEC; gateway has no
	// tokenizer, so we approximate as runes × charsPerToken. Wide enough
	// to catch every pattern in rules.go across a chunk boundary.
	charsPerToken             = 4
	streamBufferTokensDefault = 128
	streamBufferTokensMin     = 64
	streamBufferTokensMax     = 256

	// streamFullCapBytes — hard cap on the full assembled buffer kept for
	// the slow-lane EOF classifier. 32 KiB ≈ 8000 tokens — bigger than any
	// single LLM response we see in practice. Exceeded → slow lane still
	// runs on what fits but the verdict carries `degraded: ["stream_truncated"]`
	// so the customer knows.
	streamFullCapBytes = 32 * 1024
)

// StreamState is the per-stream scratch the gateway keeps between chunk
// POSTs. JSON-encoded under one Redis key — single round trip per chunk,
// optimistic-concurrency-friendly (WATCH/MULTI on the sweeper path).
//
// Field names are short on the wire (every chunk writes the full state)
// but the struct uses readable Go names.
type StreamState struct {
	OrgID       string   `json:"o"`
	ProjectID   string   `json:"p"`
	KeyID       string   `json:"k"`
	// Tier + PeriodStart let the sweeper increment the per-org rate-limit
	// counter without re-resolving the API key at sweep time (the
	// auth-time Entry is not available in the background goroutine).
	Tier        string   `json:"t,omitempty"`
	PeriodStart int64    `json:"ps,omitempty"`
	Categories  []string `json:"c,omitempty"`
	WindowChars int      `json:"wc"`

	// Window holds the trailing run-of-text the fast lane scans. Trimmed
	// to WindowChars runes each chunk (rune-aware so we never cut mid
	// UTF-8 sequence).
	Window string `json:"w"`

	// FullBuf holds the assembled response up to streamFullCapBytes,
	// scanned by the slow lane (AI classifier) on `final=true`. Past the
	// cap, further text is dropped and FullTruncated is set.
	FullBuf       string `json:"f"`
	FullTruncated bool   `json:"ft,omitempty"`

	// Counters carried through to the final metering event.
	// TotalTextBytes counts only the customer's chunk text (not the JSON
	// envelope) and is the offset reference for converting Window-local
	// finding indices into stream-global ones.
	TotalRunes     int `json:"tr"`
	TotalTextBytes int `json:"tb"`
	TotalChunks    int `json:"tc"`
	BytesIn        int `json:"bi"`

	// Timestamps (unix nanos) — wall clock, not the request context, so
	// the sweeper can use them across goroutines.
	CreatedAtNs   int64 `json:"ca"`
	LastChunkAtNs int64 `json:"la"`
}

// streamStore is the Redis interface the streaming handler + sweeper use.
// Carving it out behind an interface lets tests swap in an in-memory
// implementation without spinning a Redis container.
type streamStore interface {
	Get(ctx context.Context, streamID string) (*StreamState, bool, error)
	Set(ctx context.Context, streamID string, s *StreamState) error
	Del(ctx context.Context, streamID string) error
	// ReapIdle scans for streams idle longer than `idle`, deleting their
	// state and returning the deleted snapshots so the caller can emit a
	// synthetic-EOF metering event for each. Atomic per key (WATCH/MULTI)
	// so a chunk arriving during the scan is never silently dropped.
	ReapIdle(ctx context.Context, idle time.Duration) ([]*StreamState, error)
}

// redisStreamStore — production store. Owns its Redis client (per-concern
// separation, mirrors metering / orgratelimit).
type redisStreamStore struct {
	rdb *redis.Client
}

func newRedisStreamStore(redisURL string) (*redisStreamStore, error) {
	if redisURL == "" {
		return nil, errors.New("VETO_REDIS_URL required")
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	rdb := redis.NewClient(opt)
	pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &redisStreamStore{rdb: rdb}, nil
}

func (s *redisStreamStore) Close() error {
	if s == nil || s.rdb == nil {
		return nil
	}
	return s.rdb.Close()
}

func streamStateKey(streamID string) string { return streamKeyPrefix + streamID }

func (s *redisStreamStore) Get(ctx context.Context, streamID string) (*StreamState, bool, error) {
	raw, err := s.rdb.Get(ctx, streamStateKey(streamID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var st StreamState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, false, fmt.Errorf("decode stream state: %w", err)
	}
	return &st, true, nil
}

func (s *redisStreamStore) Set(ctx context.Context, streamID string, st *StreamState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, streamStateKey(streamID), raw, streamTTL).Err()
}

func (s *redisStreamStore) Del(ctx context.Context, streamID string) error {
	return s.rdb.Del(ctx, streamStateKey(streamID)).Err()
}

// ReapIdle SCANs the stream-state key namespace and reaps any state idle
// longer than `idle`. Each candidate is processed under WATCH/MULTI so a
// chunk arriving between Get and Del cancels the reap (TxFailedErr is
// swallowed; the next sweep tick retries if the stream stays idle).
//
// SCAN is O(N) over the key space. At MVP scale (≤ a few thousand active
// streams) this is fine. If it ever becomes hot, switch to a sorted-set
// of (last_chunk_at_unix_ns, stream_id) tuples and ZRANGEBYSCORE.
func (s *redisStreamStore) ReapIdle(ctx context.Context, idle time.Duration) ([]*StreamState, error) {
	cutoff := time.Now().Add(-idle).UnixNano()
	out := []*StreamState{}

	iter := s.rdb.Scan(ctx, 0, streamKeyPrefix+"*", 100).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		// WATCH/MULTI: if anyone updates the key between our read and our
		// del, EXEC fails and we skip this iteration.
		err := s.rdb.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			if errors.Is(err, redis.Nil) {
				return nil // already gone
			}
			if err != nil {
				return err
			}
			var st StreamState
			if err := json.Unmarshal(raw, &st); err != nil {
				// Corrupt state: best to delete so it doesn't accumulate.
				_, _ = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
					p.Del(ctx, key)
					return nil
				})
				slog.WarnContext(ctx, "stream sweep: corrupt state, deleted", "key", key)
				return nil
			}
			if st.LastChunkAtNs >= cutoff {
				return nil // not idle yet
			}
			_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
				p.Del(ctx, key)
				return nil
			})
			if err != nil {
				return err
			}
			out = append(out, &st)
			return nil
		}, key)
		if errors.Is(err, redis.TxFailedErr) {
			continue // someone updated the key — leave it for the next tick
		}
		if err != nil {
			slog.WarnContext(ctx, "stream sweep: watch tx", "err", err, "key", key)
		}
	}
	if err := iter.Err(); err != nil {
		return out, fmt.Errorf("scan: %w", err)
	}
	return out, nil
}

// clampBufferTokens enforces the per-tier-tunable range (SPEC §3.5.3).
// Zero / negative → default; out-of-range → clamped.
func clampBufferTokens(req int) int {
	if req <= 0 {
		return streamBufferTokensDefault
	}
	if req < streamBufferTokensMin {
		return streamBufferTokensMin
	}
	if req > streamBufferTokensMax {
		return streamBufferTokensMax
	}
	return req
}

// trimWindow keeps the trailing `chars` runes of s. Rune-aware so the
// returned string is always valid UTF-8 (Redis JSON would reject a
// half-rune cut).
func trimWindow(s string, chars int) string {
	if chars <= 0 {
		return ""
	}
	if len(s) <= chars { // fast path: byte count ≤ rune cap → can't exceed
		return s
	}
	runes := []rune(s)
	if len(runes) <= chars {
		return s
	}
	return string(runes[len(runes)-chars:])
}

// approxTokens — gateway-side `runes / charsPerToken` approximation
// (SPEC §3.5.3). The gateway intentionally does not embed a per-vendor
// tokenizer (BPE family for OpenAI/Anthropic, SentencePiece for
// Llama/Mistral, etc.) — keeping a vocab in the hot path would add
// startup cost and force a vocabulary choice that doesn't generalize
// across the providers the adapter could be wrapping. Customers paying
// at sub-token granularity are not the target (SPEC §6 pricing is per
// *request*, not per token); `total_tokens` is an analytics-only number
// shipped alongside the per-stream meter event. Adapters that need
// exact counts can compute them client-side from the upstream LLM's
// `usage` block and surface them separately.
func approxTokens(runes int) int {
	if runes <= 0 {
		return 0
	}
	return (runes + charsPerToken - 1) / charsPerToken
}

// validStreamID enforces UUID format (SPEC §3.5.2 — client-generated
// UUID). Two accepted forms: 32 hex chars (no dashes) or canonical
// 36-char 8-4-4-4-12 form. RFC 4122 variant/version bits are NOT
// checked — any hex value is fine — but the structure is strict so a
// caller can't sneak path-traversal or wildcard characters into the
// Redis key prefix.
func validStreamID(s string) bool {
	switch len(s) {
	case 32:
		for _, r := range s {
			if !isHex(r) {
				return false
			}
		}
		return true
	case 36:
		// Dashes only at positions 8, 13, 18, 23 (the canonical UUID hyphens).
		for i, r := range s {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				if r != '-' {
					return false
				}
				continue
			}
			if !isHex(r) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isHex(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

// truncateForLog redacts the window for log lines — never leak full
// customer text into structured logs (§4.14 collected-fields rule).
func truncateForLog(s string) string {
	const maxLen = 32
	if len(s) <= maxLen {
		return strings.ReplaceAll(s, "\n", " ")
	}
	return strings.ReplaceAll(s[:maxLen], "\n", " ") + "…"
}
