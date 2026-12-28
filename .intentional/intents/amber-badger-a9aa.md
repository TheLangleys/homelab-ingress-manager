---
caddy: patch
---

Update caddy-l4 to v0.1.3. Layer 4 UDP listeners now track a flow per client address and port, and the layer 4 proxy sends a TCP FIN after TLS close_notify on a half-close. The bundled HTTP/3 stack changes send pacing and loss recovery. Building from source requires Go 1.26.9 or later.
