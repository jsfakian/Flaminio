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
# - lab.sh's CSI test node selection (csi_test_nodes, csi_test_manifest), the readonly raw-block
#   step's manifest (csi_block_ro_manifest: each step's objects, its values checked) and the
#   overlay mark shared with phys-node.sh.
# Run by `make lint`.
#
# The stubs are called indirectly, which shellcheck 0.9 (CI) takes for unreachable.
# shellcheck disable=SC2317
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
# sudo runs its command, after any VAR=value words (as sudo takes them). test -b: a file of the
# case is a block device unless $STATE/not-block exists.
stub sudo 'if [[ $1 == test && $2 == -b ]]; then [[ -e $3 && ! -e $STATE/not-block ]]; exit; fi
exec env "$@"'
# timeout 2 bash -c ... _ HOST PORT (port_open): open if $STATE/open-PORT exists.
stub timeout '[[ -e $STATE/open-$7 ]]'
stub systemd-detect-virt 'cat "$STATE/virt"; [[ $(cat "$STATE/virt") != none ]]'
stub modinfo ':'
stub ip '[[ $1 != link || $2 != show ]] || [[ -e $STATE/link-$3 ]]'
stub docker ':'
stub losetup 'if [[ $* == "--list --noheadings --output NAME --associated "* ]]; then cat "$STATE/loops" 2>/dev/null; fi; :'
# systemctl: active-UNIT, started-UNIT (ActiveEnterTimestamp) and reload-UNIT (NeedDaemonReload,
# "no" without it) in the case's state.
stub systemctl 'case "$*" in
    "is-active --quiet "*) [[ -e $STATE/active-$3 ]] ;;
    "show -p LoadState --value "*) echo not-found ;;
    "show --timestamp=unix -p ActiveEnterTimestamp --value "*) cat "$STATE/started-$6" 2>/dev/null ;;
    "show -p NeedDaemonReload --value "*) cat "$STATE/reload-$5" 2>/dev/null || echo no ;;
