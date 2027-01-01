# stackr playground

One NixOS VM runs everything: Incus containers `ctrl`, `w1`, `ext`, plus Pebble
(ACME), DNS for `*.stackr.test`, and optional mocks (S3, NFS/SMB, Namecheap,
fake Cloudflare with an edge, fake GitHub, an image registry for the example connector, Headscale and a fake Tailscale API). The NixOS config is in this folder; `nodes.sh` builds the
stackr cluster inside it.

## 1. Make the VM

Laptop (libvirt, needs Docker with /dev/kvm):

    playground/vm.sh bundle     # builds this checkout into $PLAYGROUND_OUT (default `<checkout>-playground-out` next to the checkout)
    playground/vm.sh create

`bundle` runs `make release` for `v<latest tag, patch+1>-dev.<UTC stamp>` and
leaves `images.tar` (the stackr and stackr-observe images), the installer and a
`VERSION` file in `PLAYGROUND_OUT`. It drops the previous dev image tags.
`create` runs `bundle` when there is none, builds a UEFI qcow2 of the NixOS
config inside Docker (`nixos/nix`, cached in the volume `playground-nix`; free
it with `docker volume rm playground-nix`), adds your `~/.ssh/id_ed25519.pub` to
the VM's authorized keys (the repo copy of `ssh-keys` stays a placeholder),
boots it (6 vCPU, 8 GB, 60 GB, MAC 52:54:00:77:00:01), copies this folder to
`/etc/playground` and the bundle to `/root/out`, and runs `nodes.sh up`. The
admin password is `UNIVERSAL_STACKR_PASSWORD` from `PLAYGROUND_ENV` (default
the repo's `.env`, else the main checkout's), sent over ssh stdin into `/root/.playground.env`
for `up` and `reset` only, and removed afterwards. Staging files live in
`~/.cache/stackr-playground`.

Dev loop: edit stackr, then

    playground/vm.sh bundle
    playground/vm.sh deploy

`deploy` pushes the bundle to `/root/out`, loads the images on all three nodes
and re-runs `stackr-install` on ctrl (its upgrade path; no password). After
editing the NixOS files: `playground/vm.sh sync`.

`vm.sh` takes a lock for everything that changes the VM (`create`, `deploy`,
`sync`, `start`, `stop`, `delete`, and `nodes` with `up`, `upgrade`, `reset`,
`trust`, `disk`, `dns`). A second one exits 75 and prints who holds it.
`bundle`, `ssh`, `status`, `ip`, `console` and the read-only `nodes` commands
(`stk`, `x`, `logs`, `hosts`, `status`, `pr`) stay free. Running `nodes.sh`
directly over `vm.sh ssh` is not covered. Each checkout has its own bundle dir.

For a run of several commands (a QA pass, screenshots), hold the VM:

    playground/vm.sh hold stackr-97 "ui1 screenshots"
    PLAYGROUND_HOLDER=stackr-97 playground/vm.sh deploy
    playground/vm.sh release

While held, other writers exit 75 with the holder and reason; `vm.sh status`
shows it. `release` works for anyone, so check with the holder before taking
over a hold that looks stale.

The install prints a recovery key; it is saved to
`/var/lib/playground/recovery.key` on the VM (mode 600) and never shown.

Proxmox: `PLAYGROUND_TARGET=pve` (default `local`) runs the same commands against
the Proxmox server. Credentials (`PVE_HOST`, `PVE_TOKEN`) come from
`~/.config/proxmox/stackr-agent.env`, or the file in `PLAYGROUND_PVE_ENV`. The
VMs live in pool `ai-playground/stackr` on node `pve`, disks on `nvme-mirror`:
template `playground-template` (id 9000 or 9002, it alternates), rig VMs named by
`PLAYGROUND_VM` on a free id in 9100-9199.

    PLAYGROUND_TARGET=pve playground/vm.sh template   # build the qcow2, upload, make the template
    PLAYGROUND_TARGET=pve playground/vm.sh refresh    # fresh rig VM from the template, then nodes.sh up

