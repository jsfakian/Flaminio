#!/usr/bin/env bash
# Checks the physical lab nodes' scripts offline (#79, decisions 79-U7b-P-*):
# - host/phys-node.sh, as run_on_phys runs it (common.sh, kubeadm.sh's functions, then it),
#   against a fake server: every disk, Docker, systemd, LVM, mdadm and Kubernetes command is a
#   stub that records its arguments, and files go under a fake root. It checks the data disks'
#   allowlist and the re-check of each disk before the array is made (signatures, holders,
#   mounts, partitions, rotational disks), that no other disk is ever named, the image file's
#   ownership marker and direct I/O, the clock contract's attestation gate, the join without
#   swapoff, the separate containerd (Docker's paths never named), and the uninstall's scope
#   (the logical volume, never the array or the volume group; Kubernetes' iptables rules only);
# - lib.sh's Docker guard (phys_guard_ready, phys_guard_check, phys_guarded) against fake
#   snapshots, and run_on_phys's composition;
# - lab.sh's CSI test node selection (csi_test_nodes, csi_test_manifest) and the overlay mark
#   shared with phys-node.sh.
# Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "phys-node-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
command -v python3 >/dev/null || {
    echo "phys-node-test: needs python3"
    exit 1
}
umask 022
t=$(mktemp -d)
# Debugging: KEEP_T=1 keeps the cases' directories; PHYS_TEST_TRACE=1 traces phys-node.sh.
trap '[[ -n ${KEEP_T:-} ]] || rm -rf "${t:?}"' EXIT
here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
failed=0
fail() {
    echo "FAIL: $*"
    failed=1
}

# --- Stubs: each records "NAME ARGS" in $STATE/calls and answers from the case's state ---

mkdir -p "$t/bin"
stub() {
    printf '#!/usr/bin/env bash\necho "%s $*" >>"$STATE/calls"\n%s\n' "$1" "$2" >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
# sudo runs its command, after any VAR=value words (as sudo takes them).
stub sudo 'exec env "$@"'
stub systemd-detect-virt 'cat "$STATE/virt"; [[ $(cat "$STATE/virt") != none ]]'
stub modinfo ':'
stub ip '[[ $1 != link || $2 != show ]] || [[ -e $STATE/link-$3 ]]'
stub docker ':'
stub losetup 'if [[ $* == "--list --noheadings --output NAME --associated "* ]]; then cat "$STATE/loops" 2>/dev/null; fi; :'
stub systemctl 'case "$*" in
    "is-active --quiet "*) [[ -e $STATE/active-$3 ]] ;;
    "show -p LoadState --value "*) echo not-found ;;
esac'
stub fallocate 'truncate -s "$2" "$3"'
stub df 'printf "Avail\n%s\n" "$(cat "$STATE/avail")"'
# install drops -o and -g: the test is not root.
stub install 'args=(); while (($#)); do case $1 in -o | -g) shift 2 ;; *) args+=("$1"); shift ;; esac; done
exec /usr/bin/install "${args[@]}"'
stub chown ':'
# rm and rmdir delete only under $STATE: nothing outside the case can go.
stub rm 'for a; do [[ $a != "$STATE"/* ]] || /bin/rm -rf -- "$a"; done'
stub rmdir 'for a; do [[ $a != "$STATE"/* ]] || /bin/rmdir -- "$a" 2>/dev/null; done; :'
stub lsblk 'if [[ $1 == -dn ]]; then cat "$STATE/type-${5##*/}" 2>/dev/null || echo disk; else echo "${5##*/}"; cat "$STATE/children-${5##*/}" 2>/dev/null; fi; :'
stub findmnt 'case "$*" in
    "-rn -S "*) awk -v d="$3" "\$1 == d {print \$3}" "$STATE/mounts" 2>/dev/null ;;
    "-rn -v -o SOURCE,FSROOT,TARGET") cat "$STATE/mounts" 2>/dev/null ;;
    "-rn -o TARGET") awk "{print \$3}" "$STATE/mounts" 2>/dev/null ;;
esac; :'
stub pvs 'cat "$STATE/pvs" 2>/dev/null; :'
stub vgs '[[ -e $STATE/vg-exists ]]'
stub lvs 'case "$*" in
    *lv_size*) cat "$STATE/lv-size" ;;
    *lv_attr*) cat "$STATE/lv-attr" 2>/dev/null || echo "-wi-a-----" ;;
    *) [[ -e $STATE/lv-exists ]] ;;
esac'
stub wipefs 'cat "$STATE/sig-${4##*/}" 2>/dev/null; :'
stub blkid '[[ -e $STATE/blkid-${3##*/} ]] || exit 2'
stub mdadm 'case $1 in
    --create) mkdir -p "${2%/*}"; touch "$2"; shift 2; while [[ $1 != -- ]]; do shift; done; shift
        for d; do readlink -f -- "$d"; done >"$STATE/md-members" ;;
    --detail)
        if [[ $2 == --export ]]; then
            echo "MD_LEVEL=$(cat "$STATE/md-level" 2>/dev/null || echo raid1)"
            while read -r m; do echo "MD_DEVICE_dev_${m##*/}_DEV=$m"; done <"$STATE/md-members"
        else
            echo "ARRAY /dev/md/ssd metadata=1.2 name=host:ssd UUID=0a1b2c3d:00000000:00000000:00000001"
        fi ;;
