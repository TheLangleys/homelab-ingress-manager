---
caddy: minor
---

Create a wildcard DNS override for a wildcard site such as `*.ws.home.arpa`, so names under it resolve and on-demand certificates can be validated. The wildcard is kept as the only record under its domain, as Unbound requires: the container's other names there are answered by it, and it is left out while a host override or alias this instance does not own sits under that domain, or at it with the wildcard's type. Host override aliases are now read and never deleted.