esac'
# stat -c %Y|%Z -- FILE: $STATE/mtime-NAME or ctime-NAME if there (a ctime cannot be set), else
# the file's own.
stub stat 'if [[ $1 == -c && ($2 == %Y || $2 == %Z) ]]; then
    k=mtime; [[ $2 == %Y ]] || k=ctime
    if [[ -e $STATE/$k-${4##*/} ]]; then cat "$STATE/$k-${4##*/}"; exit; fi
fi
exec /usr/bin/stat "$@"'
stub fallocate 'truncate -s "$2" "$3"'
stub df 'printf "Avail\n%s\n" "$(cat "$STATE/avail")"'
# install drops -o and -g: the test is not root. It fails for the path in $STATE/install-fails.
stub install '[[ ! -e $STATE/install-fails || $* != *"$(cat "$STATE/install-fails")" ]] || exit 1
args=(); while (($#)); do case $1 in -o | -g) shift 2 ;; *) args+=("$1"); shift ;; esac; done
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
    *lv_tags*) echo "  $(cat "$STATE/lv-tags" 2>/dev/null)" ;;
    *) [[ -e $STATE/lv-exists ]] ;;
esac'
stub lvchange '[[ $1 != --addtag ]] || echo "$2" >"$STATE/lv-tags"'
stub wipefs 'cat "$STATE/sig-${4##*/}" 2>/dev/null; :'
stub blkid '[[ -e $STATE/blkid-${3##*/} ]] || exit 2'
stub mdadm 'case $1 in
    --create) # As mdadm 4.3: a "--" drops the devices after it.
        for d; do [[ $d != -- ]] || { echo "mdadm: You haven'"'"'t given enough devices (real or missing) to create this array" >&2; exit 1; }; done
        mkdir -p "${2%/*}"; touch "$2"; shift 2
        for d; do [[ $d == -* ]] || readlink -f -- "$d"; done >"$STATE/md-members" ;;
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
# lvcreate -y --wipesignatures y --addtag TAG -L SIZEb -n LV VG
stub lvcreate 'touch "$STATE/lv-exists"; mkdir -p "$HOST_ROOT/dev/${10}"; truncate -s "${7%b}" "$HOST_ROOT/dev/${10}/$9"
echo "${7%b}" >"$STATE/lv-size"; echo "$5" >"$STATE/lv-tags"'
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
stub iptables 'if [[ $1 == -w && $4 == -S ]]; then cat "$STATE/ipt-$3" 2>/dev/null; fi; :'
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
        CLOCK_ATTESTATION=user-2026-12-11 "$@" bash ${PHYS_TEST_TRACE:+-x} "$t/phys-node" "$action" >"$S/out" 2>"$S/err" || rc=$?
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
ln -s "$S/dev/sda" "$S/by-id/wwn-SSD_A"
phys disk MD_DISKS="$S/by-id/ata-SSD_A $S/by-id/wwn-SSD_A"
refused "two names of one disk" "the same disk twice"
not_called "two names of one disk" '^(mdadm|wipefs|blkid) '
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
grep -qxF "mdadm --create $S/root/dev/md/ssd --name=ssd --level=1 --raid-devices=2 --metadata=1.2 --run $S/by-id/ata-SSD_A $S/by-id/ata-SSD_B" "$S/calls" ||
    fail "mdadm --create: $(grep '^mdadm --create' "$S/calls")"
called "the data disks" '^wipefs --no-act --noheadings -- .*/dev/sda$'
called "the data disks" '^wipefs --no-act --noheadings -- .*/dev/sdb$'
called "the data disks" '^update-initramfs -u$'
grep -q 'UUID=0a1b2c3d' "$S/root/etc/mdadm/mdadm.conf" 2>/dev/null || fail "the array is not in mdadm.conf"
called "the data disks" "^lvcreate -y --wipesignatures y --addtag flaminio-lab-phys -L $((1 << 30))b -n flaminio-data ssd$"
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
# An existing volume (79-U7b-P-17): phys-up's (tagged) is used; an untagged one only if blank,
# then tagged; another size, never.
lv_case() { # TAGS [DATA-AT-START]
    fresh
    mkdir -p "$S/root/dev/md" "$S/root/dev/ssd" && : >"$S/root/dev/md/ssd"
    printf '%s\n' "$S/dev/sda" "$S/dev/sdb" >"$S/md-members"
    echo "ARRAY /dev/md/ssd metadata=1.2 name=host:ssd UUID=0a1b2c3d:00000000:00000000:00000001" >"$S/root/etc/mdadm/mdadm.conf"
    touch "$S/vg-exists" "$S/lv-exists"
    readlink -f "$S/root/dev/md/ssd" | sed 's/$/ ssd/' >"$S/pvs"
    echo $((1 << 30)) >"$S/lv-size"
    truncate -s $((1 << 30)) "$S/root/dev/ssd/flaminio-data"
    [[ -z $1 ]] || echo "$1" >"$S/lv-tags"
    [[ -z ${2:-} ]] || printf 'x' | /bin/dd of="$S/root/dev/ssd/flaminio-data" conv=notrunc status=none
}
lv_case flaminio-lab-phys
phys disk
ok "a tagged volume"
not_called "a tagged volume" '^(lvchange|lvcreate|dd if=/dev/zero)'
lv_case ""
phys disk
ok "an untagged blank volume"
called "an untagged blank volume" '^lvchange --addtag flaminio-lab-phys ssd/flaminio-data$'
not_called "an untagged blank volume" '^(lvcreate|dd if=/dev/zero)'
lv_case "" used
phys disk
refused "an untagged volume with data" "is not phys-up's (no tag flaminio-lab-phys) and is not blank"
not_called "an untagged volume with data" '^(lvchange|lvcreate|dd if=/dev/zero)'
lv_case other-tag
touch "$S/blkid-flaminio-data"
phys disk
refused "a volume of another tag with a signature" "is not blank"
lv_case flaminio-lab-phys
echo $((2 << 30)) >"$S/lv-size"
phys disk
refused "a volume of another size" "exists with another size"
not_called "a volume of another size" '^(lvchange|lvcreate|dd if=/dev/zero)'
# Created, but its path is not a block device: never written.
fresh
touch "$S/not-block"
phys disk
refused "a new volume that is not a block device" "is not a block device"
not_called "a new volume that is not a block device" '^dd if=/dev/zero'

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
called "the image file" '^systemctl enable --now --quiet flaminio-data-loop.service$'
called "the image file" '^systemctl daemon-reload$'
[[ $(cat "$S/out") == "/dev/loop7 blank" ]] || fail "the image file: printed '$(cat "$S/out")'"
not_called "the image file" '^(mdadm|wipefs|pvcreate|vgcreate|lvcreate) '
: >"$S/calls"
phys disk DATA_MODE=file
ok "the image file again"
not_called "the image file again" '^(fallocate|systemctl daemon-reload)'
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
phys clock-contract CLOCK_ATTESTATION=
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
[[ $(cat "$S/root/etc/kubernetes/flaminio-patches/kubeletconfiguration+merge.json" 2>/dev/null) == '{"address":"10.77.0.6","failSwapOn":false,"memorySwap":{"swapBehavior":"NoSwap"}}' ]] ||
    fail "the join: the kubelet's patch (overlay address, swap)"
grep -qxF "    token: abcdef.0123456789abcdef" "$j" || fail "the join: token"
grep -q 'abcdef' "$S/calls" && fail "the join: the token on a command line"
not_called "the join" '^(swapoff|docker) '
stub dpkg-query 'exit 1'
# The install: br_netfilter, never swapoff (it stops at the kubelet check, past every host
# change). The marker names the packages it installs (none installed before here).
fresh
mkdir -p "$S/root/var/lib/kubelet"
phys k8s-install
called "k8s-install" '^modprobe br_netfilter$'
called "k8s-install" "^sysctl --quiet -p $S/root/etc/sysctl.d/90-flaminio-k8s.conf$"
not_called "k8s-install" '^swapoff'
[[ $(cat "$S/root/etc/modules-load.d/flaminio-k8s.conf" 2>/dev/null) == br_netfilter ]] || fail "k8s-install: modules-load file"
[[ $(cat "$S/root/var/lib/flaminio-lab/k8s" 2>/dev/null) == "$(printf 'package %s\n' kubeadm kubelet kubectl cri-tools kubernetes-cni)" ]] ||
    fail "k8s-install: the marker: $(cat "$S/root/var/lib/flaminio-lab/k8s" 2>&1)"
grep -q 'before: br_netfilter absent' "$S/err" || fail "k8s-install: the bridge settings before not logged"
grep -q 'after: br_netfilter' "$S/err" || fail "k8s-install: the bridge settings after not logged"
# Again, the module loaded and the settings on: neither loaded nor applied again; packages
# installed by someone else (kubernetes-cni here) never recorded.
: >"$S/calls"
mkdir -p "$S/sys/module/br_netfilter" "$S/proc/sys/net/bridge"
echo 1 >"$S/proc/sys/net/bridge/bridge-nf-call-iptables"
echo 1 >"$S/proc/sys/net/bridge/bridge-nf-call-ip6tables"
phys k8s-install
not_called "k8s-install again" '^(modprobe|sysctl) '
fresh
mkdir -p "$S/root/var/lib/kubelet"
stub dpkg-query '[[ $4 != kubernetes-cni ]] || { echo "ii "; exit 0; }; exit 1'
phys k8s-install
grep -q 'kubernetes-cni' "$S/root/var/lib/flaminio-lab/k8s" && fail "k8s-install: a package installed before recorded as its"
stub dpkg-query 'exit 1'
# The separate containerd: its own root, state, socket and runc; NRI off; Docker's untouched.
fresh
mkdir -p "$S/root/opt/flaminio-k8s/bin"
printf '#!/usr/bin/env bash\necho "containerd github.com/containerd/containerd v2.3.8 x"\n' >"$S/root/opt/flaminio-k8s/bin/containerd"
printf '#!/usr/bin/env bash\necho "runc version 1.5.3"\n' >"$S/root/opt/flaminio-k8s/bin/runc"
printf '#!/usr/bin/env bash\necho "ctr $*" >>"$STATE/calls"\n' >"$S/root/opt/flaminio-k8s/bin/ctr"
chmod +x "$S/root/opt/flaminio-k8s/bin"/*
# Not running yet: started (not restarted); its new unit loaded.
phys containerd
ok "containerd"
called "containerd" '^systemctl daemon-reload$'
called "containerd" '^systemctl start flaminio-containerd.service$'
not_called "containerd" '^systemctl restart'
cfg=$S/root/etc/flaminio-containerd/config.toml
for line in "root = \"$S/root/var/lib/flaminio-containerd\"" "state = \"$S/root/run/flaminio-containerd\"" \
    "  address = \"$S/root/run/flaminio-containerd/containerd.sock\"" "  BinaryName = \"$S/root/opt/flaminio-k8s/bin/runc\"" \
    "  SystemdCgroup = true" "  disable = true" "  path = \"$S/root/opt/flaminio-k8s/containerd-opt\"" \
    "  Root = \"$S/root/run/flaminio-containerd/runc\""; do
    grep -qxF -- "$line" "$cfg" 2>/dev/null || fail "containerd's configuration: no line '$line'"
done
grep -qxF "ExecStart=$S/root/opt/flaminio-k8s/bin/containerd --config $cfg" "$S/root/etc/systemd/system/flaminio-containerd.service" ||
    fail "containerd's unit: ExecStart"
# No path of Docker's containerd in its configuration or unit: /run/containerd's only use is the
# shims' sockets containerd itself places in /run/containerd/s (79-U7b-P-5), never named here.
grep -nE '/(etc|run|var/lib)/containerd([/"]|$)|/usr/bin/containerd' "$cfg" "$S/root/etc/systemd/system/flaminio-containerd.service" &&
    fail "containerd's configuration or unit names Docker's containerd (above)"
# Running since after its files last changed, systemd's copy current: neither restarted nor
# reloaded.
touch "$S/active-flaminio-containerd.service"
# As `systemctl show --timestamp=unix` prints it.
since() { echo "@$(($(date +%s) + $1))" >"$S/started-flaminio-containerd.service"; }
since 3600
: >"$S/calls"
phys containerd
ok "containerd again"
not_called "containerd again" '^systemctl (restart|daemon-reload)'
called "containerd again" '^systemctl start flaminio-containerd.service$'
# Only its configuration changed: restarted (every other file is older than its start).
old() { # [NAME...]: those files changed two hours ago (default: the unit and the binaries)
    local n names=("$@")
    ((${#names[@]})) || names=(flaminio-containerd.service containerd containerd-shim-runc-v2 runc)
    for n in "${names[@]}"; do echo $(($(date +%s) - 7200)) | tee "$S/mtime-$n" >"$S/ctime-$n"; done
}
old
echo '# an older one' >"$cfg"
since -3600
: >"$S/calls"
phys containerd
ok "containerd, another configuration"
called "containerd, another configuration" '^systemctl restart flaminio-containerd.service$'
# A run stopped after writing, before the restart (79-U7b-P-26): the next run writes nothing,
# and restarts it all the same, its configuration being newer than it.
old
since -3600
: >"$S/calls"
phys containerd
ok "containerd, interrupted before the restart"
not_called "containerd, interrupted before the restart" '^install .*config\.toml'
called "containerd, interrupted before the restart" '^systemctl restart flaminio-containerd.service$'
# Stopped after writing the unit, before reloading systemd: reloaded.
since 3600
echo yes >"$S/reload-flaminio-containerd.service"
: >"$S/calls"
phys containerd
ok "containerd, systemd's copy older"
called "containerd, systemd's copy older" '^systemctl daemon-reload$'
not_called "containerd, systemd's copy older" '^systemctl restart'
rm -f "$S/reload-flaminio-containerd.service"
# A start time systemd gives as anything but "@SECONDS" is not trusted: restarted.
old
old config.toml
echo "Sat 2026-12-12 10:00:00 IST" >"$S/started-flaminio-containerd.service"
: >"$S/calls"
phys containerd
ok "containerd, a start time in another form"
called "containerd, a start time in another form" '^systemctl restart flaminio-containerd.service$'
called "containerd, a start time in another form" '^systemctl show --timestamp=unix -p ActiveEnterTimestamp --value flaminio-containerd.service$'
since -3600
: >"$S/calls"
phys containerd
not_called "containerd, everything older than its start" '^systemctl restart'
# A newer containerd (79-U7b-P-29): extracted from its release archive, which keeps the old
# mtimes; its change time is now. Restarted.
mkdir -p "$S/release/bin"
printf '#!/usr/bin/env bash\necho "containerd github.com/containerd/containerd v2.3.9 x"\n' >"$S/release/bin/containerd"
chmod +x "$S/release/bin/containerd"
touch -d '2026-01-01' "$S/release/bin/containerd"
tar -czf "$S/release.tar.gz" -C "$S/release" bin
stub curl 'cp "$STATE/release.tar.gz" "$5"'
: >"$S/calls"
rm -f "$S/ctime-containerd"
echo $(($(date +%s) - 7200)) >"$S/mtime-containerd"
phys containerd CONTAINERD_VERSION=2.3.9 CONTAINERD_SHA256="$(sha256sum <"$S/release.tar.gz" | cut -d' ' -f1)"
ok "containerd, a new version"
[[ $("$S/root/opt/flaminio-k8s/bin/containerd" --version) == *v2.3.9* ]] || fail "containerd, a new version: not extracted"
called "containerd, a new version" '^systemctl restart flaminio-containerd.service$'
stub curl 'exit 1'
rm -f "$S/active-flaminio-containerd.service"
printf '#!/usr/bin/env bash\necho "containerd github.com/containerd/containerd v2.3.8 x"\n' >"$S/root/opt/flaminio-k8s/bin/containerd"
# A configuration that cannot be written stops the step; it is not taken for an unchanged one.
rm -f "$cfg"
echo "$cfg" >"$S/install-fails"
: >"$S/calls"
phys containerd
refused "containerd, an unwritable configuration" "writing $cfg failed"
not_called "containerd, an unwritable configuration" '^systemctl '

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
    mkdir -p "$S/root/etc/cni/net.d" "$S/root/var/lib/cni/networks/cbr0" "$S/root/var/lib/cni/networks/other" "$S/root/var/lib/cni/results"
    mkdir -p "$S/root/opt/flaminio-k8s/bin" "$S/root/etc/flaminio-containerd" "$S/root/var/lib/flaminio-containerd/x"
    mkdir -p "$S/root/etc/flaminio/pki" "$S/root/etc/flaminio/agent-pki"
    : >"$S/root/etc/flaminio/.pki.lock"
    : >"$S/root/etc/cni/net.d/10-flannel.conflist"
    : >"$S/root/etc/cni/net.d/20-other.conflist"
    : >"$S/root/var/lib/cni/results/cbr0-abc-eth0"
    : >"$S/root/var/lib/cni/results/other-abc-eth0"
    printf 'package kubeadm\npackage kubelet\n' >"$S/root/var/lib/flaminio-lab/k8s"
    printf '%s\n[Interface]\n' "# flaminio-lab overlay (scripts/lab.sh mesh up)" >"$S/root/etc/wireguard/wg0.conf"
    cp "$t/bin/kubeadm" "$S/kubeadm-bin"
    ipt_filter >"$S/ipt-filter"
    touch "$S/lv-exists"
    echo flaminio-lab-phys >"$S/lv-tags"
    echo $((1 << 30)) >"$S/lv-size"
}
# dpkg-query: every package installed.
stub dpkg-query 'for p in "${@:4}"; do echo "ii $p"; done'
uninstall_case
phys uninstall
ok "the uninstall"
called "the uninstall" "^kubeadm reset -f --cri-socket unix://$S/root/run/flaminio-containerd/containerd.sock$"
called "the uninstall" '^lvremove -y ssd/flaminio-data$'
not_called "the uninstall" '^(mdadm|vgremove|pvremove|wipefs|update-initramfs|swapoff|docker) '
not_called "the uninstall" '(/etc/containerd|/run/containerd([/ ]|$)|/var/lib/containerd|[ /]containerd\.service|/usr/bin/containerd)'
not_called "the uninstall" '^systemctl .*docker'
[[ ! -e $S/root/etc/wireguard/wg0.conf ]] || fail "the uninstall: the lab's wg0.conf stays"
# The packages it installed only (its marker), with needrestart suspended.
called "the uninstall" '^apt-get purge -y -qq kubeadm kubelet -o DPkg::Lock::Timeout=600$'
grep -qE '^sudo NEEDRESTART_SUSPEND=1 DEBIAN_FRONTEND=noninteractive apt-get purge' "$S/calls" || fail "the uninstall: purge without NEEDRESTART_SUSPEND"
# flannel's CNI files only.
[[ ! -e $S/root/etc/cni/net.d/10-flannel.conflist && -e $S/root/etc/cni/net.d/20-other.conflist ]] ||
    fail "the uninstall: /etc/cni/net.d not flannel's file alone"
[[ ! -e $S/root/var/lib/cni/networks/cbr0 && -e $S/root/var/lib/cni/networks/other &&
    ! -e $S/root/var/lib/cni/results/cbr0-abc-eth0 && -e $S/root/var/lib/cni/results/other-abc-eth0 ]] ||
    fail "the uninstall: /var/lib/cni not flannel's state alone"
[[ ! -e $S/root/opt/flaminio-k8s && ! -e $S/root/var/lib/flaminio-containerd ]] || fail "the uninstall: the separate containerd stays"
[[ ! -e $S/root/etc/flaminio ]] || fail "the uninstall: left in /etc/flaminio: $(ls -A "$S/root/etc/flaminio")"
# Every recursive removal stays on its file system.
grep -E '^rm -[a-z]*r' "$S/calls" | grep -v -- '--one-file-system' && fail "the uninstall: a recursive rm without --one-file-system (above)"
# iptables: Kubernetes' and flannel's rules and chains only, waiting for the xtables lock.
dels=$(grep '^iptables -w -t filter -D ' "$S/calls" | sed 's/^iptables -w -t filter -D //')
want=$'INPUT -m comment --comment kubernetes health check service ports -j KUBE-NODEPORTS\nFORWARD -m comment --comment kubernetes forwarding rules -j KUBE-FORWARD\nFORWARD -m comment --comment flanneld forward -j FLANNEL-FWD'
[[ $dels == "$want" ]] || fail "the uninstall's iptables deletions: $(tr '\n' ';' <<<"$dels")"
[[ $(grep -cE '^iptables -w -t filter -[FX] (KUBE-FORWARD|KUBE-SERVICES|FLANNEL-FWD)$' "$S/calls") == 6 &&
    $(grep -cE '^iptables (-w )?-t filter -[FX] ' "$S/calls") == 6 ]] || fail "the uninstall's iptables chains: $(grep -E '^iptables (-w )?-t filter -[FX]' "$S/calls" | tr '\n' ';')"
grep -E '^iptables -t ' "$S/calls" && fail "the uninstall: iptables without -w (above)"
# Kubernetes without the marker: refused, nothing removed.
uninstall_case
rm -f "$S/root/var/lib/flaminio-lab/k8s"
phys uninstall
refused "the uninstall of a foreign Kubernetes" "not by phys-up"
not_called "the uninstall of a foreign Kubernetes" '^(kubeadm|apt-get|apt-mark|iptables -w -t [a-z]+ -[DFX]|lvremove|rm|systemctl disable|ip link delete) '
# No Kubernetes and no marker (a run that stopped before k8s-install): the rest goes, nothing of
# Kubernetes is touched.
uninstall_case
rm -rf "$S/root/var/lib/flaminio-lab/k8s" "$S/root/etc/kubernetes" "$S/root/var/lib/kubelet"
phys uninstall
ok "the uninstall without Kubernetes"
not_called "the uninstall without Kubernetes" '^(kubeadm|apt-get|apt-mark|iptables|ip link delete) '
[[ -e $S/root/etc/cni/net.d/10-flannel.conflist ]] || fail "the uninstall without Kubernetes: flannel's file removed"
called "the uninstall without Kubernetes" '^lvremove -y ssd/flaminio-data$'
stub dpkg-query 'exit 1'
# A volume without phys-up's tag stays.
uninstall_case
rm -f "$S/lv-tags"
phys uninstall
refused "the uninstall of an untagged volume" "no tag flaminio-lab-phys"
not_called "the uninstall of an untagged volume" '^lvremove '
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
grep -q 'br_netfilter absent, bridge-nf-call-iptables absent' "$S/err" || fail "preflight: the bridge settings not logged"
# The attestation first, before anything (79-U7b-P-19).
fresh
phys preflight CLOCK_ATTESTATION=
refused "preflight without the attestation" "CLOCK_ATTESTATION=user-2026-12-11"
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
# A Kubernetes package installed before phys-up (79-U7b-P-27): refused, whichever of the five;
# one phys-up installed (its marker names it) passes.
for p in kubeadm kubelet kubectl cri-tools kubernetes-cni; do
    fresh
    stub dpkg-query "[[ \$4 != $p ]] || { echo 'hi '; exit 0; }; exit 1"
    phys preflight
    refused "preflight with $p installed" "the package $p is installed here, not by phys-up"
done
fresh
mkdir -p "$S/root/var/lib/flaminio-lab"
printf 'package kubectl\n' >"$S/root/var/lib/flaminio-lab/k8s"
stub dpkg-query '[[ $4 != kubectl ]] || { echo "ii "; exit 0; }; exit 1'
phys preflight
ok "preflight with phys-up's kubectl"
stub dpkg-query 'exit 1'

# --- io-install: only the binary lab.sh built ---

fresh
mkdir -p "$S/home/.flaminio-lab"
echo binary >"$S/home/.flaminio-lab/flaminio-io"
rm -f "$S/root/opt/flaminio/bin/flaminio-io"
phys io-install IO_SHA256="$(printf '%064d' 3)"
refused "io-install of another binary" "is not the binary lab.sh built"
[[ ! -e $S/root/opt/flaminio/bin/flaminio-io && ! -e $S/root/opt/flaminio/bin/flaminio-io.new ]] ||
    fail "io-install of another binary: installed, or its copy left"
not_called "io-install of another binary" '^mv '
# The hash is the root-owned copy's: a source changed after the copy is not what is checked.
fresh
mkdir -p "$S/home/.flaminio-lab"
echo binary >"$S/home/.flaminio-lab/flaminio-io"
rm -f "$S/root/opt/flaminio/bin/flaminio-io"
phys io-install IO_SHA256="$(sha256sum <"$S/home/.flaminio-lab/flaminio-io" | cut -d' ' -f1)"
ok "io-install"
[[ $(cat "$S/root/opt/flaminio/bin/flaminio-io" 2>/dev/null) == binary ]] || fail "io-install: not installed"
called "io-install" "^sudo sha256sum $S/root/opt/flaminio/bin/flaminio-io.new$"
for sum in "$(printf '%064d' 3)" "$(echo client | sha256sum | cut -d' ' -f1)"; do
    fresh
    mkdir -p "$S/home/.flaminio-lab"
    echo client >"$S/home/.flaminio-lab/flaminio-meta"
    phys meta-install META_SHA256="$sum"
    if [[ $sum == 000* ]]; then
        refused "meta-install of another binary" "is not the binary lab.sh built"
        [[ ! -e $S/root/opt/flaminio/bin/flaminio-meta ]] || fail "meta-install of another binary: installed"
    else
        ok "meta-install"
        [[ $(cat "$S/root/opt/flaminio/bin/flaminio-meta") == client ]] || fail "meta-install: not installed"
    fi
done

# --- firewall: the overlay port from the other server only ---

fresh
phys firewall OTHER_IP=147.52.71.226 WG_PORT=51830
ok "firewall"
[[ $(grep '^ufw ' "$S/calls") == "ufw allow in on wg0 comment flaminio-lab overlay
ufw allow proto udp from 147.52.71.226 to any port 51830 comment flaminio-lab overlay" ]] || fail "firewall: $(grep '^ufw ' "$S/calls" | tr '\n' ';')"
for bad in "OTHER_IP=any WG_PORT=51830" "OTHER_IP=0.0.0.0/0 WG_PORT=51830" "OTHER_IP=147.52.71.226 WG_PORT=x"; do
    fresh
    # shellcheck disable=SC2086 # two words on purpose
    phys firewall $bad
    refused "firewall $bad" "invalid OTHER_IP or WG_PORT"
    not_called "firewall $bad" '^ufw '
done

# --- docker-ports and host-facts: read-only ---

fresh
stub docker 'echo "docker $*" >>"$STATE/docker"; [[ $1 == ps ]] && printf "%s\n" "gymreel-db-1	127.0.0.1:5432->5432/tcp" "gymreel-web-1	0.0.0.0:80->80/tcp, [::]:80->80/tcp, 10.0.0.1:81->81/tcp, 0.0.0.0:53->53/udp" "job-1	"'
touch "$S/open-5432" "$S/open-80"
phys docker-ports
ok "docker-ports"
[[ $(cat "$S/out") == "gymreel-db-1 127.0.0.1:5432 open
gymreel-web-1 0.0.0.0:80 open
gymreel-web-1 [::]:80 open" ]] || fail "docker-ports: $(tr '\n' ';' <"$S/out")"
called "docker-ports" '^timeout 2 bash -c .* _ 127\.0\.0\.1 5432$'
called "docker-ports" '^timeout 2 bash -c .* _ ::1 80$'
[[ $(cut -d' ' -f2 "$S/docker" | sort -u) == ps ]] || fail "docker-ports ran: $(tr '\n' ';' <"$S/docker")"
rm -f "$S/open-80"
phys docker-ports
grep -qx 'gymreel-web-1 0.0.0.0:80 closed' "$S/out" || fail "docker-ports: a closed port: $(tr '\n' ';' <"$S/out")"
stub docker '[[ $1 == ps ]] && printf "%s\t%s\n" range-1 "0.0.0.0:8000-8002->8000-8002/tcp"'
phys docker-ports
[[ $(cat "$S/out") == "$(printf 'range-1 0.0.0.0:%s closed\n' 8000 8001 8002)" ]] || fail "docker-ports: a range: $(tr '\n' ';' <"$S/out")"
stub docker ':'
fresh
mkdir -p "$S/proc/sys/net/netfilter" "$S/proc/sys/net/ipv4/conf/all"
echo 0 >"$S/proc/sys/net/ipv4/conf/all/route_localnet"
echo 262144 >"$S/proc/sys/net/netfilter/nf_conntrack_max"
phys host-facts
ok "host-facts"
[[ $(cat "$S/out") == "net/ipv4/conf/all/route_localnet=0
net/netfilter/nf_conntrack_max=262144
net/netfilter/nf_conntrack_tcp_timeout_established=absent
net/netfilter/nf_conntrack_tcp_timeout_close_wait=absent
net/netfilter/nf_conntrack_udp_timeout=absent
net/netfilter/nf_conntrack_udp_timeout_stream=absent
net/bridge/bridge-nf-call-iptables=absent
net/bridge/bridge-nf-call-ip6tables=absent
br_netfilter=absent" ]] || fail "host-facts: $(tr '\n' ';' <"$S/out")"

# Docker is only ever read: across every case above, docker ran only to list (ps, inspect), and
# no command named Docker's containerd, its unit or crictl's system configuration.
grep -hE '^docker ' "$t"/case.*/calls | grep -vE '^docker (ps|inspect) ' && fail "docker was called to change something (above)"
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
    # guarded SNAPSHOT-AFTER CMD...: phys_guarded as lab.sh calls it, a plain command (in a
    # condition it refuses); its status in $grc.
    grc=0
    guarded() {
        rm -f "$snaps".* "$t/step"
        printf '%s\n' "$snap_a" >"$snaps.1"
        printf '%s\n' "$1" >"$snaps.2"
        shift
        (phys_guarded "$PHYS_B" "a step" "$@") 2>"$t/guard.err"
        grc=$?
    }
    guarded "$snap_a" step
    ((grc == 0)) || fail "phys_guarded: an unchanged app stopped the step"
    [[ $(cat "$t/step" 2>/dev/null) == ran ]] || fail "phys_guarded: the step did not run"
    [[ $(cat "$snaps.n") == 2 ]] || fail "phys_guarded: $(cat "$snaps.n") snapshots, not 2"
    guarded "/gymreel-api-1 id1 running 2026-12-11T09:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" step
    ((grc != 0)) || fail "phys_guarded: a restart passed"
    grep -q 'stopped or restarted' "$t/guard.err" || fail "phys_guarded: no restart message: $(tail -1 "$t/guard.err")"
    guarded "$snap_a" false
    ((grc != 0)) || fail "phys_guarded: a failing step passed"
    # A step whose first command fails stops there (errexit in the step).
    twostep() {
        false
        echo ran >>"$t/step"
    }
    guarded "$snap_a" twostep
    if ((grc == 0)) || [[ -e $t/step ]]; then fail "phys_guarded: a step went on after a failing command"; fi
    rm -f "$snaps".* "$t/step"
    echo "/x-1 id5 running 2026-12-01T00:00:00Z 0" >"$snaps.1"
    (phys_guarded "$PHYS_B" "a step" step) 2>"$t/guard.err"
    grc=$?
    ((grc != 0)) || fail "phys_guarded: ran without rhythm-backup's app"
    grep -q "no running Docker container matches 'gymreel'" "$t/guard.err" || fail "phys_guarded: no guard message: $(tail -1 "$t/guard.err")"
    [[ ! -e $t/step ]] || fail "phys_guarded: the step ran without rhythm-backup's app"
    # A die in the step ends the step only: the guard still checks afterwards.
    guarded "/gymreel-api-1 id1 running 2026-12-11T09:00:00Z 0
/gymreel-db-1 id2 running 2026-12-01T00:00:00Z 0" die "the step died"
    ((grc != 0)) || fail "phys_guarded: a dying step passed"
    grep -q 'stopped or restarted' "$t/guard.err" || fail "phys_guarded: no check after a dying step"
    # In a condition, where errexit would be ignored in the step: refused, nothing run.
    rm -f "$snaps".* "$t/step"
    printf '%s\n' "$snap_a" >"$snaps.1"
    printf '%s\n' "$snap_a" >"$snaps.2"
    if (phys_guarded "$PHYS_B" "a step" step) 2>"$t/guard.err"; then fail "phys_guarded: ran in a condition"; fi
    [[ ! -e $t/step && ! -e $snaps.n ]] || fail "phys_guarded: in a condition, the step or a snapshot ran"
    grep -q 'runs in a condition' "$t/guard.err" || fail "phys_guarded: no message in a condition: $(tail -1 "$t/guard.err")"
    # run_on_phys: common.sh, kubeadm.sh's functions, then phys-node.sh; other scripts after
    # common.sh alone.
    # PHYS_SSH_TIMEOUT bounds a command on a server, its connection included; unset, nothing.
    mkdir -p "$t/slow"
    printf '#!/usr/bin/env bash\nexec sleep 30\n' >"$t/slow/ssh"
    printf '#!/usr/bin/env bash\nsleep 2\necho "$*"\n' >"$t/slow/echo-ssh"
    chmod +x "$t/slow/ssh" "$t/slow/echo-ssh"
    start=$SECONDS
    (PATH="$t/slow:$PATH" PHYS_SSH_TIMEOUT=1 phys_ssh "$PHYS_B" true) </dev/null
    grc=$?
    ((grc != 0 && SECONDS - start < 10)) || fail "phys_ssh: PHYS_SSH_TIMEOUT did not bound it (exit $grc after $((SECONDS - start)) s)"
    ln -sf echo-ssh "$t/slow/ssh"
    [[ $(PATH="$t/slow:$PATH" phys_ssh "$PHYS_B" true </dev/null) == *" $HOST_B true" ]] || fail "phys_ssh without a bound: cut short"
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
)
# Plain, not `( ... ) || fail`: errexit must work in it, as in lab.sh.
rc=$?
((rc == 0)) || fail "the lib.sh checks (above)"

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
    for f in csi_test_nodes csi_test_manifest csi_block_ro_manifest valid_id member_host member_port wg_endpoint; do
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
        "                  - {key: metadata.name, operator: In, values: [rhythm]}" "              - matchFields:" \
        "                  - {key: metadata.name, operator: In, values: [rhythm-backup]}") >/dev/null ||
        fail "csi_test_manifest: the added lines: $(grep -vxF -f "$REPO_ROOT/deploy/lab/csi-test.yaml" <<<"$m" | tr '\n' ';')"
    [[ $(grep -A1 -xF "      terminationGracePeriodSeconds: 5" <<<"$m" | tail -1) == "      affinity:" ]] ||
        fail "csi_test_manifest: the affinity is not in the pod spec"
    # The readonly raw-block step: each step only its own objects, every placeholder filled, the
    # reader's PV readOnly on the writer's handle and its Pod's claim readOnly (kubelet v1.35.0
    # sends a readonly block publish only for the Pod's readOnly claim).
    m=$(csi_block_ro_manifest write rhythm)
    [[ $(grep -c '^kind: ' <<<"$m") == 3 && $(grep -cxE 'kind: (Namespace|PersistentVolumeClaim|Pod)' <<<"$m") == 3 &&
        $m != *__* && $m != *"csi-block-ro-test: read"* && $(grep -c 'values: \[rhythm\]' <<<"$m") == 1 ]] ||
        fail "csi_block_ro_manifest write: $m"
    m=$(csi_block_ro_manifest read rhythm-backup pvc-0a1b 256Mi)
    [[ $(grep -c '^kind: ' <<<"$m") == 3 && $(grep -cxE 'kind: (PersistentVolume|PersistentVolumeClaim|Pod)' <<<"$m") == 3 &&
        $m != *__* && $m != *"csi-block-ro-test: write"* && $(grep -c 'values: \[rhythm-backup\]' <<<"$m") == 1 &&
        $(grep -cxF '    volumeHandle: pvc-0a1b' <<<"$m") == 1 && $(grep -cxF '    readOnly: true' <<<"$m") == 1 &&
        $(grep -cxF '  capacity: {storage: 256Mi}' <<<"$m") == 1 &&
        $(grep -cxF '      persistentVolumeClaim: {claimName: reader, readOnly: true}' <<<"$m") == 1 ]] ||
        fail "csi_block_ro_manifest read: $m"
    # The reader requires its device read-only before it tries the write and the discard.
    ro=$(grep -nF '[ "$(blockdev --getro /dev/flaminio)" = 1 ] || {' <<<"$m" | cut -d: -f1)
    wr=$(grep -nF 'of=/dev/flaminio bs=4096' <<<"$m" | cut -d: -f1)
    if ! [[ $ro =~ ^[0-9]+$ && $wr =~ ^[0-9]+$ ]] || ((ro >= wr)); then
        fail "csi_block_ro_manifest read: no blockdev --getro check before the write attempt"
    fi
    for bad in "check|rhythm" "write|Rhythm" "write|a;b" "write|" "read|rhythm|a b|1Gi" "read|rhythm|../v|1Gi" \
        "read|rhythm||1Gi" "read|rhythm|v|0" "read|rhythm|v|1Gi;x" "read|rhythm|v|"; do
        IFS='|' read -r -a args <<<"$bad"
        (csi_block_ro_manifest "${args[@]}") >/dev/null 2>&1 && fail "csi_block_ro_manifest: '$bad' passed"
    done
    exit "$failed"
)
rc=$?
((rc == 0)) || fail "the lab.sh checks (above)"