esac'
stub update-initramfs ':'
stub pvcreate ':'
stub vgcreate 'echo "$(readlink -f -- "$2") $1" >>"$STATE/pvs"; touch "$STATE/vg-exists"'
stub lvcreate 'touch "$STATE/lv-exists"; mkdir -p "$HOST_ROOT/dev/$8"; truncate -s "${5%b}" "$HOST_ROOT/dev/$8/$7"; echo "${5%b}" >"$STATE/lv-size"'
stub lvremove ':'
# A loop device (/dev/loopN) reads as the case's file $STATE/loopdev: no real device is opened.
loopmap='args=(); for a; do case $a in /dev/loop*) a=$STATE/loopdev ;; if=/dev/loop*) a=if=$STATE/loopdev ;; esac; args+=("$a"); done'
stub blockdev "$loopmap"'; /usr/bin/stat -c %s "${args[1]}"'
stub cmp "$loopmap"'; exec /usr/bin/cmp "${args[@]}"'
stub dd 'if [[ " $* " == *" of="* ]]; then exit 0; fi; '"$loopmap"'; exec /bin/dd "${args[@]}"'
stub modprobe ':'
stub sysctl ':'
stub apt-get ':'
stub apt-mark ':'
stub dpkg-query 'exit 1'
stub ufw ':'
stub swapoff ':'
stub swapon ':'
stub curl 'exit 1'
stub iptables 'if [[ $3 == -S ]]; then cat "$STATE/ipt-$2" 2>/dev/null; fi; :'
stub ip6tables ':'
stub kubeadm 'if [[ $1 == join ]]; then cp "$3" "$STATE/join.yaml"; fi; :'

# --- A fake server ---

S=
# A case: a fresh fake server. Two SSDs (sda, sdb) in the by-id directory, and an HDD (sdc).
fresh() {
    S=$(mktemp -d "$t/case.XXXXXX")
    mkdir -p "$S/root/var/lib" "$S/root/etc/flaminio" "$S/root/opt/flaminio/bin" "$S/by-id" "$S/dev" "$S/proc/sys/net/ipv4" "$S/home"
    mkdir -p "$S/root/etc/systemd/system" "$S/root/etc/modules-load.d" "$S/root/etc/sysctl.d" "$S/root/etc/mdadm"
    mkdir -p "$S/sys/devices/system/clocksource/clocksource0"
    echo tsc >"$S/sys/devices/system/clocksource/clocksource0/current_clocksource"
    echo none >"$S/virt"
    echo $((500 << 30)) >"$S/avail"
    : >"$S/proc/swaps"
    : >"$S/proc/mdstat"
    echo 1 >"$S/proc/sys/net/ipv4/ip_forward"
    local d
    for d in sda sdb sdc; do
        : >"$S/dev/$d"
        mkdir -p "$S/sys/block/$d/queue" "$S/sys/block/$d/holders"
        echo 0 >"$S/sys/block/$d/queue/rotational"
        echo 0 >"$S/sys/block/$d/removable"
    done
    echo 1 >"$S/sys/block/sdc/queue/rotational"
    ln -s "$S/dev/sda" "$S/by-id/ata-SSD_A"
    ln -s "$S/dev/sdb" "$S/by-id/ata-SSD_B"
    ln -s "$S/dev/sdc" "$S/by-id/ata-HDD_C"
    # flaminio-io's clock-check: records, and exits with $STATE/clock-rc.
    printf '#!/usr/bin/env bash\necho "flaminio-io $*" >>"$STATE/calls"\nexit "$(cat "$STATE/clock-rc" 2>/dev/null || echo 0)"\n' \
        >"$S/root/opt/flaminio/bin/flaminio-io"
    chmod 755 "$S/root/opt/flaminio/bin/flaminio-io"
    : >"$S/calls"
}

# run_on_phys's composition (checked below against lib.sh's): common.sh, kubeadm.sh's functions,
# phys-node.sh.
{
    cat "$here/guest/common.sh"
    printf 'kubeadm_functions_only=1\n'
    cat "$here/guest/kubeadm.sh" "$here/host/phys-node.sh"
} >"$t/phys-node"

rc=0
# phys ACTION [VAR=value...]: phys-node.sh ACTION on the case's server, rhythm-backup's
# settings unless overridden. stderr in $S/err.
phys() {
    local action=$1
    shift
    rc=0
    env PATH="$t/bin:$PATH" STATE="$S" HOME="$S/home" FLAMINIO_SCRIPT_TEST=1 HOST_ROOT="$S/root" BYID_DIR="$S/by-id" \
        SYSFS="$S/sys" PROC_DIR="$S/proc" ROOT_UID="$(id -u)" KUBEADM_BIN="$S/kubeadm-bin" K3S_BIN_DIR="$S/k3s" \
        JOIN_FILE="$S/join" PHYS_IO_BIN="$S/root/opt/flaminio/bin/flaminio-io" \
        NODE_NAME=rhythm-backup NODE_IP=10.77.0.6 DATA_MODE=lvm DATA_GIB=1 MD_NAME=ssd VG=ssd LV=flaminio-data \
        MD_DISKS="$S/by-id/ata-SSD_A $S/by-id/ata-SSD_B" DATA_FILE=/var/lib/flaminio-lab/data.img \
        KUBERNETES_VERSION=v1.35.0 KUBERNETES_CNI_VERSION=1.8.0 KUBERNETES_APT_KEY_FPR=DE15B14486CD377B9E876E1A234654DA9A296436 \
        CONTAINERD_VERSION=2.3.8 CONTAINERD_SHA256="$(printf '%064d' 1)" RUNC_VERSION=v1.5.3 RUNC_SHA256="$(printf '%064d' 2)" \
        "$@" bash ${PHYS_TEST_TRACE:+-x} "$t/phys-node" "$action" >"$S/out" 2>"$S/err" || rc=$?
}
refused() { # WHAT MESSAGE-PART
    if ((rc == 0)); then
        fail "$1: exit 0, want a refusal"
    elif ! grep -qF -- "$2" "$S/err"; then
        fail "$1: refused without '$2': $(tail -1 "$S/err")"
    fi
}
ok() { ((rc == 0)) || fail "$1: exit $rc ($(tail -1 "$S/err"))"; }
called() { grep -qE -- "$2" "$S/calls" || fail "$1: no call matching '$2'"; }
not_called() { ! grep -E -- "$2" "$S/calls" >/dev/null || fail "$1: a call matching '$2': $(grep -E -- "$2" "$S/calls" | head -2 | tr '\n' ';')"; }
# Every disk-level command names only the allowlist, its disks, the array or the volume.
only_allowed() {
    local bad
    bad=$(grep -E '^(mdadm|wipefs|blkid|pvcreate|vgcreate|lvcreate|lvremove|dd|blockdev|update-initramfs) ' "$S/calls" |
        grep -E 'sdc|HDD_C|/dev/sd[a-z]|/dev/nvme' | grep -vE "$S/(by-id/ata-SSD_[AB]|dev/sd[ab])" || true)
    [[ -z $bad ]] || fail "$1: another disk named: $bad"
    grep -qE 'HDD_C|/sdc' "$S/calls" && fail "$1: the HDD was named: $(grep -E 'HDD_C|/sdc' "$S/calls" | head -1)"
}

