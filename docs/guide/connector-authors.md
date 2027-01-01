# Write a connector

A connector is a small program that stackr runs for you. It talks to a provider that stackr does not know, such as a DNS host. You can write it in any language. stackr and the connector speak plain JSON over HTTP, and that is the whole interface.

This page is for the person who writes the connector. For installing one, see [Install a connector](connector-installs.md).

The public install flow uses manifest contract 1. The [connector lifecycle author guide](connector-lifecycle.md) covers the contract 2 backend and its current limits.

A worked example is in the repo at `internal/service/internal/connectors/example/`. It is a DNS provider that keeps its zones in memory. Read it for the shape of the calls. Its Go helper package cannot be imported from outside stackr, so do not try to depend on it. The contract is the HTTP wire below.

## What a connector can do today

A connector does one or more jobs:

- `dns`: list zones, read and change records, take a zone over.
- `private_dns`: serve declared records inside a private network. The server grants access only to records in the connector’s own private scope.
- `tile_ingress`: offer a way to put a tile on the internet besides direct, such as a provider's proxy. It does not need the `dns` job. A server level install that offers only `tile_ingress` is offered for every zone.
- Facts and warnings on a managed domain. A DNS connector can report a fact about each zone, and mark one as a warning.
- `panel_ui`: stackr draws your setup steps in the panel.

Not offered yet:

- Tunnel.
- Git sources.
- Mail records.
- Network permissions other than "out to a named host" and `stackr_proxy`.

## How it runs

stackr runs your image as one container:

- On the node the person picks. The controller is the default.
- On a private network of its own. No other container is on it.
- With a memory and CPU limit, 256 processes at most, and every Linux capability dropped.
- With no mount, no published port, no Docker socket, and no shell route from the panel.
- With the no-new-privileges option and a read only file system. Only `/tmp` is writable.
- With `restart always`. When it dies, Docker starts it again, and stackr shows a warning if it keeps dying.

It can reach the internet. It cannot reach the panel, other nodes or private ranges. The only stackr address it can reach is its own connector API.

Three environment values are set:

| Name | Holds |
| --- | --- |
| `PORT` | The port to listen on. The manifest's `run.port`, 8080 by default. |
| `STACKR_URL` | The address of the stackr API for connectors, on your own network, port 7411. |
| `STACKR_TOKEN` | A secret that says which install is calling. |

The file system is read only. Write to /tmp (64 MB, lost on restart) or keep data in the storage box.

Listen on all addresses of that port. `GET /healthz` must answer 200 and `{"contract":1}`. stackr treats any 2xx as healthy.

Keep the token secret. Do not log it, and do not put it in an error text.

stackr only runs images from its own cluster registry. When a person installs your image, stackr copies it there by digest. Nothing is pulled from outside at run time.

## The manifest

The manifest is a YAML file, at most 64 KB. It travels as an image label, so stackr can read it without running anything. Unknown keys are refused, so a typo is found at install, not later.

This is a shortened copy of the example's manifest. The file in the repo has more setup fields:

```yaml
contract: 1
name: example-dns
label: Example DNS
hint: Manages zones held in a small in memory provider.
version: 1.0.0
setup:
  - title: API token
    hint: Make a token with read and edit rights on your zones.
    fields:
      - name: token
        label: API token
        type: secret
        required: true
      - name: page_size
        label: Records per page
        type: number
        lowest: 10
        highest: 500
      - name: region
        label: Region
        type: choice
        choices:
          - eu
          - us
jobs:
  - dns
  - tile_ingress
tile_ingress:
  - name: proxy
    label: Example proxy
    hint: Sends visitors through the example network first.
    needs_public_ip: true
    max_depth: 1
    record_options:
      proxied: "true"
    hops:
      - label: Example network
        where: outside
permissions:
  - name: addresses.read
    reason: To know which addresses need DNS records.
network:
  - out: api.example.com
    reason: To call the provider API.
run:
  port: 8080
  memory_mb: 64
  cpu: 0.25
  limits_note: Uses about 1 MB more per 100 addresses.
```

Key by key:

