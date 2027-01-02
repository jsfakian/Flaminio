# shellcheck shell=bash
# Shared helpers for the lab scripts. Sourced, not executed.

if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "error: bash >= 4.4 required (found $BASH_VERSION). On macOS: brew install bash" >&2
    exit 1
fi

# Numbers with a decimal point, whatever the workstation's locale: awk and printf read
# timestamps such as 1791544816.62 as text in locales with a decimal comma.
export LC_ALL=C

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPTS="$REPO_ROOT/scripts"
# shellcheck source=lab.conf
source "$SCRIPTS/lab.conf"
mkdir -p "$LOCAL_STATE_DIR"

log() { printf '\033[1;34m==>\033[0m %s\n' "$*" >&2; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die() {
    printf '\033[1;31merror:\033[0m %s\n' "$*" >&2
    exit 1
}

# These words are parsed by the remote shell, not by env locally.
guest_env() { printf '%q ' "$@"; }
valid_device() {
    [[ $1 =~ ^/dev/ublkb(0|[1-9][0-9]{0,6})$ ]] && ((BASH_REMATCH[1] <= 1048575))
}

# Long campaigns run over the internet through a jump host: tolerate short drops (2 minutes
# without an answer, 3 attempts to connect).
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o ConnectionAttempts=3 -o ServerAliveInterval=15
    -o ServerAliveCountMax=8)
# Lab VMs get fresh host keys whenever they are recreated, so they use their own known_hosts,
# from which vm-destroy removes them.
VM_SSH_OPTS=("${SSH_OPTS[@]}" -o "UserKnownHostsFile=$LOCAL_STATE_DIR/known_hosts" -o StrictHostKeyChecking=accept-new)
[[ -z $SSH_IDENTITY ]] || VM_SSH_OPTS+=(-i "$SSH_IDENTITY")

# Expands a VM selector into VM names: a, b, w, c, all (the data VMs a and b), cluster (a, b and
# the witness w: the etcd and metadata members) or overlay (every VM on the mesh: the cluster,
# and fl-c once it exists).
vms_of() {
    case "${1:-all}" in
        a | "$VM_A") echo "$VM_A" ;;
        b | "$VM_B") echo "$VM_B" ;;
        w | "$VM_W") echo "$VM_W" ;;
        c | "$VM_C") echo "$VM_C" ;;
        all | "") echo "$VM_A $VM_B" ;;
        cluster) echo "$VM_A $VM_B $VM_W" ;;
        overlay)
            if [[ -f $LOCAL_STATE_DIR/$VM_C/created ]]; then
                echo "$VM_A $VM_B $VM_W $VM_C"
            else
                echo "$VM_A $VM_B $VM_W"
            fi
            ;;
        *) die "unknown VM '$1' (use a, b, w, c, all, cluster or overlay)" ;;
    esac
}

# Expands "a", "b" or "all" into host names.
hosts_of() {
    case "${1:-all}" in
        a | "$VM_A" | "$HOST_A") echo "$HOST_A" ;;
        b | "$VM_B" | "$HOST_B") echo "$HOST_B" ;;
        all | "") echo "$HOST_A $HOST_B" ;;
        *) die "unknown host '$1' (use a, b or all)" ;;
    esac
}

# Per-VM setting: vmvar VM FIELD, e.g. vmvar fl-a CPUS -> $VM_A_CPUS.
vmvar() {
    local prefix
    case "$1" in
        "$VM_A") prefix=VM_A ;;
        "$VM_B") prefix=VM_B ;;
        "$VM_W") prefix=VM_W ;;
        "$VM_C") prefix=VM_C ;;
        *) die "unknown VM '$1'" ;;
    esac
    eval "echo \"\${${prefix}_$2}\""
}

# The address of a host on its uplink.
host_ip() { if [[ $1 == "$HOST_A" ]]; then echo "$HOST_A_IP"; else echo "$HOST_B_IP"; fi; }