# --- The data disks (lvm) ---

fresh
phys disk MD_DISKS="$S/by-id/ata-SSD_A"
refused "one disk" "exactly two disks"
not_called "one disk" '^mdadm --create'
fresh
phys disk MD_DISKS="$S/by-id/ata-SSD_A $S/by-id/ata-SSD_A"
refused "the same disk twice" "the same disk twice"
fresh
phys disk MD_DISKS="$S/by-id/ata-SSD_A $S/by-id/ata-SSD_B $S/by-id/ata-HDD_C"
refused "three disks" "exactly two disks"
fresh
phys disk MD_DISKS="$S/by-id/ata-SSD_A $S/dev/sdb"
refused "a disk outside the by-id directory" "is not a $S/by-id path"
not_called "a disk outside the by-id directory" '^(mdadm|wipefs|blkid) '

# Each re-check refuses before the array, and names no other disk.
recheck() { # WHAT MESSAGE SETUP
    fresh
    eval "$3"
    phys disk
    refused "$1" "$2"
    not_called "$1" '^mdadm --create'
    not_called "$1" '^(pvcreate|vgcreate|lvcreate|dd) '
}
recheck "a signature on the second disk" "has signatures" 'echo "0x438 ext4" >"$S/sig-sdb"'
recheck "blkid's signature" "blkid finds a signature" 'touch "$S/blkid-sda"'
recheck "a holder" "is held by" 'touch "$S/sys/block/sdb/holders/dm-0"'
recheck "a mount" "is mounted on" 'echo "$S/dev/sda / /mnt/x" >"$S/mounts"'
recheck "a partition" "has partitions" 'echo sdb1 >"$S/children-sdb"'
recheck "a rotational disk" "is rotational" 'echo 1 >"$S/sys/block/sdb/queue/rotational"'
recheck "a removable disk" "is removable" 'echo 1 >"$S/sys/block/sda/removable"'
recheck "a partition, not a disk" "not a whole disk" 'echo part >"$S/type-sda"'
recheck "swap" "is swap" 'echo "$S/dev/sda partition 0 0 -2" >"$S/proc/swaps"'
recheck "an md member" "is in an md array" 'echo "md0 : active raid1 sdb[1]" >"$S/proc/mdstat"'
recheck "an LVM physical volume" "is an LVM physical volume" 'echo "$S/dev/sda" >"$S/pvs"'
recheck "the HDD in the allowlist" "is rotational" 'ln -sfn "$S/dev/sdc" "$S/by-id/ata-SSD_B"'

# A clean run: the array over the two by-id disks, the initramfs, the group, the volume with
# both ends zeroed, a blank device.
fresh
phys disk
ok "the data disks"
grep -qxF "mdadm --create $S/root/dev/md/ssd --name=ssd --level=1 --raid-devices=2 --metadata=1.2 --run -- $S/by-id/ata-SSD_A $S/by-id/ata-SSD_B" "$S/calls" ||
    fail "mdadm --create: $(grep '^mdadm --create' "$S/calls")"
called "the data disks" '^wipefs --no-act --noheadings -- .*/dev/sda$'
called "the data disks" '^wipefs --no-act --noheadings -- .*/dev/sdb$'
called "the data disks" '^update-initramfs -u$'
grep -q 'UUID=0a1b2c3d' "$S/root/etc/mdadm/mdadm.conf" 2>/dev/null || fail "the array is not in mdadm.conf"
called "the data disks" "^lvcreate -y --wipesignatures y -L $((1 << 30))b -n flaminio-data ssd$"
called "the data disks" "^dd if=/dev/zero of=$S/root/dev/ssd/flaminio-data bs=1M count=1 oflag=direct conv=notrunc status=none$"
called "the data disks" "^dd if=/dev/zero of=$S/root/dev/ssd/flaminio-data bs=1M count=1 seek=1023 "
[[ $(cat "$S/out") == "$S/root/dev/ssd/flaminio-data blank" ]] || fail "the data disks: printed '$(cat "$S/out")'"
only_allowed "the data disks"
not_called "the data disks" '^(vgremove|pvremove|lvremove|swapoff) '
# Again: nothing made twice; mdadm.conf left as it is.
: >"$S/calls"
phys disk
ok "the data disks again"
not_called "the data disks again" '^(mdadm --create|update-initramfs|pvcreate|vgcreate|lvcreate|dd if=/dev/zero)'
[[ $(grep -c UUID= "$S/root/etc/mdadm/mdadm.conf") == 1 ]] || fail "mdadm.conf: the array twice"
# A used device is not blank: either superblock copy.
printf 'x' | /bin/dd of="$S/root/dev/ssd/flaminio-data" conv=notrunc status=none
phys disk-path
[[ $rc == 0 && $(cat "$S/out") == *" used" ]] || fail "disk-path with data at the start: '$(cat "$S/out")'"
truncate -s 0 "$S/root/dev/ssd/flaminio-data" && truncate -s $((1 << 30)) "$S/root/dev/ssd/flaminio-data"
printf 'x' | /bin/dd of="$S/root/dev/ssd/flaminio-data" bs=1 seek=$(((1 << 30) - 10)) conv=notrunc status=none
phys disk-path
[[ $rc == 0 && $(cat "$S/out") == *" used" ]] || fail "disk-path with data at the end: '$(cat "$S/out")'"
# An array that exists over other disks.
fresh
mkdir -p "$S/root/dev/md" && : >"$S/root/dev/md/ssd"
printf '%s\n' "$S/dev/sda" "$S/dev/sdc" >"$S/md-members"
phys disk
refused "an array over another disk" "members are"
not_called "an array over another disk" '^(mdadm --create|pvcreate|vgcreate|lvcreate)'
fresh
mkdir -p "$S/root/dev/md" && : >"$S/root/dev/md/ssd"
printf '%s\n' "$S/dev/sda" "$S/dev/sdb" >"$S/md-members"
echo raid0 >"$S/md-level"
phys disk
refused "a RAID0 array" "is not RAID1"
# A volume group of that name on something else.
fresh
touch "$S/vg-exists"
echo "$S/dev/sdc ssd" >"$S/pvs"
phys disk
refused "a volume group elsewhere" "is not on"
not_called "a volume group elsewhere" '^(lvcreate|vgcreate) '