| Key | Meaning |
| --- | --- |
| `contract` | Must be `1`. |
| `name` | 1 to 32 lower case letters, digits and dashes, not starting or ending with a dash. It may not be the name of a kind built into stackr. |
| `label` | The name people see. Up to 40 characters. |
| `hint` | One line under the label. Optional, up to 200 characters. |
| `version` | Up to 64 letters, digits and `. _ + -`, such as `1.4.0`. Shown at install and update. |
| `setup` | 1 to 10 steps, each with a `title`, an optional `hint` and up to 20 `fields`. Field names are unique across all steps. |
| `jobs` | At least one of `dns`, `tile_ingress`, `private_dns`, `panel_ui`. |
| `tile_ingress` | The ways you offer. Needed when the job is listed, and only then. Up to 10. |
| `permissions` | What you want from the stackr API, each with a `reason`. |
| `network` | Hosts you reach, each with a `reason`. |
| `run` | `port` (default 8080), `memory_mb` (16 to 4096), `cpu` (0.05 to 8), and an optional `limits_note` that says when to raise them. |

A tile ingress entry can also say `public_records: false`. stackr then writes no public address record for a host on that ingress, never falls back to direct if the connector is missing (the host answers 404 on public listeners, as an unknown name does, and raises a problem), and skips the trusted ranges call. A private entry must leave `max_depth` at 0 and needs a `stackr_proxy` network entry. Only the Tailscale connector that ships with stackr may offer a private ingress, and its name is `tailscale`. Ingress names are unique across connectors.

A tile ingress entry has a `name` (a lower case letter, then up to 31 lower case letters, digits and dashes), a `label`, a `hint`, `needs_public_ip` (set it when the ingress needs the node to have a public IP address), `max_depth` (how many labels below the zone your certificate covers, 0 for any, at most 20), `record_options` (what a record of this ingress carries, up to 10) and up to 6 `hops` for the picture. A hop's `where` is `outside` or `node`.

Memory and CPU in `run` are the starting limits. The person can change them.

### Setup field types

| Type | Value stackr sends you |
| --- | --- |
| `text` | A string. |
| `secret` | A string. Drawn as a password box. |
| `multiline` | A string with line breaks. |
| `number` | A string holding a number. `lowest` and `highest` are checked by stackr before you see it. |
| `switch` | `"true"` or `"false"`. |
| `choice` | One of the strings in `choices` (1 to 50). |

Every value is a string on the wire. A field marked `required` is checked by stackr first, and a value of only spaces counts as empty. The refusal for an empty one is "Enter the" and the label as you wrote it, so write labels the way they read mid-sentence ("Headscale address"). A `field` has a `name` (a lower case letter, then up to 31 lower case letters, digits and underscores), a `label` (up to 60 characters), an optional `hint` and the `type`. `lowest` and `highest` are for number fields only, and `choices` for choice fields only. A field may carry `when` with a `field` and an `equals`: it shows only while that earlier choice field of the same step holds that value, and stackr drops its value and its `required` check otherwise.

A choice field with up to 3 choices is drawn as radios, with the first one picked when nothing is saved; more are a select. `choice_labels` maps a choice value to the words shown for it, so the value can stay `headscale` while the screen says Headscale.

A text or multiline field may carry `pattern` (a regular expression, checked when the manifest loads, and anchor it yourself) with `message` (the one sentence shown when a value does not match). Give both or neither. `not_pattern` with `not_message` is the reverse: a value that matches it is refused (a secret pasted into an ID box). `lowercase: true` trims and lower cases the value before it is checked and before it is sent to you. stackr checks the pattern on blur and on submit, with every other field, before it asks you anything, so you get only values of the right shape. An optional field left empty is not checked, and its label says (optional). Check the same shape again on your side: the pattern is a first line, not a security boundary.

A field with `edit_only: true` is on the form of a saved connection and not on the add form (a "join again" switch, say). It cannot be `required`, and a value sent for it on add is dropped.

A step may carry `busy`, the submit button's words while the form is sent (up to 40 characters).

A step may list up to 4 `guides`: short numbered how-tos with a `title`, 1 to 10 `steps`, up to 4 `code` blocks and an optional `when` on any choice field of the step. A guide with `when` is drawn right after that field, as a plain open section. Each `code` entry is drawn in a box with a Copy button. A step or code line may hold `{field|fallback}`: the current value of that field of the step (never a secret), or the fallback while it is empty. The value shown follows what is typed, while it passes the field's pattern.

