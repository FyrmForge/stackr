# Config files

Three YAML files describe an install in git. Each has a plan, then an approve that applies it.

| File | Scope | Bound with |
|---|---|---|
| `stackr-server.yml` | The install: settings, routes, backup destinations, domains, connector shares, orgs, nodes, placements | `stkr server bind --repo <repo>` |
| `stackr-org.yml` | One org: tiers, params, defaults, stacks, domains, shares, placement | `stkr org config-repo --repo <repo>` |
| `stackr-compose.yml` | One stack: tiles, envs, volumes, domains, params | the org file's `stacks:` entry |

Every file starts with `version: 1`. An unknown key is refused with its line number. A key left out is not touched; a block that is present is the whole list, so what it no longer names becomes a removal row that applies only when ticked.

## The loop

1. A push to the bound branch, a daily re-plan, or `stkr server plan` / `stkr org plan` stores a plan. Nothing changes yet.
2. Read it: `plans`, `plan-show <plan>`. `preview -f FILE` is the dry run: it shows what applying a local file would change, and stores nothing. `dry-run` is an alias.
3. `stkr server approve <plan>` (or `stkr org approve <plan>`) applies it. A plan with impact lines asks first. `--remove KEY` ticks a removal row.
4. `stkr server apply -f FILE` plans and applies a local file from any machine with an admin key.
5. `export` writes the live install as a file. A fresh export plans clean. `stkr stack export` has no apply of its own: a stack file reaches the install through the org file (a `stacks:` entry, then `org plan` and `org approve`), a push to the stack's config repo (`stkr stack config-repo --repo <repo>`), or a promote.

With `auto` on, a plan with no impact lines and no removals is approved by itself. That includes the daily re-plan and the one at panel start: a panel edit the file does not hold is put back.

An apply does only what the approved plan showed. It re-reads the file and the install first; if anything differs from the plan (a panel edit since, a change that landed), it stops with "plan again" and the next plan shows the new rows.

An apply is not one transaction. It runs verb by verb and some steps push to the proxy, DNS, git or other nodes, which cannot be rolled back. A failure leaves what already applied in place, the plan ends in error with the step that failed, and a new plan shows the rest. There is no retry verb: fix the cause and plan again.

A file that does not fetch or parse stores an error plan, opens a problem on the overview and sends the `config.invalid` alert once. Bound files are re-planned daily; changes waiting for approval show as a problem too, which is how a panel edit the file does not hold surfaces.

## Secrets

A file goes in git, so it never holds a credential. These fields must be one `${{ }}` reference and a literal is refused:

- `protect_password` in any `defaults:`
- `proxy.basic_auth.password` on a tile domain
- `alert_webhook_url` and `heartbeat_url` in `stackr-server.yml` settings, as `${{ server.params.<collection>.<name> }}`
- the access, secret and archive keys of a backup destination

Params of type `secret` are declared by name and type only. Set the value in the panel or with `stkr params`. Server params are readable only in `stackr-server.yml`; a stack file that refs one is refused.

An export writes a secret by name only. A stored literal `protect_password` is left out. The stack export swaps the value of an env or build arg whose name looks like a secret (password, secret, token, key, credential, private, auth, dsn) for `${{ params.<tile>.<name> }}` and warns: create that param before you plan the file.

## stackr-server.yml

