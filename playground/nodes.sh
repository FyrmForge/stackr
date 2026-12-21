#!/usr/bin/env bash
# shellcheck disable=SC2016
# Playground nodes: ctrl, w1, ext as Incus containers. Runs ON the playground VM as root.
#
#   nodes.sh up [--version vX.Y.Z | --local DIR]   create, install stackr on ctrl, join w1 and ext
#   nodes.sh upgrade [--local DIR]                 load the bundle on all nodes, re-run stackr-install on ctrl
#   nodes.sh reset [--fakes] [w1|ext|ctrl]         nodes only; w1 or ext alone; ctrl = everything. --fakes also
#                                                  wipes Namecheap, Cloudflare, GitHub, S3 and share contents
#   nodes.sh clean                                 delete every instance, loop disk and fake data, no up (for baking)
#   nodes.sh trust                                 put Pebble's current issuing root into every container
#   nodes.sh disk add NODE NAME [2G] | rm NODE NAME   an ext4 loop disk, at /mnt/NAME in the node
#   nodes.sh stk ARGS | x NODE CMD... | logs NODE [CONTAINER] [LINES]
#   nodes.sh dns [NAME NODE]                       list the extra DNS names, or point NAME.stackr.test at NODE
#                                                  (ctrl = the default, drops it)
#   nodes.sh hosts                                 /etc/hosts lines for the laptop
#   nodes.sh connector-example                     load /root/connector-example.tar into the connector registry
#                                                  (vm.sh connector-example builds and sends it, then runs this)
#   nodes.sh connector-tailscale                   load /root/connector-tailscale.tar into the connector registry, print the digest ref
#   nodes.sh ts-client                             tailscale in ext (userspace, SOCKS5 on :1055) logged into the playground Headscale
#   nodes.sh ts-curl HOST [CURL ARGS]              https://HOST/ from the laptop (ext) over the tailnet
#   nodes.sh ts-dns HOST                           the tailnet's answer for HOST (empty when none)
#   nodes.sh ts-filter                             who can reach the private listener on ctrl (connector, default bridge, tile network)
#   nodes.sh pr REPO N ACTION HEAD [BASE]          send a pull_request event from the fake GitHub
#   nodes.sh status                                one ok|FAIL line per check; exit 1 on any FAIL
#
# --local DIR holds the output of `make release RELEASE=vX.Y.Z-dev.N`:
# images.tar (docker save of the stackr and stackr-observe images) and
# stackr-install-linux-amd64. Without flags `up` installs the latest release.
# Needs PLAYGROUND_ADMIN_PASSWORD in the environment for the first install.
# Without flags `up`, `upgrade` and `reset` use /root/out when it holds a bundle.
# Safe to rerun: what exists is skipped.
set -euo pipefail

DOMAIN=stackr.test
PANEL=panel.$DOMAIN
ADMIN_EMAIL=admin@test.com
PEBBLE=/var/lib/playground/pebble
# name:bridge:address:gateway
NODES=(ctrl:lan0:10.77.0.10:10.77.0.1 w1:lan0:10.77.0.11:10.77.0.1 ext:wan0:203.0.113.20:203.0.113.1)
REPO=https://github.com/FyrmForge/stackr/releases
DISKS=/var/lib/playground/disks
KEYFILE=/var/lib/playground/recovery.key
DNSCONF=/var/lib/playground/dns.conf
CADIR=/var/lib/stackr/dev-ca
CONNREG=203.0.113.1:5002
VERSION="" LOCAL=""

x() { local n=$1; shift; incus exec "$n" -- "$@"; }
say() { echo "== $*"; }
die() { echo "$*" >&2; exit 1; }

exists() { incus info "$1" >/dev/null 2>&1; }

# The generic part of a node: packages and Docker, nothing node-specific. It is built once into
# a local image named by the hash of this text, so editing it builds a new image. The cleanup keeps
# machine-id and Docker's engine id from being shared between nodes.
BASE='export DEBIAN_FRONTEND=noninteractive
apt-get update -qq && apt-get install -y -qq ca-certificates curl iptables >/dev/null
mkdir -p /usr/local/share/ca-certificates
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
. /etc/os-release
echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $VERSION_CODENAME stable" >/etc/apt/sources.list.d/docker.list
apt-get update -qq && apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin >/dev/null
systemctl stop docker docker.socket
rm -f /var/lib/docker/engine-id
: >/etc/machine-id'

