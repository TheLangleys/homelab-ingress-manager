---
caddy: patch
---

When `INGRESS_HOST_IP` is not an IP address, the error now always names `INGRESS_HOST_IP`. It sometimes named `INGRESS_DNS_TARGET`, which defaults to the host IP.