| Key | Holds |
|---|---|
| `settings` | Install knobs by key (below). A key left out is not touched; `null` or `""` resets it. |
| `defaults` | The server rung of the cascade: `cpu_limit`, `mem_limit_mb`, `protect`, `protect_user`, `protect_password`, `internet` (`open` or `none`, see Internet access). |
| `params` | Server params: collection, then name, `{type: param|secret}`. A secret has no value here. |
| `routes` | External routes: `host`, `mode` (passthrough, http, https), `target`, `insecure`. |
| `backup_dests` | Global S3 destinations: `name`, `endpoint`, `region`, `bucket`, `access_key`, `secret_key`, `archive_key` (refs), `shared`. |
| `domains` | Instance domain resources: `host`, `from` (rename), `include_env_on_default`, `acme_email`. |
| `connectors` | Server connectors by `name` and `share` (`all` or a list of org slugs). It never creates one; connect it in the panel. A DNS connector takes `through_node` only: the node its calls leave through, `''` for this server. Left out, the file does not manage it; a kind without the setting refuses it. |
| `orgs` | Orgs to create and bind: `slug`, `name`, `repo`, `branch`, `path`, `connector` (a server connector name), `auto`. |
| `pg_extensions` | Postgres extension recipes by name. An own recipe: `majors`, `packages` or `package_url` with `version` and `sha256` (keys like `17-amd64`), `extensions`, `preload`, `requires`, `share` (`all` or org slugs), `enabled`. A built-in (`pgvector`, `postgis`, `vchord`) takes only `enabled: false` to switch it off. A recipe the block no longer names is an unticked removal row. |
| `catalogs` | Connector lists. `builtin: false` switches the built-in list off; left out, it says nothing. `lists` names the added lists by `url`, with `enabled` (on unless `false`). A list is read and checked when it is added; one that cannot be read fails its row with the reason. A list the block no longer names is an unticked removal row. `lists` left out says nothing about them; `lists: []` names none. To move a list to another address, name the new one and tick the removal of the old one. |
| `nodes`, `placements` | By name. The file declares, never creates a node. A node has `tags` and `public_ip`: an address you type, `automatic` or `off`. An empty value is refused. Nodes from before the upgrade are `off` (or their typed address, not watched) until the file or the panel says `automatic`. Left out, the file does not manage the node's address. A typed address on a node from before the upgrade is Fixed and not watched: the file has no field for watched, so `public_ip: 203.0.113.5` keeps it that way. `public_ip: automatic` (or Switch to Automatic on the node's Network tab) turns watching on. Switching a typed node, or an Off node, to `automatic` carries an impact line: its records stay where they are until the new address answers from outside or an admin presses Move now, then they move. An export always writes the address, `automatic` or `off`. |

Settings keys:

- Cascade and limits: `workers`, `image_check_interval`, `orphan_retention_days`.
- Domains and proxy: `panel_domain`, `panel_address` (`auto`, an IP address or `self`), `root_domain`, `acme_email`, `ipv6`, `address_lookup`, `trusted_proxies`, `sites_through` (`direct` or `proxy`), `proxy_custom`.
- Updates: `update_check` (`off`, `1h`, `6h`, `daily` or `weekly`).
- Cleanup: `cleanup_enabled`, `cleanup_schedule`, `registry_cleanup_schedule`, `registry_keep`, `orphans_enabled`, `orphans_schedule`.
- Panel backup: `panel_backup_enabled`, `panel_backup_schedule`, `panel_backup_keep`, `panel_backup_dest` (a destination name).
- Observe: `observe_enabled`, `observe_metrics_retention`, `observe_min_free`, `observe_logs_enabled`, `observe_logs_retention`, `observe_logs_max_size`, `observe_max_memory`, `observe_access_query`, `observe_access_ip`, `observe_access_headers`.
- Node shell: `node_shell` (off by default). `true` lets server admins open a root shell on every node. A file cannot switch it on: a plan that does is refused, so turn it on in the panel. A file can turn it off. The password prompt does not make root safe from a stolen admin login. What was started or added from a shell (`systemd-run`, `docker run`, cron, SSH keys) outlives the switch, a logout and a demotion. So does `su` on a host with pam_systemd. If the panel dies, an open shell ends up to 100 seconds later. In the panel the switch asks for your password; an API key can only turn it off.
- Alerts: `alert_webhook_url`, `heartbeat_url` (refs).

The `server_config_*` knobs are the binding itself. Set them with `stkr server bind`, never in the file. `stkr knobs` lists every knob with its default.

## stackr-org.yml

