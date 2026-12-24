#!/usr/bin/env bash
# A physical lab node (#79; docs/lab.md "Physical nodes (qualified clock)"; decisions
# 79-U7b-P-*): one of the servers as a Flaminio data node and a Kubernetes worker, beside what
# already runs there (Docker and its containerd, libvirt and the lab VMs, rhythm-backup's
# production app), which this script never changes. lab.sh runs it with run_on_phys: common.sh
# first, then kubeadm.sh's functions (kubeadm_functions_only=1), whose pins and checks it reuses.
# Usage: phys-node.sh COMMAND
#   preflight        read-only: the user's attestation (CLOCK_ATTESTATION), a physical host on the
#                    attested clock source, ublk_drv, and no overlay interface or Kubernetes this
#                    script did not install
#   docker-snapshot  read-only: one line per running Docker container, "/NAME ID STATUS STARTED
#                    RESTARTS" (lab.sh compares the lines before and after each step); `docker
#                    ps` on stderr
#   docker-ports     read-only: "NAME HOST:PORT open|closed" per TCP port a running container
#                    publishes on loopback or every address, tried on loopback
#   host-facts       read-only: "KEY=VALUE" lines: the host-wide sysctls Kubernetes could change
#                    (route_localnet, conntrack, bridge-nf-call) and whether br_netfilter is loaded
#   disk             the data device, made once (DATA_MODE file or lvm, below); then disk-path
#   disk-path        read-only: "PATH blank" (no Flaminio superblock at either end, no
#                    signature) or "PATH used"
#   containerd       a containerd and runc of their own (CONTAINERD_*, RUNC_*) in /opt/flaminio-k8s,
#                    flaminio-containerd.service on /run/flaminio-containerd/containerd.sock
#   k8s-install      br_netfilter, then kubeadm.sh's install_kubernetes (kubeadm, kubelet and
#                    kubectl v1.35.0, held); swap stays on
#   join             kubeadm join (SERVER_IP) with the token lab.sh wrote, over stdin, into the
#                    root-only /run/flaminio-kubeadm-join; the kubelet tolerates swap
#   io-install       ~/.flaminio-lab/flaminio-io, checked against IO_SHA256, into /opt/flaminio/bin
#   meta-install     the same for flaminio-meta (META_SHA256): the client node.sh attaches with
#   clock-contract   only with CLOCK_ATTESTATION=user-2026-12-11 (the user's attestation): writes
#                    /etc/flaminio/clock-contract.json, then refuses unless clock-check passes
#   mounts           read-only: refuses while a Flaminio device is mounted
#   uninstall        all of the above, except the md array and its volume group (the user's)
#   firewall         ufw: traffic in on wg0, and the overlay port (WG_PORT) from OTHER_IP only
#   status           read-only
# Every command reads NODE_NAME and NODE_IP (the node's overlay address); the data device:
#   DATA_MODE=file  DATA_FILE (in /var/lib/flaminio-lab), DATA_GIB GiB, as a loop device with
#                   direct I/O, attached at every boot by flaminio-data-loop.service
#   DATA_MODE=lvm   the logical volume VG/LV (DATA_GIB GiB) on the RAID1 array /dev/md/MD_NAME
#                   over exactly the two disks of MD_DISKS (by-id paths): no other disk is
#                   touched, and each is re-checked unused before the array is created
# HOST_ROOT, BYID_DIR, SYSFS, PROC_DIR and ROOT_UID move the files, the by-id directory, /sys and
# /proc, and root's uid, only under FLAMINIO_SCRIPT_TEST=1 (scripts/tools/phys-node-test.sh).
# kubeadm.sh, run before this script, sets apt_list, apt_pin, apt_wait, keyring, packages,
# kubeadm_bin, join_file, ip4 and root_uid:
# shellcheck disable=SC2154

R=
byid=/dev/disk/by-id
sysfs=/sys
proc=/proc
if [[ ${FLAMINIO_SCRIPT_TEST:-0} == 1 ]]; then
    R=${HOST_ROOT:-} byid=${BYID_DIR:-$byid} sysfs=${SYSFS:-$sysfs} proc=${PROC_DIR:-$proc}
fi
state=$R/var/lib/flaminio-lab
k8s_prefix=$R/opt/flaminio-k8s
ctd_conf=$R/etc/flaminio-containerd/config.toml
ctd_root=$R/var/lib/flaminio-containerd
ctd_state=$R/run/flaminio-containerd
ctd_sock=$ctd_state/containerd.sock
ctd_unit=$R/etc/systemd/system/flaminio-containerd.service
loop_unit=$R/etc/systemd/system/flaminio-data-loop.service
io_dir=$R/opt/flaminio
contract=$R/etc/flaminio/clock-contract.json
modules_conf=$R/etc/modules-load.d/flaminio-k8s.conf
sysctl_conf=$R/etc/sysctl.d/90-flaminio-k8s.conf
patches=$R/etc/kubernetes/flaminio-patches
wg_conf=$R/etc/wireguard/wg0.conf
mdadm_conf=$R/etc/mdadm/mdadm.conf
# The first line of every overlay configuration lab.sh writes (cmd_mesh).
wg_mark="# flaminio-lab overlay (scripts/lab.sh mesh up)"
# The user's attestation of 2026-12-11 (79-U7b-P-9): the only value that writes a clock contract.
attestation=user-2026-12-11
# The tag of the logical volume phys-up made or adopted (79-U7b-P-17): lvremove needs it.
lv_tag=flaminio-lab-phys
# flannel's CNI configuration, the only file this script removes from /etc/cni/net.d.
flannel_conf=$R/etc/cni/net.d/10-flannel.conflist

# The node's name and address (kubeadm.sh's valid_node), and the server it runs on.
physical_host() {
    local virt cs
    virt=$(systemd-detect-virt 2>/dev/null) || true
    [[ $virt == none ]] || die "systemd-detect-virt says '$virt': only a physical host qualifies for the clock profile (#83)"
    cs=$(cat "$sysfs/devices/system/clocksource/clocksource0/current_clocksource") || die "cannot read the clock source"
    [[ $cs == tsc ]] || die "the clock source is '$cs', not tsc, the attested one"
}

