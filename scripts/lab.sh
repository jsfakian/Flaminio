#!/usr/bin/env bash
# Flaminio test lab: two servers, one libvirt/KVM VM on each. See docs/mvp-plan.md.
# Usually driven through the Makefile (`make help`). Usage: scripts/lab.sh COMMAND [ARGS...]
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
# shellcheck source=lab-multi.sh
source "$SCRIPTS/lab-multi.sh"
# shellcheck source=lab-bench-ab.sh
source "$SCRIPTS/lab-bench-ab.sh"

# Variables the host scripts need, as `env` arguments.
host_env() {
    local vm=${1:-} pairs=() v
    for v in LIBVIRT_POOL LIBVIRT_POOL_PATH LIBVIRT_NET LIBVIRT_BRIDGE HOST_STATE_DIR UBUNTU_CODENAME \
        IMAGE_URL VM_ROOT_GIB VM_DATA_GIB HOST_A_IP HOST_B_IFACE REPL_PORT; do
        pairs+=("$v=$(printf %q "${!v}")")
    done
    if [[ -n $vm ]]; then
        pairs+=("VM=$vm")
        for v in CPUS MEM_GIB MAC IP DATA_GIB; do
            pairs+=("VM_$v=$(printf %q "$(vmvar "$vm" "$v")")")
        done
    fi
    echo "${pairs[*]}"
}

vm_state() { hsh "$(vmvar "$1" HOST)" "LC_ALL=C virsh -c qemu:///system domstate $1 2>/dev/null || echo absent"; }
vm_is_off() { [[ $(vm_state "$1") == "shut off" ]]; }

cmd_check() {
    local host
    for host in $(hosts_of "${1:-all}"); do
        log "$host"
        hsh "$host" 'printf "  %-10s %s\n" os "$(. /etc/os-release; echo $PRETTY_NAME)" kernel "$(uname -r)" \
            cpus "$(nproc)" memory "$(free -g | awk "/Mem:/ {print \$2}") GiB" \
            kvm "$(test -e /dev/kvm && echo yes || echo NO)" \
            sudo "$(sudo -n true 2>/dev/null && echo passwordless || echo "needs password")" \
            libvirt "$(command -v virsh >/dev/null && virsh -c qemu:///system version --daemon 2>/dev/null | awk "/daemon/ {print \$NF}" || echo "not installed")" \
            "free disk" "$(df -h /var/lib/libvirt 2>/dev/null | awk "NR==2 {print \$4}" | grep . || df -h / | awk "NR==2 {print \$4}")"' ||
            warn "cannot reach $host"
    done
}

cmd_host_prep() {
    local host
    for host in $(hosts_of "${1:-all}"); do
        log "preparing $host"
        ENV_VARS=$(host_env) run_on_host "$host" "$SCRIPTS/host/prep.sh"
    done
}

# Renders a VM's cloud-init and domain files and uploads them to its host.
upload_vm_files() {
    local vm=$1 host dir f
    host=$(vmvar "$vm" HOST)
    dir="$LOCAL_STATE_DIR/$vm"
    mkdir -p "$dir"
    VM=$vm VM_CPUS=$(vmvar "$vm" CPUS) VM_MEM_GIB=$(vmvar "$vm" MEM_GIB) VM_MAC=$(vmvar "$vm" MAC)
    SSH_PUBKEY=$(<"$SSH_PUBKEY_FILE") INSTANCE_STAMP=$(date +%s)
    export VM VM_CPUS VM_MEM_GIB VM_MAC SSH_PUBKEY INSTANCE_STAMP
    render "$SCRIPTS/templates/user-data.yaml" >"$dir/user-data"
    render "$SCRIPTS/templates/meta-data.yaml" >"$dir/meta-data"
    render "$SCRIPTS/templates/libvirt-domain.xml" >"$dir/domain.xml"
    hsh "$host" "mkdir -p ~/$HOST_STATE_DIR/$vm"
    for f in user-data meta-data domain.xml; do
        hsh "$host" "cat > ~/$HOST_STATE_DIR/$vm/$f" <"$dir/$f"
    done
}

cmd_create() {
    local vm host
    [[ -r $SSH_PUBKEY_FILE ]] || die "SSH public key $SSH_PUBKEY_FILE not found (set SSH_PUBKEY_FILE)"
    for vm in $(vms_of "${1:-all}"); do
        host=$(vmvar "$vm" HOST)
        log "creating $vm on $host"
        upload_vm_files "$vm"
        ENV_VARS=$(host_env "$vm") run_on_host "$host" "$SCRIPTS/host/create-vm.sh"
        touch "$LOCAL_STATE_DIR/$vm/created"
    done
    for vm in $(vms_of "${1:-all}"); do
        wait_for "SSH on $vm" 600 vssh "$vm" true
        log "$vm: waiting for cloud-init"
        vssh "$vm" 'cloud-init status --wait >/dev/null 2>&1; cloud-init status | tail -1' || true
    done
}

# Applies the current domain template to existing VMs. Takes effect at their next boot.
cmd_redefine() {
    local vm host
    for vm in $(vms_of "${1:-all}"); do
        host=$(vmvar "$vm" HOST)
        upload_vm_files "$vm"
        # Keep the domain's UUID, or libvirt sees a different domain with the same name.
        hsh "$host" "set -e; f=~/$HOST_STATE_DIR/$vm/domain.xml; uuid=\$(virsh -c qemu:///system domuuid $vm);
            sed -i \"s|<name>$vm</name>|<name>$vm</name><uuid>\$uuid</uuid>|\" \$f;
            virsh -c qemu:///system define \$f" >/dev/null
        log "$vm redefined (takes effect at its next power cycle: make vm-restart FORCE=1)"
    done
}

# Reboots VMs: a clean reboot, or with FORCE=1 a hard reset (for a hung guest).
cmd_restart() {
    local vm host
    for vm in $(vms_of "${1:-all}"); do
        host=$(vmvar "$vm" HOST)
        if [[ ${FORCE:-0} == 1 ]]; then
            log "$vm: hard reset"
            hsh "$host" "virsh -c qemu:///system destroy $vm >/dev/null 2>&1; virsh -c qemu:///system start $vm" >/dev/null
        else
            log "$vm: rebooting"
            vssh "$vm" 'sudo systemctl reboot' >/dev/null 2>&1 || true
            sleep 10
        fi
    done
    for vm in $(vms_of "${1:-all}"); do wait_for "SSH on $vm" 300 vssh "$vm" true; done
}

# Shows the end of a VM's console log (kept on its host).
cmd_console_log() {
    local vm
    vm=$(vms_of "${1:-a}")
    hsh "$(vmvar "$vm" HOST)" "sudo tail -n ${LINES:-60} /var/log/libvirt/qemu/$vm-console.log"
}

cmd_start() {
    local vm
    for vm in $(vms_of "${1:-all}"); do
        if [[ $(vm_state "$vm") == running ]]; then
            log "$vm already running"
        else
            hsh "$(vmvar "$vm" HOST)" "virsh -c qemu:///system start $vm" >/dev/null
            log "$vm started"
        fi
    done
    for vm in $(vms_of "${1:-all}"); do wait_for "SSH on $vm" 300 vssh "$vm" true; done
}

cmd_stop() {
    local vm
    for vm in $(vms_of "${1:-all}"); do
        [[ $(vm_state "$vm") == running ]] || { log "$vm not running"; continue; }
        hsh "$(vmvar "$vm" HOST)" "virsh -c qemu:///system shutdown $vm" >/dev/null
        log "$vm: shutting down"
    done
    for vm in $(vms_of "${1:-all}"); do
        if ! (wait_for "$vm to power off" 120 vm_is_off "$vm"); then
            warn "$vm did not shut down cleanly; forcing it off"
            hsh "$(vmvar "$vm" HOST)" "virsh -c qemu:///system destroy $vm" >/dev/null || true
        fi
    done
}

cmd_destroy() {
    [[ ${CONFIRM:-} == yes ]] || die "this deletes the VMs and their disks; rerun with CONFIRM=yes"
    local vm
    for vm in $(vms_of "${1:-all}"); do
        log "destroying $vm"
        ENV_VARS=$(host_env "$vm") run_on_host "$(vmvar "$vm" HOST)" "$SCRIPTS/host/destroy-vm.sh"
        ssh-keygen -R "$(vmvar "$vm" IP)" -f "$LOCAL_STATE_DIR/known_hosts" >/dev/null 2>&1 || true
        rm -rf "${LOCAL_STATE_DIR:?}/$vm"
    done
}

cmd_status() {
    local vm state
    for vm in $(vms_of "${1:-all}"); do
        state=$(vm_state "$vm")
        printf '\033[1m%-6s\033[0m on %-14s %-10s %s\n' "$vm" "$(vmvar "$vm" HOST)" "$state" "$(vmvar "$vm" IP)"
        [[ $state == running ]] || continue
        vssh "$vm" 'disk=$(lsblk -dn -o PATH,SERIAL | awk "\$2 ~ /data/ {print \$1; exit}");
            bad=""; for c in $(seq 0 $(($(nproc) - 1))); do taskset -c "$c" true 2>/dev/null || bad="$bad $c"; done
            printf "       vCPU health: %s; CET: %s\n" "${bad:+FAILING on vCPU$bad}${bad:-all $(nproc) run processes}" \
                "$(grep -qw user_shstk /proc/cpuinfo && echo on || echo off)"
            printf "       kernel %s, %s vCPU, %s GiB, ublk %s, data %s %s, rust %s\n" "$(uname -r)" "$(nproc)" \
                "$(free -g | awk "/Mem:/ {print \$2}")" "$(test -e /dev/ublk-control && echo ready || echo missing)" \
                "${disk:-none}" "$(lsblk -dn -o SIZE "$disk" 2>/dev/null)" \
                "$($HOME/.cargo/bin/cargo --version 2>/dev/null | cut -d" " -f2 || echo none)"' 2>/dev/null ||
            echo "       (not reachable over SSH yet)"
    done
}

cmd_ssh() { vssh_tty "$(vms_of "${1:-a}")"; }
vssh_tty() {
    local jump
    jump=$(vm_jump "$1")
    ssh -t -o "UserKnownHostsFile=$LOCAL_STATE_DIR/known_hosts" -o StrictHostKeyChecking=accept-new \
        ${SSH_IDENTITY:+-i "$SSH_IDENTITY"} ${jump:+-J "$jump"} "$VM_USER@$(vmvar "$1" IP)"
}

cmd_console() {
    local vm host jump
    vm=$(vms_of "${1:-a}")
    host=$(vmvar "$vm" HOST)
    if on_host "$host"; then
        virsh -c qemu:///system console "$vm"
        return
    fi
    jump=$(host_jump "$host")
    ssh -t ${jump:+-J "$jump"} "$host" "virsh -c qemu:///system console $vm"
}

cmd_exec() {
    local vm
    vm=$(vms_of "$1")
    shift
    vssh "$vm" "$@"
}

cmd_provision() {
    local vm out
    for vm in $(vms_of "${1:-all}"); do
        log "provisioning $vm"
        out=$(ENV_VARS="GUEST_KERNEL_ARGS=$(printf %q "$GUEST_KERNEL_ARGS")" run_on_vm "$vm" "$SCRIPTS/guest/provision.sh" | tee /dev/stderr)
        if [[ $out == *REBOOT_REQUIRED* ]]; then
            cmd_restart "$vm"
            ENV_VARS="GUEST_KERNEL_ARGS=$(printf %q "$GUEST_KERNEL_ARGS")" run_on_vm "$vm" "$SCRIPTS/guest/provision.sh" |
                grep -E "kernel args|cet" >&2
        fi
    done
}

# Copies the working tree (tracked and untracked, minus ignored files) into ~/flaminio, keeping
# the VM's build cache, then builds. With `1` as its second argument, it then builds flaminio-io
# again, with the corruption fixture of the scrub's lab check (docs/issues/46). Only the `deploy`
# command passes it. flaminio-io alone: the other programs would get the store's part of it.
cmd_deploy() { # [VMS] [FIXTURE]
    local vm
    for vm in $(vms_of "${1:-all}"); do
        log "deploying working tree to $vm"
        (cd "$REPO_ROOT" && git ls-files -co --exclude-standard -z |
            COPYFILE_DISABLE=1 tar --null -T - -czf -) |
            vssh "$vm" 'set -e; mkdir -p ~/flaminio/dataplane
                find ~/flaminio -mindepth 1 -maxdepth 1 ! -name dataplane -exec rm -rf {} +
                find ~/flaminio/dataplane -mindepth 1 -maxdepth 1 ! -name target -exec rm -rf {} +
                tar -xzf - -C ~/flaminio 2>/dev/null'
        run_on_vm "$vm" "$SCRIPTS/guest/build.sh"
        [[ ${2:-} == 1 ]] || continue
        run_on_vm "$vm" "$SCRIPTS/guest/build.sh" -p flaminio-io --features flaminio-io/lab-tools
        warn "$vm: A FIXTURE BUILD OF flaminio-io IS INSTALLED (LAB_TOOLS=1): its control socket can pin stored blocks for the scrub check's damage. Not for measurements. It runs from the node's next start; make deploy without LAB_TOOLS replaces it"
    done
}

# test [VM] [CARGO_ARGS...]
# clippy on Linux in a VM: covers code that only compiles there (io_uring, ublk).
cmd_lint() {
    local vm
    vm=$(vms_of "${1:-a}")
    log "clippy on $vm (Linux-only code included), without and with the lab's fixture"
    vssh "$vm" '$HOME/.cargo/bin/rustup component add clippy >/dev/null 2>&1; cd $HOME/flaminio/dataplane &&
        { $HOME/.cargo/bin/cargo clippy --release --all-targets --message-format=short -- -D warnings &&
        $HOME/.cargo/bin/cargo clippy --release --all-targets --message-format=short --features flaminio-io/lab-tools -p flaminio-store -p flaminio-node -p flaminio-io -- -D warnings
        } 2>&1 |
        grep -E "^(crates|error|warning)" | grep -v "could not compile" | sort -u; exit ${PIPESTATUS[0]}'
}

cmd_test() {
    local which=${1:-a} vm
    shift || true
    for vm in $(vms_of "$which"); do
        log "testing on $vm"
        ENV_VARS="PROPTEST_CASES=${PROPTEST_CASES:-256}" run_on_vm "$vm" "$SCRIPTS/guest/test.sh" "$@"
    done
}

cmd_bench_raw() {
    local vm out
    for vm in $(vms_of "${1:-all}"); do
        log "raw-disk fio baseline on $vm (${RUNTIME:-30}s per job)"
        out=$(run_detached "$vm" "$SCRIPTS/guest/fio-raw.sh" "${RUNTIME:-30}" "${JOBS:-read}" | tee /dev/stderr | tail -1)
        mkdir -p "$LOCAL_STATE_DIR/results/$vm"
        vssh "$vm" "tar -czf - -C $(dirname "$out") $(basename "$out")" | tar -xzf - -C "$LOCAL_STATE_DIR/results/$vm"
        log "results saved in .lab/results/$vm/$(basename "$out")"
    done
}

cmd_bench_store() {
    local vm out
    for vm in $(vms_of "${1:-all}"); do
        log "replica-store benchmark on $vm (${RUNTIME:-30}s per job)"
        out=$(ENV_VARS="FORMAT=${FORMAT:-1} JOURNAL=${JOURNAL:-}" run_detached "$vm" "$SCRIPTS/guest/store-bench.sh" "${RUNTIME:-30}" "${JOBS:-read}" |
            tee /dev/stderr | tail -1)
        mkdir -p "$LOCAL_STATE_DIR/results/$vm"
        vssh "$vm" "tar -czf - -C $(dirname "$out") $(basename "$out")" | tar -xzf - -C "$LOCAL_STATE_DIR/results/$vm"
        log "results saved in .lab/results/$vm/$(basename "$out")"
    done
}

# ublk frontend on a VM (default a): up|down|status|smoke|fio
cmd_ublk() {
    local action=${1:-status} vm out
    vm=$(vms_of "${2:-a}")
    case "$action" in
        fio)
            out=$(ENV_VARS="FILL=${FILL:-1}" run_detached "$vm" "$SCRIPTS/guest/ublk.sh" fio "${RUNTIME:-30}" | tee /dev/stderr | tail -1)
            mkdir -p "$LOCAL_STATE_DIR/results/$vm"
            vssh "$vm" "tar -czf - -C $(dirname "$out") $(basename "$out")" | tar -xzf - -C "$LOCAL_STATE_DIR/results/$vm"
            log "results saved in .lab/results/$vm/$(basename "$out")"
            ;;
        smoke) run_detached "$vm" "$SCRIPTS/guest/ublk.sh" smoke ;;
        *) ENV_VARS="FORMAT=${FORMAT:-0} VOLUME_SIZE=${VOLUME_SIZE:-64G} REPLICA=${REPLICA:-}" \
            run_on_vm "$vm" "$SCRIPTS/guest/ublk.sh" "$action" ;;
    esac
}

# Replica service on a VM (default b): up (FORMAT=1 reformats) | down | status
cmd_replica() {
    ENV_VARS="FORMAT=${FORMAT:-0} REPL_PORT=$REPL_PORT" run_on_vm "$(vms_of "${2:-b}")" "$SCRIPTS/guest/replica.sh" "${1:-status}"
}

# RF=2: replica service on VM b, volume target on VM a mirroring to it through HOST_B.
cmd_repl_up() {
    FORMAT=${FORMAT:-0} cmd_replica up b
    FORMAT=${FORMAT:-0} REPLICA="$HOST_B_IP:$REPL_PORT" cmd_ublk up a
    log "fl-a: /dev/ublkb0 mirrors to fl-b (watch: make ublk-status)"
}

cmd_repl_down() {
    cmd_ublk down a
    cmd_replica down b
}

# Stops both sides and compares per-chunk checksums of the two replicas.
cmd_repl_verify() {
    cmd_repl_down
    local a b
    a=$(ENV_VARS="VOLUME_SIZE=${VOLUME_SIZE:-64G}" run_on_vm "$VM_A" "$SCRIPTS/guest/digest.sh")
    b=$(ENV_VARS="VOLUME_SIZE=${VOLUME_SIZE:-64G}" run_on_vm "$VM_B" "$SCRIPTS/guest/digest.sh")
    log "fl-a: $(tail -1 <<<"$a")   fl-b: $(tail -1 <<<"$b")"
    if [[ $a == "$b" ]]; then
        log "OK: both replicas hold identical data"
    else
        diff <(echo "$a") <(echo "$b") | head -20 >&2
        die "replicas differ"
    fi
}

# Writes with verification on VM a while the replica on VM b is stopped and restarted, then
# checks that the volume came back in sync and that both replicas are identical.
cmd_repl_fault() {
    local load_pid rc=0
    log "write load with verification on fl-a; fl-b's replica stops after 10 s, restarts 15 s later"
    run_detached "$VM_A" "$SCRIPTS/guest/write-load.sh" &
    load_pid=$!
    sleep 10
    cmd_replica down b
    sleep 15
    cmd_replica up b
    wait "$load_pid" || rc=$?
    ((rc == 0)) || die "write load failed (exit $rc): writes must not fail while the replica is down"
    log "write load finished and verified; waiting for the replica to come back in sync"
    local start=$SECONDS state
    while :; do
        state=$(vssh "$VM_A" "sudo journalctl -u flaminio-io -o cat | grep -E 'replica .*: (InSync|Resyncing|Down)' | tail -1")
        [[ $state == *InSync* ]] && break
        ((SECONDS - start < 900)) || die "not in sync after 15 min: $state"
        sleep 10
    done
    log "in sync after $((SECONDS - start)) s"
    cmd_repl_verify
}

# The port forwards each host needs, as forward.sh rules: replication to VM b (TCP), and the
# overlay port of every VM (UDP), each open to the other server only. When DEMO_CP_SRC_IP is set
# (Mac control-plane demo), the same UDP forwards also accept that source.
forward_rules() {
    local host=$1 vm other rules=()
    if [[ $host == "$HOST_B" ]]; then
        rules+=("tcp/$REPL_PORT/$VM_B_IP/$REPL_PORT/$HOST_A_IP")
    fi
    for vm in $(vms_of overlay); do
        [[ $(vmvar "$vm" HOST) == "$host" ]] || continue
        other=$HOST_A_IP
        [[ $host == "$HOST_A" ]] && other=$HOST_B_IP
        rules+=("udp/$(vmvar "$vm" WG_FWD)/$(vmvar "$vm" IP)/$WG_PORT/$other")
        if [[ -n ${DEMO_CP_SRC_IP:-} ]]; then
            rules+=("udp/$(vmvar "$vm" WG_FWD)/$(vmvar "$vm" IP)/$WG_PORT/$DEMO_CP_SRC_IP")
        fi
    done
    echo "${rules[*]}"
}

net_forward() {
    local host iface
    for host in $HOST_A $HOST_B; do
        iface=$HOST_B_IFACE
        [[ $host == "$HOST_A" ]] && iface=$HOST_A_IFACE
        ENV_VARS="IFACE=$iface LIBVIRT_BRIDGE=$LIBVIRT_BRIDGE RULES=$(printf %q "$(forward_rules "$host")")" \
            run_on_host "$host" "$SCRIPTS/host/forward.sh" "$1"
    done
}
cmd_net_setup() { net_forward up; }
cmd_net_teardown() { net_forward down; }

# Sends a message from VM a to HOST_B:REPL_PORT and checks that VM b receives it.
cmd_net_check() {
    local msg got rc
    msg="flaminio-$(date +%s)"
    log "$VM_A -> $HOST_B_IP:$REPL_PORT -> $VM_B:$REPL_PORT"
    got=$(mktemp)
    run_on_vm "$VM_B" "$SCRIPTS/guest/net-listen.sh" "$REPL_PORT" 20 >"$got" &
    sleep 3
    rc=0
    run_on_vm "$VM_A" "$SCRIPTS/guest/net-send.sh" "$HOST_B_IP" "$REPL_PORT" "$msg" || rc=$?
    wait || true
    if [[ $rc -eq 0 && $(<"$got") == "$msg" ]]; then
        log "OK: $VM_B received the message"
    else
        rm -f "$got"
        die "message did not arrive (send exit $rc). Check: make net-setup, ufw on $HOST_B, VM networking"
    fi
    rm -f "$got"
}

# --- Phase 1: overlay, etcd and the metadata service on all three VMs ---

# An overlay member's server, and the port its WireGuard listens on: a VM's, or a physical
# node's own (PHYS_WG_PORT, on the server's uplink and its libvirt bridge).
member_host() { if is_phys "$1"; then physvar "$1" HOST; else vmvar "$1" HOST; fi; }
member_port() { if is_phys "$1"; then echo "$PHYS_WG_PORT"; else echo "$WG_PORT"; fi; }

# The address at which member $1 reaches member $2's WireGuard port: on the same server, the
# VM's address or the server's bridge address; across, the other server's uplink: a VM's port
# forward there (open to this server's address only), or the server's own port.
wg_endpoint() {
    local from=$1 to=$2
    if [[ $(member_host "$from") == "$(member_host "$to")" ]]; then
        if is_phys "$to"; then echo "$PHYS_BRIDGE_IP:$PHYS_WG_PORT"; else echo "$(vmvar "$to" IP):$WG_PORT"; fi
    elif is_phys "$to"; then
        echo "$(host_ip "$(member_host "$to")"):$PHYS_WG_PORT"
    else
        echo "$(host_ip "$(vmvar "$to" HOST)"):$(vmvar "$to" WG_FWD)"
    fi
}

# Every overlay member: the VMs, and the physical nodes `phys up` added.
mesh_members() { echo "$(vms_of overlay) $(phys_members)"; }

# The first line of every overlay configuration: scripts/host/phys-node.sh recognizes its own
# wg0 by it.
WG_MARK="# flaminio-lab overlay (scripts/lab.sh mesh up)"

# One member's wg0 configuration: wg_conf MEMBER, with the public keys in the array pub.
wg_conf() {
    local vm=$1 peer conf
    conf="$WG_MARK
[Interface]
Address = $(member_wg "$vm")/24
ListenPort = $(member_port "$vm")
PostUp = wg set %i private-key /etc/wireguard/wg0.key
"
    for peer in $(mesh_members); do
        [[ $peer == "$vm" ]] && continue
        conf+="
[Peer]
# $peer
PublicKey = ${pub[$peer]}
AllowedIPs = $(member_wg "$peer")/32
Endpoint = $(wg_endpoint "$vm" "$peer")
PersistentKeepalive = 25
"
    done
    printf '%s' "$conf"
}

# mesh up|down|status|check
cmd_mesh() {
    local action=${1:-status} vm peer
    declare -A pub
    case "$action" in
        up)
            for vm in $(mesh_members); do
                pub[$vm]=$(run_on_member "$vm" "$SCRIPTS/guest/wg.sh" key | tail -1)
            done
            for vm in $(mesh_members); do
                ENV_VARS="WG_CONF=$(wg_conf "$vm" | base64 | tr -d '\n')" run_on_member "$vm" "$SCRIPTS/guest/wg.sh" up
            done
            cmd_mesh check
            ;;
        check)
            local bad=0
            for vm in $(mesh_members); do
                for peer in $(mesh_members); do
                    [[ $peer == "$vm" ]] && continue
                    # Then up to 12 s for the first reply: WireGuard retries a lost handshake
                    # only after 5 s, so a pair can miss the first window just after mesh up.
                    if member_ssh "$vm" "ping -c 3 -i 0.3 -W 2 -q $(member_wg "$peer") >/dev/null ||
                        ping -c 1 -w 12 -q $(member_wg "$peer") >/dev/null" </dev/null; then
                        log "$vm -> $peer ($(member_wg "$peer")): ok"
                    else
                        warn "$vm -> $peer ($(member_wg "$peer")): no reply"
                        bad=1
                    fi
                done
            done
            ((bad == 0)) || {
                [[ -z $(phys_members) ]] || die "overlay incomplete: a server's firewall may drop it (make phys-firewall, docs/lab.md), or make net-setup, make mesh-up"
                die "overlay incomplete (make net-setup? make mesh-up?)"
            }
            ;;
        down | status)
            for vm in $(mesh_members); do run_on_member "$vm" "$SCRIPTS/guest/wg.sh" "$action"; done
            ;;
        *) die "usage: mesh up|down|status|check" ;;
    esac
}

etcd_cluster() {
    local vm parts=()
    for vm in $(vms_of cluster); do parts+=("$vm=https://$(vmvar "$vm" WG):2380"); done
    (IFS=,; echo "${parts[*]}")
}

etcd_endpoints() {
    local vm parts=()
    for vm in $(vms_of cluster); do parts+=("https://$(vmvar "$vm" WG):2379"); done
    (IFS=,; echo "${parts[*]}")
}