| Key | Holds |
|---|---|
| `org` | The org's name. A different name renames it. |
| `tiers` | Slug to `{locked, tile_ingress, pin}`, bottom first, plus an optional `pr: {tile_ingress}`. See Tier defaults below. |
| `params` | Org params by env key (a tier slug, `all` with no tiers, `pr`), then collection and name. |
| `defaults` | The org rung of the cascade, as in the server file. |
| `env_colors` | Env slug to colour. |
| `stacks` | Slug to `repo`, `branch`, `path`, `connector` (a connector name), or `path` alone for a file in the org repo. |
| `domains` | The org's domain resources. See below. |
| `shares` | Network shares: `kind`, `source`, `options`, `user`, `password` (a ref). |
| `moved` | Stack or env renames. |
| `pin`, `ingress`, `exits` | Placement names. An empty `exits:` clears the ladder. |

### Domains

```yaml
domains:
  - host: apps.example.com
    include_env_on_default: false
    acme_email: ops@example.com
```

An entry claims the host for the org. Its tiles get names under it, like `web.shop.apps.example.com`. It writes no DNS by itself. If the host sits in a managed domain the org may use (Managed DNS in the org settings), stackr writes the records for the tiles on the next proxy push. Otherwise point the name at the server yourself. Like any key that holds a list, a host you drop from the list becomes a removal row.

On a managed domain, `tile_ingress` sets the default ingress for new addresses: `direct`, or a name the domain's connection offers. See [Cloudflare](cloudflare.md#tile-ingress).

### Tier defaults

In the panel, open the org's settings, Tiers: each tier has a tile ingress and a placement, and PR envs have a tile ingress row. The Tiers page says so when PR envs stay public while every tier is private. In a file:

```yaml
tiers:
  dev:
  prod:
    locked: true
    tile_ingress: tailscale
    pin: eu-prod
  pr:
    tile_ingress: direct
```

- `tile_ingress` is the ingress the tier's addresses use unless an address names its own. It is `direct`, or the name of an ingress the managed domain's connection offers, such as `proxy` for the Cloudflare proxy or `tailscale`. Left out, there is no tier default.
- `pin` is the placement the tier's envs run on. Only an org owner sets it. See [Placements](placements.md#tier-pins).
- `pr` is not a tier. It has no lock and no pin, only `tile_ingress`, which is the default for the org's PR envs. PR envs still run where their base env runs.
- The file owns the values. A tier or `pr` entry that leaves `tile_ingress` out clears it.

An address picks its ingress in this order:

1. Its own value.
2. Its tier's default, or the `pr` default for a PR env.
3. The managed domain's default.
4. `direct`.

A host has one ingress. If two rows of one host, in different tiers, would get different tier defaults and neither names its own, the change is refused and names the host. Give one row its own ingress first.

A change that would move addresses between public and private shows them in the plan, and needs your confirmation. This covers a tier default, a tier create, delete or rename, and an env rename.

From the CLI:

```bash
stkr tier set prod --tile-ingress tailscale --pin eu-prod --yes
stkr tier set pr --tile-ingress direct
stkr tier set prod --tile-ingress ""
```

An empty value clears it. `stkr tier ls` shows both columns. See [Tailscale](tailscale.md).

## Start in the panel, move to files later

You do not have to write a file first. Build the org in the panel, then adopt files when you want them.

1. In the org settings, open Config as code. Under Export, press Download stackr-org.yml. CLI: `stkr org export -o stackr-org.yml`.
2. Commit the file to a repo and bind it on the same page (Config repository, Save and plan). CLI: `stkr org config-repo --repo <repo>`.
3. Read the plan it makes. A fresh export shows no changes. CLI: `stkr org preview -f stackr-org.yml` does the same for a local file, once a repo is bound.
4. From here the file leads. Edit it, push, read the plan, approve it.

A plan never deletes anything on its own. A removal row applies only when you tick it in the panel, or pass `--remove KEY` to `stkr org approve`. The server file works the same way: Config as code in the admin panel, `stkr server export` and `stkr server preview`.

## stackr-compose.yml

