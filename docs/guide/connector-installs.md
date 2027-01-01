# Install a connector

An installed connector is a program somebody else wrote. stackr runs it as one container and asks it to do jobs. Today the jobs are DNS, a tile ingress, and facts and warnings on a managed domain. You pick the connector, read what it asks for, and approve it. You pick it from a connector list, or type its image name.

To write one yourself, see [Write a connector](connector-authors.md).

## Connector lists

A connector list is a file that names connectors and the images they ship in. stackr reads the lists that are switched on and shows their connectors under "+ Add connector". A list only points. Picking a connector opens the same review as a typed image, and it names the list it came from. Nothing installs or updates until you approve it.

The default list is the FyrmForge list. It is built into stackr and read from `https://raw.githubusercontent.com/FyrmForge/stackr-connectors/master/catalog.yml`. It holds the Tailscale connector. Until stackr has read it once, the copy built into stackr is used.

### Server settings, Catalogs

Server settings, Catalogs shows each list with its name, whether it is on or off, how many connectors it names and when it was last read.

- **+ Add list**: give an https address. stackr reads the file and checks it first. If that fails, nothing is saved and the reason shows under the address.
- **Edit**: change an added list's address. The new file is checked first, and the old address stays until it passes.
- **Switch off** or **Switch on**: a list that is off stops counting at once. Its connectors leave the search, and their update offers stop.
- **Remove**: added lists only. Its connectors leave the search. Installed connectors keep running.
- **Refresh**: read the list now.

The FyrmForge list cannot be removed or given another address. It can be switched off. An added list's name comes from its file, so a host that renames its file renames the list on the next read. Two lists cannot share a name. A file that takes another list's name keeps the last good copy and shows why.

Switching off the FyrmForge list also takes Tailscale off the "+ Add connector" picker.

### When lists are read

- At start: every list that is on, once.
- Each hour the server checks, and reads a list whose last try was a day or more ago.
- Opening "+ Add connector" reads a list whose last try was an hour or more ago. After a failed read, it tries again once the last try is a minute old.
- Refresh, in Server settings or the CLI, reads now.

"Last try" means the last attempt, good or failed. So a failed list waits for the daily read, unless someone opens the dialog or presses Refresh.

### When a list is down

The last good copy keeps serving. The picker shows a note, "<list> could not be refreshed. Showing the copy from <age>. <reason>", and the server admin can press Try again. Server settings shows the reason on the list's row. Installed connectors keep running, and their update offers use the last good copy.

If the FyrmForge list has never been read, the copy built into stackr serves, and the note says it "came with stackr".

### Update available

A list can name a newer version of an installed connector. The connector's Settings tab then shows "Update available" with that version, and its Update button opens the review for it, with no image to type. A newer version is offered when:

- its version is newer than the installed one (by semver),
- its image has another digest than the installed image, and
- it fits this stackr (see the file format below).

If a list names another digest for the version you have installed, the row and the drawer show "The list names another image for this version. The installed one stays." Nothing changes by itself. The same version with a new digest never offers an update, only this warning.

An install made by typing an image name is matched to a list by its image name without the tag, so it can get offers too. Only versions in that same image name are offered, and only ones the installed connector can move to. Tailscale also shows "Update available" on its row under Connectors. An installed connector with no connection yet has a row under Connectors too, marked "Setup not finished", with the same update offer.

### File format for your own list

A list is one YAML file on https. Write it in block style, one key per line, as below. Unknown fields are ignored, so an older stackr can read a newer file.

```yaml
catalog: 1
name: Acme connectors
entries:
  - kind: connector
    name: acme-dns
    label: Acme DNS
    hint: Manages zones in the Acme DNS host.
    publisher: Acme
    source: https://github.com/acme/stackr-acme-dns
    versions:
      - version: 1.0.0
        image: ghcr.io/acme/stackr-acme-dns:1.0.0@sha256:<64 hex digits>
        contract: 2
        stackr: ">=0.8.74"
```

Replace `<64 hex digits>` with the digest of the image. A list without a valid digest is refused.

Top level:

| Field | Rule |
| --- | --- |
| `catalog` | Must be the number `1`. |
| `name` | 1 to 40 characters, no control characters. |
| `entries` | At most 500 entries. |

Each entry. The rules from `name` down apply to `connector` entries:

| Field | Rule |
| --- | --- |
| `kind` | `connector` is shown. Other kinds are kept by kind, name and label only, and never shown. `operator` is one of them today, and its versions are not read. |
| `name` | 1 to 32 characters: lower case letters, digits and dashes, not starting or ending with a dash. Unique per kind in the file. |
| `label` | 1 to 40 characters. The name people see. |
| `hint` | Optional, up to 200 characters. |
| `publisher` | 1 to 40 characters. |
| `source` | Optional. An https address. Shown in the review. |
| `versions` | 1 to 50 versions. |

Each version:

| Field | Rule |
| --- | --- |
| `version` | A semver such as `1.0.0` or `v1.0.0`. No duplicates, with or without the `v`. |
| `image` | A repository, an optional tag, then `@sha256:` and 64 hex digits. The digest is required. |
| `contract` | A whole number, 1 or more. This build runs contracts 1 and 2. A higher one is "Needs a newer stackr." |
| `stackr` | A range such as `>=0.8.74` or `>=0.8.0, <0.9.0`. Comparators are `>=`, `>`, `<=`, `<` and `=`. Separate them with spaces or commas; all must hold. Empty means any stackr. |

A version fits when its contract is one this stackr runs and the running stackr is in its range. A `-dev.N` build counts as its release, so `0.9.0-dev.3` is in `>=0.9.0`. A version that does not fit shows its reason, such as "Needs stackr >=0.9.0.". The picker greys it out.

