# Install a connector

An installed connector is a program somebody else wrote. stackr runs it as one container and asks it to do jobs. Today the jobs are DNS, a tile ingress, and facts and warnings on a managed domain. You pick the image, read what it asks for, and approve it.

To write one yourself, see [Write a connector](connector-authors.md).

## Who can install

The server admin installs at server level: Server settings, Connectors, "+ Add connector", "Install a connector". Orgs can use a server connector through a connection the admin shares with them.

An org owner installs from the org's Connectors tab, the same way. The image may manage DNS. Then stackr checks each domain is yours before it manages it through that connector: it asks the connector to publish a short random TXT record named `_stackr-check-...` in the zone, looks the record up in DNS from the server itself, and deletes it. It does not trust the connector's word. The check takes up to a minute, and the Manage button says so while it runs. If stackr cannot find the record, nothing is managed. A private domain passes only when this server's own DNS resolver can see it. The server admin's installs and the built in connectors are not checked. A domain that overlaps one managed for someone else is refused, and so is a name that is a public suffix such as `com` or `co.uk`. If a check fails, the same domain waits 30 seconds before the next one, and the connection waits 10 seconds before it checks any other domain. A connection runs one check at a time.

The check has a limit. It proves that whoever asks can publish a TXT record under the name right now, the same proof certificate authorities accept. A domain whose wildcard points at somebody else's DNS, or a DNS host that serves anybody's claim of a zone, can still be passed by that somebody.

`stkr server connectors install` is the server level command. `stkr org connectors install` is the org's.

## Install

1. Open "+ Add connector", then "Install a connector".
2. Step 1, Image. Type the image name, such as `ghcr.io/acme/connector:1`. Use a tag.
3. For a private image, open "+ Add registry login" and fill in User name and Password. Click "Read it".
4. Step 2, Review. Read it, then click Install. If you gave a login, type the password again here. stackr does not store it.
5. Step 3 says "Installed. Add a connector to use it."

CLI: `stkr server connectors install <image>`. It shows the review and asks you to confirm.

Each connector can be installed once at each level: once at the server, and once in each org. A second install of the same connector is refused with "<name> is already installed here. Update it instead." The server and an org, or two orgs, may each have their own.

### The review

The review has these parts.

- Who it is: its name, a line about it and its version.
- What it does: the jobs it offers.
- What it may do: the permissions it asks for, each with the connector author's reason. The permissions stackr knows today:

| Words on screen | Name | What it lets the connector do |
| --- | --- | --- |
| Can see your addresses and which server serves each | `addresses.read` | Read the addresses your tiles are served on. |
| Can see your servers' names and tags | `nodes.read` | Read your servers' names and tags. |
| Can raise and clear its own warnings | `warnings.write` | Show its own warnings in the panel. |

- Where it may connect: the hosts it says it calls. stackr shows them and does not stop it reaching other hosts yet.
- What will run: the image, its digest, the node, the memory and the CPU. Click the pencil next to Node, Memory or CPU to change it. Memory is at least 16 MB. CPU is at least 0.05 cores. The node list greys out a node that cannot run it and says why.

A server level connector also shows "It can see the provider logins of every org it is shared with."

stackr pins the image by its digest. A tag that moves later does not change what runs. The registry must be reachable on a public address.

CLI: `--node`, `--memory`, `--cpu` and `--user` set the same choices. The registry password comes from `STACKR_REGISTRY_PASSWORD` or a prompt.

### How long it takes

stackr copies the image into its own registry, starts the container, and waits up to 60 seconds for it to answer. The screen says "Installing. This can take a minute." If any step fails, stackr undoes it and says which step.

### After it is installed

Its kind is now in the Add connector picker, at the level you installed it. Pick it and add a connection like any other connector. The kind is shown only at that level.

## Where it runs and what it can reach

- One container, on the node you picked.
- Its own private network. It cannot reach other tiles, the panel or private addresses. It can reach the internet. The one exception is a server level connector with the `stackr_proxy` ask (the Tailscale connector): it may also reach stackr's private listener, nothing else.
- Limits on memory, CPU and processes (256).
- All Linux capabilities dropped, and the no-new-privileges option on.
- A read only file system. Only `/tmp` is writable, 64 MB, and it is lost on restart.
- A storage box of its own: 10 MB, at most 5000 keys, 1 MB for one value. It is kept with the install.
- It calls stackr only with its own token. The token allows only the permissions you approved.