# etcd up|down|status|wipe [VM selector, default cluster]
cmd_etcd() {
    local action=${1:-status} vm
    for vm in $(vms_of "${2:-cluster}"); do
        case "$action" in
            up)
                ENV_VARS="ETCD_VERSION=$ETCD_VERSION" run_on_vm "$vm" "$SCRIPTS/guest/etcd.sh" install
                ENV_VARS="NAME=$vm IP=$(vmvar "$vm" WG) CLUSTER=$(etcd_cluster)" run_on_vm "$vm" "$SCRIPTS/guest/etcd.sh" up
                ;;
            wipe)
                [[ ${CONFIRM:-} == yes ]] || die "this deletes the metadata; rerun with CONFIRM=yes"
                run_on_vm "$vm" "$SCRIPTS/guest/etcd.sh" wipe
                ;;
            down | status)
                [[ $action == status ]] && log "$vm"
                run_on_vm "$vm" "$SCRIPTS/guest/etcd.sh" "$action"
                ;;
            *) die "usage: etcd up|down|status|wipe [VM]" ;;
        esac
    done
}

# Builds flaminio-meta for Linux here, into $LOCAL_STATE_DIR/bin.
meta_build() {
    log "building flaminio-meta for linux/amd64"
    (cd "$REPO_ROOT" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o "$LOCAL_STATE_DIR/bin/flaminio-meta" ./meta/cmd/flaminio-meta)
}

# How long an instance may take to answer after its restart by `meta flags`, in s.
: "${META_WAIT:=60}"

# meta flags [VM selector]: VOLUME_EXPANSION=0|1, QOS=0|1 or both on each metadata instance, one at a time; a flag that
# is not given stays as it is. It stops at the first that does not answer after its restart. An answer shows no flag: a
# check does what the flag allows, through each instance.
meta_flags() {
    local vm vms name given="" undo=""
    for name in VOLUME_EXPANSION QOS; do
        [[ -n ${!name:-} ]] || continue
        [[ ${!name} =~ ^[01]$ ]] || die "$name must be 0 or 1: make meta-flags [VOLUME_EXPANSION=0|1] [QOS=0|1] [VM=a|b|w]"
        given+="$name=${!name} " undo+="$name=0 "
    done
    [[ -n $given ]] || die "no flag given: make meta-flags [VOLUME_EXPANSION=0|1] [QOS=0|1] [VM=a|b|w]"
    [[ $META_WAIT =~ ^[1-9][0-9]{0,3}$ ]] || die "META_WAIT must be 1 to 9999 seconds"
    vms=$(vms_of "${1:-cluster}") || return
    for vm in $vms; do
        ENV_VARS="$given" run_on_vm "$vm" "$SCRIPTS/guest/meta.sh" flags ||
            die "$vm: setting its flags failed (above). No VM after it was touched"
        (wait_for "the metadata service on $vm" "$META_WAIT" metactl "$VM_A" "$vm" nodes) ||
            die "the metadata service on $vm does not answer. No VM after it was touched. Its log: scripts/lab.sh exec $vm sudo journalctl -n 30 -u flaminio-meta. To undo: make meta-flags ${undo}VM=$vm"
    done
}

# meta up|flags|down|status [VM selector, default cluster]: builds flaminio-meta for Linux here, and
# runs it on each VM against the whole etcd cluster.
cmd_meta() {
    local action=${1:-status} vm bin="$LOCAL_STATE_DIR/bin/flaminio-meta"
    if [[ $action == flags ]]; then
        meta_flags "${2:-cluster}"
        return
    fi
    if [[ $action == up ]]; then
        meta_build
    fi
    for vm in $(vms_of "${2:-cluster}"); do
        case "$action" in
            up)
                vssh "$vm" "cat > ~/flaminio-meta" <"$bin"
                ENV_VARS="LISTEN=$(vmvar "$vm" WG):$META_PORT ETCD=$(etcd_endpoints) TRUST_DOMAIN=$TRUST_DOMAIN" \
                    run_on_vm "$vm" "$SCRIPTS/guest/meta.sh" up
                ;;
            down | status) run_on_vm "$vm" "$SCRIPTS/guest/meta.sh" "$action" ;;
            *) die "usage: meta up|flags|down|status [VM]" ;;
        esac
    done
    # Not for one instance: until all are new, an old one's changes would be missing from the ledgers.
    [[ $action != up || ${2:-cluster} != cluster ]] || capacity_init
}

# The ledgers of the nodes that have none, from the records (#72): those registered before there were any.
capacity_init() {
    local rc=0
    meta_retry capacity-init || rc=$?
    ((rc != 255)) || lost "$VM_A"
    if ((rc == 1)) && [[ $META_ERR == *"identity mode is not active"* ]]; then
        log "capacity ledgers: none yet, the identity mode is not ACTIVE. If nodes are registered already, run make meta-up again once it is"
        return 0
    fi
    ((rc == 0 || rc == 2)) || meta_failed capacity-init "$META_ERR"
    log "capacity ledgers: $(jq -r '[.nodes[]? | "\(.node) \((.recordedBytes // "0" | tonumber) / 1073741824 | floor) GiB"
        + (if .initialized then " (initialized)" else "" end)] | join(", ")' <<<"$META_OUT")"
    ((rc == 0)) || warn "$META_ERR"
}

# Runs flaminio-meta's client in VM $1 against the metadata service on VM $2, as the identity
# AS (default: the lab administrator, whose key is on fl-a).
metactl() {
    local vm=$1 server=$2 as=${AS:-admin}
    shift 2
    local p=/etc/flaminio/pki
    vssh "$vm" "sudo /usr/local/bin/flaminio-meta --server $(vmvar "$server" WG):$META_PORT \
        --cert $p/$as.crt --key $p/$as.key --ca $p/ca.crt $(printf '%q ' "$@")"
}

ca_tool() {
    local bin="$LOCAL_STATE_DIR/bin/flaminio-ca"
    if [[ ! -x $bin || -n $(find "$REPO_ROOT/control/cmd/flaminio-ca" "$REPO_ROOT/pkg/pki" -newer "$bin" -name '*.go' 2>/dev/null) ]]; then
        (cd "$REPO_ROOT" && go build -o "$bin" ./control/cmd/flaminio-ca) || return
    fi
    "$bin" "$@"
}

# Issues identity NAME on VM: the VM makes a new key and a CSR, CA_DIR signs it, and the VM puts
# both in place together. Nothing is restarted: the processes watch their files (ADR 0013).
#   issue VM NAME CA_DIR SPIFFE_ID FLAGS...   (FLAGS: --server, --client, --ip ...)
issue() {
    local vm=$1 name=$2 ca=$3 id=$4 csr cert run life=(--days "$CERT_DAYS")
    shift 4
    # This run's own files there, whatever other run renews the same name.
    run=$(date +%s)$$
    [[ -z $CERT_LIFE ]] || life=(--life "$CERT_LIFE")
    csr=$(ENV_VARS="RUN=$run" run_on_member "$vm" "$SCRIPTS/guest/pki.sh" csr "$name") || return
    cert=$(ca_tool sign "$ca" --id "$id" "${life[@]}" "$@" <<<"$csr") || return
    ENV_VARS="RUN=$run CERT=$(base64 <<<"$cert" | tr -d '\n')" run_on_member "$vm" "$SCRIPTS/guest/pki.sh" install "$name" || return
    log "$vm: $name.crt for $id"
}

# put_file VM NAME FILE: one of the files that are not a pair. The token key is among them: its
# content goes on stdin, so the script, which has no secret, is in the command line instead: in single
# quotes, for the login shell of a server may be any (printf %q writes newlines as only bash reads them).
put_file() {
    local vm=$1 name=$2 file=$3 script
    script=$(cat "$SCRIPTS/guest/common.sh" "$SCRIPTS/guest/pki.sh" | sed "s/'/'\\\\''/g") || return
    { base64 <"$file" && echo .end; } | member_ssh "$vm" "bash -c '$script' pki.sh file $(printf %q "$name")"
}

# The identities of a VM or a physical node, a line each: NAME CA ID FLAGS... (CA: a directory of
# .lab/pki). The workload CA (flaminio) signs identities; the etcd CA signs only etcd members and
# the metadata service's etcd clients. Where each lands is scripts/guest/pki.sh's table.
identities() {
    local vm=$1 ip node="spiffe://$TRUST_DOMAIN/flaminio/node/$1"
    ip=$(member_wg "$vm") || return
    if ! is_phys "$vm"; then
        echo "etcd etcd $node/etcd --server --client --ip $ip"
        echo "meta-etcd etcd $node/meta --client"
        echo "meta flaminio $node/meta --server --ip $ip"
    fi
    echo "io flaminio $node/io --server --client --ip $ip"
    # The node's agent (the CSI node plugin, for now): it restarts the targets the metadata
    # service places on its node.
    [[ $vm == "$VM_W" ]] || echo "agent flaminio $node/agent --client"
    # The lab administrator works from fl-a, and from fl-w when fl-a is cut off.
    [[ $vm != "$VM_A" && $vm != "$VM_W" ]] || echo "admin flaminio spiffe://$TRUST_DOMAIN/flaminio/admin/lab --client"
    # `csi deploy` issues it, not `pki issue`.
    [[ $vm != "$VM_W" ]] || echo "csi-controller flaminio spiffe://$TRUST_DOMAIN/flaminio/admin/csi-controller --client"
}

# issue_identity VM NAME: issues NAME as its line of `identities VM` says.
issue_identity() {
    local line words
    line=$(identities "$1" | grep -- "^$2 ") || die "$1 has no identity '$2'"
    read -r -a words <<<"$line"
    issue "$1" "$2" "$LOCAL_STATE_DIR/pki/${words[1]}" "${words[@]:2}"
}

# pki init|issue [VM]|renew [VM...]: the lab's two CAs and token key (on this workstation), every
# identity of every VM, and the renewal of those with less than half their life left.
cmd_pki() {
    local dir="$LOCAL_STATE_DIR/pki" vm name names
    case "${1:-}" in
        init)
            [[ -f $dir/flaminio/ca.crt ]] || ca_tool init "$dir/flaminio" "Flaminio lab workload CA"
            [[ -f $dir/etcd/ca.crt ]] || ca_tool init "$dir/etcd" "Flaminio lab etcd CA"
            [[ -f $dir/token.key ]] || ca_tool token-key "$dir/token.key"
            log "CAs and token key in $dir"
            ;;
        issue)
            [[ -f $dir/flaminio/ca.crt ]] || cmd_pki init
            for vm in $(vms_of "${2:-cluster}"); do
                put_file "$vm" ca.crt "$dir/flaminio/ca.crt"
                put_file "$vm" etcd-ca.crt "$dir/etcd/ca.crt"
                put_file "$vm" token.key "$dir/token.key"
                put_file "$vm" token.pub "$dir/token.key.pub"
                names=$(identities "$vm" | awk '$1 != "csi-controller" { print $1 }')
                for name in $names; do issue_identity "$vm" "$name"; done
            done
            ;;
        renew) pki_renew "${@:2}" ;;
        *) die "usage: pki init | issue [VM] | renew [VM...]" ;;
    esac
}