# --- lab.sh: phys up and down, whole, with the servers, VMs and cluster stubbed ---

# phys_up, phys_down and everything they call on a server run as they are, the real phys_guarded
# included; each call that leaves the workstation is recorded as "[GUARDS] CALL", GUARDS being
# the servers whose phys_guarded it runs in. $w holds the case's state:
#   snap.NODE, facts.NODE, ports.NODE  what docker-snapshot, host-facts and docker-ports print
#   after.KIND.NODE                    what they print instead once a call matching switch ran
#                                      (by default, the last check of the Node's start)
# labrun SETUP CMD...: exit status in $rc, calls in $w/calls, messages in $w/err.
command -v jq >/dev/null || fail "needs jq"
labrun() {
    w=$(mktemp -d "$t/lab.XXXXXX")
    : >"$w/calls"
    printf '%s\n' "/vm-helper id0 running 2026-12-01T00:00:00Z 0" >"$w/snap.rhythm"
    printf '%s\n' "/gymreel-api-1 id1 running 2026-12-01T00:00:00Z 0" >"$w/snap.rhythm-backup"
    local n
    for n in rhythm rhythm-backup; do
        printf '%s\n' net/ipv4/conf/all/route_localnet=0 net/netfilter/nf_conntrack_max=262144 \
            net/netfilter/nf_conntrack_tcp_timeout_established=432000 net/netfilter/nf_conntrack_tcp_timeout_close_wait=60 \
            net/netfilter/nf_conntrack_udp_timeout=30 net/netfilter/nf_conntrack_udp_timeout_stream=120 \
            net/bridge/bridge-nf-call-iptables=absent net/bridge/bridge-nf-call-ip6tables=absent br_netfilter=absent >"$w/facts.$n"
        printf '%s\n' "app-1 127.0.0.1:5432 open" "app-1 0.0.0.0:80 open" "app-2 0.0.0.0:81 closed" >"$w/ports.$n"
    done
    echo '{}' >"$w/tombstones"
    echo '{}' >"$w/volumes"
    echo app=flannel >"$w/switch"
    eval "$1"
    shift
    # shellcheck disable=SC2030,SC2031 # this subshell's own state directory
    (
        export LOCAL_STATE_DIR=$w/state
        # shellcheck source=../lib.sh
        source "$here/lib.sh"
        for f in $(sed -n 's/^\(phys_[a-z_]*\)() {.*/\1/p' "$SCRIPTS/lab.sh") valid_id sha256 identities issue_identity; do
            # shellcheck source=/dev/null
            source <(awk -v f="$f() {" '
                index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
                on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/lab.sh")
        done
        export chunk_replica_nodes='if ((.replicaRefs // []) | length) > 0 then [.replicaRefs[].node] else (.replicas // []) end'
        ensure_identity_active() { :; }
        # shellcheck source=/dev/null
        source <(declare -f phys_guarded | sed '1s/phys_guarded/real_guarded/')
        GUARDS=
        phys_guarded() {
            local GUARDS="${GUARDS:+$GUARDS }$1"
            real_guarded "$@"
        }
        record() {
            echo "[$GUARDS] $*" >>"$w/calls"
            [[ "[$GUARDS] $*" != *"$(cat "$w/switch")"* ]] || touch "$w/switched"
        }
        # What a read-only command prints: KIND NODE.
        answer() { if [[ -e $w/switched && -e $w/after.$1.$2 ]]; then cat "$w/after.$1.$2"; else cat "$w/$1.$2"; fi; }
        phys_sh() {
            record "phys_sh $*"
            [[ -z ${PHYS_SSH_TIMEOUT:-} ]] || echo "$* within ${PHYS_SSH_TIMEOUT}s" >>"$w/bounded"
            [[ ! -e $w/fails.$2.$1 ]] || return 1
            case $2 in
                docker-snapshot) answer snap "$1" ;;
                host-facts) answer facts "$1" ;;
                docker-ports) answer ports "$1" ;;
                disk-path) echo "/dev/ssd/flaminio-data blank" ;;
            esac
        }
        phys_ssh() {
            record "phys_ssh $*"
            [[ $2 != *"docker run"* ]] || { cat >/dev/null; printf '\177ELF'; }
        }
        phys_build_here() { record "phys_build_here $1" && cat >/dev/null && printf '\177ELF'; }
        run_on_phys() { record "run_on_phys $1 ${2##*/} ${*:3}"; }
        run_on_vm() {
            record "run_on_vm $1 ${2##*/} ${*:3}"
            [[ $3 != token ]] || echo "abcdef.0123456789abcdef sha256:$(printf '%064d' 7)"
        }
        vssh() { record "vssh $*"; [[ ! -e $w/ping-fails || $2 != *"$(cat "$w/ping-fails")"* ]]; }
        kubectl_w() {
            record "kubectl_w $*"
            case "$*" in
                *conditions*) echo True ;;
                *"k8s-app=kube-proxy"*) echo Running ;;
                *"app=flannel"*) echo Running ;;
            esac
        }
        metactl() {
            record "metactl ${*:3}"
            case $3 in
                tombstones | volumes) cat "$w/$3" ;;
                get) cat "$w/get.$4" ;;
            esac
        }
        meta_build() { record "meta_build"; mkdir -p "$LOCAL_STATE_DIR/bin"; echo meta >"$LOCAL_STATE_DIR/bin/flaminio-meta"; }
        cmd_mesh() { record "cmd_mesh $*"; }
        cmd_k8s() { record "cmd_k8s $*"; }
        put_file() { record "put_file $1 $2"; }
        issue() { record "issue $1 $2 ${*:4}"; }
        node_env() { echo "FORMAT=${FORMAT:-}"; }
        git() { record "git $*"; }
        tar() { cat >/dev/null; }
        sleep() { :; }
        mkdir -p "$LOCAL_STATE_DIR/pki/flaminio"
        : >"$LOCAL_STATE_DIR/pki/flaminio/ca.crt"
        : >"$LOCAL_STATE_DIR/pki/token.key.pub"
        TRUST_DOMAIN=${TRUST_DOMAIN:-lab}
        set -e
        "$@"
    ) >"$w/out" 2>"$w/err"
    rc=$?
}
# Every call that can change a server ran in that server's phys_guarded; the list of what may
# run outside one is closed (read-only commands).
all_guarded() { # WHAT
    local g call n bad=
    while IFS= read -r call; do
        g=${call%%]*} g=" ${g#[} " call=${call#*] }
        read -r -a n <<<"$call"
        [[ ! $call =~ ^phys_sh\ [a-z-]+\ (preflight|docker-snapshot|docker-ports|host-facts|disk-path|mounts|status)( |$) ]] || continue
        case $call in
            "phys_ssh "*" systemctl is-active --quiet flaminio-node") continue ;;
            "phys_sh "* | "phys_ssh "* | "run_on_phys "* | "put_file "* | "issue "*) ;;
            "kubectl_w -n kube-"*" spec.nodeName="*) n=(x "${call#*spec.nodeName=}") && n[1]=${n[1]%% *} ;;
            *) continue ;;
        esac
        [[ $g == *" ${n[1]} "* ]] || bad+="$call;"
    done <"$w/calls"
    [[ -z $bad ]] || fail "$1: outside its server's phys_guarded: $bad"
}
changed_nothing() { # WHAT
    grep -vE '^\[\] (phys_sh [a-z-]+ (preflight|docker-snapshot|docker-ports|host-facts|mounts)|metactl|vssh [a-z-]+ ping|kubectl_w get )' "$w/calls" | grep . &&
        fail "$1: changed something (above)"
}
lab_refused() { # WHAT MESSAGE-PART
    ((rc != 0)) || fail "$1: exit 0, want a refusal"
    grep -qF -- "$2" "$w/err" || fail "$1: no '$2': $(tail -1 "$w/err")"
}
line_of() { grep -nE -- "$1" "$w/calls" | head -1 | cut -d: -f1 | grep . || echo 0; }
att='export CLOCK_ATTESTATION=user-2026-12-11'

