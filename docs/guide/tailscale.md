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
- A server admin installs it. The connector comes from the FyrmForge connector list, which is on by default (see [Connector lists](connector-installs.md#connector-lists)). Switching that list off takes Tailscale off the picker. A development build can set `STACKR_TAILSCALE_IMAGE` to another image. That image wins over the list.

The DNS write check is proven against the real Tailscale API only in the run on a real tailnet; the automated tests use a fake.

## Set up with Tailscale

1. In Access controls, add `"tag:stackr": ["autogroup:admin"]` to `tagOwners` and save. The OAuth scope screen only offers the tag once it exists.
2. **Settings > Trust credentials > + Credential > OAuth**
3. **General > DNS**: tick Write. It covers your whole tailnet.
4. **Keys** (click to open) **> Auth Keys**: tick Write, then add `tag:stackr` in Tags. Tags are required, or Write does not stick.
5. **Devices > Core**: tick Write (optional). Lets stackr delete its machine when you remove the connector.
6. **Generate**. The list must show the scopes dns and auth_keys. Copy the client ID and secret here.
7. In stackr, open Admin, Connectors, then "+ Add connector" and pick Tailscale from the search results. Review its permissions and start the installation. Once it completes, open **Finish setup** on the Connectors list. Pick Tailscale as the control server and fill in the OAuth client ID and the secret. Device tag defaults to `tag:stackr` and device name to `stackr`.
8. Open the connector. Its Status tab shows Joined, Tailnet address, Private listener and DNS. All four should go green.
9. In the Tailscale admin console, open Machines and check that key expiry is off for the stackr device. A device whose node key expires drops off your tailnet. Auth keys and OAuth clients do not change that.

A connector whose setup is not finished stays in the Connectors list as "Setup not finished", with **Finish setup** and an **Installation** link. While the device joins, the row reads "Joining" with no buttons, on every screen and after a reload, until the join ends. A failed join shows its reason on the row.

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
4. In stackr, open Admin, Connectors, "+ Add connector" and pick Tailscale. Review its permissions and start the installation, then select **Finish setup** once it completes. Pick Headscale as the control server, give the Headscale address and the pre-auth key. The key is used once to join and never kept. Setup tests the address from inside the container and refuses with "Headscale must be reachable from the internet. A private address will not work."
5. After it joins, open the connector. The Status tab shows a DNS block (the records file). Paste it into the file from step 3.

Headscale has no DNS API, so stackr cannot write the names for you. The connector's Status tab shows a records file: one A record per private host, pointing at the connector's tailnet address. To keep DNS right:

1. Put the file at `dns.extra_records_path`. Once the path is set, Headscale reloads the file live, with no restart.
2. Click Applied. It only counts for that exact version of the list.

When the last private host goes, the file is an empty list: put it in place and click Applied, so the old lines go. Until you click Applied, a warning says Headscale's DNS is out of date. When a private host is added or removed, the file changes and the warning returns. The screen also shows a command to check a name from a client, such as `tailscale dns query wiki.example.com`.

CLI: `stkr server connectors tailscale` shows the file and its hash. `stkr server connectors tailscale-applied <hash>` is the Applied click.

Headscale raises its minimum client version with each release. The client comes with the connector, so a newer connector brings a newer client. A control server that refuses the client as too old raises the "client too old" warning: update the connector.

## Update

When the FyrmForge list names a newer Tailscale connector that fits your stackr, the Connectors row shows "Update available" with its version. Its Update button opens the review of that version, which shows what changes. Nothing updates by itself. The list is read on its own schedule, see [Connector lists](connector-installs.md#when-lists-are-read).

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

Removing the line does not open the site. To make it public again, write `tile_ingress: direct`; the promote then asks you to confirm.

When you move the address to another tile in two promotes, or give it a new host, name `tile_ingress: tailscale` on the new entry. Without it, the new entry takes the domain's default, which can be public.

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

## Private DNS records

Declare TXT and MX records on a private application hostname, or declare records below it. The Tailscale connector returns the declared values inside the tailnet. Public DNS verification cannot see them. If an exact private name has no record of the requested type, the connector returns an empty answer. Public parents and unrelated names still use normal DNS.

A hostname with private custom records cannot switch to public until the records are removed. Existing values at the public provider need a separate ownership review. Headscale supports private addresses here. Adding custom records to Headscale private names is refused.

The connector saves private hostnames and records together. If a save fails, it keeps serving the latest answers and retries on the next inventory update. Until the warning clears, a restart during an outage can restore only the last saved snapshot. The connector ignores snapshots from a different connection or client. After upgrading from an older cache without a connection ID, it needs a fresh inventory before it can serve those names offline. The panel hostname always requires a fresh probe after restart.

A snapshot can be up to 1 MiB and shares the connector’s 10 MiB storage allowance. If the snapshot is too large, reduce the private DNS inventory. The previous snapshot stays intact.

## Panel access

In Admin → Domains and proxy, set **Panel access** to **Public** or **Tailnet only**. The setting appears after a Tailscale install and stays visible when the panel is tailnet-only.

Before choosing **Tailnet only**, keep an SSH session to the controller and check the connector's device and access rules from a tailnet client. Wait for **Private HTTPS check passed**. Stackr checks the joined device and verifies the certificate and private listener for the current panel hostname. It keeps serving the current mode while these checks run. After the change, open the panel from an allowed tailnet client. With Headscale, copy the panel hostname and the connector's tailnet IPv4 address before switching. Keep both at hand so you can add the panel's A record to your Headscale extra-records file from outside the panel, then install and acknowledge the complete file shown in the connector's view.

In **Tailnet only**, public listeners deny the panel host, including requests sent directly to a server's IP. The registry hostname keeps its own route. Login and throttling still apply. Tailnet-only access stays selected through outages, restarts, and connector removal. Public access requires an administrator to select **Public** explicitly. The normal switch verifies HTTPS on the published addresses returned by the controller's DNS resolver. If the controller receives a tailnet address from split DNS, configure its resolver to use public DNS for the panel hostname, or use the explicit SSH recovery below.

On builds with local maintenance support, the installer uses a filesystem-protected socket for health checks, pre-upgrade backups and worker upgrades. Backup and worker commands still use the controller's saved admin CLI login. For a first upgrade from an older Tailnet-only build without this socket, use the SSH recovery below to select **Public** before running the installer. Once the new build is running, you can re-enable **Tailnet only** after the private HTTPS check passes. When restoring an archive that names an older build without the socket, select an image with local maintenance support with `stackr-install restore --image`.

### Recover over SSH

Use the controller's SSH account with root or Docker access. Find the running panel container, then use its name in the commands below. Replace `panel.example.com` with the exact configured panel hostname.

```bash
sudo docker ps --filter label=stackr.role=panel --format '{{.Names}}'
sudo docker exec --user 0 stackr /stackrd panel-recovery --confirm-public panel.example.com
sudo docker restart stackr
```

This deliberately restores public panel access and records the action in the security log. The command uses the existing database and leaves connector and private-site settings in place. After restart, verify HTTPS and login from outside the tailnet. If an old split DNS entry still sends tailnet clients to the connector, check it in Tailscale or remove the stale panel entry from the Headscale file. You can use a non-tailnet connection while it is corrected.

Ordinary certificate renewal stays configured for the panel hostname while public HTTP access is closed. Keep the existing DNS or certificate challenge configuration in place. If the public certificate or DNS has failed, the SSH command still records the explicit access choice. Restore the certificate or DNS before using the public endpoint.

## Switching an address between public and private

Each switch is a short, ordered change, so a name is never open on both sides by mistake.

- To private: the public listeners start answering 404, as for an unknown name, first. Then stackr's A and AAAA records go. Then the private path is checked, and last the split DNS entry is published.
- To public: the public record and route come up while the private path still works. Stackr checks for missing and conflicting public addresses before withdrawing split DNS. If the check reports a conflict, review the records at your DNS provider. Restore missing addresses and resolve unexpected answers. Stackr checks again automatically and keeps the private route until the split DNS withdrawal is confirmed.

The private path counts as ready when the app answers, or the proxy answers on purpose (a login, a refusal, a 404). A 502, 503 or 504 does not: it is what the proxy says when the app is down. The switch then waits and says so. Fix the app, or change the address back to its old ingress to end the wait.

If stackr cannot read one org (a broken connection), the other orgs go on: their new private sites are served and published, a site that went public leaves, and a site stackr could not read keeps its last state. Nothing is deleted for a site the list does not name. Headscale's records file waits for a complete list.

A change from a tier default that would move addresses between public and private shows them in a plan first. Nothing moves until you confirm.

Records stackr did not write, such as an adopted record, a CNAME or a wildcard answer, are not removed. They are reported, so you can remove them. While one survives, the name may still answer publicly.

## Moving the default ingress

The connector runs on the default ingress node. When you move the default ingress, the connector moves with it. stackr stops the old one first and starts the new one with the same device, so you never have two. If the old server cannot be reached, the move is refused until it is back or forgotten.

## When something fails

| What | What you see |
| --- | --- |
| Connector down | Tailnet-only applications and the panel stay closed publicly. Restore the connector to resume private access. |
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

Open the Tailscale installation's Settings and choose **Review removal**. Upgrade a legacy installation to the lifecycle version before removing it. Review the account and the permissions requested by the cleanup steps, then start removal.

Stackr closes private serving before running cleanup. The connector removes split DNS entries for which it can verify ownership, then retires verified devices in that tailnet. Private addresses stay closed until you explicitly change their ingress or connect a suitable replacement. Removing the connector never switches a tailnet-only panel to public.

If a step needs attention, review it in the installation's Status tab. A pending DNS change, a different account's device, or missing provider permissions can require manual reconciliation. Headscale records and devices always require this. Confirm a step only after verifying its effect. Force removal stops and removes the local runtime and abandons unfinished provider cleanup.