`create` is `template` (only when there is none) plus `refresh`. `template`
replaces an existing template. `refresh` deletes the rig VM first, clones it, runs the `sync` step, then `nodes up`, so the
template is only a base NixOS and config changes need no new upload.
`PLAYGROUND_VM=<name>` (default `playground`) gives each agent its own VM on pve too: it is found by name in the pool, and a new one takes a free id in 9100-9199. The template is `playground-template`, whichever id it has.
`bake` turns the synced rig VM into the new template (no upload; nodes, loop disks, fake data and the bundle removed, image cache and Nix store kept), so the next `refresh` skips the downloads. `start stop status ip delete` go through the API,
Node containers start from a local Incus image `stackr-node-<hash>` (packages and Docker), built on the first `up` and rebuilt when that script in `nodes.sh` changes.
`ssh deploy sync nodes` through the VM's address (found by the guest agent);
`console` is not supported, use the Proxmox web console. Locks and holds are per
target.

## 2. Entry points

On the laptop: `vm.sh ssh [cmd]`, `vm.sh nodes <args>` (runs `nodes.sh` on the
VM), `start stop status ip console`, `delete [--yes]`, and on pve `template`, `refresh`. On the VM, `nodes.sh`:

    up [--version vX.Y.Z | --local DIR]   default: the bundle in /root/out
    upgrade [--local DIR]       the installer's upgrade path, from a bundle
    stk ARGS                    the stkr CLI against the panel, as the admin
    x NODE CMD...               run a command in a node
    logs NODE [CONTAINER] [LINES]   a container's log; without CONTAINER, the list
    status                      one ok|FAIL line per check, exit 1 on any FAIL
    dns [NAME NODE]             extra names under stackr.test (see DNS)
    hosts | pr ...              laptop /etc/hosts lines; fake pull_request events

