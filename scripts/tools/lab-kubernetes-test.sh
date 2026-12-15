#!/usr/bin/env bash
# Checks the lab's upstream Kubernetes scripts offline (#79, decisions 79-U7b-K-*):
# - guest/kubelet-inventory.sh, as run_on_vm runs it (common.sh first), against a fake kubelet,
#   unit, /proc, client certificate and kubelet root: its canonical JSON, and a refusal, with
#   nothing written, for every mismatch (a kubelet root or parent not root-owned, or writable by
#   group or others, included);
# - guest/kubeadm.sh's refusals before any privileged step (sudo is a stub that fails the case);
#   its uninstall, with sudo recording instead of running: what it removes, the mount guards
#   failing closed, the output of a failing kubeadm reset or k3s uninstaller; its iptables
#   filter and its kubeadm init configuration; its token-delete against a fake kubeadm; its
#   pkgs.k8s.io install against a fake dpkg; its kubelet-root (the root tightened, its parents
#   only checked), also in server and agent before kubeadm init and join, held or not;
# - guest/k3s.sh's refusal on a VM with the lab's kubeadm;
# - lab.sh's k8s and CSI install helpers, extracted from lab.sh, against fake VMs: argument
#   validation, the join token's form and path, the kubelet version gate, the kubelet root
#   tightened before each inventory, the uninstall's mount check, the admission exemptions, the
#   planned-workload filter, the install's order and the undeploy's;
# - demo/reset.sh's RESTORE_LAB_K8S=1, in a copy of scripts/ with a fake lab.sh: refused
#   without an active demo.
# Run by `make lint`.
#
# The stubs are called indirectly, which shellcheck 0.9 (CI) takes for unreachable.
# shellcheck disable=SC2317
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "lab-kubernetes-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
for tool in openssl jq python3; do
    command -v "$tool" >/dev/null || {
        echo "lab-kubernetes-test: needs $tool"
        exit 1
    }
done
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
guest=$(cd "$(dirname "${BASH_SOURCE[0]}")/../guest" && pwd)
failed=0
fail() {
    echo "FAIL: $*"
    failed=1
}

# --- kubelet-inventory.sh ---

