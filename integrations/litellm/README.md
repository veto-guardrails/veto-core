# Veto guardrail for LiteLLM

Makes **Veto** a first-class, named guardrail provider in
[LiteLLM](https://github.com/BerriAI/litellm): users write `guardrail: veto`
in `config.yaml` and Veto appears in LiteLLM's supported-guardrails list.

The adapter is a **thin HTTP client** — no detection logic. It calls the hosted
Veto gateway (`POST {api_base}/v1/check`) and maps the verdict
(`allow` / `redact` / `block`) onto LiteLLM's hook contract. Detection stays
in `veto-core` (single source of truth).

Apache-2.0, so it satisfies LiteLLM's contribution licensing.

---

## Files in this directory

| File | Upstream destination in `BerriAI/litellm` |
|---|---|
| `veto.py` | `litellm/proxy/guardrails/guardrail_hooks/veto/veto.py` |
| `__init__.py` | `litellm/proxy/guardrails/guardrail_hooks/veto/__init__.py` |
| `config_model.py` | `litellm/types/proxy/guardrails/guardrail_hooks/veto.py` |
| `test_veto.py` | `tests/test_litellm/proxy/guardrails/guardrail_hooks/test_veto.py` |
| `docs/veto.md` | `docs/my-website/docs/proxy/guardrails/veto.md` (+ sidebar entry) |

These are verbatim mirrors of the files submitted to `BerriAI/litellm` (kept
in sync as the source-of-record per the workspace SSOT rule). `config_model.py`
and `test_veto.py` import from the litellm package layout (`.base`,
`litellm.proxy.…`) — those imports resolve only inside litellm; here they are
reference copies, not runnable from this directory.

Plus the registry / enum / UI one-line edits below.

---

## Operator PR checklist (BerriAI/litellm)

> Verify the import surfaces against the **pinned** LiteLLM version before
> opening the PR — the registry module names below are current as of the
> `main` branch but LiteLLM moves them occasionally.

1. **Copy the hook** → `litellm/proxy/guardrails/guardrail_hooks/veto/veto.py`
   (+ an empty `__init__.py` in that dir).

2. **Copy the config model** → `config_model.py` to
   `litellm/types/proxy/guardrails/guardrail_hooks/veto.py`. This is
   `VetoGuardrailConfigModel(GuardrailConfigModel)` (api_key / api_base fields +
   `ui_friendly_name() → "Veto"`). The hook's `get_config_model()` staticmethod
   imports it lazily. It is **not** added to `LitellmParams` — Veto has no
   provider-specific typed params beyond api_key/api_base (already on
   `BaseLitellmParams`). Per-request detector selection is intentionally not a
   config knob: `categories` collides with GraySwan's `Dict`-typed `categories`
   field on `LitellmParams` (MRO), so the hook always runs all detectors
   (pii/secrets/injection). Revisit only if a customer needs selective
   detection.

3. **Register the enum value** in `litellm/types/guardrails.py`, class
   `SupportedGuardrailIntegrations`:
   ```python
   VETO = "veto"
   ```

4. **Add the initializer** in
   `litellm/proxy/guardrails/guardrail_initializers.py` (typed signature
   matching the surrounding initializers; `litellm` is already imported at
   module top there):
   ```python
   def initialize_veto(litellm_params: LitellmParams, guardrail: Guardrail):
       from litellm.proxy.guardrails.guardrail_hooks.veto.veto import VetoGuardrail

       _veto_callback = VetoGuardrail(
           guardrail_name=guardrail.get("guardrail_name", "veto"),
           api_base=litellm_params.api_base,
           api_key=litellm_params.api_key,
           event_hook=litellm_params.mode,
           default_on=litellm_params.default_on,
       )
       litellm.logging_callback_manager.add_litellm_callback(_veto_callback)
       return _veto_callback
   ```

5. **Wire it into the registry** in
   `litellm/proxy/guardrails/guardrail_registry.py` — import the initializer
   and add to `guardrail_initializer_registry`:
   ```python
   from .guardrail_initializers import initialize_veto
   # ...
   SupportedGuardrailIntegrations.VETO.value: initialize_veto,
   ```

6. **UI Guardrail Garden** (`ui/litellm-dashboard/src/components/guardrails/`)
   — four edits, no `eval` block (no vanity F1 numbers, SPEC §1):
   - `public/assets/logos/veto.svg` — copy from `veto-docs/assets/icon.svg`.
   - `guardrail_garden_data.ts` — add the Veto partner card to
     `PARTNER_GUARDRAIL_CARDS` (`providerKey: "Veto"`).
   - `guardrail_garden_configs.ts` — add the `veto` preset to
     `GUARDRAIL_PRESETS` (`provider: "Veto"`, `mode: "pre_call"`).
   - `guardrail_info_helpers.tsx` — add `Veto: "veto"` to
     `guardrail_provider_map` and `Veto: …veto.svg` to `guardrailLogoMap`.

7. **Tests** → copy `test_veto.py` to
   `tests/test_litellm/proxy/guardrails/guardrail_hooks/test_veto.py`
   (31 unit tests). Run `make test-unit`; the dashboard guardrail vitest suite
   covers the UI edits.

8. **Docs** → copy `docs/veto.md` to
   `docs/my-website/docs/proxy/guardrails/veto.md` and add a sidebar entry in
   `docs/my-website/sidebars.js` under the guardrails section. (litellm now
   keeps docs in the separate `BerriAI/litellm-docs` repo — file the docs as a
   second PR there if the main repo's `docs/my-website/` lacks a sidebar.)

9. Lead the docs page with the benchmark link (`bench.vetocheck.com`) per
   SPEC §9.2 risk mitigation.

---

## Customer config (after merge)

```yaml
guardrails:
  - guardrail_name: "veto-guard"
    litellm_params:
      guardrail: veto                       # the named provider
      mode: pre_call                         # or post_call / during_call
      api_base: https://api.vetocheck.com
      api_key: os.environ/VETO_API_KEY       # your vt_live_… key
```

`mode` semantics:
- `pre_call` — scan + redact the prompt before the LLM call (can rewrite).
- `during_call` — scan in parallel with the LLM call (block-only; cannot rewrite).
- `post_call` — scan + redact the model response.

A `block` verdict raises HTTP 400 with the findings under `detail.veto`; a
`redact` verdict masks the offending span in place and the call continues.

### Streaming responses (SPEC §3.5)

`async_post_call_streaming_iterator_hook` wraps the upstream streaming
iterator for output protection. It buffers ~`buffer_tokens` (default 128) of
assistant text locally and **holds** those chunks until Veto's stateful
streaming endpoint (`POST /v1/check?stream_id=<uuid>&buffer=N`) clears the
buffer, then releases them. The fast lane (regex/secrets) runs per buffer
flush; the slow lane (AI classifiers) runs once at EOF (`final=true`).

- **block** mid-stream → the held buffer is dropped (never yielded) and a
  `finish_reason: "content_filter"` terminal chunk closes the stream.
- **redact** is EOF-only and can't unsay already-yielded tokens, so the
  streaming path honors only `block`; a final `redact` verdict releases the
  tail unmodified (SPEC §3.5.1).
- **fail-closed** — any gateway error blocks the stream remainder.
- Non-chat stream shapes (raw bytes SSE / Responses events) pass through
  unscanned on output; the prompt is still covered by the pre-call /
  moderation hooks.