`status` checks the VM units, the three containers, DNS for the panel, panel
health over https with the live Pebble root (no `-k`), that each node holds the
current root (and that the panel's `dev-ca` dir has it), the panel image,
`stk node ls`, the `dev.env` keys and mounted disks.

Plain docker on ctrl against the cluster registry:
`nodes.sh x ctrl env DOCKER_CONFIG=/var/lib/stackr/docker docker ...` (the
panel's spec sets `DOCKER_CONFIG` there; `stk registry login` writes there).

## Upgrade tests

- Releases up to v0.8.30 do not read `dev.env`, so `up --version` of those cannot get certificates here.
- Start from a dev build of any commit from 4be41636 on: `git worktree add ../stackr-old <commit>`, then `../stackr-old/playground/vm.sh bundle`, `vm.sh nodes reset`, then `bundle` + `deploy` from the new checkout. Build the old one first (the version stamp is the build time).
- `up --version` works again from the first release that ships the seams.

New nodes join with tags: `w1` builder, `ext` ingress. Tags apply to new joins
only; an existing node keeps its tags until `reset` of that node.

## 3. Reset

    nodes.sh reset                nodes only: delete the containers (and their disks), up again
    nodes.sh reset w1|ext         one node: stk node rm, delete, relaunch, join
    nodes.sh reset ctrl           everything: same as plain reset
    nodes.sh reset --fakes [NODE] the same, and also wipe fake Namecheap, Cloudflare, GitHub repos and apps, rustfs
                                  data (the bucket is made again) and share contents

Credentials, the Pebble CA and the GitHub cert are kept, and Pebble is not
restarted. `up` skips what exists, so rerunning it is safe.

## 4. Disks

    nodes.sh disk add w1 d1 [2G]      an ext4 loop disk, at /mnt/d1 in w1
    nodes.sh disk rm w1 d1

Images are `/var/lib/playground/disks/<node>-<name>.img`, mounted on the VM at
the same path without `.img`; the unit `playground-disks` mounts them again at
boot. Inside the node it is a separate filesystem (`stat -c %d / /mnt/d1`).

Whole-disk tests (xfs devices) in an Incus container need two workarounds, both
lost when the container restarts: the inContainer check is defeated by binding
`/dev/null` over `/proc/1/environ` and removing `/run/systemd/container`, and
`/dev/disk/by-uuid/<uuid>` must be a hand-made symlink to the device.

## Toggles

Edit `playground/playground.nix` (mocks, ext latency), then:

    playground/vm.sh sync

`dev.env` (`/var/lib/stackr/dev.env` on ctrl; keys `ACME_CA`, `ACME_CA_ROOT`,
`NAMECHEAP_API`, `CLOUDFLARE_API`, `ADDRESS_LOOKUP`, `ADDRESS_EVERY`, `GITHUB_URL`, `GITHUB_CA`, `EXTRA_CA_DIR`) always points GitHub, Namecheap and Cloudflare at the mocks, so a mock that is
off makes its connector unavailable (it does not fall back to the real service).

## Laptop access

    playground/vm.sh nodes hosts

Paste the output into `/etc/hosts` on the laptop. Tiles need one line per name
(or use dnsmasq on the laptop with `address=/stackr.test/<VM ip>`). No route or
libvirt change is needed: the VM has a fixed MAC, so the DHCP lease is stable.

Agents driving a browser (Playwright) skip /etc/hosts with the launch arg
`--host-resolver-rules=MAP *.stackr.test <vm ip>`.

## Browser trust (optional)

Pebble signs the site certificates with a root that changes on every Pebble
restart. To stop browser warnings, import it as an authority:

    curl -k https://acme.stackr.test:15000/roots/0 -o pebble-root.pem

Re-import after a Pebble restart, and run `nodes.sh trust` for the containers.

## GitHub

`playground.mocks.github.enable` runs a fake GitHub at
`https://github.stackr.test:8443` (certificate signed by the Pebble API CA).
Import `/var/lib/playground/pebble/api-root.pem` into the browser as an
authority, and add the `hosts` line for `github.stackr.test`. The GitHub
connector then runs its normal flow against it: create the app, install it
(all repos are visible), pick a repo.

Repos are created on first push, any owner and name:

    git -c http.sslCAInfo=api-root.pem push https://dev:x@github.stackr.test:8443/acme/app.git main

Every push sends a signed `push` hook to the panel. Send a pull request event
with `nodes.sh pr acme/app 1 opened my-branch [base]`
(action: opened, reopened, synchronize, closed).

A GitHub install with zero repos shows "not installed" until the first push.

An existing playground needs `vm.sh sync`, then `vm.sh deploy` (between them
stk has no trust until `nodes trust` or the deploy runs).

## S3

With the S3 mock on, add a backup destination with endpoint
`http://s3.stackr.test:9000`, bucket `stackr-backups` (made at boot), region
`us-east-1`. The credentials are in `/var/lib/playground/rustfs.env` on the VM.
The address is not private to stackr, so no LAN approval is asked.

## Shares

With the shares mock on, add org shares in Storage:

- NFS: source `203.0.113.1:/srv/shares/nfs`, options `nfsvers=4`. Docker mounts
  without a helper, and its default (NFSv3 over UDP) finds no listener on the
  server. A server that only speaks v4 needs `nfsvers=4` the same way.
- SMB: source `//203.0.113.1/playground`, user `stackr`. The password is an org
  param ref: set a secret param to the content of `/var/lib/playground/samba.pass`
  and use `${{ org.params.<collection>.<name> }}`.

A tile mounts them as `share:<slug>:/path`. The first deploy parks until a
server admin approves the stack's host access (Admin, Host access).

## Namecheap

With the Namecheap mock on, add the DNS connector as a server connector (Admin,
Connectors): `stackr.test` is the install's root domain, so an org connector
cannot manage it. Any API user and key work. Records land in
`/var/lib/playground/namecheap/dnsmasq.conf`; check them with
`dig @203.0.113.1 <name>.stackr.test`. `nodes.sh up` sets ctrl's public IP to
203.0.113.1 so tile records have a target.

## Cloudflare

With the Cloudflare mock on, add the Cloudflare connector as a server connector
(Admin, Connectors). Any token works except an empty one and the token `bad`,
which answers 401, so a refused token can be shown. The zones are `cf.test` and `tsdemo.test`
(SSL mode starts at Full (strict)). Records land in
`/var/lib/playground/cloudflare/dnsmasq.conf`; check them with
`dig @203.0.113.1 <name>.cf.test`.

The fake edge listens on `203.0.113.2:443` with a `*.cf.test` certificate from
the Pebble API CA. A proxied record resolves to the edge, any other record to
its own value. The edge passes each request to the node over HTTPS under the
same host name, trusts Pebble's current root (fetched on each new connection,
checks stay on), and appends the visitor's address to `X-Forwarded-For`. The
edge's address is the one `/ips` lists, so stackr trusts it. Test it from a
node or the laptop, not the VM itself (the VM sends its own 443 traffic to
ctrl):

    incus exec ext -- curl -sk https://app.cf.test/

Two switches, plain HTTP on the API address, outside the Cloudflare paths:

    curl -X POST 'http://203.0.113.1:8081/test/ssl?zone=cf.test&mode=flexible'      # off, flexible, full, strict
    curl -X POST 'http://203.0.113.1:8081/test/proxied?name=app.cf.test&proxied=false'

## Address changes

Tests "follow the public address" for ctrl. `dev.env` sends the controller's
lookup to the Cloudflare mock (`/cdn-cgi/trace` and `/ip`) and runs the watch
every 20s. The mock answers ordinary public addresses (stackr refuses
documentation ranges): `185.88.10.1` until changed. Nothing connects to them.
Only ctrl's lookup is redirected; w1 and ext still ask the real services, so
test with ctrl.

ctrl sits on lan0 (`10.77.0.10`), a private address, so once its public IP is
cleared it reads as behind a router and stackr uses the lookup. `up` sets a
fixed public IP (`203.0.113.1`); clear it to switch to Automatic. Needs the
Cloudflare mock on and a Cloudflare connector with a zone (see Cloudflare),
plus a tile on a `cf.test` name.

ext sees ctrl's tunnel come from `203.0.113.1`, which is not what the mock
answers: with ext up the tunnel and the lookup disagree, nothing moves and the
amber "depending on who is asked" problem shows (a test of its own). Stop it
first with `incus stop ext` on the VM.

    playground/vm.sh nodes stk node set ctrl --public-ip '' --yes                 # Automatic
    curl -X POST 'http://203.0.113.1:8081/test/address?ip=185.88.10.1'            # address A
    sleep 40                                                                      # ctrl finds A
    dig +short @203.0.113.1 app.cf.test                                           # A
    curl -X POST 'http://203.0.113.1:8081/test/address?ip=185.88.10.2'            # address B
    sleep 60                                                                      # two passes
    dig +short @203.0.113.1 app.cf.test                                           # B
    curl -X POST 'http://203.0.113.1:8081/test/address?ip=185.88.10.2&second=185.88.10.9'   # the two lookup services disagree: no answer, nothing moves
    curl -X POST 'http://203.0.113.1:8081/test/address?ip='                       # both answer 503: no answer

When the lookup gives no answer (the two services disagree, or both fail) nothing
moves, and the amber "Cannot check the public address." only shows after an hour.

Run the `curl` and `dig` lines on the VM (`vm.sh ssh`). The panel shows the change under the node and under the
Cloudflare connector. Back to Fixed: `vm.sh nodes stk node set ctrl --public-ip 203.0.113.1`.

## Example connector

With the registry mock on, one command from the laptop builds the example connector
twice, copies the images to the VM and pushes them to a registry at
`203.0.113.1:5002` (https, certificate from the Pebble API CA, which the panel
trusts through `dev-ca`):

    playground/vm.sh connector-example

In Add connector, Install a connector, type either of these (no login):

    203.0.113.1:5002/example-connector:1.0.0    asks for addresses.read and nodes.read
    203.0.113.1:5002/example-connector:1.1.0    version 1.1.0, also asks for warnings.write

Install 1.0.0, then give the install screen 1.1.0 as its update to test an update
that asks for more. The images are built from the example's own `manifest.yml`
(`internal/service/internal/connectors/example/`). Run the command again after
changing the example. Registry data is kept on reset and wiped by `reset --fakes`.
An existing playground needs `vm.sh sync`, then `vm.sh deploy` (the panel
trusts the API CA from the next deploy).

## Tailscale

`playground.mocks.tailscale.enable` runs Headscale 0.28 at `https://headscale.stackr.test`
(203.0.113.3, certificate from the Pebble API CA) and a fake Tailscale API at
`http://203.0.113.1:8082` (OAuth token, auth key minting, split DNS, device delete). Keys are real Headscale
pre-auth keys (tags only; the Headscale is patched to let a node ask for the tags its key already has, as Tailscale does); a split DNS write is put into Headscale's config, which is restarted.
Headscale's `extra_records_path` is `/var/lib/playground/tailscale/extra-records.json` and is
read live. The base config sets a global resolver (203.0.113.1) because a userspace client has
no OS resolver to fall back to. Any OAuth client ID and secret work; the secret `nodevices` gets a token without the devices scope (device delete answers 403), and device delete on an id Headscale does not know answers 404. The fake logs each request (method and path, and the domains of a split DNS write, never a token or key): `journalctl -u fake-tailscale`.

Fixtures must not use `stackr.test` (a DNS catch-all answers every name there, so "no public
record" would prove nothing). Both fake zones exist: `cf.test` and `tsdemo.test` (managed
through the Cloudflare connector, see above). Use `app.tsdemo.test` style names.

    playground/vm.sh connector-tailscale    # build the dev connector, push it to the VM registry
    playground/vm.sh nodes ts-client        # tailscale in ext, logged into Headscale: the "laptop"

The connector's source is not in this repo. `connector-tailscale` builds
`connectors/tailscale` from the FyrmForge/stackr-connectors checkout next to this one
(`../stackr-connectors`, or the folder named by `STACKR_CONNECTORS`). It stops with a message if
that folder is missing. The build bakes in the fake API, the Headscale control URL
and the Pebble API CA, and prints the digest-pinned ref (kept in
`/var/lib/playground/tailscale-image.ref`). Install it with that ref, not the word `tailscale`
(or put it in `dev.env` as `TAILSCALE_IMAGE=<ref>`, then Install Tailscale is offered in the panel):

    nodes.sh stk server connectors install "$(cat /var/lib/playground/tailscale-image.ref)" -y

The connection (OAuth client, tag, device name; or Headscale address and a pre-auth key made with
`headscale preauthkeys create --tags tag:stackr`) is a form in Admin, Connectors, Add connector,
"Tailscale installed". There is no CLI for it. The dev image has debug logging on (`docker logs` on the node).

Checks from the laptop (ext):

    nodes.sh ts-dns app.tsdemo.test     # the tailnet resolver's answer (the connector's tailnet address)
    nodes.sh ts-curl app.tsdemo.test    # https://app.tsdemo.test/ over the tailnet; extra args go to curl
    nodes.sh ts-filter                  # who can reach the private listener on ctrl

`ts-curl` resolves with the tailnet's resolver first: tailscaled's SOCKS5 server resolves names
through the global resolver only, so `--socks5-hostname` misses split DNS. The ext client is
tailscale 1.106.5, the connector's `tailscale.com` version: a 1.90.9 client cannot reach the
connector over WireGuard (the connector's handshake is the hybrid one).

Public side of a private name: `dig +short @203.0.113.1 app.tsdemo.test` (no answer) and
`curl -sk --resolve app.tsdemo.test:443:203.0.113.1 https://app.tsdemo.test/` from ext (404, the same as an unknown name; the access log says `blocked_by: private`).

Headscale mode: the records file the panel shows goes into `extra-records.json`, then
`stkr server connectors tailscale-applied <hash>`. Headscale nodes: on the VM,
`headscale -c /var/lib/playground/tailscale/config.json nodes list`.

Default ingress: ext is the only worker a default ingress can move to (w1 has no public path in
the playground). The panel host on a worker ingress is not served (the proxy there cannot dial
`stackr:8080`), so point the CLI at the panel directly while it is there:
`STK_SERVER=http://172.17.0.1:8080 /etc/playground/nodes.sh stk ...` on the VM, and
`nodes.sh dns panel.stackr.test ctrl` to keep the name on ctrl.

## DNS

`nodes.sh dns app.stackr.test ext` points one name at a node (list: `nodes.sh dns`;
back to the default: `nodes.sh dns app.stackr.test ctrl`). The names live in
`/var/lib/playground/dns.conf`, kept on reset and wiped by `reset --fakes`. A name
moved to ext is reached from the laptop on ports 20080/20443.

## Notes

- `ext.latencyMs` is added one way, on wan0 egress (traffic leaving the VM
  toward ext), so a round trip costs it once.
