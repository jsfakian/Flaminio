#!/usr/bin/env bash
# Upstream Kubernetes in a lab VM, over the overlay (#79, decisions 79-U7b-K-*): kubeadm's
# control plane on the witness, workers on the data VMs. Every Kubernetes address is an overlay
# address, and flannel's VXLAN runs over wg0, so pod traffic between the servers is encrypted.
# Usage: kubeadm.sh server | token | agent | cni | down | uninstall | status
#   server     NODE_NAME, NODE_IP and the pins: install, then kubeadm init (once)
#   token      prints "TOKEN CA_HASH": a bootstrap token valid one hour, for agent
#   agent      NODE_NAME, NODE_IP, SERVER_IP, TOKEN, CA_HASH and the pins: install, then join (once)
#   cni        FLANNEL_VERSION, FLANNEL_SHA256, on the server: flannel, over wg0
#   down       stops the kubelet, every pod and containerd (the cluster's state is kept)
#   uninstall  kubeadm reset, then everything this script installed; also a k3s left by an older
#              lab or by the demo. Refuses while a Flaminio device is mounted under the kubelet
#              root. Never touches the data disk, the metadata etcd or /etc/flaminio, except the
#              kubelet inventory (kubelet-inventory.sh)
#   status
# The pins (scripts/lab.conf): KUBERNETES_VERSION (exactly v1.35.0, the only qualified kubelet
# profile), KUBERNETES_CNI_VERSION, KUBERNETES_APT_KEY_FPR, CONTAINERD_VERSION,
# CONTAINERD_SHA256, RUNC_VERSION, RUNC_SHA256.

cri=unix:///run/containerd/containerd.sock
kubectl=/usr/bin/kubectl
admin=/etc/kubernetes/admin.conf
keyring=/etc/apt/keyrings/flaminio-kubernetes.gpg
apt_list=/etc/apt/sources.list.d/flaminio-kubernetes.list
apt_pin=/etc/apt/preferences.d/flaminio-kubernetes
packages=(kubeadm kubelet kubectl cri-tools kubernetes-cni)
containerd_bins=(containerd containerd-shim-runc-v2 containerd-stress ctr)
k() { sudo "$kubectl" --kubeconfig "$admin" "$@"; }

ip4='^(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])(\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}$'
# A Node name: what the CSI node plugin's --node-id and the kubelet inventory name, and the
# Flaminio node id; the lab's VM names.
node_name='^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'

valid_node() {
    : "${NODE_NAME:?}" "${NODE_IP:?}"
    [[ $NODE_NAME =~ $node_name ]] || die "invalid node name '$NODE_NAME'"
    [[ $NODE_IP =~ $ip4 ]] || die "invalid node address '$NODE_IP'"
}

