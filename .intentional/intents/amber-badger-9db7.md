---
caddy: patch
---

Tolerate unresolvable or unreachable remote Docker hosts at startup and during operation so Caddy continues serving reachable hosts and the reconciler keeps existing OPNsense records until every host recovers.