mkdir -p "$t/bin"
# sudo runs its command; install drops -o/-g (the test is not root); systemctl and pgrep answer
# from the case's state.
# A command listed in sudo-allow runs; with no-sudo any other fails the case; with
# sudo-record it is recorded, and runs only if it is one of the case's fakes (under $STATE).
cat >"$t/bin/sudo" <<'STUB'
#!/usr/bin/env bash
[[ ! -e $STATE/sudo-allow ]] || ! grep -qxF -- "$*" "$STATE/sudo-allow" || exec "$@"
[[ ! -e $STATE/no-sudo ]] || { echo "sudo $*" >>"$STATE/sudo.log"; exit 99; }
if [[ -e $STATE/sudo-record ]]; then
    echo "$*" >>"$STATE/sudo.log"
    [[ $1 != "$STATE"/* ]] || exec "$@"
    exit 0
fi
exec "$@"
STUB
cat >"$t/bin/install" <<'STUB'
#!/usr/bin/env bash
args=()
while (($#)); do
    case $1 in
        -o | -g) shift 2 ;;
        *) args+=("$1"); shift ;;
    esac
done
exec /usr/bin/env -u PATH /usr/bin/install "${args[@]}"
STUB
cat >"$t/bin/systemctl" <<'STUB'
#!/usr/bin/env bash
case "$*" in
    "show -p MainPID --value kubelet") cat "$STATE/mainpid" ;;
    "show -p LoadState --value "*) cat "$STATE/$5.LoadState" 2>/dev/null || echo not-found ;;
    *) echo "systemctl stub: $*" >&2; exit 1 ;;
esac
STUB
cat >"$t/bin/pgrep" <<'STUB'
#!/usr/bin/env bash
[[ $* == "-x kubelet" ]] || exit 2
[[ -s $STATE/pgrep ]] && cat "$STATE/pgrep"
STUB
# findmnt fails if the case says so: always (findmnt-fail), or for the plain TARGET listing
# only (findmnt-fail-target).
cat >"$t/bin/findmnt" <<'STUB'
#!/usr/bin/env bash
[[ ! -e $STATE/findmnt-fail ]] || exit 1
[[ ! -e $STATE/findmnt-fail-target || $* != "-rn -o TARGET" ]] || exit 1
if [[ $* == "-rn -o TARGET" ]]; then
    awk '{print $NF}' "$STATE/mounts" 2>/dev/null || true
else
    cat "$STATE/mounts" 2>/dev/null || true
fi
STUB
# sync records what it synced, and whether it existed then.
cat >"$t/bin/sync" <<'STUB'
#!/usr/bin/env bash
[[ $1 != -- ]] || shift
if [[ -f $1 ]]; then echo "file ${1##*/}"; elif [[ -d $1 ]]; then echo "dir $1"; else echo "missing $1"; fi >>"$STATE/sync.log"
STUB
# stat is the real one, except that a path listed in $STATE/not-root reports uid 4711 to
# '%u %a'; chown records, and chown root:root drops its path from that list (unless
# $STATE/chown-noop).
cat >"$t/bin/stat" <<'STUB'
#!/usr/bin/env bash
out=$(/usr/bin/stat "$@") || exit
if [[ $1 == -c && $2 == '%u %a' && -e $STATE/not-root ]] && grep -qxF -- "${*: -1}" "$STATE/not-root"; then
    out="4711 ${out#* }"
fi
printf '%s\n' "$out"
STUB
cat >"$t/bin/chown" <<'STUB'
#!/usr/bin/env bash
echo "chown $*" >>"$STATE/chown.log"
if [[ $1 == root:root && -e $STATE/not-root && ! -e $STATE/chown-noop ]]; then
    grep -vxF -- "${*: -1}" "$STATE/not-root" >"$STATE/not-root.new"
    mv "$STATE/not-root.new" "$STATE/not-root"
fi
STUB
# No package and no interface on the fake VM.
printf '#!/bin/sh
exit 0
' >"$t/bin/dpkg-query"
printf '#!/bin/sh
exit 1
' >"$t/bin/ip"
chmod +x "$t/bin"/*

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -keyout "$t/k.pem" -out "$t/node.pem" \
    -subj "/O=system:nodes/CN=system:node:fl-a" 2>/dev/null
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -keyout "$t/k.pem" -out "$t/other.pem" \
    -subj "/O=system:nodes/CN=system:node:fl-b" 2>/dev/null

# A new case: a kubelet that prints exactly v1.35.0, run by its unit as pid 4242 with kubeadm's
# arguments, its certificate fl-a's, its root and that root's parents (under $s/host) the
# test's and 0755, and no inventory yet.
n=0
fresh() {
    n=$((n + 1))
    s=$t/inv.$n
    mkdir -p "$s/proc/4242" "$s/root/etc" "$s/kubelet" "$s/host/var/lib/kubelet"
    chmod 755 "$s/host" "$s/host/var" "$s/host/var/lib" "$s/host/var/lib/kubelet"
    printf '#!/bin/sh\necho "Kubernetes v1.35.0"\n' >"$s/kubelet/kubelet"
    chmod 755 "$s/kubelet/kubelet"
    echo "kind: KubeletConfiguration" >"$s/kubelet/config.yaml"
    chmod 644 "$s/kubelet/config.yaml"
    cp "$t/node.pem" "$s/cert.pem"
    ln -s "$s/kubelet/kubelet" "$s/proc/4242/exe"
    args /usr/bin/kubelet --bootstrap-kubeconfig=/etc/kubernetes/bootstrap-kubelet.conf \
        --kubeconfig=/etc/kubernetes/kubelet.conf "--config=/var/lib/kubelet/config.yaml" --node-ip=10.77.0.1
    echo 4242 >"$s/mainpid"
    echo 4242 >"$s/pgrep"
    sha=$(sha256sum "$s/kubelet/kubelet" | cut -d' ' -f1)
    node=fl-a
}
# The running kubelet's argv.
args() { printf '%s\0' "$@" >"$s/proc/4242/cmdline"; }

inventory() {
    cat "$guest/common.sh" "$guest/kubelet-inventory.sh" >"$t/script"
    rc=0
    # The config path the script expects is the kubelet root's: the fake config stands in for it.
    out=$(env PATH="$t/bin:$PATH" STATE="$s" FLAMINIO_SCRIPT_TEST=1 NODE_NAME="$node" KUBELET_SHA256="$sha" \
        KUBELET_BIN="$s/kubelet/kubelet" KUBELET_CONFIG="$s/kubelet/config.yaml" KUBELET_CERT="$s/cert.pem" \
        INVENTORY="$s/root/etc/flaminio/kubelet-inventory.json" PROC="$s/proc" ROOT_UID="$(id -u)" HOST_ROOT="$s/host" \
        bash "$t/script" "${@-write}" 2>"$t/err") || rc=$?
}

# refused WHAT PATTERN: the last run refused, saying PATTERN, and wrote no inventory.
refused() {
    if ((rc == 0)) || ! grep -qE -- "$2" "$t/err"; then
        fail "$1: exit $rc, said '$(tail -1 "$t/err")'; want a refusal matching '$2'"
    elif [[ -e $s/root/etc/flaminio/kubelet-inventory.json ]]; then
        fail "$1: refused, but wrote an inventory"
    fi
}

fresh
# The test's --config is the fake's path: the script compares the argument with its config path.
args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" --node-ip=10.77.0.1
inventory
f=$s/root/etc/flaminio/kubelet-inventory.json
cfg=$(sha256sum "$s/kubelet/config.yaml" | cut -d' ' -f1)
want='{"schema":1,"profile":"kubernetes-v1.35.0","node":"fl-a","kubelet_root":"/var/lib/kubelet","kubelet_binary_sha256":"'$sha'","kubelet_config_sha256":"'$cfg'"}'
if ((rc != 0)); then
    fail "inventory: exit $rc ($(tail -1 "$t/err"))"
else
    [[ $out == "$want" ]] || fail "inventory printed '$out', want '$want'"
    [[ $(cat "$f") == "$want" && $(wc -c <"$f") == $((${#want} + 1)) ]] || fail "inventory file is not the line and one newline"
    [[ $(stat -c '%a %h' "$f") == "644 1" ]] || fail "inventory mode and links: $(stat -c '%a %h' "$f")"
    # Synced while still the temporary file, then its directory after the rename.
    [[ $(sed 's/[0-9]*$//' "$s/sync.log" 2>/dev/null) == "file .kubelet-inventory.json."$'\n'"dir $s/root/etc/flaminio" ]] ||
        fail "inventory not synced before its rename and after: $(tr '\n' ';' <"$s/sync.log" 2>/dev/null)"
    # The canonical JSON control/csi/kubelet_profile.go requires: re-encoding the parsed fields
    # in that order, without spaces, gives the same bytes.
    python3 -I -c 'import json, sys
line = open(sys.argv[1]).read()
d = json.loads(line)
keys = ["schema", "profile", "node", "kubelet_root", "kubelet_binary_sha256", "kubelet_config_sha256"]
assert list(d) == keys, list(d)
assert line == json.dumps({k: d[k] for k in keys}, separators=(",", ":")) + "\n"' "$f" || fail "inventory is not canonical JSON"
    ino=$(stat -c %i "$f")
    inventory
    if ((rc != 0)) || [[ $(stat -c %i "$f") != "$ino" ]] || ! grep -q unchanged "$t/err"; then
        fail "a second run rewrote an unchanged inventory"
    fi
    # Another configuration: replaced, by a rename.
    echo "maxPods: 10" >>"$s/kubelet/config.yaml"
    inventory
    left=("$s/root/etc/flaminio"/.kubelet-inventory.json.*)
    if ((rc != 0)) || [[ $(cat "$f") == "$want" || $(stat -c '%a %h' "$f") != "644 1" || -e ${left[0]} ]]; then
        fail "a changed configuration did not replace the inventory cleanly"
    fi
fi

# Every refusal, on a fresh case with the fake's --config.
case_() {
    fresh
    args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" --node-ip=10.77.0.1
}
case_; inventory ""; refused "no action" "usage"
case_; node=Fl-A; inventory; refused "node name with capitals" "invalid node name"
case_; node="fl-a;x"; inventory; refused "node name with a semicolon" "invalid node name"
case_; node=""; inventory; refused "empty node name" "NODE_NAME"
case_; sha=${sha^^}; inventory; refused "upper-case pin" "64 lowercase hex"
case_; printf '#!/bin/sh\necho "Kubernetes v1.35.0+k3s1"\n' >"$s/kubelet/kubelet"; sha=$(sha256sum "$s/kubelet/kubelet" | cut -d' ' -f1)
inventory; refused "a k3s kubelet" "not 'Kubernetes v1.35.0'"
case_; printf '#!/bin/sh\necho "Kubernetes v1.35.1"\n' >"$s/kubelet/kubelet"; sha=$(sha256sum "$s/kubelet/kubelet" | cut -d' ' -f1)
inventory; refused "another version" "not 'Kubernetes v1.35.0'"
case_; sha=$(printf '%064d' 0); inventory; refused "another binary" "not the upstream v1.35.0 kubelet"
case_; chmod 775 "$s/kubelet/kubelet"; inventory; refused "group-writable binary" "writable by others"
case_; rm "$s/kubelet/kubelet"; ln -s /bin/true "$s/kubelet/kubelet"; inventory; refused "binary is a link" "not a regular file"
case_; echo 0 >"$s/mainpid"; inventory; refused "kubelet not running" "not running"
case_; printf '4242\n4343\n' >"$s/pgrep"; inventory; refused "two kubelets" "not exactly the unit's"
case_; echo 4343 >"$s/pgrep"; inventory; refused "another kubelet than the unit's" "not exactly the unit's"
case_; ln -sfn /bin/true "$s/proc/4242/exe"; inventory; refused "the running kubelet is another binary" "the running kubelet is"
case_; args /usr/bin/kubelet --node-ip=10.77.0.1; inventory; refused "no --config" "exactly one --config"
case_; args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" "--config=$s/kubelet/config.yaml"; inventory
refused "two --config" "exactly one --config"
case_; args /usr/bin/kubelet --config "$s/kubelet/config.yaml"; inventory; refused "--config as two words" "runs with --config"
case_; args /usr/bin/kubelet --config=/etc/other.yaml; inventory; refused "another --config" "runs with --config=/etc/other.yaml"
case_; args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" --root-dir=/srv/kubelet; inventory; refused "another root" "its root must be"
case_; args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" --root-dir /var/lib/kubelet; inventory; refused "--root-dir as two words" "its root must be"
case_; cp "$t/other.pem" "$s/cert.pem"; inventory; refused "another node's certificate" "not system:node:fl-a"
case_; node=fl-b; inventory; refused "another node name than the certificate's" "not system:node:fl-b"
case_; chmod 664 "$s/kubelet/config.yaml"; inventory; refused "group-writable configuration" "writable by others"
case_; mkdir -p "$s/root/etc/flaminio"; chmod 775 "$s/root/etc/flaminio"; inventory; refused "group-writable /etc/flaminio" "only root may write"
# The kubelet root and each parent root-owned and writable by root only, as the CSI node plugin
# requires (79-U7b-K-19); the message names the path, its owner and its mode.
rule="the kubelet root and its parents must be root-owned and not writable by group or others"
case_; chmod 775 "$s/host/var/lib/kubelet"; inventory
refused "the kubelet root 0775 (upstream's package)" "$s/host/var/lib/kubelet is owned by uid [0-9]+, mode 0775: $rule"
case_; echo "$s/host/var/lib/kubelet" >"$s/not-root"; inventory
refused "the kubelet root not root-owned" "$s/host/var/lib/kubelet is owned by uid 4711, mode 0755: $rule"
case_; chmod 777 "$s/host/var"; inventory; refused "/var writable by others" "$s/host/var is owned by uid [0-9]+, mode 0777: $rule"
case_; echo "$s/host/var/lib" >"$s/not-root"; inventory; refused "/var/lib not root-owned" "$s/host/var/lib is owned by uid 4711"
case_; chmod 775 "$s/host"; inventory; refused "/ group-writable" "$s/host/ is owned by uid [0-9]+, mode 0775"
case_; rmdir "$s/host/var/lib/kubelet"; mkdir -m 755 "$s/kr"; ln -s "$s/kr" "$s/host/var/lib/kubelet"; inventory
refused "the kubelet root a link" "$s/host/var/lib/kubelet is not a directory, or is a symbolic link"

# kubelet-inventory.sh accepts --root-dir=/var/lib/kubelet itself.
case_; args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" --root-dir=/var/lib/kubelet; inventory
((rc == 0)) || fail "--root-dir=/var/lib/kubelet: exit $rc ($(tail -1 "$t/err"))"

# --- kubeadm.sh: refusals before any privileged step ---

# kubeadm.sh ACTION, as run_on_vm runs it, with no-sudo (or sudo-record, if the case made it);
# the join token file holds "$tok CA_HASH", and reading and removing it are allowed.
kubeadm() {
    cat "$guest/common.sh" "$guest/kubeadm.sh" >"$t/script"
    rc=0
    [[ -e $s/sudo-record ]] || touch "$s/no-sudo"
    rm -f "$s/sudo.log"
    mkdir -p "$s/k3sbin"
    printf '%s sha256:%s\n' "${tok-abcdef.0123456789abcdef}" "$(printf '%064d' 3)" >"$s/join"
    printf 'cat %s\nrm -f %s\n' "$s/join" "$s/join" >"$s/sudo-allow"
    env PATH="$t/bin:$PATH" STATE="$s" FLAMINIO_SCRIPT_TEST=1 KUBEADM_BIN="$s/kubeadm" K3S_BIN_DIR="$s/k3sbin" \
        JOIN_FILE="$s/join" KUBERNETES_VERSION="${kv-v1.35.0}" KUBERNETES_CNI_VERSION=1.8.0 \
        KUBERNETES_APT_KEY_FPR=DE15B14486CD377B9E876E1A234654DA9A296436 CONTAINERD_VERSION=2.3.8 \
        CONTAINERD_SHA256="$(printf '%064d' 1)" RUNC_VERSION=v1.5.3 RUNC_SHA256="$(printf '%064d' 2)" \
        NODE_NAME="${kn-fl-a}" NODE_IP="${kip-10.77.0.1}" SERVER_IP=10.77.0.3 \
        bash "$t/script" "$@" >/dev/null 2>"$t/err" || rc=$?
    rm -f "$s/sudo-allow"
}
kubeadm_refused() {
    if ((rc == 0)) || ! grep -qE -- "$2" "$t/err"; then
        fail "kubeadm.sh $1: exit $rc, said '$(tail -1 "$t/err")'; want a refusal matching '$2'"
    elif [[ -e $s/sudo.log ]]; then
        fail "kubeadm.sh $1: refused only after a privileged step: $(head -1 "$s/sudo.log")"
    fi
}
fresh
kv=v1.36.0 kubeadm server; kubeadm_refused "another version" "must be v1.35.0"
kv=v1.35.0+k3s1 kubeadm agent; kubeadm_refused "a k3s version" "must be v1.35.0"
kn=FL-A kubeadm server; kubeadm_refused "invalid node name" "invalid node name"
kn='fl-a;id' kubeadm agent; kubeadm_refused "node name with a semicolon" "invalid node name"
[[ ! -e $s/join ]] || fail "kubeadm.sh agent: the join token file left after an invalid node name"
kip=10.77.0.256 kubeadm server; kubeadm_refused "invalid address" "invalid node address"
tok='abcdef.0123456789abcdef --x' kubeadm agent; kubeadm_refused "token with more words" "invalid join token"
tok='ABCDEF.0123456789abcdef' kubeadm agent; kubeadm_refused "token with capitals" "invalid join token"
[[ ! -e $s/join ]] || fail "kubeadm.sh agent: an invalid join token file was left"
# No token file: refused (the harness writes one; this case runs without it).
rm -f "$s/join" "$s/sudo.log"
printf 'cat %s\n' "$s/join" >"$s/sudo-allow"
cat "$guest/common.sh" "$guest/kubeadm.sh" >"$t/script"
rc=0
env PATH="$t/bin:$PATH" STATE="$s" FLAMINIO_SCRIPT_TEST=1 JOIN_FILE="$s/join" NODE_NAME=fl-a NODE_IP=10.77.0.1 \
    SERVER_IP=10.77.0.3 bash "$t/script" agent >/dev/null 2>"$t/err" || rc=$?
rm -f "$s/sudo-allow"
kubeadm_refused "agent without a join token file" "no join token"
echo loaded >"$s/k3s-agent.LoadState"
kubeadm server; kubeadm_refused "a k3s agent installed" "remove k3s first"
rm "$s/k3s-agent.LoadState"
echo "/dev/ublkb3 / /var/lib/kubelet/plugins/kubernetes.io/csi/csi.flaminio.io/abc/globalmount" >"$s/mounts"
kubeadm uninstall; kubeadm_refused "uninstall under a filesystem volume" "Flaminio volume is mounted"
echo "udev /ublkb0 /var/lib/kubelet/pods/u/volumeDevices/kubernetes.io~csi/pv" >"$s/mounts"
kubeadm uninstall; kubeadm_refused "uninstall under a raw-block publication" "Flaminio volume is mounted"
rm "$s/mounts"
kubeadm bogus; kubeadm_refused "unknown action" "usage"

# The mount check alone: read-only, and closed when findmnt fails.
kubeadm mounts
((rc == 0)) || fail "kubeadm.sh mounts with nothing mounted: exit $rc ($(tail -1 "$t/err"))"
[[ ! -e $s/sudo.log ]] || fail "kubeadm.sh mounts: privileged: $(head -1 "$s/sudo.log")"
echo "/dev/ublkb7[/x] / /var/lib/kubelet/pods/u/volumes/kubernetes.io~csi/pv/mount" >"$s/mounts"
kubeadm mounts; kubeadm_refused "mounts under a volume" "Flaminio volume is mounted"
rm "$s/mounts"
touch "$s/findmnt-fail"
kubeadm mounts; kubeadm_refused "mounts when findmnt fails" "findmnt failed"
kubeadm uninstall; kubeadm_refused "uninstall when findmnt fails" "findmnt failed"
rm "$s/findmnt-fail"

# --- kubeadm.sh kubelet-root: the root tightened, its parents only checked (79-U7b-K-19) ---

# kubelet-root on the case's fake host, sudo running each command (chown a recording stub).
kroot() {
    cat "$guest/common.sh" "$guest/kubeadm.sh" >"$t/script"
    rc=0
    rm -f "$s/chown.log" "$s/no-sudo" "$s/sudo-record"
    env PATH="$t/bin:$PATH" STATE="$s" FLAMINIO_SCRIPT_TEST=1 HOST_ROOT="$s/host" ROOT_UID="$(id -u)" \
        bash "$t/script" kubelet-root >/dev/null 2>"$t/err" || rc=$?
}
# A fresh host whose kubelet root is as upstream's package ships it: 0775, and here not
# root-owned either.
kroot_case() {
    fresh
    kr=$s/host/var/lib/kubelet
    chmod 775 "$kr"
    echo "$kr" >"$s/not-root"
}
# kroot_refused WHAT PATTERN [DIR]: the last kubelet-root refused, saying PATTERN, and changed
# nothing: no chown, and DIR (the root unless given; none if empty) still 0775.
kroot_refused() {
    local d=${3-$kr}
    if ((rc == 0)) || ! grep -qE -- "$2" "$t/err"; then
        fail "kubelet-root: $1: exit $rc, said '$(tail -1 "$t/err")'; want a refusal matching '$2'"
    elif [[ -e $s/chown.log || (-n $d && $(stat -c %a "$d") != 775) ]]; then
        fail "kubelet-root: $1: refused, but changed something: $(cat "$s/chown.log" 2>/dev/null) ${d:+$d mode $(stat -c %a "$d")}"
    fi
}
kroot_case
kroot
if ((rc != 0)); then
    fail "kubelet-root: exit $rc ($(tail -1 "$t/err"))"
else
    [[ $(stat -c %a "$kr") == 755 ]] || fail "kubelet-root: the root left $(stat -c %a "$kr"), want 755"
    [[ $(cat "$s/chown.log" 2>/dev/null) == "chown root:root -- $kr" ]] || fail "kubelet-root: chown $(cat "$s/chown.log" 2>/dev/null)"
    # Again: nothing to change, still accepted.
    kroot
    if ((rc != 0)) || [[ $(stat -c %a "$kr") != 755 ]]; then
        fail "kubelet-root, rerun: exit $rc, mode $(stat -c %a "$kr") ($(tail -1 "$t/err"))"
    fi
fi
# A parent group- or other-writable, or not root-owned: refused, and neither it nor the root
# changed.
for p in / /var /var/lib; do
    for mode in 775 757; do
        kroot_case; chmod "$mode" "$s/host$p"; kroot
        kroot_refused "$p mode $mode" "$s/host$p is owned by uid [0-9]+, mode 0$mode: $rule"
        [[ $(stat -c %a "$s/host$p") == "$mode" ]] || fail "kubelet-root: $p changed to $(stat -c %a "$s/host$p")"
    done
    kroot_case; echo "$s/host$p" >>"$s/not-root"; chmod 2755 "$s/host$p"; kroot
    kroot_refused "$p not root-owned" "$s/host$p is owned by uid 4711, mode 2755: $rule"
done
# A chown that does not take: refused after it.
kroot_case; touch "$s/chown-noop"; kroot
if ((rc == 0)) || ! grep -qE -- "$kr is owned by uid 4711, mode 0755: $rule" "$t/err"; then
    fail "kubelet-root: a chown that does not take: exit $rc, said '$(tail -1 "$t/err")'"
fi
# The root a link or not there: refused, and the link's target not changed.
kroot_case; rmdir "$kr"; mkdir -m 775 "$s/kr"; ln -s "$s/kr" "$kr"; kroot
kroot_refused "the root a link" "$kr is not a directory, or is a symbolic link" "$s/kr"
kroot_case; rmdir "$kr"; kroot
kroot_refused "no root" "$kr is not a directory, or is a symbolic link" ""

# --- kubeadm.sh uninstall, with sudo recording instead of running ---

# uninstall on a fresh fake VM (neither k3s nor kubeadm unless the case adds them).
uninstall_case() {
    fresh
    rm -f "$s/no-sudo"
    touch "$s/sudo-record"
    mkdir -p "$s/k3sbin"
}
# The last uninstall (with sudo recording) refused, saying PATTERN.
uninstall_refused() {
    if ((rc == 0)) || ! grep -qE -- "$2" "$t/err"; then
        fail "uninstall: $1: exit $rc, said '$(tail -1 "$t/err")'; want a refusal matching '$2'"
    fi
}
uninstall_case
kubeadm uninstall
if ((rc != 0)); then
    fail "uninstall with neither k3s nor kubeadm: exit $rc ($(tail -1 "$t/err"))"
else
    grep -qE 'reset|uninstall\.sh' "$s/sudo.log" && fail "uninstall with neither k3s nor kubeadm: ran $(grep -E 'reset|uninstall\.sh' "$s/sudo.log")"
    grep -qx 'rm -f .* /etc/flaminio/kubelet-inventory.json' "$s/sudo.log" || fail "uninstall: the kubelet inventory not removed"
    grep -qx 'rm -rf --one-file-system /etc/kubernetes /var/lib/kubelet /var/lib/etcd .*' "$s/sudo.log" ||
        fail "uninstall: kubeadm's state not removed"
    # What it removes: never Flaminio's state, a disk, or /etc/flaminio beyond the inventory;
    # rm -r only within one filesystem.
    rms=$(grep -E '^(rm|rmdir) ' "$s/sudo.log")
    bad=$(tr ' ' '\n' <<<"$rms" | grep -E '^/var/lib/flaminio|^/dev/|^/etc/flaminio' | grep -vx /etc/flaminio/kubelet-inventory.json)
    [[ -z $bad ]] || fail "uninstall removes $(tr '\n' ' ' <<<"$bad")"
    grep -E '^rm -[a-z]*r' <<<"$rms" | grep -v -- --one-file-system && fail "uninstall: rm -r across filesystems"
fi
# The same, in the script's text: uninstall's rm and findmnt lines (continuations joined).
awk '/^uninstall\(\) \{/ {on = 1} on && /^}/ {on = 0} on' "$guest/kubeadm.sh" | sed -e ':a' -e '/\\$/N; s/\\\n//; ta' |
    grep -E '(^|[^a-z])(rm|rmdir|findmnt) ' >"$t/rm-lines"
[[ -s $t/rm-lines ]] || fail "uninstall: no rm line found in kubeadm.sh"
if grep -E '/var/lib/flaminio|data_disk|/dev/[a-z]|\$disk|/etc/flaminio' "$t/rm-lines" | grep -vE '/dev/null' |
    grep -v '/etc/flaminio/kubelet-inventory.json$'; then
    fail "uninstall's rm or findmnt lines name Flaminio's state or a disk (above)"
fi

# A failing kubeadm reset: refused, with its output.
uninstall_case
printf '#!/bin/sh\necho "reset: diagnostic 4711" >&2\nexit 1\n' >"$s/kubeadm"
chmod +x "$s/kubeadm"
kubeadm uninstall
uninstall_refused "a failing kubeadm reset" "kubeadm reset failed"
grep -q 'reset: diagnostic 4711' "$t/err" || fail "a failing kubeadm reset: its output not shown"
grep -q '^rm -rf --one-file-system /etc/kubernetes' "$s/sudo.log" && fail "a failing kubeadm reset: state removed anyway"
# A failing k3s uninstaller: its output, a warning, and the rest goes on.
uninstall_case
printf '#!/bin/sh\necho "k3s: diagnostic 4712"\nexit 1\n' >"$s/k3sbin/k3s-agent-uninstall.sh"
chmod +x "$s/k3sbin/k3s-agent-uninstall.sh"
kubeadm uninstall
((rc == 0)) || fail "a failing k3s uninstaller: exit $rc ($(tail -1 "$t/err"))"
grep -q 'k3s: diagnostic 4712' "$t/err" || fail "a failing k3s uninstaller: its output not shown"
grep -q 'WARNING:.*k3s-agent-uninstall.sh failed' "$t/err" ||
    fail "a failing k3s uninstaller: no output or warning ($(tr '\n' ';' <"$t/err"))"
# A mount left under the kubelet root after reset, and findmnt failing then: refused.
uninstall_case
echo "tmpfs / /var/lib/kubelet/pods/u/volumes/kubernetes.io~projected/token" >"$s/mounts"
kubeadm uninstall
uninstall_refused "a mount left after reset" "mounts remain under /var/lib/kubelet"
uninstall_case
touch "$s/findmnt-fail-target"
kubeadm uninstall
uninstall_refused "findmnt failing after reset" "findmnt failed"
grep -q '^rm -rf --one-file-system /etc/kubernetes' "$s/sudo.log" && fail "findmnt failing after reset: state removed anyway"

# --- kubeadm.sh token-delete, against a fake kubeadm printing v1.35's token list ---

# The fake records each call's arguments; list or delete fails if the case says so.
token_case() {
    uninstall_case
    cat >"$s/kubeadm" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$STATE/kubeadm.log"
[[ ! -e $STATE/fail-$2 ]] || { echo "kubeadm: $2 diagnostic" >&2; exit 1; }
[[ $* == "token list" ]] || exit 0
cat <<'EOF'
TOKEN                     TTL         EXPIRES                USAGES                   DESCRIPTION                                                EXTRA GROUPS
abcdef.0123456789abcdef   23m         2026-12-10T10:00:00Z   authentication,signing   The default bootstrap token generated by 'kubeadm init'.   system:bootstrappers:kubeadm:default-node-token
x1y2z3.a1b2c3d4e5f6a7b8   59m         2026-12-10T10:36:00Z   authentication,signing   <none>                                                     system:bootstrappers:kubeadm:default-node-token
ABCDEF.0123456789ABCDEF   59m         2026-12-10T10:36:00Z   authentication,signing   <none>                                                     system:bootstrappers:kubeadm:default-node-token
EOF
STUB
    chmod +x "$s/kubeadm"
}
token_case
kubeadm token-delete
((rc == 0)) || fail "token-delete: exit $rc ($(tail -1 "$t/err"))"
[[ $(cat "$s/kubeadm.log" 2>/dev/null) == "token list"$'\n'"token delete abcdef"$'\n'"token delete x1y2z3" ]] ||
    fail "token-delete: kubeadm called with $(tr '\n' ';' <"$s/kubeadm.log" 2>/dev/null), want list, then delete abcdef and x1y2z3"
for op in list delete; do
    token_case
    touch "$s/fail-$op"
    kubeadm token-delete
    uninstall_refused "token-delete, $op fails" "kubeadm token $op.* failed"
    [[ $op == delete ]] || ! grep -q '^token delete' "$s/kubeadm.log" || fail "token-delete, list fails: deleted anyway"
done

# Extract a function from a script: its definition line to its closing brace.
extract_from() {
    awk -v f="$2() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$1"
}

# The pkgs.k8s.io source: refreshed alone, removed once the packages are held (or the install
# fails), and nothing fetched when they already are; host_prereqs drops a leftover one before
# the system's refresh, and applies only its own sysctls.
# The fake host's kubelet root ($a/host/var/lib/kubelet) is as upstream's package ships it, 0775.
apt_case() {
    a=$t/apt.$((n += 1))
    mkdir -p "$a" "$a/host/var/lib/kubelet"
    chmod 755 "$a/host" "$a/host/var" "$a/host/var/lib"
    chmod 775 "$a/host/var/lib/kubelet"
    printf '#!/bin/sh\necho "Kubernetes v1.35.0"\n' >"$a/kubelet"
    chmod +x "$a/kubelet"
    rc=0
    (
        # shellcheck source=/dev/null
        source <(for f in install_kubernetes kubernetes_held host_prereqs trusted_dir tighten_kubelet_root install_all server agent; do
            extract_from "$guest/kubeadm.sh" "$f"
        done | sed "s#/usr/bin/kubelet#$a/kubelet#g")
        log() { :; }
        die() { echo "$*" >&2; exit 1; }
        sudo() {
            echo "sudo $*" >>"$a/calls"
            # test, stat and chmod run on the fake host; any other path tests false. The join
            # file holds a token.
            case $1 in
                test | stat | chmod)
                    if [[ ${*: -1} == "$a"/* ]]; then
                        "$@"
                        return
                    fi
                    [[ $1 != test ]] || return 1
                    ;;
                cat) [[ $2 != "$join_file" ]] || { echo "abcdef.0123456789abcdef sha256:$(printf '%064d' 3)"; return; } ;;
            esac
            [[ ! -e $a/update-fails || $* != *"apt-get update"* ]] || return 100
            # A kill while the packages install.
            [[ ! -e $a/install-killed || $* != *"apt-get install"* ]] || kill -TERM "$BASHPID"
            [[ $* != "apt-mark hold "* ]] || touch "$a/held"
            [[ $1 != tee ]] || cat >/dev/null
        }
        curl() { echo "curl $*" >>"$a/calls"; }
        gpg() { [[ $* != *--show-keys* ]] || echo "fpr:::::::::DE15B14486CD377B9E876E1A234654DA9A296436:"; }
        # Once held by the install, every package at its pin; before, as $a/dpkg says (the
        # first line "PACKAGE STATUS VERSION" for it; none, or "-": not installed).
        dpkg-query() {
            local p=${*: -1} line
            if [[ -e $a/held ]]; then
                [[ $p == kubernetes-cni ]] && echo "hi 1.8.0-1.1" || echo "hi 1.35.0-1.1"
                return
            fi
            line=$(awk -v p="$p" '$1 == p {print $2 " " $3; exit}' "$a/dpkg" 2>/dev/null)
            [[ -n $line && $line != "- "* ]] || return 1
            printf '%s' "$line"
        }
        swapon() { :; }
        # shellcheck disable=SC2034 # read by the extracted functions
        apt_list=/etc/apt/sources.list.d/flaminio-kubernetes.list apt_pin=/etc/apt/preferences.d/flaminio-kubernetes apt_wait=DPkg::Lock::Timeout=600
        # shellcheck disable=SC2034
        keyring=/etc/apt/keyrings/flaminio-kubernetes.gpg packages=(kubeadm kubelet kubectl cri-tools kubernetes-cni)
        # lib.sh's phys_env reads them too: set in this subshell only, on purpose.
        # shellcheck disable=SC2034,SC2030
        KUBERNETES_VERSION=v1.35.0 KUBERNETES_CNI_VERSION=1.8.0 KUBERNETES_APT_KEY_FPR=DE15B14486CD377B9E876E1A234654DA9A296436
        # shellcheck disable=SC2034
        host_root=$a/host root_uid=$(id -u) admin=/etc/kubernetes/admin.conf join_file=/run/flaminio-kubeadm-join \
            cri=unix:///run/containerd/containerd.sock ip4='^[0-9.]+$'
        eval "$1"
    ) 2>"$a/err" || rc=$?
}
# The line of the first call in $a/calls matching a fixed string (0 if none).
apt_at() { grep -nF -- "$1" "$a/calls" | head -1 | cut -d: -f1 | grep . || echo 0; }
list=/etc/apt/sources.list.d/flaminio-kubernetes.list
apt_case install_kubernetes
((rc == 0)) || fail "install_kubernetes: exit $rc ($(tail -1 "$a/err"))"
# Every apt-get call waits for the dpkg lock instead of failing on it.
while IFS= read -r l; do
    [[ $l == *'-o "$apt_wait"'* ]] || fail "kubeadm.sh: apt-get without the dpkg lock wait: $l"
done < <(grep -E '^[^#]*apt-get (update|install|purge)' "$guest/kubeadm.sh")
grep -qx 'apt_wait=DPkg::Lock::Timeout=600' "$guest/kubeadm.sh" || fail "kubeadm.sh: apt_wait changed"
update=$(apt_at "sudo NEEDRESTART_SUSPEND=1 apt-get update -qq -o Dir::Etc::sourcelist=$list -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0")
((update > 0)) || fail "install_kubernetes: pkgs.k8s.io not refreshed alone ($(grep 'apt-get update' "$a/calls"))"
[[ $(grep -c 'apt-get update' "$a/calls") == 1 ]] || fail "install_kubernetes: another apt-get update"
((update > $(apt_at "sudo tee $list") && $(apt_at "sudo apt-mark hold") > 0 &&
    $(apt_at "sudo rm -f $list") > $(apt_at "sudo apt-mark hold"))) || fail "install_kubernetes: the source not removed after the hold"
# installed [PACKAGE STATUS VERSION]...: what dpkg reports before the install; every package
# not named is held at its pin.
installed() {
    { printf '%s\n' "$@"; printf '%s hi 1.35.0-1.1\n' kubeadm kubelet kubectl cri-tools; echo "kubernetes-cni hi 1.8.0-1.1"; } >"$a/dpkg"
}
apt_case 'installed; install_kubernetes'
((rc == 0)) || fail "install_kubernetes, held: exit $rc ($(tail -1 "$a/err"))"
grep -qE 'curl|apt-get|tee' "$a/calls" && fail "install_kubernetes, held: fetched $(grep -E 'curl|apt-get|tee' "$a/calls" | head -1)"
# One package not held, one held at another version, kubernetes-cni missing: fetched, installed
# and held, and the source removed after.
for state in "kubelet ii 1.35.0-1.1" "kubectl hi 1.34.2-1.1" "kubernetes-cni - -"; do
    apt_case 'installed "$state"; install_kubernetes'
    ((rc == 0)) || fail "install_kubernetes, $state: exit $rc ($(tail -1 "$a/err"))"
    tee_=$(apt_at "sudo tee $list") update=$(apt_at "apt-get update") install=$(apt_at "apt-get install") hold=$(apt_at "sudo apt-mark hold")
    if (($(apt_at curl) == 0 || tee_ == 0 || update < tee_ || install < update || hold < install || $(apt_at "sudo rm -f $list") < hold)); then
        fail "install_kubernetes, $state: not fetched, installed and held ($(tr '\n' ';' <"$a/calls" 2>/dev/null))"
    fi
    grep -qF 'apt-get install -y -qq --allow-change-held-packages kubeadm kubelet kubectl cri-tools kubernetes-cni' "$a/calls" ||
        fail "install_kubernetes, $state: not every package installed"
done
# Killed while the packages install: the source still removed.
apt_case 'touch "$a/install-killed"; install_kubernetes'
((rc != 0)) || fail "install_kubernetes, killed: exit 0"
(($(apt_at "sudo rm -f $list") > $(apt_at "apt-get install"))) || fail "install_kubernetes, killed: the source left"
apt_case 'touch "$a/update-fails"; install_kubernetes'
((rc != 0)) || fail "install_kubernetes, refresh fails: exit 0"
grep -q 'apt-get install' "$a/calls" && fail "install_kubernetes, refresh fails: installed anyway"
(($(apt_at "sudo rm -f $list") > $(apt_at "apt-get update"))) || fail "install_kubernetes, refresh fails: the source left"
apt_case host_prereqs
(($(apt_at "sudo rm -f $list") > 0 && $(apt_at "sudo rm -f $list") < $(apt_at "sudo apt-get update -qq"))) ||
    fail "host_prereqs: a leftover pkgs.k8s.io source not removed before the system's refresh"
((rc == 0)) || fail "host_prereqs: exit $rc ($(tail -1 "$a/err"))"
if ! grep -qx 'sudo sysctl --quiet -p /etc/sysctl.d/90-flaminio-k8s.conf' "$a/calls" || grep -q 'sysctl.*--system' "$a/calls"; then
    fail "host_prereqs: sysctl $(grep sysctl "$a/calls")"
fi

# The kubelet root tightened on every install: after a fresh one (the package sets its mode)
# and when the packages are already held (a rerun, or an upgrade done by hand); and in server
# and agent before kubeadm init and join (79-U7b-K-19).
kr_chmod() { apt_at "sudo chmod go-w -- $a/host/var/lib/kubelet"; }
for pre in true installed; do
    held=$([[ $pre == installed ]] && echo "held" || echo "not held")
    apt_case "$pre; install_kubernetes"
    if ((rc != 0)); then
        fail "install_kubernetes, $held: exit $rc ($(tail -1 "$a/err"))"
    elif (($(kr_chmod) == 0 || $(kr_chmod) < $(apt_at "sudo apt-mark hold"))) ||
        (($(apt_at "sudo chown root:root -- $a/host/var/lib/kubelet") == 0)) ||
        [[ $(stat -c %a "$a/host/var/lib/kubelet") != 755 ]]; then
        fail "install_kubernetes, $held: the kubelet root not tightened after the install ($(grep -E 'chmod|chown' "$a/calls" | tr '\n' ';'))"
    fi
    for role in server:init agent:join; do
        apt_case "valid_pins() { :; }; no_k3s() { :; }; install_containerd() { :; }; valid_node() { :; }; init_config() { :; }
            k() { [[ \$* != *jsonpath* ]] || echo '[\"--use-service-account-credentials=true\"]'; }
            NODE_NAME=fl-a NODE_IP=10.77.0.1 SERVER_IP=10.77.0.3 CONTAINERD_VERSION=2.3.8 RUNC_VERSION=v1.5.3
            $pre; ${role%:*}"
        kadm=$(apt_at "sudo kubeadm ${role#*:}")
        if ((rc != 0)); then
            fail "kubeadm.sh ${role%:*}, $held: exit $rc ($(tail -1 "$a/err"))"
        elif ((kadm == 0 || $(kr_chmod) == 0 || $(kr_chmod) > kadm)); then
            fail "kubeadm.sh ${role%:*}, $held: the kubelet root not tightened before kubeadm ${role#*:} ($(tr '\n' ';' <"$a/calls"))"
        fi
    done
done

# The iptables filter: Kubernetes', the CNI plugins' and flannel's rules go; wg0's and
# partition.sh's stay.
cat >"$t/iptables" <<'EOF'
*filter
:INPUT ACCEPT [0:0]
:FORWARD ACCEPT [0:0]
:OUTPUT ACCEPT [0:0]
:KUBE-FIREWALL - [0:0]
:KUBE-SERVICES - [0:0]
:CNI-FORWARD - [0:0]
:FLANNEL-FWD - [0:0]
-A INPUT -i wg0 -m comment --comment flaminio-partition -j DROP
-A INPUT -p udp -m udp --dport 51820 -j ACCEPT
-A INPUT -j KUBE-FIREWALL
-A FORWARD -m comment --comment "CNI firewall plugin rules" -j CNI-FORWARD
-A FORWARD -m comment --comment "flanneld forward" -j FLANNEL-FWD
-A FORWARD -i wg0 -j ACCEPT
-A OUTPUT -o wg0 -m comment --comment flaminio-partition -j DROP
-A KUBE-SERVICES -d 10.96.0.1/32 -j ACCEPT
COMMIT
*nat
:POSTROUTING ACCEPT [0:0]
:FLANNEL-POSTRTG - [0:0]
-A POSTROUTING -m comment --comment "flanneld masq" -j FLANNEL-POSTRTG
-A POSTROUTING -s 10.244.0.0/16 -d 10.244.0.0/16 -m comment --comment "flanneld masq" -j RETURN
COMMIT
EOF
(
    # shellcheck source=/dev/null
    source <(extract_from "$guest/kubeadm.sh" kube_rules_filter)
    kube_rules_filter <"$t/iptables" >"$t/iptables.out"
)
cat >"$t/iptables.want" <<'EOF'
*filter
:INPUT ACCEPT [0:0]
:FORWARD ACCEPT [0:0]
:OUTPUT ACCEPT [0:0]
-A INPUT -i wg0 -m comment --comment flaminio-partition -j DROP
-A INPUT -p udp -m udp --dport 51820 -j ACCEPT
-A FORWARD -i wg0 -j ACCEPT
-A OUTPUT -o wg0 -m comment --comment flaminio-partition -j DROP
COMMIT
*nat
:POSTROUTING ACCEPT [0:0]
COMMIT
EOF
diff "$t/iptables.want" "$t/iptables.out" >/dev/null || fail "iptables filter: $(diff "$t/iptables.want" "$t/iptables.out" | tr '\n' ';')"

# kubeadm init's configuration: the API server bound and advertised on the overlay, its etcd
# on 127.0.0.1 only, and exactly the two port checks ignored.
(
    # shellcheck source=/dev/null
    source <(extract_from "$guest/kubeadm.sh" init_config)
    # shellcheck source=/dev/null
    source <(extract_from "$guest/kubeadm.sh" kube_proxy_config)
    NODE_IP=10.77.0.3 NODE_NAME=fl-w KUBERNETES_VERSION=v1.35.0 cri=unix:///run/containerd/containerd.sock init_config
) >"$t/init.yaml"
want_line() { grep -qxF -- "$1" "$t/init.yaml" || fail "init config: no line '$1'"; }
want_line "  advertiseAddress: 10.77.0.3"
want_line "    - {name: bind-address, value: 10.77.0.3}"
want_line "controlPlaneEndpoint: 10.77.0.3:6443"
want_line "    - {name: node-ip, value: 10.77.0.3}"
[[ $(grep -c ignorePreflightErrors "$t/init.yaml") == 1 ]] && want_line "  ignorePreflightErrors: [Port-2379, Port-2380]"
[[ $(grep -c ignorePreflightErrors "$t/init.yaml") == 1 ]] || fail "init config: more than one ignorePreflightErrors"
urls=$(awk '/^etcd:/ {on = 1} on' "$t/init.yaml" | grep -oE 'https?://[^", }]*')
if [[ $(wc -l <<<"$urls") != 5 ]] || grep -qvE '^https://127\.0\.0\.1:23(79|80)$' <<<"$urls"; then
    fail "init config: etcd URLs $(tr '\n' ' ' <<<"$urls")"
fi
for k in listen-client-urls advertise-client-urls listen-peer-urls initial-advertise-peer-urls initial-cluster; do
    grep -qE "^      - \{name: $k, value: \"[^\"]*https://127\.0\.0\.1:23(79|80)\"\}$" "$t/init.yaml" || fail "init config: etcd's $k not on 127.0.0.1"
done
grep -E 'https?://' "$t/init.yaml" | grep -v '127\.0\.0\.1' && fail "init config: a URL off 127.0.0.1 (above)"
# kube-proxy (79-U7b-P-16): no host-wide sysctl changed, NodePorts on the overlay only, its
# endpoints on loopback.
for l in "kind: KubeProxyConfiguration" "  localhostNodePorts: false" "  maxPerCore: 0" "  tcpEstablishedTimeout: 0s" \
    "  tcpCloseWaitTimeout: 0s" "  udpTimeout: 0s" "  udpStreamTimeout: 0s" "nodePortAddresses: [10.77.0.0/24]" "healthzBindAddress: 127.0.0.1:10256" \
    "metricsBindAddress: 127.0.0.1:10249" "clusterCIDR: 10.244.0.0/16"; do
    want_line "$l"
done
[[ $(grep -c '^---$' "$t/init.yaml") == 2 ]] || fail "init config: not three documents"
# kubeadm.sh kube-proxy on a running cluster: the ConfigMap replaced and the DaemonSet restarted
# only when it differs, then checked. kp CURRENT [patch-ignored]: exit status; calls in $t/kp.calls.
# kp CURRENT [ANNOTATION]: the DaemonSet's Pods annotated with ANNOTATION (none by default).
kp() {
    printf '%s\n' "$1" >"$t/kp.cm"
    printf '%s' "${2:-}" >"$t/kp.ds"
    : >"$t/kp.calls"
    (
        # shellcheck source=/dev/null
        source <(extract_from "$guest/kubeadm.sh" kube_proxy_config)
        # shellcheck source=/dev/null
        source <(extract_from "$guest/kubeadm.sh" kube_proxy)
        log() { :; }
        die() { echo "$*" >&2; exit 1; }
        # KP_BADSUM: sha256sum prints what is no digest.
        sha256sum() { if [[ -n ${KP_BADSUM:-} ]]; then echo '"}} -'; else command sha256sum "$@"; fi; }
        k() {
            echo "k $*" >>"$t/kp.calls"
            case "$*" in
                *"get configmap kube-proxy"*) cat "$t/kp.cm" ;;
                *"get daemonset kube-proxy"*) cat "$t/kp.ds" ;;
                *"patch configmap kube-proxy --type merge -p "*)
                    [[ -z ${KP_IGNORE:-} ]] || return 0
                    python3 -c 'import json, sys; print(json.loads(sys.argv[1])["data"]["config.conf"], end="")' "${*: -1}" >"$t/kp.cm" ;;
                *"patch daemonset kube-proxy --type merge -p "*)
                    [[ -z ${KP_IGNORE_DS:-} ]] || return 0
                    python3 -c 'import json, sys; print(json.loads(sys.argv[1])["spec"]["template"]["metadata"]["annotations"]["flaminio.io/kube-proxy-config"], end="")' \
                        "${*: -1}" >"$t/kp.ds" ;;
            esac
        }
        kube_proxy
    ) 2>/dev/null
}
# shellcheck source=/dev/null
kp_want=$(source <(extract_from "$guest/kubeadm.sh" kube_proxy_config) && kube_proxy_config)
kp_sum=$(printf '%s\n' "$kp_want" | sha256sum | cut -d' ' -f1)
kp "mode: \"\"" || fail "kube-proxy: a differing configuration not replaced"
grep -q 'patch daemonset kube-proxy' "$t/kp.calls" || fail "kube-proxy: not restarted after the change"
[[ $(cat "$t/kp.cm") == "$kp_want" && $(cat "$t/kp.ds") == "$kp_sum" ]] || fail "kube-proxy: the ConfigMap or the Pods' annotation is not the lab's"
kp "$kp_want" "$kp_sum" || fail "kube-proxy: the lab's configuration refused"
grep -q 'patch' "$t/kp.calls" && fail "kube-proxy: patched or restarted though unchanged"
KP_IGNORE=1 kp "mode: \"\"" && fail "kube-proxy: a patch that did not take passed"
KP_IGNORE_DS=1 kp "$kp_want" && fail "kube-proxy: a restart that did not take passed"
# Only a hex digest goes into the JSON patch.
KP_BADSUM=1 kp "$kp_want" && fail "kube-proxy: a digest that is none passed"
grep -q 'patch daemonset' "$t/kp.calls" && fail "kube-proxy: a digest that is none put into the patch"
# Interrupted after the ConfigMap's patch, before the restart: the next run restarts.
kp "$kp_want" || fail "kube-proxy, interrupted before the restart: refused"
grep -q 'patch configmap' "$t/kp.calls" && fail "kube-proxy, interrupted before the restart: patched again"
grep -q 'patch daemonset kube-proxy' "$t/kp.calls" || fail "kube-proxy, interrupted before the restart: not restarted"
# Restarted on another configuration earlier: restarted again.
kp "$kp_want" "$(printf '%064d' 1)" || fail "kube-proxy, another configuration's Pods: refused"
grep -q 'patch daemonset kube-proxy' "$t/kp.calls" || fail "kube-proxy, another configuration's Pods: not restarted"
awk '/^kube_proxy\(\) \{/ {on = 1} on && /mktemp/ {found = 1} /^}/ {on = 0} END {exit !found}' "$guest/kubeadm.sh" &&
    fail "kube-proxy: a temporary file (left behind on a refusal)"

# --- k3s.sh: refuses where the lab's kubeadm is ---

k3s() {
    cat "$guest/common.sh" "$guest/k3s.sh" >"$t/script"
    rc=0
    touch "$s/no-sudo"
    rm -f "$s/sudo.log"
    env PATH="$t/bin:$PATH" STATE="$s" FLAMINIO_SCRIPT_TEST=1 KUBELET_BIN="$s/usr-bin-kubelet" KUBERNETES_DIR="$s/etc-kubernetes" \
        K3S_VERSION=v1.31.4+k3s1 NODE_IP=10.77.0.1 SERVER_IP=10.77.0.10 TOKEN=x bash "$t/script" "$@" >/dev/null 2>"$t/err" || rc=$?
}
fresh
k3s agent
[[ $rc == 99 && -e $s/sudo.log ]] || fail "k3s.sh agent on a VM without kubeadm: exit $rc, want it to reach sudo ($(tail -1 "$t/err"))"
touch "$s/usr-bin-kubelet"
k3s server; kubeadm_refused "k3s.sh server where /usr/bin/kubelet is" "k8s-uninstall"
k3s agent; kubeadm_refused "k3s.sh agent where /usr/bin/kubelet is" "k8s-uninstall"
rm "$s/usr-bin-kubelet"
mkdir "$s/etc-kubernetes"
k3s agent; kubeadm_refused "k3s.sh agent where /etc/kubernetes is" "k8s-uninstall"
rmdir "$s/etc-kubernetes"
echo loaded >"$s/kubelet.LoadState"
k3s server; kubeadm_refused "k3s.sh server where the kubelet unit is" "k8s-uninstall"
rm "$s/kubelet.LoadState"

# --- lab.sh's helpers ---

export LOCAL_STATE_DIR=$t/lab
# shellcheck source=../lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"
extract() {
    awk -v f="$1() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/lab.sh"
}
for f in cmd_k8s k8s_join_abort k8s_env demo_active kubectl_lab cmd_csi csi_install csi_workloads csi_admission_manifest csi_planned_workloads; do
    # shellcheck source=/dev/null
    source <(extract "$f")
    declare -F "$f" >/dev/null || {
        echo "FAIL: $f not found in lab.sh"
        exit 1
    }
done
export KUBECTL_W=kubectl
rec() { echo "$*" >>"$w/calls"; }
# The fake lab: every remote call recorded; the token and the Nodes' kubelet version from $w.
run_on_vm() {
    local vm=$1 script=${2##*/}
    shift 2
    rec "run_on_vm $vm $script $* ENV ${ENV_VARS:-}"
    case "$script $1" in
        "kubeadm.sh token") cat "$w/token" ;;
        "kubeadm.sh agent") [[ ! -e $w/agent-fails-$vm ]] ;;
        "kubeadm.sh mounts") [[ ! -e $w/mounted-$vm ]] ;;
        "kubeadm.sh kubelet-root") [[ ! -e $w/kubelet-root-fails-$vm ]] ;;
        "kubelet-inventory.sh write") echo "{}" ;;
    esac
}
# What goes to the join token file arrives on stdin; it is kept per VM.
vssh() {
    rec "vssh $*"
    [[ $* != *"/dev/stdin /run/flaminio-kubeadm-join"* ]] || cat >"$w/stdin-$1"
    [[ ! -e $w/stdin-fails-$1 || $* != *"/dev/stdin /run/flaminio-kubeadm-join"* ]]
}
kubectl_w() {
    rec "kubectl $*"
    case "$*" in
        "get nodes --no-headers") printf 'fl-a Ready\nfl-b Ready\nfl-w Ready\n' ;;
        "get node "*" -o jsonpath={.status.nodeInfo.kubeletVersion}") cat "$w/version" ;;
        "get pod -n kube-system kube-controller-manager-fl-w -o jsonpath={.spec.containers[0].command}") cat "$w/kcm" ;;
        "get pods,daemonsets,"*) echo '{"kind":"List","items":[]}' ;;
        "apply --dry-run=client -o json -f -") cat ;;
    esac
}
# The applied manifests, in order.
kubectl_apply() {
    applies=$((${applies:-0} + 1))
    cat >"$w/applied.$applies"
    rec "apply $applies"
}
render() { echo "kind: Driver $CSI_IMAGE $META_ENDPOINTS"; }
render_csi_placeholder() { echo "kind: Placeholder"; }
meta_endpoints() { echo 10.77.0.1:2379; }
# The line of the first call matching a pattern (0 if none).
at() { grep -nE -- "$1" "$w/calls" | head -1 | cut -d: -f1 | grep . || echo 0; }
# run WHAT RC CODE: CODE in a subshell (die exits) exits RC.
run() {
    w=$t/lab.$((n += 1))
    mkdir -p "$w"
    echo "abcdef.0123456789abcdef sha256:$(printf '%064d' 3)" >"$w/token"
    echo v1.35.0 >"$w/version"
    echo '["kube-controller-manager","--use-service-account-credentials=true"]' >"$w/kcm"
    what=$1
    rc=0
    (eval "$3") </dev/null >"$w/out" 2>"$w/err" || rc=$?
    ((rc == $2)) || fail "$what: exit $rc, want $2 ($(tail -1 "$w/err"))"
}
called() {
    local found=0
    grep -qE -- "$1" "$w/calls" 2>/dev/null && found=1
    if [[ ${2:-} == no ]] && ((found)); then fail "$what: called $(grep -E -- "$1" "$w/calls" | head -1)"; fi
    if [[ ${2:-} != no ]] && ((!found)); then fail "$what: no call matching '$1'"; fi
}

