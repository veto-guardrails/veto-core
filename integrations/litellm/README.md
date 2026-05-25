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
| `docs/veto.md` | `docs/my-website/docs/proxy/guardrails/veto.md` (+ sidebar entry) |

Plus the three one-line registry edits below.

---

## Operator PR checklist (BerriAI/litellm)

> Verify the import surfaces against the **pinned** LiteLLM version before
> opening the PR — the registry module names below are current as of the
> `main` branch but LiteLLM moves them occasionally.

1. **Copy the hook** → `litellm/proxy/guardrails/guardrail_hooks/veto/veto.py`
   (+ an empty `__init__.py` in that dir).

2. **Register the enum value** in `litellm/types/guardrails.py`, class
   `SupportedGuardrailIntegrations`:
   ```python
   VETO = "veto"
   ```

3. **Add the initializer** in
   `litellm/proxy/guardrails/guardrail_initializers.py`:
   ```python
   def initialize_veto(litellm_params, guardrail):
       import litellm
       from litellm.proxy.guardrails.guardrail_hooks.veto.veto import VetoGuardrail

       _veto = VetoGuardrail(
           guardrail_name=guardrail.get("guardrail_name", "veto"),
           api_base=litellm_params.api_base,
           api_key=litellm_params.api_key,
           event_hook=litellm_params.mode,
           default_on=litellm_params.default_on,
       )
       litellm.logging_callback_manager.add_litellm_callback(_veto)
       return _veto
   ```

4. **Wire it into the registry** in
   `litellm/proxy/guardrails/guardrail_registry.py` — add to
   `guardrail_initializer_registry` and import the initializer:
   ```python
   from .guardrail_initializers import initialize_veto
   # ...
   SupportedGuardrailIntegrations.VETO.value: initialize_veto,
   ```

5. **Docs** → copy `docs/veto.md` to
   `docs/my-website/docs/proxy/guardrails/veto.md` and add a sidebar entry in
   `docs/my-website/sidebars.js` under the guardrails section.

6. Lead the docs page with the benchmark link (`bench.vetocheck.com`) per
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
