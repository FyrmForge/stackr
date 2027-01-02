# Domains and DNS

Without a DNS connector you point each host at its ingress node yourself, and each host gets its own certificate. With one, stackr writes the records and gets wildcard certificates for the domains you pick. Namecheap and Cloudflare are the providers. For Cloudflare, see [Cloudflare](cloudflare.md); the rest of this page applies to both.

## Namecheap API access

Namecheap only opens its API to accounts that meet one of these:

- 20 or more domains on the account
- $50 or more on the account balance
- $50 or more spent in the last 2 years

Then:

1. In Namecheap, open Profile, Tools, Business & Dev Tools, Namecheap API Access.
2. Turn API access on and copy the API key.
3. Add the panel server's public IPv4 to the allow list. Calls from any other address are refused.

The key controls the whole Namecheap account: domains, contacts, renewals. Treat it like the account password.

## Add the connector

In the panel, open Admin, Connectors, Add a DNS connector: Namecheap. Fill in the username and API key. The server IPv4 is the one to allow list. It is filled in when the panel's box has a public IPv4 of its own, or behind NAT when an outside worker has seen the router's address. Otherwise enter your router's public address. Connect checks the key and lists the account's domains. The setup wizard's Certificates step has the same form.

An org owner can add the org's own Namecheap account under the org's Connectors tab. Its domains are only ever that org's.

A connector is only added in the panel: Server settings, Connectors for the server's, or the org's Connectors tab for an org's. Some kinds sign in on the provider's site, which a command line can't do. Once added, the CLI reaches it:

```bash
stkr server connectors domains <connector>
```

An org owner uses `stkr org connectors` with the same verbs.

## Pick the domains stackr manages

Each domain on the account shows one of three states:

- **Managed:** stackr writes its records and certificates.
- **Not managed:** press Manage to hand it to stackr.
- **DNS elsewhere:** the domain is registered at Namecheap but its DNS is hosted somewhere else. stackr can only manage domains on Namecheap BasicDNS. Take over DNS switches the domain to Namecheap's DNS; you type the domain to confirm. Records at the old DNS host stop applying, so copy any you need first.

A managed domain on a server connector says which orgs may use it under **Available to**. None ticked means every org, which is the default.

```bash
stkr server connectors manage <connector> example.com
stkr server connectors unmanage <connector> example.com
stkr server connectors takeover <connector> example.com --confirm example.com
```

The plan shows DNS conflicts even before a tile uses a name. Namecheap URL, URL301 and FRAME records can send visitors to a forwarding server. They block a tile address just like a parking CNAME. In the panel, **Manage** shows the current records and the addresses that will replace them for public tile names in scope. **Manage and replace records** approves those changes together. Unused names, unrelated records and names outside the selected scope stay untouched. If a reviewed address or forwarding target changes, review the plan again.

The CLI leaves conflicting records alone. By default, `manage` adopts eligible node addresses for served names. A conflicting record on the same name prevents adoption. Use `--adopt=false` to skip adoption.

For an already managed zone, choose **Review DNS** on the connector and check the proposed changes. **Replace records** resolves the listed conflicts without detaching the tile or changing who can use the zone. Verify DNS and HTTPS afterward.

To manage only part of a domain, give the name below it. stackr then writes only at and under `stackr.example.com` and never touches the rest. The plan lists the records it leaves alone. The domain list shows `managed under stackr.example.com`.

```bash
stkr server connectors plan <connector> example.com --under stackr
stkr server connectors manage <connector> example.com --under stackr
```

### Change scope

Change scope on a managed domain picks again between all of it and only under a name. The domain stays managed and no tile gives up a hostname. stackr shows the plan first, then asks.

- **Widening** (only under `test` to all): records now inside that point at your nodes are offered for adoption, ticked when a tile serves them. stackr writes the records tiles now need.
- **Narrowing** (all to only under `test`): records stackr wrote outside the new scope become yours. They stay in the zone so sites keep answering; stackr stops updating them. The plan lists them first.

The domain resource stackr made for the domain moves with the scope, so generated names go under the new one. Change scope is refused, naming the hosts, while a generated or wildcard hostname would fall outside the new scope, or while tile domains are named after the resource that moves. Remove those domains first.

```bash
stkr server connectors rescope <connector> example.com --under test
stkr server connectors rescope <connector> example.com
```

Without `--under` it widens to the whole domain. `rescope` prints the plan and asks; `-y` skips the question. `--adopt=false` leaves the existing records alone.

Stop managing, or removing the connector, is refused while a tile uses the domain; the message names the tiles. Once nothing uses it, stackr deletes only the records it created and forgets the domain.

## Records