run "k8s: unknown action" 1 'cmd_k8s bogus'
called . no
run "k8s up: an extra argument" 1 'cmd_k8s up a'
called . no
run "k8s uninstall: no CONFIRM" 1 'CONFIRM= cmd_k8s uninstall'
called . no
run "k8s uninstall" 0 'touch "$LOCAL_STATE_DIR/kubeconfig"; CONFIRM=yes cmd_k8s uninstall'
called "run_on_vm fl-a kubeadm.sh uninstall"
called "run_on_vm fl-b kubeadm.sh uninstall"
called "run_on_vm fl-w kubeadm.sh uninstall"
# Every VM's mount check before any VM's uninstall.
for vm in fl-a fl-b fl-w; do
    (($(at "run_on_vm $vm kubeadm.sh mounts") > 0 && $(at "run_on_vm $vm kubeadm.sh mounts") < $(at "kubeadm.sh uninstall"))) ||
        fail "k8s uninstall: $vm's mount check not before the first uninstall"
done
[[ ! -e $LOCAL_STATE_DIR/kubeconfig ]] || fail "k8s uninstall: the kubeconfig kept"
run "k8s uninstall: a volume mounted on fl-w" 1 'touch "$w/mounted-fl-w"; CONFIRM=yes cmd_k8s uninstall'
called "kubeadm.sh uninstall" no
# While the demo is active, its kubeconfig stays.
run "k8s uninstall: demo active" 0 'mkdir -p "$LOCAL_STATE_DIR/demo"; touch "$LOCAL_STATE_DIR/demo/active" "$LOCAL_STATE_DIR/kubeconfig"
    CONFIRM=yes cmd_k8s uninstall'