# renew_names VM NAME...: issues each, whatever fails, and prints those it could not. 255 if the
# connection was lost, which ends it, else 1 if one failed.
renew_names() {
    local vm=$1 name rc worst=0
    shift
    while (($# > 0)); do
        name=$1 rc=0
        # A subshell: a die ends this identity only.
        (issue_identity "$vm" "$name" </dev/null) >&2 || rc=$?
        if ((rc == 255)); then
            echo "$@"
            return 255
        fi
        ((rc == 0)) || { echo "$name"; worst=1; }
        shift
    done
    return "$worst"
}

# renew_vm VM: renews what is due there. What the VM prints is data: a name is issued only for a
# line that is exactly "NAME due", with NAME one of its identities. Prints the names not renewed;
# 255 if the VM cannot be reached, PHYS_CHANGED as phys_checked, else 1 if something failed.
renew_vm() {
    local vm=$1 names name out rc=0 force=0 due=() missed=() left
    [[ ${FORCE:-0} != 1 ]] || force=1
    names=$(identities "$vm" | cut -d' ' -f1) || return
    # shellcheck disable=SC2086 # one word per name
    out=$(ENV_VARS="FORCE=$force" run_on_member "$vm" "$SCRIPTS/guest/pki.sh" due $names </dev/null) || rc=$?
    if ((rc != 0)); then
        echo "$names"
        ((rc == 255)) || rc=1
        return "$rc"
    fi
    for name in $names; do
        if grep -qxF -- "$name due" <<<"$out"; then
            due+=("$name")
        elif ! grep -qxE -- "$name (fresh|absent)" <<<"$out"; then
            warn "$vm: no answer about $name"
            missed+=("$name") rc=1
        fi
    done
    if ((${#due[@]} > 0)); then
        local renew=(renew_names "$vm" "${due[@]}") r=0
        # On a server, between two snapshots of its containers, as all that changes it.
        ! is_phys "$vm" || renew=(phys_checked "$vm" "the renewal" "${renew[@]}")
        left=$("${renew[@]}") || r=$?
        # Stopped before it could say which: every name. A changed container is found after them.
        ((r == 0 || r == PHYS_CHANGED)) || [[ -n $left ]] || left=${due[*]}
        # shellcheck disable=SC2206 # one word per name
        missed+=($left)
        ((r == 0 || rc == 1)) || rc=$r
        ((rc == 0 || rc == 255)) || rc=1
        ((r != PHYS_CHANGED)) || rc=$r
    fi
    if [[ $vm == "$VM_W" ]] && ((rc != 255)) && ! grep -qxF "csi-controller absent" <<<"$out"; then
        local r=0
        (renew_controller_secret) >&2 || r=$?
        if ((r == 255 && rc == 0)); then rc=255; elif ((r != 0)); then rc=1; fi
        ((r == 0)) || missed+=("csi-controller(Secret)")
    fi
    ((${#missed[@]} == 0)) || echo "${missed[@]}"
    return "$rc"
}

# renew_pass VM...: each in turn, whatever happens to the others.
renew_pass() {
    local vm rc left lost=0 bad=0 changed=0 report=()
    for vm; do
        rc=0
        left=$(renew_vm "$vm") || rc=$?
        left=${left//$'\n'/ }
        case $rc in
            0) log "$vm: every pair there has half its life left, or is renewed" ;;
            255) lost=1 report+=("$vm: unreachable; not renewed: $left") ;;
            "$PHYS_CHANGED") changed=1 report+=("$vm: the server's containers changed during the renewal, or cannot be listed (above): check them now; not renewed: ${left:-none}") ;;
            *) bad=1 report+=("$vm: failed: $left") ;;
        esac
    done
    for left in "${report[@]}"; do warn "$left"; done
    ((changed == 0)) || return "$PHYS_CHANGED"
    ((bad == 0)) || return 1
    ((lost == 0)) || return 255
}

# pki renew [VM...] (default: every VM; a physical node only if it is named): one pass, or with
# EVERY=<n>s|m|h|d a pass that often, until interrupted. FORCE=1 renews every pair that is there.
# It restarts nothing. Exits 255 if only unreachable VMs were left out, 1 on any other failure. A
# server whose containers changed ends it after that pass, also with EVERY: the next pass would take
# the change for the state to keep.
pki_renew() {
    local dir="$LOCAL_STATE_DIR/pki" vms=() arg names name rc every=0
    if [[ -n ${EVERY:-} ]]; then
        [[ $EVERY =~ ^([1-9][0-9]{0,5})([smhd])$ ]] || die "EVERY must be a number of s, m, h or d (1h), not '$EVERY'"
        every=${BASH_REMATCH[1]}
        case ${BASH_REMATCH[2]} in m) every=$((every * 60)) ;; h) every=$((every * 3600)) ;; d) every=$((every * 86400)) ;; esac
    fi
    (($# > 0)) || set -- overlay
    for arg; do
        if is_phys "$arg"; then names=$arg; else names=$(vms_of "$arg") || return; fi
        # Each once a pass: a server whose containers changed is not worked on again.
        for name in $names; do [[ " ${vms[*]} " == *" $name "* ]] || vms+=("$name"); done
    done
    # It never makes a CA: the old one signed what the peers trust.
    [[ -f $dir/flaminio/ca.crt && -f $dir/etcd/ca.crt ]] || die "no lab CAs in $dir (make pki-issue)"
    while true; do
        rc=0
        (renew_pass "${vms[@]}") || rc=$?
        ((rc != PHYS_CHANGED)) || die "the renewal ends here: check that server before you start it again"
        ((every > 0)) || return "$rc"
        ((rc == 0)) || warn "this renewal failed (exit $rc)"
        log "next renewal in $EVERY"
        sleep "$every"
    done
}

# Whether NODE's IO has registered the store it opened. An unanswered request is not a yes: jq -e
# succeeds on empty input before jq 1.7.
store_registered() {
    local out
    out=$(metactl "$VM_A" "$VM_A" nodes) && [[ -n $out ]] || return 1
    jq -e --arg n "$1" 'any(.nodes[]?; .id == $n and (.storeUuid // "") != "")' <<<"$out" >/dev/null
}

# The node's data plane reports its store's capacity: without it, nothing is placed there.
capacity_reported() {
    local out
    out=$(metactl "$VM_A" "$VM_A" nodes) && [[ -n $out ]] || return 1
    jq -e --arg n "$1" 'any(.nodes[]?; .id == $n and .alive and .capacity.report != null)' <<<"$out" >/dev/null
}

# End-to-end check of the metadata service: nodes, a volume, attach and ISR, then the loss of
# one and of two etcd members.
cmd_meta_smoke() {
    local vm vol out
    ensure_identity_active
    vol="smoke-$(date +%s)"
    # After activation, each data node's IO must register its opened store before create.
    # Administrator label registration cannot invent a store.
    for vm in $(data_vms); do
        cmd_node up "$vm" || die "starting $vm's node so it can register its store"
    done
    for vm in $(data_vms); do
        wait_for "$vm to register its opened store" 60 store_registered "$vm"
    done
    for vm in $(vms_of cluster); do
        local labels=()
        [[ $vm == "$VM_W" ]] && labels=(flaminio.io/witness=)
        # Distinct zones/racks so failure-domain placement can be exercised (docs/followups.md §4).
        # The lab is not physically independent (one switch; fl-w shares a server with fl-a).
        [[ $vm == "$VM_A" ]] && labels+=(topology.kubernetes.io/zone=lab-a "flaminio.io/rack=rack-a")
        [[ $vm == "$VM_B" ]] && labels+=(topology.kubernetes.io/zone=lab-b "flaminio.io/rack=rack-b")
        # The witness has no store: an administrator registers it by address and label alone.
        metactl "$VM_A" "$vm" register "$vm" "$(vmvar "$vm" WG):$REPL_PORT" "${labels[@]}" >/dev/null
        # A data node's own heartbeats have its capacity, which an administrator's would clear.
        [[ $vm != "$VM_W" ]] || metactl "$VM_A" "$vm" heartbeat "$vm" >/dev/null
    done
    for vm in $(data_vms); do
        wait_for "$vm to report its capacity" 60 capacity_reported "$vm"
    done
    log "nodes: $(metactl "$VM_A" "$VM_A" nodes | jq -c '[.nodes[] | {id, alive, witness: (.labels // {} | has("flaminio.io/witness")), zone: .labels["topology.kubernetes.io/zone"]}]')"
    out=$(metactl "$VM_A" "$VM_A" create "$vol" 1G 2 1 256M)
    log "created $vol: $(jq -c "[.volume.chunks[] | $chunk_replica_nodes]" <<<"$out")"
    # The volume's epochs start at its first epoch, the revision of its claim (docs/issues/30).
    local first
    first=$(jq -r .volume.epoch <<<"$out")
    [[ $first =~ ^[0-9]+$ ]] || die "the created volume has no epoch: $out"
    if jq -e --arg w "$VM_W" "[.volume.chunks[] | $chunk_replica_nodes | .[]] | index(\$w)" <<<"$out" >/dev/null; then
        die "a replica was placed on the witness $VM_W"
    fi
    out=$(metactl "$VM_A" "$VM_B" attach "$vol" "$VM_B")
    log "attached through $VM_B's service: epoch $(jq -r .volume.epoch <<<"$out"), target $(jq -r .volume.target <<<"$out")"

    log "stopping etcd on $VM_W: 2 of 3 members left, quorum holds"
    cmd_etcd down w
    out=$(metactl "$VM_A" "$VM_A" attach "$vol" "$VM_A")
    log "attach with 2 members: epoch $(jq -r .volume.epoch <<<"$out")"

    log "stopping etcd on $VM_B too: 1 of 3, no quorum"
    cmd_etcd down b
    if metactl "$VM_A" "$VM_A" get "$vol" >/dev/null 2>&1; then
        warn "read succeeded without quorum (expected a refusal)"
    else
        log "without quorum the service refuses, as it must"
    fi

    log "restarting both members"
    cmd_etcd up b
    cmd_etcd up w
    wait_for "the metadata service to answer" 60 metactl "$VM_A" "$VM_W" get "$vol"
    out=$(metactl "$VM_A" "$VM_W" get "$vol")
    [[ $(jq -r .volume.epoch <<<"$out") == $((first + 2)) ]] || die "unexpected state after recovery: $out"
    metactl "$VM_A" "$VM_A" delete "$vol" >/dev/null
    log "OK: metadata survived the loss of one member, refused without quorum, recovered (epoch $((first + 2)))"

    log "refusals:"
    if vssh "$VM_A" "/usr/local/bin/flaminio-meta --server $VM_A_WG:$META_PORT nodes" >/dev/null 2>&1; then
        die "a plain-text client was served"
    fi
    log "  plain-text client: refused"
    if AS=io metactl "$VM_A" "$VM_A" create "$vol-x" 1G 2 1 >/dev/null 2>&1; then
        die "a node identity created a volume"
    fi
    log "  node identity creating a volume: refused"
    if vssh "$VM_A" "sudo curl -sf --cacert /etc/flaminio/pki/etcd-ca.crt https://$VM_B_WG:2379/health" >/dev/null 2>&1; then
        die "etcd answered a client without a certificate"
    fi
    log "  etcd without a client certificate: refused"
    if vssh "$VM_A" "sudo curl -sf --cacert /etc/flaminio/pki/etcd-ca.crt --cert /etc/flaminio/pki/io.crt \
            --key /etc/flaminio/pki/io.key https://$VM_B_WG:2379/health" >/dev/null 2>&1; then
        die "etcd answered a node's workload certificate"
    fi
    log "  etcd with a node's workload certificate: refused"
}

# --- Phase 1: nodes (flaminio-io node) and a replicated volume ---

meta_endpoints() {
    local vm parts=()
    for vm in $(vms_of cluster); do parts+=("$(vmvar "$vm" WG):$META_PORT"); done
    (IFS=,; echo "${parts[*]}")
}

node_env() {
    local vm=$1 io=${FLAMINIO_IO:-}
    if [[ -n ${BENCH_HASH:-} ]]; then io=${BENCH_BIN[$vm,$BENCH_HASH]:?benchmark binary not built}; fi
    printf '%q ' "NODE=$vm" "LISTEN=$(member_wg "$vm"):$NODE_PORT" "META=$(meta_endpoints)" "TRUST_DOMAIN=$TRUST_DOMAIN" \
        "FORMAT=${FORMAT:-0}" "ZERO_COPY=${ZERO_COPY:-0}" "NO_VERIFY=${NO_VERIFY:-0}" "QUEUES=${QUEUES:-1}" \
        "POLL_US=${POLL_US:-0}" "GATHER_US=${GATHER_US:-}" "COMMIT_TARGET_MIB=${COMMIT_TARGET_MIB:-}" \
        "FLUSH_COALESCE=${FLUSH_COALESCE:-}" "SYNC_COMMITS=${SYNC_COMMITS:-0}" "PIPELINED_COMMITS=${PIPELINED_COMMITS:-0}" \
        "FIRST_FIT=${FIRST_FIT:-0}" "DEFER_TASKRUN=${DEFER_TASKRUN:-0}" \
        "CLOCK_CONTRACT=${CLOCK_CONTRACT:-/etc/flaminio/clock-contract.json}" "STATE_DIR=${STATE_DIR:-/var/lib/flaminio}" \
        "MAX_VOLUMES=${MAX_VOLUMES:-8}" "MAX_MAINTENANCE=${MAX_MAINTENANCE:-}" \
        "SCRUB_RATE_MIB=${SCRUB_RATE_MIB:-}" "SCRUB_PERIOD_HOURS=${SCRUB_PERIOD_HOURS:-}" "FLAMINIO_IO=$io"
}

node_device() {
    local vm=$1 volume=$2 path
    valid_id "$volume" || die "invalid volume id"
    path=$(ENV_VARS=$(guest_env "VOLUME=$volume") run_on_vm "$vm" "$SCRIPTS/guest/node.sh" device) || return
    valid_device "$path" || die "invalid device from $vm: $path"
    printf '%s\n' "$path"
}

write_load() {
    local vm=$1 path=$2 seed=$3 size=$4 prefix=$5 verify=${6:-0}
    valid_device "$path" || die "invalid device: $path"
    ENV_VARS=$(guest_env "DEV=$path" "SEED=$seed" "SIZE=$size" "LOG=$prefix" "VERIFY_ONLY=$verify") \
        run_detached "$vm" "$SCRIPTS/guest/write-load.sh"
}

# Verify the completed fio invocation actually covered the fault, rather than relying on
# SSH/systemd polling (which can outlive fio by several seconds).
load_covers() {
    local times
    times=$(vssh "$1" "cat $(printf %q "$2.times")") || return
    python3 -c 'import sys
try:
    start,end=map(int,sys.argv[1].split()); cut,restart=map(int,sys.argv[2:])
    assert 0 < start <= cut <= restart <= end
except (ValueError,AssertionError): sys.exit("load did not cover the replica stop/restart; increase SIZE")' "$times" "$3" "$4"
}

# node up|down|status [VM selector, default all]: the data VMs' nodes, replicas only.
cmd_node() {
    local action=${1:-status} vm env selected
    selected=$(vms_of "${2:-all}") || return
    for vm in $selected; do
        case "$action" in
            up)
                ensure_identity_active
                env=$(node_env "$vm") || return
                ENV_VARS=$env run_on_vm "$vm" "$SCRIPTS/guest/node.sh" up || return
                ;;
            down | status)
                [[ $action == status ]] && log "$vm"
                run_on_vm "$vm" "$SCRIPTS/guest/node.sh" "$action" || return
                ;;
            *) die "usage: node up|down|status [VM]" ;;
        esac
    done
}

# scrub_nodes [SELECTOR...]: VMs (vms_of) and physical nodes by their names, each once.
scrub_nodes() {
    local arg vms all=""
    for arg; do
        if is_phys "$arg"; then
            all+=" $arg"
        else
            vms=$(vms_of "$arg") || return
            all+=" $vms"
        fi
    done
    tr ' ' '\n' <<<"$all" | awk 'NF && !seen[$0]++'
}

# node_ask NODE ARGS...: node.sh ARGS on a VM or a physical node, where it changes nothing: no guard of its
# containers.
node_ask() {
    local env=""
    ! is_phys "$1" || env=$(guest_env PHYS_NODE=1)
    ENV_VARS=$env run_on_member "$1" "$SCRIPTS/guest/node.sh" "${@:2}" </dev/null
}

# cmd_scrub start|stop|status [NODE...] (docs/issues/46): the pass over a node's own disk. Prints the
# node's answer, or its status as JSON.
cmd_scrub() {
    local action=$1 nodes node out rc=0
    shift
    nodes=$(scrub_nodes "${@:-all}") || return
    for node in $nodes; do
        log "$node"
        out=$(node_ask "$node" scrub "$action") || { warn "$node: scrub $action failed: ${out:-above}"; rc=1; continue; }
        if [[ $action == status ]]; then jq . <<<"${out#ok }" || rc=1; else echo "${out#ok }"; fi
    done
    return "$rc"
}

# scrub-build [NODE...]: every data node runs the build that is installed there, and it is a default one.
# For a measurement: the lab's fixture must not be in what is measured.
cmd_scrub_build() {
    local nodes node out rc=0
    nodes=$(data_vms) || return
    if (($# > 0)); then
        nodes=$(scrub_nodes "$@") || return
    else
        nodes+=" $(phys_members)"
    fi
    for node in $nodes; do
        if out=$(node_ask "$node" default-build) && [[ $out == "default build" ]]; then
            echo "$node: $out"
        else
            warn "$node: ${out:-not shown to run a default build (above)}"
            rc=1
        fi
    done
    ((rc == 0)) || die "not every node runs a default build: nothing measured now counts"
}

# vol create|attach VM|detach VM|show|delete: the test volume, as the lab administrator. delete
# waits until its nodes have deleted its copies and its tombstone is gone (delete_volume). detach also records
# that no client holds the volume, so that a drain may move it (docs/issues/17).
cmd_vol() {
    valid_id "$VOL" || die "invalid volume id"
    local out vm rc env
    case "${1:-show}" in
        create)
            ensure_identity_active
            out=$(metactl "$VM_A" "$VM_A" create "$VOL" "$VOL_SIZE" 2 1 "$VOL_CHUNK")
            log "created $VOL: $(jq -r "[.volume.chunks[] | $chunk_replica_nodes | join(\"+\")] | group_by(.) | map(\"\(length)×\(.[0])\") | join(\", \")" <<<"$out")"
            ;;
        attach)
            valid_id "$VOL" || die "invalid volume id"
            vm=$(vms_of "${2:-a}")
            valid_id "$vm" || die "select one target node"
            run_on_vm "$vm" "$SCRIPTS/guest/node.sh" challenge >/dev/null || return
            # The volume moves: the other nodes let go of it first (best effort: a node that
            # is down lets go anyway, and a newer epoch deposes it).
            local other
            for other in $(vms_of all); do
                [[ $other == "$vm" ]] && continue
                ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$other" "$SCRIPTS/guest/node.sh" detach >/dev/null 2>&1 || true
            done
            out=$(metactl "$VM_A" "$VM_A" attach "$VOL" "$vm") || return
            log "attached $VOL to $vm at epoch $(jq -r .volume.epoch <<<"$out")"
            env=$(node_env "$vm") || return
            ENV_VARS="$(guest_env "VOLUME=$VOL") $env" run_on_vm "$vm" "$SCRIPTS/guest/node.sh" attach
            ;;
        detach)
            vm=$(vms_of "${2:-a}")
            rc=0
            out=$(ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$vm" "$SCRIPTS/guest/node.sh" detach) || rc=$?
            ((rc != 255)) || lost "$vm"
            [[ $rc == 0 && ($out == detached || $out == "not attached") ]] || die "$vm: ${out:-exit $rc}"
            # It changes nothing if another node is the target. A deleted volume has nothing to unhold.
            meta_retry unhold "$VOL" "$vm" || rc=$?
            ((rc != 255)) || lost "$VM_A"
            ((rc == 0)) || [[ $META_ERR == *"code = NotFound"* ]] ||
                meta_failed "$VOL is detached from $vm but still held, so no drain moves it; unhold $VOL $vm" "$META_ERR"
            ;;
        delete)
            RERUN="make vol-delete" delete_volume "$VOL"
            log "deleted $VOL, and its replicas on its nodes"
            ;;
        show)
            metactl "$VM_A" "$VM_A" get "$VOL" | jq -r "\"epoch \(.volume.epoch), target \(.volume.target)\",
                ([.volume.chunks[] | ($chunk_isr_nodes | join(\"+\"))] | group_by(.) | map(\"  ISR \(.[0]): \(length) chunks\") | .[])"
            ;;
        *) die "usage: vol create|attach VM|detach VM|show|delete" ;;
    esac
}

# Chunks whose ISR has fewer members than replicas.
vol_degraded() {
    metactl "$VM_A" "$VM_A" get "$VOL" | jq "[.volume.chunks[] | select(($chunk_isr_nodes | length) < ($chunk_replica_nodes | length))] | length"
}

# Verified writes on the target while fl-b's node is stopped and restarted; then fl-b must
# rejoin every ISR, and a failover to fl-b must read back everything (from fl-b's replica).
cmd_node_fault() {
    local load_pid other_pid="" rc=0 start dev other_dev seed=${SEED:-7410} size=${SIZE:-4G} other_seed cut restart
    local other=${OTHER:-} prefix
    prefix="/tmp/node-fault-$VOL-$(date +%s)-$$"
    valid_id "$VOL" || die "invalid volume id"
    [[ -z $other ]] || { valid_id "$other" && [[ $other != "$VOL" ]]; } || die "invalid OTHER volume"
    if ! [[ $seed =~ ^[1-9][0-9]{0,8}$ ]] || ((seed >= 999999999)); then die "invalid SEED"; fi
    other_seed=$((seed + 1))
    ensure_nodes
    cmd_vol attach a
    dev=$(node_device "$VM_A" "$VOL")
    wait_isr_full
    if [[ -n $other ]]; then
        VOL=$other cmd_vol attach a
        other_dev=$(node_device "$VM_A" "$other")
        VOL=$other wait_isr_full
        write_load "$VM_A" "$other_dev" "$other_seed" "$size" "$prefix-other" &
        other_pid=$!
    fi
    log "verified load on $VM_A; $VM_B stops after 10 s and restarts 20 s later"
    write_load "$VM_A" "$dev" "$seed" "$size" "$prefix" &
    load_pid=$!
    sleep 10
    cut=$(vssh "$VM_A" date +%s%3N)
    cmd_node down b
    sleep 20
    cmd_node up b
    restart=$(vssh "$VM_A" date +%s%3N)
    wait "$load_pid" || rc=$?
    if [[ -n $other_pid ]]; then
        wait "$other_pid" || rc=$?
        load_covers "$VM_A" "$prefix-other" "$cut" "$restart"
        # OTHER's full readback ends before stopping fl-a, which also ends its device.
        write_load "$VM_A" "$other_dev" "$other_seed" "$size" "$prefix-other-check" 1 || rc=$?
        VOL=$other wait_isr_full
    fi
    ((rc == 0)) || die "verified write load failed (exit $rc)"
    load_covers "$VM_A" "$prefix" "$cut" "$restart"
    start=$SECONDS
    wait_isr_full
    log "ISRs full $((SECONDS - start)) s after the load"
    cmd_node down a
    cmd_vol attach b
    dev=$(node_device "$VM_B" "$VOL")
    write_load "$VM_B" "$dev" "$seed" "$size" "$prefix-failover" 1 || die "failover verification failed"
    log "OK: replica restart and failover verified for $VOL"
}

cmd_node_fault_both() {
    local first=$VOL second=${VOL2:-vol2}
    if ! valid_id "$first" || ! valid_id "$second" || [[ $first == "$second" ]]; then die "invalid VOL/VOL2"; fi
    OTHER=$second cmd_node_fault
    VOL=$second OTHER=$first cmd_node_fault
}

# Starts the nodes of the data VMs that are not running (a running node is left alone: a
# restart would cost a reconciliation).
ensure_nodes() {
    local vm
    for vm in $(vms_of all); do
        vssh "$vm" "systemctl is-active --quiet flaminio-node" || cmd_node up "$(vms_of "$vm")"
    done
}

wait_isr_full() {
    local start=$SECONDS degraded
    while true; do
        degraded=$(vol_degraded) || return
        [[ $degraded != 0 ]] || return 0
        ((SECONDS - start < ${1:-900})) || die "ISR not full after ${1:-900} s"
        sleep 5 || return
    done
}

probe() { run_on_vm "$1" "$SCRIPTS/guest/probe.sh" "${@:2}"; }

# Step 5: the target's node (fl-a) is cut off the overlay while a reader and a writer run on
# its device; fl-b is made the target from the majority side. The old target must neither
# return a read it started after its lease ran out, nor acknowledge a write it started after
# the cut; fl-b must see every write fl-a acknowledged. Then the overlay heals: fl-a learns it
# was deposed, and rejoins every ISR as a replica. Checks use one clock at a time.
cmd_partition() {
    local dev x=$((1 << 30)) y=$((2 << 30)) lease=5 hold=${HOLD:-30}
    local t_cut t_heal out line v first acked
    valid_id "$VOL" || die "invalid volume id"

    vssh "$VM_W" "sudo test -f /etc/flaminio/pki/admin.crt" || cmd_pki issue w
    ensure_nodes
    cmd_vol attach a
    log "waiting for full ISRs before the cut"
    wait_isr_full
    dev=$(node_device "$VM_A" "$VOL")
    out=$(probe "$VM_A" write "$dev" "$x" gen-1)
    [[ $out == *" ok gen-1" ]] || die "write on $VM_A failed: $out"
    probe "$VM_A" start reader reader "$dev" "$x"
    probe "$VM_A" start writer writer "$dev" "$y"
    sleep 5

    # Whatever happens from here, fl-a ends up connected and the probes stopped: also when a Ctrl-C has
    # ended the `tee` this writes to, and a message fails.
    exec 3>&2 # a signal finds the output of the command it met, which may be discarded
    trap 'trap "" HUP INT TERM PIPE; set +e; exec 2>&3; warn "healing $VM_A after a failure"
          run_on_vm "$VM_A" "$SCRIPTS/guest/partition.sh" off >/dev/null 2>&1;
          probe "$VM_A" stop reader; probe "$VM_A" stop writer' EXIT
    t_cut=$(run_on_vm "$VM_A" "$SCRIPTS/guest/partition.sh" on)
    log "$VM_A cut off the overlay at $t_cut; making $VM_B the target from $VM_W"
    sleep 2
    run_on_vm "$VM_B" "$SCRIPTS/guest/node.sh" challenge >/dev/null
    out=$(metactl "$VM_W" "$VM_W" attach "$VOL" "$VM_B")
    log "$VOL attached to $VM_B at epoch $(jq -r .volume.epoch <<<"$out")"
    ENV_VARS="$(guest_env "VOLUME=$VOL") $(node_env "$VM_B")" run_on_vm "$VM_B" "$SCRIPTS/guest/node.sh" attach

    dev=$(node_device "$VM_B" "$VOL")
    first=$(probe "$VM_B" read "$dev" "$x")
    log "$VM_B first read: $first"
    [[ $first == *" ok gen-1" ]] || die "$VM_B read $first at offset $x, expected gen-1"
    log "$VM_B served its first read $(awk -v s="${first%% *}" -v t="$t_cut" 'BEGIN {printf "%.1f", s - t}') s after the cut (clocks of two VMs)"
    line=$(probe "$VM_B" read "$dev" "$y")
    [[ $line == *" ok "* ]] || die "$VM_B read $line at offset $y"
    v=${line##* }
    out=$(probe "$VM_B" write "$dev" "$x" gen-2)
    [[ $out == *" ok gen-2" ]] || die "write on $VM_B failed: $out"
    [[ $(probe "$VM_B" read "$dev" "$x") == *" ok gen-2" ]] || die "$VM_B does not read back gen-2"
    log "$VM_B wrote gen-2; holding the partition for ${hold} s"
    sleep "$hold"

    t_heal=$(run_on_vm "$VM_A" "$SCRIPTS/guest/partition.sh" off)
    trap - EXIT
    log "overlay healed at $t_heal"
    local start=$SECONDS
    until vssh "$VM_A" "sudo journalctl -u flaminio-node --since=-10min -o cat | grep -q 'deposed as the target of $VOL'"; do
        ((SECONDS - start < 120)) || die "$VM_A was not told it was deposed within 120 s of the heal"
        sleep 2
    done
    log "$VM_A deposed $((SECONDS - start)) s after the heal"
    sleep 3
    probe "$VM_A" stop reader
    probe "$VM_A" stop writer
    probe "$VM_A" log reader >"$LOCAL_STATE_DIR/partition-reader.log"
    probe "$VM_A" log writer >"$LOCAL_STATE_DIR/partition-writer.log"
    ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$VM_A" "$SCRIPTS/guest/node.sh" detach >/dev/null || true

    # Reads on fl-a: none started after the lease ran out (fl-a's clock) may succeed.
    awk -v t="$t_cut" -v l="$lease" '
        $1 < t && $3 == "ok" {before++}
        $1 >= t && $1 < t + l && $3 == "ok" {within++}
        $1 >= t + l && $3 == "ok" {bad++; print "  VIOLATION: read started " $1 - t " s after the cut returned " $4}
        $3 == "err" {err++}
        END {printf "  reader on fl-a: %d reads before the cut, %d after it within the lease, %d failed, %d after the lease (must be 0)\n", before, within, err, bad; exit bad > 0}
    ' "$LOCAL_STATE_DIR/partition-reader.log" || die "the old target served a read after its lease expired"
    # Writes on fl-a: none started after the cut may be acknowledged; fl-b must hold the last
    # acknowledged one (or the one in flight at the cut).
    acked=$(awk -v t="$t_cut" '
        $3 == "ok" && $1 < t {split($4, p, "-"); last = p[2]}
        $3 == "ok" && $1 >= t {bad++; print "  VIOLATION: write started " $1 - t " s after the cut was acknowledged" > "/dev/stderr"}
        END {print last + 0; exit bad > 0}
    ' "$LOCAL_STATE_DIR/partition-writer.log") || die "the old target acknowledged a write after the cut"
    log "  writer on fl-a: last acknowledged writer-$acked; $VM_B reads $v"
    [[ $v =~ ^writer-([0-9]+)$ ]] || die "$VM_B holds '$v' at offset $y"
    ((BASH_REMATCH[1] == acked || BASH_REMATCH[1] == acked + 1)) ||
        die "$VM_B holds $v, but $VM_A acknowledged writer-$acked: an acknowledged write was lost"

    log "waiting for $VM_A to rejoin every ISR as a replica"
    start=$SECONDS
    wait_isr_full 900
    log "every ISR full again $((SECONDS - start)) s later"
    cmd_vol show
    log "OK: the cut-off target stopped reading at its lease and never acknowledged a write; $VM_B took over with every acknowledged write"
}

# --- Phase 1 step 7: Kubernetes (kubeadm, upstream v1.35.0) over the overlay ---

# kubectl on fl-w with the cluster's admin kubeconfig; /usr/bin's, never a k3s symlink.
KUBECTL_W="sudo /usr/bin/kubectl --kubeconfig=/etc/kubernetes/admin.conf"
kubectl_w() { vssh "$VM_W" "$KUBECTL_W $(printf '%q ' "$@")"; }

# Demo mode (make demo-up): API on the Mac Lima CP; kubeconfig at .lab/kubeconfig.
demo_active() { [[ -f $LOCAL_STATE_DIR/demo/active ]]; }

kubectl_lab() {
    if demo_active; then
        command kubectl --kubeconfig="$LOCAL_STATE_DIR/kubeconfig" "$@"
    else
        kubectl_w "$@"
    fi
}

# Apply a manifest from stdin on the active cluster.
kubectl_apply() {
    if demo_active; then
        kubectl_lab apply -f -
    else
        vssh "$VM_W" "$KUBECTL_W apply -f -"
    fi
}

# The CSI controller's pair, from fl-w's files into its Secret, made or replaced in one update. The
# key goes from its file to the API server on fl-w itself (the demo's API server is not there: its
# key passes through this workstation). Server-side: a client-side apply would copy the key into
# the last-applied-configuration annotation, which `kubectl describe` prints.
csi_controller_secret() {
    local crt=/etc/flaminio/pki/csi-controller.crt key=/etc/flaminio/pki/csi-controller.key ca=/etc/flaminio/pki/ca.crt
    local make apply="apply --server-side --force-conflicts -f -"
    make="create secret generic -n flaminio-system flaminio-csi-controller-tls --dry-run=client -o yaml"
    # Earlier versions left the key there.
    rm -rf "${LOCAL_STATE_DIR:?}/demo/csi-tls" || return
    if demo_active; then
        # A subshell: its directory, which only this user can read, goes however it ends.
        (
            d=$(mktemp -d) || exit
            trap 'rm -rf "${d:?}"' EXIT
            trap 'exit 1' HUP INT TERM
            vssh "$VM_W" "sudo cat $crt" >"$d/tls.crt" || exit
            vssh "$VM_W" "sudo cat $key" >"$d/tls.key" || exit
            vssh "$VM_W" "sudo cat $ca" >"$d/ca.crt" || exit
            # shellcheck disable=SC2086 # fixed words
            kubectl_lab $make --from-file=tls.crt="$d/tls.crt" --from-file=tls.key="$d/tls.key" --from-file=ca.crt="$d/ca.crt" |
                kubectl_lab $apply >/dev/null || exit
        ) || return
    else
        vssh "$VM_W" "$KUBECTL_W $make --from-file=tls.crt=$crt --from-file=tls.key=$key --from-file=ca.crt=$ca |
            $KUBECTL_W $apply" >/dev/null || return
    fi
    log "controller identity in Secret flaminio-system/flaminio-csi-controller-tls"
}

# For the renewal: the Secret, if there is one, holds the pair on fl-w.
renew_controller_secret() {
    local there here
    if demo_active; then
        warn "the demo's Secret flaminio-csi-controller-tls is left as it is: to renew it, delete it and run make csi-deploy"
        return 0
    fi
    # No Kubernetes on fl-w (any more): no Secret.
    here=$(vssh "$VM_W" "if sudo test -f /etc/kubernetes/admin.conf; then sudo base64 /etc/flaminio/pki/csi-controller.crt; else echo none; fi" </dev/null) || return
    here=${here//[[:space:]]/}
    [[ $here != none ]] || return 0
    there=$(kubectl_w get secret -n flaminio-system flaminio-csi-controller-tls --ignore-not-found -o 'jsonpath={.data.tls\.crt}' </dev/null) || return
    [[ -n $there && $there != "$here" ]] || return 0
    csi_controller_secret </dev/null
}

# containerd's client on a node, for images imported without a registry (namespace k8s.io,
# where the kubelet looks): the lab's containerd, or the demo's k3s agents.
ctr_cmd() { if demo_active; then echo "sudo k3s ctr"; else echo "sudo /usr/local/bin/ctr"; fi; }

# The pins kubeadm.sh installs from (lab.conf), and VAR=value pairs, as remote env words.
k8s_env() {
    guest_env "KUBERNETES_VERSION=$KUBERNETES_VERSION" "KUBERNETES_CNI_VERSION=$KUBERNETES_CNI_VERSION" \
        "KUBERNETES_APT_KEY_FPR=$KUBERNETES_APT_KEY_FPR" "CONTAINERD_VERSION=$CONTAINERD_VERSION" \
        "CONTAINERD_SHA256=$CONTAINERD_SHA256" "RUNC_VERSION=$RUNC_VERSION" "RUNC_SHA256=$RUNC_SHA256" "$@"
}

# k8s_join_abort VM MESSAGE: k8s up's joins failed (on VM, if not empty). No join file stays on
# VM and no bootstrap token on the server, then dies with MESSAGE.
k8s_join_abort() {
    [[ -z $1 ]] || vssh "$1" "sudo rm -f /run/flaminio-kubeadm-join" || warn "$1: cannot remove /run/flaminio-kubeadm-join"
    run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" token-delete ||
        warn "$VM_W: deleting the bootstrap tokens failed (above): they expire within the hour"
    die "$2"
}

# k8s up|down|status|uninstall|smoke|kubeconfig|tunnel|inventory|kube-proxy: kubeadm's control
# plane on the witness, workers on the data VMs (scripts/guest/kubeadm.sh).
cmd_k8s() {
    local action=${1:-status} vm join token ca v line
    (($# <= 1)) || die "usage: k8s up|down|status|uninstall|smoke|kubeconfig|tunnel|inventory|kube-proxy (no other arguments)"
    case "$action" in
        up)
            vssh "$VM_A" "ping -c 1 -W 2 -q $VM_W_WG >/dev/null" || die "no overlay (make mesh-up)"
            ENV_VARS=$(k8s_env "NODE_NAME=$VM_W" "NODE_IP=$VM_W_WG") run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" server
            ENV_VARS=$(guest_env "FLANNEL_VERSION=$FLANNEL_VERSION" "FLANNEL_SHA256=$FLANNEL_SHA256") \
                run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" cni
            join=$(run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" token) || k8s_join_abort "" "kubeadm token failed on $VM_W"
            [[ $join =~ ^([a-z0-9]{6}\.[a-z0-9]{16})\ (sha256:[0-9a-f]{64})$ ]] || k8s_join_abort "" "unexpected join token from $VM_W"
            token=${BASH_REMATCH[1]} ca=${BASH_REMATCH[2]}
            for vm in $(vms_of all); do
                # The token over stdin into a root-only file, never on a command line.
                printf '%s %s\n' "$token" "$ca" |
                    vssh "$vm" "sudo install -m 600 /dev/stdin /run/flaminio-kubeadm-join" ||
                    k8s_join_abort "$vm" "$vm: cannot pass the join token"
                ENV_VARS=$(k8s_env "NODE_NAME=$vm" "NODE_IP=$(vmvar "$vm" WG)" "SERVER_IP=$VM_W_WG") \
                    run_on_vm "$vm" "$SCRIPTS/guest/kubeadm.sh" agent || k8s_join_abort "$vm" "$vm: kubeadm join failed (above)"
            done
            # The workers have joined: no bootstrap token is left to join with. The Ready wait
            # below comes after, so no exit from here on leaves one.
            run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" token-delete || die "$VM_W: deleting the bootstrap tokens failed (above)"
            local start=$SECONDS
            # The three VMs' Nodes (physical nodes may be joined too: phys up).
            until [[ $(kubectl_w get nodes --no-headers 2>/dev/null |
                awk -v n=" $VM_A $VM_B $VM_W " '$2 == "Ready" && index(n, " " $1 " ")' | wc -l) -eq 3 ]]; do
                ((SECONDS - start < 300)) || die "not every node Ready after 300 s: $(kubectl_w get nodes 2>&1)"
                sleep 5
            done
            cmd_k8s inventory
            cmd_k8s kubeconfig
            cmd_k8s status
            ;;
        kube-proxy)
            # kube-proxy's lab configuration in the running cluster (79-U7b-P-16): no host-wide
            # sysctl, NodePorts on the overlay; k8s up's kubeadm init sets it already.
            run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" kube-proxy
            ;;
        inventory)
            # Each data node's kubelet inventory, once its Node reports exactly the qualified
            # kubelet; kubelet-inventory.sh refuses any other binary, configuration or identity.
            # The kubelet root tightened first: the package ships it 0775 (79-U7b-K-19).
            mkdir -p "$LOCAL_STATE_DIR/csi-install"
            for vm in $(vms_of all) $(phys_joined); do
                v=$(kubectl_w get node "$vm" -o jsonpath='{.status.nodeInfo.kubeletVersion}') || die "no Node $vm"
                [[ $v == "$KUBERNETES_VERSION" ]] || die "Node $vm reports kubelet '$v', not $KUBERNETES_VERSION"
                # Plain commands (member_guarded dies on a refusal): never in a condition.
                member_guarded "$vm" "the kubelet root" run_on_member "$vm" "$SCRIPTS/guest/kubeadm.sh" kubelet-root
                line=$(ENV_VARS=$(guest_env "NODE_NAME=$vm" "KUBELET_SHA256=$KUBELET_SHA256") \
                    member_guarded "$vm" "the kubelet inventory" run_on_member "$vm" "$SCRIPTS/guest/kubelet-inventory.sh" write)
                printf '%s\n' "$line" >"$LOCAL_STATE_DIR/csi-install/inventory-$vm.json"
                log "$vm: $line"
            done
            ;;
        down | uninstall)
            [[ $action == uninstall && ${CONFIRM:-} != yes ]] &&
                die "this removes Kubernetes (and any k3s left here) and their state from every VM; rerun with CONFIRM=yes"
            # The servers' kubelets would be left joined to a control plane that is gone.
            [[ $action != uninstall || -z $(phys_joined) ]] ||
                die "physical nodes are joined ($(phys_joined)): remove them first (CONFIRM=yes make phys-down)"
            # Every VM checked (read-only) before any is touched.
            if [[ $action == uninstall ]]; then
                for vm in $(vms_of all) "$VM_W"; do
                    run_on_vm "$vm" "$SCRIPTS/guest/kubeadm.sh" mounts || die "$vm: the mount check refused (above): nothing removed"
                done
            fi
            for vm in $(vms_of all) "$VM_W"; do run_on_vm "$vm" "$SCRIPTS/guest/kubeadm.sh" "$action"; done
            # The demo's kubeconfig (its Lima API server) stays while the demo is active.
            [[ $action == down ]] || demo_active || rm -f "$LOCAL_STATE_DIR/kubeconfig"
            ;;
        status)
            for vm in $(vms_of cluster); do log "$vm"; run_on_vm "$vm" "$SCRIPTS/guest/kubeadm.sh" status; done
            kubectl_w get nodes -o wide 2>/dev/null || warn "the API server does not answer"
            kubectl_w get pods -A 2>/dev/null || true
            ;;
        smoke)
            kubectl_w delete namespace flaminio-smoke --ignore-not-found --wait=true >/dev/null
            vssh "$VM_W" "$KUBECTL_W apply -f -" <"$REPO_ROOT/deploy/lab/k8s-smoke.yaml" >/dev/null
            log "waiting for the client on $VM_B to reach the server on $VM_A"
            if ! kubectl_w wait -n flaminio-smoke --for=jsonpath='{.status.phase}'=Succeeded pod/client --timeout=180s >/dev/null; then
                kubectl_w get pods -n flaminio-smoke -o wide || true
                kubectl_w logs -n flaminio-smoke client || true
                die "the client pod did not succeed"
            fi
            log "client: $(kubectl_w logs -n flaminio-smoke client | tail -1)"
            if kubectl_w run -n flaminio-smoke privileged --image=busybox:1.37 --restart=Never \
                --overrides='{"spec":{"containers":[{"name":"p","image":"busybox:1.37","securityContext":{"privileged":true}}]}}' >/dev/null 2>&1; then
                die "a privileged pod was admitted in a restricted namespace"
            fi
            log "a privileged pod in the restricted namespace: refused"
            [[ $(kubectl_w get node "$VM_W" -o jsonpath='{.spec.taints[*].effect}') == *NoSchedule* ]] ||
                die "the witness $VM_W takes workloads"
            log "the witness $VM_W takes no workloads"
            kubectl_w delete namespace flaminio-smoke --wait=false >/dev/null
            log "OK: pods on two servers talk through a service over the overlay"
            ;;
        kubeconfig)
            # For kubectl on this workstation, through `make k8s-tunnel`.
            vssh "$VM_W" "sudo cat /etc/kubernetes/admin.conf" |
                sed "s#server: https://.*:6443#server: https://127.0.0.1:$K8S_TUNNEL_PORT#" >"$LOCAL_STATE_DIR/kubeconfig"
            chmod 600 "$LOCAL_STATE_DIR/kubeconfig"
            log "wrote $LOCAL_STATE_DIR/kubeconfig (API at 127.0.0.1:$K8S_TUNNEL_PORT while make k8s-tunnel runs)"
            ;;
        tunnel)
            log "API server of $VM_W at 127.0.0.1:$K8S_TUNNEL_PORT; export KUBECONFIG=$LOCAL_STATE_DIR/kubeconfig. Ctrl-C ends it."
            ssh "${VM_SSH_OPTS[@]}" -N -J "$(vm_jump "$VM_W")" -L "$K8S_TUNNEL_PORT:$VM_W_WG:6443" "$VM_USER@$VM_W_IP"
            ;;
        *) die "usage: k8s up|down|status|uninstall|smoke|kubeconfig|tunnel|inventory|kube-proxy" ;;
    esac
}

