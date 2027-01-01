#!/usr/bin/env bash
# Laptop side: the playground VM in libvirt (default) or on Proxmox (PLAYGROUND_TARGET=pve).
#
#   playground/vm.sh bundle                build this checkout into $PLAYGROUND_OUT (vX.Y.Z-dev.<stamp>)
#   playground/vm.sh create                build the NixOS image in Docker, boot it, run nodes.sh up
#   playground/vm.sh deploy                push the bundle and upgrade the running cluster to it
#   playground/vm.sh sync                  push playground/ to the VM and nixos-rebuild switch
#   playground/vm.sh connector-example     build the example connector images (1.0.0, 1.1.0), put them in the VM's registry
#   playground/vm.sh connector-tailscale  build the dev Tailscale connector from ../stackr-connectors (fake API, playground Headscale, Pebble CA baked in), put it in the VM's registry
#   playground/vm.sh nodes [args]          run nodes.sh on the VM (default: up --local /root/out)
#   playground/vm.sh ssh [cmd]             a shell (or one command) on the VM
#   playground/vm.sh start | stop          boot it, or shut it down cleanly
#   playground/vm.sh status | ip           state, and its address on the default network
#   playground/vm.sh console               serial console (leave with Ctrl+]; local only)
#   playground/vm.sh template              pve only: build the image, upload it, make a template (shared by every VM name)
#   playground/vm.sh refresh               pve only: delete the rig VM, clone it fresh, sync, run nodes.sh up
#   playground/vm.sh bake                  pve only: turn the synced rig VM into the new template (no upload; refresh gets fast)
#   playground/vm.sh delete --yes          remove the VM and its disk
#   playground/vm.sh hold WHO [why] | release   keep the VM for a whole run; others get exit 75
#
# On pve, create = template (if there is none) + refresh. The other commands work through the VM's address.
# Commands that change the VM (create template refresh deploy sync start stop delete connector-example connector-tailscale, nodes up|upgrade|reset|trust|disk|dns)
# take a lock; a second one exits 75 and prints the holder. bundle, ssh, status and the read-only nodes stay free.
# Env: PLAYGROUND_OUT (bundle dir, default <checkout>-playground-out next to the checkout),
# PLAYGROUND_ENV (.env holding UNIVERSAL_STACKR_PASSWORD, default the repo's .env, else the main checkout's),
# PLAYGROUND_KEY (public key), PLAYGROUND_HOLDER (the WHO of your hold; lets your own commands through),
# PLAYGROUND_TARGET (local|pve, default local), pve only: PLAYGROUND_PVE_ENV (file with PVE_HOST and PVE_TOKEN,
# default ~/.config/proxmox/stackr-agent.env), the template alternates between ids 9000 and 9002.
# PLAYGROUND_VM (default playground) names the VM: on pve it is found by that name in the pool, new ones get a free id in 9100-9199.
# PLAYGROUND_IP, when set, is the VM address to ssh to; no Proxmox lookup (e.g. its tailnet IP).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NAME="${PLAYGROUND_VM:-playground}"
KEY="${PLAYGROUND_KEY:-$HOME/.ssh/id_ed25519.pub}"
ROOT="$(dirname "$HERE")"
OUT="${PLAYGROUND_OUT:-$(dirname "$ROOT")/$(basename "$ROOT")-playground-out}"
ENVFILE="${PLAYGROUND_ENV:-$ROOT/.env}"
[[ -f $ENVFILE || -n ${PLAYGROUND_ENV:-} ]] || ENVFILE="$(dirname "$(git -C "$ROOT" rev-parse --path-format=absolute --git-common-dir)")/.env"
export LIBVIRT_DEFAULT_URI="${LIBVIRT_DEFAULT_URI:-qemu:///system}"
SSH=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5)

TARGET="${PLAYGROUND_TARGET:-local}"
case $TARGET in local | pve) ;; *) echo "PLAYGROUND_TARGET must be local or pve" >&2; exit 1 ;; esac
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/stackr-playground"
KEYN="$NAME"
[[ $TARGET == local ]] || KEYN="$NAME-$TARGET"
HOLD="$CACHE/$KEYN.hold"