[[ -e $LOCAL_STATE_DIR/kubeconfig ]] || fail "k8s uninstall: the demo's kubeconfig removed"
rm -f "$LOCAL_STATE_DIR/demo/active" "$LOCAL_STATE_DIR/kubeconfig"
run "k8s up" 0 'cmd_k8s up'
called "run_on_vm fl-w kubeadm.sh server ENV .*NODE_NAME=fl-w NODE_IP=10.77.0.3"
called "run_on_vm fl-w kubeadm.sh cni ENV FLANNEL_VERSION=v"
called "run_on_vm fl-a kubeadm.sh agent ENV .*KUBERNETES_VERSION=v1.35.0 .*NODE_NAME=fl-a NODE_IP=10.77.0.1 SERVER_IP=10.77.0.3 "
called "run_on_vm fl-b kubelet-inventory.sh write ENV NODE_NAME=fl-b KUBELET_SHA256=[0-9a-f]{64}"
# The token never on a command line: over stdin into the root-only file, before each join;
# every bootstrap token deleted after the last.
called "0123456789abcdef" no
for vm in fl-a fl-b; do
    [[ $(cat "$w/stdin-$vm" 2>/dev/null) == "abcdef.0123456789abcdef sha256:$(printf '%064d' 3)" ]] ||
        fail "k8s up: $vm did not get the join token on stdin"
    (($(at "vssh $vm sudo install -m 600 /dev/stdin /run/flaminio-kubeadm-join") > 0 &&
        $(at "vssh $vm sudo install -m 600 /dev/stdin /run/flaminio-kubeadm-join") < $(at "run_on_vm $vm kubeadm.sh agent"))) ||
        fail "k8s up: $vm's join token not written before its join"
    (($(at "run_on_vm $vm kubeadm.sh agent") < $(at "run_on_vm fl-w kubeadm.sh token-delete"))) ||
        fail "k8s up: bootstrap tokens not deleted after $vm joined"