Give a tile a domain from its drawer: pick a managed domain from the list and type the subdomain, or leave it empty for the domain itself. Other (I'll set DNS myself) takes any host, as before.

For each host stackr writes an A record to the public IPv4 of the ingress node that serves it, TTL 300 seconds. It adds an AAAA record only when the node has a public IPv6. When ingress moves, the records move with it. When the domain goes, stackr deletes them.

stackr only touches records it created. A name that already has a record it did not create is refused, with **Replace it** behind a confirm. A replaced record becomes stackr's: it is repointed and deleted like the others.

If a records update fails, Admin, Connectors shows the error over the DNS connectors. stackr tries again on the next change.

## Custom records

You can keep extra records in stackr too: site verification TXT, mail (MX, SPF, DKIM, DMARC), a CNAME to an outside service. Types are TXT, MX, CNAME, A and AAAA, written with stackr's TTL of 300 seconds. They have two homes.

**On an app's hostname.** Add them in the drawer's Domains tab, under the hostname. A record sits on the hostname itself or a name below it (`_dmarc` under `shop.example.com` is `_dmarc.shop.example.com`), never on another app's name. They live and die with the hostname: removing the domain, deleting the app or a promote whose file drops it removes them too.

**On the domain itself.** Records no app owns, like an apex MX or a verification TXT. Open Records on the managed domain's row in the connector's settings.

Each record shows where it is written, for example "Managed by example.com via Namecheap (server)".

The rules:

- The name must be in a domain stackr manages, inside its scope, and the domain must be available to the app's org. Otherwise the record is refused, naming the host and the domain. Add such records at your DNS host.
- Values are checked before anything is written: an A is an IPv4 address, an AAAA an IPv6 one, a CNAME a host name, an MX a priority and a host (`10 mx.example.net`), a TXT one line of text.
- TXT, MX, A and AAAA go next to what the name already has. The answer says so: "added (2 others there stay)". The same record already made by hand is taken over ("taken over"), not doubled; from then on stackr deletes it with the hostname.
- A CNAME needs its name to itself. It is refused where the name has any other record, and nothing else is added where the name has a CNAME.
- A name is either an app hostname or a custom record, not both. Only TXT and MX can sit next to an app. This is refused both ways with the same message.
- If someone changes or deletes a custom record at the DNS host, stackr puts it back on the next records sync, and the record shows "Changed outside stackr; put back". The A records stackr writes for apps keep the old rule: a hand edit makes the record yours.
- Narrowing a domain's scope drops the domain's own custom records outside the new scope. Their records stay in the zone as yours.

From the CLI:

```bash
stkr tile domain records ls shop.example.com
stkr tile domain records add shop.example.com TXT "google-site-verification=abc"
stkr tile domain records add shop.example.com TXT "v=DMARC1; p=none" --name _dmarc
stkr tile domain records rm shop.example.com <id or value>

stkr server connectors records ls <connector> example.com
stkr server connectors records add <connector> example.com MX "10 mx.example.net"
stkr server connectors records rm <connector> example.com <id or value>
```

`stkr org connectors records` does the same for an org's own connector.

### In the stack file

A domain entry takes `records:` and `dns:`.

```yaml
domains:
  - host: shop.example.com
    records:
      - {type: TXT, value: "google-site-verification=..."}
      - {name: _dmarc, type: TXT, value: "v=DMARC1; p=none"}
      - {type: MX, value: "10 mx.example.net"}
  - host: api.example.com
    dns: managed
```

- `records:` is a list of `{name, type, value}`. `name` is relative to the host; left out, it is the host itself.
- `records:` means the host must be managed. `dns: managed` asks the same without records.
- The plan refuses a host no managed domain covers, a domain the org may not use, a bad value, a CNAME clash and a name another app holds. Each error names the host and the domain. The plan row says how each new record lands, for example "added (1 other there stays)".
- Export writes `records:` back. `dns: managed` is a plan check only and is not exported.

## See every domain and its records

One page shows every managed domain and the records stackr wrote on it. Admins open Server settings, Managed DNS, which lists every domain. Org owners open the org drawer's Managed DNS tab. It lists the domains their org may use, and on them only their own apps' records. On the org's own connectors' domains it also shows the domain's records and unused ones.

Each domain shows its scope ("All of example.com" or "Only under test"), its connector ("via Namecheap (server)") and, for admins, which orgs may use it. Each record shows its name, type, value and whose it is:

- **App**: written for an app's hostname, its A and its custom records. It links to the app's Domains tab.
- **Domain**: a custom record on the domain itself.
- **Unused**: written for a hostname no app wants any more.
- **Panel** and **Node**: the panel's and the nodes' own addresses (admins only).
- **Handed back**: a narrowing gave it to you. It stays in the zone and stackr no longer touches it.

A custom record stackr put back after it changed at the DNS host says "Changed outside stackr; put back".

The page reads stackr's own table, never the provider. Records stackr did not write are not listed; see them at your DNS host. It has no actions of its own: Change scope and Records on a domain row open that connector's settings on them, where the viewer may change them.

```bash
stkr server domains
stkr server domains example.com
stkr org domains
stkr org domains example.com
```

Without a domain it lists the domains; with one it prints the domain and its records.

## Private sites

An address can skip public DNS and answer only over your tailnet. See [Tailscale](tailscale.md). Such a host gets no A or AAAA record from stackr.

## Certificates

On a worker, an exact public hostname gets its own certificate. A name under a managed domain proves itself through DNS, so it works behind a proxy too. If DNS validation fails, stackr tries the normal check, which needs the hostname to reach that worker. Names under no managed domain always use the normal check.

On the controller, stackr gets wildcard certificates through DNS for managed domains. A wildcard covers one level only, so stackr gets one per level in use:

- Typed one-level names like `shop.example.com` share `*.example.com`.
- Generated names like `api.shop.acme.example.com` share `*.shop.acme.example.com`, issued when a tile there first needs it.

The domain itself gets its own certificate, also through DNS. Names under no managed domain get their own by the normal check. The panel's domain always keeps its own certificate, even under a managed domain. Hosts you point yourself keep per-host certificates too.

## Paths and logins

- A path is cleaned when you save it (`/admin/` becomes `/admin`) and compared without case. `/Admin` and `/admin` are one address, and a row with a login wins over an open one.
- A row served over plain HTTP only keeps its login on port 443 as well, and there it comes before a `proxy_custom` route, unless it would sit before a stronger login of another row. A row with no login or a redirect stays off port 443.
- A request that writes the path with `;` or `\` (`/admin;x=1`, `/\admin`) gets the same login as the row, since some apps read it as `/admin`.
- A row Caddy cannot load (a bad host name, an unknown handler in raw Caddy config) is held and shows a problem; the other rows still apply.

## Node public address

A node's public address is Automatic, Fixed or Off. It is the address stackr writes into the node's records. The Network tab and `stkr node show` also say what the records hold now, from stackr's own record rows: one address, "records differ" with all of them, or "no records yet" with the address new records get.

- **Automatic** is the default. A node with a public address of its own uses it. A node behind a router has none, so stackr finds it (see below) and follows it when it changes.
- **Fixed** is an address you type: a floating IP, a load balancer, or a home address that never changes. stackr uses it as typed.
- **Off** means stackr does not follow the node's address: no lookups, no found address, no notices, no mail and no moves. Records for your sites use the node's own public address; with none they stay as they are. The panel's own name still follows its address.

Nodes added after the upgrade start on Automatic. Nodes that existed at the upgrade start on Off, or on Fixed and not watched when an address was typed. Nothing about them changes until you pick Automatic on the node ("Switch to Automatic" on its Network tab).

Switching a node to Automatic from a typed address, or from Off with records it holds, is a first move away from an address stackr did not find itself. Its records stay where they are, whatever other nodes see. They move only once the new address answers from outside (stackr tests it), or when you press Move now. This applies to stackr's own records too. Where the test cannot pass, for example a router that does not let the server reach its own address (hairpin), the first move waits for Move now. Nothing else changes for that node meanwhile: its existing A records stay as they are and new hosts get no A record until the first move is settled. Once the records sit on an address stackr found, later changes follow the rules below.

Set it in Admin, Nodes, the node, Network.

```bash
stkr node set vps-fsn1 --public-ip 203.0.113.10
stkr node set vps-home --public-ip automatic
stkr node set vps-home --public-ip off
stkr node set vps-home --public-ip ''
```

`''` clears the typed address: a node that is watched ends on Automatic, one that is not stays Off. Switching a typed node to Automatic lists the records that will move and asks first. It also names other addresses the node's records hold: those records move too. `stkr node set` shows the same list and asks too; `--yes` skips the question. `stkr node show vps-home` prints the mode, what its records hold (`records_at` in the API) and the address stackr found and when. A saved address is kept at once; the records follow in the background. `stkr node set` says "Saved. DNS records are being updated" (on Automatic: "stackr is looking for the address") and `stkr node show` shows "dns records: being updated", or why the update failed. An Automatic node with no address yet shows "waiting for an address". The panel shows the same on the node's Network tab.

How stackr finds the address of a node behind a router:

1. The address other nodes see on its tunnel. Only a tunnel that is up counts.
2. The address two outside services give, asked over HTTPS from the node itself. Both must agree. The server setting `address_lookup` turns this off (`stkr admin setting address_lookup false`).

stackr looks every 5 minutes. A new address counts after two looks in a row agree. If the two sources disagree, nothing moves and a problem says so.

Behind a router, ports 80 and 443 must be forwarded to the node. If stackr finds an address but nothing answers on it from outside, it raises a warning on the node: the router may forward nowhere, or your provider shares one address between customers (CGNAT).

A watched node with a typed address behind a router gets a quiet notice (never a node that is Off or not watched): "Switch to Automatic so stackr follows changes." Keep the typed address if it is meant (a static IP is fine) with `stkr server address keep-typed <node>`: the notice stays away for that value. If the internet sees another address than the typed one, the problem turns red and admins get an email. That can be right (a load balancer or a relay in front of the node): press keep, `stkr server address keep-typed <node>`, while they differ and the red problem stays away for that value. A typed address kept while it matched still turns red when it stops matching.

On Hetzner, a floating IP must also be configured on the box's network interface, or traffic to it never reaches the node. Assigning it in the Hetzner console is not enough.

## When your address changes

Home internet providers change your address now and then. When a node's Automatic address changes from X to Y, stackr moves eligible managed A records that pointed at X.

What moves, in the zones stackr manages:

- Records stackr made, and your custom records.
- External A records you ticked when managing the zone or changing its scope. Stackr checks the selection again on each attempt.
- The panel address when it is set to an IP.

What does not move:

- MX, TXT, CAA, CNAME and AAAA records of yours.
- Unselected records, even if they point at X, and records outside the connector’s scope. **Move now** respects these limits too.
- Records declared in a stack file. The notice names them: edit the file.
- Zones stackr does not manage. Move those by hand.
- Anything while another node still uses X, or Y already belongs to a node outside the move. stackr waits and says so.

Managed records follow when the new address is confirmed: two other nodes see it, or one node and the outside lookup. A change backed only by a node's own lookup moves nothing by itself, not even stackr's own records. That is for a later change. When a home line changes address the old one is dead and the sites are already down, so a wait for a click would fail exactly when the feature is needed. The first move away from a typed address, or from records held before Automatic, always needs the test or Move now, however many nodes see the new address (see Node public address above). stackr first tests the new address from outside, asking for the node's own host name and checking that the answer comes from one of the change's nodes. If it answers, the change goes. If not, the row says why: the new address did not answer, another server answers there, or stackr could not test it from here.

With one server, stackr tests the new address through its own router. If your router does not allow that, a change that needs the test waits for Move now. Press it in Admin, Domains, or run `stkr server address move-now <id>`; it also works when another node still uses one of the addresses. The email for a waiting change has a Move now button that opens the same page. Dismiss a change to leave its records where they are.

Allow for the delay. stackr notices a change 5 to 10 minutes after it happens. Visitors then keep reaching the old address until their DNS cache runs out, which takes the record's TTL: 300 seconds for records stackr made, and the records' own TTL for the rest.

When it is done:

- Admin shows a quiet notice, "Address changed from X to Y. 21 records moved." It goes by itself after 24 hours, or when you dismiss it.
- A change that left records alone says "N not moved".
- Server admins get one email if mail is set up, and one more if a change waits for Move now.
- The security log has an entry.
- A zone that fails keeps the change open and raises a problem. stackr tries again every 5 minutes. A change that failed on some domains is "Partly moved": the others are done, the rest stay to do.
- While a change is moving there is no Dismiss; wait for it to finish or fail.

```bash
stkr server address
stkr server address move-now 7c1e0c1a
stkr server address dismiss 7c1e0c1a
```

Check your Namecheap account’s API address restrictions first. If the server address can change, select **Can change**. For an account with an allow list, route calls through a node with a fixed, allowed address. If your account permits calls from any address, test the connection from this server before relying on automatic updates.

## The panel's own name

When the panel's name sits in a managed domain, stackr writes its record. The setting `panel_address` (Admin, Domains) says where it points:

- `auto` is the default: the panel node's own public address. Behind a router with no public address of its own, it is the address a node outside sees for that network. stackr looks again on every records sync and daily, so a changed home IP moves the record.
- An IP address, such as `203.0.113.5`, points the name there.
- `self` writes nothing: you handle that record.

With `auto` and nothing to point at, stackr writes no record and raises a problem asking you to type an address or choose `self`. The install wizard's DNS step asks the same when the box has no public address.

```bash
stkr admin setting panel_address 203.0.113.5
stkr admin setting panel_address self
```

After every records sync and daily, stackr resolves the panel's name through public DNS and compares it with that address, and when a node outside exists it fetches the name over HTTPS from there. A name that does not resolve to this server, or that the outside cannot reach, raises a problem that clears when it is fixed. stackr repairs nothing by itself. With `self` only the reach check runs.

A panel name that only resolves through a wildcard record gets a warning in the wizard: stackr writes its own record.

## When an ingress node is down

stackr does not move records on its own when a node goes down. The node's page lists the domains it serves, each with **Move ingress**, which opens the env's Placement tab. Pick another ingress there; the records follow. The env page shows the same warning while its ingress is down.

See [Nodes](nodes.md#ingress-and-egress) for ingress picks.
