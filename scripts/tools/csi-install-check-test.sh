#!/usr/bin/env bash
# Checks issue #79's CSI node path ownership deployment: the shipped admission policy and node
# RBAC (deploy/csi/), and scripts/csi-install-check.py on disposable fixtures: a good
# installation passes; a competing writer exemption, an overlapping hostPath manager, another
# user of the node identity, a pre-existing tenant violation, a Bidirectional mount outside the
# node plugin, a weakened policy, a node DaemonSet whose --kubelet-root differs from the
# policy's kubeletRoot and one through which anything but the node plugin's kubelet root mount
# reaches the node state fail.
# Standard library only: the validator reads the shipped YAML itself, cross-checked here with
# PyYAML when it is installed (the run says which).
# Run by `make lint`.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
CHECK=$ROOT/scripts/csi-install-check.py
failed=0
fail() {
    echo "FAIL: $*"
    failed=1
}
ok() { echo "ok: $*"; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The shipped policy is fail-closed in every namespace and every container class.
adm=$ROOT/deploy/csi/admission.yaml
for want in 'failurePolicy: Fail' 'validationActions: [Deny]' 'parameterNotFoundAction: Deny' \
    'resources: [pods, pods/ephemeralcontainers]' 'object.spec.initContainers' 'object.spec.ephemeralContainers' \
    "'SYS_ADMIN'" "'SYS_PTRACE'" "'ALL'" "'Bidirectional'" 'object.spec.hostPID' 'has(v.hostPath)' \
    "object.spec.serviceAccountName == 'flaminio-csi-node'" "r.name == 'flaminio-csi-node'"; do
    if grep -qF -- "$want" "$adm"; then ok "admission.yaml has $want"; else fail "admission.yaml lacks $want"; fi
done
# The node plugin's Pods are exempt only as the DaemonSet controller creates them, and never
# for an ephemeral container; only they may use Bidirectional propagation (79-U7b-F-2);
# exempt agents keep off host trees that reach the kubelet root, and the kubelet root they are
# checked against is canonical (79-U7a-R1).
for want in "request.operation != 'CREATE'" "'system:serviceaccount:kube-system:daemon-set-controller', 'system:kube-controller-manager']" \
    "!(has(request.subResource) && request.subResource == 'ephemeralcontainers')" \
    'expression: "variables.nodePod || !variables.bidirectional"' \
    "!(v.hostPath.path in ['/proc', '/sys', '/run', '/var/run', '/var', '/var/lib']) && !v.hostPath.path.startsWith('/proc/')" \
    "!variables.systemAgent || (variables.kubeletRoot.startsWith('/') && variables.kubeletRoot != '/'"; do
    if grep -qF -- "$want" "$adm"; then ok "admission.yaml has $want"; else fail "admission.yaml lacks $want"; fi
done
# The parameters are defined before the binding that needs them, after rbac.yaml's namespace.
order=$(grep -E '^kind: ' "$adm" | tr '\n' ' ')
if [ "$order" = "kind: ValidatingAdmissionPolicy kind: ConfigMap kind: ValidatingAdmissionPolicyBinding " ]; then
    ok "admission.yaml defines the ConfigMap before the binding"
else
    fail "admission.yaml order: $order"
fi
if grep -qE '^[[:space:]]*matchResources:' "$adm"; then fail "admission binding narrows its scope"; else ok "admission binding covers every namespace"; fi
if grep -qE 'kubeletRoot: /var/lib/kubelet$' "$adm" && grep -qE '^  exemptions: ""$' "$adm"; then
    ok "admission parameters default to /var/lib/kubelet and no exemptions"
else
    fail "admission parameters are not the defaults"
fi
# The node plugin's identity is the one the Go profile check requires.
if grep -q 'nodeServiceAccount *= "system:serviceaccount:flaminio-system:flaminio-csi-node"' "$ROOT/control/csi/kubelet_profile.go"; then
    ok "node profile requires the exempt identity"
else
    fail "node profile identity differs from the admission exemption"
fi

# The node ClusterRole is read-only: get nodes; get/list/watch persistent volumes and pods.
role=$(awk '
    $0 == "kind: ClusterRole" {c=1; next}
    c && $0 == "  name: flaminio-csi-node" {on=1; next}
    on && /^---/ {exit}
    on && $0 !~ /^[[:space:]]*#/ {print}
' "$ROOT/deploy/csi/rbac.yaml")
expected='rules:
  - apiGroups: [""]
    resources: [nodes]
    verbs: [get]
  - apiGroups: [""]
    resources: [persistentvolumes, pods]
    verbs: [get, list, watch]'
if [ "$role" = "$expected" ]; then ok "node ClusterRole is the minimal read-only scope"; else fail "node ClusterRole differs: $role"; fi

# Fixtures for the install validator.
# The shipped policy and binding as the API server returns them, with the fields it defaults.
python3 -B - "$CHECK" "$work/policy.json" <<'PY'
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("check", sys.argv[1])
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)
docs = check.read_shipped(check.SHIPPED)
try:
    import yaml
except ImportError:
    yaml = None
if yaml is None:
    print("skip: PyYAML not installed; reader not cross-checked")
elif docs != [d for d in yaml.safe_load_all(open(check.SHIPPED)) if d is not None]:
    sys.exit("the validator's reader and PyYAML read admission.yaml differently")
else:
    print("ok: reader cross-checked with PyYAML")
pol = next(d for d in docs if d["kind"] == "ValidatingAdmissionPolicy")
bind = next(d for d in docs if d["kind"] == "ValidatingAdmissionPolicyBinding")
mc = pol["spec"]["matchConstraints"]
mc.update({"matchPolicy": "Equivalent", "namespaceSelector": {}, "objectSelector": {}})
mc["resourceRules"][0]["scope"] = "*"
json.dump({"kind": "List", "items": [pol, bind]}, open(sys.argv[2], "w"))
PY
params() {
    printf '{"kind": "ConfigMap", "metadata": {"name": "flaminio-csi-admission", "namespace": "flaminio-system"}, "data": {"kubeletRoot": "/var/lib/kubelet", "exemptions": "%s"}}\n' "$1" >"$work/params.json"
}
ds_uid=11111111-2222-4333-8444-555555555555
node_ds='{"kind": "DaemonSet", "metadata": {"name": "flaminio-csi-node", "namespace": "flaminio-system", "uid": "'"$ds_uid"'"},
  "spec": {"template": {"spec": {"serviceAccountName": "flaminio-csi-node", "volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}],
    "containers": [{"name": "flaminio-csi", "command": ["/usr/local/bin/flaminio-csi", "node"], "args": ["--node-id=$(NODE_NAME)", "--kubelet-root=/var/lib/kubelet"],
      "securityContext": {"privileged": true}, "volumeMounts": [{"name": "k", "mountPath": "/var/lib/kubelet", "mountPropagation": "Bidirectional"}]}]}}}}'
