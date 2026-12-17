# Tailscale and private sites

The Tailscale connector serves chosen sites, and the panel, over your own tailnet. Visitors use the normal domain names, such as `wiki.example.com`. Those names get no public address record, so they resolve only for devices on your tailnet.

It works with Tailscale and with Headscale (0.28 and 0.29).

## What it does

- One container runs for the whole server. It joins your tailnet, answers DNS for the private names and hands the traffic to a private listener in the default ingress proxy.
- Your tailnet's split DNS sends the private names to the connector. Nothing else about your DNS changes.
- A private address has no public A or AAAA record. On the public listeners it answers 404 with an empty body, exactly as a name stackr does not know. If an app of yours answers a whole wildcard, or a `proxy_custom` route has no host, a private name beside it still stands out by its 404. The reason is in the access log (`blocked_by: private`), when the access log is on.
- The names are not secret. A certificate for `wiki.example.com` still shows up in certificate transparency logs. The promise is "no public address record", nothing more.
- A private address never falls back to direct. If the connector is down, missing or removed, the address stays closed and a problem is raised.

## Before you start

- A domain managed by stackr with a DNS connector. See [Domains and DNS](domains.md).
- Tailscale on your own devices, or a Headscale you host.
- A server admin sets it up. Released builds carry the Tailscale connector image. A development build needs `STACKR_TAILSCALE_IMAGE` set to one.

The DNS write check is proven against the real Tailscale API only in the run on a real tailnet; the automated tests use a fake.

## Set up with Tailscale

1. In Access controls, add `"tag:stackr": ["autogroup:admin"]` to `tagOwners` and save. The OAuth scope screen only offers the tag once it exists.
2. **Settings > Trust credentials > + Credential > OAuth**
3. **General > DNS**: tick Write. It covers your whole tailnet.
4. **Keys** (click to open) **> Auth Keys**: tick Write, then add `tag:stackr` in Tags. Tags are required, or Write does not stick.
5. **Devices > Core**: tick Write (optional). Lets stackr delete its machine when you remove the connector.
6. **Generate**. The list must show the scopes dns and auth_keys. Copy the client ID and secret here.
7. In stackr, open Admin, Connectors, then "+ Add connector" and pick Tailscale. The dialog installs the connector (its permissions are in a collapsed "Review what it may do" section) and goes straight on to the form. Pick Tailscale as the control server and fill in the OAuth client ID and the secret. Device tag defaults to `tag:stackr` and device name to `stackr`.
8. Open the connector. Its Status tab shows Joined, Tailnet address, Private listener and DNS. All four should go green.
9. In the Tailscale admin console, open Machines and check that key expiry is off for the stackr device. A device whose node key expires drops off your tailnet. Auth keys and OAuth clients do not change that.

A connector whose setup is not finished stays in the Connectors list as "Setup not finished", with Finish setup and Remove. While the device joins, the row reads "Joining" with no buttons, on every screen and after a reload, until the join ends. A failed join shows its reason on the row.

The add form shows the fields and the how-to of the control server you pick: Tailscale or Headscale. The how-to has the blocks to copy, with your device tag in them. Device tag and device name are optional, and the blocks in the how-to follow the tag as you type it. Every field is checked as you leave it and again on Connect, all at once. While it joins, the Connect button reads Joining… and a line says it can take a minute. A single mistake shows under its field. Two or more also show a line at the top that links to each one. Join again with new credentials is on a saved connector only. When it joins again, the old device is logged out, and deleted too with Tailscale and the Devices > Core scope.

Moving from Tailscale to Headscale, or to another OAuth client (another tailnet, or a new client of the same one), also removes the split DNS entries stackr wrote with the old client. It uses the old credentials and only removes entries that still hold stackr's value. The new client writes its own entries, so a name may be unresolved for a moment. stackr keeps its list of written entries per OAuth client, and never changes or deletes an entry that is not on that client's list. A device's saved state opens only for the client it was made for. If an entry cannot be removed, or the connector restarted before it could, a note names the entries and says to check them in the Tailscale admin console, under DNS. A device that joined and was never taken over is logged out and deleted. Moving from Headscale to Tailscale leaves the lines in Headscale's records file, and a note names them. Notes stay until you dismiss them.

CLI: `stkr server connectors install tailscale`, then `stkr server connectors tailscale` shows the same status and the access rules.

Setup makes a single use, tagged key and joins with it. The access rules look like this (the screen fills in your tag). The grant sits in its own folded guide in the form, "Locked-down tailnet? Add this rule". It is only needed if your policy does not already allow all traffic (the default policy has `{"src": ["*"], "dst": ["*"], "ip": ["*"]}`):

```
"tagOwners": {"tag:stackr": ["autogroup:admin"]},
"grants": [{"src": ["autogroup:member"], "dst": ["tag:stackr"], "ip": ["tcp:80", "tcp:443", "udp:53", "tcp:53"]}]
```