# --- The image file (file) ---

fresh
mkdir -p "$S/sys/block/loop7/loop"
echo 1 >"$S/sys/block/loop7/loop/dio"
echo /dev/loop7 >"$S/loops"
truncate -s $((1 << 30)) "$S/loopdev"
phys disk DATA_MODE=file
ok "the image file"
f=$S/root/var/lib/flaminio-lab/data.img
[[ $(stat -c %s "$f" 2>/dev/null) == $((1 << 30)) ]] || fail "the image file: not 1 GiB"
[[ $(cat "$f.flaminio" 2>/dev/null) == "inode $(stat -c %i "$f") size $((1 << 30))" ]] || fail "the image file's marker: $(cat "$f.flaminio" 2>&1)"
grep -qxF "ExecStart=/usr/sbin/losetup --find --nooverlap --direct-io=on /var/lib/flaminio-lab/data.img" \
    "$S/root/etc/systemd/system/flaminio-data-loop.service" 2>/dev/null || fail "the loop unit's ExecStart"
called "the image file" '^systemctl enable --quiet flaminio-data-loop.service$'
[[ $(cat "$S/out") == "/dev/loop7 blank" ]] || fail "the image file: printed '$(cat "$S/out")'"
not_called "the image file" '^(mdadm|wipefs|pvcreate|vgcreate|lvcreate) '
: >"$S/calls"
phys disk DATA_MODE=file
ok "the image file again"
not_called "the image file again" '^fallocate '
# Not ours: no marker, or another file.
fresh
mkdir -p "$S/root/var/lib/flaminio-lab"
truncate -s $((1 << 30)) "$S/root/var/lib/flaminio-lab/data.img"
phys disk DATA_MODE=file
refused "an image file without a marker" "is not the one phys-up made"
not_called "an image file without a marker" '^(fallocate|systemctl enable|losetup) '
fresh
mkdir -p "$S/sys/block/loop7/loop"
echo 0 >"$S/sys/block/loop7/loop/dio"
truncate -s $((1 << 30)) "$S/loopdev"
echo /dev/loop7 >"$S/loops"
phys disk DATA_MODE=file
refused "a loop device without direct I/O" "does not use direct I/O"
fresh
phys disk DATA_MODE=file DATA_FILE=/srv/data.img
refused "an image file elsewhere" "DATA_FILE must be"
not_called "an image file elsewhere" '^fallocate '
fresh
echo $((10 << 30)) >"$S/avail"
phys disk DATA_MODE=file
refused "too little space" "GiB to spare needed"
not_called "too little space" '^fallocate '

# --- The clock contract ---