preflight() {
    valid_node
    attested
    physical_host
    modinfo ublk_drv >/dev/null 2>&1 || die "no ublk_drv module for kernel $(uname -r)"
    if ip link show wg0 >/dev/null 2>&1 || sudo test -e "$wg_conf"; then
        [[ $(sudo head -n 1 "$wg_conf" 2>/dev/null) == "$wg_mark" ]] ||
            die "a wg0 interface or $wg_conf exists that is not the lab overlay's: refused (the overlay would replace it)"
    fi
    if sudo test -e "$R/etc/kubernetes" || [[ -e $R/usr/bin/kubelet ]]; then
        sudo test -e "$state/k8s" || die "Kubernetes is installed here, not by phys-up: refused"
    fi
    # A Kubernetes package installed before phys-up (none recorded in its marker): k8s-install
    # would change its version and hold it, and the uninstall would leave it so (79-U7b-P-27).
    local p mark
    mark=$(sudo cat "$state/k8s" 2>/dev/null) || mark=
    for p in "${packages[@]}"; do
        if [[ $(dpkg-query -W -f '${db:Status-Abbrev}' "$p" 2>/dev/null) == [hi]i* ]] && ! grep -qxF "package $p" <<<"$mark"; then
            die "the package $p is installed here, not by phys-up: refused (k8s-install would change and hold it)"
        fi
    done
    no_k3s
    log "$NODE_NAME: physical host, clock source tsc, ublk_drv available; nothing foreign in the way"
    log "$NODE_NAME: $(bridge_facts)"
}

# The user's attestation of the clock contract (79-U7b-P-9), checked before anything changes.
attested() {
    [[ ${CLOCK_ATTESTATION:-} == "$attestation" ]] ||
        die "a clock contract needs the user's attestation: CLOCK_ATTESTATION=$attestation (docs/lab.md); nothing done"
}

# put DEST MODE: stdin into DEST, root-owned with MODE, unless DEST already is exactly that.
# Succeeds only when it wrote, so a caller reloads or restarts only on a change. Never the end
# of a pipeline (`put F M < <(text)`): its die must end the script, not a subshell.
put() {
    local dest=$1 mode=$2 new
    new=$(
        cat
        printf x
    )
    if sudo test -f "$dest" && ! sudo test -L "$dest" && [[ $(sudo stat -c '%u %a' -- "$dest") == "$root_uid $mode" ]] &&
        [[ "$(
            sudo cat -- "$dest"
            printf x
        )" == "$new" ]]; then
        return 1
    fi
    printf '%s' "${new%x}" | sudo install -o root -g root -m "$mode" /dev/stdin "$dest" || die "writing $dest failed"
}

# --- Host-wide settings (read-only) ---

sysctl_value() { cat "$proc/sys/$1" 2>/dev/null || echo absent; }

# The host-wide sysctls Kubernetes could change, and br_netfilter (79-U7b-P-16, P-21).
host_facts() {
    local k
    for k in net/ipv4/conf/all/route_localnet net/netfilter/nf_conntrack_max \
        net/netfilter/nf_conntrack_tcp_timeout_established net/netfilter/nf_conntrack_tcp_timeout_close_wait \
        net/netfilter/nf_conntrack_udp_timeout net/netfilter/nf_conntrack_udp_timeout_stream \
        net/bridge/bridge-nf-call-iptables net/bridge/bridge-nf-call-ip6tables; do
        printf '%s=%s\n' "$k" "$(sysctl_value "$k")"
    done
    if [[ -d $sysfs/module/br_netfilter ]]; then echo br_netfilter=loaded; else echo br_netfilter=absent; fi
}

bridge_facts() {
    local m=absent
    [[ ! -d $sysfs/module/br_netfilter ]] || m=loaded
    echo "br_netfilter $m, bridge-nf-call-iptables $(sysctl_value net/bridge/bridge-nf-call-iptables), bridge-nf-call-ip6tables $(sysctl_value net/bridge/bridge-nf-call-ip6tables)"
}

# --- Docker: read only ---

docker_snapshot() {
    command -v docker >/dev/null || return 0
    local ids
    ids=$(sudo docker ps -q --no-trunc) || die "docker ps failed"
    sudo docker ps --format '{{.Names}} {{.Status}}' | sed 's/^/  docker: /' >&2
    [[ -z $ids ]] && return 0
    # One id per word: split on purpose.
    # shellcheck disable=SC2086
    sudo docker inspect --format '{{.Name}} {{.Id}} {{.State.Status}} {{.State.StartedAt}} {{.RestartCount}}' $ids ||
        die "docker inspect failed"
}

# A TCP connection to HOST PORT, opened and closed at once.
port_open() { timeout 2 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "$1" "$2" 2>/dev/null; }

# "NAME HOST:PORT open|closed" per TCP port a running container publishes on 127.0.0.1, 0.0.0.0
# or ::, each tried on loopback: lab.sh records them before any change, and checks after that
# each one open then still is (79-U7b-P-16, P-21).
docker_ports() {
    command -v docker >/dev/null || return 0
    local out name ports list e host port last lo verdict
    out=$(sudo docker ps --format '{{.Names}}\t{{.Ports}}') || die "docker ps failed"
    while IFS=$'\t' read -r name ports; do
        [[ -n $name ]] || continue
        IFS=',' read -r -a list <<<"$ports"
        for e in "${list[@]}"; do
            e=${e# }
            # Docker prints consecutive ports as one range: 0.0.0.0:8000-8002->8000-8002/tcp.
            [[ $e =~ ^(127\.0\.0\.1|0\.0\.0\.0|\[::1?\]|::1?):([0-9]+)(-([0-9]+))?-\>[0-9-]+/tcp$ ]] || continue
            host=${BASH_REMATCH[1]} port=${BASH_REMATCH[2]} last=${BASH_REMATCH[4]:-${BASH_REMATCH[2]}} lo=127.0.0.1
            [[ $host == 127.0.0.1 || $host == 0.0.0.0 ]] || lo=::1
            for ((; port <= last; port++)); do
                verdict=closed
                if port_open "$lo" "$port"; then verdict=open; fi
                printf '%s %s:%s %s\n' "$name" "$host" "$port" "$verdict"
            done
        done
    done <<<"$out"
}

# --- The data device ---

valid_gib() { [[ ${DATA_GIB:-} =~ ^[1-9][0-9]{0,4}$ ]] || die "DATA_GIB must be a size in GiB, not '${DATA_GIB:-}'"; }

disk() {
    valid_gib
    sudo install -d -o root -g root -m 700 "$state"
    case ${DATA_MODE:-} in
        file) disk_file ;;
        lvm) disk_lvm ;;
        *) die "DATA_MODE must be file or lvm, not '${DATA_MODE:-}'" ;;
    esac
    disk_path
}

data_file() {
    : "${DATA_FILE:?}"
    [[ $DATA_FILE =~ ^/var/lib/flaminio-lab/[a-z0-9][a-z0-9.-]*\.img$ ]] ||
        die "DATA_FILE must be an .img file directly in /var/lib/flaminio-lab, not '$DATA_FILE'"
    printf '%s\n' "$R$DATA_FILE"
}