node_pod='{"kind": "Pod", "metadata": {"name": "flaminio-csi-node-x", "namespace": "flaminio-system",
  "ownerReferences": [{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node", "uid": "'"$ds_uid"'", "controller": true}]},
  "spec": {"serviceAccountName": "flaminio-csi-node", "hostPID": true, "volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}], "containers": [{"name": "c"}]}}'
tenant='{"kind": "Deployment", "metadata": {"name": "web", "namespace": "app"},
  "spec": {"template": {"spec": {"containers": [{"name": "c", "securityContext": {"capabilities": {"add": ["NET_BIND_SERVICE"]}}}]}}}}'
agent='{"kind": "DaemonSet", "metadata": {"name": "kube-proxy", "namespace": "kube-system"},
  "spec": {"template": {"spec": {"serviceAccountName": "kube-proxy", "hostPID": true, "volumes": [{"name": "x", "hostPath": {"path": "/run/xtables.lock"}}],
    "containers": [{"name": "c", "securityContext": {"privileged": true}}]}}}}'
workloads() {
    local IFS=,
    printf '{"kind": "List", "items": [%s]}\n' "$*" >"$work/workloads.json"
}
expect() { # expect PASS|FAIL NAME [PATTERN]
    local want=$1 name=$2 pattern=${3:-} out rc=0
    out=$(python3 "$CHECK" "$work/policy.json" "$work/params.json" "$work/workloads.json" 2>&1) || rc=$?
    if [ "$want" = PASS ] && [ "$rc" -eq 0 ]; then
        ok "$name"
    elif [ "$want" = FAIL ] && [ "$rc" -eq 1 ] && grep -qF -- "$pattern" <<<"$out"; then
        ok "$name"
    else
        fail "$name (exit $rc): $out"
    fi
}

params "kube-system/kube-proxy"
workloads "$node_ds" "$node_pod" "$tenant" "$agent"
expect PASS "good installation passes"

# Each file may hold one object, a List, or objects printed back to back, pretty-printed as
# kubectl prints several objects (79-U7b-R1-1); anything else after them is bad input.
python3 -B - "$work" <<'PY'
import json, os, sys
work = sys.argv[1]
for name in ("policy", "workloads"):
    items = json.load(open(os.path.join(work, name + ".json")))["items"]
    with open(os.path.join(work, name + "-stream.json"), "w") as f:
        f.write("".join(json.dumps(i, indent=4) + "\n" for i in items))
PY
stream() { # stream WANT_RC NAME [PATTERN]: the check on the back-to-back policy and workloads
    local rc=0 out
    out=$(python3 "$CHECK" "$work/policy-stream.json" "$work/params.json" "$work/workloads-stream.json" 2>&1) || rc=$?
    if [ "$rc" -eq "$1" ] && grep -qF -- "${3:-}" <<<"$out"; then ok "$2"; else fail "$2 (exit $rc): $out"; fi
}
stream 0 "objects printed back to back pass"
cp "$work/workloads-stream.json" "$work/good-stream.json"
printf '{"kind": "Pod", "metadata": {"name": "p", "namespace": "app"}, "spec": {"containers": [{"name": "c", "securityContext": {"privileged": true}}]}}' >>"$work/workloads-stream.json"
stream 1 "a violation in the last of the objects printed back to back" "Pod app/p: privileged"
for junk in 'x' ']' '{"kind": "Pod"' '5' '"s"'; do
    { cat "$work/good-stream.json"; printf '%s\n' "$junk"; } >"$work/workloads-stream.json"
    stream 2 "objects followed by $junk are bad input" "bad input"
done
: >"$work/workloads-stream.json"
stream 2 "an empty file is bad input" "bad input"

params "kube-system/kube-proxy,flaminio-system/helper"
expect FAIL "exemption in the controlled namespace" "competing writer exemption: flaminio-system/helper"
params "kube-system/kube-proxy,kube-system/*"
expect FAIL "wildcard exemption" "competing writer exemption: malformed entry"
params "kube-system/kube-proxy,kube-system/kube-proxy"
expect FAIL "duplicate exemption" "competing writer exemption: duplicate entry"
params "kube-system/kube-proxy"

for path in /var/lib/kubelet /var/lib /var/lib/kubelet/pods/x /var/lib/kubelet/plugins/kubernetes.io/csi / /var/lib/x/../kubelet; do
    other='{"kind": "DaemonSet", "metadata": {"name": "other-csi", "namespace": "storage"},
      "spec": {"template": {"spec": {"serviceAccountName": "other", "volumes": [{"name": "k", "hostPath": {"path": "'"$path"'"}}], "containers": [{"name": "c"}]}}}}'
    workloads "$node_ds" "$node_pod" "$other"
    expect FAIL "overlapping hostPath manager at $path" "overlapping hostPath manager"
done
exempted='{"kind": "DaemonSet", "metadata": {"name": "kube-proxy", "namespace": "kube-system"},
  "spec": {"template": {"spec": {"serviceAccountName": "kube-proxy", "volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet/pods"}}], "containers": [{"name": "c"}]}}}}'
workloads "$node_ds" "$node_pod" "$exempted"
expect FAIL "exempt agent mounting the kubelet root" "competing writer exemption: DaemonSet kube-system/kube-proxy"

impostor='{"kind": "Pod", "metadata": {"name": "debug", "namespace": "flaminio-system"}, "spec": {"serviceAccountName": "flaminio-csi-node", "containers": [{"name": "c"}]}}'
workloads "$node_ds" "$node_pod" "$impostor"
expect FAIL "another Pod with the node identity" "uses the node plugin's service account"
workloads "$node_pod"
expect FAIL "missing node DaemonSet" "DaemonSet flaminio-system/flaminio-csi-node is missing"

for spec in '"hostPID": true, "containers": [{"name": "c"}]' \
    '"volumes": [{"name": "h", "hostPath": {"path": "/tmp"}}], "containers": [{"name": "c"}]' \
    '"containers": [{"name": "c", "securityContext": {"privileged": true}}]' \
    '"containers": [{"name": "c"}], "initContainers": [{"name": "i", "securityContext": {"capabilities": {"add": ["sys_admin"]}}}]' \
    '"containers": [{"name": "c"}], "ephemeralContainers": [{"name": "e", "securityContext": {"capabilities": {"add": ["CAP_SYS_PTRACE"]}}}]' \
    '"containers": [{"name": "c", "volumeMounts": [{"name": "v", "mountPath": "/v", "mountPropagation": "Bidirectional"}]}]'; do
    bad='{"kind": "Pod", "metadata": {"name": "p", "namespace": "app"}, "spec": {'"$spec"'}}'
    workloads "$node_ds" "$node_pod" "$bad"
    expect FAIL "pre-existing tenant violation: $spec" "Pod app/p"
done

workloads "$node_ds" "$node_pod"
cp "$work/policy.json" "$work/policy.good"
sed 's/"failurePolicy": "Fail"/"failurePolicy": "Ignore"/' "$work/policy.good" >"$work/policy.json"
expect FAIL "failurePolicy Ignore" "failurePolicy is not Fail"
sed 's/"validationActions": \["Deny"\]/"validationActions": ["Warn"]/' "$work/policy.good" >"$work/policy.json"
expect FAIL "binding without Deny" "validationActions is not exactly [Deny]"
sed 's/"validationActions"/"matchResources": {"namespaceSelector": {"matchLabels": {"a": "b"}}}, "validationActions"/' "$work/policy.good" >"$work/policy.json"
expect FAIL "binding narrowed to some namespaces" "binding narrows"
sed 's/"parameterNotFoundAction": "Deny"/"parameterNotFoundAction": "Allow"/' "$work/policy.good" >"$work/policy.json"
expect FAIL "missing parameters allowed" "paramRef"
echo '{"kind": "List", "items": []}' >"$work/policy.json"
expect FAIL "policy not installed" "is not installed"
cp "$work/policy.good" "$work/policy.json"
echo '{"kind": "List", "items": []}' >"$work/params.json"
expect FAIL "parameters missing" "parameter ConfigMap"
printf '{"kind": "ConfigMap", "metadata": {"name": "flaminio-csi-admission", "namespace": "flaminio-system"}, "data": {"kubeletRoot": "/"}}\n' >"$work/params.json"
expect FAIL "kubelet root /" "kubeletRoot is not a canonical"
echo 'not json' >"$work/params.json"
rc=0
python3 "$CHECK" "$work/policy.json" "$work/params.json" "$work/workloads.json" >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 2 ]; then ok "malformed input is a usage error"; else fail "malformed input exit $rc"; fi

