#!/usr/bin/env bash
# Checks issue #79's CSI node path ownership deployment: the shipped admission policy and node
# RBAC (deploy/csi/), and scripts/csi-install-check.py on disposable fixtures: a good
# installation passes; a competing writer exemption, an overlapping hostPath manager, another
# user of the node identity, a pre-existing tenant violation, a weakened policy and a node
# DaemonSet whose --kubelet-root differs from the policy's kubeletRoot fail.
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
# for an ephemeral container; exempt agents keep off host trees that reach the kubelet root,
# and the kubelet root they are checked against is canonical (79-U7a-R1).
for want in "request.operation != 'CREATE'" "'system:serviceaccount:kube-system:daemon-set-controller', 'system:kube-controller-manager']" \
    "!(has(request.subResource) && request.subResource == 'ephemeralcontainers')" \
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

exit "$failed"
