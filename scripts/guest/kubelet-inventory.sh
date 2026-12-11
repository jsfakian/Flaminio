#!/usr/bin/env bash
# Writes this node's kubelet inventory (docs/upgrade/79-csi-mount-ownership.md, "The kubelet
# inventory"; decisions 79-U7a-1, 79-U7b-K-*), after verifying the running kubelet; refuses on
# any mismatch, and then writes nothing.
# Usage: kubelet-inventory.sh write
#   NODE_NAME       this node's Kubernetes Node name (the CSI node plugin's --node-id)
#   KUBELET_SHA256  the SHA-256 of the upstream v1.35.0 release's kubelet (scripts/lab.conf)
# It checks, in order: the node name's grammar; the kubelet root and its parents (root-owned
# directories, not links, writable by root only, as the CSI node plugin requires: decision
# 79-U7b-K-19); the kubelet binary (root-owned, `--version`
# exactly "Kubernetes v1.35.0", exactly KUBELET_SHA256); the running kubelet (the kubelet
# unit's main process, the only kubelet, that binary, with --config the configuration file
# below and no --root-dir other than /var/lib/kubelet); its client certificate's subject
# (system:node:NODE_NAME); the configuration file (a root-owned regular file). Then it writes
# /etc/flaminio/kubelet-inventory.json, root-owned, mode 0644, one link, by an atomic rename
# (nothing when the file already holds exactly that), and prints it. Its JSON is the canonical
# form control/csi/kubelet_profile.go parses: one line, these fields in this order, no spaces.
# KUBELET_BIN, KUBELET_CONFIG, KUBELET_CERT, INVENTORY, PROC, HOST_ROOT (the directory the
# kubelet root and its parents are under) and ROOT_UID override the paths and the owner only
# under FLAMINIO_SCRIPT_TEST=1 (scripts/tools/lab-kubernetes-test.sh).

profile=kubernetes-v1.35.0
version="Kubernetes v1.35.0"
root=/var/lib/kubelet
bin=/usr/bin/kubelet
config=$root/config.yaml
cert=$root/pki/kubelet-client-current.pem
inventory=/etc/flaminio/kubelet-inventory.json
proc=/proc
host_root=
root_uid=0
if [[ ${FLAMINIO_SCRIPT_TEST:-0} == 1 ]]; then
    bin=${KUBELET_BIN:-$bin} config=${KUBELET_CONFIG:-$config} cert=${KUBELET_CERT:-$cert}
    inventory=${INVENTORY:-$inventory} proc=${PROC:-$proc} root_uid=${ROOT_UID:-$root_uid}
    host_root=${HOST_ROOT:-}
fi