# --- Phase 1 step 7: the CSI driver ---

# csi deploy|status|logs|test|failover|undeploy
cmd_csi() {
    local dir="$LOCAL_STATE_DIR/pki" vm tag
    case "${1:-status}" in
        deploy)
            kubectl_lab get nodes >/dev/null 2>&1 || die "no Kubernetes (make k8s-up or make demo-up)"
            if ! demo_active; then
                csi_admission_manifest >/dev/null
                # Each storage node qualified for the kubelet profile, before anything is applied.
                cmd_k8s inventory
            fi
            # Identities: each data node's agent (node plugin), and the controller's, made on
            # fl-w and kept in a Secret (Kubernetes encrypts Secrets at rest).
            for vm in $(vms_of all) $(phys_joined); do
                member_ssh "$vm" "sudo test -f /etc/flaminio/agent-pki/agent.crt" </dev/null ||
                    issue_identity "$vm" agent
            done
            kubectl_apply <"$REPO_ROOT/deploy/csi/rbac.yaml" >/dev/null
            if ! kubectl_lab get secret -n flaminio-system flaminio-csi-controller-tls >/dev/null 2>&1; then
                issue_identity "$VM_W" csi-controller
                csi_controller_secret
            fi
            # The image goes straight into each node's containerd: no registry. Controllers run
            # on the witness (fl-w or the Mac demo CP); the node plugin on the data VMs.
            # Lab VMs are amd64; the Lima demo CP is arm64 — build both when demo is active.
            tag="docker.io/flaminio/csi:dev-$(date +%Y%m%d%H%M%S)"
            "$SCRIPTS/dev/csi-image.sh" "$LOCAL_STATE_DIR/csi-image.tar" "$tag"
            if demo_active; then
                for vm in $(vms_of all); do
                    vssh "$vm" "$(ctr_cmd) -n k8s.io images import -" <"$LOCAL_STATE_DIR/csi-image.tar" >/dev/null
                    log "$vm: imported $tag (amd64)"
                done
                GOARCH=arm64 "$SCRIPTS/dev/csi-image.sh" "$LOCAL_STATE_DIR/csi-image-arm64.tar" "$tag"
                limactl shell "$DEMO_CP_LIMA" -- sudo k3s ctr -n k8s.io images import - \
                    <"$LOCAL_STATE_DIR/csi-image-arm64.tar" >/dev/null
                log "$DEMO_CP_LIMA: imported $tag (arm64)"
                CSI_IMAGE=$tag META_ENDPOINTS=$(meta_endpoints) render "$REPO_ROOT/deploy/csi/driver.yaml" |
                    kubectl_apply
            else
                for vm in $(vms_of cluster); do
                    vssh "$vm" "$(ctr_cmd) -n k8s.io images import -" <"$LOCAL_STATE_DIR/csi-image.tar" >/dev/null
                    log "$vm: imported $tag"
                done
                # The physical nodes' own containerd (scripts/host/phys-node.sh), not Docker's.
                for vm in $(phys_joined); do
                    phys_guarded "$vm" "the CSI image import" phys_ssh "$vm" "$PHYS_CTR -n k8s.io images import -" \
                        <"$LOCAL_STATE_DIR/csi-image.tar" >/dev/null
                    log "$vm: imported $tag"
                done
                csi_install "$tag"
            fi
            kubectl_lab rollout status -n flaminio-system deploy/flaminio-csi-controller --timeout=180s
            kubectl_lab rollout status -n flaminio-system deploy/flaminio-failover --timeout=180s
            kubectl_lab rollout status -n flaminio-system ds/flaminio-csi-node --timeout=180s
            demo_active || csi_live_check
            ;;
        status)
            kubectl_lab get pods -n flaminio-system -o wide
            kubectl_lab get storageclass,pv,volumeattachments
            kubectl_lab get pvc,pods -n flaminio-test -o wide 2>/dev/null || true
            ;;
        logs)
            kubectl_lab logs -n flaminio-system deploy/flaminio-csi-controller -c flaminio-csi --tail=30
            log "failover controller"
            kubectl_lab logs -n flaminio-system deploy/flaminio-failover --tail=10
            for vm in $(vms_of all) $(phys_joined); do
                log "node plugin on $vm"
                kubectl_lab logs -n flaminio-system "$(kubectl_lab get pods -n flaminio-system -l app=flaminio-csi-node \
                    --field-selector "spec.nodeName=$vm" -o name)" -c flaminio-csi --tail=30 || true
            done
            ;;
        test) csi_test ;;
        failover) csi_failover ;;
        undeploy)
            kubectl_lab delete namespace flaminio-test --ignore-not-found --wait=true
            kubectl_lab delete namespace flaminio-test-block --ignore-not-found --wait=true
            kubectl_lab delete pv flaminio-test-block-ro --ignore-not-found --wait=true
            if demo_active; then
                render_csi_placeholder | kubectl_lab delete --ignore-not-found -f -
            else
                render_csi_placeholder | vssh "$VM_W" "$KUBECTL_W delete --ignore-not-found -f -"
                # The admission policy, binding first: without its ConfigMap, the binding denies
                # every Pod in the cluster.
                kubectl_w delete validatingadmissionpolicybinding flaminio-csi-node-paths --ignore-not-found
                kubectl_w delete validatingadmissionpolicy flaminio-csi-node-paths --ignore-not-found
                kubectl_w delete configmap -n flaminio-system flaminio-csi-admission --ignore-not-found
            fi
            ;;
        *) die "usage: csi deploy|status|logs|test|failover|undeploy" ;;
    esac
}

# The lab's install (docs/upgrade/79-csi-mount-ownership.md, steps 6 to 9; 79-U7a-R1-7,
# 79-U7b-K-*), after rbac.yaml: the system workloads recorded, then the admission policy with the
# lab's audited exemptions applied only once scripts/csi-install-check.py passes on the planned
# policy and driver against them, then the driver. Every file stays in .lab/csi-install/.
csi_install() {
    local tag=$1 d="$LOCAL_STATE_DIR/csi-install"
    mkdir -p "$d"
    # The policy exempts the node plugin's Pods only as the DaemonSet controller's service
    # account creates them (79-U7a-R2-3).
    kubectl_w get pod -n kube-system "kube-controller-manager-$VM_W" -o jsonpath='{.spec.containers[0].command}' |
        grep -q '"--use-service-account-credentials=true"' ||
        die "kube-controller-manager on $VM_W runs without --use-service-account-credentials=true: the admission policy would refuse the node plugin"
    CSI_IMAGE=$1 META_ENDPOINTS=$(meta_endpoints) render "$REPO_ROOT/deploy/csi/driver.yaml" >"$d/driver.yaml"
    csi_admission_manifest >"$d/admission.yaml"
    csi_workloads >"$d/workloads-live.json"
    # The node DaemonSet the planned one replaces, and its Pods, are left out of the check.
    csi_planned_workloads <"$d/workloads-live.json" >"$d/workloads.json"
    log "system workloads recorded: $d/workloads-live.json ($(jq '.items | length' "$d/workloads-live.json") objects); exempt: ${CSI_ADMISSION_EXEMPTIONS:-none}"
    kubectl_w apply --dry-run=client -o json -f - <"$d/admission.yaml" >"$d/admission.json"
    kubectl_w apply --dry-run=client -o json -f - <"$d/driver.yaml" >"$d/driver.json"
    python3 "$SCRIPTS/csi-install-check.py" "$d/admission.json" "$d/driver.json" "$d/workloads.json" ||
        die "the install check refuses the planned admission policy and driver (above): nothing applied; workloads in $d/workloads-live.json"
    kubectl_apply <"$d/admission.yaml" >/dev/null
    log "admission policy flaminio-csi-node-paths applied"
    kubectl_apply <"$d/driver.yaml" >/dev/null
    log "driver applied ($tag)"
}

# The live check of the installation (the upgrade notes' step 9).
csi_live_check() {
    local d="$LOCAL_STATE_DIR/csi-install"
    kubectl_w get validatingadmissionpolicies,validatingadmissionpolicybindings -o json >"$d/policy.json"
    kubectl_w get configmap -n flaminio-system flaminio-csi-admission -o json >"$d/params.json"
    csi_workloads >"$d/workloads-installed.json"
    python3 "$SCRIPTS/csi-install-check.py" "$d/policy.json" "$d/params.json" "$d/workloads-installed.json" ||
        die "the live install check fails (above); to remove the policy: make csi-undeploy (docs/upgrade/79-csi-mount-ownership.md)"
}

# Every Pod and workload of the cluster, as one List.
csi_workloads() {
    kubectl_w get pods,daemonsets,deployments,statefulsets,replicasets,replicationcontrollers,jobs,cronjobs -A -o json
}

# The workloads (stdin) less the installed node DaemonSet flaminio-system/flaminio-csi-node and
# the Pods it controls (by its uid): on a redeploy the planned DaemonSet replaces them, and
# csi-install-check.py takes the planned one as the only one. Anything else using the node's
# identity stays and is refused.
csi_planned_workloads() {
    jq '(.items | map(select(.kind == "DaemonSet" and .metadata.namespace == "flaminio-system" and
            .metadata.name == "flaminio-csi-node") | .metadata.uid)) as $ds
        | .items |= map(select(((.kind == "DaemonSet" and .metadata.namespace == "flaminio-system" and
            .metadata.name == "flaminio-csi-node") or (.kind == "Pod" and .metadata.namespace == "flaminio-system" and
            any(.metadata.ownerReferences[]?; .apiVersion == "apps/v1" and .kind == "DaemonSet" and
                .name == "flaminio-csi-node" and .controller == true and (.uid as $u | any($ds[]; . == $u))))) | not))'
}

