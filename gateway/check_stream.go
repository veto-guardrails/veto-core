package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

// CheckStreamRequest is the per-chunk wire shape. SPEC §3.5.2. The
// window size override travels as a query param (`?buffer=N`), not in
// the body — keeps the per-chunk body minimal and matches the spec.
type CheckStreamRequest struct {
	Text       string   `json:"text"`
	ChunkIndex int      `json:"chunk_index"`
	Final      bool     `json:"final"`
	Categories []string `json:"categories,omitempty"`
}

// CheckStreamResponse mirrors CheckResponse with stream-specific extras.
// Per-chunk shape (Final=false): Action ∈ {allow, block} and Findings
// carries any fast-lane hits over the current window. Final-chunk shape
// adds Redacted + TotalTokens + TotalChunks and Action may also be
// "redact" (SPEC §3.5.1: redact is EOF-only).
type CheckStreamResponse struct {
	StreamID    string    `json:"stream_id"`
	Allowed     bool      `json:"allowed"`
	Action      string    `json:"action"`
	Findings    []Finding `json:"findings"`
	Redacted    string    `json:"redacted,omitempty"`
	LatencyMs   float64   `json:"latency_ms"`
	Degraded    []string  `json:"degraded,omitempty"`
	ChunkIndex  int       `json:"chunk_index"`
	Final       bool      `json:"final"`
	TotalTokens int       `json:"total_tokens,omitempty"`
	TotalChunks int       `json:"total_chunks,omitempty"`
}

// handleCheck dispatches /v1/check between the legacy request/response
// path (no stream_id query) and the streaming path. The legacy path is
// unchanged; the streaming path is fully separate. Both call into the
// same shared detection helpers (runFastLane / runSlowLane / decideAction)
// — no duplicated rule logic (SPEC §9.2 SSOT).
func handleCheck(metering *Metering, sm streamStore, rl *OrgRateLimiter) http.HandlerFunc {
	batch := handleCheckBatch(metering)
	stream := handleCheckStream(metering, sm, rl)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream_id") != "" {
			stream(w, r)
			return
		}
		batch(w, r)
	}
}