[[ ${1:-} == write ]] || die "usage: kubelet-inventory.sh write"
: "${NODE_NAME:?}" "${KUBELET_SHA256:?}"
# A DNS-1123 subdomain, as the node plugin requires of its Node name.
[[ ${#NODE_NAME} -le 253 && $NODE_NAME =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$ ]] ||
    die "invalid node name '$NODE_NAME'"
[[ $KUBELET_SHA256 =~ ^[0-9a-f]{64}$ ]] || die "KUBELET_SHA256 is not 64 lowercase hex digits"

# A root-owned regular file (no link) that only root may write. The kubelet root may be
# readable by root only: every look goes through sudo.
root_file() {
    if ! sudo test -f "$1" || sudo test -L "$1"; then die "$1 is not a regular file"; fi
    [[ $(sudo stat -c %u "$1") == "$root_uid" ]] || die "$1 is not owned by root"
    ((($(sudo stat -c '0%a' "$1") & 022) == 0)) || die "$1 is writable by others than root"
}

# The kubelet root and each parent: a directory (no link) owned by root that only root may
# write, or the CSI node plugin refuses to start. Upstream's kubelet v1.35.0 package ships the
# root 0775: `kubeadm.sh kubelet-root` tightens it (lab.sh runs it first); a parent is never
# changed here or there.
for d in / /var /var/lib "$root"; do
    d=$host_root$d
    if ! sudo test -d "$d" || sudo test -L "$d"; then die "$d is not a directory, or is a symbolic link"; fi
    st=$(sudo stat -c '%u %a' -- "$d") || die "cannot stat $d"
    if [[ ${st% *} != "$root_uid" ]] || (((8#${st#* } & 8#022) != 0)); then
        die "$d is owned by uid ${st% *}, mode $(printf '%04o' "$((8#${st#* }))"): the kubelet root and its parents must be root-owned and not writable by group or others, or the CSI node plugin refuses to start (docs/upgrade/79-csi-mount-ownership.md)"
    fi
done

root_file "$bin"
[[ $("$bin" --version) == "$version" ]] || die "$bin --version prints '$("$bin" --version)', not '$version'"
bin_sha=$(sudo sha256sum "$bin" | cut -d' ' -f1)
[[ $bin_sha == "$KUBELET_SHA256" ]] || die "$bin is $bin_sha, not the upstream v1.35.0 kubelet $KUBELET_SHA256"

# The kubelet that runs is that binary, alone, with that configuration and kubelet root.
pid=$(systemctl show -p MainPID --value kubelet)
[[ $pid =~ ^[1-9][0-9]*$ ]] || die "the kubelet unit is not running"
[[ $(pgrep -x kubelet | tr '\n' ' ') == "$pid " ]] || die "kubelet processes $(pgrep -x kubelet | tr '\n' ' ')are not exactly the unit's $pid"
[[ $(sudo readlink "$proc/$pid/exe") == "$(readlink -f "$bin")" ]] ||
    die "the running kubelet is $(sudo readlink "$proc/$pid/exe"), not $bin"
mapfile -d '' -t argv < <(sudo cat "$proc/$pid/cmdline")
configs=0
for a in "${argv[@]:1}"; do
    case $a in
        "--config=$config") configs=$((configs + 1)) ;;
        --config | --config=*) die "the kubelet runs with $a, not --config=$config" ;;
        "--root-dir=$root") ;;
        --root-dir | --root-dir=*) die "the kubelet runs with $a: its root must be $root" ;;
    esac
done
((configs == 1)) || die "the kubelet does not run with exactly one --config=$config"

# Its identity: the Node it registers as.
subject=$(sudo openssl x509 -noout -subject -nameopt RFC2253 -in "$cert") || die "cannot read $cert"
[[ $subject =~ (^subject=|,)CN=system:node:([^,]+)(,|$) && ${BASH_REMATCH[2]} == "$NODE_NAME" ]] ||
    die "the kubelet's client certificate is '$subject', not system:node:$NODE_NAME"

root_file "$config"
config_sha=$(sudo sha256sum "$config" | cut -d' ' -f1)

line=$(printf '{"schema":1,"profile":"%s","node":"%s","kubelet_root":"%s","kubelet_binary_sha256":"%s","kubelet_config_sha256":"%s"}' \
    "$profile" "$NODE_NAME" "$root" "$bin_sha" "$config_sha")
dir=$(dirname "$inventory")
sudo test -e "$dir" || sudo install -d -o root -g root -m 755 "$dir"
if ! sudo test -d "$dir" || sudo test -L "$dir" || [[ $(sudo stat -c %u "$dir") != "$root_uid" ]] ||
    ((($(sudo stat -c '0%a' "$dir") & 022) != 0)); then
    die "$dir is not a root-owned directory only root may write"
fi
if sudo test -f "$inventory" && ! sudo test -L "$inventory" &&
    [[ $(sudo stat -c '%u %a %h' "$inventory") == "$root_uid 644 1" && $(sudo cat "$inventory") == "$line" &&
        $(sudo cat "$inventory" | wc -l) == 1 ]]; then
    log "kubelet inventory unchanged"
else
    tmp="$dir/.kubelet-inventory.json.$$"
    printf '%s\n' "$line" | sudo install -o root -g root -m 644 /dev/stdin "$tmp"
    # On disk before the rename, and the rename itself after: a crash leaves the old file or
    # the new one, never an empty one.
    sudo sync -- "$tmp" || die "cannot sync $tmp"
    sudo mv -f -T "$tmp" "$inventory"
    sudo sync -- "$dir" || die "cannot sync $dir"
    log "kubelet inventory written: $inventory"
fi
printf '%s\n' "$line"
