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

> Verify `../types` exports (`PluginHandler`, `PluginContext`,
> `PluginParameters`, `HookEventType`) against the pinned gateway version
> before opening the PR.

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

- **Fail-open.** A non-2xx from the Veto gateway (or a thrown error) returns
  `verdict: true` so a Veto outage does not drop the customer's traffic —
  consistent with SPEC §1 and Portkey's own timeout-defaults-`true`.
- **Hooks.** `beforeRequestHook` scans `context.request.text` and transforms
  `request`; `afterRequestHook` scans `context.response.text` and transforms
  `response`.
- **Redaction** is on by default; set the function parameter `redact: false`
  to treat a redact verdict as a pass without rewriting.
