# Veto guardrail plugin for Portkey AI Gateway

Makes **Veto** a selectable guardrail in
[Portkey](https://github.com/Portkey-AI/gateway)'s catalog/UI — not just a
bring-your-own webhook. The plugin is a **thin HTTP client** that calls the
hosted Veto gateway (`POST {apiBase}/v1/check`) and maps the verdict onto
Portkey's `PluginHandler` contract. Detection stays in `veto-core`.

Apache-2.0.

---

## Files in this directory

| File | Upstream destination in `Portkey-AI/gateway` |
|---|---|
| `manifest.json` | `plugins/veto/manifest.json` |
| `check.ts` | `plugins/veto/check.ts` |
| `check.test.ts` | `plugins/veto/check.test.ts` |

Plus the central registration in `plugins/index.ts` (below).

---

## Operator PR checklist (Portkey-AI/gateway)

> Verify against the pinned gateway version before opening the PR:
> `../types` exports `PluginHandler` / `PluginContext` / `PluginParameters` /
> `HookEventType`, and `../utils` exports `getCurrentContentPart` /
> `setCurrentContentPart` / `post` / `HttpError`. (Confirmed present as of
> 2026-05-27.)

1. **Copy** `manifest.json`, `check.ts`, `check.test.ts` into a new
   `plugins/veto/` directory.

2. **Register** in `plugins/index.ts`:
   ```ts
   import { handler as vetoCheck } from './veto/check';

   export const plugins = {
     // …existing providers…
     veto: {
       check: vetoCheck,
     },
   };
   ```
   (If the version also keeps a `manifests` map, add `veto: vetoManifest`
   alongside the others, importing the JSON.)

3. **Build plugins** and enable for local testing via root `conf.json`:
   ```json
   { "plugins_enabled": ["default", "portkey", "veto"] }
   ```
   then `npm run build-plugins`.

4. Lead the PR description / any docs with the benchmark link
   (`bench.vetocheck.com`) per SPEC §9.2 risk mitigation.

---

## Verdict mapping

| Veto `action` | Portkey return |
|---|---|
| `allow` | `{ verdict: true }` |
| `redact` | `{ verdict: true, transformed: true, transformedData: { request \| response } }` — masked body, fully overriding the original |
| `block` | `{ verdict: false }` — the guardrail fails; the operator's guardrail action (deny / log) decides what happens |

## Behavior notes

- **Fail-closed.** A non-2xx from the Veto gateway, a thrown error, a timeout
  (default 30 s, override with the `timeout` param), or a missing `apiKey`
  returns `verdict: false`. When Veto is unreachable the adapter can't resolve
  the org's tier config, so it applies the safe default rather than letting
  unscanned text through — matches the LiteLLM integration (SPEC §9.2.1) and
  the §3.6 adapter note. Distinct from Veto's in-product §3.6 tier defaults
  (Free/Pro fail-open) and the gateway's rate-limit fail-open, both of which
  govern Veto-internal failures, not an unreachable endpoint.
- **No raw values logged.** `data.findings` carries only `category` / `rule` /
  `severity` / `score`; the matched substring (`match`) and offsets are
  stripped so PII/secrets never reach Portkey's request logs.
- **Content extraction.** Reads/writes through the shared `../utils` helpers
  (`getCurrentContentPart` / `setCurrentContentPart`), like Portkey's own Lakera
  plugin — so multimodal text parts are handled and the masked body is written
  back via the sanctioned path. `beforeRequestHook` scans the last request
  message; `afterRequestHook` scans the response choice.
- **Single-text API → join + re-split.** Veto's `/v1/check` takes one `text`
  and returns one `redacted` blob, so the handler joins the non-empty text
  parts for one scan. On a redact verdict it re-splits onto the part **only when
  exactly one part was scanned** (the common case, incl. one text part + images).
  If multiple text parts were joined it can't safely re-split, so it **blocks**
  rather than forward unredacted text.
- **Redaction** is on by default; set the function parameter `redact: false`
  to treat a redact verdict as a pass without rewriting.
- **Streaming (SPEC §3.5.8): input-side + non-streaming output only.** Portkey
  plugins run at `beforeRequestHook` / `afterRequestHook` on the *assembled*
  request/response JSON — the gateway has no per-chunk hook and no
  `supportsStreaming` manifest field. For streaming responses the gateway
  routes through `handleStreamingMode` and passes `responseJSON = null` to
  hooks, so `getResponseContentPart(null)` yields no text and this handler
  no-ops (`skipped: "empty"`). Net: Veto-via-Portkey scans **streaming inputs**
  (the prompt is fully available to `beforeRequestHook`) and **non-streaming
  outputs**, but cannot scan streaming *output* content. For streaming-output
  protection use the LiteLLM integration, whose
  `async_post_call_streaming_iterator_hook` buffers + blocks mid-stream against
  Veto's stateful `/v1/check?stream_id=` endpoint.
