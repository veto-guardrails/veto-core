package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// streamKey — single Redis stream the gateway writes to and the cloud
// aggregator reads from. Two consumers (Stripe meter ship + usage analytics
// rollups) read the same stream via different consumer groups.
const streamKey = "events:requests"

// streamMaxLen caps the stream so a stalled aggregator can't grow Redis
// without bound. Approx-trim (~) keeps XADD O(1).
const streamMaxLen int64 = 1_000_000

// queueCapacity bounds the in-process buffer between request handlers and
// the Redis writer. On overflow we drop and log loud — never block /v1/check.
const queueCapacity = 4096

// xaddTimeout — Redis call must finish quickly; a stalled Redis cannot be
// allowed to back up the worker indefinitely.
const xaddTimeout = 1 * time.Second

// statsInterval — how often the worker logs cumulative drop counts. Non-zero
// drops mean either the worker can't keep up (queueDrops) or Redis XADD is
// failing (xaddDrops). Surfacing both makes the alert path "grep for non-zero
// in journald" and the kind of drop tells the operator where to look.
const statsInterval = 60 * time.Second

// Event mirrors SPEC §4.14's normative collected-fields list. Anything not
// on that list does not get emitted — no prompt text, no redacted output,
// no finding match substrings. Read §4.14 before adding a field.
type Event struct {
	OrgID       string
	ProjectID   string
	KeyID       string
	Action      string
	Categories  []string
	Rules       []string
	// Pairs is the (rule, category) tuples that fired, deduped on Rule.
	// Equivalent in content to (Rules, Categories) but preserves the
	// rule→category mapping the analytics rollup needs.
	Pairs       []FindingPair
	LatencyMs   float64
	InferenceMs float64
	Status      int
	BytesIn     int
	BytesOut    int

	// Streaming-only fields (SPEC §3.5.6). Stream marks the event as a
	// per-stream record (one event covers many chunk POSTs). ChunkCount
	// records how many chunks the adapter sent. TokensTotal is the
	// rune-approximate token count (gateway-side fallback until the
	// inference service owns the tokenizer surface). All three are zero
	// for non-streaming /v1/check + /v1/moderations events; the
	// aggregator can ignore them safely.
	Stream      bool
	ChunkCount  int
	TokensTotal int
}

// FindingPair is one (rule, category) tuple. Encoded on the wire as
// "rule:category"; the aggregator splits on the first colon. Rule and
// category names are constrained to the catalog (rules.go), neither
// contains ':' or ',' so no escaping is needed.
type FindingPair struct {
	Rule     string
	Category string
}

type Metering struct {
	rdb    *redis.Client
	region string
	ch     chan Event
	// queueDrops is cumulative events dropped because the in-process queue
	// was full — bumped in Emit. Non-zero means the worker can't keep up
	// with /v1/check throughput; bills are being undercounted.
	queueDrops atomic.Int64
	// xaddDrops is cumulative events dropped because the Redis XADD failed
	// after the event was already dequeued — bumped in publish. Non-zero
	// means Redis is unreachable or rejecting writes; bills are being
	// undercounted. Different remediation than queueDrops (Redis-side
	// vs worker-side), so tracked separately.
	xaddDrops atomic.Int64
}

// newMetering opens its OWN Redis connection — separate from Lookup's so
// the metering pool, timeouts and (eventually) metrics are scoped to this
// concern. Same Redis instance, two clients. This makes peeling metering
// into its own binary later a copy-paste move.
func newMetering(redisURL, region string) (*Metering, error) {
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
	return &Metering{
		rdb:    rdb,
		region: region,
		ch:     make(chan Event, queueCapacity),
	}, nil
}

// Emit hands the event to the worker. Non-blocking: drops on full queue
// rather than slow down /v1/check. A persistent drop pattern means the
// worker can't keep up with Redis — alert on it. Nil receiver is a no-op:
// the OSS standalone path (static keys, no Redis) has no Metering at all.
func (m *Metering) Emit(e Event) {
	if m == nil {
		return
	}
	select {
	case m.ch <- e:
	default:
		m.queueDrops.Add(1)
		slog.Warn("metering queue full — event dropped",
			"org_id", e.OrgID, "queue_cap", queueCapacity)
	}
}

