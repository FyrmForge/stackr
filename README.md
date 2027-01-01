# stackr

A Go web application built with the [HAMR framework](https://github.com/FyrmForge/hamr).

## Using stackr

Step-by-step guides, in the order you need them:

1. [Install a panel](docs/guide/install.md), first login and onboarding
2. [Nodes](docs/guide/nodes.md): add a worker, pin envs, ingress and egress, rejoin, break glass
3. [Upgrade](docs/guide/upgrade.md): the panel and every worker
4. [Backups](docs/guide/backups.md), including Back up node
5. [Remove a node](docs/guide/remove.md) and `stackr-install uninstall`
6. [Domains and DNS](docs/guide/domains.md): Namecheap and Cloudflare, managed domains, records that follow ingress
7. [Cloudflare](docs/guide/cloudflare.md): token, tile ingress and the Cloudflare proxy
8. [Operated databases](docs/guide/operated.md): postgres and s3 tiles, slices, start from a dump
9. [Troubleshooting](docs/guide/troubleshooting.md): what to check when something is off
10. [Write a connector](docs/guide/connector-authors.md): the manifest, the wire, the stackr API, how to try it
11. [Install a connector](docs/guide/connector-installs.md): the review, permissions, where it runs, update and remove
12. [Write an operator file](docs/guide/operator-authors.md): the file, the actions, exit codes, slots and outputs, how to test it
13. [Operators](docs/guide/operators.md): import, share, update, remove, slices and backups, Valkey

## System requirements

What a box needs to run stackr, as a controller (`stackr-install`) or a
worker (`stackr-install join`). The installer checks all of it up front and
names whatever is missing.

- **Linux, run as root.**
- **Docker Engine 26.0 or newer**, with its default iptables firewall
  backend (not `firewall-backend: nftables`). 26.0 is the first whose volume
  mounts take a subpath, which config files use. When Docker is missing
  the installer offers Docker's install script (get.docker.com, needs curl);
  `--yes` runs it without asking. An installed Docker is never upgraded.
- **iptables 1.8 or newer.** A controller needs the nf_tables variant
  (`iptables-nft`): the panel image writes nf_tables rules, which Docker's
  chains only see in the same backend. A worker uses the host's own.
- **WireGuard in the kernel:** Linux 5.6 or newer, or the `wireguard`
  module. A single controller runs without it and warns; a worker refuses.
  In a Proxmox container (LXC) load it on the host and make it permanent, see
  [Nodes](docs/guide/nodes.md#proxmox-container-lxc).
- **Worker only:** systemd (the worker is a systemd service), iproute2's
  `ip` and curl (the join line uses it).
- **Free ports**, checked on a first install:
  - UDP 51871, the mesh's WireGuard (`--wg-port` to pick another; stackr's
    interface is `stackr0`, so a VPN on `wg0`/51820 is left alone).
  - Controller: TCP 80 and 443 (`--http-port`, `--https-port`).
  - Worker: TCP 7443 (worker API, tunnel only), TCP 7444 (liveness, public).
    An ingress worker also needs TCP 80 and 443; tagging it ingress refuses
    while something else holds them.
  - Exit links use UDP 52000 to 52255 and a relay node UDP 52300 and up,
    one port per pair, only while one is set up.
- **Address ranges stackr reserves.** A box whose networks overlap them
  cannot install or join:
  - 10.207.255.0/24, the mesh's tunnel addresses
  - 10.208.0.0/12, the cluster's network pool (every env, shared and ingress network is a /24 of it)
  - 10.251.0.0/22, the exit links

## Prerequisites

- Go 1.27.1+
- [hamr](https://github.com/FyrmForge/hamr) CLI

## Quick Start

```bash
# Install dev tools (templ)
make install

# Run the dev server (builds, live reload)
hamr dev
```

The server starts at [http://localhost:3000](http://localhost:3000) (proxied from `:8080`). If those ports are busy on your machine, hamr walks +1 (3001/8081 etc.) and prints the actual URL in its startup banner.

## CLI

Needs Go. Install the latest, or pin a release:

```bash
go install github.com/FyrmForge/stackr/cmd/stkr@latest
go install github.com/FyrmForge/stackr/cmd/stkr@vX.Y.Z
```

From a checkout, `make installcli` installs the current commit; it does not carry a release version. The CLI does not update itself: when the server runs another version, it prints one line to stderr with the `go install` command that matches the server.

## Development

```bash
hamr dev            # Run dev server (live reload)
make build          # Build the panel to bin/stackrd
make installcli     # Install the stackr CLI
make installer      # Build bin/stackr-install
make test           # Run tests
make lint           # Run golangci-lint
make templint       # Lint .templ files
make db-sh          # Open sqlite3 shell to local dev DB
```

> **Note:** Migrations run automatically when the server starts.

## Project Structure

```
cmd/stackrd/             Panel (web UI + API); also `stackrd proxy` and `stackrd worker`
cmd/stkr/                CLI
cmd/stackr-install/      Installer
internal/
  api/                   REST API, OpenAPI spec
  db/                    Database + migrations
  service/               The orchestrator: flows, leaves, store
  web/                   HTTP handlers + components
ui/                      Static assets, CSS source, npm config, dist/
docs/                    Documentation
```

## Stack

- **Go** 1.27.1 + Echo v5
- **Templ** + HTMX
- **SQLite**
- **HAMR Framework** — server, middleware, validation, responses

## License

stackr is licensed under the [Business Source License 1.1](LICENSE).
Personal, educational and non-commercial use is free, and so is evaluating it.
Production use by a company needs a commercial license.
Each version becomes Apache-2.0 four years after it is published.

stackr is early. Future versions may change their license terms, and features
that are free today may become part of a paid tier. A version you already have
keeps the license it was published with.