labrun "$att" phys_up rhythm rhythm-backup
((rc == 0)) || fail "phys up: exit $rc: $(tail -2 "$w/err" | tr '\n' ';')"
all_guarded "phys up"
for n in rhythm rhythm-backup; do
    for a in disk containerd k8s-install io-install meta-install clock-contract join; do
        grep -qE "^\[[a-z -]+\] phys_sh $n $a( |$)" "$w/calls" || fail "phys up: no $a on $n"
    done
    grep -qE "^\[$n\] run_on_phys $n node.sh up$" "$w/calls" || fail "phys up: no node start on $n"
    [[ -e $w/state/phys/$n/member && -e $w/state/phys/$n/joined ]] || fail "phys up: $n's markers"
    grep -q "$n: published on loopback: app-1 127.0.0.1:5432 open" "$w/err" || fail "phys up: $n's loopback ports not logged"
    grep -q 'final$' "$w/state/phys/$n/docker.log" || fail "phys up: no final snapshot of $n"
done
# Both preflights before any change; kube-proxy's configuration before any join; the first
# server checked whole before the second joins; a final snapshot after the last step.
first=$(line_of 'cmd_k8s kube-proxy|docker run|phys_sh [a-z-]+ disk ')
(($(line_of 'phys_sh rhythm-backup preflight') > 0 && $(line_of 'phys_sh rhythm-backup host-facts') < first)) || fail "phys up: a change before every server's read-only checks"
(($(line_of 'cmd_k8s kube-proxy') > 0 && $(line_of 'cmd_k8s kube-proxy') < $(line_of 'phys_sh rhythm join'))) || fail "phys up: kube-proxy not configured before the first join"
facts=$(grep -nE '^\[\] phys_sh rhythm host-facts' "$w/calls" | cut -d: -f1 | sed -n 2p)
((${facts:-999999} < $(line_of 'phys_sh rhythm-backup join'))) || fail "phys up: rhythm not checked before rhythm-backup joins"
last=$(grep -nE 'run_on_phys rhythm-backup node.sh up' "$w/calls" | tail -1 | cut -d: -f1)
(($(grep -nE '^\[\] phys_sh rhythm-backup docker-snapshot' "$w/calls" | tail -1 | cut -d: -f1) > last)) || fail "phys up: no snapshot after the last step"
# The build: bounded, on rhythm alone, from the tracked files only.
[[ $(grep -c 'docker run' "$w/calls") == 1 ]] || fail "phys up: $(grep -c 'docker run' "$w/calls") docker runs"
grep -qE '^\[rhythm\] phys_ssh rhythm sudo docker run --rm -i --cpus 8 --memory 16g --memory-swap 16g --pids-limit 4096 ' "$w/calls" ||
    fail "phys up: the build container is not bounded: $(grep 'docker run' "$w/calls" | cut -c1-200)"