done
for bad in 'abcdef.0123456789abcdef sha256:0; touch /x' '$(id) sha256:0' 'abcdef.0123456789abcdef'; do
    run "k8s up: join token '$bad'" 1 'printf "%s\n" "$bad" >"$w/token"; cmd_k8s up'
    called "kubeadm.sh agent" no
    called "run_on_vm fl-w kubeadm.sh token-delete"
done
run "k8s up: kubeadm token fails" 1 'rm "$w/token"; cmd_k8s up'
called "kubeadm.sh agent" no
called "run_on_vm fl-w kubeadm.sh token-delete"
# A failed join, or a failed pass of the token: the VM's join file removed, every bootstrap
# token deleted, and no later VM joined.
for f in agent-fails stdin-fails; do
    run "k8s up: fl-a's $f" 1 'touch "$w/$f-fl-a"; cmd_k8s up'
    called "run_on_vm fl-w kubeadm.sh token-delete"
    called "vssh fl-a sudo rm -f /run/flaminio-kubeadm-join"
    called "kubeadm.sh agent ENV .*NODE_NAME=fl-b" no
    (($(at "run_on_vm fl-w kubeadm.sh token-delete") > $(at "vssh fl-a sudo install -m 600 /dev/stdin"))) ||
        fail "k8s up: fl-a's $f: tokens not deleted after the failure"
    called "kubectl get nodes" no