# Independent cases (issue #79, 79-U7a-7/8): every container class, case-insensitive
# capabilities, workload templates, impostors of the node identity, narrowed or doubled
# bindings and policies, and exempt agents near the kubelet root.
cp "$work/policy.good" "$work/policy.json"
params "kube-system/kube-proxy"
for spec in '"containers": [{"name": "c"}], "ephemeralContainers": [{"name": "e", "securityContext": {"privileged": true}}]' \
    '"containers": [{"name": "c"}], "ephemeralContainers": [{"name": "e", "volumeMounts": [{"name": "v", "mountPath": "/v", "mountPropagation": "Bidirectional"}]}]' \
    '"volumes": [{"name": "h", "hostPath": {"path": "/srv"}}], "containers": [{"name": "c"}], "ephemeralContainers": [{"name": "e", "volumeMounts": [{"name": "h", "mountPath": "/h"}]}]' \
    '"containers": [{"name": "c"}], "initContainers": [{"name": "i", "securityContext": {"privileged": true}}]' \
    '"containers": [{"name": "c"}], "initContainers": [{"name": "i", "volumeMounts": [{"name": "v", "mountPath": "/v", "mountPropagation": "Bidirectional"}]}]' \
    '"containers": [{"name": "c", "securityContext": {"capabilities": {"add": ["sys_admin"]}}}]' \
    '"containers": [{"name": "c", "securityContext": {"capabilities": {"add": ["Sys_Ptrace"]}}}]' \
    '"containers": [{"name": "c", "securityContext": {"capabilities": {"add": ["cap_sys_admin"]}}}]' \
    '"containers": [{"name": "c", "securityContext": {"capabilities": {"add": ["all"]}}}]' \
    '"containers": [{"name": "c", "securityContext": {"capabilities": {"add": ["CAP_ALL"]}}}]' \
    '"containers": [{"name": "c"}, {"name": "d", "securityContext": {"capabilities": {"add": ["NET_ADMIN", "SYS_ADMIN"]}}}]'; do
    bad='{"kind": "Pod", "metadata": {"name": "p", "namespace": "app"}, "spec": {'"$spec"'}}'
    workloads "$node_ds" "$node_pod" "$bad"
    expect FAIL "pre-existing tenant violation: $spec" "Pod app/p"
done
priv='{"name": "c", "securityContext": {"privileged": true}}'
for kind in StatefulSet ReplicaSet ReplicationController Job; do
    w='{"kind": "'"$kind"'", "metadata": {"name": "w", "namespace": "app"}, "spec": {"template": {"spec": {"containers": ['"$priv"']}}}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect FAIL "pre-existing $kind template violation" "$kind app/w: privileged"
done
w='{"kind": "CronJob", "metadata": {"name": "w", "namespace": "app"}, "spec": {"jobTemplate": {"spec": {"template": {"spec": {"containers": ['"$priv"']}}}}}}'
workloads "$node_ds" "$node_pod" "$w"
expect FAIL "pre-existing CronJob template violation" "CronJob app/w: privileged"
# The node DaemonSet's name in another namespace is a tenant like any other.
w='{"kind": "DaemonSet", "metadata": {"name": "flaminio-csi-node", "namespace": "app"}, "spec": {"template": {"spec": {"serviceAccountName": "flaminio-csi-node", "containers": ['"$priv"']}}}}'
workloads "$node_ds" "$node_pod" "$w"
expect FAIL "node DaemonSet name in another namespace" "DaemonSet app/flaminio-csi-node: privileged"
# A service account of the same name in another namespace is another identity.
w='{"kind": "Pod", "metadata": {"name": "p", "namespace": "app"}, "spec": {"serviceAccountName": "flaminio-csi-node", "containers": [{"name": "c"}]}}'
workloads "$node_ds" "$node_pod" "$w"
expect PASS "the node service account name in another namespace"

# Other users of the node identity: a Pod without the DaemonSet's controller reference, or
# with a reference to another owner, and a workload in flaminio-system.
for refs in '[]' \
    '[{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node", "controller": false}]' \
    '[{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node"}]' \
    '[{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node-x", "controller": true}]' \
    '[{"apiVersion": "apps/v1", "kind": "Deployment", "name": "flaminio-csi-node", "controller": true}]' \
    '[{"apiVersion": "apps/v1beta2", "kind": "DaemonSet", "name": "flaminio-csi-node", "controller": true}]'; do
    w='{"kind": "Pod", "metadata": {"name": "debug", "namespace": "flaminio-system", "ownerReferences": '"$refs"'}, "spec": {"serviceAccountName": "flaminio-csi-node", "containers": [{"name": "c"}]}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect FAIL "node identity with owner references $refs" "Pod flaminio-system/debug uses the node plugin's service account"
done
w='{"kind": "Deployment", "metadata": {"name": "helper", "namespace": "flaminio-system"}, "spec": {"template": {"spec": {"serviceAccountName": "flaminio-csi-node", "containers": [{"name": "c"}]}}}}'
workloads "$node_ds" "$node_pod" "$w"
expect FAIL "a Deployment with the node identity" "Deployment flaminio-system/helper uses the node plugin's service account"
ds_other_sa=${node_ds/'"serviceAccountName": "flaminio-csi-node"'/'"serviceAccountName": "default"'}
workloads "$ds_other_sa" "$node_pod"
expect FAIL "node DaemonSet with another service account" "does not run as its service account"
# A Pod carrying the DaemonSet's controller reference but another service account is not
# the node plugin to the policy (nodePod needs the identity too): it is a tenant, and its
# pre-existing violations count.
w='{"kind": "Pod", "metadata": {"name": "forged", "namespace": "flaminio-system", "ownerReferences": [{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node", "controller": true}]},
  "spec": {"serviceAccountName": "default", "volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}], "containers": [{"name": "c", "securityContext": {"privileged": true}}]}}'
workloads "$node_ds" "$node_pod" "$w"
expect FAIL "DaemonSet-owned Pod without the node identity is a tenant" "Pod flaminio-system/forged"

# Mirror Pods are exempt from the tenant rules, not from the hostPath overlap.
mirror='{"kind": "Pod", "metadata": {"name": "static-a", "namespace": "kube-system", "annotations": {"kubernetes.io/config.mirror": "x"},
  "ownerReferences": [{"apiVersion": "v1", "kind": "Node", "name": "a", "uid": "u", "controller": true}]},
  "spec": {"nodeName": "a", "hostPID": true, "volumes": [{"name": "e", "hostPath": {"path": "/etc/kubernetes"}}], "containers": [{"name": "c", "securityContext": {"privileged": true}}]}}'
workloads "$node_ds" "$node_pod" "$mirror"
expect PASS "mirror Pod with a hostPath away from the kubelet root"
workloads "$node_ds" "$node_pod" "${mirror/\/etc\/kubernetes/\/var\/lib\/kubelet\/pods}"
expect FAIL "mirror Pod with a hostPath below the kubelet root" "overlapping hostPath manager: Pod kube-system/static-a"
# The mirror annotation alone exempts nothing (79-U7a-R1-5): not on a workload template, not
# on a Pod without a controller owner reference to the Node it runs on.
w='{"kind": "Deployment", "metadata": {"name": "w", "namespace": "app"}, "spec": {"template": {"metadata": {"annotations": {"kubernetes.io/config.mirror": "x"}}, "spec": {"containers": ['"$priv"']}}}}'
workloads "$node_ds" "$node_pod" "$w"
expect FAIL "annotated Deployment template is not a mirror Pod" "Deployment app/w: privileged"
for refs in '[]' '[{"apiVersion": "v1", "kind": "Node", "name": "b", "controller": true}]' \
    '[{"apiVersion": "v1", "kind": "Node", "name": "a"}]' '[{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "a", "controller": true}]'; do
    w='{"kind": "Pod", "metadata": {"name": "p", "namespace": "app", "annotations": {"kubernetes.io/config.mirror": "x"}, "ownerReferences": '"$refs"'},
      "spec": {"nodeName": "a", "containers": ['"$priv"']}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect FAIL "annotated Pod with owner references $refs is not a mirror Pod" "Pod app/p: privileged"