# deploy/csi/admission.yaml with the lab's exemptions (CSI_ADMISSION_EXEMPTIONS): each entry a
# "namespace/serviceaccount" outside flaminio-system, once. The install check refuses the same;
# checked here first, since the list goes into the manifest.
csi_admission_manifest() {
    local f="$REPO_ROOT/deploy/csi/admission.yaml" e seen=, list=()
    local label='[a-z0-9]([-a-z0-9]*[a-z0-9])?'
    if [[ -n $CSI_ADMISSION_EXEMPTIONS ]]; then
        IFS=, read -ra list <<<"$CSI_ADMISSION_EXEMPTIONS"
        for e in "${list[@]}"; do
            [[ $e =~ ^$label/$label(\.$label)*$ && ${e%%/*} != flaminio-system && $seen != *",$e,"* ]] ||
                die "CSI_ADMISSION_EXEMPTIONS: '$e' is not a namespace/serviceaccount outside flaminio-system, once"
            seen+="$e,"
        done
        [[ $seen == ",$CSI_ADMISSION_EXEMPTIONS," ]] || die "CSI_ADMISSION_EXEMPTIONS: an empty entry in '$CSI_ADMISSION_EXEMPTIONS'"
    fi
    [[ $(grep -c '^  exemptions: ""$' "$f") == 1 ]] || die "$f has no single empty exemptions entry"
    sed "s|^  exemptions: \"\"\$|  exemptions: \"$CSI_ADMISSION_EXEMPTIONS\"|" "$f"
}

# The driver manifest with dummy values, for deleting what it created.
render_csi_placeholder() {
    CSI_IMAGE=none META_ENDPOINTS=none render "$REPO_ROOT/deploy/csi/driver.yaml"
}

# The data VMs' nodes hold one attached volume at a time: the lab's test volume lets go. Best
# effort: it stays held where the node did not answer, or the metadata service failed.
release_lab_volume() {
    valid_id "$VOL" || die "invalid volume id"
    local vm
    for vm in $(vms_of all); do
        ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$vm" "$SCRIPTS/guest/node.sh" detach >/dev/null 2>&1 || continue
        metactl "$VM_A" "$VM_A" unhold "$VOL" "$vm" >/dev/null 2>&1 || true
    done
}

# The test pod's node, and its log's last line.
data_pod_node() { kubectl_lab get pod -n flaminio-test data-0 -o jsonpath='{.spec.nodeName}'; }
data_pod_says() { kubectl_lab logs -n flaminio-test data-0 | tail -1; }

wait_data_pod() {
    kubectl_lab wait -n flaminio-test --for=condition=Ready pod/data-0 --timeout="${1:-300}s" >/dev/null || {
        kubectl_lab describe pod -n flaminio-test data-0 | tail -15
        die "the test pod did not become Ready"
    }
}

# The CSI test's two Nodes, from CSI_TEST_NODES ("rhythm rhythm-backup": the physical nodes), or
# none (any storage Node, as before). Each a Node name, the two distinct.
csi_test_nodes() {
    local nodes=() n
    [[ -n ${CSI_TEST_NODES:-} ]] || return 0
    read -r -a nodes <<<"$CSI_TEST_NODES"
    if ((${#nodes[@]} != 2)) || [[ ${nodes[0]} == "${nodes[1]}" ]]; then
        die "CSI_TEST_NODES must name two distinct Nodes, not '$CSI_TEST_NODES'"
    fi
    for n in "${nodes[@]}"; do
        [[ $n =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ ]] || die "CSI_TEST_NODES: '$n' is not a Node name"
    done
    echo "${nodes[*]}"
}

# deploy/lab/csi-test.yaml; given two Node names, its pod may run on those two only (a required
# node affinity on the Node's name), so that it starts on one and moves to the other.
csi_test_manifest() {
    local f="$REPO_ROOT/deploy/lab/csi-test.yaml" anchor="      terminationGracePeriodSeconds: 5"
    if (($# == 0)); then
        cat "$f"
        return
    fi
    (($# == 2)) || die "csi_test_manifest: two Nodes, not $#"
    [[ $(grep -cxF -- "$anchor" "$f") == 1 ]] || die "$f has no single '$anchor' line to add the node affinity after"
    # One term per Node (terms are ORed): matchFields takes a single value with In.
    awk -v anchor="$anchor" -v a="$1" -v b="$2" '{ print } $0 == anchor {
        print "      affinity:"
        print "        nodeAffinity:"
        print "          requiredDuringSchedulingIgnoredDuringExecution:"
        print "            nodeSelectorTerms:"
        print "              - matchFields:"
        print "                  - {key: metadata.name, operator: In, values: [" a "]}"
        print "              - matchFields:"
        print "                  - {key: metadata.name, operator: In, values: [" b "]}"
    }' "$f"
}

# A pod writes 256 MiB with its checksum to a Flaminio volume, then moves to the other node
# (its node cordoned, the pod deleted) and must find the same data there. With CSI_TEST_NODES,
# on those two Nodes only.
csi_test() {
    local first second start nodes
    nodes=$(csi_test_nodes)
    release_lab_volume
    kubectl_lab delete namespace flaminio-test --ignore-not-found --wait=true >/dev/null
    # One word per Node name: split on purpose.
    # shellcheck disable=SC2086
    csi_test_manifest $nodes | kubectl_apply >/dev/null
    start=$SECONDS
    wait_data_pod 300
    first=$(data_pod_node)
    [[ -z $nodes || " $nodes " == *" $first "* ]] || die "the pod started on $first, not on one of CSI_TEST_NODES ($nodes)"
    log "pod Ready on $first after $((SECONDS - start)) s: $(data_pod_says)"
    [[ $(data_pod_says) == "created on $first" ]] || die "unexpected first start: $(data_pod_says)"
    log "volume $(kubectl_lab get pvc -n flaminio-test data-data-0 -o jsonpath='{.spec.volumeName}'): $(
        metactl "$VM_A" "$VM_A" get "$(kubectl_lab get pvc -n flaminio-test data-data-0 -o jsonpath='{.spec.volumeName}')" |
            jq -r "\"epoch \(.volume.epoch), target \(.volume.target), replicas \([.volume.chunks[] | $chunk_replica_nodes | join(\"+\")] | unique | join(\" \"))\"")"

    log "moving the pod off $first"
    kubectl_lab cordon "$first" >/dev/null
    trap 'kubectl_lab uncordon "'"$first"'" >/dev/null 2>&1' EXIT
    kubectl_lab delete pod -n flaminio-test data-0 --wait=true >/dev/null
    start=$SECONDS
    wait_data_pod 300
    second=$(data_pod_node)
    kubectl_lab uncordon "$first" >/dev/null
    trap - EXIT
    log "pod Ready on $second after $((SECONDS - start)) s: $(data_pod_says)"
    [[ $second != "$first" ]] || die "the pod did not move"
    [[ -z $nodes || " $nodes " == *" $second "* ]] || die "the pod moved to $second, not to one of CSI_TEST_NODES ($nodes)"
    [[ $(data_pod_says) == "verified on $second" ]] || die "after the move: $(data_pod_says)"
    log "OK: provisioned, attached, formatted, written on $first; moved to $second with its data intact"
    [[ ${KEEP:-0} == 1 ]] || {
        kubectl_lab delete namespace flaminio-test --wait=true >/dev/null
        log "test namespace and volume deleted"
    }
    csi_block_ro_test "$first"
}

# deploy/lab/csi-block-ro-test.yaml's objects of STEP (write or read: each object's
# flaminio.io/csi-block-ro-test label), on Node NODE; the read step on the writer's volume
# HANDLE and its PV's CAPACITY. Every value is checked before it reaches the manifest.
csi_block_ro_manifest() {
    local step=$1 node=$2 handle=${3:-} capacity=${4:-} f="$REPO_ROOT/deploy/lab/csi-block-ro-test.yaml" doc="" line
    [[ $step == write || $step == read ]] || die "csi_block_ro_manifest: step write or read, not '$step'"
    [[ $node =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ ]] || die "csi_block_ro_manifest: '$node' is not a Node name"
    if [[ $step == read ]]; then
        valid_id "$handle" || die "csi_block_ro_manifest: '$handle' is not a volume id"
        [[ $capacity =~ ^[1-9][0-9]{0,15}(Ki|Mi|Gi|Ti)?$ ]] || die "csi_block_ro_manifest: '$capacity' is not a capacity"
    fi
    # One YAML document per "---" line; a document is printed if it carries the step's label.
    while IFS= read -r line || [[ -n $line ]]; do
        if [[ $line == --- ]]; then
            [[ $doc != *"flaminio.io/csi-block-ro-test: $step"* ]] || printf '%s---\n' "$doc"
            doc=""
            continue
        fi
        line=${line//__NODE__/$node}
        line=${line//__HANDLE__/$handle}
        doc+="${line//__CAPACITY__/$capacity}"$'\n'
    done <"$f"
    [[ $doc != *"flaminio.io/csi-block-ro-test: $step"* ]] || printf '%s' "$doc"
}

# The readonly block step's Pod POD: waits until it has Succeeded (the writer) or is Ready (the
# reader, which then stays running), and prints the last line of its log; a Pod that failed or
# got neither within 300 s stops the test.
csi_block_ro_pod() {
    local pod=$1 want=$2 state
    for _ in $(seq 150); do
        state=$(kubectl_lab get pod -n flaminio-test-block "$pod" -o jsonpath='{.status.phase} {.status.containerStatuses[0].ready}')
        case $state in
            Failed*)
                kubectl_lab logs -n flaminio-test-block "$pod" | tail -5 >&2
                die "the readonly block test's $pod Pod failed"
                ;;
            "Succeeded "* | "Running true")
                if [[ $state == "$want"* ]]; then
                    kubectl_lab logs -n flaminio-test-block "$pod" | tail -1
                    return
                fi
                ;;
        esac
        sleep 2
    done
    kubectl_lab describe pod -n flaminio-test-block "$pod" | tail -15 >&2
    die "the readonly block test's $pod Pod did not get to $want within 300 s"
}

# The ublk disks of Node NODE whose ro attribute is 1, one name per line.
csi_block_ro_disks() {
    member_ssh "$1" 'for d in /sys/block/ublkb*; do [ -r "$d/ro" ] && [ "$(cat "$d/ro")" = 1 ] && echo "${d##*/}"; done; true' ||
        die "cannot list $1's ublk devices"
}

# Readonly raw block (#79, docs/issues/79/readonly-block, design "Lab"; not a gate), on Node
# NODE: the writer Pod writes 64 MiB to a Block PVC with O_DIRECT; a static readOnly PV on the
# same volume handle is bound to the reader Pod, whose claim is readOnly (kubelet v1.35.0 sends a
# readonly block publish only for the Pod's readOnly claim): it reads the pattern with O_DIRECT, its device is read-only (blockdev --getro),
# and its O_DIRECT write and discard fail. While it runs, NODE has exactly one read-only ublk
# device. Once both Pods are gone, no read-only ublk device remains on NODE. KEEP=1 keeps the
# running reader Pod (for the reboot check, docs/lab.md), its namespace, PVCs and the static PV,
# and so skips that last check. Nothing is reformatted.
csi_block_ro_test() {
    local node=$1 ns=flaminio-test-block pv handle capacity says left=""
    log "readonly raw block on $node"
    kubectl_lab delete namespace "$ns" --ignore-not-found --wait=true >/dev/null
    kubectl_lab delete pv flaminio-test-block-ro --ignore-not-found --wait=true >/dev/null
    csi_block_ro_manifest write "$node" | kubectl_apply >/dev/null
    says=$(csi_block_ro_pod writer Succeeded)
    [[ $says == "wrote 64 MiB on $node" ]] || die "readonly block writer: $says"
    pv=$(kubectl_lab get pvc -n "$ns" writer -o jsonpath='{.spec.volumeName}')
    handle=$(kubectl_lab get pv "$pv" -o jsonpath='{.spec.csi.volumeHandle}')
    capacity=$(kubectl_lab get pv "$pv" -o jsonpath='{.spec.capacity.storage}')
    kubectl_lab delete pod -n "$ns" writer --wait=true >/dev/null
    csi_block_ro_manifest read "$node" "$handle" "$capacity" | kubectl_apply >/dev/null
    says=$(csi_block_ro_pod reader Running)
    [[ $says == "readonly ok on $node" ]] || die "readonly block reader: $says"
    # In the lab only this step makes a read-only device: the reader's is the one.
    left=$(csi_block_ro_disks "$node")
    [[ -n $left && $left != *$'\n'* ]] || die "while the reader runs, $node has not exactly one read-only ublk device: ${left:-none}"
    if [[ ${KEEP:-0} == 1 ]]; then
        log "OK: volume $handle written with O_DIRECT on $node; its readonly publication, on its read-only device $left, read it with O_DIRECT and refused an O_DIRECT write and a discard. KEEP=1: the reader Pod still runs (the reboot check, docs/lab.md); the namespace and the PV flaminio-test-block-ro stay"
        return
    fi
    kubectl_lab delete pod -n "$ns" reader --wait=true >/dev/null
    # Its unpublish tears the read-only device down (R11); in the lab only this step makes one.
    for _ in $(seq 60); do
        left=$(csi_block_ro_disks "$node")
        [[ -n $left ]] || break
        sleep 2
    done
    [[ -z $left ]] || die "read-only ublk devices left on $node: ${left//$'\n'/ }"
    log "OK: volume $handle written with O_DIRECT on $node; its readonly publication, on a read-only device of its own, read it with O_DIRECT, refused an O_DIRECT write and a discard, and left no read-only device"
    kubectl_lab delete namespace "$ns" --wait=true >/dev/null
    kubectl_lab delete pv flaminio-test-block-ro --ignore-not-found --wait=true >/dev/null
    log "readonly block test namespace, PVCs and static PV deleted"
}

# Seconds since the test started, for the timeline.
since() { echo "$((SECONDS - ${1:?}))s"; }

# CSI VM power-off failover. Issue #82: lab VMs have no supported shutdown authority
# (manual-lockout-v1 requires physical lockout). Refuse before any power or mutation command.
# Separately authorized physical-host qualification and #49 live-partition checks are outside
# this target. Never unlock an old installation in a cleanup trap or auto-delete foreign marks.
csi_failover() {
    die "csi-failover refused (issue #82): lab VMs are not a supported failover authority (manual-lockout-v1 only). No power or node mutation is performed. Use a separately authorized physical-host qualification, or #49 for live partition with zero recovery mutations."
}

# --- Physical nodes (#79): the servers as qualified data nodes and Kubernetes workers ---
# docs/lab.md "Physical nodes (qualified clock)"; decisions 79-U7b-P-*. Every step on a server
# runs between two snapshots of its Docker containers (phys_guarded, lib.sh).

# COMMAND on this workstation (PHYS_BUILD_ON=local).
phys_build_here() {
    [[ $(uname -sm) == "Linux x86_64" ]] || die "PHYS_BUILD_ON=local needs a Linux x86_64 workstation, like the servers (this is $(uname -sm))"
    bash -c "$1"
}
# flaminio-io for both servers, built once in PHYS_BUILD_IMAGE: a container on PHYS_A's server,
# or on this workstation (PHYS_BUILD_ON=local), removed when the build ends, so no Rust
# toolchain is installed on either server. Into .lab/phys/bin/flaminio-io.
phys_build() {
    local channel out="$LOCAL_STATE_DIR/phys/bin/flaminio-io" script run where=("the workstation" phys_build_here)
    channel=$(sed -n 's/^channel = "\([0-9.]*\)"$/\1/p' "$REPO_ROOT/dataplane/rust-toolchain.toml")
    [[ $channel =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "no Rust release in dataplane/rust-toolchain.toml"
    if ! [[ $PHYS_BUILD_IMAGE =~ ^docker\.io/library/rust:([0-9.]+)-slim-bookworm@sha256:[0-9a-f]{64}$ ]] ||
        [[ ${BASH_REMATCH[1]} != "$channel" ]]; then
        die "PHYS_BUILD_IMAGE must be docker.io/library/rust:$channel-slim-bookworm@sha256:… (the release of dataplane/rust-toolchain.toml, pinned by digest), not '$PHYS_BUILD_IMAGE'"
    fi
    [[ $PHYS_BUILD_CPUS =~ ^[1-9][0-9]?$ && $PHYS_BUILD_MEMORY =~ ^[1-9][0-9]?g$ && $PHYS_BUILD_PIDS =~ ^[1-9][0-9]{2,4}$ ]] ||
        die "invalid PHYS_BUILD_CPUS, PHYS_BUILD_MEMORY or PHYS_BUILD_PIDS (scripts/lab.conf)"
    case $PHYS_BUILD_ON in
        server) where=("$(physvar "$PHYS_A" HOST)" phys_guarded "$PHYS_A" "the data plane's build" phys_ssh "$PHYS_A") ;;
        local) ;;
        *) die "PHYS_BUILD_ON must be server or local, not '$PHYS_BUILD_ON'" ;;
    esac
    mkdir -p "${out%/*}"
    # In the container: libclang for libublk's bindings, then the build; the binary alone on stdout.
    script='set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >&2
apt-get install -y -qq --no-install-recommends clang libclang-dev >&2
mkdir /src
tar -xzf - -C /src
cd /src/dataplane
cargo build --release --locked -p flaminio-io >&2
cat target/release/flaminio-io'
    log "building flaminio-io in $PHYS_BUILD_IMAGE on ${where[0]} ($PHYS_BUILD_CPUS CPUs, $PHYS_BUILD_MEMORY)"
    # The tracked files only (git ls-files -c: committed or staged), never untracked ones. The
    # container is bounded (CPUs, memory, processes), so the server's VMs keep theirs
    # (79-U7b-P-22); the image stays in the server's Docker (docs/lab.md).
    run="sudo docker run --rm -i --cpus $PHYS_BUILD_CPUS --memory $PHYS_BUILD_MEMORY --memory-swap $PHYS_BUILD_MEMORY --pids-limit $PHYS_BUILD_PIDS -e CARGO_BUILD_JOBS=$PHYS_BUILD_CPUS -e RUSTUP_TOOLCHAIN=$channel $(printf %q "$PHYS_BUILD_IMAGE") bash -c $(printf %q "$script")"
    (cd "$REPO_ROOT" && git ls-files -c -z | COPYFILE_DISABLE=1 tar --null -T - -czf -) |
        "${where[@]:1}" "$run" >"$out.new"
    [[ $(od -An -tx1 -N4 "$out.new" | tr -d ' \n') == 7f454c46 ]] || die "the build returned no ELF binary"
    mv -f "$out.new" "$out"
    log "flaminio-io $(sha256 <"$out")"
}

# The binary phys_build made, onto NODE's server, then into /opt/flaminio/bin (checked there).
phys_io_install() {
    local p=$1 f="$LOCAL_STATE_DIR/phys/bin/flaminio-io" sum
    [[ -f $f ]] || die "no $f"
    sum=$(sha256 <"$f")
    phys_ssh "$p" 'mkdir -p ~/.flaminio-lab && cat >~/.flaminio-lab/flaminio-io' <"$f"
    phys_sh "$p" io-install "IO_SHA256=$sum" </dev/null
}

# flaminio-meta, onto NODE's server: node.sh attaches with it, as the node's agent.
phys_meta_install() {
    local p=$1 f="$LOCAL_STATE_DIR/bin/flaminio-meta" sum
    [[ -f $f ]] || die "no $f"
    sum=$(sha256 <"$f")
    phys_ssh "$p" 'mkdir -p ~/.flaminio-lab && cat >~/.flaminio-lab/flaminio-meta' <"$f"
    phys_sh "$p" meta-install "META_SHA256=$sum" </dev/null
}

# NODE's identities, as cmd_pki gives a data VM's: the workload CA, the token key's public half,
# the node's io identity (on its overlay address) and its agent's (the CSI node plugin's). Keys
# are made on the server.
phys_pki() {
    local p=$1 dir="$LOCAL_STATE_DIR/pki"
    [[ -f $dir/flaminio/ca.crt && -f $dir/token.key.pub ]] || die "no lab CA or token key in $dir (make pki-issue)"
    put_file "$p" ca.crt "$dir/flaminio/ca.crt"
    put_file "$p" token.pub "$dir/token.key.pub"
    issue_identity "$p" io
    issue_identity "$p" agent
}

# kubeadm join of NODE, as k8s up joins a VM: a bootstrap token made on fl-w, passed over stdin
# into a root-only file on the server, and every bootstrap token deleted afterwards, also when
# the join fails.
phys_join() {
    local p=$1 join rc=0
    join=$(run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" token </dev/null) || k8s_join_abort "" "kubeadm token failed on $VM_W"
    [[ $join =~ ^[a-z0-9]{6}\.[a-z0-9]{16}\ sha256:[0-9a-f]{64}$ ]] || k8s_join_abort "" "unexpected join token from $VM_W"
    printf '%s\n' "$join" | phys_ssh "$p" "sudo install -m 600 /dev/stdin /run/flaminio-kubeadm-join" || rc=$?
    ((rc != 0)) || phys_sh "$p" join "SERVER_IP=$VM_W_WG" </dev/null || rc=$?
    if ((rc != 0)); then
        phys_ssh "$p" "sudo rm -f /run/flaminio-kubeadm-join" </dev/null || warn "$p: cannot remove /run/flaminio-kubeadm-join"
    fi
    run_on_vm "$VM_W" "$SCRIPTS/guest/kubeadm.sh" token-delete </dev/null ||
        warn "$VM_W: deleting the bootstrap tokens failed (above): they expire within the hour"
    return "$rc"
}

# The data plane on NODE: node.sh (PHYS_NODE=1: /opt/flaminio/bin/flaminio-io) on the server's
# data device, formatted only when it is blank (79-U7b-P-3).
phys_node_up() {
    local p=$1 out dev state format=0
    out=$(phys_sh "$p" disk-path </dev/null) || die "$p: no data device (above)"
    read -r dev state <<<"$out"
    [[ $dev =~ ^/dev/(loop[0-9]+|[a-z][a-z0-9_]{0,31}/[a-z][a-z0-9_-]{0,63})$ && ($state == blank || $state == used) ]] ||
        die "$p: unexpected data device '$out'"
    [[ $state == used ]] || format=1
    ((format == 0)) || log "$p: $dev is blank: formatting it"
    ensure_identity_active
    phys_guarded "$p" "the data plane's start" \
        phys_node_sh "$(FORMAT=$format node_env "$p") $(guest_env "DEVICE=$dev" PHYS_NODE=1)" "$p" up
}

phys_node_down() { phys_guarded "$1" "the data plane's stop" phys_node_sh "$(guest_env PHYS_NODE=1)" "$1" down; }

# phys_node_sh ENV NODE ACTION: scripts/guest/node.sh ACTION on NODE's server, with ENV (remote
# env words).
phys_node_sh() { ENV_VARS=$1 run_on_phys "$2" "$SCRIPTS/guest/node.sh" "$3" </dev/null; }

# Refuses unless the metadata service lists nothing on NODE: no replica of any volume, no
# tombstone it must still confirm. Removing it otherwise would leave replicas nobody can move,
# or a deletion nobody can finish.
phys_data_free() {
    local p=$1 out v ids n
    out=$(metactl "$VM_A" "$VM_A" tombstones "$p") || die "cannot list $p's tombstones: nothing removed"
    [[ $(jq '.tombstones // [] | length' <<<"$out") == 0 ]] ||
        die "$p must still confirm deletions ($(jq -r '[.tombstones[].volume] | join(" ")' <<<"$out")): wait for its IO sweep; nothing removed"
    out=$(metactl "$VM_A" "$VM_A" volumes) || die "cannot list the volumes: nothing removed"
    ids=$(jq -r '.ids // [] | .[]' <<<"$out") || die "cannot read the volume list: nothing removed"
    for v in $ids; do
        valid_id "$v" || die "invalid volume id from the metadata service"
        # A volume that cannot be read is not one without replicas here.
        out=$(metactl "$VM_A" "$VM_A" get "$v") || die "cannot read volume $v: nothing removed"
        n=$(jq --arg n "$p" "if .volume then [.volume.chunks[]? | $chunk_replica_nodes | .[]? | select(. == \$n)] | length else error(\"no volume\") end" <<<"$out") ||
            die "cannot read volume $v's replicas: nothing removed"
        [[ $n == 0 ]] ||
            die "volume $v has replicas on $p: delete it, or drain $p (flaminio-meta drain), first; nothing removed"
    done
}

# phys_guarded_all WHAT CMD...: CMD between snapshots of every physical member's containers.
phys_guarded_all() {
    local what=$1 nodes
    shift
    read -r -a nodes <<<"$(phys_members)"
    phys_guarded_nest "$what" "${nodes[@]}" -- "$@"
}
phys_guarded_nest() {
    local what=$1
    shift
    if [[ $1 == -- ]]; then
        shift
        "$@"
        return
    fi
    local p=$1
    shift
    phys_guarded "$p" "$what" phys_guarded_nest "$what" "$@"
}

# Read-only, before phys up or down changes anything on NODE's server: its running containers
# (refused unless all run and the guard matches), kept as the run's baseline; the host-wide
# settings Kubernetes could change; the ports its containers publish, those on loopback logged;
# its VMs on virbr0 (79-U7b-P-15, P-16, P-21). In .lab/phys/NODE/.
phys_record() {
    local p=$1 d="$LOCAL_STATE_DIR/phys/$1" snap line
    mkdir -p "$d"
    snap=$(phys_snapshot "$p") || die "$p: cannot list its Docker containers: nothing done"
    phys_guard_ready "$p" "$snap"
    printf '%s\n' "$snap" >"$d/docker.baseline"
    printf '%s baseline\n%s\n' "$(date -u +%FT%TZ)" "$snap" >>"$d/docker.log"
    PHYS_RECORDED+=("$p")
    phys_sh "$p" host-facts </dev/null >"$d/facts.before" || die "$p: cannot read its host settings: nothing done"
    phys_sh "$p" docker-ports </dev/null >"$d/ports.before" || die "$p: cannot list its containers' ports: nothing done"
    log "$p: host settings: $(tr '\n' ' ' <"$d/facts.before")"
    while read -r line; do
        log "$p: published on loopback: $line"
    done < <(grep -E '^[^ ]+ 127\.0\.0\.1:' "$d/ports.before" || true)
    phys_vms_check "$p"
}

# The EXIT trap of phys up and down: when the run stops early, each server phys_record recorded
# in it has its containers compared with the run's baseline, so a restart in a window no step
# guarded is reported too (79-U7b-P-28). Reports only: the exit status stays the run's.
PHYS_RECORDED=()
phys_abort_check() {
    local rc=$? p now
    ((rc != 0)) || return 0
    for p in "${PHYS_RECORDED[@]}"; do
        # Bounded: an unreachable server must not hang the exit, after an interrupt too.
        if now=$(PHYS_SSH_TIMEOUT=60 phys_snapshot "$p" 2>/dev/null) &&
            phys_guard_check "$(cat "$LOCAL_STATE_DIR/phys/$p/docker.baseline")" "$now" >&2; then
            log "$p: stopped early; its containers are as when this run began"
        else
            warn "$p: stopped early, and a Docker container that ran when this run began has stopped or restarted, or they cannot be listed (above): check the server's services now"
        fi
    done
}

# phys_facts_check BEFORE AFTER (host-facts files): route_localnet and the conntrack limit and
# TCP and UDP timeouts as they were (a setting absent before may appear with its kernel
# default). Prints each change, and fails.
phys_facts_check() {
    local k before after bad=0
    for k in net/ipv4/conf/all/route_localnet net/netfilter/nf_conntrack_max \
        net/netfilter/nf_conntrack_tcp_timeout_established net/netfilter/nf_conntrack_tcp_timeout_close_wait \
        net/netfilter/nf_conntrack_udp_timeout net/netfilter/nf_conntrack_udp_timeout_stream; do
        before=$(sed -n "s#^$k=##p" "$1") after=$(sed -n "s#^$k=##p" "$2")
        [[ -n $before && -n $after ]] || {
            printf '  %s: not recorded\n' "$k"
            bad=1
            continue
        }
        [[ $before == "$after" || $before == absent ]] && continue
        printf '  %s: was %s, now %s (sudo sysctl -w %s=%s restores it)\n' "$k" "$before" "$after" "${k//\//.}" "$before"
        bad=1
    done
    return "$bad"
}

# phys_ports_check BEFORE AFTER (docker-ports files): every port that answered still answers.
phys_ports_check() {
    local name addr verdict bad=0
    while read -r name addr verdict; do
        [[ $verdict == open ]] || continue
        grep -qxF -- "$name $addr open" "$2" && continue
        printf '  %s %s: answered before, not now\n' "$name" "$addr"
        bad=1
    done <"$1"
    return "$bad"
}

# The VMs on NODE's server reach the server and each other over virbr0 (read-only pings;
# br_netfilter sends that bridge's traffic through iptables; 79-U7b-P-21): checked before any
# change, once br_netfilter is loaded, and at the end.
phys_vms_check() {
    local p=$1 host v u vms=()
    host=$(physvar "$p" HOST)
    for v in $(vms_of overlay); do
        [[ $(vmvar "$v" HOST) != "$host" ]] || vms+=("$v")
    done
    for v in "${vms[@]}"; do
        vssh "$v" "ping -c 1 -W 2 -q $PHYS_BRIDGE_IP >/dev/null" </dev/null ||
            die "$p: $v does not reach the server's bridge $PHYS_BRIDGE_IP over virbr0: check the server's bridges"
        for u in "${vms[@]}"; do
            [[ $u != "$v" ]] || continue
            vssh "$v" "ping -c 1 -W 2 -q $(vmvar "$u" IP) >/dev/null" </dev/null ||
                die "$p: $v does not reach $u over virbr0: check the server's bridges"
        done
    done
    log "$p: the VMs on its server (${vms[*]:-none}) reach it and each other over virbr0"
}

# Once NODE's kube-proxy and flannel run, and at the end of phys up and down: its containers as
# at the baseline (none stopped, restarted or recreated since the run began, between steps
# included), the host-wide sysctls as they were, every published port that answered still
# answering, the VMs still on virbr0. The bridge settings, which phys up changes, logged before
# and after.
phys_final_check() {
    local p=$1 d="$LOCAL_STATE_DIR/phys/$1" final
    final=$(phys_snapshot "$p") || die "$p: cannot list its Docker containers at the end: check them now"
    printf '%s final\n%s\n' "$(date -u +%FT%TZ)" "$final" >>"$d/docker.log"
    phys_guard_check "$(cat "$d/docker.baseline")" "$final" >&2 ||
        die "$p: a Docker container that ran when this run began has stopped or restarted (above): check the server's services now ($d/docker.log)"
    phys_sh "$p" host-facts </dev/null >"$d/facts.after" || die "$p: cannot read its host settings"
    log "$p: bridge settings before: $(grep -E 'bridge|br_netfilter' "$d/facts.before" | tr '\n' ' ')"
    log "$p: bridge settings after: $(grep -E 'bridge|br_netfilter' "$d/facts.after" | tr '\n' ' ')"
    phys_facts_check "$d/facts.before" "$d/facts.after" >&2 ||
        die "$p: host-wide settings changed (above; restore them as shown): check kube-proxy's configuration (scripts/lab.sh k8s kube-proxy)"
    phys_sh "$p" docker-ports </dev/null >"$d/ports.after" || die "$p: cannot list its containers' ports"
    phys_ports_check "$d/ports.before" "$d/ports.after" >&2 ||
        die "$p: a port its containers publish answered before this run and does not now (above): check the server's services now"
    phys_vms_check "$p"
    log "$p: containers, host settings, published ports and VMs as before"
}

# NODE's Node Ready, and its kube-proxy and flannel Pods Running, within 300 s.
phys_ready() {
    local p=$1 start=$SECONDS
    until [[ $(kubectl_w get node "$p" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) == True &&
        $(kubectl_w -n kube-system get pods -l k8s-app=kube-proxy --field-selector "spec.nodeName=$p" \
            -o jsonpath='{.items[*].status.phase}' 2>/dev/null) == Running &&
        $(kubectl_w -n kube-flannel get pods -l app=flannel --field-selector "spec.nodeName=$p" \
            -o jsonpath='{.items[*].status.phase}' 2>/dev/null) == Running ]]; do
        ((SECONDS - start < 300)) || die "$p: its Node, kube-proxy or flannel is not Ready after 300 s: $(kubectl_w get node "$p" 2>&1)"
        sleep 5
    done
    log "$p: Node Ready, kube-proxy and flannel Running"
}

# The servers NODES... from nothing to joined, serving data nodes. Every step that changes a
# server runs in phys_guarded; the run ends with phys_final_check against the baseline.
phys_up() {
    local p
    # Read-only first, on every selected server: nothing is touched if one refuses. The
    # attestation is checked here too, before any change (79-U7b-P-19).
    [[ ${CLOCK_ATTESTATION:-} == user-2026-12-11 ]] ||
        die "phys up writes the clock contract the user attested: CLOCK_ATTESTATION=user-2026-12-11 (docs/lab.md); nothing done"
    PHYS_RECORDED=()
    trap phys_abort_check EXIT
    for p; do
        phys_sh "$p" preflight "CLOCK_ATTESTATION=$CLOCK_ATTESTATION" </dev/null || die "$p: preflight refused (above): nothing done"
        phys_record "$p"
    done
    vssh "$VM_W" "ping -c 1 -W 2 -q $VM_A_WG >/dev/null" || die "no overlay among the VMs (make mesh-up)"
    kubectl_w get node "$VM_W" >/dev/null || die "no Kubernetes control plane on $VM_W (make k8s-up)"
    # kube-proxy changes no host-wide sysctl, before a server joins (79-U7b-P-16).
    phys_guarded_all "kube-proxy's configuration" cmd_k8s kube-proxy
    phys_build
    meta_build
    for p; do
        log "$p: data device, containerd, Kubernetes packages, flaminio-io, identities, clock contract"
        phys_guarded "$p" "the data device" phys_sh "$p" disk </dev/null
        phys_guarded "$p" "containerd" phys_sh "$p" containerd </dev/null
        phys_guarded "$p" "the Kubernetes packages" phys_sh "$p" k8s-install </dev/null
        phys_vms_check "$p"
        phys_guarded "$p" "flaminio-io" phys_io_install "$p"
        phys_guarded "$p" "flaminio-meta" phys_meta_install "$p"
        phys_guarded "$p" "the identities" phys_pki "$p"
        phys_guarded "$p" "the clock contract" phys_sh "$p" clock-contract "CLOCK_ATTESTATION=$CLOCK_ATTESTATION" </dev/null
        touch "$LOCAL_STATE_DIR/phys/$p/member"
    done
    # The overlay: every member's configuration, the VMs' included.
    phys_guarded_all "the overlay" cmd_mesh up
    for p; do
        phys_guarded "$p" "kubeadm join" phys_join "$p"
        # Joined, even if it is not Ready: k8s uninstall must refuse until phys down.
        touch "$LOCAL_STATE_DIR/phys/$p/joined"
        phys_guarded "$p" "the Node's start" phys_ready "$p"
        # kube-proxy and flannel run there now: checked before the next server joins.
        phys_final_check "$p"
    done
    cmd_k8s inventory
    for p; do phys_node_up "$p"; done
    for p; do phys_final_check "$p"; done
    trap - EXIT
    log "OK: $* serve as data nodes and Kubernetes workers; then make csi-deploy and CSI_TEST_NODES=\"$PHYS_A $PHYS_B\" make csi-test"
}

# The servers NODES... back to what they were, but for the md array and its volume group.
phys_down() {
    local p
    # Read-only first, on every selected server: nothing is removed if one refuses.
    PHYS_RECORDED=()
    trap phys_abort_check EXIT
    for p; do
        phys_sh "$p" mounts </dev/null || die "$p: a Flaminio volume is mounted (above): nothing removed"
        phys_data_free "$p"
        phys_record "$p"
    done
    for p; do
        if phys_ssh "$p" "systemctl is-active --quiet flaminio-node" </dev/null; then phys_node_down "$p"; fi
        phys_guarded "$p" "the uninstall" phys_sh "$p" uninstall </dev/null
        kubectl_w delete node "$p" --ignore-not-found >/dev/null || warn "$p: deleting its Node failed: kubectl delete node $p"
        rm -f "$LOCAL_STATE_DIR/phys/$p/member" "$LOCAL_STATE_DIR/phys/$p/joined"
        log "$p: removed"
    done
    # The overlay without them.
    phys_guarded_all "the overlay" cmd_mesh up
    for p; do phys_final_check "$p"; done
    trap - EXIT
}

# phys up|down|status|firewall|node-up|node-down [a|b|all, or a node name; default all]
cmd_phys() {
    local action=${1:-status} p nodes other
    (($# <= 2)) || die "usage: phys up|down|status|firewall|node-up|node-down [a|b|all]"
    read -r -a nodes <<<"$(phys_of "${2:-all}")"
    case "$action" in
        up) phys_up "${nodes[@]}" ;;
        down)
            [[ ${CONFIRM:-} == yes ]] ||
                die "this removes the data plane, its data device ($PHYS_A's image file, $PHYS_B's logical volume $PHYS_B_VG/$PHYS_LV), Kubernetes, the separate containerd and the overlay from ${nodes[*]}; rerun with CONFIRM=yes"
            phys_down "${nodes[@]}"
            ;;
        status)
            for p in "${nodes[@]}"; do
                log "$p"
                phys_sh "$p" status </dev/null || warn "$p: status failed"
            done
            ;;
        firewall)
            for p in "${nodes[@]}"; do
                other=$HOST_A_IP
                [[ $(physvar "$p" HOST) == "$HOST_A" ]] && other=$HOST_B_IP
                phys_guarded "$p" "the firewall rules" phys_sh "$p" firewall "OTHER_IP=$other" "WG_PORT=$PHYS_WG_PORT" </dev/null
            done
            ;;
        node-up) for p in "${nodes[@]}"; do phys_node_up "$p"; done ;;
        node-down) for p in "${nodes[@]}"; do phys_node_down "$p"; done ;;
        *) die "usage: phys up|down|status|firewall|node-up|node-down [a|b|all]" ;;
    esac
}

# --- Phase 1 step 6: the node agent's disks, and drains ---

# agent disks|claim VM: builds flaminio-agent for Linux, installs it, and runs it in the VM.
cmd_agent() {
    local action=${1:-disks} vm bin="$LOCAL_STATE_DIR/bin/flaminio-agent"
    vm=$(vms_of "${2:-c}")
    # Returns on a failure: callers may run it where errexit is off.
    (cd "$REPO_ROOT" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o "$bin" ./control/cmd/flaminio-agent) ||
        return
    vssh "$vm" 'f=$(mktemp) && cat >"$f" && sudo install -m 755 "$f" /usr/local/bin/flaminio-agent; rc=$?; rm -f "$f"; exit $rc' <"$bin" ||
        return
    ENV_VARS="CLOCK_CONTRACT=$(printf %q "${CLOCK_CONTRACT:-/etc/flaminio/clock-contract.json}")" \
        run_on_vm "$vm" "$SCRIPTS/guest/agent.sh" "$action"
}