done
for v in v1.35.0+k3s1 v1.35.1 v1.36.5+k3s1 ""; do
    run "k8s inventory: Node reports '$v'" 1 'echo "$v" >"$w/version"; cmd_k8s inventory'
    called "kubelet-inventory.sh" no
done
# Each data node's kubelet root tightened before its inventory is written, by k8s up and by
# k8s inventory (79-U7b-K-19); a refusal there writes no inventory for that node.
for c in up inventory; do
    run "k8s $c" 0 'cmd_k8s $c'
    for vm in fl-a fl-b; do
        root_=$(at "run_on_vm $vm kubeadm.sh kubelet-root")
        ((root_ > 0 && root_ < $(at "run_on_vm $vm kubelet-inventory.sh write"))) ||
            fail "k8s $c: $vm's kubelet root not tightened before its inventory"
    done
done
rm -f "$LOCAL_STATE_DIR"/csi-install/inventory-*.json
run "k8s inventory: fl-b's kubelet root refused" 1 'touch "$w/kubelet-root-fails-fl-b"; cmd_k8s inventory'
called "kubelet-inventory.sh write ENV NODE_NAME=fl-b" no
[[ ! -e $LOCAL_STATE_DIR/csi-install/inventory-fl-b.json ]] || fail "k8s inventory: fl-b's kubelet root refused, but its inventory written"