# boot NAME IMAGE BRIDGE IP GATEWAY: a container with its address and working DNS.
boot() {
	local n=$1 img=$2 br=$3 ip=$4 gw=$5
	# a pull from the image server sometimes stalls with no traffic: retry it
	local ok=""
	for _ in 1 2 3; do
		timeout 300 incus init -q "$img" "$n" -p stackr && { ok=1; break; }
		incus delete -f "$n" 2>/dev/null || true
	done
	[[ -n $ok ]] || die "incus init $img failed for $n after 3 tries"
	incus config device add "$n" eth0 nic nictype=bridged parent="$br" name=eth0
	incus start "$n"
	until x "$n" true 2>/dev/null; do sleep 1; done
	x "$n" systemctl is-system-running --wait >/dev/null 2>&1 || true
	x "$n" sh -c "cat >/etc/systemd/network/10-eth0.network" <<NET
[Match]
Name=eth0
[Network]
Address=$ip/24
Gateway=$gw
DNS=$gw
NET
	x "$n" sh -c "systemctl enable --now systemd-networkd; systemctl restart systemd-networkd; rm -f /etc/resolv.conf; echo nameserver $gw >/etc/resolv.conf"
	for _ in $(seq 60); do x "$n" getent hosts deb.debian.org >/dev/null 2>&1 && break; sleep 1; done
	x "$n" getent hosts deb.debian.org >/dev/null 2>&1 || { echo "$n: no network after 60s" >&2; exit 1; }
}

# Sets $BASEIMG to the local image of BASE, building it on a throwaway container if missing.
base_image() {
	local old src
	BASEIMG=stackr-node-$(printf %s "$BASE" | sha256sum | cut -c1-10)
	incus image alias list -f csv | cut -d, -f1 | grep -qx "$BASEIMG" && return
	say "build image $BASEIMG"
	incus delete -f stackr-build 2>/dev/null || true
	# a cached Debian image skips the image server, which can be slow
	src=$(incus image list -f csv -c lfd | awk -F, '/Debian trixie/ && !/stackr-node-/ {print $2; exit}')
	boot stackr-build "${src:-images:debian/13}" lan0 10.77.0.250 10.77.0.1
	x stackr-build bash -euc "$BASE"
	incus stop stackr-build
	for old in $(incus image alias list -f csv | cut -d, -f1 | grep '^stackr-node-'); do incus image delete "$old"; done
	incus publish -q stackr-build --alias "$BASEIMG"
	incus delete stackr-build
}

launch() {
	local n=$1 br=$2 ip=$3 gw=$4
	exists "$n" && return
	say "create $n"
	base_image
	boot "$n" "$BASEIMG" "$br" "$ip" "$gw"
}

# Pebble's issuing root, live; it changes on every Pebble restart.
# Fetches the current issuing root into $1 and keeps it in $ROOTS: certificates
# issued before a Pebble restart still chain to an older root.
ROOTS=$PEBBLE/roots.pem
pebble_root() {
	# Pebble may still be starting (first boot, restart): retry for 30s
	local i
	for i in $(seq 15); do
		curl -fs --cacert $PEBBLE/api-root.pem "https://acme.$DOMAIN:15000/roots/0" -o "$1" && break
		[[ $i -lt 15 ]] || { echo "pebble root: fetch failed for 30s" >&2; return 1; }
		sleep 2
	done
	grep -qF "$(sed -n 2p "$1")" $ROOTS 2>/dev/null || cat "$1" >>$ROOTS
}

# stkr runs inside the panel container, whose own store lacks Pebble's root: give Go the dev-ca dir.
# STK_SERVER=http://172.17.0.1:8080 talks to the panel directly: the way in when the public name goes to a node that cannot serve it.
stk() {
	x ctrl sh -c 'srv=$1; shift; exec docker exec -i ${srv:+-e STACKR_SERVER=$srv} -e SSL_CERT_DIR=/etc/ssl/certs:/var/lib/stackr/dev-ca -e STACKR_CONFIG=/var/lib/stackr/cli.json "$(docker ps -q --filter label=stackr.role=panel | head -n1)" /stackr "$@"' stk "${STK_SERVER:-}" "$@"
}

