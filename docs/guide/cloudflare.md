# Cloudflare

The Cloudflare connector does DNS for the zones its token reaches, offers one tile ingress (the Cloudflare proxy), and reports each zone's SSL mode. For adding a connector, managing domains and records, see [Domains and DNS](domains.md).

A domain is only usable once it is active on Cloudflare's name servers. Cloudflare cannot move name servers for you. stackr shows the two name server names to set at your registrar.

## Make a token

1. In Cloudflare, open your profile, API credentials, API tokens, Create token.
2. Pick Start from scratch, then Start with a Zone policy.
3. Choose the zones it may reach.
4. Under DNS & Zones tick DNS Edit, Zone Read and Zone Settings Read.
5. Create the token and copy it.

The token reaches only the zones you picked. Treat it like a password.

## Add the connector

In the panel, open Admin, Connectors, Add a DNS connector: Cloudflare. Setup has two steps. Step 1 of 2 is the API token: paste it and connect. Step 2 of 2 is Domains, where stackr lists the zones the token reaches. An org owner can add the org's own Cloudflare connector under the org's Connectors tab. As with any connector, it is added in the panel only.

Then pick the domains stackr manages, as described in [Domains and DNS](domains.md#pick-the-domains-stackr-manages).

## Tile ingress

Tile ingress is how a visitor reaches the node that serves an address. There are two values:

- `direct`: visitors reach the node.
- `proxy`, shown as "Cloudflare proxy": visitors reach Cloudflare, and Cloudflare reaches the node.

`proxy` exists only for an address under a managed domain whose connection offers it.

stackr picks the value in this order:

1. The address's own value.
2. Its tier's default, or the org's PR default for a PR env. See [Config files](config-files.md#tier-defaults).
3. The managed domain's default.
4. `direct`.

Two cases stay `direct`:

- A wildcard address.
- A name more than one label below the domain, such as `a.b.example.com` under `example.com`, even when the default is `proxy`. The reason shown is "Name is too deep for the certificate." Naming `proxy` on such an address is refused with the same text.

The tile ingress is one value per host: addresses that share a host, such as `shop.example.com` and `shop.example.com/api`, always show and use the same one. Setting it on one sets it on the others. The proxy needs a public address to point at. While the address of the node serving a host is private, loopback, link local, CGNAT or unique local, the host stays `direct` and its reason reads "Needs a public address." For an address on the proxy, stackr sets the proxied flag on its DNS records. If someone changes the flag at Cloudflare, stackr sets it again. If more than 200 record changes in one zone go out at once and a later call fails, the records the earlier calls made show as taken until you replace them by hand.

Once an address uses the proxy, stackr trusts Cloudflare's published address ranges to read the visitor's real address. You do not set `trusted_proxies` for that, or for a per address lock. Those ranges open the `through: proxy` lock only of the addresses on the proxy; every other address keeps just your `trusted_proxies`. When the server setting `sites_through` is `proxy`, the lock is your `trusted_proxies` only: to let Cloudflare in front, put `cloudflare` there. For every other address, for the panel and for routes to other machines, a request from these ranges has its forwarded headers dropped and is treated as coming from the address that connected, so a visitor list on such an address judges that address. Raw Caddy rows and `proxy_custom` routes are not covered by this. If your own front proxy sits before stackr, every request connects from that proxy, so stackr cannot tell a request that came through Cloudflare's ranges from any other, and the forwarded address is taken as your proxy passes it on. The list is refreshed daily. If a fetch fails, stackr keeps the last list it fetched (a built in list if it never fetched one) and shows a warning.

### In the panel

- **Address:** in the tile drawer, under "Who can reach it", the row "Tile ingress" shows the value and a muted reason, such as "From example.com." Where there is a choice, the pencil edits it. It saves through the save bar.
- **Domain default:** in the connector dialog, Domains tab, under a managed domain, "Tile ingress for new addresses" sets the default. Read only rows show facts from Cloudflare, such as "SSL mode: Full (strict)".
- **Map:** an entry card named after the connection sits left of Proxy, with a thin line to Proxy. Each tile that uses it carries a chip.
- **Problems:** the connector can raise a warning, for example "SSL mode is Flexible. Set it to Full (strict) in Cloudflare."

### In the stack file

Set `tile_ingress` on a tile's `domains:` entry, beside `dns:`. The value is `direct` or a name the domain's connection offers. Left out, it is the domain's default, except on an address that is already private: that one stays private until the file names a public value such as `direct`. Export writes the key only when it is set.

```yaml
domains:
  - host: shop.example.com
    dns: managed
    tile_ingress: proxy
```

A stack file `domains:` reservation does not take the key. It is refused, because a stack level entry is never a managed domain.

### In the server and org file

Set `tile_ingress` on a `domains:` entry for the managed domain's default. `direct` is the same as left out. The file owns the value: leaving it out clears a default set in the panel.

```yaml
domains:
  - host: example.com
    tile_ingress: proxy
```

Refusals read:

- `Unknown tile ingress "x". Choose one of: direct, proxy.`
- `Name is too deep for the certificate.`
- `domains: example.com is not managed by a DNS connector.`

### From the CLI and API

```bash
stkr tile domain add shop.example.com --tile-ingress proxy
stkr tile domain set shop.example.com --tile-ingress proxy

stkr server connectors tile-ingress <connector> example.com proxy
stkr org connectors tile-ingress <connector> example.com proxy
```

`direct` clears a domain's default. On `tile domain set`, an empty `--tile-ingress` goes back to the domain's default.

The API takes the field `tile_ingress` at the top level, not under `proxy`, on the tile domain POST and PUT. On PUT, leaving it out keeps the saved value, and `""` means the domain's default. A domain's default is set with:

- `PUT /orgs/:org/dns-connectors/:connector/domains/:zone/tile-ingress`
- `PUT /admin/dns-connectors/:connector/domains/:zone/tile-ingress`

Both take the body field `tile_ingress`. `""` or `direct` clears it. See `docs/openapi.json` for the full shapes.

## Before you turn the proxy on

- Uploads over 100 MB fail through Cloudflare on the free and pro plans.
- Serving video or other large media through the proxy is against Cloudflare's terms on normal plans.
- Cloudflare's free certificate covers one level below the domain. That is why deep names stay `direct`.
- Names under a managed domain prove themselves through DNS, so their certificates are issued and renewed with the proxy on while the DNS connector works.
- Set the zone's SSL mode to Full (strict). stackr reads the mode and warns on Flexible or Off. It never changes it.
- A proxied name resolves to Cloudflare's addresses, not your node's. For such a name the move dialog and the held-record check do not compare what DNS answers; they go by the records stackr wrote at its last sync.
- Cloudflare decrypts the traffic of a proxied address and can read it.
- The proxy does not block direct visitors by itself. To require the proxy for one address, set `proxy.through: proxy` on it. That works with the Cloudflare proxy as it is. For the whole server, `sites_through: proxy` is refused while `trusted_proxies` is empty, so set `trusted_proxies` first. The value `cloudflare` stands for Cloudflare's ranges. See [Config files](config-files.md).