# The install: the check passes before anything is applied, then the policy, then the driver.
run "csi install" 0 'python3() { rec "check $*"; }; csi_install docker.io/flaminio/csi:dev-1'
(($(at "^check .*csi-install-check.py") > 0 && $(at "^check ") < $(at "^apply "))) || fail "csi install: applied before the check"
if ! cmp -s "$w/applied.1" "$LOCAL_STATE_DIR/csi-install/admission.yaml" || ! cmp -s "$w/applied.2" "$LOCAL_STATE_DIR/csi-install/driver.yaml" ||
    [[ -e $w/applied.3 ]]; then
    fail "csi install: not the policy, then the driver"
fi
run "csi install: the check refuses" 1 'python3() { rec "check $*"; return 1; }; csi_install docker.io/flaminio/csi:dev-1'
called "^apply " no
run "csi install: no controller identity" 1 'echo "[\"kube-controller-manager\"]" >"$w/kcm"; python3() { rec "check"; }; csi_install x'
called "^(apply|check)" no
# The undeploy: the driver, then the binding, the policy and its ConfigMap, in that order.
run "csi undeploy" 0 'cmd_csi undeploy'
driver=$(at "vssh fl-w kubectl delete --ignore-not-found -f -") binding=$(at "delete validatingadmissionpolicybinding flaminio-csi-node-paths")
policy=$(at "delete validatingadmissionpolicy flaminio-csi-node-paths") params=$(at "delete configmap -n flaminio-system flaminio-csi-admission")
((driver > 0 && driver < binding && binding < policy && policy < params)) ||
    fail "csi undeploy: order driver $driver, binding $binding, policy $policy, ConfigMap $params"

