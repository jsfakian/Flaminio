#!/usr/bin/env bash
# Tear down demo namespaces. RESTORE_LAB_K8S=1 then restores the lab's Kubernetes: k8s-uninstall
# on fl-a, fl-b and fl-w (the demo's k3s agents, any k3s left on fl-w, and any kubeadm state),
# then k8s-up (kubeadm, upstream v1.35.0; docs/lab.md); only while the demo is active.
set -euo pipefail
# shellcheck source=../lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lib.sh"
# shellcheck source=common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

export KUBECONFIG="$LOCAL_STATE_DIR/kubeconfig"

# Without an active demo the lab's own cluster may be healthy: never rebuilt from here.
[[ ${RESTORE_LAB_K8S:-0} != 1 || -f $DEMO_DIR/active ]] ||
    die "no demo was active; use make k8s-uninstall/k8s-up"

if [[ -f $DEMO_DIR/active ]] && command -v kubectl >/dev/null && [[ -f $LOCAL_STATE_DIR/kubeconfig ]]; then
    log "deleting demo namespaces"
    demo_kubectl delete namespace flaminio-demo flaminio-test --ignore-not-found --wait=false || true
    if [[ ${KEEP_MONITORING:-0} != 1 ]] && command -v helm >/dev/null; then
        helm uninstall monitoring -n monitoring 2>/dev/null || true
        demo_kubectl delete namespace monitoring --ignore-not-found --wait=false || true
    fi
fi

rm -f "$DEMO_DIR/active"

if [[ ${RESTORE_LAB_K8S:-0} == 1 ]]; then
    log "restoring the lab's Kubernetes: k8s-uninstall on $(vms_of cluster), then k8s-up (kubeadm $KUBERNETES_VERSION)"
    # The Lima CP keeps running unless DESTROY_LIMA=1. RESTORE_LAB_K8S=1 is the confirmation.
    CONFIRM=yes "$SCRIPTS/lab.sh" k8s uninstall
    "$SCRIPTS/lab.sh" k8s up
fi

if [[ ${DESTROY_LIMA:-0} == 1 ]]; then
    log "deleting Lima instance $DEMO_CP_LIMA"
    limactl delete -f "$DEMO_CP_LIMA" 2>/dev/null || true
fi

# Clear DEMO_CP_SRC_IP forwards by re-running net-setup without it if unset in the environment
# the operator used; document that operators should `unset DEMO_CP_SRC_IP && make net-setup`.
log "demo marker cleared. To drop Mac UDP forwards: unset DEMO_CP_SRC_IP && make net-setup"
[[ ${RESTORE_LAB_K8S:-0} == 1 ]] ||
    log "To restore the lab's Kubernetes (kubeadm): CONFIRM=yes make k8s-uninstall, then make k8s-up"