// handleCheckStream is the per-chunk handler for streaming /v1/check.
// One Redis round-trip per chunk; one metering event per stream emitted
// only on `final=true` (or by the orphan sweeper).
func handleCheckStream(metering *Metering, sm streamStore, rl *OrgRateLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		streamID := r.URL.Query().Get("stream_id")
		if !validStreamID(streamID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid stream_id"})
			return
		}

		// Streaming requires Redis-backed state. Static-key OSS mode (no
		// metering, no Redis) can run the batch endpoint; the stream
		// endpoint is a no-op there.
		if sm == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "streaming requires Redis"})
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		raw, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body"})
			return
		}

		var req CheckStreamRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}

		entry, ok := entryFromCtx(r.Context())
		if !ok {
			// auth() didn't run — defensive; the route is wired behind auth so
			// this would mean a routing bug. Refuse the request rather than
			// emit unattributable state.
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		// Load state. Missing state is fine on chunk_index=0 (new stream);
		// otherwise the stream expired or the adapter is using a wrong id.
		state, exists, err := sm.Get(r.Context(), streamID)
		if err != nil {
			// Redis down: degraded mode. Scan this chunk in process (no
			// cross-chunk window, offsets chunk-local), no metering at EOF.
			// Best-effort safety vs unsafe pass-through — the fast-lane
			// verdict still gates (SPEC §3.5.7), so a block on the current
			// chunk is honored even without state.
			slog.WarnContext(r.Context(), "stream state load", "err", err, "stream_id", streamID)
			fast := runFastLane(r.Context(), req.Text, effectiveCategories(req.Categories, entry.Checks))
			if fast.action == "block" {
				writeJSON(w, http.StatusOK, CheckStreamResponse{
					StreamID:   streamID,
					Allowed:    false,
					Action:     "block",
					Findings:   fast.findings,
					LatencyMs:  msSince(start),
					Degraded:   []string{"redis"},
					ChunkIndex: req.ChunkIndex,
					Final:      req.Final,
				})
				return
			}
			perChunkRespond(w, start, streamID, req, fast, []string{"redis"})
			return
		}

		switch {
		case !exists && req.ChunkIndex == 0:
			// orgRateLimit middleware steps aside for streaming (the cap is
			// one event per stream, bumped at EOF — SPEC §3.5.6), so enforce
			// the Free-tier cap here at stream start with a read-only peek.
			// Without this a capped Free org could stream unbounded since the
			// EOF increment never rejects. Fail-open on Redis trouble.
			if rl != nil && !rl.Peek(r.Context(), entry.OrgID, entry.Tier, entry.CurrentPeriodStart) {
				w.Header().Set("Retry-After", "3600")
				writeJSON(w, http.StatusTooManyRequests, map[string]any{
					"error": "monthly request cap reached",
					"tier":  entry.Tier,
				})
				return
			}
			buf, _ := strconv.Atoi(r.URL.Query().Get("buffer"))
			state = &StreamState{
				OrgID:       entry.OrgID,
				ProjectID:   entry.ProjectID,
				KeyID:       entry.KeyID,
				Tier:        entry.Tier,
				PeriodStart: entry.CurrentPeriodStart,
				// Resolve the per-key ceiling once at stream start; every
				// subsequent chunk reuses state.Categories.
				Categories:    effectiveCategories(req.Categories, entry.Checks),
				WindowChars:   clampBufferTokens(buf) * charsPerToken,
				CreatedAtNs:   time.Now().UnixNano(),
				LastChunkAtNs: time.Now().UnixNano(),
			}
		case !exists:
			// chunk_index > 0 but no state: TTL expired or wrong stream_id.
			// 409 signals the adapter to start a new stream rather than
			// silently double-bill.
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":     "stream not found (TTL expired or unknown stream_id)",
				"stream_id": streamID,
			})
			return
		case state.OrgID != entry.OrgID:
			// stream_id collision across orgs (~impossible) OR malicious
			// reuse. Refuse without leaking which it is.
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "stream not owned by this key"})
			return
		}

		// Append chunk text — to BOTH the sliding window (fast-lane scan
		// target) and the full buffer (slow-lane scan target on final).
		// Empty text on `final=true` is legitimate: the adapter signals
		// EOF with the trailing flush.
		if req.Text != "" {
			runes := []rune(req.Text)
			state.TotalRunes += len(runes)
			state.TotalChunks++
			// Bill on customer-text bytes only — the JSON envelope is
			// ~30 bytes/chunk and would multiply across N chunks for a
			// per-chunk view. Batch /v1/check carries text inside body
			// too; semantic parity = both report text bytes downstream.
			state.TotalTextBytes += len(req.Text)
			// Streaming bills on customer text bytes only (SPEC §3.5.6),
			// distinct from /v1/check batch where BytesIn is the full
			// JSON body. Batch over-counts envelope at most once per
			// request (negligible); streaming would multiply ~30 bytes
			// of envelope by every chunk if it used the same measure,
			// so we drop the envelope here.
			state.BytesIn += len(req.Text)
			state.Window = trimWindow(state.Window+req.Text, state.WindowChars)

			if len(state.FullBuf) >= streamFullCapBytes {
				state.FullTruncated = true
			} else if len(state.FullBuf)+len(req.Text) > streamFullCapBytes {
				remain := streamFullCapBytes - len(state.FullBuf)
				if remain > 0 {
					// Append at a valid UTF-8 boundary so the slow-lane
					// classifier sees clean text.
					state.FullBuf += truncateBytesAtRune(req.Text, remain)
				}
				state.FullTruncated = true
			} else {
				state.FullBuf += req.Text
			}
		}
		state.LastChunkAtNs = time.Now().UnixNano()

		// Fast-lane scan over the sliding window. PII + secrets, no AI.
		// Offsets returned by runFastLane are byte-indices into the
		// window slice; shift them into stream-global coordinates so
		// customer adapters can correlate findings across chunks.
		windowStartBytes := state.TotalTextBytes - len(state.Window)
		fast := runFastLane(r.Context(), state.Window, state.Categories)
		shiftFindings(fast.findings, windowStartBytes)

		// Mid-stream block: terminate, emit metering, delete state.
		if fast.action == "block" && !req.Final {
			if delErr := sm.Del(r.Context(), streamID); delErr != nil {
				slog.WarnContext(r.Context(), "stream state del", "err", delErr, "stream_id", streamID)
			}
			emitStreamMetering(metering, state, "block", fast.findings, 0, http.StatusOK)
			// On final=true, the per-org rate-limit gets bumped down below.
			// Here the stream ended early; still counts as one stream.
			incrementOrgRateOnEnd(r.Context(), rl, entry.OrgID, entry.Tier, entry.CurrentPeriodStart)
			resp := CheckStreamResponse{
				StreamID:    streamID,
				Allowed:     false,
				Action:      "block",
				Findings:    fast.findings,
				LatencyMs:   msSince(start),
				Degraded:    fast.degraded,
				ChunkIndex:  req.ChunkIndex,
				Final:       false,
				TotalTokens: approxTokens(state.TotalRunes),
				TotalChunks: state.TotalChunks,
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}

		if req.Final {
			// Slow lane on the full assembled buffer. Combine with both the
			// fast lane on the assembled buffer AND on the trailing window:
			// the window catches findings that might live past the
			// streamFullCapBytes truncation boundary; the full-buffer scan
			// catches everything that fit. Dedup by (rule, match) so the
			// customer-facing list isn't doubled. fullFast offsets are
			// already stream-global (FullBuf starts at byte 0 of the
			// stream); fast offsets were shifted above.
			slow := runSlowLane(r.Context(), state.FullBuf, state.Categories)
			fullFast := runFastLane(r.Context(), state.FullBuf, state.Categories)

			findings := dedupeFindings(append(append([]Finding{}, fullFast.findings...), fast.findings...))
			findings = append(findings, slow.findings...)
			action, allowed := decideAction(findings)

			degraded := append([]string{}, slow.degraded...)
			redacted := fullFast.redacted
			if state.FullTruncated {
				degraded = append(degraded, "stream_truncated")
				// fullFast only saw the first streamFullCapBytes — its
				// redacted output is partial. Returning it would invite
				// the adapter to persist a half-truncated response;
				// suppress so the customer falls back to per-chunk
				// findings only.
				redacted = ""
			}

			if delErr := sm.Del(r.Context(), streamID); delErr != nil {
				slog.WarnContext(r.Context(), "stream state del", "err", delErr, "stream_id", streamID)
			}
			inferenceMs := float64(slow.inferenceDur.Microseconds()) / 1000.0
			emitStreamMetering(metering, state, action, findings, inferenceMs, http.StatusOK)
			incrementOrgRateOnEnd(r.Context(), rl, entry.OrgID, entry.Tier, entry.CurrentPeriodStart)

			resp := CheckStreamResponse{
				StreamID:    streamID,
				Allowed:     allowed,
				Action:      action,
				Findings:    findings,
				Redacted:    redacted, // redact-on-EOF — empty when truncated
				LatencyMs:   msSince(start),
				Degraded:    degraded,
				ChunkIndex:  req.ChunkIndex,
				Final:       true,
				TotalTokens: approxTokens(state.TotalRunes),
				TotalChunks: state.TotalChunks,
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}

		// Per-chunk happy path: save state, return allow + any fast-lane
		// non-blocking findings (medium-severity PII surfaces as
		// `findings` but action stays "allow" — no mid-stream redact).
		if err := sm.Set(r.Context(), streamID, state); err != nil {
			slog.WarnContext(r.Context(), "stream state save", "err", err, "stream_id", streamID)
			// Don't fail closed here — the chunk passed the fast-lane scan.
			// We surface `redis` in degraded so the customer knows the
			// cross-chunk window won't grow.
			fast.degraded = append(fast.degraded, "redis")
		}
		perChunkRespond(w, start, streamID, req, fast, fast.degraded)
	}
}