Written by hand or with `stkr stack export [--env ENV]`. An export is a starting point, not something to apply directly: commit it to a repo the org file lists under `stacks:` (or bind the repo with `stkr stack config-repo`), then plan and approve the org file, or push or promote. Top level: `version`, `stack`, `include`, `ladder`, `head`, `params`, `defaults`, `domains`, `volumes`, `base.tiles`, `environments`, `pr_envs`, `shared`, `pin`, `ingress`, `exits`. A tile's keys follow the panel's tile settings (`image` or `build`, `port`, `env`, `volumes`, `domains`, `health`, `limits`, `depends_on`, and so on). A tile's `build` takes `context` (a repo folder) and `dockerfile`. With no `dockerfile:`, stackr uses `Dockerfile` in the context folder, then `Dockerfile` at the repo root; if neither exists the build error names both paths. An explicit `dockerfile:` is always relative to the repo root. `volumes.<name>.backup` sets the volume's backup schedule. Absent leaves the volume's schedules as they are. `none` removes them. A map with `schedule` (a cron expression) and `keep` (how many backups to keep, 0 or absent keeps everything) makes it exactly that one schedule. With the key set, the file owns the volume's schedules, except a point-in-time base schedule, which stays. Backups go to the org's off-box destination when it has one, else to the node. An export writes `backup:` only for a volume with exactly one schedule; with several it leaves the key out and warns. A tile's `entrypoint` overrides the image's entrypoint: a string (split like `command`) or a list (used as is, the compose list form, for example `entrypoint: [/bin/app, --serve]`). It takes no `${{ }}` refs. `volumes.<name>.max_size_mb` is the volume's size cap in MB: absent leaves the cap as it is, `0` removes it. See [Size caps](nodes.md#size-caps).

```yaml
volumes:
  data:
    backup:
      schedule: "0 3 * * *"
      keep: 7
  scratch:
    backup: none
```

### Health checks

A tile can carry a `health` block with an `http` check, an `exec` check, or both. The field names are the same in both.

```yaml
huginn:
  build:
    context: .
    dockerfile: cmd/site/Dockerfile
  port: 8080
  health:
    http:
      path: /api/health
      status: 2xx
      interval: 30
      timeout: 3
      retries: 3
    exec:
      cmd: |
        wget -qO- http://localhost:8080/api/health || exit 1
      interval: 30
      timeout: 3
      retries: 3
      start_period: 10
```

All times are in seconds. Both checks run on service and image tiles.

`health.http` sends a GET to the replica. If it fails, stackr's proxy routes traffic away from that replica until it passes again. It does not hold a deploy.

| Field | Meaning | Default |
|---|---|---|
| `path` | Path to request, starts with `/`. | No check |
| `status` | A code like `200` or a class like `2xx`. | Any 2xx |
| `interval` | Seconds between checks. | 5 |
| `timeout` | Seconds before one check counts as failed. | 3 |
| `retries` | Failures before the replica is pulled. | 1 |

`retries` counts failures since the replica last turned healthy. They are not required to be in a row, so a few stray failures spread over time can still pull a replica for one interval.

`health.exec` runs a command inside the container through the shell. Exit 0 is healthy. A deploy waits for it, and so does `depends_on`.

| Field | Meaning | Default |
|---|---|---|
| `cmd` | The command. A YAML block can span lines. | No check |
| `interval` | Seconds between checks. | 5 when `cmd` is set |
| `timeout` | Seconds before one run counts as failed. | Docker's |
| `retries` | Failures before the container is unhealthy. | Docker's |
| `start_period` | Grace after start, failures do not count. | Docker's |

Timings above 86400 seconds and `retries` above 100 are refused.

A file is refused when:

- an `http` field is set without `http.path`
- an `exec` field is set without `exec.cmd`
- `http.start_period` is set (not supported yet)
- `status` is not a code from 200 to 599 or a class from `1xx` to `5xx`

Leaving `http:` or `exec:` empty (null) means no check, which is how an env override turns a base check off.

The old keys `health_path` and `healthcheck*` are refused. Use `health:`.

## Operated and slice tiles

Under a tile in `base.tiles` or an environment. `engine:` alone makes a tile operated; `provision_from:` with `type: slice` makes a slice.

### Operated tile

| Key | Holds |
|---|---|
| `engine` | The engine, for example `postgres` or `s3`. Required. |
| `major` | Postgres major, 14 to 18. 0 or left out = the newest on create. An existing instance keeps its image: a minor moves with `stkr operated update`, a major with `operated upgrade`. A `major` equal to its own is a no-op. |
| `settings` | Postgres settings, name to value. Left out = the file leaves them as they are. An empty map clears them. |
| `pitr_days` | Days of WAL kept for point-in-time recovery, 0 (off) to 365. Left out = the window is left as it is. Postgres only. |
| `standbys` | Nodes (name or slug) holding a standby, each a string or `{node, sync}`. At most 2. Left out = standbys are left as they are. An empty list removes them. |
| `sync` | Wait for a standby before a commit is confirmed. Left out = left as it is. |
| `sync_required` | Writes wait even when no standby answers. Left out = left as it is. |
| `sync_limit_ms` | Round trip an `auto` standby may have to be waited for, 1 to 10000 (default 10). Left out = left as it is. |
| `preload` | Postgres startup modules after `pg_stat_statements`. Left out = left as it is. See [Postgres extensions](postgres-extensions.md). |
| `extensions` | Extensions the instance's slices may list. Left out = left as it is. |
| `allow` | Who outside the env may cut slices, `org:stack:env:tile` patterns, a trailing `*` for the rest. Must start with the tile's own org: `acme:*` is anyone in `acme`. |
| `env_pairs` | Consumer env name to one of this stack's envs. |

`sync`, `sync_required`, `sync_limit_ms`, `standbys` and `pitr_days` are postgres only. An operated tile takes no `domains`.

A standby's `sync` is `auto`, `always` or `never` (blank = auto).

`standbys` lists the cluster's node set, whatever role each node plays. The tile's own placement node counts as a member too. After a switchover the primary sits on a node from the list and the old primary's node is a standby, so the file stays true without an edit. The file is not "the standbys, minus the primary".

```yaml
base:
  tiles:
    pg:
      engine: postgres
      major: 17
      pitr_days: 7
      settings:
        work_mem: 64MB
      standbys:
        - n2
        - {node: n3, sync: always}
      sync: true
      sync_limit_ms: 10
      allow:
        - acme:shop:*
      env_pairs:
        staging: dev
```

### Slice tile

A database or bucket cut from an operated tile. It runs nothing, so it takes no `image`, `build`, `port`, `env`, `domains`, `volumes`, `entrypoint`, `command`, `schedule` or `trigger`.

| Key | Holds |
|---|---|
| `provision_from` | `<stack>:<env>:<tile>` of the operated tile; refs allowed. Required. |
| `extensions` | Postgres slice only: extensions its database gets, from its instance's list. |
| `default_access` | `read` or `write`. Left out = `write`. |
| `on_remove` | `keep` or `drop` the data when the slice tile goes. Left out = `keep`. A PR env drops either way. |
| `url` | Postgres only: what `url`, `host` and `port` point at, `direct` or `pooled`. Left out = `direct`. |
| `version_days` | Bucket only: days old versions are kept. Left out = 7. `0` = versioning off. |
| `quota_gb` | Bucket only: hard size cap in GB. Left out or `0` = none. |
| `cors_origins` | Bucket only: origins CORS allows. |

```yaml
base:
  tiles:
    pg-db:
      type: slice
      provision_from: shop:dev:pg
      default_access: write
      on_remove: keep
      url: pooled
    files:
      type: slice
      provision_from: shop:dev:s3
      version_days: 14
      quota_gb: 50
      cors_origins: [https://app.example.com]
```

### Consumer side: slice_access

Any tile other than operated and slice may set its access per slice tile of the env. `from` names a slice tile of the env, `access` is `read` or `write`. A tile with no entry uses the slice's `default_access`.

```yaml
    api:
      image: ghcr.io/acme/api:1
      slice_access:
        - {from: pg-db, access: read}
```

## Tile outputs

A tile with a `port` publishes outputs other tiles can read with `${{ tile.<slug>.<output> }}`. Do not hard-code `http://sonarr:8989`.

| Output | Value | Exists when |
| --- | --- | --- |
| `host` | the tile's network alias (its slug) | the tile has a port |
| `port` | the port | the tile has a port |
| `url` | `http://host:port`, or `https://` | the protocol is http or https (not tcp) |
| `public_url` | `https://domain` or `http://domain` | the tile has a domain that is not a redirect |
| `public_domain` | the domain | same as `public_url` |

An output that does not exist fails the plan or deploy, naming the valid ones. A ref may be used in `env`, in `command` and in files marked `:template`. It reaches tiles of the same environment only. Operated tiles publish no outputs of their own: read a slice cut from them, see [What apps read](operated.md#what-apps-read).

```yaml
base:
  tiles:
    sonarr:
      image: lscr.io/linuxserver/sonarr:4
      port: 8989
    prowlarr:
      image: lscr.io/linuxserver/prowlarr:2
      port: 9696
      env:
        SONARR_URL: ${{ tile.sonarr.url }}
```

## Network rules

Three rules limit who reaches a tile and what a tile reaches. Each is a tile or domain key in the stack file, with a panel field and an API field of the same name.

```yaml
base:
  tiles:
    db:
      image: postgres:17
      port: 5432
      published_ports:
        - 5432:5432
      published_allow:
        - 10.0.0.0/8
        - ${{ params.net.office }}
    web:
      image: nginx:1
      port: 80
      domains:
        - host: shop.example.com
          proxy:
            through: proxy
            allow:
              - 203.0.113.0/24
```

- `published_allow` lists who may reach the tile's published ports. One entry per line: an IPv4 address, an IPv4 range, `anyone`, or a `${{ }}` param ref. IPv6 is not accepted. An empty list is refused, so write `anyone` to open the ports. A change rewrites the firewall rules and does not redeploy the tile. A list that is not set keeps today's behaviour.
- `proxy.through` on a domain is `server` (follow the server setting), `direct` or `proxy`. `proxy` serves the site only to requests that came through the trusted proxies. `proxy.allow` lists the visitors let in, in the same form as `published_allow`. Left out, anyone may visit.
- `sites_through` in the server settings (`direct` or `proxy`) is the default for every domain set to `server`. `proxy` needs `trusted_proxies` to be set.
- `internet` on a tile, or in `defaults` at the server, org, stack or env rung, is `open` or `none`. See Internet access below.
- A ref that does not resolve closes the rule (fail closed) and the deploy reports it. A param change reaches the rules without restarting the tile.

### Internet access

```yaml
tiles:
  worker:
    internet: none
    build_internet: none
```

- `internet: none` blocks the internet, outside DNS lookups and public domains through the proxy.
- It keeps siblings in the env and their names, linked envs (cross-node links too) and approved `lan` grants.
- A closed tile gets an address from a closed range. A network holds about 60 closed containers, replicas count.
- There is no allow list yet, so a closed tile cannot reach a chosen outside host.
- The first use in an env made before this release needs `stkr env network-upgrade`. All its tiles restart once. It is refused while a Postgres standby sits on another node.
- Changing the setting redeploys the tiles it moves.
- Builds keep internet unless the tile sets `build_internet: none`.
- `build_internet: none` stops downloads in `RUN` steps. `ADD <url>` is still fetched by the builder, and the buildx builder container is stackr's own and stays open.
- A tile on `network: host` cannot use `none`.

### Direct needs no approval

A domain that says `proxy.through: direct` is served direct, whatever `sites_through` says, in PR envs too. Nobody approves it and a deploy never parks on it. Anyone who may edit the site may set it. `sites_through: proxy` stays as the default for domains set to `server`. It is still refused while `trusted_proxies` is empty, because every site would answer 403. Approvals for internet access and host mounts are unchanged.

### Release note

With `sites_through: proxy` the visitor address in the access logs is now read strictly from the trusted proxies, so it can differ from before. Workers now receive `trusted_proxies` as well.

## What a file cannot say

Members, roles, invites, users and API keys. Host grants. Registry credentials. Raw Caddy config and VIPs. Server connector creation. Orgs and stacks the panel made and no file binds are left out of an export.