grep -qE '\] git ls-files -c -z$' "$w/calls" || fail "phys up: the build's files: $(grep 'git ' "$w/calls")"
# br_netfilter loaded: the server's VMs ping it and each other before its next step.
pings=$(sed -n "$(line_of 'phys_sh rhythm k8s-install'),$(line_of 'phys_sh rhythm io-install')p" "$w/calls" | grep -c 'vssh fl-[aw] ping')
[[ $pings == 4 ]] || fail "phys up: $pings pings among rhythm's VMs after br_netfilter, not 4"

# No attestation: refused before the first call.
# PHYS_BUILD_ON=local: the same bounded container on the workstation, none on a server.
labrun "$att; PHYS_BUILD_ON=local" phys_up rhythm rhythm-backup
((rc == 0)) || fail "phys up, local build: exit $rc: $(tail -2 "$w/err" | tr '\n' ';')"
all_guarded "phys up, local build"
[[ $(grep -c 'docker run' "$w/calls") == 1 ]] || fail "phys up, local build: $(grep -c 'docker run' "$w/calls") docker runs"
grep -qE '^\[\] phys_build_here sudo docker run --rm -i --cpus 8 --memory 16g --memory-swap 16g --pids-limit 4096 ' "$w/calls" ||
    fail "phys up, local build: not bounded or not on the workstation: $(grep 'docker run' "$w/calls" | cut -c1-200)"