# "inode N size S" of the image file, a root-owned regular file of exactly DATA_GIB GiB.
file_mark() {
    local st
    if ! sudo test -f "$1" || sudo test -L "$1"; then die "$1 is not a regular file"; fi
    st=$(sudo stat -c '%u %s %i' -- "$1") || die "cannot stat $1"
    read -r -a st <<<"$st"
    [[ ${st[0]} == "$root_uid" && ${st[1]} == $((DATA_GIB << 30)) ]] ||
        die "$1 is owned by uid ${st[0]} and has ${st[1]} bytes, not root's and $((DATA_GIB << 30))"
    printf 'inode %s size %s\n' "${st[2]}" "${st[1]}"
}

# The loop devices of the image file.
file_loops() { sudo losetup --list --noheadings --output NAME --associated "$1"; }

# DATA_FILE, made here once: an existing file is used only when its marker (DATA_FILE.flaminio)
# names its inode and size, so a file this script did not make is never taken.
disk_file() {
    local f mark size avail loops
    f=$(data_file) || exit 1
    mark=$f.flaminio size=$((DATA_GIB << 30))
    if sudo test -e "$f" || sudo test -L "$f"; then
        [[ $(sudo cat "$mark" 2>/dev/null) == "$(file_mark "$f")" ]] ||
            die "$DATA_FILE exists and is not the one phys-up made (no or another marker $DATA_FILE.flaminio): refused; move it away by hand"
        log "$DATA_FILE: made earlier by phys-up"
    else
        avail=$(df --output=avail -B1 "$state" | tail -n 1 | tr -d ' ') || die "df failed"
        if ! [[ $avail =~ ^[0-9]+$ ]] || ((avail < size + (20 << 30))); then
            die "$state's filesystem has $avail bytes free: $DATA_GIB GiB and 20 GiB to spare needed"
        fi
        sudo fallocate -l "$size" "$f" || die "fallocate $f failed"
        sudo chmod 600 "$f"
        file_mark "$f" | sudo install -o root -g root -m 600 /dev/stdin "$mark"
        log "$DATA_FILE: $DATA_GIB GiB preallocated"
    fi
    if put "$loop_unit" 644 < <(loop_unit_text "$DATA_FILE") || need_reload flaminio-data-loop.service; then
        sudo systemctl daemon-reload
    fi
    sudo systemctl enable --now --quiet flaminio-data-loop.service ||
        die "flaminio-data-loop.service failed: systemctl status flaminio-data-loop"
    mapfile -t loops < <(file_loops "$f")
    ((${#loops[@]} == 1)) || die "$DATA_FILE is attached to ${#loops[@]} loop devices (${loops[*]}), not one"
    [[ ${loops[0]} =~ ^/dev/loop[0-9]+$ ]] || die "unexpected loop device '${loops[0]}'"
    [[ $(cat "$sysfs/block/${loops[0]#/dev/}/loop/dio" 2>/dev/null) == 1 ]] ||
        die "${loops[0]} does not use direct I/O: its sector size may be below the filesystem's (losetup --sector-size)"
}

# The unit that attaches the image file at every boot (losetup --nooverlap reuses an existing
# attachment), and detaches it when stopped.
loop_unit_text() {
    cat <<EOF
[Unit]
Description=Flaminio lab data device: $1 as a loop device with direct I/O (scripts/host/phys-node.sh)
RequiresMountsFor=$1

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/losetup --find --nooverlap --direct-io=on $1
ExecStop=/bin/sh -c '/usr/sbin/losetup --list --noheadings --output NAME --associated $1 | /usr/bin/xargs -r -n 1 /usr/sbin/losetup --detach'

[Install]
WantedBy=multi-user.target
EOF
}

valid_lvm() {
    : "${MD_NAME:?}" "${VG:?}" "${LV:?}" "${MD_DISKS:?}"
    [[ $MD_NAME =~ ^[a-z][a-z0-9_]{0,31}$ && $VG =~ ^[a-z][a-z0-9_]{0,31}$ && $LV =~ ^[a-z][a-z0-9_-]{0,63}$ ]] ||
        die "invalid array, volume group or logical volume name"
}

# The allowlist: exactly two distinct disks, each a path in the by-id directory.
allowed_disks() {
    local d
    (($# == 2)) || die "MD_DISKS must name exactly two disks, not $#"
    [[ $1 != "$2" ]] || die "MD_DISKS names the same disk twice"
    for d; do
        [[ $d == "$byid"/* && ${d#"$byid"/} =~ ^[A-Za-z0-9][A-Za-z0-9._:-]*$ ]] ||
            die "'$d' is not a $byid path: refused"
    done
    # Two names of one disk are one disk.
    [[ $(readlink -f -- "$1") != "$(readlink -f -- "$2")" ]] || die "MD_DISKS names the same disk twice ($1 and $2)"
}

# A disk of the allowlist, re-checked unused just before the array is created: a whole,
# non-rotational, fixed disk, with no partition, holder, mount, swap, md or LVM use, and no
# signature wipefs or blkid knows.
fresh_disk() {
    local by=$1 dev name out
    dev=$(readlink -f -- "$by") || die "$by does not resolve"
    name=${dev##*/}
    [[ $name =~ ^(sd[a-z]+|nvme[0-9]+n[0-9]+)$ ]] || die "$by is $dev: not a whole SATA or NVMe disk"
    [[ $(lsblk -dn -o TYPE -- "$dev") == disk ]] || die "$dev is not a whole disk"
    [[ $(cat "$sysfs/block/$name/queue/rotational") == 0 ]] || die "$dev ($by) is rotational: the allowlist names the two SSDs only"
    [[ $(cat "$sysfs/block/$name/removable") == 0 ]] || die "$dev is removable"
    out=$(compgen -G "$sysfs/block/$name/holders/*") || true
    [[ -z $out ]] || die "$dev is held by ${out//$'\n'/ }"
    [[ $(lsblk -n -o NAME -- "$dev" | wc -l) == 1 ]] || die "$dev has partitions or other children"
    out=$(findmnt -rn -S "$dev" -o TARGET) || true
    [[ -z $out ]] || die "$dev is mounted on $out"
    ! grep -q "^$dev " "$proc/swaps" || die "$dev is swap"
    ! grep -qw "$name" "$proc/mdstat" || die "$dev is in an md array"
    out=$(sudo pvs --noheadings -o pv_name 2>/dev/null | tr -d ' ') || true
    ! grep -qxF -- "$dev" <<<"$out" || die "$dev is an LVM physical volume"
    out=$(sudo wipefs --no-act --noheadings -- "$dev") || die "wipefs $dev failed"
    [[ -z $out ]] || die "$dev has signatures: $out"
    if sudo blkid -p -- "$dev" >/dev/null 2>&1; then die "blkid finds a signature on $dev"; fi
    log "$by ($dev): unused"
}

# The array, if it exists, must be RAID1 over exactly the two disks.
md_is_ours() {
    local md=$1 out want got
    shift
    out=$(sudo mdadm --detail --export "$md") || die "mdadm --detail $md failed"
    grep -qx 'MD_LEVEL=raid1' <<<"$out" || die "$md is not RAID1: refused"
    got=$(sed -n 's/^MD_DEVICE_.*_DEV=//p' <<<"$out" | sort)
    want=$(for d; do readlink -f -- "$d"; done | sort)
    [[ $got == "$want" ]] || die "$md's members are $(tr '\n' ' ' <<<"$got"), not $(tr '\n' ' ' <<<"$want"): refused"
}

disk_lvm() {
    valid_lvm
    local disks d md=$R/dev/md/$MD_NAME line uuid pvs real lvpath size=$((DATA_GIB << 30)) created=0 tools=()
    read -r -a disks <<<"$MD_DISKS"
    allowed_disks "${disks[@]}"
    command -v mdadm >/dev/null || tools+=(mdadm)
    command -v pvcreate >/dev/null || tools+=(lvm2)
    if ((${#tools[@]})); then
        sudo NEEDRESTART_SUSPEND=1 apt-get update -qq -o "$apt_wait"
        sudo NEEDRESTART_SUSPEND=1 DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "${tools[@]}" -o "$apt_wait" >/dev/null
    fi
    if sudo test -e "$md"; then
        md_is_ours "$md" "${disks[@]}"
        log "$md: RAID1 over ${disks[*]}, made earlier"
    else
        for d in "${disks[@]}"; do fresh_disk "$d"; done
        # No "--": mdadm 4.3 drops the devices after it; the by-id paths cannot start with "-".
        sudo mdadm --create "$md" --name="$MD_NAME" --level=1 --raid-devices=2 --metadata=1.2 --run "${disks[@]}" ||
            die "mdadm --create failed"
        md_is_ours "$md" "${disks[@]}"
        log "$md: RAID1 over ${disks[*]} created (its first resync runs in the background)"
    fi
    line=$(sudo mdadm --detail --brief "$md") || die "mdadm --detail --brief failed"
    [[ $line =~ UUID=([0-9a-f:]+) ]] || die "no UUID in '$line'"
    uuid=${BASH_REMATCH[1]}
    if ! sudo grep -q "UUID=$uuid" "$mdadm_conf" 2>/dev/null; then
        printf '%s\n' "$line" | sudo tee -a "$mdadm_conf" >/dev/null
        sudo update-initramfs -u || die "update-initramfs failed"
        log "$md in $mdadm_conf and the initramfs"
    fi
    real=$(readlink -f -- "$md")
    # The volume group: on the array alone.
    pvs=$(sudo pvs --noheadings --separator ' ' -o pv_name,vg_name 2>/dev/null) || true
    if sudo vgs "$VG" >/dev/null 2>&1; then
        [[ $(awk -v vg="$VG" '$2 == vg {print $1}' <<<"$pvs") == "$real" ]] ||
            die "the volume group $VG is not on $md alone: refused"
    else
        if ! awk '{print $1}' <<<"$pvs" | grep -qxF -- "$real"; then
            [[ -z $(sudo wipefs --no-act --noheadings -- "$md") ]] || die "$md has signatures: refused"
            sudo pvcreate "$md" || die "pvcreate failed"
        fi
        [[ -z $(awk -v pv="$real" '$1 == pv {print $2}' <<<"$pvs") ]] || die "$md is in another volume group: refused"
        sudo vgcreate "$VG" "$md" || die "vgcreate failed"
        log "volume group $VG on $md"
    fi
    lvpath=$R/dev/$VG/$LV
    # The volume: phys-up's (tagged), or an untagged one adopted only if blank (79-U7b-P-17).
    if sudo lvs "$VG/$LV" >/dev/null 2>&1; then
        [[ $(sudo lvs --noheadings --units b --nosuffix -o lv_size "$VG/$LV" | tr -d ' ') == "$size" ]] ||
            die "$VG/$LV exists with another size than $DATA_GIB GiB: refused"
        if lv_tagged; then
            log "$VG/$LV: made earlier"
        else
            sudo test -b "$lvpath" || die "$lvpath is not a block device"
            dev_blank "$lvpath" "$size" || die "$VG/$LV exists, is not phys-up's (no tag $lv_tag) and is not blank: refused"
            sudo lvchange --addtag "$lv_tag" "$VG/$LV" || die "lvchange --addtag failed"
            log "$VG/$LV: blank, untagged: adopted (tag $lv_tag)"
        fi
    else
        sudo lvcreate -y --wipesignatures y --addtag "$lv_tag" -L "${size}b" -n "$LV" "$VG" || die "lvcreate failed"
        created=1
    fi
    if ((created)); then
        sudo test -b "$lvpath" || die "$lvpath is not a block device"
        # Both ends zeroed: no Flaminio superblock of an earlier volume on the same extents.
        sudo dd if=/dev/zero of="$lvpath" bs=1M count=1 oflag=direct conv=notrunc status=none ||
            die "zeroing the start of $lvpath failed"
        sudo dd if=/dev/zero of="$lvpath" bs=1M count=1 seek=$(((size >> 20) - 1)) oflag=direct conv=notrunc status=none ||
            die "zeroing the end of $lvpath failed"
        log "$VG/$LV: $DATA_GIB GiB, both ends zeroed"
    fi
}

# "PATH blank|used". Blank: zeros where either superblock copy goes (the first and last 4 KiB),
# and nothing blkid knows: lab.sh formats only a blank device.
disk_path() {
    local dev loops size verdict=used
    case ${DATA_MODE:-} in
        file)
            mapfile -t loops < <(file_loops "$(data_file)")
            ((${#loops[@]} == 1)) || die "the data file is attached to ${#loops[@]} loop devices, not one (systemctl start flaminio-data-loop)"
            dev=${loops[0]}
            ;;
        lvm)
            valid_lvm
            dev=$R/dev/$VG/$LV
            sudo test -e "$dev" || die "$dev does not exist (make phys-up)"
            ;;
        *) die "DATA_MODE must be file or lvm" ;;
    esac
    size=$(sudo blockdev --getsize64 "$dev") || die "blockdev $dev failed"
    [[ $size == $((DATA_GIB << 30)) ]] || die "$dev has $size bytes, not $DATA_GIB GiB"
    if dev_blank "$dev" "$size"; then verdict=blank; fi
    printf '%s %s\n' "$dev" "$verdict"
}

# dev_blank DEV SIZE: zeros where either superblock copy goes, and no signature blkid knows.
dev_blank() {
    sudo cmp -s -n 4096 "$1" /dev/zero &&
        sudo dd if="$1" bs=4096 skip=$(($2 / 4096 - 1)) count=1 status=none | cmp -s -n 4096 - /dev/zero &&
        ! sudo blkid -p -- "$1" >/dev/null 2>&1
}

# Whether VG/LV carries phys-up's tag.
lv_tagged() {
    local tags
    tags=$(sudo lvs --noheadings -o lv_tags "$VG/$LV" | tr -d ' ') || die "lvs $VG/$LV failed"
    [[ ,$tags, == *",$lv_tag,"* ]]
}

# --- Kubernetes beside Docker ---

# containerd's configuration: its own root, state and sockets, the systemd cgroup driver, this
# runc with its state under ours (runc's default, /run/containerd/runc, is Docker's
# containerd's), and neither NRI's socket nor the opt directory Docker's containerd uses.
containerd_config() {
    cat <<EOF
version = 3
root = "$ctd_root"
state = "$ctd_state"

[grpc]
  address = "$ctd_sock"

[ttrpc]
  address = "$ctd_sock.ttrpc"

[debug]
  address = "$ctd_state/debug.sock"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
  SystemdCgroup = true
  BinaryName = "$k8s_prefix/bin/runc"
  Root = "$ctd_state/runc"

[plugins.'io.containerd.nri.v1.nri']
  disable = true

[plugins.'io.containerd.internal.v1.opt']
  path = "$k8s_prefix/containerd-opt"
EOF
}

containerd_unit() {
    cat <<EOF
[Unit]
Description=containerd for the Flaminio lab's kubelet, apart from Docker's (scripts/host/phys-node.sh)
After=network.target local-fs.target dbus.service

[Service]
Environment=PATH=$k8s_prefix/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStartPre=-/sbin/modprobe overlay
ExecStart=$k8s_prefix/bin/containerd --config $ctd_conf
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
}

# Whether systemd's copy of UNIT is older than its file (or it cannot tell).
need_reload() { [[ $(systemctl show -p NeedDaemonReload --value "$1" 2>/dev/null) != no ]]; }

# Whether the running flaminio-containerd started before its binaries, configuration or unit
# last changed (not running: not stale; it is started).
# The start time is systemd's in seconds since the epoch (--timestamp=unix: "@N"), never its
# local-time text, whose zone abbreviations date may misread; anything else counts as stale. The
# files' change times (ctime), not their mtimes: tar keeps the archive's old mtimes, so a newer
# containerd extracted after the service started would look older than it (79-U7b-P-29).
ctd_stale() {
    local since started newest=0 f m
    systemctl is-active --quiet flaminio-containerd.service || return 1
    since=$(systemctl show --timestamp=unix -p ActiveEnterTimestamp --value flaminio-containerd.service 2>/dev/null) || return 0
    [[ $since =~ ^@([0-9]+)$ ]] || return 0
    started=${BASH_REMATCH[1]}
    for f in "$ctd_conf" "$ctd_unit" "$k8s_prefix/bin/containerd" "$k8s_prefix/bin/containerd-shim-runc-v2" "$k8s_prefix/bin/runc"; do
        m=$(sudo stat -c %Z -- "$f" 2>/dev/null) || continue
        ((m <= newest)) || newest=$m
    done
    ((started < newest))
}

containerd_install() {
    valid_pins
    local tmp tarball bin=$k8s_prefix/bin
    sudo install -d -o root -g root -m 755 "$k8s_prefix" "$bin"
    if [[ $("$bin/containerd" --version 2>/dev/null | awk '{print $3}') != "v$CONTAINERD_VERSION" ]]; then
        tmp=$(mktemp -d)
        tarball=containerd-$CONTAINERD_VERSION-linux-amd64.tar.gz
        curl -fsSL --retry 3 -o "$tmp/$tarball" \
            "https://github.com/containerd/containerd/releases/download/v$CONTAINERD_VERSION/$tarball"
        echo "$CONTAINERD_SHA256  $tmp/$tarball" | sha256sum -c --quiet || die "checksum mismatch for $tarball"
        sudo tar -xzf "$tmp/$tarball" -C "$k8s_prefix" --no-same-owner
        rm -rf "$tmp"
        log "containerd $CONTAINERD_VERSION in $bin"
    fi
    if [[ $("$bin/runc" --version 2>/dev/null | awk 'NR==1 {print "v" $3}') != "$RUNC_VERSION" ]]; then
        tmp=$(mktemp -d)
        curl -fsSL --retry 3 -o "$tmp/runc.amd64" "https://github.com/opencontainers/runc/releases/download/$RUNC_VERSION/runc.amd64"
        echo "$RUNC_SHA256  $tmp/runc.amd64" | sha256sum -c --quiet || die "checksum mismatch for runc $RUNC_VERSION"
        sudo install -o root -g root -m 755 "$tmp/runc.amd64" "$bin/runc"
        rm -rf "$tmp"
        log "runc $RUNC_VERSION in $bin"
    fi
    sudo install -d -o root -g root -m 755 "${ctd_conf%/*}"
    put "$ctd_conf" 644 < <(containerd_config) || true
    # The restart and reload follow what is on disk, not what this run changed: a run
    # interrupted after a write still reloads and restarts on the next (79-U7b-P-26).
    if put "$ctd_unit" 644 < <(containerd_unit) || need_reload flaminio-containerd.service; then
        sudo systemctl daemon-reload
    fi
    sudo systemctl enable --quiet flaminio-containerd.service
    if ctd_stale; then
        sudo systemctl restart flaminio-containerd.service
        log "flaminio-containerd restarted: its binaries, configuration or unit are newer than it"
    else
        sudo systemctl start flaminio-containerd.service
    fi
    local _
    for _ in $(seq 1 30); do
        sudo "$bin/ctr" --address "$ctd_sock" version >/dev/null 2>&1 && break
        sleep 1
    done
    sudo "$bin/ctr" --address "$ctd_sock" version >/dev/null || die "flaminio-containerd does not answer on $ctd_sock"
    log "flaminio-containerd on $ctd_sock"
}

k8s_install() {
    valid_pins
    no_k3s
    # Docker keeps IP forwarding on; kubeadm's preflight requires it. Not changed here.
    [[ $(cat "$proc/sys/net/ipv4/ip_forward") == 1 ]] || die "net.ipv4.ip_forward is 0: refused (Docker normally keeps it on)"
    local p missing=() mark ours=()
    # The marker first: from here on Kubernetes here is this script's (preflight, uninstall). It
    # names the Kubernetes packages this script installs, the only ones the uninstall purges
    # (79-U7b-P-18).
    sudo install -d -o root -g root -m 700 "$state"
    mark=$(sudo cat "$state/k8s" 2>/dev/null) || mark=
    for p in "${packages[@]}"; do
        if grep -qxF "package $p" <<<"$mark" || [[ $(dpkg-query -W -f '${db:Status-Abbrev}' "$p" 2>/dev/null) != [hi]i* ]]; then
            ours+=("package $p")
        fi
    done
    if put "$state/k8s" 600 < <(if ((${#ours[@]})); then printf '%s\n' "${ours[@]}"; fi); then
        log "$state/k8s: ${ours[*]:-no package}"
    fi
    # flannel needs br_netfilter, and kube-proxy's Services bridged traffic seen by iptables:
    # Docker's and libvirt's bridges too, from now on (79-U7b-P-4). Each changed only if it
    # differs; swap is left on.
    log "before: $(bridge_facts)"
    if put "$modules_conf" 644 < <(echo br_netfilter) || [[ ! -d $sysfs/module/br_netfilter ]]; then
        sudo modprobe br_netfilter || die "modprobe br_netfilter failed"
    fi
    if put "$sysctl_conf" 644 < <(printf 'net.bridge.bridge-nf-call-iptables = 1\nnet.bridge.bridge-nf-call-ip6tables = 1\n') ||
        [[ $(sysctl_value net/bridge/bridge-nf-call-iptables) != 1 || $(sysctl_value net/bridge/bridge-nf-call-ip6tables) != 1 ]]; then
        sudo sysctl --quiet -p "$sysctl_conf" || die "sysctl -p $sysctl_conf failed"
    fi
    log "after: $(bridge_facts)"
    for p in curl gpg socat ethtool conntrack iptables; do
        [[ $(dpkg-query -W -f '${db:Status-Abbrev}' "$p" 2>/dev/null) == ii* ]] || missing+=("$p")
    done
    if ((${#missing[@]})); then
        sudo rm -f "$apt_list"
        sudo NEEDRESTART_SUSPEND=1 apt-get update -qq -o "$apt_wait"
        sudo NEEDRESTART_SUSPEND=1 DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${missing[@]}" -o "$apt_wait" >/dev/null
    fi
    install_kubernetes
}

# kubeadm join's configuration: this containerd, the overlay address, the storage label, and
# the swap preflight check alone ignored. The token is in a root-only file, never an argument.
join_config() {
    cat <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: $SERVER_IP:6443
    token: $TOKEN
    caCertHashes: [$CA_HASH]
nodeRegistration:
  name: $NODE_NAME
  criSocket: unix://$ctd_sock
  kubeletExtraArgs:
    - {name: node-ip, value: $NODE_IP}
    - {name: node-labels, value: flaminio.io/storage=true}
  ignorePreflightErrors: [Swap]
patches:
  directory: $patches
EOF
}

# The kubelet serves on the overlay address only (not on every address of a shared server;
# 79-U7b-P-24), and runs with the server's swap on, using none of it: a JSON merge patch of the
# KubeletConfiguration kubeadm downloads at join.
kubelet_patch() { printf '{"address":"%s","failSwapOn":false,"memorySwap":{"swapBehavior":"NoSwap"}}\n' "$NODE_IP"; }

join() {
    local join TOKEN CA_HASH f=$R/etc/kubernetes/flaminio-join.yaml
    join=$(sudo cat "$join_file" 2>/dev/null) || die "no join token in $join_file (lab.sh phys up writes it)"
    sudo rm -f "$join_file"
    valid_node
    : "${SERVER_IP:?}"
    [[ $SERVER_IP =~ $ip4 ]] || die "invalid server address"
    [[ $join =~ ^([a-z0-9]{6}\.[a-z0-9]{16})\ (sha256:[0-9a-f]{64})$ ]] || die "invalid join token or CA hash in $join_file"
    TOKEN=${BASH_REMATCH[1]} CA_HASH=${BASH_REMATCH[2]}
    kubernetes_held || die "the Kubernetes packages are not installed and held (phys-node.sh k8s-install)"
    sudo test -S "$ctd_sock" || die "flaminio-containerd is not running"
    tighten_kubelet_root
    if sudo test -f "$R/etc/kubernetes/kubelet.conf"; then
        log "already joined"
        sudo systemctl start flaminio-containerd.service kubelet
        return
    fi
    sudo install -d -o root -g root -m 755 "$R/etc/kubernetes" "$patches"
    put "$patches/kubeletconfiguration+merge.json" 644 < <(kubelet_patch) || true
    join_config | sudo install -o root -g root -m 600 /dev/stdin "$f"
    sudo "$kubeadm_bin" join --config "$f" >&2 || {
        sudo rm -f "$f"
        die "kubeadm join failed"
    }
    sudo rm -f "$f"
    log "joined $SERVER_IP as $NODE_NAME"
}

# --- The data plane ---

io_install() {
    : "${IO_SHA256:?}"
    [[ $IO_SHA256 =~ ^[0-9a-f]{64}$ ]] || die "invalid IO_SHA256"
    install_binary flaminio-io "$IO_SHA256"
}
meta_install() {
    : "${META_SHA256:?}"
    [[ $META_SHA256 =~ ^[0-9a-f]{64}$ ]] || die "invalid META_SHA256"
    install_binary flaminio-meta "$META_SHA256"
}
# install_binary NAME SHA256
install_binary() {
    local src=$HOME/.flaminio-lab/$1 dst=$io_dir/bin/$1
    [[ -f $src && ! -L $src ]] || die "no $src (lab.sh copies it first)"
    # Copied first into a root-owned file beside the destination, hashed there, then moved: the
    # user-writable copy is never what is checked.
    sudo install -d -o root -g root -m 755 "$io_dir" "$io_dir/bin"
    sudo install -o root -g root -m 755 "$src" "$dst.new"
    rm -f "$src"
    if [[ $(sudo sha256sum "$dst.new" | cut -d' ' -f1) != "$2" ]]; then
        sudo rm -f "$dst.new"
        die "$src is not the binary lab.sh built"
    fi
    sudo mv -f -T "$dst.new" "$dst"
    log "$1 in $dst"
}

contract_json() {
    cat <<EOF
{
  "version": 1,
  "profile": "physical-boottime-v1",
  "node": "$NODE_NAME",
  "host_kind": "physical",
  "clocksource": "tsc",
  "lease_us": 5000000,
  "drift_ppm": 100000,
  "rate_bound_attested": true,
  "observation_error_ns": 1000,
  "no_live_rollback": true
}
EOF
}

# The clock contract, at the user's explicit instruction only (CLOCK_ATTESTATION); a file that
# exists is never replaced. clock-check must pass, or the file written here goes again.
clock_contract() {
    valid_node
    attested
    physical_host
    local want made=0 io
    io=$(phys_io_bin) || exit 1
    want=$(contract_json)
    if sudo test -e "$contract" || sudo test -L "$contract"; then
        if ! sudo test -f "$contract" || sudo test -L "$contract" || [[ $(sudo stat -c '%u %a' -- "$contract") != "$root_uid 600" ]] ||
            [[ $(sudo cat "$contract") != "$want" ]]; then
            die "$contract exists and is not exactly the attested contract (root-owned, 0600): refused, nothing replaced"
        fi
        log "$contract: unchanged"
    else
        sudo install -d -o root -g root -m 755 "${contract%/*}"
        printf '%s\n' "$want" | sudo install -o root -g root -m 600 /dev/stdin "$contract.new"
        sudo mv -f -T "$contract.new" "$contract"
        made=1
        log "$contract written (attestation $attestation)"
    fi
    if ! sudo "$io" clock-check --clock-contract "$contract" --json; then
        ((made == 0)) || sudo rm -f "$contract"
        die "flaminio-io clock-check refuses this host (above)$( ((made == 0)) || echo "; the contract written here was removed")"
    fi
}

# --- Removal ---

# Read-only: no Flaminio device mounted anywhere on the server.
phys_mounts() {
    local m
    m=$(findmnt -rn -v -o SOURCE,FSROOT,TARGET) || die "findmnt failed: cannot tell what is mounted"
    m=$(awk '$1 ~ /^\/dev\/ublkb[0-9]+(\[|$)/ || $2 ~ /^\/ublkb[0-9]+$/' <<<"$m")
    [[ -z $m ]] || die "a Flaminio volume is mounted here: $(tr '\n' ';' <<<"$m") (delete its pods first; make csi-undeploy)"
}

# Kubernetes', the CNI plugins' and flannel's iptables rules and chains (KUBE-, CNI-, FLANNEL),
# rule by rule: Docker's, libvirt's, ufw's and every other rule stay. Never a restore of a whole
# table, which Docker or ufw may change meanwhile.
kube_iptables_remove() {
    local tool t
    for tool in iptables ip6tables; do
        command -v "$tool" >/dev/null || continue
        for t in filter nat mangle raw; do
            # -w: wait for the xtables lock Docker, ufw and kube-proxy share, never fail on it.
            sudo "$tool" -w -t "$t" -S >/dev/null 2>&1 || continue
            python3 - "$tool" "$t" <<'PY' || die "removing the Kubernetes $tool rules of table $t failed"
import re, shlex, subprocess, sys
tool, table = sys.argv[1], sys.argv[2]
ours, chain = re.compile(r"KUBE-|CNI-|FLANNEL|flannel"), re.compile(r"^(KUBE-|CNI-|FLANNEL)")
dump = subprocess.run(["sudo", tool, "-w", "-t", table, "-S"], check=True, capture_output=True, text=True).stdout
chains, rules = [], []
for line in dump.splitlines():
    w = shlex.split(line)
    if len(w) >= 2 and w[0] == "-N" and chain.match(w[1]):
        chains.append(w[1])
    elif len(w) >= 2 and w[0] == "-A" and not chain.match(w[1]) and any(ours.search(x) for x in w[2:]):
        rules.append(w[1:])
def run(*a):
    subprocess.run(["sudo", tool, "-w", "-t", table, *a], check=True)
for r in rules:
    run("-D", *r)
for c in chains:
    run("-F", c)
for c in chains:
    run("-X", c)
PY
        done
    done
}

# The data device: rhythm's loop and image file (if this script made it), rhythm-backup's
# logical volume. The md array and the volume group stay.
disk_remove() {
    local f loops lv attr
    case ${DATA_MODE:-} in
        file)
            f=$(data_file) || exit 1
            sudo systemctl disable --now --quiet flaminio-data-loop.service 2>/dev/null || true
            mapfile -t loops < <(file_loops "$f" 2>/dev/null)
            ((${#loops[@]} == 0)) || die "$DATA_FILE is still attached to ${loops[*]}: in use?"
            sudo rm -f "$loop_unit"
            sudo systemctl daemon-reload
            if sudo test -e "$f"; then
                [[ $(sudo cat "$f.flaminio" 2>/dev/null) == "$(file_mark "$f")" ]] ||
                    die "$DATA_FILE is not the one phys-up made: left in place"
                sudo rm -f "$f" "$f.flaminio"
                log "$DATA_FILE removed"
            fi
            ;;
        lvm)
            valid_lvm
            lv=$VG/$LV
            if sudo lvs "$lv" >/dev/null 2>&1; then
                attr=$(sudo lvs --noheadings -o lv_attr "$lv" | tr -d ' ') || die "lvs $lv failed"
                [[ ${attr:5:1} != o ]] || die "$lv is open: in use?"
                [[ -z $(findmnt -rn -S "$R/dev/$lv" -o TARGET 2>/dev/null) ]] || die "$lv is mounted"
                lv_tagged || die "$lv has no tag $lv_tag: not phys-up's, left in place"
                sudo lvremove -y "$lv" || die "lvremove $lv failed"
                log "$lv removed; /dev/md/$MD_NAME and the volume group $VG stay"
            fi
            ;;
        *) die "DATA_MODE must be file or lvm" ;;
    esac
}

# k8s_remove PACKAGE...: kubeadm reset against this containerd, then what k8s-install, the join
# and flannel left: the packages named (those this script installed), kubeadm's and the
# kubelet's directories, flannel's CNI files alone, the CNI links and namespaces, Kubernetes'
# iptables rules.
k8s_remove() {
    local m s pkgs=()
    if [[ -x $kubeadm_bin ]] && { sudo test -e "$R/etc/kubernetes" || sudo test -e "$R/var/lib/kubelet"; }; then
        [[ ! -e $ctd_unit ]] || sudo systemctl start flaminio-containerd.service 2>/dev/null || true
        noisy sudo "$kubeadm_bin" reset -f --cri-socket "unix://$ctd_sock" || die "kubeadm reset failed (its output's last lines above)"
    fi
    m=$(findmnt -rn -o TARGET) || die "findmnt failed: cannot tell whether mounts remain under /var/lib/kubelet"
    m=$(grep -E "^$R/var/lib/kubelet(/|$)" <<<"$m" || true)
    [[ -z $m ]] || die "mounts remain under /var/lib/kubelet after kubeadm reset: $(tr '\n' ' ' <<<"$m")"
    sudo systemctl disable --now kubelet >/dev/null 2>&1 || true
    if (($#)); then
        mapfile -t pkgs < <(dpkg-query -W -f '${db:Status-Abbrev} ${Package}\n' "$@" 2>/dev/null | awk '$1 !~ /^u/ {print $2}')
    fi
    if ((${#pkgs[@]})); then
        sudo apt-mark unhold "${pkgs[@]}" >/dev/null
        sudo NEEDRESTART_SUSPEND=1 DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq "${pkgs[@]}" -o "$apt_wait" >/dev/null
    fi
    sudo rm -f "$apt_list" "$apt_pin" "$keyring" "$modules_conf" "$sysctl_conf" "$R/opt/cni/bin/flannel" \
        "$R/etc/flaminio/kubelet-inventory.json" "$flannel_conf"
    sudo rm -rf --one-file-system "$R/etc/kubernetes" "$R/var/lib/kubelet" "$R/var/lib/cni/flannel" \
        "$R/var/lib/cni/networks/cbr0" "$R/run/flannel"
    if sudo test -d "$R/var/lib/cni/results"; then
        sudo find "$R/var/lib/cni/results" -maxdepth 1 -type f -name 'cbr0-*' -delete
    fi
    sudo rmdir "$R/var/lib/cni/results" "$R/var/lib/cni/networks" "$R/var/lib/cni" "$R/etc/cni/net.d" "$R/etc/cni" \
        "$R/opt/cni/bin" "$R/opt/cni" 2>/dev/null || true
    for s in cni0 flannel.1; do ! ip link show "$s" >/dev/null 2>&1 || sudo ip link delete "$s"; done
    sudo ip netns list 2>/dev/null | awk '/^cni-/ {print $1}' | while read -r s; do sudo ip netns delete "$s"; done
    kube_iptables_remove
}

uninstall() {
    local ours=()
    valid_node
    phys_mounts
    ! systemctl is-active --quiet flaminio-node || die "flaminio-node runs: stop it first (lab.sh phys down does)"
    # Kubernetes, its packages, kubelet, CNI and iptables state only if this script installed
    # them ($state/k8s, 79-U7b-P-18); Kubernetes without the marker is refused.
    if sudo test -f "$state/k8s"; then
        mapfile -t ours < <(sudo sed -n 's/^package \([a-z0-9-]*\)$/\1/p' "$state/k8s")
        k8s_remove "${ours[@]}"
    elif sudo test -e "$R/etc/kubernetes" || sudo test -e "$R/var/lib/kubelet" || [[ -e $R/usr/bin/kubelet ]]; then
        die "Kubernetes is installed here, but not by phys-up (no $state/k8s): refused, nothing removed"
    fi
    # This containerd only: Docker's (/etc/containerd, /run/containerd, /var/lib/containerd,
    # containerd.service) is never named here.
    sudo systemctl disable --now --quiet flaminio-containerd.service 2>/dev/null || true
    sudo rm -f "$ctd_unit"
    sudo systemctl daemon-reload
    sudo rm -rf --one-file-system "$k8s_prefix" "${ctd_conf%/*}" "$ctd_root" "$ctd_state"
    # The overlay, if it is the lab's.
    if [[ $(sudo head -n 1 "$wg_conf" 2>/dev/null) == "$wg_mark" ]]; then
        sudo systemctl disable --now --quiet wg-quick@wg0 2>/dev/null || true
        sudo rm -f "$wg_conf" "$R/etc/wireguard/wg0.key"
    fi
    disk_remove
    # The data plane: its binary, its state (the store is gone), its identities and the clock
    # contract.
    sudo rm -rf --one-file-system "$io_dir" "$R/var/lib/flaminio" "$R/etc/flaminio/pki" "$R/etc/flaminio/agent-pki"
    sudo rm -f "$contract" "$R/etc/flaminio/.pki.lock"
    sudo rmdir "$R/etc/flaminio" 2>/dev/null || true
    sudo rm -f "$state/k8s"
    sudo rmdir "$state" 2>/dev/null || true
    log "$NODE_NAME removed; br_netfilter stays loaded until a reboot or modprobe -r br_netfilter, and ufw's flaminio-lab rules stay (docs/lab.md)"
}

# --- The firewall ---

firewall() {
    : "${OTHER_IP:?}" "${WG_PORT:?}"
    [[ $OTHER_IP =~ $ip4 && $WG_PORT =~ ^[1-9][0-9]{0,4}$ ]] || die "invalid OTHER_IP or WG_PORT"
    command -v ufw >/dev/null || {
        log "no ufw here: nothing to do"
        return
    }
    sudo ufw allow in on wg0 comment 'flaminio-lab overlay'
    sudo ufw allow proto udp from "$OTHER_IP" to any port "$WG_PORT" comment 'flaminio-lab overlay'
    log "ufw: in on wg0, and UDP $WG_PORT from $OTHER_IP"
}

status() {
    local u
    for u in flaminio-containerd kubelet flaminio-node wg-quick@wg0 flaminio-data-loop; do
        echo "  $u: $(systemctl is-active "$u" 2>/dev/null || true)"
    done
    [[ ! -e $contract ]] || echo "  clock contract: $contract"
    [[ ! -x $io_dir/bin/flaminio-io ]] || echo "  flaminio-io: $(sha256sum "$io_dir/bin/flaminio-io" | cut -c1-16)…"
    echo "  data device: $(disk_path 2>/dev/null || echo none)"
}

case "${1:-status}" in
    preflight) preflight ;;
    docker-snapshot) docker_snapshot ;;
    docker-ports) docker_ports ;;
    host-facts) host_facts ;;
    disk) valid_node && disk ;;
    disk-path) valid_gib && disk_path ;;
    containerd) containerd_install ;;
    k8s-install) k8s_install ;;
    join) join ;;
    io-install) io_install ;;
    meta-install) meta_install ;;
    clock-contract) clock_contract ;;
    mounts) phys_mounts ;;
    uninstall) valid_gib && uninstall ;;
    firewall) firewall ;;
    status) valid_gib && status ;;
    *) die "usage: phys-node.sh preflight|docker-snapshot|docker-ports|host-facts|disk|disk-path|containerd|k8s-install|join|io-install|meta-install|clock-contract|mounts|uninstall|firewall|status" ;;
esac