# Proxmox: node pve, pool ai-playground/stackr, disks on nvme-mirror, uploads through local.
if [[ $TARGET == pve ]]; then
	# shellcheck disable=SC1090
	. "${PLAYGROUND_PVE_ENV:-$HOME/.config/proxmox/stackr-agent.env}"
	TID=9000
	Q=/nodes/pve/qemu
fi
# api METHOD PATH [curl args]; the token goes through a config fd, never argv.
api() {
	local m=$1 p=$2 r
	shift 2
	r="$(curl -sS -w '\n%{http_code}' -X "$m" -K <(printf 'header = "Authorization: PVEAPIToken=%s"\n' "$PVE_TOKEN") "$@" "https://$PVE_HOST/api2/json$p")" || return 1
	[[ ${r##*$'\n'} == 2* ]] || { echo "proxmox $m $p: ${r//$'\n'/ }" >&2; return 1; }
	echo "${r%$'\n'*}"
}
# Wait for the UPID in $1 (an api reply) to stop; fail unless it ended OK.
task() {
	local u s
	u="$(jq -r .data <<<"$1")"
	for _ in $(seq 900); do
		s="$(api GET "/nodes/pve/tasks/$u/status" | jq -r '.data | .status + " " + (.exitstatus // "")')"
		case $s in
		"stopped OK") return 0 ;;
		stopped*) echo "proxmox task failed: $s" >&2; return 1 ;;
		esac
		sleep 2
	done
	echo "proxmox task timed out" >&2
	return 1
}
# Live VM list (not /cluster/resources, which lags): only the pool's VMs are visible to the token.
vms() { api GET "$Q"; }
# 0 = exists, 1 = absent, 2 = the API call failed
pve_has() {
	local r
	[[ -n $1 ]] || return 1
	r="$(vms)" || return 2
	jq -e --argjson i "$1" '.data[] | select(.vmid == $i)' <<<"$r" >/dev/null || return 1
}
pve_rm() {
	local rc=0
	pve_has "$1" || rc=$?
	[[ $rc -ne 1 ]] || return 0
	[[ $rc -eq 0 ]] || { echo "cannot look up VM $1" >&2; return 1; }
	api POST "$Q/$1/status/stop" >/dev/null 2>&1 || true
	for _ in $(seq 60); do [[ $(api GET "$Q/$1/status/current" | jq -r .data.status) == stopped ]] && break; sleep 1; done
	task "$(api DELETE "$Q/$1?purge=1&destroy-unreferenced-disks=1")"
}
# The template is found by name, so it can move between ids ($TID and $TID+2) when baked.
tpl() { vms | jq -r '[.data[] | select(.template == 1 and .name == "playground-template") | .vmid][0] // empty'; }
# The rig VM is found by name among the qemu VMs in 9100-9199; empty when there is none. Set again after a clone.
pve_find() { vms | jq -r --arg n "$NAME" '[.data[] | select((.template // 0) != 1 and .vmid >= 9100 and .vmid <= 9199 and .name == $n) | .vmid][0] // empty'; }
if [[ $TARGET == pve && -z ${PLAYGROUND_IP:-} ]]; then VMID="$(pve_find)"; fi
# The template is shared by every VM name: take this for anything that replaces or reads it.
tlock() {
	mkdir -p "$CACHE"
	exec 8>>"$CACHE/pve-template.lock"
	flock -n 8 || { echo "waiting for the template lock" >&2; flock 8; }
}
tunlock() { flock -u 8; }
need() { [[ -n $VMID ]] || { echo "no VM $NAME on pve; run: $0 refresh" >&2; exit 1; }; }
# Full clone of template $1 as $NAME on the first free id in 9100-9199; sets VMID.
pve_clone() {
	local i t used
	used="$(vms | jq -r '.data[].vmid')"
	for i in $(seq 9100 9199); do
		grep -qx "$i" <<<"$used" && continue
		if t="$(api POST "$Q/$1/clone" --data-urlencode "newid=$i" --data-urlencode "name=$NAME" --data-urlencode pool=ai-playground/stackr \
			--data-urlencode full=1 --data-urlencode storage=nvme-mirror 2>&1)"; then
			VMID=$i
			task "$t"
			return
		fi
		[[ $t == *403 || $t == *"already exists"* ]] || { echo "$t" >&2; exit 1; }
	done
	echo "no free id in 9100-9199" >&2
	exit 1
}
pve_status() { pve_has "$VMID" && api GET "$Q/$VMID/status/current" | jq -r .data.status || echo absent; }

ip() {
	# PLAYGROUND_IP skips the lookup, e.g. a tailnet address when the Proxmox API is out of reach
	[[ -n ${PLAYGROUND_IP:-} ]] && { echo "$PLAYGROUND_IP"; return 0; }
	if [[ $TARGET == pve ]]; then
		local mac
		mac="$(api GET "$Q/$VMID/config" 2>/dev/null | jq -r '.data.net0' | grep -oiE '([0-9a-f]{2}:){5}[0-9a-f]{2}' || true)"
		[[ -n $mac ]] || return 0
		api GET "$Q/$VMID/agent/network-get-interfaces" 2>/dev/null | jq -r --arg m "$mac" '
			.data.result[]? | select(.["hardware-address"] | ascii_downcase == ($m | ascii_downcase))
			| .["ip-addresses"][]? | select(.["ip-address-type"] == "ipv4") | .["ip-address"]' | head -1 || true
		return 0
	fi
	# the lease with the latest expiry: a recreated VM keeps its MAC but leaves older leases behind
	local mac
	mac="$(virsh domiflist "$NAME" 2>/dev/null | awk '/network/ {print $5; exit}')"
	[[ -n $mac ]] || return 0
	virsh net-dhcp-leases default --mac "$mac" 2>/dev/null | awk '/ipv4/ {split($5, a, "/"); print $1, $2, a[1]}' | sort | tail -n1 | cut -d' ' -f3
}
# shellcheck disable=SC2029
vssh() { ssh "${SSH[@]}" "root@$(ip)" "$@"; }

# One writer at a time per VM: the flock on fd 9 lives as long as this process.
lock() {
	[[ -z ${LOCKED:-} ]] || return 0
	LOCKED=1
	mkdir -p "$CACHE"
	exec 9>>"$CACHE/$KEYN.lock"
	if [[ -s $HOLD && $(cut -d' ' -f1 "$HOLD") != "${PLAYGROUND_HOLDER:-}" ]]; then
		echo "playground held: $(cat "$HOLD")" >&2
		exit 75
	fi
	if ! flock -n 9; then
		echo "playground busy: $(cat "$CACHE/$KEYN.lock")" >&2
		exit 75
	fi
	echo "pid $$ $ROOT $0 $* $(date '+%F %T')" >"$CACHE/$KEYN.lock"
}

# playground/ with the laptop key appended to ssh-keys; the repo copy stays a placeholder.
stage() {
	[[ -z ${STAGE:-} ]] || return 0
	[[ -f $KEY ]] || { echo "no public key at $KEY" >&2; exit 1; }
	mkdir -p "$CACHE"
	STAGE="$(mktemp -d "$CACHE/stage.XXXXXX")"
	trap 'rm -rf "$STAGE"' EXIT
	cp -r "$HERE" "$STAGE/playground"
	cat "$KEY" >>"$STAGE/playground/ssh-keys"
}

push_config() {
	vssh 'rm -rf /etc/playground && mkdir -p /etc/playground'
	tar -C "$STAGE/playground" -c . | vssh 'tar -x -C /etc/playground'
}

wait_ssh() {
	echo "waiting for ssh"
	for _ in $(seq 180); do
		[[ -n $(ip) ]] && vssh true 2>/dev/null && return
		sleep 2
	done
	echo "no ssh after 6 minutes; try: $0 console" >&2
	exit 1
}

# The NixOS qcow2 for this checkout, built in Docker; sets $img.
build_image() {
	command -v docker >/dev/null || { echo "docker is required" >&2; exit 1; }
	stage
	img="$STAGE/nixos.qcow2"
	# /nix lives in a named volume, so rebuilds are cached.
	docker run --rm --device /dev/kvm -v playground-nix:/nix -v "$STAGE/playground:/src:ro" -v "$STAGE:/out" \
		nixos/nix sh -euc '
			nix --extra-experimental-features "nix-command flakes" build --no-link --print-out-paths \
				/src#nixosConfigurations.playground.config.system.build.images.qemu-efi >/out/path
			cp -L "$(cat /out/path)"/*.qcow2 /out/nixos.qcow2
			chown '"$(id -u):$(id -g)"' /out/nixos.qcow2'
}

switch() { vssh 'nixos-rebuild switch --flake /etc/playground#playground'; }

# Boot is done: ssh, config (and with an argument, the sync step), bundle, cluster.
provision() {
	wait_ssh
	push_config
	[[ -z ${1:-} ]] || switch
	push_bundle
	nodes up
	echo "VM $NAME at $(ip); run: $0 nodes hosts"
}

pve_only() { [[ $TARGET == pve ]] || { echo "$1 is for PLAYGROUND_TARGET=pve" >&2; exit 1; }; }

# Upload the image, make a template from it on the id the current one does not use, then drop the old one.
pve_template() {
	local f t cur new t0
	tlock
	build_image
	f="$NAME.qcow2"
	# the token may not delete uploads, so a stale same-size file is also ruled out by its ctime
	api DELETE "/nodes/pve/storage/local/content/local:import/$f" >/dev/null 2>&1 || true
	t0=$(date +%s)
	# A 4 GB upload through the proxy can end in an error reply after the file landed: trust the listing, not the reply.
	t="$(api POST /nodes/pve/storage/local/upload -F content=import -F "filename=@$img;filename=$f" 2>&1)" || true
	[[ $t != *UPID* ]] || task "$t" || true
	api GET "/nodes/pve/storage/local/content?content=import" | jq -e --arg v "local:import/$f" --argjson n "$(stat -c %s "$img")" --argjson t "$((t0 - 120))" \
		'.data[] | select(.volid == $v and .size == $n and .ctime >= $t)' >/dev/null || { echo "upload failed: $t" >&2; exit 1; }
	cur="$(tpl)"
	new=$TID
	[[ $cur != "$TID" ]] || new=$((TID + 2))
	pve_rm "$new"
	t="$(api POST "$Q" --data-urlencode "vmid=$new" --data-urlencode name=playground-template --data-urlencode pool=ai-playground/stackr \
		--data-urlencode cores=6 --data-urlencode memory=8192 --data-urlencode cpu=host --data-urlencode bios=ovmf --data-urlencode machine=q35 \
		--data-urlencode "efidisk0=nvme-mirror:1,efitype=4m,pre-enrolled-keys=0" --data-urlencode scsihw=virtio-scsi-single \
		--data-urlencode "scsi0=nvme-mirror:0,import-from=local:import/$f" --data-urlencode "net0=virtio,bridge=vmbr0" \
		--data-urlencode agent=1 --data-urlencode serial0=socket --data-urlencode boot=order=scsi0 --data-urlencode ostype=l26)"
	task "$t" || exit 1
	api DELETE "/nodes/pve/storage/local/content/local:import/$f" >/dev/null 2>&1 || echo "could not delete the upload local:import/$f; remove it by hand" >&2
	task "$(api PUT "$Q/$new/resize" --data-urlencode disk=scsi0 --data-urlencode size=60G)"
	task "$(api POST "$Q/$new/template")"
	[[ -z $cur ]] || pve_rm "$cur"
	echo "template $new ready"
}

# A fresh rig VM from the template.
pve_refresh() {
	local t
	[[ -f $OUT/images.tar && -f $OUT/stackr-install-linux-amd64 ]] || bundle
	stage
	pve_rm "$VMID"
	tlock
	t="$(tpl)"
	[[ -n $t ]] || { echo "no template; run: $0 template" >&2; exit 1; }
	pve_clone "$t"
	tunlock
	task "$(api POST "$Q/$VMID/status/start")"
	provision sync
}

# The synced rig VM becomes the new template, with no upload: the nodes' instances go, Incus's
# image cache and the Nix store stay. It lands on the other id, and the old template goes last.
pve_bake() {
	local cur new
	need
	tlock
	cur="$(tpl)"
	new=$TID
	[[ $cur != "$TID" ]] || new=$((TID + 2))
	pve_rm "$new"
	# rig state goes (nodes, loop disks, fake services' data, the bundle); an empty machine-id gives every clone its own DHCP lease
	vssh 'set -e; /etc/playground/nodes.sh clean; rm -rf /root/out /root/.playground.env; : >/etc/machine-id'
	task "$(api POST "$Q/$VMID/status/shutdown" --data-urlencode timeout=60)"
	task "$(api POST "$Q/$VMID/clone" --data-urlencode "newid=$new" --data-urlencode name=playground-template --data-urlencode pool=ai-playground/stackr \
		--data-urlencode full=1 --data-urlencode storage=nvme-mirror)"
	task "$(api POST "$Q/$new/template")"
	[[ -z $cur ]] || pve_rm "$cur"
	echo "template $new baked from $VMID"
}

# Highest release tag with its patch plus one, and a UTC stamp: unreleased builds are always -dev.N.
bundle() {
	local last ver old
	last="$(git -C "$ROOT" tag --sort=-v:refname | grep -m1 -E '^v[0-9]+\.[0-9]+\.[0-9]+$')"
	ver="v${last#v}"
	ver="${ver%.*}.$((${ver##*.} + 1))-dev.$(date -u +%y%m%d%H%M)"
	mkdir -p "$OUT"
	nice -n 10 make -C "$ROOT" release RELEASE="$ver"
	docker save "ghcr.io/fyrmforge/stackr:${ver#v}" "ghcr.io/fyrmforge/stackr-observe:${ver#v}" -o "$OUT/images.tar"
	cp "$ROOT/bin/stackr-install-linux-amd64" "$OUT/"
	# the previous dev images are in the new tar's place; drop their tags
	old="$(cat "$OUT/VERSION" 2>/dev/null || true)"
	if [[ -n $old && $old != "$ver" ]]; then
		docker rmi "ghcr.io/fyrmforge/stackr:${old#v}" "ghcr.io/fyrmforge/stackr-observe:${old#v}" >/dev/null 2>&1 || true
	fi
	echo "$ver" >"$OUT/VERSION"
	echo "bundle $ver in $OUT"
}

# The example connector twice. 1.0.0 asks for two permissions (warnings.write cut from the example's
# manifest); 1.1.0 is the whole manifest with a higher version, so an update asks for one more.
connector_example() {
	local dir=internal/service/internal/connectors/example reg=203.0.113.1:5002 m1 m2
	m1="$(sed '/- name: warnings.write/,+1d' "$ROOT/$dir/manifest.yml")"
	m2="$(sed 's/^version: 1.0.0$/version: 1.1.0/' "$ROOT/$dir/manifest.yml")"
	grep -q warnings.write <<<"$m1" && { echo "manifest.yml changed: fix connector_example in $0" >&2; exit 1; }
	grep -q '^version: 1.1.0$' <<<"$m2" || { echo "manifest.yml changed: fix connector_example in $0" >&2; exit 1; }
	docker build -q -f "$ROOT/$dir/Dockerfile" --build-arg "MANIFEST=$m1" -t "$reg/example-connector:1.0.0" "$ROOT"
	docker build -q -f "$ROOT/$dir/Dockerfile" --build-arg "MANIFEST=$m2" -t "$reg/example-connector:1.1.0" "$ROOT"
	mkdir -p "$OUT"
	docker save "$reg/example-connector:1.0.0" "$reg/example-connector:1.1.0" -o "$OUT/connector-example.tar"
	docker rmi "$reg/example-connector:1.0.0" "$reg/example-connector:1.1.0" >/dev/null
	wait_ssh
	vssh 'cat >/root/connector-example.tar' <"$OUT/connector-example.tar"
	nodes connector-example
}

# The Tailscale connector from the FyrmForge/stackr-connectors checkout (STACKR_CONNECTORS, default ../stackr-connectors)
# on top of the release Dockerfile: the fake Tailscale API, the playground Headscale as control server, and the Pebble
# API CA (headscale.stackr.test is signed by it). The label with the manifest comes from the base image.
# nodes.sh connector-tailscale pushes it and prints the digest ref.
connector_tailscale() {
	local src="${STACKR_CONNECTORS:-$ROOT/../stackr-connectors}/connectors/tailscale" tag=203.0.113.1:5002/stackr-tailscale:dev ctx
	[[ -f $src/manifest.yml ]] || { echo "no connector at $src: clone FyrmForge/stackr-connectors next to this checkout, or set STACKR_CONNECTORS" >&2; exit 1; }
	mkdir -p "$CACHE"
	ctx="$(mktemp -d "$CACHE/ctx.XXXXXX")"
	cp -r "$src" "$ctx/src"
	# debug logs: tsnet's own output goes through the connector's logger at debug level
	sed -i 's/slog.NewTextHandler(os.Stderr, nil)/slog.NewTextHandler(os.Stderr, \&slog.HandlerOptions{Level: slog.LevelDebug})/' "$ctx/src/main.go"
	grep -q LevelDebug "$ctx/src/main.go" || { echo "main.go changed: fix connector_tailscale in $0" >&2; exit 1; }
	docker build -q -f "$ctx/src/Dockerfile" --build-arg "MANIFEST=$(cat "$src/manifest.yml")" -t stackr-tailscale-base "$ctx/src"
	# api root (headscale.stackr.test) plus every ACME issuing root Pebble has had (the private listener's chain)
	vssh 'cat /var/lib/playground/pebble/api-root.pem /var/lib/playground/pebble/roots.pem' >"$ctx/api-root.pem"
	cat >"$ctx/Dockerfile" <<'DOCKER'
FROM stackr-tailscale-base
USER root
COPY api-root.pem /tmp/api-root.pem
RUN cat /tmp/api-root.pem >>/etc/ssl/certs/ca-certificates.crt && rm /tmp/api-root.pem
USER connector
DOCKER
	# PLAYGROUND_REAL_TAILNET=1: keep the real Tailscale API and control server, only add the CAs
	# a fresh digest per build, so the panel always has a real update to offer
	echo "LABEL dev.stackr.build=$(date +%s)" >>"$ctx/Dockerfile"
	[[ -n ${PLAYGROUND_REAL_TAILNET:-} ]] || echo 'ENV TS_API_BASE=http://203.0.113.1:8082 TS_CONTROL_URL=https://headscale.stackr.test' >>"$ctx/Dockerfile"
	docker build -q -t "$tag" "$ctx"
	rm -rf "$ctx"
	mkdir -p "$OUT"
	docker save "$tag" -o "$OUT/connector-tailscale.tar"
	docker rmi "$tag" stackr-tailscale-base >/dev/null
	wait_ssh
	vssh 'cat >/root/connector-tailscale.tar' <"$OUT/connector-tailscale.tar"
	nodes connector-tailscale
}

push_bundle() {
	[[ -f $OUT/images.tar && -f $OUT/stackr-install-linux-amd64 ]] || { echo "bundle missing in $OUT; run: $0 bundle" >&2; exit 1; }
	tar -C "$OUT" -c . | vssh 'rm -rf /root/out && mkdir -p /root/out && tar -x -C /root/out'
}

# The admin password goes over ssh stdin into a mode 600 file on the VM, only for up and reset,
# and is removed afterwards. Arguments are quoted for the VM's shell.
nodes() {
	[[ $# -gt 0 ]] || set -- up
	case $1 in up | upgrade | reset | trust | disk | dns) lock "nodes $*" ;; esac
	local pw args rc=0 load="${PLAYGROUND_REAL_TAILNET:+export PLAYGROUND_REAL_TAILNET=1; }" # nodes.sh points the panel at the fake Tailscale API unless this is set
	args="$(printf '%q ' "$@")"
	case $1 in
	up | reset)
		pw="$(grep -m1 '^UNIVERSAL_STACKR_PASSWORD=' "$ENVFILE" | cut -d= -f2- | sed -e 's/^["'\'']//' -e 's/["'\'']$//' || true)"
		[[ -n $pw ]] || { echo "UNIVERSAL_STACKR_PASSWORD not found in $ENVFILE" >&2; exit 1; }
		printf 'PLAYGROUND_ADMIN_PASSWORD=%q\n' "$pw" | vssh 'umask 077; cat >/root/.playground.env'
		load+='set -a; . /root/.playground.env; set +a; '
		;;
	esac
	vssh "${load}/etc/playground/nodes.sh $args" || rc=$?
	vssh 'rm -f /root/.playground.env'
	return $rc
}

case "${1:-}" in
create | template | refresh | bake | deploy | sync | start | stop | delete | connector-example | connector-tailscale) lock "$@" ;;
esac
case "${1:-}" in
create)
	[[ -f $OUT/images.tar && -f $OUT/stackr-install-linux-amd64 ]] || bundle
	if [[ $TARGET == pve ]]; then
		[[ -n $(tpl) ]] || pve_template
		pve_refresh
		exit
	fi
	virsh dominfo "$NAME" >/dev/null 2>&1 && { echo "VM $NAME exists; run: $0 delete" >&2; exit 1; }
	build_image
	# QEMU cannot read the home folder: upload into libvirt's own pool, then grow.
	vol="$NAME.qcow2"
	virsh vol-delete "$vol" --pool default >/dev/null 2>&1 || true
	virsh vol-create-as default "$vol" "$(stat -c %s "$img")" --format qcow2 >/dev/null
	virsh vol-upload "$vol" "$img" --pool default
	virsh vol-resize "$vol" 60G --pool default
	virt-install --name "$NAME" --vcpus 6 --memory 8192 --import \
		--disk "vol=default/$vol,bus=virtio" --os-variant nixos-unstable --boot uefi \
		--network network=default,model=virtio,mac=52:54:00:77:00:01 --noautoconsole
	provision
	;;
template) pve_only template; pve_template ;;
refresh) pve_only refresh; pve_refresh ;;
bake) pve_only bake; pve_bake ;;
bundle) bundle ;;
connector-example) connector_example ;;
connector-tailscale) connector_tailscale ;;
# the VM runs its own copy of nodes.sh (dev.env is written there): push the scripts too, or a deploy keeps writing the old dev.env
deploy) stage; wait_ssh; push_config; push_bundle; nodes upgrade --local /root/out ;;
ssh) shift; vssh "$@" ;;
sync)
	stage
	wait_ssh
	push_config
	switch
	;;
nodes) shift; nodes "$@" ;;
start) if [[ $TARGET == pve ]]; then need; task "$(api POST "$Q/$VMID/status/start")"; else virsh start "$NAME"; fi ;;
stop)
	if [[ $TARGET == pve ]]; then
		need
		task "$(api POST "$Q/$VMID/status/shutdown" --data-urlencode timeout=60)"
		echo "stopped"
		exit 0
	fi
	virsh shutdown "$NAME"
	for _ in $(seq 60); do
		[[ $(virsh domstate "$NAME") == "shut off" ]] && { echo "stopped"; exit 0; }
		sleep 1
	done
	echo "still running after 60s; force it with: virsh destroy $NAME" >&2
	exit 1
	;;
status)
	if [[ $TARGET == pve ]]; then echo "$(pve_status) $(ip)"; else echo "$(virsh domstate "$NAME") $(ip)"; fi
	[[ ! -s $HOLD ]] || echo "held: $(cat "$HOLD")"
	;;
hold)
	[[ -n ${2:-} && $2 != *" "* ]] || { echo "hold WHO [why]" >&2; exit 1; }
	PLAYGROUND_HOLDER=$2 lock hold
	echo "$2 ${*:3} since $(date '+%F %T')" >"$HOLD"
	echo "held for $2; run your commands with PLAYGROUND_HOLDER=$2, then: $0 release"
	;;
release)
	[[ -s $HOLD ]] && echo "released: $(cat "$HOLD")"
	rm -f "$HOLD"
	;;
ip) ip ;;
console)
	[[ $TARGET == local ]] || { echo "not supported on pve, use the Proxmox web console" >&2; exit 1; }
	virsh console "$NAME"
	;;
delete)
	if [[ ${2:-} != --yes ]]; then
		read -rp "delete VM $NAME and its disk? [y/N] " a
		[[ $a == y ]] || exit 1
	fi
	if [[ $TARGET == pve ]]; then pve_rm "$VMID"; exit; fi
	virsh destroy "$NAME" 2>/dev/null || true
	virsh undefine "$NAME" --nvram --remove-all-storage
	;;
*) sed -n '2,28p' "$0"; exit 1 ;;
esac
