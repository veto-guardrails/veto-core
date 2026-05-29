package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// moderationRequest mirrors OpenAI's /v1/moderations request. `input` is a
// string or an array of strings (v1: text only). Kept as RawMessage so we
// never deserialize-then-reserialize unknown shapes — SPEC §3.4.1 "treat
// unknown request fields as opaque". `model` is echoed back; ignored
// internally (we pick our own pipeline).
type moderationRequest struct {
	Input json.RawMessage `json:"input"`
	Model string          `json:"model"`
}

type moderationResponse struct {
	ID      string             `json:"id"`
	Model   string             `json:"model"`
	Results []moderationResult `json:"results"`
}

type moderationResult struct {
	Flagged                   bool                `json:"flagged"`
	Categories                map[string]bool     `json:"categories"`
	CategoryScores            map[string]float64  `json:"category_scores"`
	CategoryAppliedInputTypes map[string][]string `json:"category_applied_input_types"`
	Veto                      vetoExtension       `json:"veto"`
}

// vetoExtension is the Veto-native data carried under the `veto` namespace
// of each result. OpenAI clients ignore it; Veto-aware clients read it.
// SPEC §3.4.1 extension-fields contract.
type vetoExtension struct {
	Action      string    `json:"action"`
	SeverityMax string    `json:"severity_max"`
	LatencyMs   float64   `json:"latency_ms"`
	Redacted    string    `json:"redacted,omitempty"`
	Findings    []Finding `json:"findings"`
	Degraded    []string  `json:"degraded,omitempty"`
}

// openAIModerationCategories is the frozen 11-slot OpenAI category set
// (SPEC §3.4.1). Veto has no toxicity / self-harm classifier in v1, so all
// 11 booleans are false and all scores 0.0; injection/pii/secrets surface
// exclusively under veto.findings. v2 adds the toxicity head per the slot
// map and these stop being uniformly false.
var openAIModerationCategories = []string{
	"harassment", "harassment/threatening",
	"hate", "hate/threatening",
	"sexual", "sexual/minors",
	"violence", "violence/graphic",
	"self-harm", "self-harm/intent", "self-harm/instructions",
}

func handleModerations(metering *Metering) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

		entry, _ := entryFromCtx(r.Context())
		emitModerationError := func(status, bytesIn int) {
			if entry.OrgID == "" {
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

		raw, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			emitModerationError(http.StatusBadRequest, 0)
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "could not read request body")
			return
		}
		bytesIn := len(raw)

		var req moderationRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			emitModerationError(http.StatusBadRequest, bytesIn)
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
			return
		}

		texts, code := parseModerationInput(req.Input)
		if code != "" {
			msg := "input must be a string or array of strings"
			if code == "unsupported_input_type" {
				msg = "image and multimodal inputs are not supported"
			}
			emitModerationError(http.StatusBadRequest, bytesIn)
			writeOpenAIError(w, http.StatusBadRequest, code, msg)
			return
		}

		model := req.Model
		if model == "" {
			model = "omni-moderation-latest"
		}

		// Per-key ceiling applies to moderations too: a key with injection
		// disabled won't flag injection here. No request-side categories in
		// the OpenAI dialect, so the ceiling is the full effective set.
		cats := effectiveCategories(nil, entry.Checks)
		results := make([]moderationResult, 0, len(texts))
		for _, text := range texts {
			itemStart := time.Now()
			v := runVerdict(r.Context(), text, cats)
			latency := float64(time.Since(itemStart).Microseconds()) / 1000.0

			res := moderationResult{
				Flagged:                   v.action == "block",
				Categories:                falseCategories(),
				CategoryScores:            zeroScores(),
				CategoryAppliedInputTypes: textInputTypes(),
				Veto: vetoExtension{
					Action:      v.action,
					SeverityMax: severityMax(v.findings),
					LatencyMs:   latency,
					Redacted:    v.redacted,
					Findings:    v.findings,
					Degraded:    v.degraded,
				},
			}
			results = append(results, res)

			// One metering event per input item: a batch of N texts is N
			// scanned requests, consistent with /v1/check billing one unit
			// per text. BytesOut is attributed per result.
			resBytes, _ := json.Marshal(res)
			metering.Emit(Event{
				OrgID:       entry.OrgID,
				ProjectID:   entry.ProjectID,
				KeyID:       entry.KeyID,
				Action:      v.action,
				Categories:  findingCategories(v.findings),
				Rules:       findingRules(v.findings),
				Pairs:       findingPairs(v.findings),
				LatencyMs:   latency,
				InferenceMs: float64(v.inferenceDur.Microseconds()) / 1000.0,
				Status:      http.StatusOK,
				BytesIn:     len(text),
				BytesOut:    len(resBytes),
			})
		}

		resp := moderationResponse{ID: moderationID(), Model: model, Results: results}
		writeJSON(w, http.StatusOK, resp)
	}
}

// parseModerationInput accepts a JSON string or array of strings and returns
// the texts. A second return of "" means OK; "unsupported_input_type" flags
// a multimodal element (object); "invalid_input" flags any other shape.
func parseModerationInput(input json.RawMessage) ([]string, string) {
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) == 0 {
		return nil, "invalid_input"
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, "invalid_input"
		}
		return []string{s}, ""
	case '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmed, &elems); err != nil {
			return nil, "invalid_input"
		}
		out := make([]string, 0, len(elems))
		for _, e := range elems {
			et := bytes.TrimSpace(e)
			if len(et) == 0 {
				return nil, "invalid_input"
			}
			switch et[0] {
			case '"':
				var s string
				if err := json.Unmarshal(et, &s); err != nil {
					return nil, "invalid_input"
				}
				out = append(out, s)
			case '{':
				// {type:"image_url", ...} or any object input → multimodal.
				return nil, "unsupported_input_type"
			default:
				return nil, "invalid_input"
			}
		}
		return out, ""
	default:
		return nil, "invalid_input"
	}
}

func falseCategories() map[string]bool {
	m := make(map[string]bool, len(openAIModerationCategories))
	for _, c := range openAIModerationCategories {
		m[c] = false
	}
	return m
}

func zeroScores() map[string]float64 {
	m := make(map[string]float64, len(openAIModerationCategories))
	for _, c := range openAIModerationCategories {
		m[c] = 0.0
	}
	return m
}

func textInputTypes() map[string][]string {
	m := make(map[string][]string, len(openAIModerationCategories))
	for _, c := range openAIModerationCategories {
		m[c] = []string{"text"}
	}
	return m
}

func moderationID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		slog.Error("moderation id rand", "err", err)
	}
	return "modr_" + hex.EncodeToString(b[:])
}

// writeOpenAIError emits OpenAI's error envelope so SDK clients parse it.
func writeOpenAIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "invalid_request_error",
			"param":   "input",
			"code":    code,
		},
	})
}