# fl-c from nothing to a running data node: VM, overlay, identities, build, its disk claimed by
# the node agent, and its node (replicas only).
cmd_data_node_up() {
    local dev
    cmd_create c
    cmd_provision c
    cmd_net_setup
    cmd_mesh up
    cmd_pki issue c
    cmd_deploy c
    log "$VM_C's devices, as the node agent sees them:"
    cmd_agent disks c
    dev=$(cmd_agent claim c | tail -1)
    [[ $dev == /dev/* ]] || die "the node agent claimed no disk on $VM_C"
    log "$VM_C's data disk: $dev"
    vssh "$VM_C" "sudo modprobe ublk_drv"
    ensure_identity_active
    ENV_VARS="$(node_env "$VM_C") DEVICE=$dev" run_on_vm "$VM_C" "$SCRIPTS/guest/node.sh" up
}

# Replica nodes on fl-c too, if it exists (it is started like the others, never reformatted).
ensure_node_c() {
    [[ -f $LOCAL_STATE_DIR/$VM_C/created ]] || die "no $VM_C: make data-node-up"
    local rc=0 dev
    vssh "$VM_C" "systemctl is-active --quiet flaminio-node" || rc=$?
    ((rc != 255)) || lost "$VM_C"
    if ((rc != 0)); then
        dev=$(cmd_agent claim c | tail -1) || {
            rc=$?
            ((rc != 255)) || lost "$VM_C"
            die "claiming $VM_C's disk failed (exit $rc)"
        }
        [[ $dev == /dev/* ]] || die "the node agent claimed no disk on $VM_C"
        ensure_identity_active
        ENV_VARS="$(node_env "$VM_C") DEVICE=$dev" run_on_vm "$VM_C" "$SCRIPTS/guest/node.sh" up
    fi
}

# Chunks of the test volume with a replica on node $1.
chunks_on() {
    metactl "$VM_A" "$VM_A" get "$VOL" | jq --arg n "$1" "[.volume.chunks[] | select($chunk_replica_nodes | index(\$n))] | length"
}

# The copies of the test volume on NODE, as its own data plane lists them: "HASH:INDEX:FENCE ...", or nothing.
copies_on_disk() {
    local out
    out=$(run_on_vm "$1" "$SCRIPTS/guest/node.sh" copies "$VOL") || return
    [[ $out == ok || $out == "ok "* ]] || return 1
    out=${out#ok}
    echo "${out# }"
}

# no_releases: no copy of the test volume waits for its deletion, on any node. Not by jq's status: for an
# empty answer, some versions give 0.
no_releases() {
    [[ $(metactl "$VM_A" "$VM_A" get "$VOL" | jq '[.volume.chunks[].releasedRefs[]?] == []') == true ]]
}

# left_nothing_on NODE: NODE has deleted its copies of the test volume, and confirmed it (docs/issues/13).
left_nothing_on() {
    local out
    out=$(copies_on_disk "$1") && [[ -z $out ]] && no_releases
}

# Step 6: fio writes and verifies on the target (fl-a) while every replica on fl-b moves to
# fl-c. Then fl-c alone must serve every byte: fl-a's and fl-b's nodes stop, the volume fails
# over to fl-c, and fio verifies there. Finally the replicas move back (fl-c drained to fl-b),
# which restores the usual layout and drains a second time. After each drain, the drained node deletes
# its copies.
cmd_drain_test() {
    valid_id "$VOL" || die "invalid volume id"
    local load_pid rc=0 start dev have
    ensure_nodes
    ensure_node_c
    cmd_vol attach a
    log "waiting for full ISRs before the drain"
    wait_isr_full
    log "$VOL: $(chunks_on "$VM_B") chunks on $VM_B, $(chunks_on "$VM_C") on $VM_C"
    wait_for "earlier moves' copies of $VOL to be deleted" 120 no_releases
    have=$(copies_on_disk "$VM_B") || die "$VM_B cannot list its copies of $VOL"
    [[ -n $have ]] || die "$VM_B lists no copy of $VOL: an empty list after the drain would show nothing"

    log "verified write load on $VM_A; draining $VM_B into $VM_C meanwhile"
    dev=$(node_device "$VM_A" "$VOL")
    write_load "$VM_A" "$dev" "${SEED:-7410}" "${SIZE:-4G}" "/tmp/drain-$VOL" &
    load_pid=$!
    sleep 5
    start=$SECONDS
    metactl "$VM_A" "$VM_A" drain "$VM_B" >/dev/null
    log "$VM_B drained in $((SECONDS - start)) s"
    wait "$load_pid" || rc=$?
    ((rc == 0)) || die "write load failed (exit $rc): writes must not fail during a drain"
    [[ $(chunks_on "$VM_B") == 0 ]] || die "$VM_B still holds replicas of $VOL"
    wait_isr_full 300
    cmd_vol show
    wait_for "$VM_B to delete its copies of $VOL" 120 left_nothing_on "$VM_B"

    log "nothing may depend on $VM_B now: stopping it and $VM_A, failing over to $VM_C"
    cmd_node down b
    cmd_node down a
    cmd_vol attach c
    dev=$(node_device "$VM_C" "$VOL")
    write_load "$VM_C" "$dev" "${SEED:-7410}" "${SIZE:-4G}" "/tmp/drain-$VOL-verify" 1 ||
        die "verification on $VM_C failed"
    log "$VM_C served every byte from its own replicas"

    log "restoring: nodes back, target on $VM_A, replicas moved from $VM_C back to $VM_B"
    ENV_VARS=$(guest_env "VOLUME=$VOL") run_on_vm "$VM_C" "$SCRIPTS/guest/node.sh" detach >/dev/null || true
    cmd_node up a
    cmd_node up b
    metactl "$VM_A" "$VM_A" undrain "$VM_B" >/dev/null
    cmd_vol attach a
    wait_isr_full
    start=$SECONDS
    metactl "$VM_A" "$VM_A" drain "$VM_C" >/dev/null
    log "$VM_C drained in $((SECONDS - start)) s"
    metactl "$VM_A" "$VM_A" undrain "$VM_C" >/dev/null
    wait_isr_full 300
    cmd_vol show
    wait_for "$VM_C to delete its copies of $VOL" 120 left_nothing_on "$VM_C"
    log "OK: drained under a verified write load, $VM_C alone served every byte, the replicas moved back, and no drained node kept a copy"
}

# Sets fl-c's zone ("" for none), keeping its address and its other labels.
zone_of_c() { metactl "$VM_A" "$VM_A" register "$VM_C" "" "topology.kubernetes.io/zone=$1" >/dev/null; }

# No chunk of the test volume has a copy that fl-c has yet to delete.
no_releases_on_c() {
    metactl "$VM_A" "$VM_A" get "$VOL" | jq -e --arg n "$VM_C" '[.volume.chunks[].releasedRefs[]? | select(.node == $n)] == []'
}

# Creates VOL with every replica on fl-a and fl-b (fl-c is marked draining meanwhile), at level
# zone under policy $1, and attaches it on fl-a.
domain_volume() {
    local out
    metactl "$VM_A" "$VM_A" drain "$VM_C" >/dev/null
    out=$(metactl "$VM_A" "$VM_A" create "$VOL" 1G 2 1 256M "$VM_A" zone "$1")
    metactl "$VM_A" "$VM_A" undrain "$VM_C" >/dev/null
    jq -e --arg p "$1" '.volume | .failureDomain == "zone" and .failureDomainPolicy == $p' <<<"$out" >/dev/null ||
        die "$VOL does not record zone/$1: $out"
    [[ $(chunks_on "$VM_A") == 4 && $(chunks_on "$VM_B") == 4 ]] || die "$VOL is not on $VM_A and $VM_B alone"
    cmd_vol attach a
    wait_isr_full
}

# Drains $1, which must leave the test volume's 4 chunks on fl-a and $2 alone, and undrains it.
domain_drain() {
    metactl "$VM_A" "$VM_A" drain "$1" >/dev/null
    [[ $(chunks_on "$1") == 0 && $(chunks_on "$VM_A") == 4 && $(chunks_on "$2") == 4 ]] ||
        die "after the drain of $1, $VOL is not on $VM_A and $2 alone"
    metactl "$VM_A" "$VM_A" undrain "$1" >/dev/null
    wait_isr_full 300
    log "$VOL: $1 drained into $2"
}

# Docs/issues/18: a drain keeps a volume's failure domain. With fl-c in a zone of its own, a
# zone/strict volume moves there; with fl-c in fl-a's zone it is blocked, the drain fails and says
# why, and a move by hand is refused; a zone/bestEffort volume moves there all the same.
cmd_domain_drain_test() {
    local VOL=dz18s out rc why
    ensure_nodes
    ensure_node_c
    out=$(metactl "$VM_A" "$VM_A" volumes | jq -r '[.ids[]?] | join(" ")')
    [[ -z $out ]] || die "volumes exist ($out): their replicas on $VM_B would move too. Delete them first (make vol-delete)"

    # Whatever happens from here, the nodes are undrained and fl-c has no zone, as before.
    exec 3>&2 # as in cmd_partition
    trap 'trap "" HUP INT TERM PIPE; set +e; exec 2>&3
          warn "restoring $VM_B and $VM_C after a failure; delete the volumes dz18s and dz18b by hand";
          metactl "$VM_A" "$VM_A" undrain "$VM_B" >/dev/null || warn "undrain $VM_B by hand"
          metactl "$VM_A" "$VM_A" undrain "$VM_C" >/dev/null || warn "undrain $VM_C by hand"
          zone_of_c "" || warn "clear the zone of $VM_C by hand"' EXIT
    metactl "$VM_A" "$VM_A" register "$VM_A" "" topology.kubernetes.io/zone=lab-a flaminio.io/rack=rack-a >/dev/null
    metactl "$VM_A" "$VM_A" register "$VM_B" "" topology.kubernetes.io/zone=lab-b flaminio.io/rack=rack-b >/dev/null
    zone_of_c lab-c

    domain_volume strict
    domain_drain "$VM_B" "$VM_C"
    domain_drain "$VM_C" "$VM_B"

    # fl-c may not take a chunk back before it has deleted its released copy.
    wait_for "$VM_C to delete its released copies of $VOL" 120 no_releases_on_c
    zone_of_c lab-a
    why="shares zone \"lab-a\" with replica \"$VM_A\""
    rc=0
    out=$(metactl "$VM_A" "$VM_A" drain "$VM_B" 2>&1) || rc=$?
    [[ $rc == 1 && $out == *"$VOL (zone/strict, 4 chunks: "*"$why"* ]] || die "draining $VM_B did not fail as it must (exit $rc): $out"
    metactl "$VM_A" "$VM_A" get "$VOL" | jq -e '[.volume.chunks[] | select(.movingToRef)] == []' >/dev/null || die "a blocked chunk has a move pending"
    log "$VOL is blocked on $VM_B, and the drain says why"
    rc=0
    out=$(metactl "$VM_A" "$VM_A" move "$VOL" 0 "$VM_B" "$VM_C" 2>&1) || rc=$?
    [[ $rc == 1 && $out == *FailedPrecondition*"$why"* ]] || die "the move by hand was not refused as it must be (exit $rc): $out"
    log "a move of $VOL to $VM_C by hand is refused"
    metactl "$VM_A" "$VM_A" undrain "$VM_B" >/dev/null
    delete_volume "$VOL"

    VOL=dz18b
    domain_volume bestEffort
    domain_drain "$VM_B" "$VM_C"
    delete_volume "$VOL"
    zone_of_c ""
    trap - EXIT
    log "OK: a drain keeps a strict volume's zones, or fails and says why; bestEffort falls back"
}

# Docs/issues/45: the replicas of a failed node are replaced with no command, under verified writes.
cmd_rebuild_test() { "$SCRIPTS/checks/rebuild.sh" "$@"; }

# --- Phase 1 step 8: benchmark and chaos ---

# The fio image: fio built statically in fl-a, on the pinned base, imported on every node.
fio_image() {
    local bin tag="docker.io/flaminio/fio:$FIO_VERSION"
    if ! vssh "$VM_A" "$(ctr_cmd) -n k8s.io images ls -q | grep -qx $tag" 2>/dev/null; then
        bin=$(ENV_VARS="FIO_VERSION=$FIO_VERSION" run_on_vm "$VM_A" "$SCRIPTS/guest/fio-static.sh" | tail -1)
        vssh "$VM_A" "cat $bin" >"$LOCAL_STATE_DIR/bin/fio"
        "$SCRIPTS/dev/image.sh" "$LOCAL_STATE_DIR/fio-image.tar" "$tag" "$LOCAL_STATE_DIR/bin/fio" >&2
        local vm
        for vm in $(vms_of all); do
            vssh "$vm" "$(ctr_cmd) -n k8s.io images import -" <"$LOCAL_STATE_DIR/fio-image.tar" >/dev/null
        done
    fi
    echo "$tag"
}

# Splits the pod's log into one fio JSON file per job (BEGIN name ... END; anything fio prints
# before its JSON is dropped), and prints a row per read job: job, IOPS, MiB/s, p50 and p99
# completion latency (us).
fio_table() {
    awk '/^BEGIN /{n=$2; f="'"$LOCAL_STATE_DIR"'/bench/" n ".json"; printf "" > f; json=0; next}
         /^END /{close(f); f=""; next} f && /^\{/ {json=1} f && json {print >> f}' "$1"
    local j
    for j in randread-4k-qd1 randread-4k-qd32 read-1m-qd8; do
        jq -r --arg n "$j" '.jobs[0].read | [$n, (.iops|floor), ((.bw_bytes/1048576)*10|floor/10),
            ((.clat_ns.percentile["50.000000"] // 0)/1000|floor), ((.clat_ns.percentile["99.000000"] // 0)/1000|floor)] | @tsv' \
            "$LOCAL_STATE_DIR/bench/$j.json"
    done
}

# Reads from a pod with a Flaminio volume on NODE (default b), against the raw disk of that node
# the same day. RUNTIME seconds per job.
cmd_bench_pod() {
    local node=${NODE:-$VM_B} image runtime=${RUNTIME:-30} log="$LOCAL_STATE_DIR/bench/pod.log" start
    mkdir -p "$LOCAL_STATE_DIR/bench"
    image=$(fio_image)
    release_lab_volume
    kubectl_lab delete namespace flaminio-bench --ignore-not-found --wait=true >/dev/null
    NODE=$node FIO_IMAGE=$image SIZE=16Gi RUNTIME=$runtime render "$REPO_ROOT/deploy/lab/bench-pod.yaml" |
        kubectl_apply >/dev/null
    log "fio pod on $node: fills 16 GiB once, then reads ${runtime}s per job"
    start=$SECONDS
    until [[ $(kubectl_lab get pod -n flaminio-bench fio -o jsonpath='{.status.phase}' 2>/dev/null) =~ ^(Succeeded|Failed)$ ]]; do
        ((SECONDS - start < 1800)) || die "the benchmark pod did not finish in 30 min"
        sleep 10
    done
    kubectl_lab logs -n flaminio-bench fio >"$log"
    [[ $(kubectl_lab get pod -n flaminio-bench fio -o jsonpath='{.status.phase}') == Succeeded ]] ||
        { tail -20 "$log"; die "the benchmark pod failed"; }
    local vol
    vol=$(kubectl_lab get pvc -n flaminio-bench bench -o jsonpath='{.spec.volumeName}')
    log "volume $vol: $(metactl "$VM_A" "$VM_A" get "$vol" | jq -r --arg n "$node" \
        "\"target \(.volume.target), \([.volume.chunks[] | select($chunk_replica_nodes | index(\$n))] | length) of \(.volume.chunks | length) chunks with a replica on \(\$n)\"")"
    fio_table "$log" >"$LOCAL_STATE_DIR/bench/pod.tsv"
    jq -r '.jobs[0].write | "fill: \(.io_bytes/1073741824|floor) GiB at \(.bw_bytes/1048576|floor) MiB/s (writes: indicative only)"' \
        "$LOCAL_STATE_DIR/bench/fill.json"

    # The raw disk, read only. Never precondition it here: that would overwrite the store.
    if vssh "$node" "test -f ~/.flaminio-preconditioned-\$(lsblk -dn -o NAME,SERIAL | awk '\$2 ~ /data/ {print \$1; exit}')"; then
        log "raw data disk of $node, same jobs"
        run_on_vm "$node" "$SCRIPTS/guest/fio-raw.sh" "$runtime" '^(randread-4k-qd1|randread-4k-qd32|read-1m-qd8)$' |
            awk 'NF == 5 && $1 ~ /^(randread|read)/ {print $1 "\t" $2 "\t" $3 "\t" $4 "\t" $5}' >"$LOCAL_STATE_DIR/bench/raw.tsv"
    else
        warn "$node's raw disk was never preconditioned: no raw comparison (make bench-raw first, before node-up)"
        : >"$LOCAL_STATE_DIR/bench/raw.tsv"
    fi
    printf '%-18s %10s %10s %10s %10s %10s %8s\n' job IOPS MiB/s "p50(us)" "p99(us)" "raw IOPS" share
    join -t $'\t' -a 1 "$LOCAL_STATE_DIR/bench/pod.tsv" "$LOCAL_STATE_DIR/bench/raw.tsv" |
        awk -F'\t' '{share = ($6 > 0) ? sprintf("%d%%", 100 * $2 / $6) : "-";
            printf "%-18s %10s %10s %10s %10s %10s %8s\n", $1, $2, $3, $4, $5, ($6 ? $6 : "-"), share}'
    [[ ${KEEP:-0} == 1 ]] || kubectl_lab delete namespace flaminio-bench --wait=false >/dev/null
}

# One fault on the replica node $1 (not the target), for about 15–25 s; prints what it was.
chaos_fault() {
    local other=$1 kind=$((RANDOM % 4))
    case $kind in
        0)
            echo "restart of $other's node"
            cmd_node down "$(vms_of "$other")" >/dev/null 2>&1
            sleep 10
            cmd_node up "$(vms_of "$other")" >/dev/null 2>&1
            ;;
        1)
            echo "$other cut off the overlay for 15 s"
            run_on_vm "$other" "$SCRIPTS/guest/partition.sh" on >/dev/null
            sleep 15
            run_on_vm "$other" "$SCRIPTS/guest/partition.sh" off >/dev/null
            ;;
        2)
            echo "$VM_W's etcd member and metadata service down for 20 s"
            cmd_meta down w >/dev/null 2>&1
            cmd_etcd down w >/dev/null 2>&1
            sleep 20
            cmd_etcd up w >/dev/null 2>&1
            cmd_meta up w >/dev/null 2>&1
            ;;
        3)
            echo "100 ms on every packet to and from $other for 20 s"
            run_on_vm "$other" "$SCRIPTS/guest/chaos.sh" slow on 100ms
            sleep 20
            run_on_vm "$other" "$SCRIPTS/guest/chaos.sh" slow off
            ;;
    esac
}

# Step 8: ROUNDS rounds (default 4). Each: a verified fio write load on the target while random
# faults hit the rest (replica restarts, partitions, a metadata member down, slow links); the
# load must complete with no errors. Then the target's node is killed (SIGKILL), the volume
# fails over to the other replica, and fio verifies every byte there. The new target starts
# the next round.
cmd_chaos() {
    valid_id "$VOL" || die "invalid volume id"
    local rounds=${ROUNDS:-4} target=$VM_A other=$VM_B r load_pid rc start faults t0 summary=() dev
    ensure_nodes
    exec 3>&2 # as in cmd_partition
    trap 'trap "" HUP INT TERM PIPE; set +e; exec 2>&3; warn "chaos run interrupted: healing"
          for v in $(vms_of all); do
            run_on_vm "$v" "$SCRIPTS/guest/partition.sh" off >/dev/null 2>&1
            run_on_vm "$v" "$SCRIPTS/guest/chaos.sh" slow off >/dev/null 2>&1; done' EXIT
    # Attached once: after each failover the new target is already serving, and another attach
    # would depose it.
    cmd_vol attach "${target#fl-}" >/dev/null
    for r in $(seq 1 "$rounds"); do
        log "round $r/$rounds: target $target, replica $other"
        wait_isr_full
        dev=$(node_device "$target" "$VOL")
        write_load "$target" "$dev" "${SEED:-7410}" "${SIZE:-4G}" "/tmp/chaos-$VOL-$r" >"$LOCAL_STATE_DIR/chaos-load.log" 2>&1 3>&- &
        load_pid=$!
        faults=0
        sleep 5
        while kill -0 "$load_pid" 2>/dev/null; do
            log "  fault: $(chaos_fault "$other")"
            faults=$((faults + 1))
            sleep 5
        done
        rc=0
        wait "$load_pid" || rc=$?
        ((rc == 0)) || { cat "$LOCAL_STATE_DIR/chaos-load.log"; die "round $r: the write load failed under faults"; }
        log "  load: $(grep -o 'wrote .*' "$LOCAL_STATE_DIR/chaos-load.log")"
        # A failover needs an in-sync copy elsewhere: a replica still resyncing has none.
        t0=$SECONDS
        wait_isr_full
        log "  every ISR full $((SECONDS - t0)) s after the load"

        log "  killing $target's node (SIGKILL); failing over to $other"
        t0=$SECONDS
        run_on_vm "$target" "$SCRIPTS/guest/chaos.sh" kill-node
        cmd_vol attach "${other#fl-}" >/dev/null
        start=$((SECONDS - t0))
        dev=$(node_device "$other" "$VOL")
        write_load "$other" "$dev" "${SEED:-7410}" "${SIZE:-4G}" "/tmp/chaos-$VOL-$r-verify" 1 \
            >"$LOCAL_STATE_DIR/chaos-verify.log" 2>&1 ||
            { cat "$LOCAL_STATE_DIR/chaos-verify.log"; die "round $r: verification on $other failed"; }
        log "  attached on $other ${start} s after the kill; $(grep -o 'verified .*' "$LOCAL_STATE_DIR/chaos-verify.log")"
        summary+=("round $r: $faults faults during the load, failover $target -> $other in ${start} s, every byte verified")
        cmd_node up "$(vms_of "$target")" >/dev/null 2>&1
        local tmp=$target
        target=$other
        other=$tmp
    done
    trap - EXIT
    # Back to the usual layout, without deposing a target that is already there.
    [[ $target == "$VM_A" ]] || cmd_vol attach a >/dev/null
    wait_isr_full
    printf '  %s\n' "${summary[@]}"
    log "OK: $rounds rounds of faults under a verified write load, each ending in a crash and a verified failover"
}

# --- Reads against the raw disk, by the rules of docs/performance-plan.md ---

host_drop_caches() { hsh "$(vmvar "$1" HOST)" 'sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null'; }

# The host's data drive temperature (°C), where smartctl is there; "-" otherwise.
drive_temp() {
    hsh "$(vmvar "$1" HOST)" 'd=$(ls /dev/nvme0 2>/dev/null); [ -n "$d" ] && command -v smartctl >/dev/null &&
        sudo -n smartctl -A "$d" 2>/dev/null | awk "/^Temperature:/ {print \$2; exit}"' 2>/dev/null | grep . || echo -
}

# MODE=zero-copy|verify, NODE (fl-b), REPS (3), RUNTIME (30): the volume VOL (vol1) on NODE
# against NODE's raw data disk where the volume's data is: a span of the volume's size, from the
# start of the range a traced read of the volume found (docs/issues/9). FILL=1 writes the volume
# again first. The node runs with QUEUES ublk queues (1) and POLL_US of polling (0); fio runs
# NUMJOBS jobs (1) on both sides.
cmd_bench_reads() {
    valid_id "$VOL" || die "invalid volume id"
    local node mode=${MODE:-zero-copy} reps=${REPS:-3} runtime=${RUNTIME:-30} span size
    local dir raw zc=0 r spec name rw bs qd side dev volume_dev off jspan row t0 t1 since
    local meta range first end total disk_bytes reference roff rlen where ncpu hwq cpus
    node=$(vms_of "${NODE:-b}")
    local nv=0 flags want queues=${QUEUES:-1} poll=${POLL_US:-0} jobs=${NUMJOBS:-1} defer=${DEFER_TASKRUN:-0}
    case $mode in
        zero-copy) zc=1 ;;
        verify) ;;
        no-verify) nv=1 ;; # an experiment: the copy path without checksum checks (R1)
        *) die "MODE is zero-copy, verify or no-verify" ;;
    esac
    want=""
    ((zc)) && want+="--zero-copy "
    ((nv)) && want+="--no-verify "
    ((queues != 1)) && want+="--queues $queues "
    ((poll != 0)) && want+="--poll-us $poll "
    ((defer)) && want+="--defer-taskrun "
    dir="$LOCAL_STATE_DIR/bench/reads-$mode-q$queues-poll$poll-jobs$jobs-defer$defer-$(date +%Y%m%dT%H%M%S)"
    mkdir -p "$dir"
    release_lab_volume
    # The node runs in the mode asked for: restart it if not.
    flags=$(vssh "$node" "systemctl show -p ExecStart --value flaminio-node | grep -o -- '--zero-copy\|--no-verify\|--queues [0-9]*\|--poll-us [0-9]*\|--defer-taskrun' | tr '\n' ' '" || true)
    if [[ $flags != "$want" ]] || ! vssh "$node" "systemctl is-active --quiet flaminio-node"; then
        log "$node: node in $mode mode"
        ZERO_COPY=$zc NO_VERIFY=$nv QUEUES=$queues POLL_US=$poll DEFER_TASKRUN=$defer cmd_node up "$(vms_of "$node")" >/dev/null
    fi
    ensure_nodes
    cmd_vol attach "${node#fl-}" >/dev/null
    volume_dev=$(node_device "$node" "$VOL")
    # Local reads only: every chunk must have a replica on the target node. After a write
    # campaign the restore can leave the ISR elsewhere; measuring then reads over the wire.
    local n_chunks local_n
    meta=$(metactl "$VM_A" "$VM_A" get "$VOL")
    n_chunks=$(jq '.volume.chunks | length' <<<"$meta")
    size=$(jq -r '.volume.sizeBytes' <<<"$meta")
    if ! [[ $size =~ ^[1-9][0-9]*$ ]] || ((size % (1 << 30))); then
        die "$VOL: its size ($size bytes) is not a whole number of GiB"
    fi
    span=$((size >> 30))G
    local_n=$(chunks_on "$node")
    [[ $local_n == "$n_chunks" ]] ||
        die "$VOL: only $local_n/$n_chunks chunks have a replica on $node (need local ISR for read benches)"
    since=$(vssh "$node" "date '+%Y-%m-%d %H:%M:%S'")
    raw=$(run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" disk)
    if [[ ${FILL:-0} == 1 ]] || ! vssh "$node" "test -f ~/.flaminio-bench-filled-$VOL"; then
        log "filling $VOL ($span, fio checksums in every block): once"
        run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" fill "$volume_dev" "$span"
        vssh "$node" "touch ~/.flaminio-bench-filled-$VOL"
    fi
    log "warm-up read of $VOL (waits for reconciliation after a restart)"
    run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" warm "$volume_dev" "$span"
    # Raw reads where the volume's data is: a traced read of all of it finds the range.
    log "where $VOL's data is on $raw: a read of all of it, traced"
    range=$(run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" range "$volume_dev" "$span" "$raw")
    vssh "$node" "cat /tmp/bench-range-regions.txt" >"$dir/regions.txt"
    read -r first end total disk_bytes <<<"$range"
    reference=$(bench_reference "$span" "$first" "$end" "$total" "$disk_bytes")
    read -r roff rlen <<<"$reference"
    where="$VOL: data at GiB $first-$end of $raw ($((total >> 20)) MiB read there, regions.txt); raw reads GiB $roff-$((roff + rlen))"
    ncpu=$(vssh "$node" nproc)
    hwq=$(vssh "$node" "ls /sys/block/${raw##*/}/mq | wc -l")
    cpus="$ncpu vCPUs, $queues ublk queue(s), $raw with $hwq hardware queue(s)"
    log "$where"
    log "$cpus"

    local filter=${JOBS:-.}
    log "$node, $mode, $queues queue(s), ${poll} us polling, $jobs fio job(s), defer=$defer, filter=$filter, $ncpu vCPUs, $reps repetitions, ${runtime}s per job, caches dropped before each"
    printf 'rep\tside\tjob\tIOPS\tMiB/s\tp50\tp99\tfio_cpu\tqueue_cpu\ttemp\n' >"$dir/runs.tsv"
    for r in $(seq 1 "$reps"); do
        for spec in "randread-4k-qd1 randread 4k 1" "randread-4k-qd32 randread 4k 32" "read-1m-qd8 read 1m 8"; do
            read -r name rw bs qd <<<"$spec"
            [[ $name =~ $filter ]] || continue
            for side in raw flaminio; do
                if [[ $side == raw ]]; then
                    dev=$raw off=${roff}G jspan=${rlen}G
                else
                    dev=$volume_dev off=0 jspan=$span
                fi
                host_drop_caches "$node"
                t0=$(drive_temp "$node")
                row=$(run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" job "$dev" "$off" "$jspan" "$name" "$rw" "$bs" "$qd" \
                    "$runtime" "/tmp/bench-$side-$name-$r.json" "$jobs")
                t1=$(drive_temp "$node")
                vssh "$node" "cat /tmp/bench-$side-$name-$r.json" >"$dir/$side-$name-$r.json"
                printf '%s\t%s\t%s\t%s\n' "$r" "$side" "$row" "$t0/$t1" >>"$dir/runs.tsv"
                log "  rep $r $side: $(cut -f1-5,7 <<<"$row" | tr '\t' ' ')"
            done
        done
    done
    bench_summary "$dir/runs.tsv" | tee "$dir/summary.txt"
    printf '  %s\n' "$where" "$cpus" | tee -a "$dir/summary.txt"

    log "integrity: fio reads all of $VOL and checks every block's checksum ($mode path)"
    run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" verify "$volume_dev" "$span" | tee -a "$dir/summary.txt"
    if [[ $mode == verify ]]; then
        local bad
        bad=$(vssh "$node" "sudo journalctl -u flaminio-node --since '$since' -o cat | grep -c -i -E 'local read failed|checksum' || true")
        echo "  Flaminio checksum failures during the run: $bad" | tee -a "$dir/summary.txt"
        [[ $bad == 0 ]] || die "checksum failures: see the node's journal"
    fi
    log "results in $dir"
}

# Median and spread ((max - min) / median) per side and job, and Flaminio's share of raw.
bench_summary() {
    awk -F'\t' 'NR > 1 {
            k = $3 "\t" $2; n[k]++; v[k, n[k]] = $4; bw[k, n[k]] = $5; p99[k, n[k]] = $7; q[k] = q[k] " " $9
            jobs[$3] = 1
        }
        function med(a, k, c,   i, j, t, x) {
            for (i = 1; i <= c; i++) x[i] = a[k, i]
            for (i = 1; i <= c; i++) for (j = i + 1; j <= c; j++) if (x[j] < x[i]) { t = x[i]; x[i] = x[j]; x[j] = t }
            return (c % 2) ? x[(c + 1) / 2] : (x[c / 2] + x[c / 2 + 1]) / 2
        }
        function spread(a, k, c,   i, lo, hi) {
            lo = hi = a[k, 1]
            for (i = 2; i <= c; i++) { if (a[k, i] < lo) lo = a[k, i]; if (a[k, i] > hi) hi = a[k, i] }
            return lo ? 100 * (hi - lo) / med(a, k, c) : 0
        }
        END {
            printf "%-17s %10s %7s %10s %7s %7s %9s %s\n", "job", "Flaminio", "spread", "raw", "spread", "share", "p99 (us)", "queue thread CPU %"
            split("randread-4k-qd1 randread-4k-qd32 read-1m-qd8", order, " ")
            for (o = 1; o <= 3; o++) {
                j = order[o]; f = j "\tflaminio"; r = j "\traw"
                if (!(j in jobs)) continue
                metric = (j ~ /1m/) ? "bw" : "v"
                if (metric == "bw") { fm = med(bw, f, n[f]); rm = med(bw, r, n[r]); fs = spread(bw, f, n[f]); rs = spread(bw, r, n[r]); unit = " MiB/s" }
                else { fm = med(v, f, n[f]); rm = med(v, r, n[r]); fs = spread(v, f, n[f]); rs = spread(v, r, n[r]); unit = "" }
                flag = (fs > 10 || rs > 10) ? "  UNSTABLE (spread > 10%)" : ""
                printf "%-17s %10d %6.1f%% %10d %6.1f%% %6.0f%% %9d %s%s%s\n", j, fm, fs, rm, rs, 100 * fm / rm, med(p99, f, n[f]), q[f], unit, flag
            }
        }' "$1"
}

# --- Deleting volumes (docs/issues/14) ---

# Every data node: the data VMs, and fl-c once it is created.
data_vms() {
    if [[ -f $LOCAL_STATE_DIR/$VM_C/created ]]; then echo "$(vms_of all) $VM_C"; else vms_of all; fi
}

# A volume or node id (domain.ValidID): ids go into remote commands and control socket lines.
valid_id() { [[ $1 =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]]; }

# Canonical lowercase UUID, as enroll-store --operation requires.
valid_uuid() {
    [[ $1 =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ &&
        $1 != 00000000-0000-0000-0000-000000000000 ]]
}

# A SHA-256 digest in lowercase hex.
valid_sha256() { [[ $1 =~ ^[0-9a-f]{64}$ ]]; }

# The SHA-256 of stdin, in hex, on Linux or macOS.
sha256() { if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi | cut -d' ' -f1; }

# Node names of one chunk: identity refs after activation, otherwise the legacy name arrays.
# GetVolume JSON is protojson, so the fields are replicaRefs/isrRefs.
chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
chunk_isr_nodes='if ((.isrRefs // []) | length) > 0 then [.isrRefs[].node] else (.isr // []) end'

# etcdctl on fl-a, as the etcd member identity. KEY is a /flaminio/v1/ path.
etcd_meta() {
    local key=$1
    [[ $key == /flaminio/v1/* && $key != *[$' \t\n']* ]] || die "invalid metadata key"
    vssh "$VM_A" "sudo etcdctl --cacert /etc/flaminio/pki/etcd-ca.crt --cert /etc/flaminio/pki/etcd.crt \
        --key /etc/flaminio/pki/etcd.key --endpoints=https://$VM_A_WG:2379 --command-timeout=5s \
        get $(printf %q "$key") -w json"
}

etcd_meta_prefix() {
    local prefix=$1
    [[ $prefix == /flaminio/v1/*/ && $prefix != *[$' \t\n']* ]] || die "invalid metadata prefix"
    vssh "$VM_A" "sudo etcdctl --cacert /etc/flaminio/pki/etcd-ca.crt --cert /etc/flaminio/pki/etcd.crt \
        --key /etc/flaminio/pki/etcd.key --endpoints=https://$VM_A_WG:2379 --command-timeout=5s \
        get $(printf %q "$prefix") --prefix --keys-only"
}

hex_operation_uuid() {
    local hex=$1
    [[ $hex =~ ^[0-9a-f]{32}$ && $hex != 00000000000000000000000000000000 ]] || return 1
    printf '%s-%s-%s-%s-%s\n' "${hex:0:8}" "${hex:8:4}" "${hex:12:4}" "${hex:16:4}" "${hex:20:12}"
}

b64_to_hex() {
    python3 -c 'import base64, sys
raw = base64.b64decode(sys.argv[1], validate=True)
assert len(raw) == 32
print(raw.hex())' "$1"
}

# True when the identity inventory prefixes hold no records.
identity_inventory_empty() {
    local prefix keys
    for prefix in nodes/ volumes/ create-plans/ chunks/ tombstones/ tombstone-refs/ store-lifetime/ replica-gate/ tombstone-index/ create-roots/; do
        keys=$(etcd_meta_prefix "/flaminio/v1/$prefix") || die "cannot list metadata $prefix"
        [[ -z ${keys//[$'\n\r\t ']/} ]] || return 1
    done
}

# Activate an empty metadata database. Existing records need the administrator enroll-store path.
ensure_identity_active() {
    local raw mode rev op evidence binary out state count gen inv ver steps=0
    raw=$(etcd_meta /flaminio/v1/identity-mode) || die "cannot read identity mode from etcd"
    if [[ $(jq '.kvs // [] | length' <<<"$raw") == 0 ]]; then
        op=$(python3 -c 'import uuid; print(uuid.uuid4())')
        valid_uuid "$op" || die "cannot make an enrollment operation id"
        evidence=$(printf %s 'flaminio-lab-empty-cluster-enrollment' | sha256)
        binary=$(printf %s 'flaminio-lab-empty-cluster-binaries' | sha256)
        if ! valid_sha256 "$evidence" || ! valid_sha256 "$binary"; then
            die "cannot hash enrollment evidence"
        fi
        metactl "$VM_A" "$VM_A" enroll-store begin --operation "$op" \
            --evidence-sha256 "$evidence" --binary-inventory-sha256 "$binary" \
            --expected-mode-revision 0 --active-profiles 0 >/dev/null 2>&1 || true
        raw=$(etcd_meta /flaminio/v1/identity-mode) || die "cannot read identity mode from etcd"
    fi
    mode=$(jq -r '.kvs[0].value' <<<"$raw" | python3 -c 'import base64, json, sys
print(json.loads(base64.b64decode(sys.stdin.read())).get("mode", ""))')
    rev=$(jq -r '.kvs[0].mod_revision' <<<"$raw")
    [[ $rev =~ ^[0-9]+$ ]] || die "identity mode has no revision"
    case "$mode" in
        ACTIVE) return 0 ;;
        LEGACY | ENROLLING) ;;
        *) die "identity mode is '$mode': enroll-store is required before create, attach or nodes" ;;
    esac
    evidence=$(printf %s 'flaminio-lab-empty-cluster-enrollment' | sha256)
    binary=$(printf %s 'flaminio-lab-empty-cluster-binaries' | sha256)
    if ! valid_sha256 "$evidence" || ! valid_sha256 "$binary"; then
        die "cannot hash enrollment evidence"
    fi
    if [[ $mode == ENROLLING ]]; then
        op=$(hex_operation_uuid "$(jq -r '.kvs[0].value' <<<"$raw" | python3 -c 'import base64, json, sys
print(json.loads(base64.b64decode(sys.stdin.read())).get("operation") or "")')") ||
            die "enrollment operation is not a UUID"
    else
        identity_inventory_empty ||
            die "metadata already holds nodes or volumes: run the administrator enroll-store steps in docs/lab.md"
        op=$(python3 -c 'import uuid; print(uuid.uuid4())')
        valid_uuid "$op" || die "cannot make an enrollment operation id"
        out=$(metactl "$VM_A" "$VM_A" enroll-store begin --operation "$op" \
            --evidence-sha256 "$evidence" --binary-inventory-sha256 "$binary" \
            --expected-mode-revision "$rev" --active-profiles 0) ||
            die "enroll-store begin failed"
        rev=$(jq -r .revision <<<"$out")
        [[ $rev =~ ^[0-9]+$ ]] || die "enroll-store begin returned no revision"
    fi
    valid_uuid "$op" || die "invalid enrollment operation"
    log "activating identity mode for an empty cluster (operation $op)"
    while true; do
        steps=$((steps + 1))
        ((steps <= 64)) || die "enrollment did not finish"
        out=$(metactl "$VM_A" "$VM_A" enroll-store status --operation "$op") || die "enroll-store status failed"
        rev=$(jq -r .revision <<<"$out")
        state=$(jq -r '.status.state // 0' <<<"$out")
        count=$(jq -r '.status.inventoryCount // 0' <<<"$out")
        [[ $rev =~ ^[0-9]+$ && $state =~ ^[0-9]+$ && $count =~ ^[0-9]+$ ]] || die "enroll-store status is not readable"
        ((count == 0)) ||
            die "enrollment inventory is not empty: run the administrator enroll-store steps in docs/lab.md"
        case "$state" in
            1)
                out=$(metactl "$VM_A" "$VM_A" enroll-store inventory --operation "$op" \
                    --expected-revision "$rev" --limit 16) || die "enroll-store inventory failed"
                ;;
            2)
                out=$(metactl "$VM_A" "$VM_A" enroll-store verify --operation "$op" \
                    --expected-revision "$rev" --limit 16) || die "enroll-store verify failed"
                ;;
            3)
                out=$(metactl "$VM_A" "$VM_A" enroll-store verify --operation "$op" \
                    --expected-revision "$rev" --limit 16) || die "enroll-store verify failed"
                ;;
            4)
                gen=$(jq -r '.status.inventoryGeneration' <<<"$out")
                inv=$(b64_to_hex "$(jq -r '.status.inventoryDigest' <<<"$out")") || die "inventory digest"
                ver=$(b64_to_hex "$(jq -r '.status.verifyDigest' <<<"$out")") || die "verify digest"
                if ! [[ $gen =~ ^[0-9]+$ ]] || ! valid_sha256 "$inv" || ! valid_sha256 "$ver" ||
                    ! valid_sha256 "$binary"; then
                    die "activation digests are incomplete"
                fi
                metactl "$VM_A" "$VM_A" enroll-store activate --operation "$op" \
                    --expected-revision "$rev" --inventory-generation "$gen" \
                    --inventory-sha256 "$inv" --verify-sha256 "$ver" \
                    --binary-inventory-sha256 "$binary" >/dev/null || die "enroll-store activate failed"
                log "identity mode ACTIVE"
                return 0
                ;;
            5) return 0 ;;
            *) die "unexpected enrollment state $state" ;;
        esac
    done
}