# One file per root, so older roots keep working. A node that holds the current
# root is left alone; the others restart Docker to read the store.
trust() {
	local tmp sha; tmp=$(mktemp)
	pebble_root "$tmp"
	sha=$(sha256sum "$tmp" | cut -c1-12)
	for e in "${NODES[@]}"; do
		local n=${e%%:*}
		exists "$n" || continue
		# the containers may still be booting when this runs at VM start
		for _ in $(seq 60); do x "$n" true 2>/dev/null && break; sleep 1; done
		x "$n" true 2>/dev/null || { echo "$n is not running, skipped" >&2; continue; }
		# the panel reads the root from dev-ca; the docker restart below restarts it
		if [[ $n == ctrl ]] && ! x ctrl test -f "$CADIR/pebble-root-$sha.crt"; then
			incus file push -q "$tmp" "ctrl$CADIR/pebble-root-$sha.crt" --create-dirs
		fi
		x "$n" test -f "/usr/local/share/ca-certificates/pebble-root-$sha.crt" && continue
		incus file push -q "$tmp" "$n/usr/local/share/ca-certificates/pebble-root-$sha.crt"
		x "$n" update-ca-certificates >/dev/null
		x "$n" sh -c 'command -v docker >/dev/null && systemctl restart docker' || true
		say "$n trusts the Pebble root"
	done
	rm -f "$tmp"
}

# The panel answers over https with a Pebble certificate.
wait_panel() {
	local root; root=$(mktemp)
	pebble_root "$root"
	say "wait for the panel"
	for _ in $(seq 90); do
		if curl -fs --cacert $ROOTS -o /dev/null "https://$PANEL/api/health"; then rm -f "$root"; return; fi
		sleep 2
	done
	rm -f "$root"; echo "panel not healthy at https://$PANEL after 180s" >&2; exit 1
}

docker_in() {
	x "$1" sh -c 'command -v docker' >/dev/null 2>&1 && return
	# a node from an interrupted older run: install what the image would have had
	say "docker on $1"
	x "$1" bash -euc "$BASE"
	x "$1" systemctl start docker
}

# installer puts /usr/local/bin/stackr-install on a container: from DIR, or the release.
installer_in() {
	local n=$1
	if [[ -n $LOCAL ]]; then
		incus file push -q "$LOCAL/stackr-install-linux-amd64" "$n/usr/local/bin/stackr-install" --mode 0755
		x "$n" sh -c 'docker load' <"$LOCAL/images.tar" >/dev/null
		return
	fi
	local base=$REPO/latest/download
	[[ -z $VERSION ]] || base=$REPO/download/$VERSION
	x "$n" bash -euc "
		t=\$(mktemp -d); cd \$t
		curl -fsSL -O $base/stackr-install-linux-amd64 -O $base/SHA256SUMS
		grep ' stackr-install-linux-amd64\$' SHA256SUMS | sha256sum -c - >/dev/null
		install -m 0755 stackr-install-linux-amd64 /usr/local/bin/stackr-install"
}

install_ctrl() {
	# install.json is written before the image pull; a running panel is the proof
	[[ -n $(x ctrl docker ps -q --filter label=stackr.role=panel --filter status=running 2>/dev/null) ]] && return
	[[ -n ${PLAYGROUND_ADMIN_PASSWORD:-} ]] || { echo "set PLAYGROUND_ADMIN_PASSWORD" >&2; exit 1; }
	say "install stackr on ctrl"
	installer_in ctrl
	local ver=()
	[[ -z $VERSION ]] || ver=(--version "${VERSION}")
	# the password goes in on stdin, never on a command line. The recovery key line is
	# filtered into a mode 600 file and never printed.
	(
		umask 077
		printf '%s\n' "$PLAYGROUND_ADMIN_PASSWORD" | x ctrl bash -c '
			read -r STACKR_ADMIN_PASSWORD; export STACKR_ADMIN_PASSWORD
			exec stackr-install --yes --domain "$0" --panel-host "$1" --email "$2" --admin-email "$2" "${@:3}"' \
			$DOMAIN $PANEL $ADMIN_EMAIL "${ver[@]}" 2>&1 | awk -v f=$KEYFILE '/AGE-SECRET-KEY-/ { print > f; next } 1'
	)
	[[ ! -s $KEYFILE ]] || say "recovery key saved in $KEYFILE"
}

# Same answers as the install, no password: the installer's upgrade path moves the panel.
upgrade() {
	src "$@"
	[[ -n $LOCAL ]] || die "upgrade needs a bundle: --local DIR (or /root/out)"
	[[ -f $LOCAL/images.tar ]] || die "$LOCAL/images.tar missing"
	for e in "${NODES[@]}"; do
		local n=${e%%:*}
		exists "$n" || continue
		say "load the bundle on $n"
		installer_in "$n"
	done
	dev_env
	trust
	say "upgrade stackr on ctrl"
	x ctrl stackr-install --yes --domain $DOMAIN --panel-host $PANEL --email $ADMIN_EMAIL
	wait_panel
}