Two warnings, shown on the setup screen too:

- DNS write covers the whole tailnet's DNS, not only the names stackr uses. Someone holding the OAuth secret can rewrite any DNS in the tailnet and add tagged devices.
- Turn key expiry off for the stackr device. When its key expires, it drops off your tailnet and private sites stay closed. Deleting the OAuth client does not take the device offline. Delete the device in Tailscale to cut it off.

stackr writes one split DNS entry per private host. It only changes entries it wrote. A name that already has an entry stackr did not write is left alone and a warning lists it. Only that address stays closed (a switch to private for it waits and says why); the others go on.

## Set up with Headscale

Headscale must be reachable from the internet. The connector cannot reach private ranges, so a private address will not work.

1. On the Headscale server, make a tagged, single use pre-auth key:

   ```bash
   headscale preauthkeys create --tags tag:stackr
   ```

   Use a tag, not a user. Since 0.28 a key belongs to a user or to tags, never both.
2. Add `tag:stackr` to `tagOwners` in the Headscale policy. Its group must exist in the policy: Headscale has no `autogroup:admin`, so define `group:admin` yourself. If the join is refused, the screen shows the `tagOwners` line and the access rule again.
3. In Headscale's config turn MagicDNS on and set `dns.extra_records_path` to a file Headscale can read. Restart Headscale once so it takes the path.
4. In stackr, open Admin, Connectors, "+ Add connector" and pick Tailscale. Pick Headscale as the control server, give the Headscale address and the pre-auth key. The key is used once to join and never kept. Setup tests the address from inside the container and refuses with "Headscale must be reachable from the internet. A private address will not work."
5. After it joins, open the connector. The Status tab shows a DNS block (the records file). Paste it into the file from step 3.

Headscale has no DNS API, so stackr cannot write the names for you. The connector's Status tab shows a records file: one A record per private host, pointing at the connector's tailnet address. To keep DNS right:

1. Put the file at `dns.extra_records_path`. Once the path is set, Headscale reloads the file live, with no restart.
2. Click Applied. It only counts for that exact version of the list.

When the last private host goes, the file is an empty list: put it in place and click Applied, so the old lines go. Until you click Applied, a warning says Headscale's DNS is out of date. When a private host is added or removed, the file changes and the warning returns. The screen also shows a command to check a name from a client, such as `tailscale dns query wiki.example.com`.

CLI: `stkr server connectors tailscale` shows the file and its hash. `stkr server connectors tailscale-applied <hash>` is the Applied click.

Headscale raises its minimum client version with each release. stackr updates the client in the connector with every stackr release. A control server that refuses the client as too old raises the "client too old" warning: update stackr.

## Make a site private

Per address, Tailscale is one more tile ingress, next to direct and the Cloudflare proxy.

1. Open the tile's drawer, under "Who can reach it", row "Tile ingress".
2. Click the pencil, pick Tailscale and save.

In a stack file, set it on the domain entry:

```yaml
domains:
  - host: wiki.example.com
    tile_ingress: tailscale
```

An address can be private only when:

- Its host is under a domain stackr manages.
- It is not the bare domain (the apex).
- It is not a wildcard.

A wildcard certificate has to cover it, because private names get their certificate by DNS. Anything else is refused with the reason.

A tile ingress is one value per host. Paths of one host cannot get different ingresses.

## Tier defaults