done

# An exempt agent near, but not at, above or below, the kubelet root passes; a
# non-canonical hostPath is refused.
for path in /var/lib/kubelet2 /var/lib/kubelet-plugins /var/lib/kube /run/xtables.lock /var/run/xtables.lock /sys/fs/bpf /var/log /procfs; do
    w='{"kind": "DaemonSet", "metadata": {"name": "kube-proxy", "namespace": "kube-system"}, "spec": {"template": {"spec": {"serviceAccountName": "kube-proxy", "volumes": [{"name": "x", "hostPath": {"path": "'"$path"'"}}], "containers": [{"name": "c"}]}}}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect PASS "exempt agent hostPath $path"
done
for path in /run//xtables.lock /run/./x /run/x/ /var/lib/kubelet/. /var/lib/kubelet/../kubelet; do
    w='{"kind": "DaemonSet", "metadata": {"name": "kube-proxy", "namespace": "kube-system"}, "spec": {"template": {"spec": {"serviceAccountName": "kube-proxy", "volumes": [{"name": "x", "hostPath": {"path": "'"$path"'"}}], "containers": [{"name": "c"}]}}}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect FAIL "exempt agent with non-canonical hostPath $path" "competing writer exemption: DaemonSet kube-system/kube-proxy mounts hostPath"
done
# Host trees that reach the kubelet root another way (79-U7a-R1-6, R2-1).
for path in /proc /proc/1/root /sys /run /var/run /var /var/lib; do
    w='{"kind": "DaemonSet", "metadata": {"name": "kube-proxy", "namespace": "kube-system"}, "spec": {"template": {"spec": {"serviceAccountName": "kube-proxy", "volumes": [{"name": "x", "hostPath": {"path": "'"$path"'"}}], "containers": [{"name": "c"}]}}}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect FAIL "exempt agent with host tree $path" "competing writer exemption: DaemonSet kube-system/kube-proxy mounts"
done
# Only the node plugin may use Bidirectional propagation (79-U7b-F-2): not an exempt agent, in
# any container class, and not a mirror Pod.
bidir='"volumeMounts": [{"name": "x", "mountPath": "/x", "mountPropagation": "Bidirectional"}]'
for cls in containers initContainers ephemeralContainers; do
    spec='"containers": [{"name": "c"}], "'"$cls"'": [{"name": "b", "securityContext": {"privileged": true}, '"$bidir"'}]'
    [ "$cls" != containers ] || spec='"containers": [{"name": "b", "securityContext": {"privileged": true}, '"$bidir"'}]'
    w='{"kind": "Pod", "metadata": {"name": "proxy", "namespace": "kube-system"}, "spec": {"serviceAccountName": "kube-proxy",
      "volumes": [{"name": "x", "hostPath": {"path": "/run/xtables.lock"}}], '"$spec"'}}'
    workloads "$node_ds" "$node_pod" "$w"
    expect FAIL "exempt agent with a Bidirectional mount in $cls" "competing writer exemption: Pod kube-system/proxy: Bidirectional mount in $cls"
done
w=${mirror/'"securityContext": {"privileged": true}}'/'"securityContext": {"privileged": true}, "volumeMounts": [{"name": "e", "mountPath": "/e", "mountPropagation": "Bidirectional"}]}'}
workloads "$node_ds" "$node_pod" "$w"
expect FAIL "mirror Pod with a Bidirectional mount" "Pod kube-system/static-a: Bidirectional mount in containers outside the node plugin"
workloads "$node_ds" "$node_pod"

# The node state is reached only through the node plugin's kubelet root mount (79-U7b-F-1):
# no sidecar of the node DaemonSet or its Pods mounts a hostPath at, above or below it, and the
# node plugin mounts none at or below it. --node-state-dir defaults as the plugin's does.
sidecar_ds() { # sidecar_ds HOSTPATH [CLASS]: the node DaemonSet with a sidecar mounting HOSTPATH
    local vol='{"name": "s", "hostPath": {"path": "'"$1"'"}}' side='{"name": "registrar", "volumeMounts": [{"name": "s", "mountPath": "/csi"}]}'
    node_ds_side=${node_ds/'"volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}]'/'"volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}, '"$vol"']'}
    if [ "${2:-containers}" = containers ]; then
        node_ds_side=${node_ds_side/'"containers": [{"name": "flaminio-csi"'/'"containers": ['"$side"', {"name": "flaminio-csi"'}
    else
        node_ds_side=${node_ds_side/'"containers": [{"name": "flaminio-csi"'/'"'"$2"'": ['"$side"'], "containers": [{"name": "flaminio-csi"'}
    fi
}
sidecar_ds /var/lib/kubelet/plugins/csi.flaminio.io/socket
workloads "$node_ds_side" "$node_pod"
expect PASS "a sidecar mounting the socket directory beside the state"
for path in /var/lib/kubelet/plugins/csi.flaminio.io /var/lib/kubelet/plugins/csi.flaminio.io/node-state \
    /var/lib/kubelet/plugins/csi.flaminio.io/node-state/profiles /var/lib/kubelet /var / /var/lib/kubelet/./plugins; do
    sidecar_ds "$path"
    workloads "$node_ds_side" "$node_pod"
    expect FAIL "a sidecar mounting hostPath $path" "DaemonSet flaminio-system/flaminio-csi-node: containers 'registrar' mounts hostPath '$path'"
done
sidecar_ds /var/lib/kubelet/plugins/csi.flaminio.io initContainers
workloads "$node_ds_side" "$node_pod"
expect FAIL "an init container mounting the plugin directory" "initContainers 'registrar' mounts hostPath"
sidecar_ds /var/lib/kubelet/plugins/csi.flaminio.io
workloads "${node_ds_side/'"--kubelet-root=/var/lib/kubelet"'/'"--kubelet-root=/var/lib/kubelet", "--node-state-dir=/var/lib/flaminio/state"'}" "$node_pod"
expect PASS "a sidecar beside a --node-state-dir elsewhere"
workloads "${node_ds_side/'"--kubelet-root=/var/lib/kubelet"'/'"--kubelet-root=/var/lib/kubelet", "--node-state-dir=/var/lib/flaminio/state", "--node-state-dir=/var/lib/kubelet/plugins/csi.flaminio.io/s"'}" "$node_pod"
expect FAIL "the last --node-state-dir is the one Go keeps" "mounts hostPath '/var/lib/kubelet/plugins/csi.flaminio.io', at, above or below the node state '/var/lib/kubelet/plugins/csi.flaminio.io/s'"
w=${node_pod/'"containers": [{"name": "c"}]'/'"containers": [{"name": "c", "volumeMounts": [{"name": "k", "mountPath": "/k"}]}]'}
workloads "$node_ds" "$w"
expect FAIL "a node plugin Pod whose other container mounts the kubelet root" "Pod flaminio-system/flaminio-csi-node-x: containers 'c' mounts hostPath '/var/lib/kubelet'"
for path in /var/lib/kubelet/plugins/csi.flaminio.io/node-state /var/lib/kubelet/plugins/csi.flaminio.io/node-state/profiles; do
    w=${node_ds/'"volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}]'/'"volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}, {"name": "s", "hostPath": {"path": "'"$path"'"}}]'}
    w=${w/'"mountPropagation": "Bidirectional"}]'/'"mountPropagation": "Bidirectional"}, {"name": "s", "mountPath": "/state"}]'}
    workloads "$w" "$node_pod"
    expect FAIL "the node plugin mounting $path as a separate hostPath" "the node plugin mounts hostPath '$path', at or below the node state"
done
workloads "$node_ds" "$node_pod"