# dev.env and the Pebble API root, put in place before the install so the
# panel and proxy start with them (the installer accepts an existing data dir).
dev_env() {
	incus file push -q $PEBBLE/api-root.pem ctrl/var/lib/stackr/proxy/pebble-api-root.pem --create-dirs
	# the panel trusts the API CA too, for the connector registry
	incus file push -q $PEBBLE/api-root.pem ctrl$CADIR/pebble-api-root.crt --create-dirs
	x ctrl sh -c 'cat >/var/lib/stackr/dev.env' <<ENV
ACME_CA=https://acme.$DOMAIN:14000/dir
ACME_CA_ROOT=pebble-api-root.pem
NAMECHEAP_API=http://203.0.113.1:8080/xml.response
CLOUDFLARE_API=http://203.0.113.1:8081/client/v4
ADDRESS_LOOKUP=http://203.0.113.1:8081/cdn-cgi/trace http://203.0.113.1:8081/ip
ADDRESS_EVERY=20s
GITHUB_URL=https://github.$DOMAIN:8443
GITHUB_CA=/var/lib/stackr/proxy/pebble-api-root.pem
EXTRA_CA_DIR=$CADIR
ENV
	# the panel's own split DNS calls go to the fake Tailscale API, as the connector's do (vm.sh)
	[[ -n ${PLAYGROUND_REAL_TAILNET:-} ]] || x ctrl sh -c 'echo TAILSCALE_API=http://203.0.113.1:8082 >>/var/lib/stackr/dev.env'
	# keep Tailscale offered across upgrades once connector-tailscale pushed it
	[[ -s $TSREF ]] && x ctrl sh -c "echo TAILSCALE_IMAGE=$(cat $TSREF) >>/var/lib/stackr/dev.env"
	return 0
}

# capability tags a node asks for when it joins; they apply to new joins only
tags_of() {
	case $1 in
	w1) echo "--tag builder" ;;
	ext) echo "--tag ingress" ;;
	esac
}

join() {
	local n=$1 cmd
	x "$n" test -f /var/lib/stackr-worker/node.name && return
	say "join $n"
	docker_in "$n"
	installer_in "$n"
	incus file push -q $PEBBLE/api-root.pem "$n/var/lib/stackr-worker/proxy/pebble-api-root.pem" --create-dirs
	# the panel makes the whole `stackr-install join ...` line; the on-box CLI is stkr
	# shellcheck disable=SC2046
	cmd=$(stk node add "$n" $(tags_of "$n") --json | jq -r .command)
	x "$n" sh -c "$cmd --yes" &
	local pid=$!
	# the node shows as pending once its request is in; confirm it
	for _ in $(seq 120); do stk node ls --pending 2>/dev/null | grep -qw "$n" && break; sleep 2; done
	stk node confirm "$n" --yes
	wait "$pid"
}

# src parses [--version vX.Y.Z | --local DIR]; with neither, a bundle in /root/out is used.
src() {
	while [[ $# -gt 0 ]]; do
		case $1 in
		--version) VERSION=$2; shift 2 ;;
		--local) LOCAL=$(realpath "$2"); shift 2 ;;
		*) die "usage: [--version vX.Y.Z | --local DIR]" ;;
		esac
	done
	[[ -n $VERSION || -n $LOCAL || ! -f /root/out/images.tar ]] || LOCAL=/root/out
}

up() {
	src "$@"
	for f in stackr-install-linux-amd64 images.tar; do
		[[ -z $LOCAL || -f $LOCAL/$f ]] || { echo "$LOCAL/$f missing" >&2; exit 1; }
	done
	# the Incus preseed (the stackr profile) may still be applying on a fresh VM
	for _ in $(seq 30); do incus profile show stackr >/dev/null 2>&1 && break; sleep 2; done
	for e in "${NODES[@]}"; do IFS=: read -r n br ip gw <<<"$e"; launch "$n" "$br" "$ip" "$gw"; done
	trust
	for e in "${NODES[@]}"; do docker_in "${e%%:*}"; done
	dev_env
	install_ctrl
	wait_panel
	# DNS connectors write tile records at the node's public IP: the VM's wan0 address
	stk node set ctrl --public-ip 203.0.113.1 >/dev/null
	join w1
	join ext
	say "done; run: $0 hosts"
}