Limits on the file: at most 512 KB. The address must be https, with no login and no `#` part, and it must be a public host. Private and loopback addresses are refused. A read gives up after 10 seconds. Redirects must stay on https. YAML aliases and merge keys are refused, and so is a mapping with more than 64 keys.

No text field may hold control characters. A file with one bad entry is refused as a whole, and the refusal names that entry.

To get your connector onto the FyrmForge list, see [Get listed](https://github.com/FyrmForge/stackr-connectors/blob/master/docs/get-listed.md) in the stackr-connectors repository.

### Connector lists and the CLI

- `stkr server catalogs ls`: the lists, when each was read, and any error.
- `stkr server catalogs add <url>`: add a list. It is read and checked first.
- `stkr server catalogs edit <list> <url>`: change an added list's address.
- `stkr server catalogs on <list>` and `off <list>`: switch a list on or off.
- `stkr server catalogs refresh [list]`: read a list now. With no list, every list that is on.
- `stkr server catalogs rm <list>`: remove an added list, after a confirmation.

A list is named by its name or its id.

## Who can install

The server admin installs at server level: Server settings, Connectors, "+ Add connector". Orgs can use a server connector through a connection the admin shares with them.

An org owner installs from the org's Connectors tab, the same way. The image may manage DNS. Then stackr checks each domain is yours before it manages it through that connector: it asks the connector to publish a short random TXT record named `_stackr-check-...` in the zone, looks the record up in DNS from the server itself, and deletes it. It does not trust the connector's word. The check takes up to a minute, and the Manage button says so while it runs. If stackr cannot find the record, nothing is managed. A private domain passes only when this server's own DNS resolver can see it. The server admin's installs and the built in connectors are not checked. A domain that overlaps one managed for someone else is refused, and so is a name that is a public suffix such as `com` or `co.uk`. If a check fails, the same domain waits 30 seconds before the next one, and the connection waits 10 seconds before it checks any other domain. A connection runs one check at a time.

The check has a limit. It proves that whoever asks can publish a TXT record under the name right now, the same proof certificate authorities accept. A domain whose wildcard points at somebody else's DNS, or a DNS host that serves anybody's claim of a zone, can still be passed by that somebody.

`stkr server connectors install` is the server level command. `stkr org connectors install` is the org's.

## Install

1. Open "+ Add connector" and search for the connector. Pick a result. The review opens. A result that does not fit this stackr is greyed out, with the reason under it.
2. Read the review, then click Install.
3. It says "Installed. Add a connector to use it."

For an image that is on no list, pick "Install from an image" instead:

1. Step 1, Image. Type the image name, such as `ghcr.io/acme/connector:1`. Use a tag. A bare name such as `acme-dns` is looked up in the lists first.
2. For a private image, open "+ Add registry login" and fill in User name and Password. Click "Read it".
3. Step 2, Review. Read it, then click Install. If you gave a login, type the password again here. stackr does not store it.
4. Step 3 says "Installed. Add a connector to use it."

CLI: `stkr server connectors install <image>`. It shows the review and asks you to confirm. Add `--list <list>` to take a bare name from one list. It is needed when two lists have that name.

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

In Settings, under Version, click Update. When a list offers a newer version, the review opens at once with no image to type (see [Update available](#update-available)). Otherwise type the new image and click "Read it". The review shows what changes: the version, permissions added or no longer asked, and hosts added or dropped. Your memory and CPU stay as they are. If the new version suggests other limits, the review says so.

When the new version asks for more permissions, the review says "It asks for more. The current version keeps running until you approve." Click "Approve and update" to go on. Otherwise click Update.

The update replaces the connector's token and restarts it. If the new version does not start, stackr goes back to the old one and says so.

An image for another connector is refused. So is the version that already runs.

CLI: `stkr server connectors update <install> <image>`

## Remove

For a contract 2 installation, use **Review removal** in Settings or run `stkr server connectors uninstall <install> --plan`. Clear the listed dependencies first. These include managed DNS zones, connection shares and server, organization or stack configuration bindings. Review provider cleanup steps and permissions before confirming.

If a step fails, inspect the attempt and the provider before retrying. Stackr keeps the credentials needed for recovery. Force removal skips unfinished provider cleanup and still requires local shutdown and dependency checks. Removing a Tailscale connector can cut off private access. It does not reopen public access.

For contract 1, remove its connections first. Use **Remove** in Settings or run `stkr server connectors uninstall <install>`.

## Trust

stackr limits what a connector can reach and do. But the provider login you type into its setup form, such as a DNS API token, goes to that connector's code. Install only connectors you trust with that login.

A server level connector sees the provider logins of every org it is shared with.

A connector list only points at an image. Its publisher is not vouched for by stackr, and the review shows the image and its digest the same way whichever list it came from.

If an org level install offers proxy ranges, they only feed the lock on the hosts that use it. They are not trusted server wide, so the visitor's real address is not taken from `X-Forwarded-For` unless the server admin adds the ranges to the trusted proxies setting.

## CLI

Use `stkr server connectors` for the server and `stkr org connectors` for an org. Flags are in [CLI](cli.md).

- `install <image> [--list <list>]`: read the image, show the review, install it. A bare name is taken from a list.
- `search [words] [--refresh]`: search the connector lists. `--refresh` reads the lists that are due first.
- `installs`: list the installed connectors.
- `inspect <install>`: status, node, limits, permissions and warnings.
- `update <install> [image]`: show what changes, then update. With no image it takes the update a list offers.
- `move <install> <node>`: run it on another node.
- `limits <install>`: set memory and CPU.
- `uninstall <install>`: remove it.

The connector lists have their own commands, see [Connector lists and the CLI](#connector-lists-and-the-cli).
