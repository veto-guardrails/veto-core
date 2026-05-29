package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type CheckRequest struct {
	Text       string   `json:"text"`
	Categories []string `json:"categories,omitempty"`
}

type Finding struct {
	Category string  `json:"category"`
	Rule     string  `json:"rule"`
	Severity string  `json:"severity"`
	Match    string  `json:"match,omitempty"`
	Start    int     `json:"start,omitempty"`
	End      int     `json:"end,omitempty"`
	Score    float64 `json:"score,omitempty"`
}

type CheckResponse struct {
	Allowed   bool      `json:"allowed"`
	Action    string    `json:"action"`
	Findings  []Finding `json:"findings"`
	Redacted  string    `json:"redacted,omitempty"`
	LatencyMs float64   `json:"latency_ms"`
	// Degraded names guardrail categories that failed open during this
	// request — typically `injection` when the ML inference service is
	// unreachable or timed out. Customers should treat findings for
	// those categories as missing rather than absent. Empty / omitted
	// means every requested category ran successfully. SPEC §1 (radical
	// transparency): we tell customers what we couldn't check.
	Degraded []string `json:"degraded,omitempty"`
}

const maxBodyBytes = 64 * 1024

var inferenceURL string

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	inferenceURL = envDefault("VETO_INFERENCE_URL", "http://inference:8000")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Static-key mode: when VETO_STATIC_KEYS is set, the gateway resolves
	// keys from the env var and skips the cloud RPC entirely. Lets the OSS
	// gateway run standalone without veto-cloud. Redis + metering stay
	// optional in this mode — they're only wired if VETO_REDIS_URL is set.
	staticKeys, err := parseStaticKeys(os.Getenv("VETO_STATIC_KEYS"))
	if err != nil {
		slog.Error("parse VETO_STATIC_KEYS", "err", err)
		os.Exit(1)
	}
	staticMode := len(staticKeys) > 0
	if staticMode {
		slog.Info("static-key mode", "keys", len(staticKeys))
	}

	var lookup *Lookup
	if !staticMode {
		lookup, err = newLookup(
			os.Getenv("VETO_REDIS_URL"),
			os.Getenv("VETO_CLOUD_URL"),
			os.Getenv("VETO_CLOUD_INTERNAL_TOKEN"),
		)
		if err != nil {
			slog.Error("key lookup init", "err", err)
			os.Exit(1)
		}
		defer lookup.Close()
	}
	verified := newVerifiedCache()

	redisURL := os.Getenv("VETO_REDIS_URL")
	var metering *Metering
	var orgRL *OrgRateLimiter
	if redisURL != "" {
		metering, err = newMetering(redisURL, envDefault("VETO_REGION", "single"))
		if err != nil {
			slog.Error("metering init", "err", err)
			os.Exit(1)
		}
		defer metering.Close()
		go metering.Run(ctx)

		orgRL, err = newOrgRateLimiter(redisURL)
		if err != nil {
			slog.Error("org rate limiter init", "err", err)
			os.Exit(1)
		}
		defer orgRL.Close()
	}

	// Streaming /v1/check state (SPEC §3.5). Lives in Redis with TTL;
	// idle streams are reaped by a background goroutine so billing
	// recovers on client drops. Held as a streamStore interface so the
	// no-Redis path leaves it as a nil interface (not a typed nil
	// wrapped in a non-nil interface) — handler's `sm == nil` check
	// then works correctly and returns 503.
	var streamSM streamStore
	if redisURL != "" {
		concrete, sErr := newRedisStreamStore(redisURL)
		if sErr != nil {
			slog.Error("stream store init", "err", sErr)
			os.Exit(1)
		}
		streamSM = concrete
		defer concrete.Close()
		go runStreamSweeper(ctx, streamSM, metering, orgRL)
	} else if !staticMode {
		// Dynamic mode without Redis would silently disable metering AND
		// can't even cache key lookups — fail loud at boot rather than
		// surprise operators in prod.
		slog.Error("VETO_REDIS_URL required in dynamic mode (omit it only when VETO_STATIC_KEYS is set)")
		os.Exit(1)
	} else {
		slog.Info("running without Redis (static-key mode) — metering + rate-limit disabled")
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(10 * time.Second))

	rps := envFloat("VETO_RATE_RPS", 1.0)    // 60 req/min steady-state
	burst := envFloat("VETO_RATE_BURST", 20) // short spike tolerance
	limiter := newIPLimiter(ctx, rps, burst)

	r.Get("/healthz", healthz)
	// Middleware order matters:
	//   rateLimit (per-IP)  → cheap, sheds obvious abuse before auth
	//   auth                → resolves Entry into ctx (org_id, tier, period)
	//   orgRateLimit        → per-org cap check, needs Entry
	//   handleCheck         → dispatch + work + metering emit
	// handleCheck routes between the legacy request/response path
	// (handleCheckBatch) and the streaming path (handleCheckStream) on
	// the presence of `?stream_id=`. orgRateLimit skips its own
	// increment for streaming chunks; the streaming handler bumps the
	// counter once per stream on `final=true` (SPEC §3.5.6).
	r.Post("/v1/check", rateLimit(limiter)(auth(lookup, verified, staticKeys, orgRateLimit(orgRL, handleCheck(metering, streamSM, orgRL)))))
	// OpenAI /v1/moderations dialect (SPEC §3.4.1). Same auth + rate-limit +
	// metering chain as /v1/check; reuses the canonical runVerdict pipeline.
	r.Post("/v1/moderations", rateLimit(limiter)(auth(lookup, verified, staticKeys, orgRateLimit(orgRL, handleModerations(metering)))))

	srv := &http.Server{
		Addr:              ":8080",
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		slog.Info("listening", "addr", srv.Addr, "inference", inferenceURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("listen", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown", "err", err)
	}
}

func envDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envFloat(k string, d float64) float64 {
	v := os.Getenv(k)
	if v == "" {
		return d
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		slog.Warn("invalid env, using default", "key", k, "got", v, "default", d)
		return d
	}
	return f
}

type ctxKey int

const ctxKeyEntry ctxKey = 1

func entryFromCtx(ctx context.Context) (Entry, bool) {
	e, ok := ctx.Value(ctxKeyEntry).(Entry)
	return e, ok
}

// auth validates the presented customer key end-to-end. Two modes:
//
//  1. Static mode (VETO_STATIC_KEYS set): the env-var map is the source
//     of truth. A presented key is either in the map (allowed) or not
//     (unauthorized) — no Redis, no cloud, no argon2id.
//  2. Dynamic mode (default): parse → resolve (Redis → cloud RPC) →
//     argon2id verify. A verified-key LRU sits in front: a hit (within
//     TTL) skips both the lookup chain and argon2id, so a hot key
//     amortizes the ~50 ms hash to one verify per minute. Cache lookup
//     is keyed by sha256(plaintext) — last4 collisions can't promote
//     one customer's request into another's session.
//
// On success the resolved Entry is attached to the request context so
// downstream handlers (metering, per-org rate-limit) can read
// org/project/tier without re-querying.
func auth(lookup *Lookup, verified *verifiedCache, staticKeys map[string]Entry, next http.HandlerFunc) http.HandlerFunc {
	staticMode := len(staticKeys) > 0
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Veto-Key")
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}

		if staticMode {
			entry, ok := staticKeys[key]
			if !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyEntry, entry)))
			return
		}

		if entry, ok := verified.Get(key); ok {
			next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyEntry, entry)))
			return
		}
		prefix, last4, ok := parseAPIKey(key)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		lookupCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		entry, err := lookup.Resolve(lookupCtx, prefix, last4)
		if errors.Is(err, ErrKeyNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if err != nil {
			slog.WarnContext(r.Context(), "key lookup", "err", err, "prefix", prefix, "last4", last4)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auth backend unavailable"})
			return
		}

		match, vErr := argonVerify(key, entry.HashArgon2id)
		if vErr != nil {
			slog.ErrorContext(r.Context(), "argon verify", "err", vErr, "key_id", entry.KeyID)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "auth check failed"})
			return
		}
		if !match {
			// last4 collision is the only way to land here for a well-formed
			// key; the verify catches it. Log so we can spot abuse patterns.
			slog.InfoContext(r.Context(), "key argon mismatch", "prefix", prefix, "last4", last4)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		verified.Put(key, entry)
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyEntry, entry)))
	}
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// verdict is the result of running the detection pipeline over one piece
// of text. It is the shared currency between /v1/check, /v1/moderations,
// and any future surface — detection logic lives here exactly once so the
// adapters (LiteLLM, Portkey, OpenAI moderations) can never drift from the
// canonical decision (SPEC §9.2 source-of-truth rule).
type verdict struct {
	findings     []Finding
	action       string
	allowed      bool
	redacted     string
	degraded     []string
	inferenceDur time.Duration
}

