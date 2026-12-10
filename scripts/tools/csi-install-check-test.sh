#!/usr/bin/env bash
# Checks issue #79's CSI node path ownership deployment: the shipped admission policy and node
# RBAC (deploy/csi/), and scripts/csi-install-check.py on disposable fixtures: a good
# installation passes; a competing writer exemption, an overlapping hostPath manager, another
# user of the node identity, a pre-existing tenant violation and a weakened policy fail.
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
cat >"$work/policy.json" <<'EOF'
{"kind": "List", "items": [
 {"kind": "ValidatingAdmissionPolicy", "metadata": {"name": "flaminio-csi-node-paths"},
  "spec": {"failurePolicy": "Fail", "paramKind": {"apiVersion": "v1", "kind": "ConfigMap"}, "validations": [{"expression": "true"}]}},
 {"kind": "ValidatingAdmissionPolicyBinding", "metadata": {"name": "flaminio-csi-node-paths"},
  "spec": {"policyName": "flaminio-csi-node-paths", "validationActions": ["Deny"],
           "paramRef": {"name": "flaminio-csi-admission", "namespace": "flaminio-system", "parameterNotFoundAction": "Deny"}}}]}
EOF
params() {
    printf '{"kind": "ConfigMap", "metadata": {"name": "flaminio-csi-admission", "namespace": "flaminio-system"}, "data": {"kubeletRoot": "/var/lib/kubelet", "exemptions": "%s"}}\n' "$1" >"$work/params.json"
}
node_ds='{"kind": "DaemonSet", "metadata": {"name": "flaminio-csi-node", "namespace": "flaminio-system"},
  "spec": {"template": {"spec": {"serviceAccountName": "flaminio-csi-node", "volumes": [{"name": "k", "hostPath": {"path": "/var/lib/kubelet"}}],
    "containers": [{"name": "c", "securityContext": {"privileged": true}, "volumeMounts": [{"name": "k", "mountPath": "/var/lib/kubelet", "mountPropagation": "Bidirectional"}]}]}}}}'
node_pod='{"kind": "Pod", "metadata": {"name": "flaminio-csi-node-x", "namespace": "flaminio-system",
  "ownerReferences": [{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "flaminio-csi-node", "controller": true}]},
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

exit "$failed"