# The relay (-J) for reaching a host: HOST_A_JUMP for HOST_A when set, otherwise none.
host_jump() {
    if [[ $1 == "$HOST_A" && -n $HOST_A_JUMP ]]; then
        echo "$HOST_A_JUMP"
    fi
}

# True when this machine is HOST (its uplink IP is assigned locally). Lab commands often run on
# HOST_B itself; jumping through HOST_B to a local VM then hangs (SSH to the public IP of self).
on_host() {
    local hip
    hip=$(host_ip "$1")
    ip -4 -o addr show 2>/dev/null | grep -q "inet ${hip}/"
}

# The -J value for reaching a VM: its host, preceded by the host's relay if any.
# Empty when the VM's host is this machine (SSH straight to the VM IP).
vm_jump() {
    local host jump
    host=$(vmvar "$1" HOST)
    on_host "$host" && return 0
    jump=$(host_jump "$host")
    echo "${jump:+$jump,}$host"
}

# Runs a command on a host: hsh HOST CMD...
hsh() {
    local host=$1 jump
    shift
    if on_host "$host"; then
        # Already on this host: do not SSH to the public IP (or localhost — sshd may not
        # listen on 127.0.0.1).
        bash -c "$*"
        return
    fi
    jump=$(host_jump "$host")
    ssh "${SSH_OPTS[@]}" ${jump:+-J "$jump"} "$host" "$@"
}

# Runs a local script file on a host or VM with arguments. The script is copied to a temporary
# file first, so commands inside it cannot swallow the rest of the script from stdin.
#   run_on_host HOST SCRIPT [ARGS...]     (environment: pass VAR=value pairs in ENV_VARS)
#   run_on_vm VM SCRIPT [ARGS...]         (scripts/guest/common.sh is prepended)
REMOTE_RUNNER='f=$(mktemp); cat >"$f"; bash "$f" "$@"; rc=$?; rm -f "$f"; exit $rc'

run_on_host() {
    local host=$1 script=$2
    shift 2
    local args=""
    (($#)) && args=$(printf ' %q' "$@")
    if on_host "$host"; then
        # ENV_VARS holds VAR=value words: split on purpose. The arguments go as they are; $args
        # is quoted for the remote shell, which no local shell would undo.
        # shellcheck disable=SC2086
        env ${ENV_VARS:-} bash -c "$REMOTE_RUNNER" _ "$@" <"$script"
        return
    fi
    local jump
    jump=$(host_jump "$host")
    ssh "${SSH_OPTS[@]}" ${jump:+-J "$jump"} "$host" "env ${ENV_VARS:-} bash -c $(printf %q "$REMOTE_RUNNER") _$args" <"$script"
}

vssh() {
    local vm=$1 jump
    shift
    jump=$(vm_jump "$vm")
    ssh "${VM_SSH_OPTS[@]}" ${jump:+-J "$jump"} "$VM_USER@$(vmvar "$vm" IP)" "$@"
}

run_on_vm() {
    local vm=$1 script=$2
    shift 2
    local ENV_VARS=${ENV_VARS:-}
    if [[ $script == "$SCRIPTS/guest/node.sh" && -n ${BENCH_HASH:-} ]]; then
        [[ $BENCH_HASH =~ ^[0-9a-f]{40}$ ]] || die "invalid benchmark commit"
        script="$SCRIPTS/guest/bench-node.sh"
        ENV_VARS+=" $(guest_env "BENCH_HASH=$BENCH_HASH")"
    fi
    local args=""
    (($#)) && args=$(printf ' %q' "$@")
    cat "$SCRIPTS/guest/common.sh" "$script" | vssh "$vm" "env ${ENV_VARS:-} bash -c $(printf %q "$REMOTE_RUNNER") _$args"
}

# --- Physical nodes (docs/lab.md "Physical nodes (qualified clock)") ---

# Whether $1 is a physical node's name (PHYS_A or PHYS_B).
is_phys() { [[ -n $1 && ($1 == "$PHYS_A" || $1 == "$PHYS_B") ]]; }

# Per physical node setting: physvar NODE FIELD, e.g. physvar rhythm WG -> $PHYS_A_WG.
physvar() {
    local prefix
    case "$1" in
        "$PHYS_A") prefix=PHYS_A ;;
        "$PHYS_B") prefix=PHYS_B ;;
        *) die "unknown physical node '$1' (use $PHYS_A or $PHYS_B)" ;;
    esac
    # A setting only one of them has (PHYS_A_DATA_FILE, PHYS_B_MD...) is empty for the other.
    eval "echo \"\${${prefix}_$2:-}\""
}

# Expands a selector into physical node names: a, b, all, or a name.
phys_of() {
    case "${1:-all}" in
        a | "$PHYS_A") echo "$PHYS_A" ;;
        b | "$PHYS_B") echo "$PHYS_B" ;;
        all | "") echo "$PHYS_A $PHYS_B" ;;
        *) die "unknown physical node '$1' (use a, b, all, $PHYS_A or $PHYS_B)" ;;
    esac
}