# Exemption entries: malformed shapes and the node plugin's own identity.
for e in " kube-system/kube-proxy" "kube-system/kube-proxy " 'kube-system/kube-proxy\n' "kube-system/" "/kube-proxy" "kube-system/kube-proxy/x" "Kube-System/kube-proxy" "kube-system:kube-proxy" "*/*" "kube-system/kube_proxy"; do
    params "kube-system/kube-proxy,$e"
    expect FAIL "malformed exemption '$e'" "competing writer exemption: malformed entry"
done
params "flaminio-system/flaminio-csi-node"
expect FAIL "exemption of the node identity" "competing writer exemption: flaminio-system/flaminio-csi-node"
params "kube-system/kube-proxy"

# A second binding of the policy, even one that only narrows or warns, is refused; so are
# a binding that adds actions to Deny, a paramRef by selector, and a policy that is not
# parameterised by the ConfigMap or has no validations.
python3 - "$work/policy.good" "$work" <<'PY'
import json, sys
good = json.load(open(sys.argv[1]))
out = sys.argv[2]
def write(name, items):
    json.dump({"kind": "List", "items": items}, open(f"{out}/{name}", "w"))
pol, bind = good["items"]
narrow = json.loads(json.dumps(bind))
narrow["metadata"]["name"] = "narrow"
narrow["spec"]["matchResources"] = {"namespaceSelector": {"matchLabels": {"tenant": "none"}}}
write("policy.second-narrow", [pol, bind, narrow])
second = json.loads(json.dumps(bind))
second["metadata"]["name"] = "second"
second["spec"]["validationActions"] = ["Warn"]
write("policy.second-warn", [pol, bind, second])
b = json.loads(json.dumps(bind)); b["spec"]["validationActions"] = ["Warn", "Deny"]
write("policy.warn-deny", [pol, b])
b = json.loads(json.dumps(bind)); b["spec"]["paramRef"] = {"selector": {}, "namespace": "flaminio-system", "parameterNotFoundAction": "Deny"}
write("policy.selector", [pol, b])
b = json.loads(json.dumps(bind)); b["spec"]["paramRef"]["namespace"] = "default"
write("policy.other-namespace", [pol, b])
p = json.loads(json.dumps(pol)); p["spec"]["paramKind"] = {"apiVersion": "v1", "kind": "Secret"}
write("policy.paramkind", [p, bind])
p = json.loads(json.dumps(pol)); p["spec"]["validations"] = []
write("policy.novalidations", [p, bind])
p = json.loads(json.dumps(pol)); del p["spec"]["failurePolicy"]
write("policy.nofailure", [p, bind])
# A policy narrowed by its own match constraints or conditions.
p = json.loads(json.dumps(pol)); p["spec"]["matchConstraints"] = {"resourceRules": [{"apiGroups": [""], "apiVersions": ["v1"], "operations": ["CREATE"], "resources": ["pods"]}]}
write("policy.create-only", [p, bind])
p = json.loads(json.dumps(pol)); p["spec"]["matchConstraints"] = {"namespaceSelector": {"matchLabels": {"tenant": "none"}},
    "resourceRules": [{"apiGroups": [""], "apiVersions": ["v1"], "operations": ["CREATE", "UPDATE"], "resources": ["pods", "pods/ephemeralcontainers"]}]}
write("policy.namespace-selector", [p, bind])
p = json.loads(json.dumps(pol)); p["spec"]["matchConditions"] = [{"name": "never", "expression": "false"}]
write("policy.match-never", [p, bind])
PY
for tc in "second-narrow:needs exactly one binding" "second-warn:needs exactly one binding" "warn-deny:validationActions is not exactly [Deny]" \
    "selector:paramRef" "other-namespace:paramRef" "paramkind:paramKind is not a v1 ConfigMap" "novalidations:has no validations" \
    "nofailure:failurePolicy is not Fail"; do
    cp "$work/policy.${tc%%:*}" "$work/policy.json"
    expect FAIL "policy or binding: ${tc%%:*}" "${tc#*:}"
done
# The shipped policy matches CREATE and UPDATE of pods and pods/ephemeralcontainers; an
# installed policy narrowed by its match constraints or conditions is weakened (79-U7a-8:
# "a missing or weakened policy or binding (... narrowed ...)").
for tc in create-only namespace-selector match-never; do
    cp "$work/policy.$tc" "$work/policy.json"
    expect FAIL "policy narrowed by its own match: $tc" "policy"
done
cp "$work/policy.good" "$work/policy.json"

# The node plugin's Pods (79-U7a-R1-4/5): a Pod whose DaemonSet owner reference carries
# another uid is not the DaemonSet's, and an ephemeral container in the node Pod is refused.
w=${node_pod/'"uid": "'"$ds_uid"'"'/'"uid": "11111111-2222-4333-8444-000000000000"'}
workloads "$node_ds" "$w"
expect FAIL "node identity Pod with another DaemonSet uid" "Pod flaminio-system/flaminio-csi-node-x uses the node plugin's service account"
w=${node_pod/'"containers": [{"name": "c"}]'/'"containers": [{"name": "c"}], "ephemeralContainers": [{"name": "e"}]'}
workloads "$node_ds" "$w"
expect FAIL "ephemeral container in the node Pod" "Pod flaminio-system/flaminio-csi-node-x: an ephemeral container"
ds_nouid=${node_ds/', "uid": "'"$ds_uid"'"'/}
workloads "$ds_nouid" "$node_pod"
expect FAIL "node DaemonSet without a uid owns no Pod" "uses the node plugin's service account"
workloads "$node_ds" "$node_pod"

# The installed policy enforces exactly the shipped rules (79-U7a-R1-3): a dropped validation
# or an edited variable is refused; the order of a rule's lists is not a difference.
python3 - "$work/policy.good" "$work" <<'PY'
import json, sys
good = json.load(open(sys.argv[1]))
out = sys.argv[2]
pol, bind = good["items"]
p = json.loads(json.dumps(pol)); del p["spec"]["validations"][2]
json.dump({"kind": "List", "items": [p, bind]}, open(f"{out}/policy.dropped", "w"))
p = json.loads(json.dumps(pol))
node_pod = next(v for v in p["spec"]["variables"] if v["name"] == "nodePod")
node_pod["expression"] = node_pod["expression"].replace("request.operation != 'CREATE'", "true")
json.dump({"kind": "List", "items": [p, bind]}, open(f"{out}/policy.edited", "w"))
p = json.loads(json.dumps(pol)); p["spec"]["matchConstraints"]["resourceRules"][0]["resources"].reverse()
json.dump({"kind": "List", "items": [p, bind]}, open(f"{out}/policy.reordered", "w"))
PY
cp "$work/policy.dropped" "$work/policy.json"
expect FAIL "installed policy with a validation dropped" "policy validations differs from the shipped"
cp "$work/policy.edited" "$work/policy.json"
expect FAIL "installed policy with a variable edited" "policy variables differs from the shipped"
cp "$work/policy.reordered" "$work/policy.json"
expect PASS "installed policy with a rule's resources in another order"
printf '{"kind": "ValidatingAdmissionPolicy", "metadata": {"name": "flaminio-csi-node-paths"}, "spec": {"matchConstraints": {"resourceRules": ["ab"]}}}\n' >"$work/policy.json"
rc=0
python3 "$CHECK" "$work/policy.json" "$work/params.json" "$work/workloads.json" >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 2 ]; then ok "malformed match constraints are a usage error"; else fail "malformed match constraints exit $rc"; fi
cp "$work/policy.good" "$work/policy.json"