valid_pins() {
    : "${KUBERNETES_VERSION:?}" "${KUBERNETES_CNI_VERSION:?}" "${KUBERNETES_APT_KEY_FPR:?}" \
        "${CONTAINERD_VERSION:?}" "${CONTAINERD_SHA256:?}" "${RUNC_VERSION:?}" "${RUNC_SHA256:?}"
    # The CSI node plugin's only profile: another version is another, unqualified profile.
    [[ $KUBERNETES_VERSION == v1.35.0 ]] || die "KUBERNETES_VERSION must be v1.35.0 (the kubernetes-v1.35.0 profile), not '$KUBERNETES_VERSION'"
    [[ $KUBERNETES_CNI_VERSION =~ ^[0-9]+\.[0-9]+\.[0-9]+$ && $CONTAINERD_VERSION =~ ^[0-9]+\.[0-9]+\.[0-9]+$ &&
        $RUNC_VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "invalid containerd, runc or kubernetes-cni version"
    [[ $CONTAINERD_SHA256 =~ ^[0-9a-f]{64}$ && $RUNC_SHA256 =~ ^[0-9a-f]{64}$ ]] || die "invalid containerd or runc checksum"
    [[ $KUBERNETES_APT_KEY_FPR =~ ^[0-9A-F]{40}$ ]] || die "invalid apt key fingerprint"
}

# A k3s (an older lab's, or the demo's agents) holds the same ports, interfaces and tool names.
no_k3s() {
    local u
    [[ ! -e /usr/local/bin/k3s ]] || die "k3s is installed here: remove it first (CONFIRM=yes make k8s-uninstall)"
    for u in k3s k3s-agent; do
        [[ $(systemctl show -p LoadState --value "$u" 2>/dev/null) == not-found ]] ||
            die "the $u unit exists here: remove k3s first (CONFIRM=yes make k8s-uninstall)"
    done
}

# Kernel modules, sysctls and no swap, as kubeadm's preflight requires.
host_prereqs() {
    [[ -z $(swapon --show --noheadings) ]] || die "swap is on: the kubelet refuses it"
    printf 'overlay\nbr_netfilter\n' | sudo tee /etc/modules-load.d/flaminio-k8s.conf >/dev/null
    sudo modprobe overlay
    sudo modprobe br_netfilter
    printf 'net.ipv4.ip_forward = 1\nnet.bridge.bridge-nf-call-iptables = 1\nnet.bridge.bridge-nf-call-ip6tables = 1\n' |
        sudo tee /etc/sysctl.d/90-flaminio-k8s.conf >/dev/null
    sudo sysctl --quiet --system
    # kubeadm's preflight wants conntrack for older versions only; socat and ethtool for port
    # forwarding and its warnings.
    sudo apt-get update -qq
    sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl gpg socat ethtool conntrack iptables >/dev/null
}

# containerd and runc from their releases, checked against the pinned sums; a minimal
# configuration: the systemd cgroup driver, as kubeadm configures the kubelet.
install_containerd() {
    local tmp tarball
    if [[ $(/usr/local/bin/containerd --version 2>/dev/null | awk '{print $3}') != "v$CONTAINERD_VERSION" ]]; then
        tmp=$(mktemp -d)
        tarball=containerd-$CONTAINERD_VERSION-linux-amd64.tar.gz
        curl -fsSL --retry 3 -o "$tmp/$tarball" \
            "https://github.com/containerd/containerd/releases/download/v$CONTAINERD_VERSION/$tarball"
        echo "$CONTAINERD_SHA256  $tmp/$tarball" | sha256sum -c --quiet || die "checksum mismatch for $tarball"
        sudo tar -xzf "$tmp/$tarball" -C /usr/local
        rm -rf "$tmp"
        log "containerd $CONTAINERD_VERSION installed"
    fi
    if [[ $(/usr/local/sbin/runc --version 2>/dev/null | awk 'NR==1 {print "v" $3}') != "$RUNC_VERSION" ]]; then
        tmp=$(mktemp -d)
        curl -fsSL --retry 3 -o "$tmp/runc.amd64" "https://github.com/opencontainers/runc/releases/download/$RUNC_VERSION/runc.amd64"
        echo "$RUNC_SHA256  $tmp/runc.amd64" | sha256sum -c --quiet || die "checksum mismatch for runc $RUNC_VERSION"
        sudo install -m 755 "$tmp/runc.amd64" /usr/local/sbin/runc
        rm -rf "$tmp"
        log "runc $RUNC_VERSION installed"
    fi
    sudo install -d -m 755 /etc/containerd
    sudo tee /etc/containerd/config.toml >/dev/null <<'EOF'
version = 3
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
  SystemdCgroup = true
EOF
    # The release's containerd.service.
    sudo tee /etc/systemd/system/containerd.service >/dev/null <<'EOF'
[Unit]
Description=containerd container runtime
Documentation=https://containerd.io
After=network.target dbus.service

[Service]
ExecStartPre=-/sbin/modprobe overlay
ExecStart=/usr/local/bin/containerd
Type=notify
Delegate=yes
KillMode=process
Restart=always
RestartSec=5
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
OOMScoreAdjust=-999

[Install]
WantedBy=multi-user.target
EOF
    printf 'runtime-endpoint: %s\nimage-endpoint: %s\n' "$cri" "$cri" | sudo tee /etc/crictl.yaml >/dev/null
    sudo systemctl daemon-reload
    sudo systemctl enable --quiet containerd
    sudo systemctl restart containerd
}

# kubeadm, kubelet and kubectl from pkgs.k8s.io's repository of this minor version, pinned at
# 1.35.0-* and held; cri-tools and kubernetes-cni (their dependencies) held too. apt checks
# each package against the signed index; the signing key must have the pinned fingerprint.
install_kubernetes() {
    local minor=${KUBERNETES_VERSION%.*} v=${KUBERNETES_VERSION#v} tmp fpr p
    tmp=$(mktemp -d)
    curl -fsSL --retry 3 -o "$tmp/Release.key" "https://pkgs.k8s.io/core:/stable:/$minor/deb/Release.key"
    gpg --batch --yes --dearmor -o "$tmp/key.gpg" "$tmp/Release.key"
    fpr=$(gpg --batch --show-keys --with-colons "$tmp/key.gpg" | awk -F: '$1 == "fpr" {print $10}')
    [[ $fpr == "$KUBERNETES_APT_KEY_FPR" ]] || die "pkgs.k8s.io's key has fingerprint '$fpr', not the pinned $KUBERNETES_APT_KEY_FPR"
    sudo install -d -m 755 /etc/apt/keyrings
    sudo install -m 644 "$tmp/key.gpg" "$keyring"
    rm -rf "$tmp"
    echo "deb [signed-by=$keyring] https://pkgs.k8s.io/core:/stable:/$minor/deb/ /" | sudo tee "$apt_list" >/dev/null
    sudo tee "$apt_pin" >/dev/null <<EOF
Package: kubeadm kubelet kubectl
Pin: version $v-*
Pin-Priority: 1001

Package: cri-tools
Pin: version $v-*
Pin-Priority: 1001

Package: kubernetes-cni
Pin: version $KUBERNETES_CNI_VERSION-*
Pin-Priority: 1001
EOF
    sudo apt-get update -qq
    sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --allow-change-held-packages "${packages[@]}" >/dev/null
    sudo apt-mark hold "${packages[@]}" >/dev/null
    for p in kubeadm kubelet kubectl cri-tools; do
        [[ $(dpkg-query -W -f '${Version}' "$p") == "$v"-* ]] || die "$p is $(dpkg-query -W -f '${Version}' "$p"), not $v"
    done
    [[ $(dpkg-query -W -f '${Version}' kubernetes-cni) == "$KUBERNETES_CNI_VERSION"-* ]] || die "kubernetes-cni is not $KUBERNETES_CNI_VERSION"
    [[ $(/usr/bin/kubelet --version) == "Kubernetes $KUBERNETES_VERSION" ]] || die "kubelet reports '$(/usr/bin/kubelet --version)'"
    sudo systemctl enable --quiet kubelet
}

install_all() {
    valid_pins
    no_k3s
    host_prereqs
    install_containerd
    install_kubernetes
    log "containerd $CONTAINERD_VERSION, runc $RUNC_VERSION, kubeadm/kubelet/kubectl $KUBERNETES_VERSION installed"
}

server() {
    valid_node
    install_all
    if sudo test -f "$admin"; then
        log "control plane already initialized"
        sudo systemctl start containerd kubelet
    else
        # Secrets are encrypted at rest with a key made here, readable by root only.
        if ! sudo test -f /etc/kubernetes/enc/encryption.yaml; then
            sudo install -d -m 700 /etc/kubernetes/enc
            printf 'apiVersion: apiserver.config.k8s.io/v1\nkind: EncryptionConfiguration\nresources:\n  - resources: [secrets]\n    providers:\n      - secretbox:\n          keys:\n            - name: key1\n              secret: %s\n      - identity: {}\n' \
                "$(head -c 32 /dev/urandom | base64)" | sudo install -m 600 /dev/stdin /etc/kubernetes/enc/encryption.yaml
        fi
        # The control plane on the overlay address. Its own etcd (the API server's, not
        # Flaminio's metadata etcd, which holds 10.77.0.x:2379/2380) listens on 127.0.0.1 only:
        # kubeadm's preflight checks those ports on every address, hence the two ignored checks.
        # kube-controller-manager keeps kubeadm's --use-service-account-credentials=true, the
        # DaemonSet-controller identity the CSI admission policy expects.
        sudo tee /etc/kubernetes/flaminio-kubeadm.yaml >/dev/null <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
bootstrapTokens:
  - ttl: 1h0m0s
localAPIEndpoint:
  advertiseAddress: $NODE_IP
  bindPort: 6443
nodeRegistration:
  name: $NODE_NAME
  criSocket: $cri
  kubeletExtraArgs:
    - {name: node-ip, value: $NODE_IP}
    - {name: node-labels, value: flaminio.io/witness=true}
  ignorePreflightErrors: [Port-2379, Port-2380]
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: $KUBERNETES_VERSION
clusterName: flaminio-lab
controlPlaneEndpoint: $NODE_IP:6443
networking:
  podSubnet: 10.244.0.0/16
apiServer:
  certSANs: [$NODE_IP, 127.0.0.1]
  extraArgs:
    - {name: bind-address, value: $NODE_IP}
    - {name: encryption-provider-config, value: /etc/kubernetes/enc/encryption.yaml}
  extraVolumes:
    - {name: encryption, hostPath: /etc/kubernetes/enc, mountPath: /etc/kubernetes/enc, readOnly: true, pathType: Directory}
etcd:
  local:
    dataDir: /var/lib/etcd
    extraArgs:
      - {name: listen-client-urls, value: "https://127.0.0.1:2379"}
      - {name: advertise-client-urls, value: "https://127.0.0.1:2379"}
      - {name: listen-peer-urls, value: "https://127.0.0.1:2380"}
      - {name: initial-advertise-peer-urls, value: "https://127.0.0.1:2380"}
      - {name: initial-cluster, value: "$NODE_NAME=https://127.0.0.1:2380"}
EOF
        sudo kubeadm init --config /etc/kubernetes/flaminio-kubeadm.yaml --skip-token-print >&2
        log "control plane initialized on $NODE_IP"
    fi
    for _ in $(seq 1 60); do
        k get --raw /readyz >/dev/null 2>&1 && break
        sleep 2
    done
    k get --raw /readyz >/dev/null || die "the API server is not ready"
    for _ in $(seq 1 30); do
        k get pod -n kube-system "kube-controller-manager-$NODE_NAME" >/dev/null 2>&1 && break
        sleep 2
    done
    k get pod -n kube-system "kube-controller-manager-$NODE_NAME" -o jsonpath='{.spec.containers[0].command}' |
        grep -q '"--use-service-account-credentials=true"' ||
        die "kube-controller-manager runs without --use-service-account-credentials=true"
}

token() {
    local out
    out=$(sudo kubeadm token create --ttl 1h --print-join-command) || die "kubeadm token create failed"
    [[ $out =~ --token\ ([a-z0-9]{6}\.[a-z0-9]{16})\ .*--discovery-token-ca-cert-hash\ (sha256:[0-9a-f]{64}) ]] ||
        die "unexpected join command from kubeadm"
    echo "${BASH_REMATCH[1]} ${BASH_REMATCH[2]}"
}

agent() {
    valid_node
    : "${SERVER_IP:?}" "${TOKEN:?}" "${CA_HASH:?}"
    [[ $SERVER_IP =~ $ip4 ]] || die "invalid server address"
    [[ $TOKEN =~ ^[a-z0-9]{6}\.[a-z0-9]{16}$ && $CA_HASH =~ ^sha256:[0-9a-f]{64}$ ]] || die "invalid join token or CA hash"
    install_all
    if sudo test -f /etc/kubernetes/kubelet.conf; then
        log "already joined"
        sudo systemctl start containerd kubelet
        return
    fi
    local f=/etc/kubernetes/flaminio-join.yaml
    sudo install -d -m 755 /etc/kubernetes
    # The token goes in a root-only file, not on a command line.
    sudo install -m 600 /dev/stdin "$f" <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: $SERVER_IP:6443
    token: $TOKEN
    caCertHashes: [$CA_HASH]
nodeRegistration:
  name: $NODE_NAME
  criSocket: $cri
  kubeletExtraArgs:
    - {name: node-ip, value: $NODE_IP}
    - {name: node-labels, value: flaminio.io/storage=true}
EOF
    sudo kubeadm join --config "$f" >&2 || {
        sudo rm -f "$f"
        die "kubeadm join failed"
    }
    sudo rm -f "$f"
    log "joined $SERVER_IP as $NODE_NAME"
}

# flannel from its pinned release manifest, with one checked edit: the overlay interface.
cni() {
    : "${FLANNEL_VERSION:?}" "${FLANNEL_SHA256:?}"
    [[ $FLANNEL_VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && $FLANNEL_SHA256 =~ ^[0-9a-f]{64}$ ]] || die "invalid flannel pin"
    local tmp m
    tmp=$(mktemp -d)
    m=$tmp/kube-flannel.yml
    curl -fsSL --retry 3 -o "$m" "https://github.com/flannel-io/flannel/releases/download/$FLANNEL_VERSION/kube-flannel.yml"
    echo "$FLANNEL_SHA256  $m" | sha256sum -c --quiet || die "checksum mismatch for flannel $FLANNEL_VERSION's kube-flannel.yml"
    [[ $(grep -c '^        - --kube-subnet-mgr$' "$m") == 1 && $(grep -c '"Network": "10.244.0.0/16"' "$m") == 1 ]] ||
        die "flannel's manifest is not the expected one"
    sed -i 's/^        - --kube-subnet-mgr$/&\n        - --iface=wg0/' "$m"
    k apply -f - <"$m" >/dev/null
    rm -rf "$tmp"
    log "flannel $FLANNEL_VERSION applied (VXLAN over wg0)"
}

down() {
    local pods
    sudo systemctl stop kubelet 2>/dev/null || true
    # Pods' containers outlive the kubelet, and their shims outlive containerd.
    if systemctl is-active --quiet containerd && [[ -x /usr/bin/crictl ]]; then
        mapfile -t pods < <(sudo crictl --runtime-endpoint "$cri" pods -q 2>/dev/null)
        ((${#pods[@]} == 0)) || sudo crictl --runtime-endpoint "$cri" stopp "${pods[@]}" >/dev/null 2>&1 || true
    fi
    sudo systemctl stop containerd 2>/dev/null || true
    log "kubelet, pods and containerd stopped"
}

# A Flaminio device (/dev/ublkbN) mounted under the kubelet root: a filesystem stage or
# publication, or a raw-block publication (a bind of the device node; docs/upgrade/79).
flaminio_mounts() {
    findmnt -rn -v -o SOURCE,FSROOT,TARGET |
        awk '($1 ~ /^\/dev\/ublkb[0-9]+(\[|$)/ || $2 ~ /^\/ublkb[0-9]+$/) && $3 ~ /^\/var\/lib\/kubelet(\/|$)/'
}

uninstall() {
    local s pkgs t
    [[ -z $(flaminio_mounts) ]] ||
        die "a Flaminio volume is mounted under /var/lib/kubelet: drain the node first (make csi-undeploy): $(flaminio_mounts | tr '\n' ';')"
    # k3s's own uninstallers (an older lab's cluster, or the demo's agents).
    for s in k3s-uninstall.sh k3s-agent-uninstall.sh; do
        [[ ! -x /usr/local/bin/$s ]] || { sudo "/usr/local/bin/$s" >/dev/null 2>&1 || true; log "k3s removed ($s)"; }
    done
    sudo rm -rf /etc/rancher/k3s
    if [[ -x /usr/bin/kubeadm ]]; then
        [[ ! -e /etc/systemd/system/containerd.service ]] || sudo systemctl start containerd 2>/dev/null || true
        # remove-etcd-member would read its endpoint from the etcd Pod's annotation, the overlay
        # address, where the metadata etcd listens: skipped; this node's etcd data goes below.
        sudo kubeadm reset -f --skip-phases=remove-etcd-member --cri-socket "$cri" >/dev/null 2>&1 ||
            die "kubeadm reset failed"
    fi
    ! findmnt -rn -o TARGET | grep -qE '^/var/lib/kubelet(/|$)' ||
        die "mounts remain under /var/lib/kubelet after kubeadm reset: $(findmnt -rn -o TARGET | grep -E '^/var/lib/kubelet(/|$)' | tr '\n' ' ')"
    sudo systemctl disable --now kubelet >/dev/null 2>&1 || true
    sudo systemctl disable --now containerd >/dev/null 2>&1 || true
    mapfile -t pkgs < <(dpkg-query -W -f '${db:Status-Abbrev} ${Package}\n' "${packages[@]}" 2>/dev/null | awk '$1 !~ /^u/ {print $2}')
    if ((${#pkgs[@]})); then
        sudo apt-mark unhold "${pkgs[@]}" >/dev/null
        sudo DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq "${pkgs[@]}" >/dev/null
    fi
    sudo rm -f "$apt_list" "$apt_pin" "$keyring" /etc/systemd/system/containerd.service /usr/local/sbin/runc /etc/crictl.yaml \
        /etc/modules-load.d/flaminio-k8s.conf /etc/sysctl.d/90-flaminio-k8s.conf /opt/cni/bin/flannel \
        /etc/flaminio/kubelet-inventory.json
    for s in "${containerd_bins[@]}"; do sudo rm -f "/usr/local/bin/$s"; done
    sudo systemctl daemon-reload
    # What kubeadm reset leaves: its configuration and kubeconfigs, the kubelet root, the API
    # server's etcd data (/var/lib/etcd, never the metadata etcd's /var/lib/flaminio-etcd), the
    # CNI configuration, containerd's images and state, and the iptables rules. Never across a
    # mount.
    sudo rm -rf --one-file-system /etc/kubernetes /var/lib/kubelet /var/lib/etcd /etc/cni/net.d /var/lib/cni /run/flannel \
        /etc/containerd /var/lib/containerd /run/containerd
    sudo rmdir /opt/cni/bin /opt/cni 2>/dev/null || true
    for s in cni0 flannel.1; do ! ip link show "$s" >/dev/null 2>&1 || sudo ip link delete "$s"; done
    sudo ip netns list 2>/dev/null | awk '/^cni-/ {print $1}' | while read -r s; do sudo ip netns delete "$s"; done
    for t in iptables ip6tables; do
        command -v "$t-save" >/dev/null || continue
        sudo "$t-save" | { grep -v -e KUBE- -e CNI- -e FLANNEL -e flannel || true; } | sudo "$t-restore"
    done
    log "Kubernetes removed"
}

status() {
    local u
    for u in containerd kubelet; do
        echo "  $u: $(systemctl is-active "$u" 2>/dev/null || true)"
    done
    if [[ -x /usr/bin/kubelet ]]; then
        echo "  $(/usr/bin/kubelet --version), kubeadm $(/usr/bin/kubeadm version -o short 2>/dev/null)"
    else
        echo "  kubelet: not installed"
    fi
    [[ ! -e /usr/local/bin/k3s ]] || echo "  k3s: installed (remove it: CONFIRM=yes make k8s-uninstall)"
}

case "${1:-status}" in
    server) server ;;
    token) token ;;
    agent) agent ;;
    cni) cni ;;
    down) down ;;
    uninstall) uninstall ;;
    status) status ;;
    *) die "usage: kubeadm.sh server|token|agent|cni|down|uninstall|status" ;;
esac