# The physical nodes on the overlay (`phys up` wrote .lab/phys/NODE/member), and those joined to
# Kubernetes (.lab/phys/NODE/joined).
phys_members() {
    local p out=()
    for p in "$PHYS_A" "$PHYS_B"; do [[ ! -f $LOCAL_STATE_DIR/phys/$p/member ]] || out+=("$p"); done
    echo "${out[*]}"
}
phys_joined() {
    local p out=()
    for p in "$PHYS_A" "$PHYS_B"; do [[ ! -f $LOCAL_STATE_DIR/phys/$p/joined ]] || out+=("$p"); done
    echo "${out[*]}"
}

# An overlay member's address: a VM's or a physical node's.
member_wg() { if is_phys "$1"; then physvar "$1" WG; else vmvar "$1" WG; fi; }

# A command on a physical node's server, with stdin: phys_ssh NODE CMD. PHYS_SSH_TIMEOUT
# (seconds), if set, bounds the whole command, connection included.
phys_ssh() {
    local host jump bound=()
    host=$(physvar "$1" HOST)
    shift
    [[ -z ${PHYS_SSH_TIMEOUT:-} ]] || bound=(timeout -k 5 "$PHYS_SSH_TIMEOUT")
    if on_host "$host"; then
        "${bound[@]}" bash -c "$*"
        return
    fi
    jump=$(host_jump "$host")
    "${bound[@]}" ssh "${SSH_OPTS[@]}" ${jump:+-J "$jump"} "$host" "$@"
}