labrun "$att; PHYS_BUILD_ON=elsewhere" phys_up rhythm
lab_refused "an unknown build place" "PHYS_BUILD_ON must be server or local"
! grep -q 'docker run' "$w/calls" || fail "an unknown build place: built"
export PHYS_BUILD_ON=server # labrun's setup runs in this shell: the default again
labrun 'export CLOCK_ATTESTATION=' phys_up rhythm rhythm-backup
lab_refused "phys up without the attestation" "nothing done"
[[ ! -s $w/calls ]] || fail "phys up without the attestation: $(head -2 "$w/calls" | tr '\n' ';')"
# One server's preflight refuses: nothing on either.
labrun "$att; touch \"\$w/fails.preflight.rhythm-backup\"" phys_up rhythm rhythm-backup
lab_refused "phys up, a preflight refuses" "preflight refused"
changed_nothing "phys up, a preflight refuses"
# A VM that cannot reach virbr0 before: refused, nothing done.
labrun "$att; echo 192.168.122.1 >\"\$w/ping-fails\"" phys_up rhythm
lab_refused "phys up, virbr0 already broken" "does not reach the server's bridge"
changed_nothing "phys up, virbr0 already broken"
# What only the run's baseline shows: each change once the Node is Ready stops the run before
# the next server joins.
after_ready() { # WHAT MESSAGE SETUP
    labrun "$att; $3" phys_up rhythm rhythm-backup
    lab_refused "$1" "$2"
    grep -qE 'phys_sh rhythm-backup join' "$w/calls" && fail "$1: rhythm-backup joined all the same"
}
after_ready "a container restarted as the Node started" "stopped or restarted" \
    'sed "s/ 0$/ 1/" "$w/snap.rhythm" >"$w/after.snap.rhythm"'