# The admission manifest: the shipped file with only the exemptions line filled in.
run "admission manifest" 0 'csi_admission_manifest'
[[ $(diff "$REPO_ROOT/deploy/csi/admission.yaml" "$w/out" | grep -c '^[<>]') == 2 ]] ||
    fail "admission manifest: more than the exemptions line changed"
grep -qx '  exemptions: "kube-system/kube-proxy,kube-flannel/flannel"' "$w/out" || fail "admission manifest: exemptions not set"
run "admission manifest, none" 0 'CSI_ADMISSION_EXEMPTIONS= csi_admission_manifest'
cmp -s "$REPO_ROOT/deploy/csi/admission.yaml" "$w/out" || fail "admission manifest, none: not the shipped file"
# lab.conf: set but empty means none; unset, the audited list.
run "lab.conf, exemptions empty" 0 'export CSI_ADMISSION_EXEMPTIONS=; source "$SCRIPTS/lab.conf"; csi_admission_manifest'
cmp -s "$REPO_ROOT/deploy/csi/admission.yaml" "$w/out" || fail "lab.conf, exemptions empty: not the shipped file"
run "lab.conf, exemptions unset" 0 'unset CSI_ADMISSION_EXEMPTIONS; source "$SCRIPTS/lab.conf"; echo "$CSI_ADMISSION_EXEMPTIONS"'
[[ $(cat "$w/out") == kube-system/kube-proxy,kube-flannel/flannel ]] || fail "lab.conf, exemptions unset: '$(cat "$w/out")'"
for bad in flaminio-system/x a/b,a/b 'a/b,' ,a/b a/b,,c/d A/b 'a/b|c' 'a/b"' 'a/b c/d' '*/b' a 'a/b/c' -a/b; do
    run "admission manifest, exemptions '$bad'" 1 'CSI_ADMISSION_EXEMPTIONS=$bad csi_admission_manifest'
done

# The planned workloads: the installed node DaemonSet and the Pods it controls go; a Pod with
# the node's identity it does not control stays, as does every other workload.
cat >"$t/workloads.json" <<'EOF'
{"kind":"List","items":[
 {"kind":"DaemonSet","metadata":{"namespace":"flaminio-system","name":"flaminio-csi-node","uid":"u1"}},
 {"kind":"Pod","metadata":{"namespace":"flaminio-system","name":"owned","ownerReferences":[{"apiVersion":"apps/v1","kind":"DaemonSet","name":"flaminio-csi-node","uid":"u1","controller":true}]}},
 {"kind":"Pod","metadata":{"namespace":"flaminio-system","name":"forged","ownerReferences":[{"apiVersion":"apps/v1","kind":"DaemonSet","name":"flaminio-csi-node","uid":"u2","controller":true}]}},
 {"kind":"Pod","metadata":{"namespace":"flaminio-system","name":"notcontroller","ownerReferences":[{"apiVersion":"apps/v1","kind":"DaemonSet","name":"flaminio-csi-node","uid":"u1","controller":false}]}},
 {"kind":"Pod","metadata":{"namespace":"flaminio-system","name":"bare"},"spec":{"serviceAccountName":"flaminio-csi-node"}},
 {"kind":"DaemonSet","metadata":{"namespace":"tenant","name":"flaminio-csi-node","uid":"u3"}},
 {"kind":"DaemonSet","metadata":{"namespace":"kube-system","name":"kube-proxy","uid":"u4"}}
]}
EOF
run "planned workloads" 0 'csi_planned_workloads <"$t/workloads.json"'
[[ $(jq -c '[.items[] | "\(.metadata.namespace)/\(.metadata.name)"]' "$w/out") == \
    '["flaminio-system/forged","flaminio-system/notcontroller","flaminio-system/bare","tenant/flaminio-csi-node","kube-system/kube-proxy"]' ]] ||
    fail "planned workloads: $(jq -c '[.items[].metadata.name]' "$w/out")"

# --- demo/reset.sh: RESTORE_LAB_K8S=1 restores the kubeadm lab ---

# A copy of scripts/ with lab.sh a fake that records its calls; ssh fails, and is recorded.
r=$t/reset
mkdir -p "$r/scripts/demo" "$r/bin"
cp "$SCRIPTS/lib.sh" "$SCRIPTS/lab.conf" "$r/scripts/"
cp "$SCRIPTS/demo/reset.sh" "$SCRIPTS/demo/common.sh" "$r/scripts/demo/"
printf '#!/usr/bin/env bash
echo "CONFIRM=${CONFIRM:-} $*" >>"%s/calls"
' "$r" >"$r/scripts/lab.sh"
printf '#!/bin/sh
echo "ssh $*" >>"%s/calls"
exit 255
' "$r" >"$r/bin/ssh"
chmod +x "$r/scripts/lab.sh" "$r/bin/ssh"
reset_() {
    rc=0
    env -u LOCAL_STATE_DIR -u DEMO_DIR -u CONFIRM PATH="$r/bin:$PATH" RESTORE_LAB_K8S=1 bash "$r/scripts/demo/reset.sh" >/dev/null 2>"$t/err" ||
        rc=$?
}
# No demo marker: refused, nothing called.
reset_
if ((rc == 0)) || ! grep -q 'no demo was active' "$t/err" || [[ -e $r/calls ]]; then
    fail "reset.sh RESTORE_LAB_K8S=1 without a demo: exit $rc, calls $(tr '\n' ';' <"$r/calls" 2>/dev/null) ($(tail -1 "$t/err"))"
fi
rm -f "$r/calls"
# The demo active (the copy's default state directory): restored, the marker cleared.
mkdir -p "$r/.lab/demo"
touch "$r/.lab/demo/active"
reset_
((rc == 0)) || fail "reset.sh RESTORE_LAB_K8S=1: exit $rc ($(tail -1 "$t/err"))"
[[ $(cat "$r/calls" 2>/dev/null) == "CONFIRM=yes k8s uninstall"$'\n'"CONFIRM= k8s up" ]] ||
    fail "reset.sh RESTORE_LAB_K8S=1: calls $(tr '\n' ';' <"$r/calls" 2>/dev/null), want k8s uninstall (CONFIRM=yes), then k8s up"
[[ ! -e $r/.lab/demo/active ]] || fail "reset.sh RESTORE_LAB_K8S=1: the demo marker kept"
grep -q 'k3s' "$t/err" && fail "reset.sh RESTORE_LAB_K8S=1 still speaks of k3s: $(grep k3s "$t/err")"

((failed == 0)) || exit 1
echo "lab-kubernetes-test: ok"