# Runs a script on a physical node's server, as run_on_vm runs it in a VM: common.sh first, and
# for scripts/host/phys-node.sh, kubeadm.sh's functions too.   run_on_phys NODE SCRIPT [ARGS...]
run_on_phys() {
    local node=$1 script=$2
    shift 2
    local args=""
    (($#)) && args=$(printf ' %q' "$@")
    {
        cat "$SCRIPTS/guest/common.sh"
        if [[ $script == "$SCRIPTS/host/phys-node.sh" ]]; then
            # kubeadm.sh without its command dispatch: its functions only.
            printf 'kubeadm_functions_only=1\n'
            cat "$SCRIPTS/guest/kubeadm.sh"
        fi
        cat "$script"
    } | phys_ssh "$node" "env ${ENV_VARS:-} bash -c $(printf %q "$REMOTE_RUNNER") _$args"
}

# run_on_member / member_ssh: run_on_vm and vssh, or their physical-node forms.
run_on_member() { if is_phys "$1"; then run_on_phys "$@"; else run_on_vm "$@"; fi; }
member_ssh() { if is_phys "$1"; then phys_ssh "$@"; else vssh "$@"; fi; }

# The physical nodes' containerd client (scripts/host/phys-node.sh's containerd, not Docker's).
# shellcheck disable=SC2034 # used by lab.sh
PHYS_CTR="sudo /opt/flaminio-k8s/bin/ctr --address /run/flaminio-containerd/containerd.sock"

# What scripts/host/phys-node.sh reads, for physical node $1, and VAR=value pairs, as remote env
# words: the node, its data device, the Kubernetes pins.
phys_env() {
    local p=$1
    shift
    guest_env "NODE_NAME=$p" "NODE_IP=$(physvar "$p" WG)" "DATA_MODE=$(physvar "$p" DATA)" "DATA_GIB=$PHYS_DATA_GIB" \
        "DATA_FILE=$(physvar "$p" DATA_FILE)" "MD_NAME=$(physvar "$p" MD)" "VG=$(physvar "$p" VG)" "LV=$PHYS_LV" \
        "MD_DISKS=$(physvar "$p" MD_DISKS)" "KUBERNETES_VERSION=$KUBERNETES_VERSION" \
        "KUBERNETES_CNI_VERSION=$KUBERNETES_CNI_VERSION" "KUBERNETES_APT_KEY_FPR=$KUBERNETES_APT_KEY_FPR" \
        "CONTAINERD_VERSION=$CONTAINERD_VERSION" "CONTAINERD_SHA256=$CONTAINERD_SHA256" "RUNC_VERSION=$RUNC_VERSION" \
        "RUNC_SHA256=$RUNC_SHA256" "$@"
}

# phys_sh NODE COMMAND [VAR=value...]: scripts/host/phys-node.sh COMMAND on NODE's server.
phys_sh() {
    local p=$1 command=$2
    shift 2
    ENV_VARS="$(phys_env "$p" "$@")" run_on_phys "$p" "$SCRIPTS/host/phys-node.sh" "$command"
}

# The running Docker containers of NODE's server, one "/NAME ID STATUS STARTED RESTARTS" line
# each (read-only).
phys_snapshot() { phys_sh "$1" docker-snapshot </dev/null; }

# phys_guard_ready NODE SNAPSHOT: refuses unless every container runs, and PHYS_x_GUARD (if set)
# matches one of them.
phys_guard_ready() {
    local p=$1 snap=$2 pattern bad
    bad=$(awk 'NF && $3 != "running" {print $1 " (" $3 ")"}' <<<"$snap")
    [[ -z $bad ]] || die "$p: Docker containers not running before anything is done: $(tr '\n' ' ' <<<"$bad")"
    pattern=$(physvar "$p" GUARD)
    [[ -z $pattern ]] || awk '{sub(/^\//, "", $1); print $1}' <<<"$snap" | grep -Eq -- "$pattern" ||
        die "$p: no running Docker container matches '$pattern' (its guard, scripts/lab.conf): refused, nothing done"
}

# phys_guard_check BEFORE AFTER: every container of BEFORE still runs, unchanged (the same id,
# start time and restart count). Prints each one that changed, and fails.
phys_guard_check() {
    local line now bad=0
    while IFS= read -r line; do
        [[ -n $line ]] || continue
        grep -qxF -- "$line" <<<"$2" && continue
        now=$(grep -F -- "${line%% *} " <<<"$2" || true)
        printf '  %s: was "%s", now "%s"\n' "${line%% *}" "$line" "${now:-gone}"
        bad=1
    done <<<"$1"
    return "$bad"
}

# phys_guarded NODE WHAT CMD...: runs CMD between two snapshots of NODE's Docker containers
# (79-U7b-P-6), in a subshell with errexit (a die in it ends CMD only). Refuses before CMD if
# the containers are not all running or the guard pattern matches none; dies after CMD if one
# that ran before has stopped or restarted, whatever CMD did; then dies if CMD failed. The
# snapshots go to .lab/phys/NODE/docker.log. A plain command only: in a condition (if, while,
# ||, &&, !) bash ignores errexit in CMD, so a failing command in it would not stop it; refused
# there, before anything is done.
phys_guarded() {
    local p=$1 what=$2 before after rc flags=$- d="$LOCAL_STATE_DIR/phys/$1"
    shift 2
    set +e
    (
        set -e
        false
        exit 0
    )
    rc=$?
    [[ $flags != *e* ]] || set -e
    ((rc != 0)) || die "$p: phys_guarded ($what) runs in a condition, where errexit is ignored: refused, nothing done"
    mkdir -p "$d"
    before=$(phys_snapshot "$p") || die "$p: cannot list its Docker containers: nothing done ($what)"
    phys_guard_ready "$p" "$before"
    printf '%s before %s\n%s\n' "$(date -u +%FT%TZ)" "$what" "$before" >>"$d/docker.log"
    set +e
    (
        set -e
        "$@"
    )
    rc=$?
    [[ $flags != *e* ]] || set -e
    after=$(phys_snapshot "$p") || die "$p: cannot list its Docker containers after $what: check them now"
    printf '%s after %s\n%s\n' "$(date -u +%FT%TZ)" "$what" "$after" >>"$d/docker.log"
    phys_guard_check "$before" "$after" >&2 ||
        die "$p: a Docker container that ran before $what stopped or restarted (above): stopped here; check the server's services now ($d/docker.log)"
    ((rc == 0)) || die "$p: $what failed (above)"
}

# phys_checked NODE WHAT CMD...: one command whose status matters, between two snapshots of NODE's
# containers, as phys_guarded; also in a condition, for it does not rely on errexit. CMD's output
# and status; dies when the guard refuses. When a container changed, or it cannot tell, it says so and
# exits PHYS_CHANGED: who repeats it by itself would take the change for the state to keep.
PHYS_CHANGED=90
phys_checked() {
    local p=$1 what=$2 before after rc=0 d="$LOCAL_STATE_DIR/phys/$1"
    shift 2
    mkdir -p "$d"
    before=$(phys_snapshot "$p") || die "$p: cannot list its Docker containers: nothing done ($what)"
    phys_guard_ready "$p" "$before"
    printf '%s before %s\n%s\n' "$(date -u +%FT%TZ)" "$what" "$before" >>"$d/docker.log"
    "$@" || rc=$?
    # Never 255, even if the connection went: a campaign resumes on 255 by itself, and its next
    # snapshot would take a restarted container for the state to keep.
    after=$(phys_snapshot "$p") || {
        (die "$p: cannot list its Docker containers after $what (exit $rc; 255: the connection was lost): check them now, then run the command again") || exit "$PHYS_CHANGED"
    }
    printf '%s after %s\n%s\n' "$(date -u +%FT%TZ)" "$what" "$after" >>"$d/docker.log"
    phys_guard_check "$before" "$after" >&2 || {
        (die "$p: a Docker container that ran before $what stopped or restarted (above): stopped here; check the server's services now ($d/docker.log)") || exit "$PHYS_CHANGED"
    }
    return "$rc"
}

# member_guarded MEMBER WHAT CMD...: phys_guarded on a physical node; CMD as it is on a VM. Dies
# if CMD fails, as phys_guarded does.
member_guarded() {
    if is_phys "$1"; then
        phys_guarded "$@"
    else
        local m=$1 what=$2
        shift 2
        "$@" || die "$m: $what refused (above)"
    fi
}

# One question of a named run_detached:   polled VM COMMAND
# Prints the answer, with a ? for each byte that is no printable ASCII, tab or newline. It fails without a whole answer in
# POLL_LIMIT seconds, or with one over POLL_MAX bytes: 10 s of a chaos run's log are a few lines.
POLL_LIMIT=120 POLL_MAX=1048576
polled() (
    set +e -o pipefail
    # A process group for the job, so that the end of this shell takes its ssh, and that of a relay, and nothing else.
    set -m
    trap 'kill -KILL %1 2>/dev/null' EXIT
    d=$(mktemp -d) && mkfifo "$d/answer" || exit 1
    # Both ends are open before the name goes. The one for reading and writing keeps the other from waiting.
    exec 4<>"$d/answer"
    exec 3<"$d/answer"
    rm -r "${d:?}"
    # The last byte says that ssh succeeded. No answer has it.
    { vssh "$1" "$2" </dev/null | head -c $((POLL_MAX + 1)) | tr -c '\n\t\40-\176' '?' && printf '\001'; } >&4 2>/dev/null 3<&- 4>&- &
    exec 4>&-
    IFS= read -r -d '' -t "$POLL_LIMIT" state <&3
    ((${#state} <= POLL_MAX + 1)) && [[ $state == *$'\001' ]] && printf '%s' "${state%?}"
)

# Runs a guest script detached from SSH (as a transient systemd unit in the VM), so long jobs
# survive a dropped connection. Streams its output while polling, retrying through network
# errors, and returns its exit status.   run_detached VM SCRIPT [ARGS...]
# With DETACHED_UNIT, under that name, of a chaos run's client or fio job. One whose files are on the VM already is
# refused, and a unit that has ended without an exit status (it was killed) ends the wait: a warning, and 1.
run_detached() {
    local vm=$1 script=$2
    shift 2
    local unit args rc="" shown=0 out named="" new="" active="" gone="" ask=vssh
    unit="flaminio-$(basename "$script" .sh)-$(date +%s)-$BASHPID-$RANDOM"
    if [[ -n ${DETACHED_UNIT+x} ]]; then
        [[ $DETACHED_UNIT =~ ^flaminio-(history|fio)-[0-9a-f]{16}-[1-9][0-9]{0,3}$ ]] || {
            warn "$vm: not the name of a chaos run's unit: $(printf %q "$DETACHED_UNIT")"
            return 1
        }
        named=1 unit=$DETACHED_UNIT ask=polled
        # noclobber: of two calls with one name, one makes the script.
        new=" && for f in sh log rc; do if [ -e ~/.flaminio-lab/$unit.\$f ] || [ -L ~/.flaminio-lab/$unit.\$f ]; then
                echo \"$unit.\$f is there already\" >&2; exit 1; fi; done && set -C"
        # The state before the exit code: a unit that had ended by then has left its code, or never will.
        active="active=\$(systemctl is-active $unit 2>/dev/null); "
    fi
    args=""
    (($#)) && args=$(printf ' %q' "$@")
    cat "$SCRIPTS/guest/common.sh" "$script" | vssh "$vm" "mkdir -p ~/.flaminio-lab$new && cat > ~/.flaminio-lab/$unit.sh" ||
        { rc=$?; [[ -z $named ]] || { warn "$vm: $unit was not started"; return 1; }; (exit "$rc"); }
    local command="cd ~; env ${ENV_VARS:-} bash ~/.flaminio-lab/$unit.sh$args > ~/.flaminio-lab/$unit.log 2>&1;
                 echo \$? > ~/.flaminio-lab/$unit.rc"
    vssh "$vm" "sudo systemd-run --quiet --unit=$unit --uid=$(printf %q "$VM_USER") --setenv=$(printf %q "HOME=/home/$VM_USER") \
        bash -c $(printf %q "$command")" ||
        { rc=$?; [[ -z $named ]] || { warn "$vm: $unit was not started, or the answer was lost"; return 1; }; (exit "$rc"); }
    log "$vm: running $(basename "$script") as unit $unit (survives SSH drops)"
    # shellcheck disable=SC2088 # expanded by the remote shell
    local logf="~/.flaminio-lab/$unit.log" state
    while true; do
        sleep 10
        # Only complete lines are printed while the job runs; the exit code is read in the same
        # round trip, and once it exists the rest of the log is printed.
        [[ -z $named ]] || gone="
                elif [ \"\$active\" = inactive ] || [ \"\$active\" = failed ]; then echo GONE; tail -n +$((shown + 1)) $logf || true;"
        if ! state=$("$ask" "$vm" "${active}rc=\$(cat ~/.flaminio-lab/$unit.rc 2>/dev/null); n=\$(wc -l < $logf);
                if [ -n \"\$rc\" ]; then echo \"RC=\$rc\"; tail -n +$((shown + 1)) $logf;$gone
                else echo \"N=\$n\"; tail -n +$((shown + 1)) $logf | head -n \$((n - $shown)); fi" 2>/dev/null); then
            warn "$vm unreachable; still waiting for $unit"
            continue
        fi
        # A chaos run takes no other word from a VM than these, and shows nothing without one.
        [[ -z $named || ${state%%$'\n'*} =~ ^(RC=([0-9]|[1-9][0-9]|1[0-9][0-9]|2[0-4][0-9]|25[0-5])|N=(0|[1-9][0-9]{0,8})|GONE)$ ]] || {
            warn "$vm: no exit status or count of lines from $unit; still waiting"
            continue
        }
        out=${state#*$'\n'}
        [[ $out == "$state" ]] && out=""
        [[ -n $out ]] && printf '%s\n' "$out"
        case "${state%%$'\n'*}" in
            GONE)
                warn "$vm: $unit has ended without an exit status"
                rc=1
                break
                ;;
            RC=*) rc=${state%%$'\n'*}; rc=${rc#RC=}; break ;;
            N=*) shown=${state%%$'\n'*}; shown=${shown#N=} ;;
        esac
    done
    return "$rc"
}

# Renders a template, replacing {{NAME}} with the value of $NAME.
render() {
    local text name isset
    text=$(<"$1")
    for name in $(grep -o '{{[A-Z_][A-Z0-9_]*}}' "$1" | sort -u | tr -d '{}'); do
        eval "isset=\${$name+x}"
        [[ -n $isset ]] || die "template $1 uses unset variable $name"
        text=${text//"{{$name}}"/$(eval "printf '%s' \"\$$name\"")}
    done
    printf '%s\n' "$text"
}

# Waits until a command succeeds: wait_for DESCRIPTION TIMEOUT_SECONDS CMD...
wait_for() {
    local what=$1 timeout=$2 start=$SECONDS
    shift 2
    log "waiting for $what"
    until "$@" >/dev/null 2>&1; do
        ((SECONDS - start < timeout)) || die "timed out after ${timeout}s waiting for $what"
        sleep 5
    done
}

# The span the raw jobs of bench-reads read (docs/issues/9): a span of the volume's size, from where
# its data starts on the node's disk, as the guest step `bench-reads.sh range` found it.
#   bench_reference SPAN FIRST END TOTAL DISK_BYTES
# SPAN is the volume's size (16G); FIRST and END the range in GiB; TOTAL the bytes the traced
# read took from the disk. Prints "OFFSET LENGTH" in GiB, or stops when the range cannot stand
# for the volume's data. Integers only.
bench_reference() {
    (($# == 5)) || die "bench_reference: 5 arguments, not $#"
    local span=$1 first=$2 end=$3 total=$4 disk=$5 n s sb d off
    [[ $span =~ ^([1-9][0-9]*)G$ ]] || die "bench_reference: the volume's size $span is not <n>G"
    s=${BASH_REMATCH[1]} sb=$((BASH_REMATCH[1] << 30))
    # Leading zeros would be octal to bash.
    for n in "$first" "$end" "$total" "$disk"; do
        [[ $n =~ ^(0|[1-9][0-9]*)$ ]] || die "bench_reference: $n is not a number"
    done
    ((total * 10 >= sb * 9)) ||
        die "the traced read took $((total >> 20)) MiB from the disk, under 90% of the volume ($span): its data is not on this disk, or was never written (FILL=1 writes it)"
    ((total * 10 <= sb * 11)) ||
        die "the traced read took $((total >> 20)) MiB from the disk, over 110% of the volume ($span): something else read the disk meanwhile; run again"
    ((first < end)) || die "no 1 GiB region of the disk gave the traced read 64 MiB or more"
    # A volume not aligned to 1 GiB takes one region more than its size.
    (((end - first - 1) * 2 <= s * 3)) ||
        die "the volume's data spans GiB $first-$end of the disk, more than 1.5 times its size ($span) and one region: it is spread out (refill it with FILL=1, or use a new volume), or something else read the disk meanwhile"
    d=$((disk >> 30)) off=$first
    ((first + s <= d)) || off=$((d - s))
    ((off >= 0)) || die "the disk ($d GiB) is smaller than the volume ($span)"
    echo "$off $s"
}