// QueueDrops returns the cumulative count of events dropped because the
// in-process queue was full. Exposed for tests; statsLoop logs periodically.
func (m *Metering) QueueDrops() int64 {
	if m == nil {
		return 0
	}
	return m.queueDrops.Load()
}

// XAddDrops returns the cumulative count of events dropped because the
// Redis XADD failed after dequeue. Exposed for tests; statsLoop logs
// periodically.
func (m *Metering) XAddDrops() int64 {
	if m == nil {
		return 0
	}
	return m.xaddDrops.Load()
}

// Run pulls events from the queue and XADDs them. Drains the queue on ctx
// done so a graceful shutdown doesn't lose the last few events that handlers
// already stuffed into the channel. Nil receiver is a no-op.
func (m *Metering) Run(ctx context.Context) {
	if m == nil {
		return
	}
	go m.statsLoop(ctx)
	for {
		select {
		case <-ctx.Done():
			m.drain()
			return
		case e := <-m.ch:
			m.publish(ctx, e)
		}
	}
}

// statsLoop emits one slog line per statsInterval per non-zero counter
// delta. Quiet when the system is healthy (delta=0 ticks are suppressed)
// so a non-zero line is the alert signal — easy to grep / route to Slack.
// Two counters tracked independently: queue-full and XADD-failure.
func (m *Metering) statsLoop(ctx context.Context) {
	t := time.NewTicker(statsInterval)
	defer t.Stop()
	prevQueue := int64(0)
	prevXadd := int64(0)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			curQueue := m.queueDrops.Load()
			if d := curQueue - prevQueue; d > 0 {
				slog.Warn("metering drops", "kind", "queue_full", "total", curQueue, "delta", d, "queue_cap", queueCapacity)
			}
			prevQueue = curQueue

			curXadd := m.xaddDrops.Load()
			if d := curXadd - prevXadd; d > 0 {
				slog.Warn("metering drops", "kind", "xadd_failed", "total", curXadd, "delta", d)
			}
			prevXadd = curXadd
		}
	}
}

func (m *Metering) drain() {
	for {
		select {
		case e := <-m.ch:
			// Parent ctx is already done — give each remaining publish its
			// own bounded budget so shutdown can't hang on a stalled Redis.
			m.publish(context.Background(), e)
		default:
			return
		}
	}
}

func (m *Metering) publish(parent context.Context, e Event) {
	ctx, cancel := context.WithTimeout(parent, xaddTimeout)
	defer cancel()
	pairs := make([]string, 0, len(e.Pairs))
	for _, p := range e.Pairs {
		pairs = append(pairs, p.Rule+":"+p.Category)
	}
	values := map[string]any{
		"org_id":             e.OrgID,
		"project_id":         e.ProjectID,
		"key_id":             e.KeyID,
		"action":             e.Action,
		"finding_categories": strings.Join(e.Categories, ","),
		"finding_rules":      strings.Join(e.Rules, ","),
		"finding_rule_pairs": strings.Join(pairs, ","),
		"latency_ms":         strconv.FormatFloat(e.LatencyMs, 'f', 3, 64),
		"inference_ms":       strconv.FormatFloat(e.InferenceMs, 'f', 3, 64),
		"region":             m.region,
		"status":             strconv.Itoa(e.Status),
		"byte_count_in":      strconv.Itoa(e.BytesIn),
		"byte_count_out":     strconv.Itoa(e.BytesOut),
	}
	// Streaming extras (SPEC §3.5.6) — only included on stream events so
	// existing aggregator consumers see no shape change for /v1/check
	// and /v1/moderations.
	if e.Stream {
		values["stream"] = "1"
		values["chunk_count"] = strconv.Itoa(e.ChunkCount)
		values["tokens_total"] = strconv.Itoa(e.TokensTotal)
	}
	args := &redis.XAddArgs{
		Stream: streamKey,
		MaxLen: streamMaxLen,
		Approx: true,
		Values: values,
	}
	if err := m.rdb.XAdd(ctx, args).Err(); err != nil {
		// Event already left the queue; XADD failure means the event is
		// gone. Bump the dedicated counter so statsLoop can surface
		// Redis-side loss separately from queue-full loss.
		m.xaddDrops.Add(1)
		slog.WarnContext(ctx, "metering xadd", "err", err, "org_id", e.OrgID)
	}
}

func (m *Metering) Close() error {
	if m == nil || m.rdb == nil {
		return nil
	}
	return m.rdb.Close()
}
