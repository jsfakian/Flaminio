#!/usr/bin/env bash
# Checks the lab's upstream Kubernetes scripts offline (#79, decisions 79-U7b-K-*):
# - guest/kubelet-inventory.sh, as run_on_vm runs it (common.sh first), against a fake kubelet,
#   unit, /proc and client certificate: its canonical JSON, and a refusal, with nothing
#   written, for every mismatch;
# - guest/kubeadm.sh's refusals before any privileged step (sudo is a stub that fails the case);
# - lab.sh's k8s and CSI install helpers, extracted from lab.sh, against fake VMs: argument
#   validation, the join token's form, the kubelet version gate, the admission exemptions and
#   the planned-workload filter.
# Run by `make lint`.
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
cat >"$t/bin/sudo" <<'STUB'
#!/usr/bin/env bash
[[ ! -e $STATE/no-sudo ]] || { echo "sudo $*" >>"$STATE/sudo.log"; exit 99; }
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
cat >"$t/bin/findmnt" <<'STUB'
#!/usr/bin/env bash
cat "$STATE/mounts" 2>/dev/null || true
STUB
chmod +x "$t/bin"/*

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -keyout "$t/k.pem" -out "$t/node.pem" \
    -subj "/O=system:nodes/CN=system:node:fl-a" 2>/dev/null
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -keyout "$t/k.pem" -out "$t/other.pem" \
    -subj "/O=system:nodes/CN=system:node:fl-b" 2>/dev/null

# A new case: a kubelet that prints exactly v1.35.0, run by its unit as pid 4242 with kubeadm's
# arguments, its certificate fl-a's, and no inventory yet.
n=0
fresh() {
    n=$((n + 1))
    s=$t/inv.$n
    mkdir -p "$s/proc/4242" "$s/root/etc" "$s/kubelet"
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
        INVENTORY="$s/root/etc/flaminio/kubelet-inventory.json" PROC="$s/proc" ROOT_UID="$(id -u)" \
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

# kubelet-inventory.sh accepts --root-dir=/var/lib/kubelet itself.
case_; args /usr/bin/kubelet "--config=$s/kubelet/config.yaml" --root-dir=/var/lib/kubelet; inventory
((rc == 0)) || fail "--root-dir=/var/lib/kubelet: exit $rc ($(tail -1 "$t/err"))"

# --- kubeadm.sh: refusals before any privileged step ---

kubeadm() {
    cat "$guest/common.sh" "$guest/kubeadm.sh" >"$t/script"
    rc=0
    touch "$s/no-sudo"
    rm -f "$s/sudo.log"
    env PATH="$t/bin:$PATH" STATE="$s" KUBERNETES_VERSION="${kv-v1.35.0}" KUBERNETES_CNI_VERSION=1.8.0 \
        KUBERNETES_APT_KEY_FPR=DE15B14486CD377B9E876E1A234654DA9A296436 CONTAINERD_VERSION=2.3.8 \
        CONTAINERD_SHA256="$(printf '%064d' 1)" RUNC_VERSION=v1.5.3 RUNC_SHA256="$(printf '%064d' 2)" \
        NODE_NAME="${kn-fl-a}" NODE_IP="${kip-10.77.0.1}" SERVER_IP=10.77.0.3 TOKEN="${tok-abcdef.0123456789abcdef}" \
        CA_HASH="sha256:$(printf '%064d' 3)" bash "$t/script" "$@" >/dev/null 2>"$t/err" || rc=$?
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
kip=10.77.0.256 kubeadm server; kubeadm_refused "invalid address" "invalid node address"
tok='abcdef.0123456789abcdef --x' kubeadm agent; kubeadm_refused "token with more words" "invalid join token"
tok='ABCDEF.0123456789abcdef' kubeadm agent; kubeadm_refused "token with capitals" "invalid join token"
echo loaded >"$s/k3s-agent.LoadState"
kubeadm server; kubeadm_refused "a k3s agent installed" "remove k3s first"
rm "$s/k3s-agent.LoadState"
echo "/dev/ublkb3 / /var/lib/kubelet/plugins/kubernetes.io/csi/csi.flaminio.io/abc/globalmount" >"$s/mounts"
kubeadm uninstall; kubeadm_refused "uninstall under a filesystem volume" "Flaminio volume is mounted"
echo "udev /ublkb0 /var/lib/kubelet/pods/u/volumeDevices/kubernetes.io~csi/pv" >"$s/mounts"
kubeadm uninstall; kubeadm_refused "uninstall under a raw-block publication" "Flaminio volume is mounted"
rm "$s/mounts"
kubeadm bogus; kubeadm_refused "unknown action" "usage"

# --- lab.sh's helpers ---

export LOCAL_STATE_DIR=$t/lab
# shellcheck source=../lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"
extract() {
    awk -v f="$1() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/lab.sh"
}
for f in cmd_k8s k8s_env csi_admission_manifest csi_planned_workloads; do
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
        "kubelet-inventory.sh write") echo "{}" ;;
    esac
}
vssh() { rec "vssh $*"; }
kubectl_w() {
    rec "kubectl $*"
    case "$*" in
        "get nodes --no-headers") printf 'fl-a Ready\nfl-b Ready\nfl-w Ready\n' ;;
        "get node "*" -o jsonpath={.status.nodeInfo.kubeletVersion}") cat "$w/version" ;;
    esac
}
# run WHAT RC CODE: CODE in a subshell (die exits) exits RC.
run() {
    w=$t/lab.$((n += 1))
    mkdir -p "$w"
    echo "abcdef.0123456789abcdef sha256:$(printf '%064d' 3)" >"$w/token"
    echo v1.35.0 >"$w/version"
    what=$1
    rc=0
    (eval "$3") >"$w/out" 2>"$w/err" || rc=$?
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
run "k8s uninstall" 0 'CONFIRM=yes cmd_k8s uninstall'
called "run_on_vm fl-a kubeadm.sh uninstall"
called "run_on_vm fl-b kubeadm.sh uninstall"
called "run_on_vm fl-w kubeadm.sh uninstall"
run "k8s up" 0 'cmd_k8s up'
called "run_on_vm fl-w kubeadm.sh server ENV .*NODE_NAME=fl-w NODE_IP=10.77.0.3"
called "run_on_vm fl-w kubeadm.sh cni ENV FLANNEL_VERSION=v"
called "run_on_vm fl-a kubeadm.sh agent ENV .*KUBERNETES_VERSION=v1.35.0 .*NODE_NAME=fl-a NODE_IP=10.77.0.1 SERVER_IP=10.77.0.3 TOKEN=abcdef.0123456789abcdef CA_HASH=sha256:0+3 "
called "run_on_vm fl-b kubelet-inventory.sh write ENV NODE_NAME=fl-b KUBELET_SHA256=[0-9a-f]{64}"
for bad in 'abcdef.0123456789abcdef sha256:0; touch /x' '$(id) sha256:0' 'abcdef.0123456789abcdef'; do
    run "k8s up: join token '$bad'" 1 'printf "%s\n" "$bad" >"$w/token"; cmd_k8s up'
    called "kubeadm.sh agent" no
done
for v in v1.35.0+k3s1 v1.35.1 v1.36.5+k3s1 ""; do
    run "k8s inventory: Node reports '$v'" 1 'echo "$v" >"$w/version"; cmd_k8s inventory'
    called "kubelet-inventory.sh" no
done

# The admission manifest: the shipped file with only the exemptions line filled in.
run "admission manifest" 0 'csi_admission_manifest'
[[ $(diff "$REPO_ROOT/deploy/csi/admission.yaml" "$w/out" | grep -c '^[<>]') == 2 ]] ||
    fail "admission manifest: more than the exemptions line changed"
grep -qx '  exemptions: "kube-system/kube-proxy,kube-flannel/flannel"' "$w/out" || fail "admission manifest: exemptions not set"
run "admission manifest, none" 0 'CSI_ADMISSION_EXEMPTIONS= csi_admission_manifest'
cmp -s "$REPO_ROOT/deploy/csi/admission.yaml" "$w/out" || fail "admission manifest, none: not the shipped file"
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

((failed == 0)) || exit 1
echo "lab-kubernetes-test: ok"