stackr opens the connector's port in the node's iptables rules. A node whose firewall is a separate nftables rule set that drops by default (firewalld, or NixOS with nftables on) needs its own rule that allows TCP 7411 from container bridges. Without it the connector reports that stackr could not be reached.

## Look after it

The connector has a card on the map. An org install shows on the org's map, to people who can manage connectors. A server install shows on the top map to the admin. Other people see it there only when a connection of that kind is shared with their orgs, and they cannot open it.

Click the card to open its drawer. It has three tabs.

- Status: the status word, the node, when it started, and its warnings.
- Logs: the container's log.
- Settings: Node, Memory, CPU, Version with the Update button, What it may do, Where it may connect, and Remove.

### Warnings

| Warning | What it means |
| --- | --- |
| "keeps restarting" | The container crashes and starts again. Read the Logs tab. |
| "was killed for running out of memory" | Raise Memory in Settings. |
| "does not answer its health check" | It runs but does not answer stackr. Read the Logs tab. |
| "is not running: its node ... is offline" | The node is down. stackr tries again when it is back, or you can move it. |
| "is not running" | The container is stopped. stackr starts it again on its next pass. |
| "has a manifest this stackr no longer accepts" | The stored description is too old for this stackr. Update it to a newer version. |

A connector can also raise its own warnings if you gave it `warnings.write`. They show here too.

### Change memory and CPU

In Settings, click the pencil next to Memory or CPU, type a value and save. The container is recreated with the new limits.

CLI: `stkr server connectors limits <install> --memory 256 --cpu 0.5`

### Move it to another node

In Settings, click the pencil next to Node, pick a node and save. It restarts on the new node. Its stored data moves with it because stackr keeps that data itself. If it does not come up on the new node, stackr puts it back and says so.

CLI: `stkr server connectors move <install> <node>`

## Update

In Settings, under Version, click Update. Type the new image and click "Read it". The review shows what changes: the version, permissions added or no longer asked, and hosts added or dropped. Your memory and CPU stay as they are. If the new version suggests other limits, the review says so.

When the new version asks for more permissions, the review says "It asks for more. The current version keeps running until you approve." Click "Approve and update" to go on. Otherwise click Update.

The update replaces the connector's token and restarts it. If the new version does not start, stackr goes back to the old one and says so.

An image for another connector is refused. So is the version that already runs.

CLI: `stkr server connectors update <install> <image>`

## Remove

For a contract 1 connector, remove its connections first. In its Settings tab, use **Remove** to stop the container and delete its network and installation data.

For a contract 2 connector, use **Review removal** in Settings. Review the provider cleanup steps, requested permissions, and any warning about affected domains or configuration before you start. If the panel depends on the connector for tailnet-only access, removal cuts off that access and keeps the panel closed to public traffic.

While removal runs, the accounts stop serving. Managed zones, saved DNS records, configuration bindings, and shares stay attached to the original connection. Stackr erases saved account credentials after local cleanup. You can clear the saved bindings and managed zones, then remove the old connection identity. Choose any replacement explicitly.

If cleanup stops, inspect the attempt before retrying. Confirm a result only after checking the provider. Force removal closes local serving and erases local credentials. You take responsibility for any unfinished provider cleanup, including provider-issued credentials that still need revocation.

For a contract 2 CLI review, run `stkr server connectors uninstall <install> --plan`. Run `stkr server connectors uninstall <install>` to review and confirm the removal. For a contract 1 install, use the same command without `--plan`.

## Trust

stackr limits what a connector can reach and do. But the provider login you type into its setup form, such as a DNS API token, goes to that connector's code. Install only connectors you trust with that login.

A server level connector sees the provider logins of every org it is shared with.

If an org level install offers proxy ranges, they only feed the lock on the hosts that use it. They are not trusted server wide, so the visitor's real address is not taken from `X-Forwarded-For` unless the server admin adds the ranges to the trusted proxies setting.

## CLI

Use `stkr server connectors` for the server and `stkr org connectors` for an org. Flags are in [CLI](cli.md).

- `install <image>`: read the image, show the review, install it.
- `installs`: list the installed connectors.
- `inspect <install>`: status, node, limits, permissions and warnings.
- `update <install> <image>`: show what changes, then update.
- `move <install> <node>`: run it on another node.
- `limits <install>`: set memory and CPU.
- `uninstall <install>`: remove it.