# Restarted between two steps (each step's own snapshots then agree): the baseline alone shows it.
after_ready "a container restarted between two steps" "when this run began has stopped or restarted" \
    'sed "s/ 0$/ 1/" "$w/snap.rhythm" >"$w/after.snap.rhythm"; echo "[] vssh fl-a ping" >"$w/switch"'
after_ready "route_localnet changed" "route_localnet: was 0, now 1" \
    'sed "s/route_localnet=0/route_localnet=1/" "$w/facts.rhythm" >"$w/after.facts.rhythm"'
after_ready "a conntrack timeout changed" "timeout_established: was 432000, now 86400" \
    'sed "s/=432000/=86400/" "$w/facts.rhythm" >"$w/after.facts.rhythm"'
after_ready "the conntrack limit changed" "nf_conntrack_max: was 262144, now 1572864" \
    'sed "s/=262144/=1572864/" "$w/facts.rhythm" >"$w/after.facts.rhythm"'
after_ready "the UDP timeout changed" "nf_conntrack_udp_timeout: was 30, now 60" \
    'sed "s/udp_timeout=30/udp_timeout=60/" "$w/facts.rhythm" >"$w/after.facts.rhythm"'
after_ready "the UDP stream timeout changed" "nf_conntrack_udp_timeout_stream: was 120, now 180" \
    'sed "s/stream=120/stream=180/" "$w/facts.rhythm" >"$w/after.facts.rhythm"'