hosts() {
	local ip; ip=$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')
	for h in $PANEL acme.$DOMAIN github.$DOMAIN app.$DOMAIN web.$DOMAIN api.$DOMAIN; do echo "$ip $h"; done
}

# pr REPO N ACTION HEAD [BASE]: the fake GitHub sends a pull_request hook.
pr() {
	[[ $# -ge 4 ]] || { echo "pr REPO N ACTION HEAD [BASE]" >&2; exit 1; }
	curl -fsS --cacert $PEBBLE/api-root.pem -X POST --get \
		--data-urlencode "repo=$1" --data-urlencode "number=$2" --data-urlencode "action=$3" \
		--data-urlencode "head=$4" --data-urlencode "base=${5:-main}" \
		"https://github.$DOMAIN:8443/_dev/pr"
}

# ---- connector example ----

# The two example images (1.0.0, and 1.1.0 which asks for one more permission) into the connector registry.
connector_example() {
	local tar=/root/connector-example.tar t
	[[ -f $tar ]] || die "$tar missing; run on the laptop: playground/vm.sh connector-example"
	command -v podman >/dev/null || die "no podman or registry; enable mocks.connectorRegistry, then vm.sh sync"
	podman load -q -i $tar >/dev/null
	for t in 1.0.0 1.1.0; do
		podman push -q --tls-verify=false $CONNREG/example-connector:$t
		echo "pushed $CONNREG/example-connector:$t"
	done
}

# The dev Tailscale connector into the registry. Prints the digest-pinned ref (also kept in $TSREF).
TSREF=/var/lib/playground/tailscale-image.ref
connector_tailscale() {
	local tar=/root/connector-tailscale.tar d=/tmp/ts-digest
	[[ -f $tar ]] || die "$tar missing; run on the laptop: playground/vm.sh connector-tailscale"
	command -v podman >/dev/null || die "no podman or registry; enable mocks.connectorRegistry, then vm.sh sync"
	podman load -q -i $tar >/dev/null
	podman push -q --tls-verify=false --digestfile $d $CONNREG/stackr-tailscale:dev
	echo "$CONNREG/stackr-tailscale@$(cat $d)" | tee $TSREF
	# offer Install Tailscale in the panel (needs a panel restart to be read)
	x ctrl sh -c "grep -v '^TAILSCALE_IMAGE=' /var/lib/stackr/dev.env >/tmp/dev.env; echo TAILSCALE_IMAGE=$(cat $TSREF) >>/tmp/dev.env; cat /tmp/dev.env >/var/lib/stackr/dev.env" || true
}

# tailscale in ext as the "laptop": userspace networking with a SOCKS5 proxy, a reusable tagged key from the fake API.
# 1.106.5 is the connector's tailscale.com version: a 1.90.9 client reaches the tsnet connector over WireGuard
# only one way (handshake initiations are refused), so keep the two within a few releases.
ts_client() {
	local t key
	x ext sh -c 'test -x /opt/tailscale/tailscale' || x ext sh -c '
		set -e; mkdir -p /opt/tailscale; cd /tmp
		curl -fsSL https://pkgs.tailscale.com/stable/tailscale_1.106.5_amd64.tgz | tar xz
		cp tailscale_*/tailscale tailscale_*/tailscaled /opt/tailscale/'
	x ext sh -c '/opt/tailscale/tailscale --socket=/tmp/ts.sock status >/dev/null 2>&1' && { x ext sh -c '/opt/tailscale/tailscale --socket=/tmp/ts.sock status | head -3'; return; }
	# headscale.stackr.test is signed by the Pebble API CA; tailscaled reads the store once at start
	x ext test -f /usr/local/share/ca-certificates/pebble-api-root.crt || {
		incus file push -q $PEBBLE/api-root.pem ext/usr/local/share/ca-certificates/pebble-api-root.crt
		x ext update-ca-certificates >/dev/null
	}
	t=$(curl -fsS -X POST -d client_id=a -d client_secret=b http://203.0.113.1:8082/api/v2/oauth/token | jq -r .access_token)
	key=$(curl -fsS -X POST -H "Authorization: Bearer $t" http://203.0.113.1:8082/api/v2/tailnet/-/keys \
		-d '{"capabilities":{"devices":{"create":{"reusable":true,"tags":["tag:laptop"]}}},"expirySeconds":86400}' | jq -r .key)
	printf %s "$key" | x ext sh -c 'cat >/tmp/ts.key'
	x ext sh -c '(setsid nohup /opt/tailscale/tailscaled --tun=userspace-networking --socks5-server=localhost:1055 --state=/tmp/ts.state --socket=/tmp/ts.sock >/tmp/tsd.log 2>&1 &) ; sleep 3
		/opt/tailscale/tailscale --socket=/tmp/ts.sock up --login-server=https://headscale.stackr.test --auth-key="$(cat /tmp/ts.key)" --hostname=laptop --accept-dns=true --timeout=60s; rm -f /tmp/ts.key
		/opt/tailscale/tailscale --socket=/tmp/ts.sock status | head -5'
}

# ts-dns NAME: the A record the tailnet's resolver gives the laptop (split DNS to the connector), "" when none.
ts_dns() { x ext /opt/tailscale/tailscale --socket=/tmp/ts.sock dns query "$1" 2>&1 | awk '$4 == "TypeA" {print $5}'; }

# ts-curl HOST [curl args]: https://HOST/ from the laptop over the tailnet. tailscaled's SOCKS5 server resolves
# names through the global resolver only (no split DNS), so the name is resolved with the tailnet's resolver first.
ts_curl() {
	local h=$1 ip
	shift
	ip=$(ts_dns "$h")
	[[ -n $ip ]] || { echo "no tailnet answer for $h" >&2; return 6; }
	x ext curl -sk --max-time 20 --socks5 127.0.0.1:1055 --resolve "$h:443:$ip" "$@" "https://$h/"
}

# ts-filter: who can reach the private listener (the proxy at the connector network's .254, port 8443) on ctrl.
# Needs the Tailscale connector installed on ctrl with a private host. Expected: the connector connects but a
# header-less TLS request is not served; the default bridge and a tile network cannot connect. A container
# attached to the connector's own network can (that network is the trust boundary, the PROXY header is not).
ts_filter() {
	local c net t
	c=$(x ctrl docker ps --format '{{.Names}}' | grep -m1 '^stackr-xconn-') || die "no connector container on ctrl"
	net=$c
	t=$(x ctrl docker inspect stackr-proxy --format "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}") || die "the proxy is not on $net (no private host, or not re-pushed yet)"
	x ctrl sh -s -- "$c" "$t" <<'SH'
c=$1 t=$2
img=$(docker inspect -f '{{.Image}}' "$c")
tile=$(docker network ls --format '{{.Name}}' | grep -m1 '^stackr-ingress-')
echo "connector -> $t:8443"
docker exec "$c" sh -c "nc -z -w3 $t 8443 && echo '  tcp connect: ok' || echo '  tcp connect: FAILED'
  wget -q --no-check-certificate -T4 -O- https://$t:8443/ >/dev/null 2>&1 && echo '  header-less TLS: SERVED (bad)' || echo '  header-less TLS: refused'"
echo "default bridge -> $t:8443"
docker run --rm --network bridge --entrypoint sh "$img" -c "nc -z -w3 $t 8443 && echo '  REACHED (bad)' || echo '  not reachable'"
if [ -n "$tile" ]; then
  echo "tile network $tile -> $t:8443"
  docker run --rm --network "$tile" --entrypoint sh "$img" -c "nc -z -w3 $t 8443 && echo '  REACHED (bad)' || echo '  not reachable'"
fi
SH
}

# ---- disks ----

disk() {
	local op=${1:-} n=${2:-} name=${3:-} size=${4:-2G} img mnt
	[[ -n $n && -n $name ]] || die "disk add NODE NAME [2G] | disk rm NODE NAME"
	# both end up in paths that rm -rf runs on
	[[ $n =~ ^[a-z0-9][a-z0-9-]*$ && $name =~ ^[a-z0-9][a-z0-9-]*$ ]] || die "node and disk names: a-z 0-9 -"
	img=$DISKS/$n-$name.img mnt=$DISKS/$n-$name
	case $op in
	add)
		exists "$n" || die "no node $n"
		[[ ! -e $img ]] || die "disk $name exists on $n"
		mkdir -p "$DISKS" "$mnt"
		truncate -s "${size#size=}" "$img"
		mkfs.ext4 -q -F "$img"
		mountpoint -q "$mnt" || mount -o loop "$img" "$mnt"
		incus config device add "$n" "$name" disk source="$mnt" path="/mnt/$name"
		say "$n has /mnt/$name"
		;;
	rm)
		incus config device remove "$n" "$name" 2>/dev/null || true
		mountpoint -q "$mnt" && umount "$mnt"
		rm -rf "$img" "$mnt"
		;;
	*) die "disk add NODE NAME [2G] | disk rm NODE NAME" ;;
	esac
}