# The node DaemonSet's --kubelet-root equals the ConfigMap's kubeletRoot (79-U7a-R1-6): once,
# in any form Go's flag package reads, on the flaminio-csi container.
params "kube-system/kube-proxy"
for form in '"--kubelet-root", "/var/lib/kubelet"' '"-kubelet-root=/var/lib/kubelet"'; do
    workloads "${node_ds/'"--kubelet-root=/var/lib/kubelet"'/$form}" "$node_pod"
    expect PASS "node DaemonSet passes --kubelet-root as $form"
done
for tc in '"--kubelet-root=/srv/kubelet":differs from the ConfigMap' \
    '"--kubelet-root=/var/lib/kubelet/":differs from the ConfigMap' \
    '"--kubelet-root=/var/lib/kubelet", "--kubelet-root=/srv/kubelet":exactly one --kubelet-root' \
    '"--kubelet-root":differs from the ConfigMap' \
    '"--kubelet-roots=/var/lib/kubelet":exactly one --kubelet-root'; do
    workloads "${node_ds/'"--kubelet-root=/var/lib/kubelet"'/${tc%%:*}}" "$node_pod"
    expect FAIL "node DaemonSet with ${tc%%:*}" "${tc#*:}"
done
workloads "${node_ds/'"name": "flaminio-csi"'/'"name": "plugin"'}" "$node_pod"
expect FAIL "node DaemonSet without its flaminio-csi container" "has no single flaminio-csi container"
printf '{"kind": "ConfigMap", "metadata": {"name": "flaminio-csi-admission", "namespace": "flaminio-system"}, "data": {"kubeletRoot": "/srv/kubelet", "exemptions": ""}}\n' >"$work/params.json"
workloads "$node_ds" "$node_pod"
expect FAIL "ConfigMap kubeletRoot other than the DaemonSet's" "differs from the ConfigMap's kubeletRoot '/srv/kubelet'"
workloads "${node_ds/'"--kubelet-root=/var/lib/kubelet"'/'"--kubelet-root=/srv/kubelet"'}" "$node_pod"
expect PASS "ConfigMap and DaemonSet agree on another kubelet root"
params "kube-system/kube-proxy"
workloads "$node_ds" "$node_pod"

# Independent U7b cases (79-U7b-9): the flag forms Go's flag package reads, where the flag
# may be (command or args), and other containers' flags, which are not the plugin's.
params_root() {
    printf '{"kind": "ConfigMap", "metadata": {"name": "flaminio-csi-admission", "namespace": "flaminio-system"}, "data": {"kubeletRoot": "%s", "exemptions": "kube-system/kube-proxy"}}\n' "$1" >"$work/params.json"
}
flag_ds() { node_ds_form=${node_ds/'"--kubelet-root=/var/lib/kubelet"'/$1}; }
sidecar='{"name": "node-driver-registrar", "args": ["--kubelet-root=/srv/kubelet"]}'
params "kube-system/kube-proxy"
flag_ds '"-kubelet-root", "/var/lib/kubelet"'
workloads "$node_ds_form" "$node_pod"
expect PASS "node DaemonSet passes -kubelet-root as the next word"
workloads "${node_ds/'"node"], "args": ["--node-id=$(NODE_NAME)", "--kubelet-root=/var/lib/kubelet"]'/'"node", "--kubelet-root=/var/lib/kubelet"], "args": ["--node-id=$(NODE_NAME)"]'}" "$node_pod"
expect PASS "node DaemonSet passes --kubelet-root in its command"
workloads "${node_ds/'"containers": [{"name": "flaminio-csi"'/'"containers": ['"$sidecar"', {"name": "flaminio-csi"'}" "$node_pod"
expect PASS "another container's --kubelet-root is not the plugin's"
workloads "${node_ds/'"containers": [{"name": "flaminio-csi"'/'"initContainers": [{"name": "flaminio-csi", "args": ["--kubelet-root=/srv/kubelet"]}], "containers": [{"name": "flaminio-csi"'}" "$node_pod"
expect PASS "an init container named flaminio-csi is not the plugin"
flag_ds '"--node-id=x"'
workloads "${node_ds_form/'"containers": [{"name": "flaminio-csi"'/'"containers": [{"name": "node-driver-registrar", "args": ["--kubelet-root=/var/lib/kubelet"]}, {"name": "flaminio-csi"'}" "$node_pod"
expect FAIL "the flag only on another container" "does not pass exactly one --kubelet-root"
workloads "${node_ds/'"containers": [{"name": "flaminio-csi"'/'"containers": [{"name": "flaminio-csi", "args": ["--kubelet-root=/var/lib/kubelet"]}, {"name": "flaminio-csi"'}" "$node_pod"
expect FAIL "two flaminio-csi containers" "has no single flaminio-csi container"
for tc in '"--kubelet-root=":differs from the ConfigMap' \
    '"-kubelet-root=/srv/kubelet":differs from the ConfigMap' \
    '"--kubelet-root", "/srv/kubelet":differs from the ConfigMap' \
    '"--kubelet-root=/var/lib/kubelet", "-kubelet-root", "/var/lib/kubelet":exactly one --kubelet-root' \
    '"--kubelet-root=$(KUBELET_ROOT)":differs from the ConfigMap' \
    '"--kubelet_root=/var/lib/kubelet":exactly one --kubelet-root'; do
    flag_ds "${tc%%:*}"
    workloads "$node_ds_form" "$node_pod"
    expect FAIL "node DaemonSet with ${tc%%:*}" "${tc#*:}"
done
params_root /var/lib/kubelet/
flag_ds '"--kubelet-root=/var/lib/kubelet/"'
workloads "$node_ds_form" "$node_pod"
expect FAIL "ConfigMap and DaemonSet agree on a trailing slash" "kubeletRoot is not a canonical"
# Go's flag package stops at "--" and at the first non-flag word: a --kubelet-root after
# either is not read (the plugin runs with the default /var/lib/kubelet), so it cannot
# match the ConfigMap's /srv/kubelet.
params_root /srv/kubelet
for tc in '"--", "--kubelet-root=/srv/kubelet"' '"extra", "--kubelet-root=/srv/kubelet"'; do
    flag_ds "$tc"
    workloads "$node_ds_form" "$node_pod"
    expect FAIL "a --kubelet-root Go does not read: $tc" "--kubelet-root"
