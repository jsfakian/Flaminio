#!/usr/bin/env bash
# Lab check for #44: what a resync moves when a replica node comes back, with the target that ran while
# the node was away (its dirty set says what to compare), and with one that replaced it (it compares
# every chunk whole). Each run, on a volume of its own (16 GiB in 64 chunks, RF 2) whose target is on
# fl-a and whose other replicas are on fl-b:
#   1. 64 MiB are written at the start of every chunk (4 GiB), with every ISR full;
#   2. fl-b's data plane is stopped, and every ISR is fl-a alone;
#   3. W = 128 MiB of random data is written in half of the chunks: half over that data, half where
#      nothing was. In a "replaced" run the volume is detached and attached again halfway;
#   4. fl-b's data plane starts. Until every ISR is full again: the bytes fl-b received and sent on the
#      overlay, the time, and the target's own summary of the resync (its log line resync_summary);
#   5. the whole volume is compared through fl-a; then, with fl-a's data plane stopped, through fl-b,
#      which has only its own copy to serve it from.
# Three runs of each kind, alternating, on the same binaries and the same day. It prints medians and
# spreads, and the differences; everything is kept in .lab/dirty-resync/<run>/.
# It refuses, with nothing changed, unless fl-a and fl-b run the data plane with no volume attached and
# are the only nodes that would take replicas; the lab's VMs cannot run it (#83). It formats no disk and
# confirms no deletion. However it ends, it starts the nodes it stopped (with the settings of make
# node-up) and deletes its volume, and only that; what it cannot undo it names, with the command.
#   scripts/checks/dirty-resync.sh
set -euo pipefail
# Nothing of the caller's environment changes a node's binary, formats its disk, or changes who asks the
# metadata service.
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE RERUN
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

target=$VM_A member=$VM_B
MIB=1048576
BLOCKS=32768                        # W, in 4 KiB blocks
RX_LIMIT=$((BLOCKS * 4096 + 32 * MIB)) # W, and 32 MiB for the transport and the overlay's other traffic
run=dirty-resync-$(date +%s)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
unit=flaminio-$run # of the writes and reads in the VMs
logs="$LOCAL_STATE_DIR/dirty-resync/$run"
day=$(date -u +%F)
export VOL=""
creating="" # the volume whose create has not answered yet
ours=""     # the volume this run created, until it is deleted
left=()     # what could not be undone, with its command
commit="" binaries=""
n=0 mode="" epoch="" dev="" seed="" cursor="" line="" rx=0 tx=0 wall_ms=0

admin() { metactl "$VM_A" "$VM_A" "$@"; }
number() { [[ $1 =~ ^(0|[1-9][0-9]{0,17})$ ]]; } # what fits bash's arithmetic, in decimal

# --- Before anything is changed ---

