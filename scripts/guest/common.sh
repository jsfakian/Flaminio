# shellcheck shell=bash
# Prepended to every guest script (scripts/guest/*.sh) by run_on_vm and run_detached; runs inside
# the lab VMs.
set -euo pipefail

log() { printf '\033[1;34m[%s]\033[0m %s\n' "$(hostname)" "$*" >&2; }
die() { printf '\033[1;31m[%s] error:\033[0m %s\n' "$(hostname)" "$*" >&2; exit 1; }

# The dedicated Flaminio data disk: the whole disk whose serial contains "data"
# (libvirt sets "flaminio-data", LXD sets "lxd_data").
data_disk() {
    local disk
    disk=$(lsblk -dn -o PATH,SERIAL | awk '$2 ~ /data/ {print $1; exit}')
    [[ -n $disk ]] || die "no data disk found (lsblk: $(lsblk -dn -o PATH,SERIAL,SIZE | tr '\n' ';'))"
    echo "$disk"
}

# Sends one command to the node's control socket and prints the answer. The socket's path goes to
# python3 as an argument: sudo resets the environment. CONTROL_SOCKET overrides it only under
# FLAMINIO_SCRIPT_TEST=1 (scripts/tools/node-scripts-test.sh).
control() {
    local sock=/run/flaminio/node.sock
    [[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || sock=${CONTROL_SOCKET:-$sock}
    sudo python3 -I -c 'import socket, sys
s = socket.socket(socket.AF_UNIX)
s.settimeout(float(sys.argv[3]))
s.connect(sys.argv[2])
s.sendall((sys.argv[1] + "\n").encode())
print(s.makefile().readline().strip())' "$1" "$sock" "${2:-60}"
}

# Admission must precede implicit format/claim/startup effects. The daemon repeats it at
# startup; this read-only check does not certify hardware rate or permit virtual lab hosts.
clock_preflight() {
    local io_bin="$HOME/flaminio/dataplane/target/release/flaminio-io"
    if [[ -n ${FLAMINIO_IO:-} ]]; then
        io_bin=$(bench_binary "$FLAMINIO_IO") || return
    fi
    [[ ${PHYS_NODE:-0} != 1 ]] || io_bin=$(phys_io_bin) || return
    [[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || io_bin=${IO_BIN:-$io_bin}
    [[ -x $io_bin ]] || die "flaminio-io not built; run make deploy"
    sudo "$io_bin" clock-check --clock-contract "${CLOCK_CONTRACT:-/etc/flaminio/clock-contract.json}" --json ||
        die "clock profile refused; qualified physical host and operator clock contract required"
}

# Only archived benchmark builds may select the executable run with sudo. Resolve links
# before comparing: a path beneath the directory can still point outside it.
bench_binary() {
    local root path
    root=$(realpath -e "$(bench_root)") || die "benchmark root is missing"
    path=$(realpath -e "$1") || die "benchmark binary is missing"
    [[ $path == "$root/"* && -x $path ]] || die "FLAMINIO_IO must resolve under $root"
    printf '%s\n' "$path"
}

# A physical node's flaminio-io (PHYS_NODE=1): only the fixed install of scripts/host/
# phys-node.sh, a root-owned file in root-owned directories that only root may write.
phys_io_bin() { phys_bin flaminio-io "${PHYS_IO_BIN:-}"; }
# phys_bin NAME [TEST_PATH]
phys_bin() {
    local p=/opt/flaminio/bin/$1 uid=0 d st
    [[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || p=${2:-$p} uid=${ROOT_UID:-$uid}
    [[ -f $p && -x $p ]] || die "$p is not installed (make phys-up)"
    for d in "$p" "${p%/*}" "${p%/*/*}"; do
        st=$(sudo stat -c '%u %a' -- "$d") || die "cannot stat $d"
        if sudo test -L "$d" || [[ ${st% *} != "$uid" ]] || (((8#${st#* } & 8#022) != 0)); then
            die "$d is not root-owned, is writable by group or others, or is a link: reinstall it (make phys-up)"
        fi
    done
    printf '%s\n' "$p"
}

bench_root() {
    if [[ ${FLAMINIO_SCRIPT_TEST:-0} == 1 ]]; then printf '%s\n' "${BENCH_ROOT:-$HOME/.flaminio-bench}";
    else printf '%s\n' "$HOME/.flaminio-bench"; fi
}

ublk_device() {
    if ! [[ $1 =~ ^/dev/ublkb(0|[1-9][0-9]{0,6})$ ]] || ((BASH_REMATCH[1] > 1048575)); then
        die "invalid ublk device: $1"
    fi
}

checked_ublk_device() {
    ublk_device "$1"
    [[ -b $1 ]] || die "$1 is not a block device"
}

attach_challenge() {
    local answer nonce
    answer=$(control attach-challenge) || die "cannot obtain healthy daemon attach challenge"
    [[ $answer =~ ^ok\ ([0-9a-f]{64})$ ]] || die "healthy handoff-capable daemon required"
    nonce=${BASH_REMATCH[1]}
    [[ $nonce != "$(printf '%064d' 0)" ]] || die "invalid all-zero attach challenge"
    echo "$nonce"
}

# Authorized target start, as this node's agent. Keep the issued pair across all socket and
# busy retries; a new epoch retires an older lifetime through normal metadata reconciliation.
# Print only the validated device path. Never adopt status or detach on credential loss.
attach_target() {
    : "${VOLUME:?}" "${NODE:?}" "${META:?}"
    local id='^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$'
    [[ $VOLUME =~ $id && $NODE =~ $id ]] || die "invalid volume or node id"
    local nonce out pair token handoff answer path remaining start=$SECONDS
    local meta_bin=/usr/local/bin/flaminio-meta p=/etc/flaminio
    if [[ ${PHYS_NODE:-0} == 1 ]]; then
        meta_bin=$(phys_bin flaminio-meta "${PHYS_META_BIN:-}") || return
    elif [[ ${FLAMINIO_SCRIPT_TEST:-0} == 1 ]]; then
        meta_bin=${META_BIN:-$meta_bin}
    fi
    nonce=$(attach_challenge) || return
    remaining=$((60 - SECONDS + start))
    ((remaining > 1)) || die "attach challenge exhausted the caller wait"
    out=$(sudo timeout "$remaining" "$meta_bin" --server "${META%%,*}" --cert "$p/agent-pki/agent.crt" --key "$p/agent-pki/agent.key" --ca "$p/pki/ca.crt" \
        --target-nonce "$nonce" attach "$VOLUME" "$NODE" only-if-target) || die "authorized target handoff failed"
    pair=$(python3 -c 'import base64, hashlib, json, sys
try:
    r = json.load(sys.stdin)
    t, h = r["token"], r["targetHandoff"]
    if not isinstance(t, str) or not isinstance(h, str) or not 0 < len(t) <= 4096 or len(h) != 180:
        raise ValueError()
    token, handoff = base64.b64decode(t, validate=True), base64.b64decode(h, validate=True)
    if not token or base64.b64encode(token).decode() != t or base64.b64encode(handoff).decode() != h or len(handoff) != 134 or handoff[:6] != b"FLCH\x01\x01" or handoff[6:38] != bytes.fromhex(sys.argv[1]) or handoff[38:70] != hashlib.sha256(token).digest():
        raise ValueError()
    print(t, base64.urlsafe_b64encode(handoff).rstrip(b"=").decode())
except (ValueError, KeyError, TypeError):
    sys.exit("metadata server did not return a bounded process-bound target handoff")' "$nonce" <<<"$out") ||
        die "target handoff response refused"
    read -r token handoff <<<"$pair"
    while true; do
        remaining=$((60 - SECONDS + start))
        ((remaining > 1)) || die "attach wait ended; credentials retained only for this invocation; quiesce before operator recovery if ambiguous"
        answer=$(control "attach $VOLUME $token $handoff $(((remaining - 1) * 1000))" "$remaining") || answer="error: socket attempt failed"
        if [[ $answer =~ ^ok\ (/dev/ublkb[0-9]+)$ ]]; then
            path=${BASH_REMATCH[1]}
            ublk_device "$path" || return
            echo "$path"
            return
        fi
        case $answer in
            *"has an existing device lifetime; retry this handoff only after that device stops"* | \
            "error: already attaching" | "error: existing target lifetime is no longer live" | "error: no answer within "* | \
            "error: the node dropped the attach without an answer (see its log)" | "error: socket attempt failed") sleep 0.1 ;;
            *) die "attach $VOLUME refused: $answer" ;;
        esac
    done
}

export PATH="$HOME/.cargo/bin:$PATH"
