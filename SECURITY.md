# Security Policy

Veto is a guardrail layer for LLM traffic — we take security reports seriously.

## Reporting a vulnerability

**Do not open a public issue for security vulnerabilities.**

Report privately via either:

- **GitHub Security Advisories** — [Report a vulnerability](https://github.com/veto-guardrails/veto-core/security/advisories/new) (preferred; lets us collaborate on a fix privately).
- **Email** — `security@vetocheck.com`.

Please include: affected component (gateway / inference / config), a description, reproduction steps or a proof-of-concept, and the impact you foresee. If you can, suggest a remediation.

## What to expect

- **Acknowledgement** within 3 business days.
- **Triage + severity assessment** within 7 business days.
- We practice **coordinated disclosure**: we'll agree a disclosure timeline with you and credit you (unless you prefer to stay anonymous). Please give us a reasonable window to ship a fix before any public disclosure.

## Scope

This repository (`veto-core`) is the open-source gateway (Go) + inference (Python) hot path. In scope:

- Authentication / API-key handling, request parsing, the detection pipeline.
- Supply-chain integrity of the published container images (`ghcr.io/veto-guardrails/veto-gateway`, `veto-inference`).
- Denial-of-service via crafted input to `/v1/check`, `/v1/moderations`, or the streaming path.

Out of scope here (report to `security@vetocheck.com` if relevant): the hosted control plane and dashboard, billing, and anything not in this repository.

## Verifying release artifacts

Published images are signed (cosign keyless) and carry SLSA provenance.

```sh
# cosign signature (Rekor-logged)
cosign verify ghcr.io/veto-guardrails/veto-gateway@<digest> \
  --certificate-identity-regexp 'https://github.com/veto-guardrails/veto-core/.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# GitHub build provenance
gh attestation verify oci://ghcr.io/veto-guardrails/veto-gateway@<digest> \
  --owner veto-guardrails
```
