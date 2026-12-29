# Configuration

The container runs `caddy ingress`, which is
[caddy-docker-proxy](https://github.com/lucaslorentz/caddy-docker-proxy)'s
`docker-proxy` command plus the OPNsense reconciler. Every caddy-docker-proxy
flag and `CADDY_*` environment variable works unchanged; see its README for
those. This page covers what homelab-ingress-manager adds.

## Environment variables

| Variable | Default | Description |
| --- | --- | --- |
| `OPNSENSE_URL` | _(empty)_ | Base URL of OPNsense, e.g. `https://192.168.1.1`. When empty, OPNsense sync is off and the container is plain caddy-docker-proxy. |
| `OPNSENSE_API_KEY` | | API key. Required when `OPNSENSE_URL` is set. |
| `OPNSENSE_API_SECRET` | | API secret. Required when `OPNSENSE_URL` is set. |
| `OPNSENSE_INSECURE_SKIP_VERIFY` | `false` | Skip TLS verification. OPNsense uses a self-signed certificate by default. |
| `INGRESS_HOST_IP` | _(empty)_ | LAN IP of the Docker host running this container. DNS overrides resolve to it. Port forwards for containers on the local socket target it. DNS sync is off when it is empty. |
| `INGRESS_DNS_TARGET` | `INGRESS_HOST_IP` | Use a different IP for DNS overrides, e.g. a VIP in front of Caddy. An IPv6 address creates `AAAA` records. |
| `INGRESS_WAN_INTERFACE` | `wan` | OPNsense interface (internal name, e.g. `wan`, `opt1`) that port forwards listen on. The destination is that interface's address (`wanip`). |
| `INGRESS_INSTANCE` | _(empty)_ | Name for this deployment when several share one OPNsense. Each instance only touches records with its own tag (see [How it works](how-it-works.md)). |
| `INGRESS_RESYNC_INTERVAL` | `5m` | Full reconcile interval, on top of the event-driven ones. Go duration syntax. |

Shared with caddy-docker-proxy:

| Variable | Used for |
| --- | --- |
| `CADDY_DOCKER_LABEL_PREFIX` | Which labels hold site addresses (default `caddy`). |
| `CADDY_DOCKER_SOCKETS`, `CADDY_DOCKER_CERTS_PATH` | Docker hosts to watch. Each `tcp://` or `https://` socket's host part becomes the port forward target for its containers; hostnames are resolved to IPv4 on each reconcile pass so an unreachable remote host does not block startup. Invalid socket URLs and missing certificate directories still fail startup. |
| `CADDY_DOCKER_MODE` | In `server` mode the reconciler does not run; it runs on the `controller` (or `standalone`) instance. |
| `CADDY_DOCKER_ENVFILE` | Env file loaded at startup; the variables above can live there. |

## Secrets from Vault

Any environment variable can take its value from
[Vault](https://www.vaultproject.io) or [OpenBao](https://openbao.org)
instead of holding it directly. Set the variable to a reference:

```sh
OPNSENSE_API_SECRET=vault:secret/data/opnsense#api_secret
CLOUDFLARE_API_TOKEN=vault:secret/data/cloudflare#api_token
OIDC_CLIENT_SECRET=vault:secret/data/oidc#client_secret
```

The format is `vault:<path>#<field>`. `<path>` is the API path after `/v1/`:
`<mount>/data/<name>` for a KV v2 engine, `<mount>/<name>` for KV v1.
References are resolved when the container starts, before Caddy and the
reconciler. If any of them fails to resolve, the container exits.
`docker inspect` only shows the reference.

| Variable | Default | Description |
| --- | --- | --- |
| `VAULT_ADDR` | | `https://vault:8200`, `http://...`, or `unix:///path/to/vault.sock`. Required when a reference is used. |
| `VAULT_TOKEN` | | Token sent as `X-Vault-Token`. |
| `VAULT_TOKEN_FILE` | | File holding the token, e.g. a Docker secret or a Vault Agent sink. Read on every request, so rotation is picked up. Ignored when `VAULT_TOKEN` is set. |
| `VAULT_NAMESPACE` | | Sent as `X-Vault-Namespace`. |
| `VAULT_CACERT` | | PEM CA bundle for verifying an `https://` Vault. |
| `VAULT_SKIP_VERIFY` | `false` | Skip TLS verification. |
| `INGRESS_VAULT_REFRESH_INTERVAL` | `5m` | How often references are re-read. `0` reads them only at startup. |

The token is optional. Leave it unset when a proxy on the Unix socket adds
the token itself. [Wyrwood](https://github.com/wyrd-company/wyrwood) does
this: it sets `VAULT_ADDR=unix://.../vault.sock` in the container and
attaches the container's own token to each request.

### Rotation

On each refresh, changed values replace the old ones in the environment, then:

- `OPNSENSE_API_KEY` / `OPNSENSE_API_SECRET` are used by the next OPNsense
  request.
- Caddy re-provisions its current config through its admin API, so
  `{env.NAME}` placeholders see the new value. Use `{env.NAME}`, not
  `{$NAME}`, for secrets in labels and the base Caddyfile. `{$NAME}` is
  substituted once when the Caddyfile is adapted and is not refreshed.

If a refresh fails, the current values stay in place and a warning is logged.
If the Caddy reload fails, it is retried on every refresh until it succeeds.
With `CADDY_ADMIN=off`, Caddy skips the automatic config reload. Vault still refreshes environment values and updates OPNsense credentials.
Other settings, such as `OPNSENSE_URL`, are read only at startup. With
caddy-docker-proxy's controller/server split, `{env.NAME}` resolves on each
server, so give each server its own references.

## Container labels

### DNS host overrides

There are no extra labels for DNS. Every site address in a container's
caddy-docker-proxy site labels (`caddy`, `caddy_0`, `caddy_1`, ...) becomes an
Unbound host override pointing at `INGRESS_DNS_TARGET`:

```yaml
labels:
  caddy: app.home.arpa, www.app.home.arpa   # two overrides
  caddy.reverse_proxy: "{{upstreams 80}}"
```

Addresses are split into host and domain at the first dot (`app` +
`home.arpa`). These addresses are skipped: IP addresses, bare ports (`:80`),
names without a dot (`localhost`), placeholders (`{$HOST}`), snippets
(`(name)`), and names longer than DNS allows (over 253 characters, or a part
over 63). No log line says one was skipped. A scheme, port or path is ignored (`https://app.home.arpa:8443`
gives `app.home.arpa`).

A wildcard site such as `*.ws.home.arpa` becomes a wildcard override: host
`*`, domain `ws.home.arpa`. OPNsense serves it as an Unbound redirect zone, so
`ws.home.arpa` and every name under it resolve to `INGRESS_DNS_TARGET`.
Unbound answers each name from its closest redirect zone, the most specific
wildcard domain at or above it. It refuses to start when a record sits under
the domain of its closest zone. A record at the domain itself, the top of the
zone, is accepted, and so is a wildcard nested inside another. So the
reconciler keeps each wildcard's zone free of other records:

- The domain under the wildcard needs at least three labels. `*.home.arpa` and
  `*.lan` are skipped, because they would capture a whole domain.
- Other names in the wildcard's zone, from any container, such as
  `t3.ws.home.arpa`, get no record of their own. The wildcard answers for
  them with the same address. They get their records back if the wildcard
  label goes. A name at the top of a nested wildcard of the other type, such
  as `sub.ws.home.arpa` beside a hand-made `*.sub.ws.home.arpa` AAAA
  override, is in that zone instead and keeps its record.
- The wildcard is left out, and removed if it already exists, while a host
  override or alias this instance does not own, enabled or not, would be in
  its zone: under its domain and not inside an enabled nested wildcard that
  stays there, or at the domain itself with the wildcard's record type. A
  nested wildcard of this instance's that is itself left out protects
  nothing. A wildcard this instance
  does not own below the domain, or one of the other address type at it, is
  left alone: Unbound answers each from its own zone. The reconciler logs a
  warning naming it. The container's
  other names then get their own records again. An existing wildcard with an
  alias attached to it is not removed, because the alias would go with it;
  see records added by hand below.
- No record is added inside the zone of an enabled wildcard this instance
  does not own, when that zone is the record's closest: under the domain, or
  at it with that wildcard's record type. An owned wildcard can nest inside
  one this instance does not own, and an A wildcard can sit beside a
  hand-made AAAA wildcard at the same domain. That includes a wildcard alias: an alias with host `*`, or with a blank or `0`
  host on a wildcard override. A disabled wildcard, or an alias that is
  disabled or on a disabled host, is ignored here, because OPNsense does not
  serve it. OPNsense treats an alias host or domain of `0` as blank. Only A
  and AAAA overrides make wildcards; a TXT or MX override with host `*` is an
  ordinary record named `*`.
- No wildcard is made under `in-addr.arpa` or `ip6.arpa`. OPNsense adds a
  reverse (PTR) record there for every A and AAAA override, and one inside a
  wildcard's domain would stop Unbound from starting.
- Before writing, the reconciler works out what its writes would leave if
  they all succeeded. OPNsense rebuilds Unbound's configuration from those
  rows by itself, at boot or on any apply, so they must load. If Unbound
  would refuse them, the reconciler leaves out its wildcard or record that
  causes it. When the record inside is one it cannot remove and was at the
  top of one of its nested wildcards, it keeps that wildcard, even after the
  label goes. If the rows would stop answering a name a container wants and
  Unbound answers now, it leaves the wildcard out or keeps the existing
  record instead, as long as the rows still load. For example, a record with
  an alias added by hand cannot be deleted to make way for a wildcard, so
  the wildcard is left out and the container's names get their own records.
- Unbound is not reconfigured while its records would break it, or while they
  would stop answering a name it answers now that a container still wants.
  Switching between a wildcard and exact records deletes before it adds, so
  a failed add leaves such a gap. The reconciler logs an error and holds
  back its own reload, and the next pass that completes the change
  reconfigures it. Other changes wait for it too. A restart
  forgets the gap, so the first change after one reconfigures Unbound with
  whatever OPNsense holds, as long as Unbound would load it. See
  [Known limits](#known-limits-of-wildcard-overrides).

**Reserve the domain for ingress.** The reconciler sees only host overrides
and their aliases. Unbound has other sources it cannot check, and each can
break the wildcard or be hidden by it:

- **The router's own domain.** OPNsense adds records for itself under the
  domain set in System > Settings > General, such as `localhost.<domain>`,
  even with DHCP registration off. A wildcard on that domain itself stops
  Unbound from starting. A router domain below the wildcard's domain is its
  own local zone: it keeps answering its own records, but the wildcard no
  longer answers names under it. A site such as `t3.<router domain>` gets no
  answer once a wildcard over it replaces its record. Keep the router's
  domain outside every wildcard's domain.
- **DHCP domains.** OPNsense adds `<router hostname>.<DHCP domain>` for each
  interface with DHCP on, unless "Do not register system A/AAAA records" is
  set, and `wpad.<DHCP domain>` with WPAD on. Registered leases and static
  mappings become records too. Any of these under the wildcard's domain stops
  Unbound from starting. Don't use the domain, or a name under it, as a DHCP
  domain.
- **Domain overrides (forwarding).** A query under the domain is answered by
  the redirect, even when a domain override forwards a more specific name
  elsewhere.
- **Custom Unbound configuration.** A local zone for a more specific name
  under the domain takes precedence over the redirect, and custom
  `local-data` under the domain stops Unbound from starting.
- **Records added by hand later.** Adding a host override or alias under
  the domain in OPNsense while the wildcard exists stops Unbound when you
  apply it, and DNS fails for the whole network. The reconciler cannot
  prevent this. Its next pass removes the wildcard and reloads Unbound,
  unless you added an alias to the wildcard override itself: deleting the
  wildcard would delete your alias with it, so the reconciler leaves both
  and holds back reloads. Remove the alias, or move it to another host
  override, before you apply again.

#### Known limits of wildcard overrides

The reconciler does not handle these. Each can stop Unbound or leave a name
unanswered:

- **Several instances on one OPNsense.** Each instance checks only its own
  view before a reload, and one instance's reload applies changes another is
  holding back. Use wildcard sites with one instance per OPNsense.
- **A lost response.** When OPNsense saves a change but the reply never
  arrives, the reconciler treats the change as not made. It may reload
  without the record it meant to replace. Or the saved change stays
  unloaded, because later passes find OPNsense already as wanted and do not
  reload, until another change or a manual apply in OPNsense loads it.
- **A restart.** A reload that was held back or failed is forgotten. After a
  restart, the next change reconfigures Unbound with whatever OPNsense holds,
  as long as Unbound would load it, even if that drops a name.
- **Saved but never loaded.** When no reload is pending, the reconciler
  treats what OPNsense holds as what Unbound serves. Rows saved but never
  loaded before then, after a restart, a lost response, or a change saved in
  OPNsense without an apply, can hold back reloads for a name Unbound never
  answered, or let a reload drop a name Unbound answers, until a later pass
  completes the change.
- **A held reload is only the reconciler's.** Held-back changes stay saved
  in OPNsense, and OPNsense rebuilds Unbound's configuration from them at
  boot, on a WAN address change, and on any apply of Unbound settings.
  Unbound then serves the gap, or refuses a conflicting set.
- **A disabled record by hand.** A disabled host override or alias, or an
  alias of a disabled host override, at a name the container wants keeps the
  reconciler from adding its record. When an owned wildcard answered that
  name, the reconciler keeps the wildcard, even after its label goes, so it
  goes on answering every name under its domain until the disabled record is
  removed. It does not keep it when a record it cannot remove would then be
  inside the wildcard's zone. Otherwise every reload is held back, with an
  error naming it.

A wildcard site usually needs `tls.on_demand` as well, because Caddy cannot
get a certificate for every name ahead of time.

| Label | Description |
| --- | --- |
| `gateway.dns=false` | Do not create DNS overrides for this container. |

### Port forwards

Each numbered group creates one destination NAT rule on the WAN interface:

| Label | Required | Description |
| --- | --- | --- |
| `gateway.portforward.<n>.protocol` | yes | `tcp`, `udp` or `tcp/udp` |
| `gateway.portforward.<n>.src_port` | yes | Port, or range like `27015-27020`, on the WAN side |
| `gateway.portforward.<n>.dst_port` | yes | Port on the Docker host. Usually a port the container publishes. |
| `gateway.portforward.<n>.description` | no | Appended to the rule description |

```yaml
ports:
  - "2222:22"
labels:
  gateway.portforward.0.protocol: tcp
  gateway.portforward.0.src_port: "2222"
  gateway.portforward.0.dst_port: "2222"
  gateway.portforward.0.description: Gitea SSH
```

Rules are created as: interface `INGRESS_WAN_INTERFACE`, IPv4, source `any`,
destination the interface address, redirect target the Docker host's IP, and
filter rule association **Pass**, so traffic is allowed without a separate
firewall rule.

Groups with missing or invalid values are logged and skipped. The other
groups on the same container are still applied.

## Bundled Caddy modules

The image includes Caddy's standard modules plus the ones below. Run
`docker exec <container> caddy list-modules` for the full list.

### Cloudflare DNS (`caddy-dns/cloudflare`)

[caddy-dns/cloudflare](https://github.com/caddy-dns/cloudflare) lets Caddy
solve ACME DNS challenges on zones hosted by Cloudflare. Use it for sites
that are not reachable on ports 80/443 from the internet, such as sites
published through a Cloudflare Tunnel.

Create a Cloudflare API token with `Zone.Zone:Read` and `Zone.DNS:Edit` on
the zone, pass it to the ingress container, and reference it from the site's
labels:

```yaml
services:
  ingress:
    environment:
      CLOUDFLARE_API_TOKEN: ${CLOUDFLARE_API_TOKEN}

  app:
    labels:
      caddy: app.example.com
      caddy.reverse_proxy: "{{upstreams 80}}"
      caddy.tls.dns: cloudflare {env.CLOUDFLARE_API_TOKEN}
```

### OIDC authentication (`greenpau/caddy-security`)

[caddy-security](https://github.com/greenpau/caddy-security) puts an OIDC or
OAuth login in front of reverse proxy targets. Its configuration is a global
`security` block, which is too nested to write comfortably as labels, so put
it in a base Caddyfile loaded with `CADDY_DOCKER_CADDYFILE_PATH`. Sites then
use two directives from labels:

| Label | Effect |
| --- | --- |
| `caddy.authenticate: with <portal>` | Serves the login portal on this site. |
| `caddy.authorize: with <policy>` | Requires a valid login for this site. |

[`examples/oidc/`](../examples/oidc/) is a complete setup: a portal at
`auth.home.arpa` backed by a generic OIDC provider, and a protected app. The
OIDC client secret is passed to the ingress container as an environment
variable and referenced as `{env.OIDC_CLIENT_SECRET}` in the base
Caddyfile. See the
[caddy-security docs](https://docs.authcrunch.com/) for identity providers,
policies and user transforms.

### TCP/UDP routing (`mholt/caddy-l4`)

[caddy-l4](https://github.com/mholt/caddy-l4) adds the `layer4` app for raw
TCP/UDP routing, proxying, protocol matching, and TLS passthrough or termination.
Configure its global `layer4` block in a base Caddyfile loaded with
`CADDY_DOCKER_CADDYFILE_PATH`, alongside your HTTP sites. For example:

```caddyfile
{
    layer4 {
        :5000 {
            route {
                proxy app:5000
            }
        }
    }
}
```

Publish each listener's port from the ingress container (for this example,
`5000:5000/tcp`) and make the upstream reachable from its Docker network.
Layer 4 listeners do not create OPNsense records automatically; DNS host
overrides still come from site labels and NAT rules from `gateway.portforward.*`
labels. See the [caddy-l4 documentation](https://github.com/mholt/caddy-l4/tree/master/docs)
for matchers, handlers, and UDP listener configuration.

With caddy-l4 v0.1.3, each UDP client address and source port gets its own proxy flow. A flow ends when it closes or reaches the listener's `idle_timeout`, which defaults to 30 seconds. The next datagram opens a new flow and goes through route matching again. The bundled UDP implementation bounds its queues by packet count.

When a layer 4 proxy half-closes a TLS connection to a client or upstream, it sends a TCP FIN after the TLS `close_notify`. TCP peers such as load balancers see that direction end while the other direction can still carry data.

## HTTP/3

Caddy serves HTTP/3 on UDP port 443 for HTTPS sites. The bundled Compose file publishes that port. The quic-go v0.64.1 update changes how HTTP/3 paces packets during slow start and how it recovers when packets initially judged lost are acknowledged. Existing site labels and port mappings work with the new behavior.