// allCategories is the full detection sweep. Single declaration reused by
// the lane defaults and effectiveCategories so the set can't drift.
var allCategories = []string{"pii", "secrets", "injection"}

// categoryNone is a sentinel passed to the lanes when a key's ceiling and
// the request's categories intersect to nothing — it matches no rule, so
// the lanes scan nothing and return allow. Distinct from an empty slice,
// which the lanes treat as "scan all".
const categoryNone = "__none__"

// effectiveCategories applies the per-key ceiling (Entry.Checks) to the
// request's requested categories. The key's Checks are the maximum
// enabled set; a request can narrow within it but never widen it
// (decision 2026-05-29: key is the ceiling, request narrows).
//
//   - empty key checks  → ceiling is all categories (back-compat)
//   - empty request     → run the full ceiling
//   - both present      → intersection, preserving ceiling order
//   - empty intersection → {categoryNone} (scan nothing, not "scan all")
func effectiveCategories(req, keyChecks []string) []string {
	ceiling := keyChecks
	if len(ceiling) == 0 {
		ceiling = allCategories
	}
	if len(req) == 0 {
		return ceiling
	}
	reqSet := make(map[string]struct{}, len(req))
	for _, c := range req {
		reqSet[c] = struct{}{}
	}
	out := make([]string, 0, len(ceiling))
	for _, c := range ceiling {
		if _, ok := reqSet[c]; ok {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return []string{categoryNone}
	}
	return out
}

// runVerdict scans text across the requested categories and returns the
// decision. Empty cats defaults to the full pii/secrets/injection sweep.
// Composed of the two lanes so the streaming surface (which runs them
// independently — fast lane per chunk, slow lane at EOF) can share the
// exact same detection logic. No rules live outside this trio.
func runVerdict(ctx context.Context, text string, cats []string) verdict {
	fast := runFastLane(ctx, text, cats)
	slow := runSlowLane(ctx, text, cats)
	findings := append([]Finding{}, fast.findings...)
	findings = append(findings, slow.findings...)
	action, allowed := decideAction(findings)
	return verdict{
		findings:     findings,
		action:       action,
		allowed:      allowed,
		redacted:     fast.redacted,
		degraded:     slow.degraded,
		inferenceDur: slow.inferenceDur,
	}
}

// runFastLane runs the regex/secrets/PII sweep. No inference call — safe
// to run per streaming chunk. The redaction accumulator passes through
// scans in the order `cats` requests, so a secret found by the secrets
// pass is masked before the PII pass sees the surrounding text. Same
// behavior as the pre-refactor pipeline; only injection moved out.
func runFastLane(ctx context.Context, text string, cats []string) verdict {
	_ = ctx // fast lane has no I/O — ctx kept for signature parity
	if len(cats) == 0 {
		cats = allCategories
	}
	findings := []Finding{}
	redacted := text
	for _, c := range cats {
		switch c {
		case "pii":
			f, red := scanCategory(redacted, "pii")
			findings = append(findings, f...)
			redacted = red
		case "secrets":
			f, red := scanCategory(redacted, "secrets")
			findings = append(findings, f...)
			redacted = red
		}
	}
	action, allowed := decideAction(findings)
	return verdict{
		findings: findings,
		action:   action,
		allowed:  allowed,
		redacted: redacted,
	}
}

// runSlowLane runs the ML injection classifier. The streaming surface
// only calls it at EOF (SPEC §3.5.1). Honors the requested `cats`: if
// "injection" isn't in the list, the lane is a no-op.
func runSlowLane(ctx context.Context, text string, cats []string) verdict {
	if len(cats) == 0 {
		cats = allCategories
	}
	want := false
	for _, c := range cats {
		if c == "injection" {
			want = true
			break
		}
	}
	if !want {
		return verdict{}
	}
	ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	f, dur, err := detectInjection(ictx, text)
	if err != nil {
		slog.WarnContext(ctx, "inference", "err", err)
		return verdict{degraded: []string{"injection"}, inferenceDur: dur}
	}
	action, allowed := decideAction(f)
	return verdict{
		findings:     f,
		action:       action,
		allowed:      allowed,
		inferenceDur: dur,
	}
}

// decideAction maps findings → (action, allowed). Any high-severity finding
// blocks; otherwise a pii/secrets finding triggers redact; else allow.
func decideAction(findings []Finding) (string, bool) {
	action := "allow"
	for _, f := range findings {
		if f.Severity == "high" {
			return "block", false
		}
		if (f.Category == "pii" || f.Category == "secrets") && action == "allow" {
			action = "redact"
		}
	}
	return action, true
}

// severityMax returns the highest severity present across findings, or
// "none" when there are no findings. Used by the moderations veto.* block.
func severityMax(findings []Finding) string {
	rank := map[string]int{"low": 1, "medium": 2, "high": 3}
	best := "none"
	bestRank := 0
	for _, f := range findings {
		if rank[f.Severity] > bestRank {
			bestRank = rank[f.Severity]
			best = f.Severity
		}
	}
	return best
}

// handleCheckBatch is the request/response path: one POST, one verdict,
// one metering event. The streaming path (handleCheckStream) is a
// sibling; both are dispatched from handleCheck (check_stream.go).
func handleCheckBatch(metering *Metering) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

		// emitError fires a metering event for an error path so analytics
		// rollups still account for the request (operator sees error rate
		// per org). Action prefix "error_" tells the aggregator to count
		// the row in usage_rollups_actions but skip the billing UPSERT
		// and the findings/rules/latency rollups (no findings, and
		// timeout-skewed latency would distort customer p99 panels).
		emitError := func(status, bytesIn int) {
			entry, ok := entryFromCtx(r.Context())
			if !ok {
				return
			}
			action := "error_4xx"
			if status >= 500 {
				action = "error_5xx"
			}
			metering.Emit(Event{
				OrgID:     entry.OrgID,
				ProjectID: entry.ProjectID,
				KeyID:     entry.KeyID,
				Action:    action,
				LatencyMs: float64(time.Since(start).Microseconds()) / 1000.0,
				Status:    status,
				BytesIn:   bytesIn,
			})
		}

		// Read the body whole so we can attribute byte_count_in to the
		// metering event. Bodies are capped at 64 KiB above; the alloc is
		// bounded.
		raw, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			emitError(http.StatusBadRequest, 0)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body"})
			return
		}
		bytesIn := len(raw)

		var req CheckRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			emitError(http.StatusBadRequest, bytesIn)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(req.Text) == "" {
			emitError(http.StatusBadRequest, bytesIn)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "text required"})
			return
		}

		// Per-key ceiling: the key's enabled checks bound which categories
		// run; the request's `categories` can only narrow within them.
		// entry is attached by auth(); on the impossible miss, entry.Checks
		// is nil → effectiveCategories falls back to the request as-is.
		keyEntry, _ := entryFromCtx(r.Context())
		v := runVerdict(r.Context(), req.Text, effectiveCategories(req.Categories, keyEntry.Checks))
		findings := v.findings
		inferenceDur := v.inferenceDur

		resp := CheckResponse{
			Allowed:   v.allowed,
			Action:    v.action,
			Findings:  v.findings,
			Redacted:  v.redacted,
			LatencyMs: float64(time.Since(start).Microseconds()) / 1000.0,
			Degraded:  v.degraded,
		}

		// Marshal first so we can attribute byte_count_out to the event,
		// then write. writeJSON is bypassed here because we need the size.
		body, mErr := json.Marshal(resp)
		if mErr != nil {
			slog.ErrorContext(r.Context(), "marshal response", "err", mErr)
			emitError(http.StatusInternalServerError, bytesIn)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "encode failed"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		bytesOut, _ := w.Write(body)

		entry, ok := entryFromCtx(r.Context())
		if !ok {
			// Should never happen — auth() always attaches Entry on success.
			// If it does, the request was somehow let through without auth;
			// log loud and skip the emit (we have no org to attribute to).
			slog.ErrorContext(r.Context(), "metering: no entry in context — skipping emit")
			return
		}
		metering.Emit(Event{
			OrgID:       entry.OrgID,
			ProjectID:   entry.ProjectID,
			KeyID:       entry.KeyID,
			Action:      v.action,
			Categories:  findingCategories(findings),
			Rules:       findingRules(findings),
			Pairs:       findingPairs(findings),
			LatencyMs:   resp.LatencyMs,
			InferenceMs: float64(inferenceDur.Microseconds()) / 1000.0,
			Status:      http.StatusOK,
			BytesIn:     bytesIn,
			BytesOut:    bytesOut,
		})
	}
}

// findingCategories deduplicates the category set across findings — kept
// small (3 categories today) so a slice is fine.
func findingCategories(fs []Finding) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		if _, dup := seen[f.Category]; dup {
			continue
		}
		seen[f.Category] = struct{}{}
		out = append(out, f.Category)
	}
	return out
}

// findingRules deduplicates the rule set; cardinality bounded by the rule
// catalog (~20).
func findingRules(fs []Finding) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		if _, dup := seen[f.Rule]; dup {
			continue
		}
		seen[f.Rule] = struct{}{}
		out = append(out, f.Rule)
	}
	return out
}

// findingPairs deduplicates (rule, category) pairs on rule name, keeping
// the first occurrence's category. The analytics rollup needs the
// rule→category mapping inline so the aggregator doesn't have to know the
// rule catalog (which lives in this repo, not in veto-cloud).
func findingPairs(fs []Finding) []FindingPair {
	seen := map[string]struct{}{}
	out := make([]FindingPair, 0, len(fs))
	for _, f := range fs {
		if _, dup := seen[f.Rule]; dup {
			continue
		}
		seen[f.Rule] = struct{}{}
		out = append(out, FindingPair{Rule: f.Rule, Category: f.Category})
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