### Permissions

| Permission | In plain words |
| --- | --- |
| `addresses.read` | Can see your addresses and which server serves each. |
| `private_dns.read` | Server only. Can read declared records for the private names the bound connector serves. |
| `nodes.read` | Can see your servers' names and tags. |
| `warnings.write` | Can raise and clear its own warnings. |

None is marked dangerous or server level only in this version. The storage box and `refresh` need no permission. Ask for what you use, and give a one sentence reason for each: the person reads it at install.

### Network

Two asks are accepted.

`out: <host name>`: a lower case host name with no scheme, port or path. stackr shows it at install. It does not hold you to it yet, so do not rely on it as a limit.

`stackr_proxy: true`, with a `reason`: the connector may reach stackr's private listener, and nothing else. It is marked dangerous, because the listener serves every org's private sites. Only a server level install may hold it, and an org level install that asks is refused. An entry is either `stackr_proxy` or `out`, and `stackr_proxy` may be asked once.

`private_out`, `web_in` and `port_in` are refused as not supported yet.

### Refusals you may meet

stackr names the first wrong key and says what to do. Each line starts with the key path, such as `permissions[1].name`. The ones you are likely to hit:

- `this key is not known to this version of stackr, remove it or use a newer stackr`: a typo, or a key from a newer contract.
- `this stackr serves contract 1 only`: set `contract: 1`.
- `<name> is the name of a kind built into stackr, pick another`.
- `<job> is not a job this stackr knows`, `the tile_ingress job needs at least one entry`, `entries need the tile_ingress job in jobs`.
- `<permission> is not a permission this stackr knows`, `this permission is listed twice`, `say in one sentence why the connector needs it`.
- `this is not supported yet, only out to a host is`: a network ask other than `out`.
- `use one of text, secret, multiline, number, switch, choice`, `lowest and highest are for number fields only`, `choices and choice_labels are for choice fields only`, `give pattern and message together`, `a pattern is for text fields only`, `a field that is not on the add form cannot be required`.
- `list at least one setup step`.
- `set the starting memory from 16 to 4096 MB`, `set the starting CPU from 0.05 to 8 cores`, `use a port from 1 to 65535`.
- `the manifest is larger than 64 KB`, `the YAML is wrong or a value has the wrong type near line N`.
- `the image has no dev.stackr.connector.manifest label, so it is not a connector`.
- `the image must be given by digest`: stackr pins the digest itself when a person types a tag, so you will meet this only when calling the API by hand.

## The questions stackr asks you

Every question is a `POST` of JSON. stackr sends the header `X-Stackr-Contract: 1`. Answer with status 200 and JSON. Anything that is not 200 must carry the error form below.

Unknown fields in your answer are refused. So is an answer over 4 MB, an answer that is not one JSON value, and a value that fails the checks listed for each call. The person sees a refusal that names your connector.

Deadlines: stackr waits 10 seconds for a read and 30 seconds for a write. A connector that does not answer in time counts as "try again later".

### What "settings" is

When setup succeeds, you answer with a `settings` object. It is yours: put in it whatever you need to talk to the provider later, such as the token, an account id and the region. stackr stores it sealed, and never shows it to anyone. It sends it back to you with every question as `"settings"`. Your connector keeps no state about connections: the settings are the state.

A request has these fields, all optional:

```json
{
  "settings": {"token": "..."},
  "values": {"field": "text"},
  "zone": "example.com",
  "records": [],
  "del": [],
  "put": [],
  "ingress": "proxy"
}
```

A record looks like this:

```json
{"name": "app", "type": "A", "ttl": 300, "data": "203.0.113.5", "options": {"proxied": "true"}}
```

`name` is relative to the zone. `@` or an empty name is the apex. `ttl` is in seconds, and 0 means the provider default. `options` carries what the ingress's `record_options` set, and is left out when there are none.

### The calls

`GET /healthz` answers `{"contract":1}`.

`POST /v1/setup` gets `values` (and the old `settings`, when there are any). Check them. Answer with the settings to keep and a name for the connection:

```json
{"settings": {"token": "..."}, "name": "Acme account"}
```