# A restart in a window no step guards, then a failure: reported on the way out (79-U7b-P-28).
labrun "$att"'; sed "s/ 0$/ 1/" "$w/snap.rhythm" >"$w/after.snap.rhythm"; echo "[] vssh fl-a ping" >"$w/switch"
    touch "$w/fails.disk.rhythm"' phys_up rhythm rhythm-backup
lab_refused "phys up, a restart then a failure" "the data device failed"
grep -q 'rhythm: stopped early, and a Docker container that ran when this run began has stopped or restarted' "$w/err" ||
    fail "phys up, a restart then a failure: not reported: $(tail -1 "$w/err")"
grep -q 'rhythm-backup: stopped early; its containers are as when this run began' "$w/err" ||
    fail "phys up, a restart then a failure: rhythm-backup not compared"
[[ $(cat "$w/bounded" 2>/dev/null) == "rhythm docker-snapshot within 60s
rhythm-backup docker-snapshot within 60s" ]] || fail "phys up, stopped early: the snapshots on the way out not bounded: $(tr '\n' ';' <"$w/bounded" 2>&1)"
labrun "$att" phys_up rhythm
grep -q 'stopped early' "$w/err" && fail "phys up: an abort report after a run that ended well"
after_ready "a loopback port silent" "app-1 127.0.0.1:5432: answered before, not now" \
    'sed "s/5432 open/5432 closed/" "$w/ports.rhythm" >"$w/after.ports.rhythm"'
# The bridge settings change on purpose, and a port closed before may stay closed.
labrun "$att"'; sed "s/=absent/=1/" "$w/facts.rhythm" >"$w/after.facts.rhythm"' phys_up rhythm
((rc == 0)) || fail "phys up, bridge settings on: exit $rc: $(tail -1 "$w/err")"
grep -q 'bridge settings after: .*br_netfilter=1' "$w/err" || fail "phys up: the bridge settings after not logged"

# phys down: refused, with nothing removed, while the node holds anything.
down_refused() { # WHAT MESSAGE SETUP
    labrun "$3" phys_down rhythm rhythm-backup
    lab_refused "$1" "$2"
    changed_nothing "$1"
}
down_refused "phys down with a Flaminio mount" "a Flaminio volume is mounted" 'touch "$w/fails.mounts.rhythm-backup"'
down_refused "phys down with tombstones" "must still confirm deletions (vol9)" 'echo "{\"tombstones\":[{\"volume\":\"vol9\"}]}" >"$w/tombstones"'
down_refused "phys down with a replica" "volume vol1 has replicas on rhythm-backup" \
    'echo "{\"ids\":[\"vol1\"]}" >"$w/volumes"; echo "{\"volume\":{\"chunks\":[{\"replicas\":[\"fl-a\"]},{\"replicas\":[\"rhythm-backup\",\"fl-a\"]}]}}" >"$w/get.vol1"'
down_refused "phys down, a volume that cannot be read" "cannot read volume vol1" 'echo "{\"ids\":[\"vol1\"]}" >"$w/volumes"'
down_refused "phys down, an empty answer for a volume" "cannot read volume vol1" 'echo "{\"ids\":[\"vol1\"]}" >"$w/volumes"; echo "{}" >"$w/get.vol1"'
labrun 'echo "{\"ids\":[\"vol1\"]}" >"$w/volumes"; echo "{\"volume\":{\"chunks\":[{\"replicas\":[\"fl-a\"]}]}}" >"$w/get.vol1"
    mkdir -p "$w/state/phys/rhythm" "$w/state/phys/rhythm-backup"; touch "$w/state/phys/rhythm/member" "$w/state/phys/rhythm-backup/member" "$w/state/phys/rhythm/joined"' \
    phys_down rhythm rhythm-backup
((rc == 0)) || fail "phys down: exit $rc: $(tail -2 "$w/err" | tr '\n' ';')"
all_guarded "phys down"
for n in rhythm rhythm-backup; do
    grep -qE "^\[$n\] phys_sh $n uninstall$" "$w/calls" || fail "phys down: no uninstall of $n"
    [[ ! -e $w/state/phys/$n/member && ! -e $w/state/phys/$n/joined ]] || fail "phys down: $n's markers stay"
    grep -q 'final$' "$w/state/phys/$n/docker.log" || fail "phys down: no final snapshot of $n"
done

# Every apt-get run on a server has needrestart suspended (79-U7b-P-22): all of phys-node.sh's,
# wg.sh's, and those of kubeadm.sh's install_kubernetes.
apts=$(
    cat "$here/host/phys-node.sh" "$here/guest/wg.sh"
    awk '/^install_kubernetes\(\) \{/ {on = 1} on; /^}/ {on = 0}' "$here/guest/kubeadm.sh"
)
apts=$(grep -E '^[^#]*apt-get (update|install|purge|remove|autoremove|upgrade)' <<<"$apts")
(($(wc -l <<<"$apts") >= 9)) || fail "apt-get calls on the servers: only $(wc -l <<<"$apts") found"
grep -vE 'sudo NEEDRESTART_SUSPEND=1 (DEBIAN_FRONTEND=noninteractive )?apt-get ' <<<"$apts" && fail "apt-get without NEEDRESTART_SUSPEND=1 (above)"

# The scripts never turn swap off, and phys-node.sh names none of Docker's containerd paths.
grep -nE '(^|[^-])swapoff' "$here/host/phys-node.sh" "$here/lab.sh" "$here/lib.sh" && fail "a script turns swap off (above)"
grep -nE '^[^#]*(/etc/containerd|/run/containerd/|/var/lib/containerd|/usr/bin/containerd)' "$here/host/phys-node.sh" &&
    fail "phys-node.sh names Docker's containerd (above)"

if ((failed)); then
    exit 1
fi
echo "phys-node-test: ok"