# A metadata service error that passes, as control/csi/meta.go retries it: Unavailable (an etcd
# election), DeadlineExceeded, Canceled. transient ERRORS.
transient() {
    [[ $1 == *"code = Unavailable"* || $1 == *"code = DeadlineExceeded"* || $1 == *"code = Canceled"* ]]
}

# Stops with ssh's 255, a lost connection, so that a campaign resumes: lost VM.
lost() {
    if [[ $1 == "$VM_C" && -f $LOCAL_STATE_DIR/$VM_C/created ]]; then
        warn "lost the connection to $1: its VM may be off"
    else
        warn "lost the connection to $1"
    fi
    exit 255
}

# Runs metactl as the lab administrator on fl-a: its output in META_OUT, its errors in META_ERR,
# its status returned (255: ssh lost its connection).
meta_try() {
    local err rc=0
    err=$(mktemp)
    META_OUT=$(metactl "$VM_A" "$VM_A" "$@" 2>"$err") || rc=$?
    META_ERR=$(<"$err")
    rm -f "$err"
    return "$rc"
}

# meta_try, retrying a transient error for at most 30 s.
meta_retry() {
    local rc raced start=$SECONDS
    while true; do
        rc=0 raced=0
        meta_try "$@" || rc=$?
        # The listing of the tombstones gives up when one is confirmed meanwhile.
        [[ $1 != tombstones || $META_ERR != *"code = Aborted"* ]] || raced=1
        if ((rc == 0 || rc == 255)) || ! { ((raced)) || transient "$META_ERR"; } || ((SECONDS - start >= 30)); then
            return "$rc"
        fi
        sleep 2
    done
}

# A failed metactl call: meta_failed WHAT ERRORS. A flaminio-meta older than the command asks for
# make meta-up.
meta_failed() {
    [[ $2 != *"unknown command"* ]] || die "$1: the flaminio-meta on $VM_A does not have it: make meta-up"
    die "$1: $2"
}

# volume_nodes VOLUME: where delete_volume detaches VOLUME, and which nodes must run. Every data VM, and the
# physical nodes where it is attached, or has replicas or pending deletions; if it is on physical
# nodes alone, only those: the VMs' nodes, which #83 refuses to start, hold nothing of it. With no
# record and no tombstone, the physical members, if there are any, for the same reason.
volume_nodes() {
    local vol=$1 phys nodes node rc=0 on_vm=0 on_phys=()
    phys=$(phys_members)
    meta_retry get "$vol" || rc=$?
    ((rc != 255)) || lost "$VM_A"
    if ((rc == 0)); then
        nodes=$(jq -r "[.volume | (.target // empty | select(. != \"\")), (.chunks[] | $chunk_replica_nodes | .[])] | unique | .[]" <<<"$META_OUT") ||
            die "reading $vol's replicas failed"
    else
        [[ $META_ERR == *"code = NotFound"* ]] || meta_failed "get $vol" "$META_ERR"
        rc=0
        meta_retry tombstones || rc=$?
        ((rc != 255)) || lost "$VM_A"
        ((rc == 0)) || meta_failed tombstones "$META_ERR"
        nodes=$(pending_for "$vol") || die "reading $vol's tombstone failed"
    fi
    for node in $nodes; do
        if is_phys "$node"; then
            [[ " $phys " == *" $node "* ]] ||
                die "$vol is on $node, which is no member of this lab here ($LOCAL_STATE_DIR/phys/$node/member): nothing deleted"
            on_phys+=("$node")
        else
            on_vm=1
        fi
    done
    if ((on_vm == 1)); then
        echo "$(data_vms) ${on_phys[*]}"
    elif ((${#on_phys[@]} > 0)); then
        echo "${on_phys[*]}"
    else
        echo "${phys:-$(data_vms)}"
    fi
}

# volume_detach VOLUME NODE: node.sh detach, on a physical node with its containers checked.
volume_detach() {
    local vol=$1 node=$2 guarded=()
    ! is_phys "$node" || guarded=(phys_checked "$node" "the detach of $vol")
    ENV_VARS=$(guest_env "VOLUME=$vol") "${guarded[@]}" run_on_member "$node" "$SCRIPTS/guest/node.sh" detach </dev/null
}

# detach_all VOLUME [NODES]: detaches VOLUME on NODES (every data VM), and prints those whose node
# is not running.
detach_all() {
    local vol=$1 nodes=${2:-} vm out rc
    [[ -n $nodes ]] || nodes=$(data_vms)
    for vm in $nodes; do
        rc=0
        out=$(volume_detach "$vol" "$vm") || rc=$?
        case "$rc $out" in
            "0 detached" | "0 not attached") ;;
            "3 not running") echo "$vm" ;;
            255*) lost "$vm" ;;
            *) die "detach $vol on $vm: ${out:-exit $rc}" ;;
        esac
    done
}

# delete_volume VOLUME [FORMAT_NODE]: deletes VOLUME, and waits TOMBSTONE_WAIT seconds (120) for its
# tombstone to go: the data plane of each node that holds a copy, fl-c's too, sweeps it, deletes
# the copies and confirms (docs/issues/13, S13). A stopped node is started first, as a stopped one does
# not sweep; a stopped physical node is refused. FORMAT_NODE, the campaign's node, may have a raw disk: it
# is started formatted, unless its store still has copies to delete, of any volume: a formatted one could
# never confirm them.
# Callers run it before stopping or formatting a node.
# It exits 255 when ssh loses its connection (a campaign resumes), 1 on any other stop, and when a
# server's containers cannot be checked after a step (phys_checked); RERUN is the command to run
# again after a stop.
delete_volume() {
    local vol=$1 format=${2:-} nodes stopped vm rc start pending="" owed
    valid_id "$vol" || die "'$vol' is not a volume id"
    nodes=$(volume_nodes "$vol") || return
    # Detached everywhere, before the metadata service forgets where it is attached.
    stopped=$(detach_all "$vol" "$nodes") || return
    for vm in $stopped; do
        ! is_phys "$vm" || die "$vm: its node is not running, so $vol's replicas there cannot be deleted; nothing deleted. Start it (scripts/lab.sh phys node-up $vm), then run again: ${RERUN:-the interrupted command}"
    done
    rc=0
    meta_retry delete "$vol" || rc=$?
    ((rc != 255)) || lost "$VM_A"
    ((rc == 0)) || [[ $META_ERR == *"code = NotFound"* ]] || meta_failed "delete $vol" "$META_ERR"
    for vm in $stopped; do
        log "$vm: its node is not running; starting it, to delete $vol's replicas there"
        owed=""
        if [[ $vm == "$format" ]]; then owed=$(owed_by "$vm") || return; fi
        rc=0
        if [[ $vm == "$format" && -z $owed ]]; then
            FORMAT=1 cmd_node up "$vm" >/dev/null || rc=$?
        elif [[ $vm == "$VM_C" ]]; then
            FORMAT=0 ensure_node_c || rc=$?
        else
            FORMAT=0 cmd_node up "$vm" >/dev/null || rc=$?
        fi
        ((rc != 255)) || lost "$vm"
        ((rc == 0)) || [[ -z $owed ]] ||
            die "starting $vm's node failed (exit $rc), and its store still has copies to delete: ${owed//$'\n'/, }.
    If its disk is raw, that store is gone and can never confirm: those ids and chunks wait for it for good, or until $vm is failed, not alive, and forgotten (flaminio-meta fail-node $vm REASON, then forget $vm REASON), after which it needs a new id (docs/lab.md).
    Otherwise fix it, then run again: ${RERUN:-the interrupted command}"
        ((rc == 0)) || die "starting $vm's node failed (exit $rc): fix it, then run again: ${RERUN:-the interrupted command}"
    done
    start=$SECONDS
    while true; do
        rc=0
        meta_try tombstones || rc=$?
        if ((rc == 0)); then
            pending=$(pending_for "$vol") || die "reading the tombstones, waiting for $vol's to go, failed"
            [[ -n $pending ]] || {
                log "$vol deleted: the tombstones list no node that still has copies of it (they list only the stores that the nodes have now: if one was formatted or lost meanwhile, the id stays taken: docs/lab.md)"
                return 0
            }
        elif ((rc != 255)) && ! transient "$META_ERR"; then
            # Only a lost connection or a transient error is retried.
            meta_failed tombstones "$META_ERR"
        fi
        ((SECONDS - start < ${TOMBSTONE_WAIT:-120})) || break
        sleep 5
    done
    ((rc != 255)) || lost "$VM_A"
    ((rc == 0)) || warn "the last listing of the tombstones failed: $META_ERR"
    die "$vol still pending for ${pending:-(unknown: the last listing failed)} after ${TOMBSTONE_WAIT:-120} s: a node deletes its copies, and confirms, only while its data plane runs.
    Start it (make node-up; $VM_C: make data-node-up; a server: scripts/lab.sh phys node-up NODE), then run again: ${RERUN:-the interrupted command}
    Only for a node gone for good, never for one that may come back: flaminio-meta fail-node NODE REASON, then forget NODE REASON (docs/lab.md)"
}

# pending_for VOLUME: the nodes its tombstone waits for, from the listing in META_OUT.
pending_for() {
    jq -r --arg v "$1" '[.tombstones // [] | .[] | select(.volume == $v) | .pending // [] | .[]] | unique | join(" ")' <<<"$META_OUT"
}

# owed_by NODE [VOLUME]: the copies that NODE's store still has to delete, of volumes other than VOLUME, one
# line a volume: "ID (deleted)", "ID (moved away)". Its data plane does it, while it runs. A store
# formatted before that never confirms: the id, or the chunk's place for a release, stays taken. What
# waits for an earlier store of NODE, gone already, is not counted, only told; if NODE's present
# store is not known, everything is counted. OLD_TOLD=1: they were told already.
owed_by() {
    local node=$1 but=${2:-} id ids rc=0 store out old=()
    meta_retry tombstones || rc=$?
    ((rc != 255)) || lost "$VM_A"
    ((rc == 0)) || meta_failed tombstones "$META_ERR"
    jq -r --arg n "$node" --arg but "$but" '.tombstones // [] | .[] | select(.volume != $but and (.pending // [] | index($n))) | "\(.volume) (deleted)"' \
        <<<"$META_OUT" || die "reading the tombstones failed"
    meta_retry nodes || rc=$?
    ((rc != 255)) || lost "$VM_A"
    ((rc == 0)) || meta_failed nodes "$META_ERR"
    store=$(jq -r --arg n "$node" '.nodes // [] | .[] | select(.id == $n) | .storeUuid // ""' <<<"$META_OUT") || die "reading the nodes failed"
    meta_retry volumes || rc=$?
    ((rc != 255)) || lost "$VM_A"
    ((rc == 0)) || meta_failed volumes "$META_ERR"
    ids=$(jq -r '.ids // [] | .[]' <<<"$META_OUT") || die "reading the volumes failed"
    for id in $ids; do
        valid_id "$id" || die "invalid volume id in metadata listing"
        [[ $id != "$but" ]] || continue
        rc=0
        meta_retry get "$id" || rc=$?
        ((rc != 255)) || lost "$VM_A"
        if ((rc != 0)); then
            [[ $META_ERR == *"code = NotFound"* ]] && continue # deleted since the listing
            meta_failed "get $id" "$META_ERR"
        fi
        out=$(jq -r --arg n "$node" --arg s "$store" '[.volume.chunks[] | .releasedRefs // [] | .[] | select(.node == $n)
            | if $s == "" or (.deviceUuid // $s) == $s then "now" else "old" end] | unique | join(" ")' <<<"$META_OUT") || die "reading $id's record failed"
        [[ $out != *now* ]] || echo "$id (moved away)"
        [[ $out != *old* ]] || old+=("$id")
    done
    ((${#old[@]} == 0)) || [[ -n ${OLD_TOLD:-} ]] || warn "copies of ${old[*]} wait for an earlier store of $node, which is gone: not counted (only flaminio-meta forget clears them; deleting the volume leaves its id taken: docs/lab.md)"
}

# --- Writes, by the rules of docs/performance-plan.md (W1–W3) ---

# W1: the empty state, before every write run. The data disk is discarded in the guest (QEMU
# punches holes in the image), the host trims its filesystem and preallocates the image again,
# then everything rests for IDLE seconds and the caches are dropped. For Flaminio, the store is
# then formatted and a fresh 16 GiB volume created (RF replicas, one on NODE) and attached.
# Every reset formats NODE's store and starts it again (write_volume), even after a raw run: so
# wbench is deleted first, while NODE still holds its replicas, and nothing else may be there.
write_reset() {
    local node=$1 side=$2 rf=$3 host env
    host=$(vmvar "$node" HOST) || return
    env=$(node_env "$node") || return
    ENV_VARS=$env run_on_vm "$node" "$SCRIPTS/guest/node.sh" clock-check >/dev/null || return
    # A connection lost mid-run can leave fio running in the VM.
    vssh "$node" 'set -e; sudo pkill -x fio || test "$?" -eq 1
        while true; do
            rc=0; pgrep -x fio >/dev/null || rc=$?
            case $rc in 0) sleep 1 ;; 1) break ;; *) exit "$rc" ;; esac
        done' || return
    delete_wbench "$node" || return
    cmd_node down "$(vms_of "$node")" >/dev/null || return
    run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" discard 2>/dev/null || return
    ENV_VARS="IMAGE=$LIBVIRT_POOL_PATH/$node-data.img" run_on_host "$host" "$SCRIPTS/host/reset-disk.sh" reset || return
    sleep "${IDLE:-300}" || return
    host_drop_caches "$node" || return
    if [[ $side == flaminio ]]; then write_volume "$node" "$rf" || return; fi
    return 0
}

# Before NODE's store is formatted: wbench deleted, with its copies on every data node (delete_volume), so that
# its id is free, and their space; and nothing else left for that store to delete, of a volume deleted or
# moved since the campaign's start.
delete_wbench() {
    local node=$1 owed start told=""
    delete_volume wbench "$node" || return
    start=$SECONDS
    while true; do
        owed=$(OLD_TOLD=$told owed_by "$node") || return
        told=1
        [[ -n $owed ]] || return 0
        ((SECONDS - start < ${TOMBSTONE_WAIT:-120})) ||
            die "$node still has copies to delete after ${TOMBSTONE_WAIT:-120} s: ${owed//$'\n'/, }; formatted now, it could never confirm them. Its data plane deletes them while it runs, and a volume that is attached there once it is detached. Then run again: ${RERUN:-the interrupted command}"
        sleep 5
    done
}

# A freshly formatted store on NODE, and a new 16 GiB volume wbench (RF replicas, one on NODE)
# attached there. Placement drops a preferred node that is not alive: wbench is created once
# NODE's heartbeat is in, and every chunk must have a replica there.
write_volume() {
    local node=$1 rf=$2 out rc start=$SECONDS
    FORMAT=1 cmd_node up "$(vms_of "$node")" >/dev/null || return
    while true; do
        rc=0
        meta_try nodes || rc=$?
        ((rc != 255)) || lost "$VM_A"
        # A transient error is retried within the wait; anything else stops.
        if ((rc == 0)); then
            jq -e --arg n "$node" 'any(.nodes // [] | .[]; .id == $n and .alive)' <<<"$META_OUT" >/dev/null || rc=$?
            ((rc == 0)) && break
            ((rc == 1)) || die "reading the nodes failed (jq exit $rc)"
        elif ! transient "$META_ERR"; then
            meta_failed nodes "$META_ERR"
        fi
        ((SECONDS - start < 60)) || die "$node is not alive in the metadata service 60 s after its node started"
        sleep 2
    done
    out=$(metactl "$VM_A" "$VM_A" create wbench 16G "$rf" 1 256M "$node") || return
    jq -e --arg n "$node" "all(.volume.chunks[]; $chunk_replica_nodes | index(\$n))" <<<"$out" >/dev/null ||
        die "wbench has chunks without a replica on $node: $(jq -c "[.volume.chunks[] | $chunk_replica_nodes | join(\"+\")] | unique" <<<"$out")"
    attach_wbench "$node"
}

attach_wbench() {
    local node=$1 env
    run_on_vm "$node" "$SCRIPTS/guest/node.sh" challenge >/dev/null || return
    metactl "$VM_A" "$VM_A" attach wbench "$node" >/dev/null || return
    env=$(node_env "$node") || return
    ENV_VARS="VOLUME=wbench $env" run_on_vm "$node" "$SCRIPTS/guest/node.sh" attach >/dev/null
}

# The integrity check after each Flaminio run (the plan's second run, for writes): fio writes
# the volume with a checksum in every block and reads it back; then the node restarts, which
# replays the store's journal, on the verify path (no zero copy: every read is checked against
# the store's checksums too), and fio checks the random writes again. Any error stops the
# campaign.
#
# Returns 0 if the data checked out, 1 if fio or the checksums found an error, and 2 if the check
# did not complete (a lost connection, a node that did not come back). It runs where `set -e` is
# ignored (its caller tests it), so every step checks its own status.
write_integrity() {
    local node=$1 since bad status dev
    since=$(vssh "$node" "date '+%Y-%m-%d %H:%M:%S'") || return 2
    dev=$(node_device "$node" wbench) || return 2
    run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" integrity-write "$dev" 16G || {
        status=$?
        ((status == 1)) && return 1 # fio's check failed (bench-writes.sh exits 1 only then)
        return 2
    }
    ENV_VARS="VOLUME=wbench" run_on_vm "$node" "$SCRIPTS/guest/node.sh" detach >/dev/null 2>&1 || true
    cmd_node down "$(vms_of "$node")" >/dev/null || return 2
    ZERO_COPY=0 cmd_node up "$(vms_of "$node")" >/dev/null || return 2
    attach_wbench "$node" || return 2
    dev=$(node_device "$node" wbench) || return 2
    run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" integrity-read "$dev" 16G || {
        status=$?
        ((status == 1)) && return 1
        return 2
    }
    bad=$(vssh "$node" "sudo journalctl -u flaminio-node --since '$since' -o cat | grep -c -i -E 'local read failed|checksum' || true") ||
        return 2
    [[ $bad =~ ^[0-9]+$ ]] || return 2
    echo "  Flaminio checksum failures: $bad"
    ((bad == 0)) || return 1
}

# bench-writes with RETRIES: a campaign cut off (by a lost connection) is resumed, at most
# RETRIES times. A failed integrity check is never retried.
cmd_bench_writes_retrying() {
    local dir try
    dir=${RESUME:-$LOCAL_STATE_DIR/bench/writes-rf${RF:-1}-$(date +%Y%m%dT%H%M%S)}
    for try in $(seq 0 "$RETRIES"); do
        ((try > 0)) && { warn "campaign cut off; resuming in 2 minutes (retry $try of $RETRIES)"; sleep 120; }
        local status=0
        RESUME=$dir RETRIES=0 "$0" bench-writes || status=$?
        ((status == 0)) && return 0
        [[ -e $dir/INTEGRITY_FAILED ]] && die "integrity check failed: see $dir/integrity.txt"
        # 255: ssh lost its connection. Anything else is a real failure.
        ((status == 255)) || die "campaign failed (exit $status): resume with RESUME=$dir"
    done
    die "campaign still cut off after $RETRIES retries: resume with RESUME=$dir"
}

# After the fresh round, on both sides: the whole disk written once, then (Flaminio) a store
# formatted again on it. The lab's disks are files: after the reset, the host's first write to
# each block costs 3-4x more (its filesystem converts unwritten extents; measured 145 against
# 460 MB/s for 1M writes at QD1). The raw side rewrites one span, while the store allocates
# over the whole disk, so without this its steady state would keep paying for first writes.
write_whole() {
    local node=$1 side=$2 rf=$3 env
    if [[ $side == flaminio ]]; then
        env=$(node_env "$node") || return
        ENV_VARS=$env run_on_vm "$node" "$SCRIPTS/guest/node.sh" clock-check >/dev/null || return
        delete_wbench "$node" || return
        cmd_node down "$(vms_of "$node")" >/dev/null || return
    fi
    run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" whole || return
    if [[ $side == flaminio ]]; then write_volume "$node" "$rf" || return; fi
    return 0
}

# W3 B: the network between NODE and the other data nodes, measured in the same campaign, at
# its start and end: TCP throughput both ways (iperf3, 10 s each) and the round-trip time, over
# the overlay the replicas use.
write_network() {
    local node=$1 when=$2 peer vm ip up down rtt
    for peer in $(vms_of all) "$VM_C"; do
        [[ $peer == "$node" ]] && continue
        ip=$(vmvar "$peer" WG)
        for vm in "$node" "$peer"; do
            vssh "$vm" 'command -v iperf3 >/dev/null || sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq iperf3 >/dev/null 2>&1'
        done
        vssh "$peer" "iperf3 -s -1 -D -B $ip" && sleep 1
        up=$(vssh "$node" "iperf3 -c $ip -t 10 -J" | jq '.end.sum_received.bits_per_second / 8e6 | floor')
        vssh "$peer" "iperf3 -s -1 -D -B $ip" && sleep 1
        down=$(vssh "$node" "iperf3 -c $ip -t 10 -R -J" | jq '.end.sum_received.bits_per_second / 8e6 | floor')
        rtt=$(vssh "$node" "LC_ALL=C ping -c 50 -i 0.2 -q $ip" | awk -F/ '/^rtt/ {sub(/ ms$/, "", $7); print $5 " ms avg, " $7 " ms mdev"}')
        printf '%s %s -> %s: %s MB/s out, %s MB/s in, RTT %s\n' "$when" "$node" "$peer" "$up" "$down" "$rtt"
    done
}

# A write job's measure, from its TSV row: MiB/s for large writes, otherwise IOPS (reads
# included, for the mixed job).
write_metric() {
    if [[ $1 == 1m ]]; then cut -f3 <<<"$2"; else awk -F'\t' '{print $2 + $6}' <<<"$2"; fi
}

# Steady state (SNIA PTS-style): the last 5 rounds within ±10% of their mean, and the best-fit
# line's change across them within 10% of the mean. Prints the mean if steady, nothing if not.
steady_mean() {
    tail -5 | awk '{v[NR] = $1; s += $1} END {
        if (NR < 5) exit
        m = s / NR; lo = hi = v[1]
        for (i = 1; i <= NR; i++) { if (v[i] < lo) lo = v[i]; if (v[i] > hi) hi = v[i]; sx += i; sxx += i * i; sxy += i * v[i] }
        slope = (NR * sxy - sx * s) / (NR * sxx - sx * sx)
        if (hi - m <= 0.1 * m && m - lo <= 0.1 * m && (slope * (NR - 1) < 0 ? -slope * (NR - 1) : slope * (NR - 1)) <= 0.1 * m) printf "%d", m
    }'
}