# every disk of one node, with the node
drop_disks() {
	local img
	for img in "$DISKS/$1"-*.img; do
		[[ -f $img ]] || continue
		mountpoint -q "${img%.img}" && umount "${img%.img}"
		rm -rf "$img" "${img%.img}"
	done
}

# ---- reset ----

# What the fakes remember. Credentials, the Pebble CA and the GitHub cert stay.
wipe_fakes() {
	local u units=()
	for u in fake-namecheap fake-cloudflare fake-github podman-rustfs podman-connreg; do
		systemctl cat "$u" >/dev/null 2>&1 && units+=("$u")
	done
	say "wipe the fakes"
	((${#units[@]} == 0)) || systemctl stop "${units[@]}"
	rm -f /var/lib/playground/namecheap/zones.json
	[[ ! -f /var/lib/playground/namecheap/dnsmasq.conf ]] || : >/var/lib/playground/namecheap/dnsmasq.conf
	rm -f /var/lib/playground/cloudflare/zones.json
	[[ ! -f /var/lib/playground/cloudflare/dnsmasq.conf ]] || : >/var/lib/playground/cloudflare/dnsmasq.conf
	[[ ! -f $DNSCONF ]] || : >$DNSCONF
	rm -rf /var/lib/playground/github/state.json /var/lib/playground/github/repos
	[[ ! -d /var/lib/playground/connreg/data ]] || find /var/lib/playground/connreg/data -mindepth 1 -delete
	[[ ! -d /var/lib/playground/rustfs ]] || find /var/lib/playground/rustfs -mindepth 1 -delete
	find /srv/shares -mindepth 2 -delete 2>/dev/null || true
	((${#units[@]} == 0)) || systemctl start "${units[@]}"
	systemctl restart dnsmasq
	if systemctl cat rustfs-bucket >/dev/null 2>&1; then systemctl restart rustfs-bucket; fi
}

# Back to the baked state, without bringing the nodes up again: no instances, loop disks or fake data.
clean() {
	incus list -c n -f csv | xargs -r -n1 incus delete -f
	for e in "${NODES[@]}"; do drop_disks "${e%%:*}"; done
	wipe_fakes
}
reset() {
	local fakes=0 target="" rest=() a
	for a in "$@"; do
		case $a in
		--fakes) fakes=1 ;;
		w1 | ext | ctrl) target=$a ;;
		*) rest+=("$a") ;;
		esac
	done
	src "${rest[@]}"
	((fakes == 0)) || wipe_fakes
	case $target in
	w1 | ext)
		exists ctrl || die "no ctrl; reset ctrl first"
		say "remove $target from the cluster"
		stk node rm "$target" --yes || echo "$target was not removed from the panel" >&2
		incus delete -f "$target" 2>/dev/null || true
		drop_disks "$target"
		for e in "${NODES[@]}"; do
			IFS=: read -r n br ip gw <<<"$e"
			[[ $n != "$target" ]] || launch "$n" "$br" "$ip" "$gw"
		done
		trust
		docker_in "$target"
		join "$target"
		;;
	*)
		for e in "${NODES[@]}"; do incus delete -f "${e%%:*}" 2>/dev/null || true; drop_disks "${e%%:*}"; done
		up "${rest[@]}"
		;;
	esac
}

# ---- status ----

# One line per check; any FAIL makes the exit code 1.
FAILS=0
ok() { echo "ok   $1 $2"; }
fail() { echo "FAIL $1 $2"; FAILS=$((FAILS + 1)); }
# check NAME CMD...: ok when CMD succeeds, its output (one line) is the detail
check() {
	local name=$1 out; shift
	if out=$("$@" 2>&1); then ok "$name" "$(tr '\n' ' ' <<<"$out")"; else fail "$name" "$(tr '\n' ' ' <<<"$out")"; fi
}

status() {
	local u n root sha v keys k img
	for u in dnsmasq incus pebble playground-disks playground-trust fake-namecheap fake-cloudflare fake-github podman-rustfs podman-connreg; do
		case $u in dnsmasq | incus | pebble | playground-*) ;; *) systemctl cat "$u" >/dev/null 2>&1 || continue ;; esac
		check "unit $u" systemctl is-enabled "$u"
	done
	for e in "${NODES[@]}"; do
		n=${e%%:*}
		check "container $n" bash -c '[[ $(incus list "^$0$" -f csv -c s) == RUNNING ]] && echo running' "$n"
	done
	check "dns $PANEL" bash -c '[[ $(dig +short +time=2 +tries=1 @203.0.113.1 "$0") == 203.0.113.1 ]] && echo 203.0.113.1' "$PANEL"
	root=$(mktemp)
	if pebble_root "$root"; then
		sha=$(sha256sum "$root" | cut -c1-12)
		check "panel health" curl -fsS --cacert $ROOTS -o /dev/null -w "https %{http_code}" "https://$PANEL/api/health"
		for e in "${NODES[@]}"; do
			n=${e%%:*}
			check "root $n" bash -c 'incus exec "$0" -- test -f "/usr/local/share/ca-certificates/pebble-root-$1.crt" && echo "$1"' "$n" "$sha"
		done
	else
		fail "pebble root" "cannot fetch https://acme.$DOMAIN:15000/roots/0"
	fi
	rm -f "$root"
	img=$(x ctrl sh -c 'docker inspect -f "{{.Config.Image}}" "$(docker ps -q --filter label=stackr.role=panel | head -n1)"' 2>&1) || img=""
	if [[ -n $img ]]; then ok "panel image" "$img"; else fail "panel image" "no panel container on ctrl"; fi
	check "nodes" stk node ls
	keys=$(x ctrl sh -c 'grep -v "^#" /var/lib/stackr/dev.env | cut -d= -f1' 2>/dev/null | tr '\n' ' ') || keys=""
	v=""
	for k in ACME_CA ACME_CA_ROOT NAMECHEAP_API CLOUDFLARE_API ADDRESS_LOOKUP ADDRESS_EVERY GITHUB_URL GITHUB_CA EXTRA_CA_DIR; do [[ " $keys" == *" $k "* ]] || v+="$k "; done
	if [[ -z $v ]]; then ok "dev.env" "$keys"; else fail "dev.env" "missing: $v"; fi
	if [[ -n ${sha:-} ]]; then check "panel ca" x ctrl bash -c 'test -f "$0/pebble-root-$1.crt" && echo "$1"' "$CADIR" "$sha"; fi
	for img in "$DISKS"/*.img; do
		[[ -f $img ]] || continue
		check "disk $(basename "$img" .img)" mountpoint -q "${img%.img}"
	done
	((FAILS == 0))
}

# ---- dns ----

# dns [NAME NODE]: extra names under stackr.test; the wildcard points at ctrl, so ctrl drops the line.
dns() {
	local name=${1:-} node=${2:-} ip="" e
	[[ -n $name ]] || { cat $DNSCONF; return; }
	[[ $name =~ ^[a-z0-9.-]+\.stackr\.test$ ]] || die "name must be NAME.stackr.test"
	for e in "${NODES[@]}"; do [[ ${e%%:*} != "$node" ]] || { IFS=: read -r _ _ ip _ <<<"$e"; }; done
	[[ -n $ip ]] || die "dns NAME NODE (ctrl|w1|ext)"
	local keep; keep=$(grep -vF "address=/$name/" $DNSCONF || true)
	{ [[ -z $keep ]] || echo "$keep"; [[ $node == ctrl ]] || echo "address=/$name/$ip"; } >$DNSCONF
	systemctl restart dnsmasq
}

# ---- entry points ----

# logs NODE [CONTAINER] [LINES]; with no container, the containers on that node
logs() {
	local n=${1:-} c=${2:-} lines=${3:-100}
	[[ -n $n ]] || die "logs NODE [CONTAINER] [LINES]"
	if [[ -z $c ]]; then x "$n" docker ps -a --format '{{.Names}}\t{{.Status}}'; return; fi
	x "$n" docker logs --tail "$lines" "$c" 2>&1
}

case ${1:-} in
up) shift; up "$@" ;;
upgrade) shift; upgrade "$@" ;;
reset) shift; reset "$@" ;;
clean) clean ;;
trust) trust ;;
connector-example) connector_example ;;
connector-tailscale) connector_tailscale ;;
ts-client) ts_client ;;
ts-curl) shift; ts_curl "$@" ;;
ts-dns) shift; ts_dns "$@" ;;
ts-filter) ts_filter ;;
disk) shift; disk "$@" ;;
dns) shift; dns "$@" ;;
hosts) hosts ;;
pr) shift; pr "$@" ;;
stk) shift; stk "$@" ;;
x) shift; x "$@" ;;
logs) shift; logs "$@" ;;
status) status ;;
*) sed -n '3,23p' "$0"; exit 1 ;;
esac
