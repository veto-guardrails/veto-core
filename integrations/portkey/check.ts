// SPDX-License-Identifier: Apache-2.0
//
// Veto guardrail plugin for Portkey AI Gateway.
//
// Upstream destination (when submitting the PR to Portkey-AI/gateway):
//   plugins/veto/check.ts
//
// No detection logic here — this is a thin HTTP client that calls the hosted
// Veto gateway (POST {apiBase}/v1/check) and maps Veto's verdict onto
// Portkey's PluginHandler contract. Detection lives in veto-core.

import {
  HookEventType,
  PluginContext,
  PluginHandler,
  PluginParameters,
} from '../types';

interface VetoFinding {
  category: string;
  rule: string;
  severity: string;
  match?: string;
  start?: number;
  end?: number;
  score?: number;
}

interface VetoVerdict {
  allowed: boolean;
  action: 'allow' | 'redact' | 'block';
  findings: VetoFinding[];
  redacted?: string;
  latency_ms: number;
  degraded?: string[];
}

const DEFAULT_API_BASE = 'https://api.vetocheck.com';

// Pull the text Portkey wants scanned for this hook. Portkey populates
// `.text` with the last message / prompt content on the request, and the
// last completion text on the response.
function textForEvent(context: PluginContext, eventType: HookEventType): string {
  if (eventType === 'afterRequestHook') {
    return context.response?.text ?? '';
  }
  return context.request?.text ?? '';
}

// Rebuild the OpenAI body with `redacted` swapped in. Portkey FULLY overrides
// the body with transformedData, so we clone the original and replace only
// the relevant content slot.
function transformRequest(json: any, redacted: string): any {
  const clone = structuredClone(json ?? {});
  if (Array.isArray(clone.messages) && clone.messages.length > 0) {
    const last = clone.messages[clone.messages.length - 1];
    if (typeof last.content === 'string') last.content = redacted;
  } else if (typeof clone.prompt === 'string') {
    clone.prompt = redacted;
  }
  return clone;
}

function transformResponse(json: any, redacted: string): any {
  const clone = structuredClone(json ?? {});
  if (Array.isArray(clone.choices) && clone.choices.length > 0) {
    const choice = clone.choices[0];
    if (choice?.message && typeof choice.message.content === 'string') {
      choice.message.content = redacted;
    } else if (typeof choice?.text === 'string') {
      choice.text = redacted;
    }
  }
  return clone;
}

export const handler: PluginHandler = async (
  context: PluginContext,
  parameters: PluginParameters,
  eventType: HookEventType
) => {
  const credentials = (parameters.credentials ?? {}) as {
    apiKey?: string;
    apiBase?: string;
  };
  const apiBase = (credentials.apiBase || DEFAULT_API_BASE).replace(/\/$/, '');
  const applyRedaction = parameters.redact !== false;

  const text = textForEvent(context, eventType);
  if (!text.trim()) {
    return { error: null, verdict: true, data: { action: 'allow', skipped: 'empty' } };
  }

  try {
    const res = await fetch(`${apiBase}/v1/check`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        ...(credentials.apiKey ? { Authorization: `Bearer ${credentials.apiKey}` } : {}),
      },
      body: JSON.stringify({
        text,
        ...(Array.isArray(parameters.categories) ? { categories: parameters.categories } : {}),
      }),
    });

    if (!res.ok) {
      // Fail open: a Veto outage must not drop the customer's traffic
      // (SPEC §1; matches Portkey's own timeout-defaults-true behavior).
      return { error: new Error(`veto gateway ${res.status}`), verdict: true, data: null };
    }

    const verdict = (await res.json()) as VetoVerdict;
    const data = {
      action: verdict.action,
      findings: verdict.findings,
      degraded: verdict.degraded ?? [],
    };

    if (verdict.action === 'block') {
      return { error: null, verdict: false, data };
    }

    if (verdict.action === 'redact' && applyRedaction && verdict.redacted) {
      const transformedData =
        eventType === 'afterRequestHook'
          ? { response: transformResponse(context.response?.json, verdict.redacted) }
          : { request: transformRequest(context.request?.json, verdict.redacted) };
      return { error: null, verdict: true, transformed: true, transformedData, data };
    }

    return { error: null, verdict: true, data };
  } catch (e) {
    return { error: e, verdict: true, data: null };
  }
};