done
# Anything Go leaves unread is refused, as the plugin refuses it at start; a trailing "--"
# leaves nothing (79-U7b-9).
flag_ds '"--kubelet-root=/srv/kubelet", "extra"'
workloads "$node_ds_form" "$node_pod"
expect FAIL "a word after the flags" "leaves ['extra'] unread"
flag_ds '"--kubelet-root=/srv/kubelet", "--"'
workloads "$node_ds_form" "$node_pod"
expect PASS "a trailing -- leaves nothing unread"
params "kube-system/kube-proxy"
workloads "${node_ds/'"command": ["/usr/local/bin/flaminio-csi", "node"], "args": ["--node-id'/'"command": ["/usr/local/bin/flaminio-csi"], "args": ["node", "--node-id'}" "$node_pod"
expect PASS "the mode word in args after a command"
workloads "${node_ds/'"command": ["/usr/local/bin/flaminio-csi", "node"], '/}" "$node_pod"
expect FAIL "no command: the image's entrypoint is unknown" "is not '<program> node' and flags only"
workloads "${node_ds/'"node"], "args"'/'"controller"], "args"'}" "$node_pod"
expect FAIL "the flaminio-csi container in another mode" "is not '<program> node' and flags only"
workloads "$node_ds" "$node_pod"

# The shipped manifests (79-U7b-3/4/5/9): the node DaemonSet, rbac.yaml, admission.yaml and
# the command's flags agree, and the install check's pre-install mode passes on the planned
# objects (admission.yaml and the rendered driver.yaml, read as `kubectl apply
# --dry-run=client -o json` would print them; no API server defaults) with a live cluster
# of plain workloads. Needs PyYAML for driver.yaml (flow mappings, anchors).
if python3 -c 'import yaml' 2>/dev/null; then
    python3 -B - "$ROOT" "$work" <<'PY' || failed=1
import copy, json, os, re, subprocess, sys
import yaml
root, work = sys.argv[1], sys.argv[2]
bad = 0
def ok(m): print(f"ok: {m}")
def fail(m):
    global bad
    print(f"FAIL: {m}"); bad = 1
def load(name, render=False):
    text = open(os.path.join(root, "deploy/csi", name), encoding="utf-8").read()
    if render:
        text = text.replace("{{CSI_IMAGE}}", "docker.io/flaminio/csi:dev-test").replace("{{META_ENDPOINTS}}", "10.99.0.1:7400,10.99.0.2:7400")
    return [d for d in yaml.safe_load_all(text) if d is not None]
adm, drv, rbac = load("admission.yaml"), load("driver.yaml", True), load("rbac.yaml")
def find(docs, kind, name, ns=None):
    got = [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name and d["metadata"].get("namespace") == ns]
    return got[0] if len(got) == 1 else None
ds = find(drv, "DaemonSet", "flaminio-csi-node", "flaminio-system")
cm = find(adm, "ConfigMap", "flaminio-csi-admission", "flaminio-system")
if ds is None or cm is None:
    print("FAIL: no node DaemonSet or admission ConfigMap"); sys.exit(1)
pod = ds["spec"]["template"]["spec"]
plugin = [c for c in pod["containers"] if c["name"] == "flaminio-csi"]
c = plugin[0] if len(plugin) == 1 else {}
args = {}
for a in c.get("args", []):
    m = re.fullmatch(r"--([a-z-]+)=(.*)", a)
    if not m or m.group(1) in args:
        fail(f"node plugin argument {a!r} is not one --flag=value"); continue
    args[m.group(1)] = m.group(2)
main = open(os.path.join(root, "control/cmd/flaminio-csi/main.go"), encoding="utf-8").read()
flags = dict(re.findall(r'fs\.(?:String|Duration|Bool)\("([a-z-]+)", ("[^"]*"|[^,]+),', main))
flags.update({n: '""' for n in re.findall(r'fs\.StringVar\(&[\w.]+, "([a-z-]+)"', main)})
unknown = sorted(set(args) - set(flags))
(fail if unknown else ok)(f"every node plugin flag in driver.yaml is defined by the command (unknown: {unknown})")
want_defaults = {"kubelet-root": '"/var/lib/kubelet"', "node-state-dir": '"/var/lib/kubelet/plugins/csi.flaminio.io/node-state"',
                 "kubelet-profile": '""', "kubelet-inventory": '""'}
for k, v in want_defaults.items():
    (ok if flags.get(k) == v else fail)(f"main.go --{k} default {flags.get(k)} (79-U7b-3: {v})")
kroot = args.get("kubelet-root")
(ok if c.get("command") == ["/usr/local/bin/flaminio-csi", "node"] else fail)("node DaemonSet runs flaminio-csi node")
(ok if kroot == cm["data"]["kubeletRoot"] == json.loads(flags["kubelet-root"]) else fail)(
    f"--kubelet-root {kroot!r} equals admission kubeletRoot {cm['data']['kubeletRoot']!r} and the command default")
sd = args.get("node-state-dir", "")
(ok if sd == json.loads(flags["node-state-dir"]) and kroot and sd.startswith(kroot + "/plugins/csi.flaminio.io/") else fail)(
    f"--node-state-dir {sd!r} is the default, under the plugin directory")
profile_go = open(os.path.join(root, "control/csi/paths.go"), encoding="utf-8").read() + open(os.path.join(root, "control/csi/kubelet_profile.go"), encoding="utf-8").read()
m = re.search(r'kubeletProfile135\s*=\s*"([^"]+)"', profile_go)
(ok if m and args.get("kubelet-profile") == m.group(1) == "kubernetes-v1.35.0" else fail)(f"--kubelet-profile {args.get('kubelet-profile')!r} is the qualified profile")
(ok if args.get("node-id") == "$(NODE_NAME)" and any(e.get("name") == "NODE_NAME" and e.get("valueFrom") == {"fieldRef": {"fieldPath": "spec.nodeName"}}
     for e in c.get("env", [])) else fail)("--node-id is the Pod's spec.nodeName")
vols = {v["name"]: v for v in pod["volumes"]}
mounts = {m["mountPath"]: m for m in c.get("volumeMounts", [])}
inv = args.get("kubelet-inventory", "")
im = mounts.get(inv, {})
iv = vols.get(im.get("name"), {}).get("hostPath", {})
(ok if inv and im.get("readOnly") is True and iv == {"path": inv, "type": "File"} else fail)(f"inventory {inv!r} is a read-only File hostPath at its own path")
km = mounts.get(kroot or "", {})
kv = vols.get(km.get("name"), {}).get("hostPath", {})
(ok if km.get("mountPropagation") == "Bidirectional" and kv.get("path") == kroot and kv.get("type") == "Directory" else fail)(
    "the kubelet root is a Bidirectional hostPath at its host path")
nested = [p for p in mounts if kroot and p.startswith(kroot + "/")]
(fail if nested else ok)(f"no mount nested in the Bidirectional kubelet root (79-U7b-F-1): {nested}")
(ok if (c.get("securityContext") or {}).get("privileged") is True else fail)("the node plugin is privileged")
(ok if pod.get("serviceAccountName") == "flaminio-csi-node" else fail)("node DaemonSet runs as flaminio-csi-node")
sa = find(rbac, "ServiceAccount", "flaminio-csi-node", "flaminio-system")
crb = find(rbac, "ClusterRoleBinding", "flaminio-csi-node")
(ok if sa and crb and crb["subjects"] == [{"kind": "ServiceAccount", "name": "flaminio-csi-node", "namespace": "flaminio-system"}]
     and crb["roleRef"]["name"] == "flaminio-csi-node" else fail)("rbac.yaml defines and binds the node service account the DaemonSet uses")
reg = [x for x in pod["containers"] if x["name"] == "node-driver-registrar"]
pd = vols.get("socket-dir", {}).get("hostPath", {}).get("path")
(ok if reg and f"--kubelet-registration-path={pd}/csi.sock" in reg[0]["args"] and pd == f"{kroot}/plugins/csi.flaminio.io/socket" else fail)(
    "the registrar registers the socket directory's socket under the kubelet root")
# 79-U7b-F-1: the plugin and its sidecars share only the socket directory, beside the state.
shared = {c["name"]: [m for m in c.get("volumeMounts", []) if m["name"] == "socket-dir"] for c in pod["containers"]}
(ok if all(v == [{"name": "socket-dir", "mountPath": "/csi"}] for v in shared.values()) and len(shared) == 3 else fail)(
    f"the plugin and both sidecars mount the socket directory at /csi: {shared}")
(ok if pd and sd and pd != sd and not sd.startswith(pd + "/") and not pd.startswith(sd + "/") else fail)(
    f"the socket directory {pd!r} and --node-state-dir {sd!r} are disjoint")
(ok if c.get("args", [None])[0] == "--endpoint=unix:///csi/csi.sock" and all("--csi-address=/csi/csi.sock" in x.get("args", []) for x in pod["containers"][1:]) else fail)(
    "the plugin serves, and the sidecars reach, /csi/csi.sock")

# docs/issues/70 S9: the resizer runs as the attacher does, and the controller's role lets it do
# its work and no more on what only it uses.
cpod = find(drv, "Deployment", "flaminio-csi-controller", "flaminio-system")["spec"]["template"]["spec"]
side = {x["name"]: x for x in cpod["containers"]}
rz, at = side.get("csi-resizer", {}), side["csi-attacher"]
(ok if rz.get("image") == "registry.k8s.io/sig-storage/csi-resizer:v2.3.1" else fail)(f"the controller has the pinned resizer: {rz.get('image')!r}")
(ok if {k: v for k, v in rz.items() if k not in ("name", "image")} == {k: v for k, v in at.items() if k not in ("name", "image")} else fail)(
    "the resizer has the attacher's arguments, security context and mounts, and nothing else")
granted = {}
for rule in find(rbac, "ClusterRole", "flaminio-csi-controller")["rules"]:
    for g in rule["apiGroups"]:
        for res in rule["resources"]:
            granted.setdefault((g, res), set()).update(rule["verbs"])
read = {"get", "list", "watch"}
for key, verbs in {("", "persistentvolumeclaims/status"): {"patch"}, ("", "pods"): read, ("storage.k8s.io", "volumeattributesclasses"): read}.items():
    (ok if granted.get(key) == verbs else fail)(f"the resizer's {key[1]}: {sorted(granted.get(key, []))}, want exactly {sorted(verbs)}")
for key, verbs in {("", "persistentvolumes"): read | {"patch"}, ("", "persistentvolumeclaims"): read, ("", "events"): {"list", "watch", "create", "update", "patch"}}.items():
    (ok if verbs <= granted.get(key, set()) else fail)(f"the resizer's {key[1]}: {sorted(granted.get(key, []))}, want at least {sorted(verbs)}")
(ok if find(drv, "StorageClass", "flaminio").get("allowVolumeExpansion") is True else fail)("the StorageClass allows expansion")

def check(name, admission, driver, live, want_rc, want="", stream=False):
    for f, docs in (("admission.json", admission), ("driver.json", driver), ("live.json", live)):
        with open(os.path.join(work, f), "w") as out:
            if stream:  # back to back, pretty-printed, as kubectl prints several objects
                out.write("".join(json.dumps(d, indent=4) + "\n" for d in docs))
            else:
                json.dump({"kind": "List", "items": docs}, out)
    r = subprocess.run([sys.executable, os.path.join(root, "scripts/csi-install-check.py")] + [os.path.join(work, f) for f in ("admission.json", "driver.json", "live.json")],
                       capture_output=True, text=True)
    if r.returncode == want_rc and want in r.stderr + r.stdout:
        ok(name)
    else:
        fail(f"{name} (exit {r.returncode}): {r.stderr.strip()}")
live = [
    {"kind": "Deployment", "metadata": {"name": "coredns", "namespace": "kube-system"},
     "spec": {"template": {"spec": {"serviceAccountName": "coredns", "containers": [{"name": "coredns"}]}}}},
    {"kind": "Pod", "metadata": {"name": "web", "namespace": "app"}, "spec": {"containers": [{"name": "c"}]}},
]
check("pre-install check passes on the shipped admission.yaml and driver.yaml", adm, drv + rbac, live, 0)
check("pre-install check passes on objects printed back to back (79-U7b-R1-1)", adm, drv + rbac, live, 0, stream=True)
# The controller and failover Deployments are tenants; enabling the failover's commented
# manual-lockout hostPaths is denied (79-U7b-5).
d2 = copy.deepcopy(drv)
fo = find(d2, "Deployment", "flaminio-failover", "flaminio-system")
fo["spec"]["template"]["spec"].setdefault("volumes", []).append({"name": "failover-config", "hostPath": {"path": "/etc/flaminio/failover", "type": "Directory"}})
check("pre-install check refuses the failover's manual-lockout hostPath", adm, d2, live, 1, "Deployment flaminio-system/flaminio-failover: hostPath")
d3 = copy.deepcopy(drv)
ctl = find(d3, "Deployment", "flaminio-csi-controller", "flaminio-system")
ctl["spec"]["template"]["spec"]["containers"][0]["securityContext"] = {"privileged": True}
check("pre-install check refuses a privileged controller", adm, d3, live, 1, "Deployment flaminio-system/flaminio-csi-controller: privileged")
d4 = copy.deepcopy(drv)
n4 = find(d4, "DaemonSet", "flaminio-csi-node", "flaminio-system")
n4["spec"]["template"]["spec"]["containers"][0]["args"] = [a if not a.startswith("--kubelet-root=") else "--kubelet-root=/srv/kubelet"
                                                           for a in n4["spec"]["template"]["spec"]["containers"][0]["args"]]
check("pre-install check refuses a rendered driver whose --kubelet-root differs", adm, d4, live, 1, "differs from the ConfigMap's kubeletRoot")
check("pre-install check refuses it printed back to back", adm, d4, live, 1, "differs from the ConfigMap's kubeletRoot", stream=True)
# 79-U7b-F-1: the pre-F-1 layout, where the sidecars' /csi is the plugin directory above the
# state; a sidecar mounting the kubelet root; the node plugin mounting the state through a
# separate hostPath, at its host path (nested in the Bidirectional kubelet root) or elsewhere.
def node_variant(change):
    d = copy.deepcopy(drv)
    change(find(d, "DaemonSet", "flaminio-csi-node", "flaminio-system")["spec"]["template"]["spec"])
    return d
def old_layout(s):
    next(v for v in s["volumes"] if v["name"] == "socket-dir")["hostPath"]["path"] = "/var/lib/kubelet/plugins/csi.flaminio.io"
check("pre-install check refuses sidecars sharing the plugin directory above the state", adm, node_variant(old_layout), live, 1,
      "containers 'node-driver-registrar' mounts hostPath '/var/lib/kubelet/plugins/csi.flaminio.io', at, above or below the node state")
def probe_root(s):
    next(x for x in s["containers"] if x["name"] == "liveness-probe")["volumeMounts"].append({"name": "kubelet-dir", "mountPath": "/k"})
check("pre-install check refuses a sidecar mounting the kubelet root", adm, node_variant(probe_root), live, 1, "containers 'liveness-probe' mounts hostPath '/var/lib/kubelet'")
for mount_path in ("/var/lib/kubelet/plugins/csi.flaminio.io/node-state", "/state"):
    def nested(s, mount_path=mount_path):
        s["volumes"].append({"name": "node-state", "hostPath": {"path": "/var/lib/kubelet/plugins/csi.flaminio.io/node-state", "type": "DirectoryOrCreate"}})
        s["containers"][0]["volumeMounts"].append({"name": "node-state", "mountPath": mount_path})
    check(f"pre-install check refuses the node plugin mounting the state as a separate hostPath at {mount_path}", adm, node_variant(nested), live, 1,
          "the node plugin mounts hostPath '/var/lib/kubelet/plugins/csi.flaminio.io/node-state', at or below the node state")
def moved_state(s):
    s["containers"][0]["args"] = [a for a in s["containers"][0]["args"] if not a.startswith("--node-state-dir=")] + ["--node-state-dir=/var/lib/kubelet/plugins_registry/x"]
check("pre-install check follows --node-state-dir: the registrar then mounts its parent", adm, node_variant(moved_state), live, 1,
      "containers 'node-driver-registrar' mounts hostPath '/var/lib/kubelet/plugins_registry', at, above or below the node state '/var/lib/kubelet/plugins_registry/x'")
# Upgrade order: with the old driver still installed (its DaemonSet and Pods live), the
# check fails until step 3 removes it.
old_ds = copy.deepcopy(ds)
old_ds["metadata"]["uid"] = "11111111-2222-4333-8444-555555555555"
old_pod = {"kind": "Pod", "metadata": {"name": "flaminio-csi-node-x", "namespace": "flaminio-system",
           "ownerReferences": [{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node", "uid": old_ds["metadata"]["uid"], "controller": True}]},
           "spec": copy.deepcopy(pod)}
check("pre-install check refuses while the old node DaemonSet is live", adm, drv, live + [old_ds, old_pod], 1)
sys.exit(bad)
PY
else
    echo "skip: PyYAML not installed; shipped driver.yaml not cross-checked"
fi

exit "$failed"