# W2–W3: NODE (fl-b), RF (1: the volume on NODE's own disk, against raw O_DSYNC; 2: a second
# replica elsewhere), REPS (3), IDLE (300 s), ROUND (60 s), MAX_ROUNDS (12), JOBS (a regex over
# the job names), QUEUES (ublk queues, 1), NUMJOBS (fio jobs on both sides, 1). NODE's disk is
# formatted at every reset: a volume other than wbench and $VOL with a replica there stops the
# campaign at its start, and $VOL is deleted (write_start).
cmd_bench_writes() {
    valid_id "$VOL" || die "invalid volume id"
    local node rf=${RF:-1} reps=${REPS:-3} round=${ROUND:-60} max=${MAX_ROUNDS:-12} filter=${JOBS:-.}
    local queues=${QUEUES:-1} jobs=${NUMJOBS:-1}
    local dir raw spec name rw bs qd mix r side dev k row mean fresh w0 w1 c0 c1 bytes
    node=$(vms_of "${NODE:-b}")
    ENV_VARS=$(node_env "$node") run_on_vm "$node" "$SCRIPTS/guest/node.sh" clock-check >/dev/null
    dir=${RESUME:-$LOCAL_STATE_DIR/bench/writes-rf$rf-q$queues-jobs$jobs-$(date +%Y%m%dT%H%M%S)}
    mkdir -p "$dir"
    raw=$(run_on_vm "$node" "$SCRIPTS/guest/bench-reads.sh" disk)
    # What to run again after a deletion that did not end (delete_volume).
    local RERUN="RESUME=$dir make bench-writes (with the same settings)"
    write_start "$node"
    metactl "$VM_A" "$VM_A" undrain "$node" >/dev/null 2>&1 || true
    # QUEUES reaches write_volume → node_env for every Flaminio reset in this campaign.
    export QUEUES=$queues
    log "$node, RF $rf, $queues queue(s), $jobs fio job(s), $reps repetitions, $round s rounds (steady: 5 within ±10%, at most $max), idle ${IDLE:-300} s after each reset"
    ((rf > 1)) && write_network "$node" before | tee -a "$dir/network.txt"
    [[ -e $dir/INTEGRITY_FAILED ]] && die "$dir: an integrity check failed; not resuming"
    if [[ -n ${RESUME:-} && -f $dir/runs.tsv ]]; then
        # Runs already recorded are skipped; the rounds of the run that was cut off are dropped.
        log "resuming $dir: $(($(wc -l <"$dir/runs.tsv") - 1)) runs done"
        awk -F'\t' 'NR == FNR { done[$1 FS $2 FS $3] = 1; next } FNR == 1 || done[$1 FS $2 FS $3]' \
            "$dir/runs.tsv" "$dir/rounds.tsv" >"$dir/.rounds" && mv "$dir/.rounds" "$dir/rounds.tsv"
    else
        printf 'rep\tside\tjob\tphase\tround\tIOPS\tMiB/s\tp50\tp99\tread_IOPS\n' >"$dir/rounds.tsv"
        printf 'rep\tside\tjob\tfresh\tsteady\trounds\tclient_bytes\tdisk_bytes\tdrive_bytes\ttemp\n' >"$dir/runs.tsv"
    fi
    for spec in "randwrite-4k-qd1 randwrite 4k 1 -" "randwrite-4k-qd32 randwrite 4k 32 -" \
        "write-1m-qd8 write 1m 8 -" "randrw-70-30-4k-qd32 randrw 4k 32 70"; do
        read -r name rw bs qd mix <<<"$spec"
        [[ $name =~ $filter ]] || continue
        [[ $mix == - ]] && mix=""
        for r in $(seq 1 "$reps"); do
            for side in raw flaminio; do
                if awk -F'\t' -v k="$r\t$side\t$name" '$1 FS $2 FS $3 == k { found = 1 } END { exit !found }' "$dir/runs.tsv"; then
                    continue
                fi
                rm -f "$dir/.disk"
                write_reset "$node" "$side" "$rf"
                if [[ $side == raw ]]; then dev=$raw; else dev=$(node_device "$node" wbench); fi
                row=$(run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" job "$dev" 16G "$name" "$rw" "$bs" "$qd" "$round" /tmp/bench-w.json "$mix" "$jobs")
                fresh=$(write_metric "$bs" "$row")
                printf '%s\t%s\t%s\tfresh\t0\t%s\n' "$r" "$side" "$name" "$row" | cut -f1-4,5,7- >>"$dir/rounds.tsv"
                write_whole "$node" "$side" "$rf"
                [[ $side == raw ]] || dev=$(node_device "$node" wbench)
                run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" precondition "$dev" 16G
                # The drive works off the whole-disk write and the preconditioning in the
                # background, and does so only when idle: under load, it stays slow for more than
                # 20 minutes (4K QD1: 275 IOPS against 460), while 5 minutes idle restore it.
                sleep "${SETTLE:-300}"
                read -r c0 _ <<<"$(ENV_VARS="IMAGE=$LIBVIRT_POOL_PATH/$node-data.img" run_on_host "$(vmvar "$node" HOST)" "$SCRIPTS/host/reset-disk.sh" counters)"
                : >"$dir/.window"
                bytes=0 mean=""
                for k in $(seq 1 "$max"); do
                    w0=$(run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" written)
                    row=$(run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" job "$dev" 16G "$name" "$rw" "$bs" "$qd" "$round" /tmp/bench-w.json "$mix" "$jobs")
                    w1=$(run_on_vm "$node" "$SCRIPTS/guest/bench-writes.sh" written)
                    write_metric "$bs" "$row" >>"$dir/.window"
                    bytes=$((bytes + $(vssh "$node" "jq '.jobs[0].write.io_bytes' /tmp/bench-w.json")))
                    echo "$(((w1 - w0) * 512))" >>"$dir/.disk"
                    printf '%s\t%s\t%s\tround\t%s\t%s\n' "$r" "$side" "$name" "$k" "$row" | cut -f1-5,7- >>"$dir/rounds.tsv"
                    mean=$(steady_mean <"$dir/.window")
                    [[ -n $mean ]] && break
                done
                local temp disk
                read -r c1 temp <<<"$(ENV_VARS="IMAGE=$LIBVIRT_POOL_PATH/$node-data.img" run_on_host "$(vmvar "$node" HOST)" "$SCRIPTS/host/reset-disk.sh" counters)"
                disk=$(awk '{s += $1} END {print s + 0}' "$dir/.disk")
                rm -f "$dir/.disk"
                # Recorded after the integrity check: a run cut off before it is run again.
                local result
                result=$(printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s' "$r" "$side" "$name" "$fresh" "${mean:-unsteady}" "$k" \
                    "$bytes" "$disk" "$(((c1 - c0) * 512000))" "$temp")
                log "  $name rep $r $side: fresh $fresh, steady ${mean:-not reached} after $k rounds (${temp} °C)"
                if [[ $side == flaminio ]]; then
                    local checked=0
                    { echo "$name rep $r"; write_integrity "$node"; } | tee -a "$dir/integrity.txt" || checked=$?
                    if ((checked == 1)); then
                        touch "$dir/INTEGRITY_FAILED"
                        die "integrity check of $name rep $r failed: see $dir/integrity.txt"
                    elif ((checked != 0)); then
                        echo "  (did not complete: run again)" >>"$dir/integrity.txt"
                        warn "integrity check of $name rep $r did not complete"
                        exit 255 # as a lost connection: the run is done again on resume
                    fi
                fi
                echo "$result" >>"$dir/runs.tsv"
            done
        done
    done
    ((rf > 1)) && write_network "$node" after | tee -a "$dir/network.txt"
    write_summary "$dir/runs.tsv" | tee "$dir/summary.txt"
    if [[ ${RESTORE:-1} == 0 ]]; then
        log "results in $dir ($node left as it is: RESTORE=0)"
        return
    fi

    write_restore "$node"
    log "results in $dir"
}

# The campaign's start (docs/issues/14, S6), before its first reset: NODE's disk is formatted at
# every reset, so a volume other than wbench and $VOL with a replica on NODE, or moving to or
# from it, stops the campaign, named, before anything is removed. Then $VOL, wherever it is, is
# deleted with its replicas, rather than drained (a drain can stall when the only other replicas
# are remote and resync does not finish). It also stops while NODE has copies of another volume to
# delete, which its formatted store could never confirm. A volume being created is not listed: the
# check of the replicas holds at the start only; that of the copies to delete is made before each format.
write_start() {
    local node=$1 id rc found=0 on=() ids owed line owing=()
    rc=0
    meta_retry volumes || rc=$?
    ((rc != 255)) || lost "$VM_A"
    ((rc == 0)) || meta_failed volumes "$META_ERR"
    ids=$(jq -r '.ids // [] | .[]' <<<"$META_OUT") || return
    for id in $ids; do
        valid_id "$id" || die "invalid volume id in metadata listing"
        rc=0
        meta_retry get "$id" || rc=$?
        ((rc != 255)) || lost "$VM_A"
        if ((rc != 0)); then
            [[ $META_ERR == *"code = NotFound"* ]] && continue # deleted since the listing
            meta_failed "get $id" "$META_ERR"
        fi
        if [[ $id == "$VOL" ]]; then
            found=1
        elif [[ $id != wbench ]]; then
            rc=0
            jq -e --arg n "$node" "any(.volume.chunks[]; ($chunk_replica_nodes) + [(.movingFromRef.node // .movingFrom // empty), (.movingToRef.node // .movingTo // empty)] | index(\$n))" \
                <<<"$META_OUT" >/dev/null || rc=$?
            case $rc in
                0) on+=("$id") ;;
                1) ;;
                *) die "reading $id's record failed (jq exit $rc)" ;;
            esac
        fi
    done
    ((${#on[@]} == 0)) ||
        die "$node holds replicas of ${on[*]}, and the campaign formats its disk: move them away (metactl drain) or delete them first"
    # The resets delete wbench, and wait for it.
    owed=$(owed_by "$node" wbench) || return
    while read -r line; do
        case $line in
            "") ;;
            "$VOL (deleted)") found=1 ;; # a deletion cut short: it goes on below
            "$VOL ("*) ;;
            *) owing+=("$line") ;;
        esac
    done <<<"$owed"
    ((${#owing[@]} == 0)) ||
        die "$node still has copies to delete: $(printf '%s, ' "${owing[@]}" | sed 's/, $//'); the campaign formats its disk, and it could then never confirm them. Its data plane deletes them within about 30 s while it runs (make node-up), and a volume that is attached there once it is detached: run again after that. If its disk is lost, see docs/lab.md, \"Formatting a node's store\""
    if ((found)); then
        log "removing $VOL before the write campaign ($node's disk will be reset)"
        delete_volume "$VOL" "$node" || return
    fi
}

# After the campaign: a clean store on NODE.
write_restore() {
    local node=$1
    log "restoring $node: a clean store"
    delete_wbench "$node" || return
    cmd_node down "$(vms_of "$node")" >/dev/null || return
    FORMAT=1 cmd_node up "$(vms_of "$node")" >/dev/null
}

# Per job: medians over the repetitions of the fresh and steady values, Flaminio's share of raw
# at steady state, and write amplification (bytes the guest wrote to the disk, and bytes the
# drive was given by its host, per byte the client wrote; the drive's count includes the host).
write_summary() {
    awk -F'\t' 'NR > 1 {
            k = $3 "\t" $2; n[k]++; f[k, n[k]] = $4; st[k, n[k]] = ($5 == "unsteady") ? -1 : $5
            cb[k] += $7; db[k] += $8; vb[k] += $9; jobs[$3] = 1
        }
        function med(a, k, c,   i, j, t, x) {
            for (i = 1; i <= c; i++) x[i] = a[k, i]
            for (i = 1; i <= c; i++) for (j = i + 1; j <= c; j++) if (x[j] < x[i]) { t = x[i]; x[i] = x[j]; x[j] = t }
            return (c % 2) ? x[(c + 1) / 2] : (x[c / 2] + x[c / 2 + 1]) / 2
        }
        END {
            printf "%-21s %-9s %10s %10s %7s %9s %9s\n", "job", "side", "fresh", "steady", "share", "disk WA", "drive WA"
            for (j in jobs) for (s = 0; s < 2; s++) {
                side = s ? "flaminio" : "raw"; k = j "\t" side
                if (!n[k]) continue
                sm = med(st, k, n[k]); rm = med(st, j "\traw", n[j "\traw"])
                share = (side == "flaminio" && rm > 0 && sm > 0) ? sprintf("%d%%", 100 * sm / rm) : "-"
                printf "%-21s %-9s %10d %10s %7s %9.2f %9.2f\n", j, side, med(f, k, n[k]), (sm < 0 ? "unsteady" : sm), share,
                    cb[k] ? db[k] / cb[k] : 0, db[k] ? vb[k] / db[k] : 0
            }
        }' "$1"
}

usage() {
    cat <<USAGE
usage: scripts/lab.sh COMMAND [a|b|w|all|cluster]   (all: the data VMs a and b; cluster: a, b, w)

  check        host reachability and prerequisites
  host-prep    install KVM/libvirt, storage pool, network, ufw rules (idempotent)
  create       create and boot VMs (idempotent)
  start|stop   power VMs on or off
  restart      reboot VMs (FORCE=1: hard reset of a hung guest)
  redefine     apply the current domain template to existing VMs (next boot)
  console-log  end of a VM's console log, kept on its host (default: a)
  status       VM state, kernel, ublk, data disk
  destroy      delete VMs and disks (CONFIRM=yes)
  provision    toolchain and kernel modules in the VMs
  deploy       copy the working tree to VMs and build (release; LAB_TOOLS=1: flaminio-io with the lab's fixture)
  test         cargo test --release in a VM (PROPTEST_CASES=N)
  lint         clippy (warnings are errors) in a VM, including Linux-only code
  bench-raw    fio baseline on the raw data disk (RUNTIME=s, JOBS=regex, default reads only)
  bench-store  replica-store benchmark on the data disk (RUNTIME, JOBS, FORMAT=0 to reuse)
  ublk ACTION [VM]  ublk frontend: up (FORMAT=1 reformats) | down | status | smoke | fio
  replica ACTION [VM]  replica service: up (FORMAT=1 reformats) | down | status (default VM b)
  repl-up      RF=2: replica on b, target on a mirroring to it (FORMAT=1 reformats both)
  repl-down    stop both sides
  repl-verify  stop both sides and compare the replicas' checksums
  repl-fault   verified writes while the replica is stopped and restarted, then repl-verify
  net-setup    port forwards on both hosts: replication to $VM_B, overlay (UDP) to every VM
  net-teardown remove them
  net-check    end-to-end check: $VM_A -> $HOST_B -> $VM_B
  mesh ACTION  WireGuard overlay between a, b and w: up | down | status | check
  etcd ACTION [VM]  metadata etcd (default: all three): up | down | status | wipe (CONFIRM=yes)
  meta ACTION [VM]  metadata service (default: all three): up | down | status | flags (VOLUME_EXPANSION=0|1, one
               instance at a time, waiting META_WAIT=60 s for each)
  meta-smoke   end-to-end metadata check: etcd member loss, and refusal of unauthenticated callers
  node ACTION [VM]  phase-1 nodes (replicas only): up (FORMAT=1 reformats) | down | status
  vol ACTION   the test volume \$VOL: create | attach VM (that node becomes its target) | detach VM (and
               unhold it, so that a drain may move it) | show | delete (its replicas too, on its nodes; waits
               for its tombstone to go)
  node-fault   verified writes while $VM_B's node restarts; ISR restored; failover to $VM_B verified
               VOL, OTHER (optional second volume); SIZE and SEED retained through verification
  node-fault-both  node-fault twice, swapping VOL and VOL2 (vol2)
  multi-vol    VOL + VOL2 (vol2), distinct verified data for >=600 measured seconds; SIZE (4G)
  bench-ab     A=revision B=revision: pinned archive builds, reads then guarded writes on $VM_B
  k8s ACTION   Kubernetes $KUBERNETES_VERSION (kubeadm): up (control plane on $VM_W, workers a and b) | down | status |
               smoke | kubeconfig | tunnel | inventory (the data nodes' kubelet inventories) | uninstall (CONFIRM=yes) |
               kube-proxy (its lab configuration in the running cluster: no host-wide sysctl, NodePorts on the overlay)
  kubectl ARGS kubectl on $VM_W
  csi ACTION   CSI driver: deploy (inventories, build, import, install check, admission policy, driver) | status |
               logs | test (CSI_TEST_NODES="N1 N2": on those two Nodes only) | undeploy
  phys ACTION [a|b|all]  the servers $PHYS_A and $PHYS_B as qualified data nodes and Kubernetes workers:
               up (CLOCK_ATTESTATION writes the clock contract) | down (CONFIRM=yes) | status |
               firewall (ufw) | node-up | node-down
  agent ACTION [VM]  node agent: disks (the claim policy's verdict on each device) | claim (default VM c)
  data-node-up fl-c, a third data node: VM, overlay, identities, build, disk claimed by the agent, node
  scrub-start|scrub-stop|scrub-status [NODE...]  the pass that checks a disk's stored blocks (docs/issues/46):
               a, b, c or a physical node's name (default: a and b); the status is JSON. For node up:
               SCRUB_RATE_MIB (32), SCRUB_PERIOD_HOURS (336, or off)
  scrub-build [NODE...]  before a measurement: each data node, or those named, runs its installed build,
               without the lab's corruption fixture
  scrub-check  a block damaged on a replica's disk is found by a scrub and put back: TARGET (a), CONFIRM=yes;
               RESTORE=run after a run that was killed. Needs LAB_TOOLS=1 make deploy; then VOL=run vol delete
  drain-test   verified writes while $VM_B is drained into $VM_C; $VM_C alone then serves every byte
  domain-drain-test  drains of $VM_B keep a zone/strict volume's zones, or fail; needs no other volume (docs/issues/18)
  rebuild-test  automatic rebuild: $VM_B stopped, then declared failed, under verified writes; each node alone then
               serves every byte; needs no other volume (docs/issues/45)
  chaos        ROUNDS (4) of random faults under a verified write load, each ending with a crashed target
  bench-writes writes against raw O_DSYNC from an empty state each run: NODE, RF, REPS, IDLE, ROUND, JOBS, QUEUES, NUMJOBS
  bench-reads  VOL against the raw disk where its data is: MODE=zero-copy|verify, NODE, REPS, RUNTIME, QUEUES, NUMJOBS
  bench-pod    reads from a pod with a Flaminio volume (NODE=fl-b, RUNTIME=30), against the raw disk
  partition    $VM_A (the target) cut off the overlay; $VM_B takes over; no stale reads, no lost writes
  pki ACTION [VM]  identities: init (CAs and token key, here) | issue (new keys, made in the VMs) |
               renew [VM...] (the pairs with less than half their life left; default: every VM; FORCE=1 all;
               EVERY=1h again and again; CERT_LIFE=24h their life; restarts nothing)
  ssh|console  interactive shell or serial console (default: a)
  exec VM CMD  run a command in a VM
USAGE
}

cmd=${1:-help}
shift || true
case "$cmd" in
    check) cmd_check "$@" ;;
    host-prep) cmd_host_prep "$@" ;;
    create) cmd_create "$@" ;;
    start) cmd_start "$@" ;;
    restart) cmd_restart "$@" ;;
    redefine) cmd_redefine "$@" ;;
    console-log) cmd_console_log "$@" ;;
    stop) cmd_stop "$@" ;;
    status) cmd_status "$@" ;;
    destroy) cmd_destroy "$@" ;;
    provision) cmd_provision "$@" ;;
    deploy) cmd_deploy "${1:-all}" "${LAB_TOOLS:-}" ;;
    test) cmd_test "$@" ;;
    lint) cmd_lint "$@" ;;
    bench-raw) cmd_bench_raw "$@" ;;
    bench-store) cmd_bench_store "$@" ;;
    ublk) cmd_ublk "$@" ;;
    replica) cmd_replica "$@" ;;
    repl-up) cmd_repl_up ;;
    repl-down) cmd_repl_down ;;
    repl-verify) cmd_repl_verify ;;
    repl-fault) cmd_repl_fault ;;
    net-setup) cmd_net_setup ;;
    net-teardown) cmd_net_teardown ;;
    net-check) cmd_net_check ;;
    mesh) cmd_mesh "$@" ;;
    etcd) cmd_etcd "$@" ;;
    meta) cmd_meta "$@" ;;
    meta-smoke) cmd_meta_smoke ;;
    pki) cmd_pki "$@" ;;
    node) cmd_node "$@" ;;
    vol) cmd_vol "$@" ;;
    node-fault) cmd_node_fault ;;
    node-fault-both) cmd_node_fault_both ;;
    multi-vol) cmd_multi_vol ;;
    bench-ab) cmd_bench_ab ;;
    partition) cmd_partition ;;
    bench-pod) cmd_bench_pod ;;
    bench-reads) cmd_bench_reads ;;
    bench-writes) if ((${RETRIES:-0} > 0)); then cmd_bench_writes_retrying; else cmd_bench_writes; fi ;;
    chaos) cmd_chaos ;;
    agent) cmd_agent "$@" ;;
    data-node-up) cmd_data_node_up ;;
    drain-test) cmd_drain_test ;;
    domain-drain-test) cmd_domain_drain_test ;;
    rebuild-test) cmd_rebuild_test "$@" ;;
    scrub-start | scrub-stop | scrub-status) cmd_scrub "${cmd#scrub-}" "$@" ;;
    scrub-build) cmd_scrub_build "$@" ;;
    scrub-check) "$SCRIPTS/checks/scrub.sh" "$@" ;;
    k8s) cmd_k8s "$@" ;;
    kubectl) kubectl_lab "$@" ;;
    phys) cmd_phys "$@" ;;
    csi) cmd_csi "$@" ;;
    ssh) cmd_ssh "$@" ;;
    console) cmd_console "$@" ;;
    exec) cmd_exec "$@" ;;
    help | -h | --help) usage ;;
    *) usage >&2; exit 2 ;;
esac