// perChunkRespond writes the non-block, non-final per-chunk response.
// Action is always "allow" for the per-chunk path (block is handled
// inline above; redact is EOF-only per SPEC §3.5.1).
func perChunkRespond(w http.ResponseWriter, start time.Time, streamID string, req CheckStreamRequest, fast verdict, degraded []string) {
	resp := CheckStreamResponse{
		StreamID:   streamID,
		Allowed:    true,
		Action:     "allow",
		Findings:   fast.findings,
		LatencyMs:  msSince(start),
		Degraded:   degraded,
		ChunkIndex: req.ChunkIndex,
		Final:      false,
	}
	writeJSON(w, http.StatusOK, resp)
}

// incrementOrgRateOnEnd counts the stream as one request against the
// per-org rate limit (SPEC §3.5.6: one billing/quota event per stream,
// not per chunk). Called both from the handler on `final=true` and from
// the orphan sweeper on idle timeout; both pass the same (org, tier,
// period) triple, sourced from the original auth-time Entry. Fails open
// — a Redis hiccup shouldn't kill streams.
func incrementOrgRateOnEnd(ctx context.Context, rl *OrgRateLimiter, orgID, tier string, periodStart int64) {
	if rl == nil {
		return
	}
	_, _ = rl.CheckAndIncrement(ctx, orgID, tier, periodStart)
}

