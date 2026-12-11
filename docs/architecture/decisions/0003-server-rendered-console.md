# ADR 0003: Server-rendered web console without a Node toolchain

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

The web console manages backups of an organization's most sensitive asset.
A single-page application would bring a Node/npm toolchain with hundreds of
transitive packages into the build and supply chain. Our policy of manual
dependency updates makes that especially costly to maintain. The console's
needs are forms, tables, wizards, dashboards and live logs, and none of
them require a client-side framework.

## Decision

Build the console with Go `html/template`, embedded static assets, and a
small amount of hand-written vanilla JavaScript for progressive enhancement.
Live job logs use Server-Sent Events. The Content Security Policy is strict:
no inline scripts and no third-party origins. All functionality is also
available through the versioned REST API, with an OpenAPI document.

## Consequences

- No npm dependencies, a reproducible single-binary build and a smaller
  attack surface.
- Simpler security review. CSRF is handled by Go's cross-origin protection,
  and output escaping by `html/template`.
- Highly interactive UI features take more effort. Rich clients can be built
  separately against the API.
