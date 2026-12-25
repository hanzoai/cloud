# LLM.md — apps/sites

Guidance for apps/sites. Moved from the root LLM.md; cross-cutting rules stay in the root.

### Deep links on a site (`_fallback.json`)

`apps/sites/fallback.go`: a bundle may declare `{"/chat": "chat.html"}` at its
root. A page-shaped path no file answers gets the page of its longest declared
prefix, by whole segment; an extension, an undeclared path or a bad table stays

404. hanzo.ai's `scripts/serve.mjs` and dev rewrites read the same file.

### A lookup on the request path (`remember.go`)

Every custom-domain request looks its host up, so the lookup has `LookupTimeout`
(3 s) and, when the store does not answer, gives the answer it gave last. With none
it is an error (503), never "no such site" and never a pass-through to the API.
`/healthz`, `/readyz` and `/v1/health` look nothing up, and neither does an address
or an in-network name (`.svc`, `.local`, `.internal`).