# attached_on NODE: the volumes its data plane serves, or maintains, a line each. Exits 3 if it does not
# run, 1 if its answer cannot be read.
attached_on() {
    local what out rc fields words
    for what in list maintenance; do
        rc=0
        out=$(run_on_member "$1" "$SCRIPTS/guest/node.sh" "$what") || rc=$?
        [[ "$rc $out" != "3 not running" ]] || return 3
        fields='[a-z]+'
        [[ $what == list ]] || fields='[a-z]+ [0-9]+'
        ((rc == 0)) && [[ $out =~ ^ok\ limit\ [0-9]+((\ [a-zA-Z0-9][a-zA-Z0-9._-]{0,127}\ $fields)*)$ ]] || return 1
        read -r -a words <<<"${BASH_REMATCH[1]}"
        set -- "$1" "${words[@]}"
        while (($# > 1)); do
            echo "$2"
            if [[ $what == list ]]; then set -- "$1" "${@:4}"; else set -- "$1" "${@:5}"; fi
        done
    done
}

# What the nodes run, and would start: a line for each file.
binaries_now() {
    local vm out
    for vm in "$target" "$member"; do
        out=$(vssh "$vm" 'set -e; pid=$(systemctl show -p MainPID --value flaminio-node)
            sudo sha256sum "/proc/$pid/exe" ~/flaminio/dataplane/target/release/flaminio-io /usr/local/bin/flaminio-meta | cut -c1-64') || return
        [[ $out =~ ^([0-9a-f]{64})$'\n'([0-9a-f]{64})$'\n'([0-9a-f]{64})$ ]] || return
        [[ ${BASH_REMATCH[1]} == "${BASH_REMATCH[2]}" ]] || {
            warn "$vm runs another flaminio-io than the one it would start (make node-up)"
            return 1
        }
        printf '%s\n' "$vm flaminio-io ${BASH_REMATCH[1]}" "$vm flaminio-meta ${BASH_REMATCH[3]}"
    done
}

# Before every run, and after the last: the binaries and the day of the first.
same_conditions() {
    local out
    out=$(binaries_now) || die "cannot tell which binaries $target and $member run"
    [[ -n $binaries ]] || binaries=$out
    [[ $out == "$binaries" ]] || die "the binaries changed since the first run: the runs cannot be compared"
    [[ $(date -u +%F) == "$day" ]] || die "the day (UTC) changed since the first run: the runs cannot be compared"
}

# Before every run: S12's refusals. It only reads.
refuse_unless_ready() {
    local vm rc out nodes v
    for vm in "$target" "$member"; do
        rc=0
        # With the clock contract that the node is started with.
        out=$(ENV_VARS=$(node_env "$vm") run_on_vm "$vm" "$SCRIPTS/guest/node.sh" clock-check 2>&1) || rc=$?
        ((rc != 255)) || die "$vm cannot be reached: this run changed nothing"
        [[ $rc == 0 || $out != *"clock profile refused"* ]] ||
            die "$vm: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing"
        ((rc == 0)) || die "$vm: its clock cannot be checked: ${out##*$'\n'}"
    done
    out=$(etcd_meta /flaminio/v1/identity-mode | jq -r '.kvs[0].value | @base64d | fromjson | .mode') || out="unreadable"
    [[ $out == ACTIVE ]] || die "the store identity mode is not ACTIVE ($out): no node would sweep the deleted replicas (docs/lab.md, "Store identity")"
    for vm in "$target" "$member"; do
        rc=0
        out=$(attached_on "$vm") || rc=$?
        ((rc != 3)) || die "$vm: its data plane does not run (scripts/lab.sh node up $vm)"
        ((rc == 0)) || die "$vm: cannot read what its data plane has attached"
        [[ -z $out ]] || die "$vm has volumes attached (${out//$'\n'/ }): this check stops its data plane. Detach them first"
    done
    nodes=$(admin nodes) || die "cannot list the nodes"
    out=$(jq -r '[.nodes[]? | select((.alive // false) and (.draining // false | not)
        and (.labels // {} | has("flaminio.io/witness") | not)) | .id] | sort | join(" ")' <<<"$nodes") || die "cannot read the nodes"
    [[ $out == "$(printf '%s\n' "$target" "$member" | sort | paste -sd' ')" ]] ||
        die "the nodes that would take replicas are '$out', not $target and $member alone: drain the others, or start these"
    for vm in $(data_vms) $(phys_members); do
        [[ $vm != "$target" && $vm != "$member" ]] || continue
        rc=0
        out=$(attached_on "$vm") || rc=$?
        ((rc != 3)) || continue
        ((rc == 0)) || die "$vm: cannot tell which volumes it has attached: one with a replica here would be in the figures"
        for v in $out; do
            nodes=$(admin get "$v") || die "$vm has $v attached, which cannot be looked up"
            nodes=$(jq -r "[.volume.chunks[] | $chunk_replica_nodes | .[]] | unique | join(\" \")" <<<"$nodes") || nodes=""
            [[ -n $nodes ]] || die "$vm has $v attached, whose replicas cannot be read"
            [[ " $nodes " != *" $target "* && " $nodes " != *" $member "* ]] ||
                die "$v, attached on $vm, has replicas on $nodes: its resync would be in the figures. Detach it first"
        done
    done
    rc=0
    meta_try get "$VOL" || rc=$?
    ((rc != 0)) || die "$VOL exists already"
    [[ $META_ERR == *"code = NotFound"* ]] || die "cannot tell whether $VOL exists: $META_ERR"
    same_conditions
}

# The commit of the data plane's sources in the VMs: this checkout's, if it is clean and theirs are the same.
# What was built from them is not known: a build may have failed. The results give the binaries' hashes.
deployed_commit() {
    local vm out
    commit=$(git -C "$REPO_ROOT" rev-parse HEAD) || commit=""
    [[ $commit =~ ^[0-9a-f]{40}$ ]] || die "cannot read this checkout's commit"
    out=$(git -C "$REPO_ROOT" status --porcelain -- dataplane) || die "cannot read this checkout's state"
    [[ -z $out ]] || die "dataplane/ has changes that no commit has: the results could not name what ran"
    out=$(cd "$REPO_ROOT" && git ls-files -z dataplane | xargs -0 sha256sum) || die "cannot hash dataplane/"
    for vm in "$target" "$member"; do
        vssh "$vm" 'cd ~/flaminio && sha256sum --check --quiet --strict - >&2' <<<"$out" ||
            die "$vm: the data plane's sources there are not those of this checkout's commit (make deploy, then make node-up)"
    done
}

# --- Restoring ---

# try LEFT CMD...: CMD in a shell of its own, so that its failure stops nothing else; LEFT is then what
# is left to do. Read its status after it: in a condition, bash would ignore errexit in CMD.
try() {
    local what=$1 rc
    shift
    (set -e; "$@")
    rc=$?
    ((rc == 0)) || left+=("$what")
    return "$rc"
}

# A write whose ssh is gone would go on, to whatever volume gets the device's name next. Only the unit's
# state tells that none does: the stop also fails for a unit that is not there, whose state is inactive.
# shellcheck disable=SC2317 # through try
stop_io() {
    local state
    state=$(vssh "$1" "sudo systemctl stop $unit.service 2>/dev/null; systemctl show -p ActiveState --value $unit.service")
    [[ $state == inactive || $state == failed ]]
}

# A node that runs is left alone.
# shellcheck disable=SC2317 # through try
start_node() {
    local rc=0
    vssh "$1" "systemctl is-active --quiet flaminio-node" || rc=$?
    ((rc != 255)) || lost "$1"
    ((rc == 0)) || cmd_node up "$1"
}

# With lab.sh's own deletion, but on fl-a and fl-b alone, where the volume's replicas were seen to be:
# it would start fl-c's node too, if that is stopped. Exits ELSEWHERE if another node still has replicas:
# delete_volume, which was not told of that node, would say that they are deleted and may be confirmed.
ELSEWHERE=4
# shellcheck disable=SC2317 # through try; the functions in it from delete_volume
delete_ours() {
    data_vms() { vms_of all; }
    phys_members() { :; }
    die() {
        [[ $* != "$ours is pending for "* ]] || exit "$ELSEWHERE"
        warn "$*"
        exit 1
    }
    RERUN="VOL=$ours make vol-delete" delete_volume "$ours"
}

# Ends the run: its volume detached and unheld, both data planes running, the volume and its replicas
# deleted. What is left to do is in `left`. While the run may still write in a VM, the volume stays attached
# there, and is not deleted. Needs errexit off, and never in a condition: errexit would be off in its steps.
put_back() {
    local vm rc quiet=()
    left=()
    for vm in "$target" "$member"; do
        try "stop the run's reads and writes on $vm: scripts/lab.sh exec $vm sudo systemctl stop $unit" stop_io "$vm"
        rc=$?
        ((rc != 0)) || quiet+=("$vm")
    done
    for vm in "${quiet[@]}"; do try "start the data plane of $vm: scripts/lab.sh node up $vm" start_node "$vm"; done
    for vm in "${quiet[@]}"; do try "detach $ours from $vm: VOL=$ours scripts/lab.sh vol detach $vm" cmd_vol detach "$vm"; done
    if ((${#quiet[@]} < 2)); then
        left+=("only once its reads and writes have ended, detach $ours, start the data planes and delete it, which is one command: VOL=$ours make vol-delete")
        return
    fi
    try "delete $ours: VOL=$ours make vol-delete" delete_ours
    rc=$?
    ((rc != ELSEWHERE)) ||
        left[-1]="$ours is deleted, but NOT its replicas on another node than $target and $member, which this check leaves alone. Do not confirm them yet: VOL=$ours make vol-delete deletes them, and then names the command that confirms it"
    ((${#left[@]} > 0)) || ours=""
}

# tell MESSAGE: to restore.log, and to the terminal if that is still there.
tell() {
    warn "$*"
    { warn "$*"; } 2>&3 || true
}

# On a failure only.
restore() {
    local what
    # A Ctrl-C also ends the `tee` this check may write to: PIPE, too.
    trap '' HUP INT TERM PIPE
    set +e
    [[ -n $creating$ours ]] || return
    # Not the terminal, whose loss would make each step fail that logs something.
    # Nor a log that cannot be written, on a full disk.
    if { echo "restoring" >>"$logs/restore.log"; } 2>/dev/null; then exec >>"$logs/restore.log" 2>&1; else exec >/dev/null 2>&1; fi
    [[ -z $creating ]] || tell "the create of $creating did not answer: it may exist. This run deletes nothing it is not sure to have made; if it exists: VOL=$creating make vol-delete"
    [[ -n $ours ]] || return
    tell "restoring after a failure: this may take some minutes (its steps: $logs/restore.log)"
    # Again if something is left: a step that the failure cut off may still have been going on in its VM.
    put_back
    if ((${#left[@]} > 0)); then
        sleep 60
        put_back
    fi
    if ((${#left[@]} == 0)); then
        tell "restored: both data planes run, and the run's volume is deleted"
    else
        for what in "${left[@]}"; do tell "not undone: $what"; done
    fi
}

# A signal that comes just as the check fails, before `restore` ignores it, would otherwise end the
# restore with an `exit`.
interrupted() {
    trap '' HUP INT TERM PIPE
    restore
    trap - EXIT
    exit 1
}

# --- Steps ---

# isr_is NODE...: every chunk's ISR is these nodes. Not by jq's status: for an empty answer, some versions give 0.
isr_is() {
    [[ $(admin get "$VOL" | jq "(.volume.chunks | length) == 64 and
        all(.volume.chunks[]; ($chunk_isr_nodes | sort) == (\$ARGS.positional | sort))" --args "$@") == true ]]
}

make_volume() {
    local rc=0
    creating=$VOL
    meta_try create "$VOL" 16G 2 1 256M "$target" || rc=$?
    if ((rc != 0)); then
        [[ $META_ERR != *"code = AlreadyExists"* ]] || creating=""
        die "creating $VOL failed, so this run deletes nothing: $META_ERR"
    fi
    ours=$VOL creating=""
    [[ $(admin get "$VOL" | jq --arg bytes $((256 * MIB)) "(.volume.chunks | length) == 64 and .volume.chunkBytes == \$bytes and
        all(.volume.chunks[]; ($chunk_replica_nodes | sort) == (\$ARGS.positional | sort))" --args "$target" "$member") == true ]] ||
        die "$VOL is not 64 chunks of 256 MiB, each with a replica on $target and on $member"
}

# attach_on NODE: under a new epoch, in epoch; its device, in dev.
attach_on() {
    local before=${epoch:-0} info
    cmd_vol attach "$1" >/dev/null
    info=$(admin get "$VOL")
    epoch=$(jq -r '.volume.epoch // ""' <<<"$info")
    if ! number "$epoch" || ((epoch <= before)); then die "$VOL has epoch '$epoch' after its attach, not one above $before"; fi
    [[ $(jq -r '.volume.target // ""' <<<"$info") == "$1" ]] || die "$VOL is attached elsewhere than on $1"
    dev=$(node_device "$1" "$VOL")
}

# data NODE write PART | verify: scripts/guest/dirty-resync.sh, on the volume's device there.
data() {
    ENV_VARS=$(guest_env "VOLUME=$VOL" "DEV=$dev" "SEED=$seed" "UNIT=$unit") run_on_vm "$1" "$SCRIPTS/guest/dirty-resync.sh" "${@:2}"
}

# stop_node NODE: its data plane, unless a volume that is not this run's was attached there meanwhile.
stop_node() {
    local out
    out=$(attached_on "$1") || die "$1: cannot tell what it has attached, before its data plane is stopped"
    [[ -z $out || $out == "$VOL" ]] || die "$1 has other volumes attached (${out//$'\n'/ }): its data plane is not stopped"
    run_on_vm "$1" "$SCRIPTS/guest/node.sh" down
}

target_down() { vssh "$target" "! systemctl is-active --quiet flaminio-node && ! pgrep -x flaminio-io >/dev/null"; }

# The member's counters of the overlay, RX TX.
counters() {
    local out
    out=$(vssh "$member" "cd /sys/class/net/wg0/statistics && echo \$(cat rx_bytes tx_bytes)") || return
    [[ $out =~ ^[0-9]+\ [0-9]+$ ]] && number "${out% *}" && number "${out#* }" && echo "$out"
}

# Starts the member's data plane and waits for every ISR to be full: rx, tx, wall_ms. The watcher runs on
# the target's node, and its clock gives the time.
measure() {
    local watcher t0 t1 before after
    # What it says on stderr goes to the log. It ends by itself, and only reads.
    exec {watcher}< <(
        exec 3>&- 2>"$logs/run-$n.watch"
        run_on_vm "$target" "$SCRIPTS/guest/dirty-resync.sh" watch "$VOL" "$(vmvar "$target" WG):$META_PORT" "$target" "$member"
    )
    IFS= read -r -u "$watcher" t0 || die "invalid run: the watch of the ISRs did not start: $(tail -1 "$logs/run-$n.watch")"
    echo "clock_start_ns $t0" >"$logs/run-$n.counters"
    before=$(counters) || die "invalid run: cannot read the counters of $member"
    echo "before_rx_tx $before" >>"$logs/run-$n.counters"
    cmd_node up "$member"
    IFS= read -r -u "$watcher" t1 ||
        die "invalid run: the watch of the ISRs ended before it saw them full (its limit is 300 s): $(tail -1 "$logs/run-$n.watch")"
    after=$(counters) || die "invalid run: cannot read the counters of $member"
    printf '%s\n' "after_rx_tx $after" "clock_end_ns $t1" >>"$logs/run-$n.counters"
    exec {watcher}<&-
    if ! [[ $t0 =~ ^[1-9][0-9]{18}$ && $t1 =~ ^[1-9][0-9]{18}$ ]] || ((t1 <= t0)); then
        die "invalid run: the clock of $target gave '$t0', then '$t1'"
    fi
    wall_ms=$(((t1 - t0) / 1000000))
    rx=$((${after% *} - ${before% *})) tx=$((${after#* } - ${before#* }))
    ((rx >= 0 && tx >= 0)) || die "invalid run: the counters of $member went back ($before, then $after)"
}

# The summaries the target's node logged for the volume since the run began.
summaries() {
    local log="$logs/run-$n.log"
    vssh "$target" "sudo journalctl --sync; sudo journalctl -u flaminio-node --after-cursor '$cursor' --no-pager -o cat" >"$log" || die "cannot read the log of $target"
    grep -F "resync_summary " "$log" | grep -F " volume=$VOL " || true
}

# judge: S11, from the summaries and the counters. Keeps the figures first, whatever they are.
judge() {
    local i pattern names=(planned compared copied discarded joined dirty aborted elapsed_us) f=()
    # What the target logs as the last chunk joins may take a moment to reach the journal.
    for ((i = 0; i < 10; i++)); do
        line=$(summaries)
        [[ -z $line ]] || break
        sleep 1
    done
    [[ -n $line ]] || die "the target logged no summary of the resync of $member"
    [[ $line != *$'\n'* ]] || die "the target logged more than one summary: $line"
    pattern="^flaminio-node: resync_summary volume=$VOL member=$member epoch=([0-9]+) planned_blocks=([0-9]+) compared_blocks=([0-9]+)"
    pattern+=" copied_blocks=([0-9]+) discarded_blocks=([0-9]+) joined_chunks=([0-9]+) dirty_chunks=([0-9]+) aborted_rounds=([0-9]+) elapsed_us=([0-9]+)$"
    [[ $line =~ $pattern ]] || die "the target's summary cannot be read: $line"
    f=("${BASH_REMATCH[@]:1}")
    for i in "${f[@]}"; do number "$i" || die "the target's summary cannot be read: $line"; done
    [[ ${f[0]} == "$epoch" ]] || die "the summary is of epoch ${f[0]}, not of the measured target's, $epoch"
    f=("${f[@]:1}")
    {
        printf '{"run": %d, "mode": "%s", "epoch": %d, "rx": %d, "tx": %d, "wall_ms": %d' "$n" "$mode" "$epoch" "$rx" "$tx" "$wall_ms"
        for i in "${!names[@]}"; do printf ', "%s": %d' "${names[i]}" "${f[i]}"; done
        echo "}"
    } >"$logs/run-$n.json"
    log "run $n ($mode): $member received $((rx / MIB)) MiB and sent $((tx / MIB)) MiB in $wall_ms ms; $line"
    ((f[6] == 0)) || die "${f[6]} rounds were aborted"
    ((f[4] == 64)) || die "${f[4]} chunks joined, not 64"
    # W differs on the member in every block: fewer copies mean that it was not away, or did not get W.
    ((f[2] == BLOCKS)) || die "${f[2]} blocks were copied, not the $BLOCKS written while $member was away"
    if [[ $mode == same ]]; then
        ((f[5] == 64)) || die "only ${f[5]} of 64 chunks were resynced from the target's dirty set"
        ((f[0] <= BLOCKS)) || die "${f[0]} blocks were planned, more than the $BLOCKS written while $member was away"
    else
        ((f[5] == 0)) || die "${f[5]} chunks were resynced from a dirty set: the replaced target did not have one, so the run did not test what it meant to"
    fi
    ((rx <= RX_LIMIT)) || die "$member received $rx bytes, over the limit of $RX_LIMIT"
    ((rx >= BLOCKS * 4096)) || die "$member received $rx bytes, less than the $((BLOCKS * 4096)) copied to it: the counters do not show the resync"
}

# one_run same|replaced
one_run() {
    local again
    mode=$1 n=$((n + 1)) epoch="" VOL=$run-$n
    refuse_unless_ready
    [[ -n $commit ]] || deployed_commit
    mkdir -p "$logs"
    seed=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
    cursor=$(vssh "$target" "sudo journalctl -u flaminio-node -n 0 --show-cursor -o cat" | sed -n 's/^-- cursor: //p')
    [[ $cursor =~ ^[a-zA-Z0-9=\;]{1,300}$ ]] || die "cannot read the journal's cursor on $target"

    log "run $n of 6 ($mode target): $VOL"
    make_volume
    attach_on "$target"
    data "$target" write base
    wait_for "every ISR to be full" 300 isr_is "$target" "$member"

    stop_node "$member"
    # Before that, what the target writes would not all count as written while the member was away.
    wait_for "every ISR to be $target alone" 300 isr_is "$target"
    data "$target" write first
    if [[ $mode == replaced ]]; then
        cmd_vol detach "$target"
        attach_on "$target"
    fi
    data "$target" write second
    isr_is "$target" || die "$member is in an ISR, though its data plane was stopped"

    measure
    judge

    log "comparing the volume through $target"
    data "$target" verify
    again=$(summaries)
    [[ $again == "$line" ]] || die "$member was resynced again after the run's own resync"
    again=$(admin get "$VOL" | jq -r '.volume.epoch // ""') || die "cannot read the epoch of $VOL after the comparison"
    [[ $again == "$epoch" ]] || die "$VOL has another target than the one measured"
    cmd_vol detach "$target"
    stop_node "$target"
    target_down || die "the data plane of $target still runs: $member's own copy could not be checked"
    log "comparing $member's own copy: $target's data plane is stopped"
    attach_on "$member"
    wait_for "every ISR to be $member alone" 300 isr_is "$member"
    data "$member" verify
    isr_is "$member" || die "$target came back into an ISR while $member's own copy was read"
    target_down || die "the data plane of $target ran while $member's own copy was read"

    set +e
    put_back
    set -e
    ((${#left[@]} == 0)) || die "run $n passed, but its volume is not gone"
    cat "$logs/run-$n.json" >>"$logs/passed.jsonl"
}

# summarize FILE: S14's tables, from the six runs' figures. The spread is (max - min) / median.
summarize() {
    jq -rs '
        def stat: sort | {all: ., median: .[1], spread: (if .[1] != 0 then (.[2] - .[0]) / .[1] elif .[2] == 0 then 0 else null end)}
            | .stable = (.spread != null and .spread <= 0.1);
        def note: if .stable then "stable" else "**unstable**" end;
        def round2: . * 100 | round / 100;
        . as $runs | ["same", "replaced"] as $modes
        | [["rx", "received by the member (bytes)"], ["tx", "sent by the member (bytes)"], ["elapsed_us", "resync time (µs)"],
           ["wall_ms", "wall time, with the start and polling (ms)"], ["planned", "planned (blocks)"], ["compared", "compared (blocks)"],
           ["copied", "copied (blocks)"], ["discarded", "discarded (blocks)"], ["joined", "joined (chunks)"],
           ["dirty", "from a dirty set (chunks)"], ["aborted", "aborted (rounds)"]] as $figures
        | if ($modes | map(. as $m | $runs | map(select(.mode == $m)) | length)) != [3, 3] then error("not three runs of each kind") else . end
        | def of($m; $k): $runs | map(select(.mode == $m) | .[$k]) | stat;
        "| Target | Figure | Median | Spread | | Runs, sorted |", "|---|---|---|---|---|---|",
        ($modes[] as $m | $figures[] as [$k, $name] | of($m; $k)
            | "| \($m) | \($name) | \(.median) | \(if .spread == null then "-" else "\(.spread * 100 | round2)%" end) | \(note) | \(.all | map(tostring) | join(", ")) |"),
        "",
        "What the replaced target cost more (the difference of the medians; 4 GiB held by the member before it went away):", "",
        "| Figure | Total | Per GiB held | |", "|---|---|---|---|",
        ($figures[:3][] as [$k, $name] | of("same"; $k) as $s | of("replaced"; $k) as $r | ($r.median - $s.median) as $d
            | "| \($name) | \($d) | \($d / 4 | round2) | \({stable: ($s.stable and $r.stable)} | note) |")' "$1"
}

(($# == 0)) || die "usage: scripts/checks/dirty-resync.sh"
exec 3>&2 </dev/null
trap interrupted HUP INT TERM PIPE
trap restore EXIT
for _ in 1 2 3; do
    one_run same
    one_run replaced
done
same_conditions
{
    printf '%s\n' "# Dirty-region resync, $day" "" \
        "Six runs of \`scripts/checks/dirty-resync.sh\` ($run). Volume: 16 GiB in 64 chunks, RF 2;" \
        "4 GiB written before $member went away, and 128 MiB (32768 blocks) while it was. A figure for any other size is an" \
        "extrapolation. The wall times are listed, not compared: they include the start of $member's data plane, and their" \
        "resolution is the polling's, 0.5 s and the time of one query, coarser than the digest work." "" \
        "The data plane's sources deployed in the VMs were those of commit \`$commit\`. The binaries were the ones on the VMs'" \
        "disks, the same in every run, with these SHA-256 hashes; that they were built from those sources was not checked:" ""
    while read -r line; do echo "- \`$line\`"; done <<<"$binaries"
    echo
    summarize "$logs/passed.jsonl"
    printf '%s\n' "" "The difference in bytes received is small by construction (discards and requests) and follows the volume's holes," \
        "not the data held. The digests' cost is the difference in bytes sent."
} >"$logs/summary.md"
cat "$logs/summary.md"
trap - EXIT
log "OK: six runs passed. To keep the results: docs/lab.md, \"Dirty-region resync\" (logs: $logs)"
