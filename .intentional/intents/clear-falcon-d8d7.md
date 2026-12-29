---
caddy: patch
---

Do not treat Swarm worker HTTP 503 responses on non-fallback endpoints such as /configs and /services as socket proxy outages.
