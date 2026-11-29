---
caddy: minor
---

Create a wildcard DNS override for a wildcard site such as `*.ws.home.arpa`, so names under it resolve and on-demand certificates can be validated. The domain under the wildcard needs at least three labels, and the wildcard is left out while it would hide a host override this instance does not own.