c=$S/root/etc/flaminio/clock-contract.json
want_contract() {
    cat <<EOF
{
  "version": 1,
  "profile": "physical-boottime-v1",
  "node": "rhythm-backup",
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
fresh
c=$S/root/etc/flaminio/clock-contract.json
phys clock-contract
refused "no attestation" "CLOCK_ATTESTATION=user-2026-12-11"
[[ ! -e $c ]] || fail "no attestation: a contract was written"
not_called "no attestation" '^flaminio-io '
phys clock-contract CLOCK_ATTESTATION=yes
refused "another attestation" "CLOCK_ATTESTATION=user-2026-12-11"
[[ ! -e $c ]] || fail "another attestation: a contract was written"
echo kvm >"$S/virt"
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
refused "a virtual host" "only a physical host"
[[ ! -e $c ]] || fail "a virtual host: a contract was written"
echo none >"$S/virt"
echo hpet >"$S/sys/devices/system/clocksource/clocksource0/current_clocksource"
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
refused "another clock source" "not tsc"
echo tsc >"$S/sys/devices/system/clocksource/clocksource0/current_clocksource"
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
ok "the attested contract"
[[ $(cat "$c" 2>/dev/null) == "$(want_contract)" ]] || fail "the contract: $(cat "$c" 2>&1)"
[[ $(stat -c %a "$c" 2>/dev/null) == 600 ]] || fail "the contract's mode: $(stat -c %a "$c" 2>&1)"
called "the attested contract" "^flaminio-io clock-check --clock-contract $c --json$"
# Again: unchanged. Another file: never replaced.
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
ok "the attested contract again"
sed -i 's/tsc/hpet/' "$c"
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
refused "another contract" "is not exactly the attested contract"
grep -q hpet "$c" || fail "another contract: replaced"
# clock-check refuses: the contract written here goes.
fresh
c=$S/root/etc/flaminio/clock-contract.json
echo 1 >"$S/clock-rc"
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
refused "clock-check refuses" "clock-check refuses this host"
[[ ! -e $c ]] || fail "clock-check refuses: the contract stays"
# flaminio-io must be root-owned and writable by root only.
fresh
chmod 775 "$S/root/opt/flaminio/bin"
phys clock-contract CLOCK_ATTESTATION=user-2026-12-11
refused "a group-writable flaminio-io directory" "is not root-owned, is writable by group or others"
[[ ! -e $S/root/etc/flaminio/clock-contract.json ]] || fail "a group-writable flaminio-io directory: a contract was written"

# --- Kubernetes beside Docker ---

# The join: the separate containerd's socket, the overlay address, swap's check alone ignored,
# the kubelet tolerating swap; never swapoff.
fresh
mkdir -p "$S/root/var/lib/kubelet" "$S/root/run/flaminio-containerd"
(cd "$S/root/run/flaminio-containerd" && python3 -c 'import socket; socket.socket(socket.AF_UNIX).bind("containerd.sock")') # relative: a socket's path is limited to 108 bytes
stub dpkg-query 'case $4 in kubernetes-cni) echo "hi 1.8.0-1.1" ;; *) echo "hi 1.35.0-1.1" ;; esac'
printf '%s sha256:%064d\n' abcdef.0123456789abcdef 7 >"$S/join"
touch "$S/kubeadm-bin" && chmod +x "$S/kubeadm-bin" && cp "$t/bin/kubeadm" "$S/kubeadm-bin"
phys join SERVER_IP=10.77.0.3
ok "the join"
[[ ! -e $S/join ]] || fail "the join: the token file stays"
j=$S/join.yaml
grep -qxF "  criSocket: unix://$S/root/run/flaminio-containerd/containerd.sock" "$j" 2>/dev/null || fail "the join: criSocket"
grep -qxF "    - {name: node-ip, value: 10.77.0.6}" "$j" 2>/dev/null || fail "the join: node-ip"
grep -qxF "    - {name: node-labels, value: flaminio.io/storage=true}" "$j" 2>/dev/null || fail "the join: node label"
if [[ $(grep -c ignorePreflightErrors "$j" 2>/dev/null) != 1 ]] || ! grep -qxF "  ignorePreflightErrors: [Swap]" "$j"; then
    fail "the join: ignorePreflightErrors $(grep ignorePreflightErrors "$j" 2>&1)"
fi
[[ $(cat "$S/root/etc/kubernetes/flaminio-patches/kubeletconfiguration+merge.json" 2>/dev/null) == '{"failSwapOn":false,"memorySwap":{"swapBehavior":"NoSwap"}}' ]] ||
    fail "the join: the kubelet's swap patch"
grep -qxF "    token: abcdef.0123456789abcdef" "$j" || fail "the join: token"
grep -q 'abcdef' "$S/calls" && fail "the join: the token on a command line"
not_called "the join" '^(swapoff|docker) '
stub dpkg-query 'exit 1'
# The install: br_netfilter, never swapoff (it stops at the kubelet check, past every host change).
fresh
mkdir -p "$S/root/var/lib/kubelet"
phys k8s-install
called "k8s-install" '^modprobe br_netfilter$'
not_called "k8s-install" '^swapoff'
[[ $(cat "$S/root/etc/modules-load.d/flaminio-k8s.conf" 2>/dev/null) == br_netfilter ]] || fail "k8s-install: modules-load file"
[[ -e $S/root/var/lib/flaminio-lab/k8s ]] || fail "k8s-install: no ownership marker"
# The separate containerd: its own root, state, socket and runc; NRI off; Docker's untouched.
fresh
mkdir -p "$S/root/opt/flaminio-k8s/bin"
printf '#!/usr/bin/env bash\necho "containerd github.com/containerd/containerd v2.3.8 x"\n' >"$S/root/opt/flaminio-k8s/bin/containerd"
printf '#!/usr/bin/env bash\necho "runc version 1.5.3"\n' >"$S/root/opt/flaminio-k8s/bin/runc"
printf '#!/usr/bin/env bash\necho "ctr $*" >>"$STATE/calls"\n' >"$S/root/opt/flaminio-k8s/bin/ctr"
chmod +x "$S/root/opt/flaminio-k8s/bin"/*
phys containerd
ok "containerd"
cfg=$S/root/etc/flaminio-containerd/config.toml
for line in "root = \"$S/root/var/lib/flaminio-containerd\"" "state = \"$S/root/run/flaminio-containerd\"" \
    "  address = \"$S/root/run/flaminio-containerd/containerd.sock\"" "  BinaryName = \"$S/root/opt/flaminio-k8s/bin/runc\"" \
    "  SystemdCgroup = true" "  disable = true" "  path = \"$S/root/opt/flaminio-k8s/containerd-opt\""; do
    grep -qxF -- "$line" "$cfg" 2>/dev/null || fail "containerd's configuration: no line '$line'"
done
grep -qxF "ExecStart=$S/root/opt/flaminio-k8s/bin/containerd --config $cfg" "$S/root/etc/systemd/system/flaminio-containerd.service" ||
    fail "containerd's unit: ExecStart"
called "containerd" '^systemctl restart flaminio-containerd.service$'

# --- The uninstall ---

ipt_filter() {
    cat <<'EOF'
-P INPUT DROP
-P FORWARD DROP
-N DOCKER-USER
-N ufw-before-input
-N KUBE-FORWARD
-N KUBE-SERVICES
-N FLANNEL-FWD
-A INPUT -j ufw-before-input
-A INPUT -m comment --comment "kubernetes health check service ports" -j KUBE-NODEPORTS
-A FORWARD -j DOCKER-USER
-A FORWARD -m comment --comment "kubernetes forwarding rules" -j KUBE-FORWARD
-A FORWARD -m comment --comment "flanneld forward" -j FLANNEL-FWD
-A FORWARD -i docker0 -o docker0 -j ACCEPT
-A KUBE-FORWARD -m conntrack --ctstate INVALID -j DROP
-A FLANNEL-FWD -s 10.244.0.0/16 -j ACCEPT
EOF
}
uninstall_case() {
    fresh
    mkdir -p "$S/root/etc/kubernetes" "$S/root/var/lib/kubelet" "$S/root/etc/wireguard" "$S/root/var/lib/flaminio-lab"
    printf '%s\n[Interface]\n' "# flaminio-lab overlay (scripts/lab.sh mesh up)" >"$S/root/etc/wireguard/wg0.conf"
    cp "$t/bin/kubeadm" "$S/kubeadm-bin"
    ipt_filter >"$S/ipt-filter"
    touch "$S/lv-exists"
    echo $((1 << 30)) >"$S/lv-size"
}
uninstall_case
phys uninstall
ok "the uninstall"
called "the uninstall" "^kubeadm reset -f --cri-socket unix://$S/root/run/flaminio-containerd/containerd.sock$"
called "the uninstall" '^lvremove -y ssd/flaminio-data$'
not_called "the uninstall" '^(mdadm|vgremove|pvremove|wipefs|update-initramfs|swapoff|docker) '
not_called "the uninstall" '(/etc/containerd|/run/containerd([/ ]|$)|/var/lib/containerd|[ /]containerd\.service|/usr/bin/containerd)'
not_called "the uninstall" '^systemctl .*docker'
[[ ! -e $S/root/etc/wireguard/wg0.conf ]] || fail "the uninstall: the lab's wg0.conf stays"
# iptables: Kubernetes' and flannel's rules and chains only.
dels=$(grep '^iptables -t filter -D ' "$S/calls" | sed 's/^iptables -t filter -D //')
want=$'INPUT -m comment --comment kubernetes health check service ports -j KUBE-NODEPORTS\nFORWARD -m comment --comment kubernetes forwarding rules -j KUBE-FORWARD\nFORWARD -m comment --comment flanneld forward -j FLANNEL-FWD'
[[ $dels == "$want" ]] || fail "the uninstall's iptables deletions: $(tr '\n' ';' <<<"$dels")"
[[ $(grep -cE '^iptables -t filter -[FX] (KUBE-FORWARD|KUBE-SERVICES|FLANNEL-FWD)$' "$S/calls") == 6 &&
    $(grep -cE '^iptables -t filter -[FX] ' "$S/calls") == 6 ]] || fail "the uninstall's iptables chains: $(grep -E '^iptables -t filter -[FX]' "$S/calls" | tr '\n' ';')"
# Refusals, before anything is removed.
uninstall_case
echo "/dev/ublkb3 / $S/root/var/lib/kubelet/pods/x" >"$S/mounts"
phys uninstall
refused "the uninstall with a Flaminio mount" "a Flaminio volume is mounted"
not_called "the uninstall with a Flaminio mount" '^(kubeadm|lvremove|rm|systemctl disable) '
uninstall_case
touch "$S/active-flaminio-node"
phys uninstall
refused "the uninstall with the node running" "flaminio-node runs"
not_called "the uninstall with the node running" '^(kubeadm|lvremove|rm) '
uninstall_case
echo "-wi-ao----" >"$S/lv-attr"
phys uninstall
refused "the uninstall with the volume open" "is open"
not_called "the uninstall with the volume open" '^lvremove '
# A foreign wg0 stays.
uninstall_case
printf '[Interface]\n' >"$S/root/etc/wireguard/wg0.conf"
phys uninstall
[[ -e $S/root/etc/wireguard/wg0.conf ]] || fail "the uninstall removed a wg0.conf that is not the lab's"
# The image file: removed only if ours.
uninstall_case
mkdir -p "$S/root/var/lib/flaminio-lab"
f=$S/root/var/lib/flaminio-lab/data.img
truncate -s $((1 << 30)) "$f"
echo "inode $(stat -c %i "$f") size $((1 << 30))" >"$f.flaminio"
phys uninstall DATA_MODE=file
ok "the uninstall of the image file"
[[ ! -e $f && ! -e $f.flaminio ]] || fail "the uninstall of the image file: it stays"
called "the uninstall of the image file" '^systemctl disable --now --quiet flaminio-data-loop.service$'
not_called "the uninstall of the image file" '^lvremove '
uninstall_case
truncate -s $((1 << 30)) "$S/root/var/lib/flaminio-lab/data.img"
phys uninstall DATA_MODE=file
refused "the uninstall of a foreign image file" "left in place"
[[ -e $S/root/var/lib/flaminio-lab/data.img ]] || fail "the uninstall removed a foreign image file"

# --- preflight ---

fresh
phys preflight
ok "preflight"
fresh
mkdir -p "$S/root/etc/wireguard" && printf '[Interface]\n' >"$S/root/etc/wireguard/wg0.conf"
phys preflight
refused "preflight with a foreign wg0" "not the lab overlay's"
fresh
touch "$S/link-wg0"
phys preflight
refused "preflight with a wg0 interface" "not the lab overlay's"
fresh
mkdir -p "$S/root/etc/kubernetes"
phys preflight
refused "preflight with a foreign Kubernetes" "not by phys-up"
fresh
echo kvm >"$S/virt"
phys preflight
refused "preflight on a VM" "only a physical host"

# --- io-install: only the binary lab.sh built ---

fresh
mkdir -p "$S/home/.flaminio-lab"
echo binary >"$S/home/.flaminio-lab/flaminio-io"
phys io-install IO_SHA256="$(printf '%064d' 3)"
refused "io-install of another binary" "is not the binary lab.sh built"
not_called "io-install of another binary" '^install .*flaminio-io'

# Docker is only ever read: across every case above, docker ran for nothing, and no command
# named Docker's containerd, its unit or crictl's system configuration.
grep -h '^docker ' "$t"/case.*/calls >/dev/null 2>&1 && fail "docker was called outside docker-snapshot"
grep -hE '(/etc/containerd|/run/containerd([/ ]|$)|/var/lib/containerd|[ /]containerd\.service|/usr/bin/containerd|/etc/crictl)' "$t"/case.*/calls &&
    fail "a command named Docker's containerd (above)"
fresh
stub docker 'echo "docker $*" >>"$STATE/docker"; case $1 in ps) [[ $2 == -q ]] && echo id1 || echo "gymreel-api-1 Up 3 days" ;; inspect) echo "/gymreel-api-1 id1 running 2026-12-01T00:00:00Z 0" ;; esac'
phys docker-snapshot
ok "docker-snapshot"
[[ $(cat "$S/out") == "/gymreel-api-1 id1 running 2026-12-01T00:00:00Z 0" ]] || fail "docker-snapshot: '$(cat "$S/out")'"
[[ $(cut -d' ' -f2 "$S/docker" | sort -u | tr '\n' ' ') == "inspect ps " ]] || fail "docker-snapshot ran: $(tr '\n' ';' <"$S/docker")"
stub docker ':'

# --- lib.sh: the Docker guard, run_on_phys ---

# shellcheck disable=SC2030,SC2031 # each subshell sources lib.sh with its own state directory
(
    export LOCAL_STATE_DIR=$t/lab
    # shellcheck source=../lib.sh
    source "$here/lib.sh"
    set +e
    snap_a="/gymreel-api-1 id1 running 2026-12-01T00:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0"
    phys_guard_check "$snap_a" "$snap_a" >/dev/null || fail "guard: an unchanged snapshot refused"
    phys_guard_check "$snap_a" "$snap_a
/new-1 id9 running 2026-12-11T00:00:00Z 0" >/dev/null || fail "guard: a new container refused"
    phys_guard_check "$snap_a" "/gymreel-api-1 id1 running 2026-12-11T09:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" >/dev/null && fail "guard: a restart (start time) passed"
    phys_guard_check "$snap_a" "/gymreel-api-1 id1 running 2026-12-01T00:00:00Z 1
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" >/dev/null && fail "guard: a restart (count) passed"
    phys_guard_check "$snap_a" "/gymreel-api-1 id1 running 2026-12-01T00:00:00Z 0" >/dev/null && fail "guard: a stopped container passed"
    phys_guard_check "$snap_a" "/gymreel-api-1 id7 running 2026-12-01T00:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" >/dev/null && fail "guard: a recreated container passed"
    (phys_guard_ready "$PHYS_B" "$snap_a") 2>/dev/null || fail "guard: rhythm-backup's app running refused"
    (phys_guard_ready "$PHYS_B" "/other-1 id3 running 2026-12-01T00:00:00Z 0") 2>/dev/null && fail "guard: no gymreel container passed"
    (phys_guard_ready "$PHYS_B" "") 2>/dev/null && fail "guard: no container at all passed on rhythm-backup"
    (phys_guard_ready "$PHYS_A" "") 2>/dev/null || fail "guard: rhythm without containers refused"
    (phys_guard_ready "$PHYS_B" "$snap_a
/gymreel-worker-1 id4 restarting 2026-12-01T00:00:00Z 3") 2>/dev/null && fail "guard: a restarting container passed"
    # phys_guarded: the command between the two snapshots; a restart afterwards stops it.
    snaps=$t/snaps
    phys_snapshot() {
        local n
        n=$(($(cat "$snaps.n" 2>/dev/null || echo 0) + 1))
        echo "$n" >"$snaps.n"
        cat "$snaps.$n"
    }
    step() { echo ran >>"$t/step"; }
    guarded() { # SNAPSHOT-AFTER CMD...
        rm -f "$snaps".* "$t/step"
        printf '%s\n' "$snap_a" >"$snaps.1"
        printf '%s\n' "$1" >"$snaps.2"
        shift
        (phys_guarded "$PHYS_B" "a step" "$@") 2>"$t/guard.err"
    }
    guarded "$snap_a" step || fail "phys_guarded: an unchanged app stopped the step"
    [[ $(cat "$t/step" 2>/dev/null) == ran ]] || fail "phys_guarded: the step did not run"
    [[ $(cat "$snaps.n") == 2 ]] || fail "phys_guarded: $(cat "$snaps.n") snapshots, not 2"
    guarded "/gymreel-api-1 id1 running 2026-12-11T09:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" step && fail "phys_guarded: a restart passed"
    grep -q 'stopped or restarted' "$t/guard.err" || fail "phys_guarded: no restart message: $(tail -1 "$t/guard.err")"
    guarded "$snap_a" false && fail "phys_guarded: a failing step passed"
    rm -f "$snaps".* "$t/step"
    echo "/x-1 id5 running 2026-12-01T00:00:00Z 0" >"$snaps.1"
    (phys_guarded "$PHYS_B" "a step" step) 2>/dev/null && fail "phys_guarded: ran without rhythm-backup's app"
    [[ ! -e $t/step ]] || fail "phys_guarded: the step ran without rhythm-backup's app"
    # A die in the step ends the step only: the guard still checks afterwards.
    guarded "/gymreel-api-1 id1 running 2026-12-11T09:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" die "the step died" && fail "phys_guarded: a dying step passed"
    grep -q 'stopped or restarted' "$t/guard.err" || fail "phys_guarded: no check after a dying step"
    # run_on_phys: common.sh, kubeadm.sh's functions, then phys-node.sh; other scripts after
    # common.sh alone.
    phys_ssh() { cat >"$t/sent"; }
    run_on_phys "$PHYS_B" "$SCRIPTS/host/phys-node.sh" status
    cmp -s "$t/sent" "$t/phys-node" || fail "run_on_phys: phys-node.sh is not sent as the test runs it"
    run_on_phys "$PHYS_B" "$SCRIPTS/guest/node.sh" status
    cmp -s "$t/sent" <(cat "$SCRIPTS/guest/common.sh" "$SCRIPTS/guest/node.sh") || fail "run_on_phys: node.sh not after common.sh alone"
    # The node ids: metadata ids and Node names.
    for n in "$PHYS_A" "$PHYS_B"; do
        [[ $n =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ && $n =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]] || fail "node id '$n'"
    done
    # The allowlist in lab.conf: two by-id disks.
    read -r -a d <<<"$PHYS_B_MD_DISKS"
    [[ ${#d[@]} == 2 && ${d[0]} == /dev/disk/by-id/* && ${d[1]} == /dev/disk/by-id/* && ${d[0]} != "${d[1]}" ]] ||
        fail "lab.conf's PHYS_B_MD_DISKS: '$PHYS_B_MD_DISKS'"
    exit "$failed"
) || fail "the lib.sh checks (above)"

# --- lab.sh: the overlay mark, the CSI test's nodes ---

# shellcheck disable=SC2030,SC2031 # each subshell sources lib.sh with its own state directory
(
    export LOCAL_STATE_DIR=$t/lab
    # shellcheck source=../lib.sh
    source "$here/lib.sh"
    extract() {
        awk -v f="$1() {" '
            index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
            on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/lab.sh"
    }
    for f in csi_test_nodes csi_test_manifest member_host member_port wg_endpoint; do
        # shellcheck source=/dev/null
        source <(extract "$f")
        declare -F "$f" >/dev/null || fail "$f not found in lab.sh"
    done
    mark=$(sed -n 's/^WG_MARK="\(.*\)"$/\1/p' "$SCRIPTS/lab.sh")
    [[ -n $mark && $(sed -n 's/^wg_mark="\(.*\)"$/\1/p' "$SCRIPTS/host/phys-node.sh") == "$mark" ]] ||
        fail "lab.sh's WG_MARK and phys-node.sh's wg_mark differ"
    set +e
    # The overlay's endpoints: on the same server, the VM's address or the bridge's; across, the
    # server's uplink, with the VM's port forward or the server's own port.
    while read -r from to want; do
        got=$(wg_endpoint "$from" "$to")
        [[ $got == "$want" ]] || fail "wg_endpoint $from $to: $got, want $want"
    done <<EOF
$PHYS_A $VM_A $VM_A_IP:$WG_PORT
$VM_A $PHYS_A $PHYS_BRIDGE_IP:$PHYS_WG_PORT
$PHYS_B $VM_B $VM_B_IP:$WG_PORT
$PHYS_A $PHYS_B $HOST_B_IP:$PHYS_WG_PORT
$PHYS_B $PHYS_A $HOST_A_IP:$PHYS_WG_PORT
$PHYS_A $VM_B $HOST_B_IP:$VM_B_WG_FWD
$VM_B $PHYS_A $HOST_A_IP:$PHYS_WG_PORT
$VM_A $PHYS_B $HOST_B_IP:$PHYS_WG_PORT
$VM_A $VM_B $HOST_B_IP:$VM_B_WG_FWD
$VM_B $VM_A $HOST_A_IP:$VM_A_WG_FWD
EOF
    [[ -z $(CSI_TEST_NODES='' csi_test_nodes) ]] || fail "csi_test_nodes: not empty by default"
    [[ $(CSI_TEST_NODES='rhythm rhythm-backup' csi_test_nodes) == "rhythm rhythm-backup" ]] || fail "csi_test_nodes: the two servers"
    for bad in "rhythm" "rhythm rhythm" "a b c" "Rhythm b" "a;b c"; do
        (CSI_TEST_NODES=$bad csi_test_nodes) >/dev/null 2>&1 && fail "csi_test_nodes: '$bad' passed"
    done
    cmp -s <(csi_test_manifest) "$REPO_ROOT/deploy/lab/csi-test.yaml" || fail "csi_test_manifest: the default changed the manifest"
    m=$(csi_test_manifest rhythm rhythm-backup)
    diff <(grep -vxF -f "$REPO_ROOT/deploy/lab/csi-test.yaml" <<<"$m") <(printf '%s\n' "      affinity:" "        nodeAffinity:" \
        "          requiredDuringSchedulingIgnoredDuringExecution:" "            nodeSelectorTerms:" "              - matchFields:" \
        "                  - {key: metadata.name, operator: In, values: [rhythm, rhythm-backup]}") >/dev/null ||
        fail "csi_test_manifest: the added lines: $(grep -vxF -f "$REPO_ROOT/deploy/lab/csi-test.yaml" <<<"$m" | tr '\n' ';')"
    [[ $(grep -A1 -xF "      terminationGracePeriodSeconds: 5" <<<"$m" | tail -1) == "      affinity:" ]] ||
        fail "csi_test_manifest: the affinity is not in the pod spec"
    exit "$failed"
) || fail "the lab.sh checks (above)"

# The scripts never turn swap off, and phys-node.sh names none of Docker's containerd paths.
grep -nE '(^|[^-])swapoff' "$here/host/phys-node.sh" "$here/lab.sh" "$here/lib.sh" && fail "a script turns swap off (above)"
grep -nE '^[^#]*(/etc/containerd|/run/containerd/|/var/lib/containerd|/usr/bin/containerd)' "$here/host/phys-node.sh" &&
    fail "phys-node.sh names Docker's containerd (above)"

if ((failed)); then
    exit 1
fi
echo "phys-node-test: ok"