Instead of picking address by address, set a default on an org tier. See [Tier defaults](config-files.md#tier-defaults). For example, make every address in `prod` private:

```bash
stkr tier set prod --tile-ingress tailscale
```

An address's own pick always wins over its tier.

## The panel over Tailscale

Admin, Domains and proxy, "Panel over Tailscale". It shows only once the Tailscale connector is installed.

```bash
stkr admin setting panel_tailscale true
```

With it on, the panel's host also answers on the private listener and gets a split DNS entry. The normal public address stays in place, but a device on your tailnet asks the connector for the panel's name, so that name opens only while the connector answers.

If the connector is down, turn Tailscale off on the device to open the panel.

The panel's login and throttling are the same on both ways in. The registry host is not served over Tailscale.

### If the panel name stops opening

Pick the first that fits:

1. Turn Tailscale off on the device, or use a device that is not on the tailnet. The normal public address opens.
2. Tailscale: delete the panel name's split DNS entry in the Tailscale admin console, under DNS.
3. Headscale: remove the panel's line from the extra records file.

What differs:

- Connector running, private path to the panel broken: Tailscale devices get the public address by themselves, because the connector answers the panel's name with it for a short time. Headscale devices never do.
- Removing the connector: it keeps answering until its split DNS entries are gone. If the removal fails, the panel's name gets its public address meanwhile, and the removal is retried.
- Connector down with Tailscale: after about 3 minutes without hearing from the connector (it calls stackr every 15 seconds), stackr removes the panel's split DNS entry itself. The public address opens once the device's DNS cache expires. The panel shows "Panel over Tailscale is paused" until the connector is back and has reached the panel again, then the entry returns. Only that one entry is touched, and only when it still holds the value the connector wrote.
- Connector down with Headscale: nothing changes by itself, because the names are static lines in the records file. Devices never get the public address, so use 1 or 3. The panel shows what to remove.
- stackr cannot remove the entry when the OAuth client is deleted or lacks the DNS scope, or when stackr has no internet. The panel then names the entry to delete and says to turn Tailscale off on the device.

## Switching an address between public and private

Each switch is a short, ordered change, so a name is never open on both sides by mistake.

- To private: the public listeners start answering 404, as for an unknown name, first. Then stackr's A and AAAA records go. Then the private path is checked, and last the split DNS entry is published.
- To public: the public record and route come up while the private path still works. Then the split DNS entry goes, then the private route.

The private path counts as ready when the app answers, or the proxy answers on purpose (a login, a refusal, a 404). A 502, 503 or 504 does not: it is what the proxy says when the app is down. The switch then waits and says so. Fix the app, or change the address back to its old ingress to end the wait.

If stackr cannot read one org (a broken connection), the other orgs go on: their new private sites are served and published, a site that went public leaves, and a site stackr could not read keeps its last state. Nothing is deleted for a site the list does not name. Headscale's records file waits for a complete list.

A change from a tier default that would move addresses between public and private shows them in a plan first. Nothing moves until you confirm.

Records stackr did not write, such as an adopted record, a CNAME or a wildcard answer, are not removed. They are reported, so you can remove them. While one survives, the name may still answer publicly.

## Moving the default ingress

The connector runs on the default ingress node. When you move the default ingress, the connector moves with it. stackr stops the old one first and starts the new one with the same device, so you never have two. If the old server cannot be reached, the move is refused until it is back or forgotten.

## When something fails

| What | What you see |
| --- | --- |
| Connector down | Private sites stay closed to the public. With "Panel over Tailscale" on, tailnet devices still ask the connector for the panel's name, so it stops opening for them. With Tailscale, stackr removes the panel's split DNS entry after about 3 minutes without hearing from the connector, and the public address opens once DNS caches expire. With Headscale, remove the panel's line from the records file by hand. See "If the panel name stops opening". A warning shows. |
| OAuth client deleted | The device keeps working. Split DNS changes fail with a warning. Delete the device in Tailscale to cut it off. |
| OAuth secret stolen | It can add tagged devices and rewrite DNS in your tailnet. Delete the OAuth client, then the device. |
| Access rule missing | The join fails and the screen shows the rule again. |
| Device waits for approval | A warning. Approve it in Tailscale (device approval or Tailnet Lock). |
| Nobody may reach the tag on 443 | A traffic warning names the destination to add. |
| Name not eligible (apex, wildcard, unmanaged domain) | Tailscale is refused with the reason. |
| Private listener not answering | A warning on the connector after two failed checks in a row. The private hosts stay closed. |
| Connector not answering | The connector row shows "Not answering" after 3 minutes without hearing from it. A connector that calls stackr but sends no status counts as alive. |
| Device logged out or deleted in Tailscale or Headscale | The connector shows Failed and a join warning. Join again with new credentials. |
| Saved device state unreadable | A warning. Set it up again with "Join again with new credentials". It never joins silently as a new device. |

The warnings give plain words, not raw network errors. The connector's own warnings are named: OAuth refused, join failed, approval, traffic, split DNS, foreign entry, listener, client too old and state.

## Uninstall

Open the connector and remove it, or:

```bash
stkr server connectors uninstall <install>
```

stackr closes the private listener first. The connector then removes its own split DNS entries. Private addresses stay closed and keep raising a problem until you pick another ingress.

Removing it logs the device out. With Tailscale, an OAuth client that has the optional Devices > Core Write scope also deletes the device. Without it the panel shows a note to delete the device in Tailscale by hand. Headscale has no such API: the panel always shows the note, and you delete the node in Headscale and remove the records file entries by hand.

If cleanup fails, the removing row in the Connectors list reads "Not removed" and shows the error with Retry and Force uninstall. If cleanup keeps failing, `stkr server connectors uninstall <install> --force` finishes without it. With Tailscale, stackr first tries for about 10 seconds to remove the split DNS entries the connector wrote that still hold its value, and the note lists only those it could not remove. Then delete those entries and the device by hand. With Headscale, stackr removes nothing: delete the node and the records file lines by hand, and until the panel's line is gone, tailnet devices cannot open the panel by name (turn Tailscale off on the device).