`settings` must be a JSON object of at most 64 KB. It is read back with every list of connections, so keep it small.

`POST /v1/validate` gets `settings`. Answer `{}` when the credentials still work. stackr calls it for the periodic check of a connection. Every connector must answer it.

`POST /v1/show` gets `settings`. Answer the name and the values to show when someone edits the connection:

```json
{"name": "Acme account", "values": {"account": "acme"}}
```

Leave secrets out of `values`.

The DNS job adds:

| Call | Request fields | Answer |
| --- | --- | --- |
| `POST /v1/dns/zones` | `settings` | `{"zones":[{"name":"example.com","our_dns":true}]}` |
| `POST /v1/dns/get` | `settings`, `zone` | `{"records":[...]}` |
| `POST /v1/dns/append` | `settings`, `zone`, `records` | `{"records":[...]}` the records added |
| `POST /v1/dns/set` | `settings`, `zone`, `records` | `{"records":[...]}` the records now in place |
| `POST /v1/dns/delete` | `settings`, `zone`, `records` | `{"records":[...]}` the records removed |
| `POST /v1/dns/replace` | `settings`, `zone`, `del`, `put` | `{}` |
| `POST /v1/dns/takeover` | `settings`, `zone` | `{}` |

`our_dns` says the zone's name servers already point at the provider. `takeover` points them there, when the provider allows it. `replace` removes the `del` records (matched on name, type and value) and adds the `put` records, in one read and one write if you can. A record someone added meanwhile stays. `set` makes the records for the same name and type equal to the ones sent.

When an org installs you, stackr checks that you really serve a zone before it manages the zone through you. It calls `append` for a TXT record named `_stackr-check-<8 hex>` in the zone, with TTL 60 and a random code as the text, waits, and looks the name up in public DNS itself. A new name and a new record are tried a few times. Then it calls `delete` for every record it wrote. So you must really publish the record, and the delete must work. stackr then looks up a second name it never wrote. A wildcard record that answers every name does not pass. A connector that only says it holds the zone does not pass. Server level installs are not checked.

The tile ingress job adds:

`POST /v1/tile-ingress/trusted` gets `settings` and `ingress` (the entry's name). Answer the address ranges the provider's requests come from, so stackr can trust the visitor address they forward:

```json
{"ranges": ["198.51.100.0/24"], "warning": "optional text"}
```

If the ranges are good but something is off, send them with a `warning`: stackr shows the warning and still uses the ranges.

What the ranges do depends on who installed you. For a server level install they are trusted server wide, as for a built in kind. For an org level install they only guard the hosts that use your ingress, so the visitor's real address is not taken from `X-Forwarded-For` unless the server admin adds your ranges to the trusted proxies setting.

The facts job (for a DNS connector):

`POST /v1/domain/facts` gets `settings` and `zone`. Answer:

```json
{"facts": [{"label": "SSL mode", "value": "Full", "warning": "", "link_label": "Open", "link_url": "https://example.com/zone"}]}
```

`warning` marks the fact as a problem. `link_label` and `link_url` are optional, and the link must be http or https. Answer `{"facts": []}` when there is nothing to say.

### What stackr checks in your answers

- At most 10000 zones, 20000 records, 100 facts and 200 address ranges.
- Zone and record names use only letters, digits and `_ * @ . -`, up to 253 characters.
- A record type must be one of: A, AAAA, AFSDB, ALIAS, CAA, CDNSKEY, CDS, CERT, CNAME, DNAME, DNSKEY, DS, FRAME, HINFO, HTTPS, LOC, MX, MXE, NAPTR, NS, OPENPGPKEY, PTR, RP, SMIMEA, SPF, SRV, SSHFP, SVCB, TLSA, TXT, URI, URL, URL301.
- Record data is up to 8192 characters with no control characters. A record has at most 16 options, a key up to 64 characters and a value up to 256, with no spaces or control characters.
- Text (a label, a value, a warning, a message) is up to 500 characters. A longer fact is refused.
- Each range is a CIDR. The whole answer is refused if any range is private, loopback, link local, unique local, in 100.64.0.0/10, multicast, unspecified, IPv4 mapped, in 64:ff9b::/96, 2002::/16 or fec0::/10, wider than /12 (IPv4) or wider than /24 (IPv6), or if the IPv4 ranges together cover more than 16 million addresses. stackr asks at most once a day, with a 5 second deadline, and keeps the last good list if you fail. While it has no good list yet, a failure is remembered for 30 seconds.

### The error form

Answer a failure with a non-200 status and this body:

```json
{"error": {"kind": "invalid", "message": "optional", "fields": [{"field": "token", "message": "The token was refused."}]}}
```

There are three kinds:

| `kind` | Status | Use it for |
| --- | --- | --- |
| `invalid` | 400 | A field is wrong. List each one in `fields`. A field named here is drawn under that field on the form. |
| `refused` | 403 | stackr or the person should not retry as is. `message` says why. |
| `retry` | 503 | Try again later, for example the provider is busy. |

The kind decides what stackr does, not the status. An `invalid` with no field is refused as malformed. A non-200 with no error body is a refusal naming the connector, or "busy" when it was 503 or 429. Do not return a 500 with a stack trace: the person never sees it.

After a timeout on a write, stackr reads the zone again before it retries, so a write that went through is not done twice.

## The stackr API a connector may call

Call `$STACKR_URL` with the header `Authorization: Bearer $STACKR_TOKEN`. Errors are JSON, `{"error":"plain text"}`.

| Call | Needs | Answer |
| --- | --- | --- |
| `GET /v1/storage?key=K` | nothing | 200 with the raw bytes, 404 when there is none. |
| `PUT /v1/storage?key=K` | nothing | The body is the raw value. `{"ok":true}`. |
| `DELETE /v1/storage?key=K` | nothing | `{"ok":true}`. |
| `GET /v1/storage/keys?prefix=P` | nothing | `{"keys":["a","b"]}`. Keys only, sorted. |
| `GET /v1/addresses` | `addresses.read` | `{"generation","complete","addresses":[{"host","org","stack","environment","tile","node","node_address","tile_ingress","private","private_dns"}],"panel":{"host","private_dns"}}` |
| `GET /v1/nodes` | `nodes.read` | `{"nodes":[{"id","name","role","state","tags":[...]}]}` |
| `POST /v1/warnings/set` | `warnings.write` | Body `{"name":"quota","message":"..."}`. `{"ok":true}`. |
| `POST /v1/warnings/clear` | `warnings.write` | Body `{"name":"quota"}`. `{"ok":true}`. |
| `POST /v1/refresh` | nothing | `{"ok":true}`. Asks stackr to check every connection of this connector now. |

Notes:

- The storage box is yours alone. A key is 1 to 256 characters, and there are at most 5000 keys. A value is at most 1 MB, and the whole box at most 10 MB, counting the keys too (413 when over). Writes are limited to 20 MB a minute (429 "Too much written. Try again shortly."). Use it for what you must remember without a database, such as a cursor. It is stored with the install, so a move to another node loses nothing.
- A warning name is 1 to 64 of `a-z 0-9 - _`, and not `run` or `manifest`. At most 20 warnings are open at once (409 beyond that; changing the message of an open one is always fine). A refresh asked while one runs, or within 30 seconds of the last, does nothing. A warning shows in the panel's problem banner under your connector until you clear it. Calling `set` again with the same name replaces the message.
- The bound Tailscale connector with `private_dns.read` also receives `private_records` and `private_records_generation`. Each record contains its owner, exact name, type and value. Keep records for unknown owners after an incomplete response.
- `GET /v1/addresses` gives one entry per host, not per row. `tile_ingress` is the ingress in effect, `direct` when none. `node_address` is the node's public address, empty when it has none.
  - `generation` is a hash of the whole snapshot. It changes when any host or flag changes.
  - `complete` is false when a host could not be resolved. That host is left out, never reported as `direct`. Do not delete anything because a host is missing from an incomplete snapshot.
  - `private` is true when the host's ingress says `public_records: false`. `private_dns` is true when the connector should hold a split DNS entry for it now. It follows the switch order, so it can lag `private`.
  - `panel` is set only for a server level install, when "Panel over Tailscale" is on, and `private_dns` says the same for the panel host. It is null otherwise. It needs no extra permission.
- `GET /v1/nodes` as a server level install lists every node with its `id`, `role` and `state`. As an org level install it lists only the nodes open to that org, with `name` and `tags`.
- An org level install sees only its own org's addresses. A server level install sees all of them. Neither ever sees a secret, a user or an API key.

Status codes:

| Status | Meaning |
| --- | --- |
| 401 | `Not signed in.` There is no token, a wrong token, or the token came from the wrong network. |
| 403 | `not allowed: needs <permission>`. Ask for it in the manifest. |
| 404 | No such call. |
| 413 | The body is over 1 MB, or the storage box is full. |
| 429 | More than 10 calls a second (the answer has `Retry-After: 1`), more than 20 MB written to the storage box in a minute, or 10 bad tokens a minute from one source on one node. |

Two more calls exist, for the bound Tailscale install only. Any other install gets 404.

| Call | Answer |
| --- | --- |
| `GET /v1/handoff` | `{"state":"run"\|"cleanup","connection_id","settings","listener","state_key","headscale_applied"}`. The connector polls it on start and every 15 seconds. It is how the connector gets its settings and the private listener address without `refresh`, and how it learns it must clean up. |
| `POST /v1/status` | Body `{"phase":"joining"\|"joined"\|"failed","tailnet_ip","listener_ok","dns_generation","cleanup":"none"\|"done"\|"failed","error"}`. `{"ok":true}`. stackr uses it to know the connector is ready, and to advance a host's switch between public and private. |

Refused calls go in the security log.

The first call right after your container starts can still be refused for a few seconds, for example on a node that is slow to open the way. Retry, do not exit: wait a second and try again for up to 30 seconds, then give up. The example connector does this.

## Build the image

Put the manifest in the image as the label `dev.stackr.connector.manifest`. The example's Dockerfile passes it as a build argument:

```dockerfile
FROM alpine:3.24
ARG MANIFEST
LABEL dev.stackr.connector.manifest=$MANIFEST
COPY --from=builder /connector-example /connector-example
USER connector
EXPOSE 8080
ENTRYPOINT ["/connector-example"]
```

Build it with the file's text as the value:

```
docker build -f Dockerfile --build-arg MANIFEST="$(cat manifest.yml)" -t my/connector:1.0.0 .
```

Check the label with `docker inspect`. Push the image to a registry stackr can reach. Run as a user that is not root, and listen on `PORT`.

A multi architecture image works. stackr reads the label at the panel's own platform and at the platform of the server it runs on, so keep the label the same on every platform. A connector is not moved to a server of a third CPU type: it is installed again there.

## Try it

### Developer mode

Developer mode needs no container and no install. Run your connector yourself, and let a local stackr call it. It only covers calls from stackr to your connector. The stackr API for connectors is not offered in this mode, so your storage and warning calls will fail.

Add two keys to `dev.env` in the stackr data directory:

```
DEV_CONNECTOR_MANIFEST=/path/inside/the/panel/container/manifest.yml
DEV_CONNECTOR_URL=http://host:8080
```

`DEV_CONNECTOR_MANIFEST` is a path as the panel sees it. `DEV_CONNECTOR_URL` is where your connector listens, as the panel sees it. Restart stackr. It reads `dev.env` once at start. A bad manifest stops the start and prints the refusal.

The connector appears in the "Add connector" picker as a server level connector. `dev.env` exists for development only. Do not use it on a production server.

### A real install

Push your image to a registry, then pick "Install from an image" under "+ Add connector" in the panel and give the image name. See [Install a connector](connector-installs.md) for the screens.

The playground VM (`playground/README.md`) has a registry for the example and one command that fills it. It builds two versions of the example, so you can try an update that asks for one more permission. Use it as a pattern for your own tests.

When you update, a new version that asks for more permissions keeps the old version running until a person approves them. The token is replaced at every update. Your container gets the new one in its environment, so never cache the token on disk.

An install cannot be removed while a connection of its kind exists. Remove the connections first.

## Get listed

A server finds connectors through connector lists. To have yours offered under "+ Add connector" on every stackr that reads the FyrmForge list, read [Get listed](https://github.com/FyrmForge/stackr-connectors/blob/master/docs/get-listed.md) in the stackr-connectors repository. To host your own list, see [Connector lists](connector-installs.md#connector-lists).
