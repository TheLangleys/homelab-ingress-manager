# Changelog

## 0.2.3

### Fixes

- Do not treat Swarm worker HTTP 503 responses on non-fallback endpoints such as /configs and /services as socket proxy outages.

## 0.2.2

### Fixes

- Tolerate unresolvable or unreachable remote Docker hosts at startup and during operation so Caddy continues serving reachable hosts and the reconciler keeps existing OPNsense records until every host recovers.
- Update caddy-l4 to v0.1.3. Layer 4 UDP listeners now track a flow per client address and port, and the layer 4 proxy sends a TCP FIN after TLS close_notify on a half-close. The bundled HTTP/3 stack changes send pacing and loss recovery. Building from source requires Go 1.26.9 or later.

## 0.2.1

### Features

- Create a wildcard DNS override for a wildcard site such as `*.ws.home.arpa`, so names under it resolve and on-demand certificates can be validated. The wildcard is kept as the only record under its domain, as Unbound requires: the container's other names there are answered by it, and it is left out while a host override or alias this instance does not own sits under that domain, or at it with the wildcard's type. Host override aliases are now read and never deleted.

### Fixes

- Adopt boblangley Renovate preset
- When `INGRESS_HOST_IP` is not an IP address, the error now always names `INGRESS_HOST_IP`. It sometimes named `INGRESS_DNS_TARGET`, which defaults to the host IP.

## 0.2.0

### Features

- Bundle caddy-security for OIDC and OAuth authentication and authorization in front of upstream services.
- Bundle caddy-l4 for raw TCP/UDP routing and proxying, protocol matching, and TLS passthrough or termination through the layer4 app.
- Bundle the Cloudflare DNS provider for ACME DNS challenges on Cloudflare-managed zones.
- Resolve vault: environment references from Vault or OpenBao, refresh secrets while running, and reload Caddy when secrets change.

### Fixes

- Validate Intentional release state in CI, publish release notes from the changelog, and enable emulation for all supported container architectures.
- Retry failed Caddy reloads after secret refresh, honor the configured admin address, and correct the OIDC example ports.

## 0.1.0

### Features

- First release of homelab-ingress-manager: a standalone Caddy build with caddy-docker-proxy and an OPNsense reconciler that manages Unbound DNS host overrides and destination NAT port forwards from Docker labels, with multi-host support and ownership-scoped reconciliation.