// emitStreamMetering hands one Event to the metering pipeline at stream
// close (or on block). Mirrors handleCheck's emit but populates the
// stream-only fields (StreamID, ChunkCount) so the aggregator can record
// it as a stream row rather than a single-request row.
func emitStreamMetering(m *Metering, state *StreamState, action string, findings []Finding, inferenceMs float64, status int) {
	if m == nil || state == nil {
		return
	}
	wallMs := float64(time.Now().UnixNano()-state.CreatedAtNs) / 1e6
	m.Emit(Event{
		OrgID:       state.OrgID,
		ProjectID:   state.ProjectID,
		KeyID:       state.KeyID,
		Action:      action,
		Categories:  findingCategories(findings),
		Rules:       findingRules(findings),
		Pairs:       findingPairs(findings),
		LatencyMs:   wallMs,
		InferenceMs: inferenceMs,
		Status:      status,
		BytesIn:     state.BytesIn,
		BytesOut:    0, // intermediate chunk responses are tiny + uncounted
		Stream:      true,
		ChunkCount:  state.TotalChunks,
		TokensTotal: approxTokens(state.TotalRunes),
	})
}

// streamActionAbandoned is the metering action for streams the sweeper
// reaped because the adapter never sent `final=true`. Distinct from
// "allow" / "block" / "redact" so analytics can separate "stream
// completed cleanly with no findings" from "stream dropped before EOF"
// without changing the per-stream billing semantics (still one event
// per stream, SPEC §3.5.6). Cloud aggregator stores it as its own row
// in usage_rollups_actions; it does NOT carry the "error_" prefix, so
// it still UPSERTs into usage_meter_events (billing parity).
const streamActionAbandoned = "stream_abandoned"

// shiftFindings adds `delta` to every finding's Start/End in place.
// Used to translate finding offsets from a Window-local view (last N
// runes of the stream) into stream-global byte offsets the customer
// can correlate across chunks. No-op when delta is zero.
func shiftFindings(fs []Finding, delta int) {
	if delta == 0 {
		return
	}
	for i := range fs {
		fs[i].Start += delta
		fs[i].End += delta
	}
}

// dedupeFindings deduplicates by (rule, match). The streaming path scans
// both the trailing window and the assembled full buffer at EOF; a
// pattern that lives in both would otherwise produce a duplicate
// customer-facing finding.
func dedupeFindings(fs []Finding) []Finding {
	if len(fs) <= 1 {
		return fs
	}
	type key struct{ rule, match string }
	seen := make(map[key]struct{}, len(fs))
	out := make([]Finding, 0, len(fs))
	for _, f := range fs {
		k := key{f.Rule, f.Match}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, f)
	}
	return out
}

// truncateBytesAtRune returns the longest prefix of s no longer than
// `max` bytes that ends at a UTF-8 rune boundary. Used to clip text at
// streamFullCapBytes without producing invalid UTF-8.
func truncateBytesAtRune(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	// Walk back from `max` to the first valid UTF-8 start byte (high bits
	// not 10xxxxxx).
	for i := max; i > 0; i-- {
		if s[i]&0xC0 != 0x80 {
			return s[:i]
		}
	}
	return ""
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000.0
}

// runStreamSweeper is the background goroutine that reaps idle streams
// (SPEC §3.5.4 / §3.5.7). Runs forever; the chain shuts down with the
// gateway via ctx cancellation. Each idle state reaped emits a
// synthetic-EOF metering event AND counts as one stream against the
// org's rate limit — so a stream dropped before `final=true` still
// reaches billing parity with a clean-EOF stream (one event per stream
// per SPEC §3.5.6).
func runStreamSweeper(ctx context.Context, sm streamStore, m *Metering, rl *OrgRateLimiter) {
	if sm == nil {
		return
	}
	t := time.NewTicker(streamSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweepCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			reaped, err := sm.ReapIdle(sweepCtx, streamIdleTimeout)
			cancel()
			if err != nil {
				slog.WarnContext(ctx, "stream sweep", "err", err)
			}
			for _, st := range reaped {
				// Synthetic EOF: action streamActionAbandoned. The slow
				// lane never ran, so we don't carry a real verdict; the
				// dedicated action lets analytics separate adapter
				// drops from clean completions. Billing parity preserved
				// — one meter event + one rate-limit increment per
				// stream regardless of how it ended.
				emitStreamMetering(m, st, streamActionAbandoned, nil, 0, 0)
				incrementOrgRateOnEnd(ctx, rl, st.OrgID, st.Tier, st.PeriodStart)
				slog.InfoContext(ctx, "stream reaped",
					"chunks", st.TotalChunks,
					"runes", st.TotalRunes,
					"window_preview", truncateForLog(st.Window),
				)
			}
		}
	}
}
