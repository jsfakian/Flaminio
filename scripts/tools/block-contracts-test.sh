#!/usr/bin/env bash
# Checks scripts/checks/block-contracts.sh and scripts/guest/block-contracts.sh offline: every row
# of the fixture table of docs/issues/84/kernel-check.md. The host script runs from a copy of the
# scripts whose lib.sh and lab.sh end in fakes that record every call; the guest script runs with
# fake sysfs, tracefs, proc and work trees, a sparse file as the device, and stubs on PATH. date
# +%s reads the case's clock, which sleep advances: nothing waits. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "block-contracts-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
for tool in python3 jq; do
    command -v "$tool" >/dev/null || {
        echo "block-contracts-test: needs $tool"
        exit 1
    }
done
set -uo pipefail
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
failed=0 n=0 what="" s=""
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

mkdir "$t/bin"
stub() {
    printf '#!/usr/bin/env bash\n%s\n' "$2" >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
stub date 'if [[ $* == +%s ]]; then cat "$STATE/now"; else exec /bin/date "$@"; fi'
stub sleep 'echo $(($(cat "$STATE/now") + $1)) >"$STATE/now"'

fresh() {
    n=$((n + 1)) what=$1 s=$t/case.$n
    mkdir "$s"
    echo 1000000 >"$s/now"
    : >"$s/calls"
}
# logged PATTERN / unlogged PATTERN: the case's calls have a line matching it, or none.
logged() { grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
unlogged() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
# No case may delete, detach, start or stop anything, or signal a process.
harmless() { unlogged '(^| )(delete|detach|up|down|kill|pkill|killall|systemctl (stop|start|restart|kill))( |$)'; }

# --- The host script ---

mkdir -p "$t/repo/scripts/checks" "$t/repo/dataplane"
cp "$scripts/checks/block-contracts.sh" "$t/repo/scripts/checks/"
cp "$scripts/lab.conf" "$t/repo/scripts/"
ln -s "$scripts/guest" "$t/repo/scripts/guest"
printf '[[package]]\nname = "libublk"\nversion = "9.8.7"\n\n[[package]]\nname = "z"\nversion = "1.0.0"\n' >"$t/repo/dataplane/Cargo.lock"
# Knobs, files of the case: volumes, tombstones, nodes.N (the Nth listing), nodes (the others),
# fail-CALL, create (its output) and create.rc, state.N (the Nth guest state), attach.rc, run (the
# guest run's output) and run.rc, docker.N (the Nth container snapshot), term-CALL (TERM to the
# script).
cat >"$t/fakes" <<'FAKES'
rec() { echo "$*" >>"$STATE/calls"; }
nth() { # NAME: how many times it was asked, this one included
    local c
    c=$(($(cat "$STATE/count.$1" 2>/dev/null || echo 0) + 1))
    echo "$c" >"$STATE/count.$1"
    echo "$c"
}
fake_term() { [[ ! -e $STATE/term-$1 ]] || kill -TERM $$; }
fake_guest() {
    local node=$1 script=${2##*/} c rc
    rec "$node $script $3 [${ENV_VARS:-}]${BENCH_HASH:+ BENCH_HASH}${FLAMINIO_IO:+ FLAMINIO_IO}${PHYS_SSH_TIMEOUT:+ PHYS_SSH_TIMEOUT}"
    case "$script $3" in
        "block-contracts.sh state")
            c=$(nth state)
            [[ -e $STATE/state.$c ]] || { echo none; return; }
            [[ -s $STATE/state.$c ]] || return 3
            # RUNID: the id this run created.
            sed "s/RUNID/$(sed -n 's/^metactl create \([^ ]*\) .*/\1/p' "$STATE/calls")/" "$STATE/state.$c"
            ;;
        "node.sh attach")
            fake_term attach
            rc=$(cat "$STATE/attach.rc" 2>/dev/null || echo 0)
            ((rc != 0)) || echo /dev/ublkb1
            return "$rc"
            ;;
        "block-contracts.sh run")
            cat "$STATE/run"
            return "$(cat "$STATE/run.rc" 2>/dev/null || echo 0)"
            ;;
    esac
}
run_on_vm() { fake_guest "$@"; }
run_on_phys() { fake_guest "$@"; }
phys_ssh() { [[ $2 == "test -x /opt/flaminio/bin/flaminio-meta" ]] && return "$(cat "$STATE/no-client" 2>/dev/null || echo 0)"; }
phys_snapshot() {
    local c
    c=$(nth docker)
    rec "docker-snapshot $1"
    if [[ -e $STATE/docker.$c ]]; then cat "$STATE/docker.$c"; else echo "/gymreel-web 1 running t0 0"; fi
}
FAKES
cat "$scripts/lib.sh" "$t/fakes" >"$t/repo/scripts/lib.sh"
cat >"$t/repo/scripts/lab.sh" <<'LAB'
metactl() {
    shift 2
    rec "metactl $* [${AS:-admin}]"
    local c
    fake_term "$1"
    [[ ! -e $STATE/fail-$1 ]] || return 1
    case $1 in
        volumes | tombstones) cat "$STATE/$1" ;;
        nodes)
            c=$(nth nodes)
            if [[ -e $STATE/nodes.$c ]]; then cat "$STATE/nodes.$c"; else cat "$STATE/nodes"; fi
            ;;
        create)
            if [[ -e $STATE/create ]]; then cat "$STATE/create" >&2; else printf '{\n  "volume": {\n    "id": "%s"\n  }\n}\n' "$2"; fi
            return "$(cat "$STATE/create.rc" 2>/dev/null || echo 0)"
            ;;
        attach) echo '{"token": "SECRET"}' ;;
    esac
}
LAB
guest_line() { # REASON
    printf '{"reason": "%s", "kernel": "7.0", "virt": "none", "faults": "none", "mode": "copy", "queues": 2, "advertised": {"fua": "0"}, "issued": {"writes": 2058, "flush_or_fua": 0, "discards": 0, "lost": 0}, "discard_ioctl": "EOPNOTSUPP", "readback": "equal", "backing": {"device": "/dev/vdb", "write_cache": "write back", "flush_or_fua": 1}}\n' "$1"
}
all_nodes='{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true},{"id":"rhythm","alive":true},{"id":"rhythm-backup","alive":true}]}'
new_host() {
    fresh "host: $1"
    echo '{}' >"$s/volumes"
    echo '{}' >"$s/tombstones"
    echo "$all_nodes" >"$s/nodes"
    guest_line "" >"$s/run"
}
# host [VAR=value...] [-- ARGS...]: runs the check; out, err, rc, and the run's id in run.
host() {
    local env=()
    while (($#)) && [[ $1 != -- ]]; do env+=("$1") && shift; done
    (($# == 0)) || shift
    rc=0
    env -u NODE -u CONFIRM PATH="$t/bin:$PATH" STATE="$s" LOCAL_STATE_DIR="$s/lab" CONFIRM=yes "${env[@]}" \
        "$t/repo/scripts/checks/block-contracts.sh" "$@" >"$s/out" 2>"$s/err" || rc=$?
    out=$(<"$s/out") err=$(<"$s/err")
    run=$(jq -r .run <<<"$out" 2>/dev/null)
    [[ $run =~ ^bc-1000000-[0-9a-f]{8}$ ]] || fail "no run id in '$out' ($err)"
    cmp -s "$s/out" "$s/lab/block-contracts/$run.json" || fail "the result's file differs"
    [[ $out != *SECRET* && $err != *SECRET* ]] || fail "it printed the token"
    harmless
}
# gives EXIT RESULT REASON FOUND RESTORE(yes|no)
gives() {
    local want restore=""
    [[ $5 == no ]] || restore="VOL=$run make vol-delete"
    want=$(jq -nc --arg a "$2" --arg b "$3" --arg c "$4" --arg d "$restore" '[$a, $b, $c, $d]')
    [[ $rc == "$1" && $(jq -c '[.result, .reason, .found, .restore]' <<<"$out") == "$want" ]] ||
        fail "exit $rc, $out; want exit $1, $want ($err)"
    if [[ $5 == yes ]]; then
        grep -qxF "restore: $restore" "$s/err" || fail "no restore line"
    else
        ! grep -q "^restore: VOL=$run " "$s/err" || fail "a restore line"
    fi
}
# by_hand [wait]: the by-hand text, in its order.
by_hand() {
    local lines line last=0 at texts=("sudo grep -lsaz '^RUN=bc-' /proc/[0-9]*/environ" "pgrep -f /dev/ublkb"
        "sudo rmdir /sys/kernel/tracing/instances/flaminio-bc" "sudo rm -r /run/flaminio-bc")
    lines=$(<"$s/err")
    [[ ${1:-} != wait ]] || texts=("wait until /run/flaminio-bc is gone" "${texts[@]}")
    for line in "${texts[@]}"; do
        at=$(grep -nF -- "$line" <<<"$lines" | head -1 | cut -d: -f1)
        ((${at:-0} > last)) || fail "'$line' is not printed after line $last"
        last=${at:-$last}
    done
    ! grep -E 'wait until.*[0-9]+ ?s' <<<"$lines" || fail "a number of seconds"
}

new_host "all good"
host
gives 0 pass "" "" yes
[[ $(jq -r '[.schema, .node, .libublk, .kernel, .issued.writes, .backing.device] | join(" ")' <<<"$out") == "1 fl-a 9.8.7 7.0 2058 /dev/vdb" ]] ||
    fail "the result is $out"
[[ $err != *"by hand"* ]] || fail "by-hand text after a pass"
calls_of() { sed "s/bc-1000000-[0-9a-f]*/RUN/g" "$s/calls"; }
good=$(calls_of)
want="metactl volumes [admin]
metactl tombstones [admin]
metactl nodes [admin]
fl-a block-contracts.sh state []
metactl create RUN 1G 2 1 256M fl-a [admin]
metactl attach RUN fl-a [admin]
fl-a node.sh attach [VOLUME=RUN NODE=fl-a META=10.77.0.1:7400 ]
fl-a block-contracts.sh run [RUN=RUN ]"
[[ $good == "$want" ]] || fail "the calls are: $good"
new_host "the caller's environment"
host FORMAT=1 ZERO_COPY=1 QUEUES=4 NO_VERIFY=1 AS=io ENV_VARS=FORMAT=1 FLAMINIO_IO=/x BENCH_HASH=x PHYS_SSH_TIMEOUT=1 VOLUME=x RUN=x
gives 0 pass "" "" yes
[[ $(calls_of) == "$good" ]] || fail "the calls changed: $(calls_of)"
new_host "NODE=b"
host NODE=b
gives 0 pass "" "" yes
logged '^fl-b node\.sh attach '

# A physical node: PHYS_NODE=1 for node.sh, and each step that changes something between two
# snapshots of its containers.
new_host "a physical node"
host NODE=rhythm-backup
gives 0 pass "" "" yes
[[ $(sed -n '/ attach /,$p' "$s/calls" | sed "s/$run/RUN/g") == "metactl attach RUN rhythm-backup [admin]
docker-snapshot rhythm-backup
rhythm-backup node.sh attach [VOLUME=RUN NODE=rhythm-backup META=10.77.0.1:7400 PHYS_NODE=1 ]
docker-snapshot rhythm-backup
docker-snapshot rhythm-backup
rhythm-backup block-contracts.sh run [RUN=RUN ]
docker-snapshot rhythm-backup" ]] || fail "the calls are: $(<"$s/calls")"
new_host "a physical node, a container down before the attach"
echo "/gymreel-web 1 exited t0 0" >"$s/docker.1"
host NODE=rhythm-backup
gives 1 fail guard "" yes
unlogged 'node\.sh attach|block-contracts\.sh run'
new_host "a physical node, a container restarted by the attach"
echo "/gymreel-web 1 running t1 1" >"$s/docker.2"
host NODE=rhythm-backup
gives 1 fail guard "" yes
unlogged 'block-contracts\.sh run'
new_host "a physical node, a container restarted during the run"
echo "/gymreel-web 1 running t1 1" >"$s/docker.4"
host NODE=rhythm-backup
gives 1 fail guard "" yes
new_host "a physical node without the metadata client"
echo 1 >"$s/no-client"
host NODE=rhythm
gives 2 refused no-meta-client "" no
unlogged 'metactl create'
new_host "a physical node that no longer answers"
echo 255 >"$s/no-client"
host NODE=rhythm
gives 2 refused nodes-not-alive "" no
unlogged 'metactl create'
new_host "a physical node refuses the attach"
echo 1 >"$s/attach.rc"
host NODE=rhythm
gives 3 unsupported node-refused "" yes
unlogged 'block-contracts\.sh run'

new_host "no CONFIRM"
host CONFIRM=
gives 2 refused confirm "" no
unlogged .
new_host "an argument"
host -- x
gives 2 refused arguments "" no
unlogged .
for node in fl-w c all 'a b' '$(id)' ../x; do
    new_host "NODE=$node"
    host NODE="$node"
    gives 2 refused node "" no
    unlogged .
done
for call in volumes tombstones nodes; do
    new_host "metactl $call fails"
    touch "$s/fail-$call"
    host
    gives 2 refused metadata "" no
    unlogged create
    new_host "metactl $call answers no JSON"
    echo oops >"$s/$call"
    host
    gives 2 refused metadata "" no
    unlogged create
done
new_host "a leftover volume"
echo '{"ids":["a","bc-1-0123abcd"]}' >"$s/volumes"
host
gives 2 refused leftover bc-1-0123abcd no
unlogged create
grep -qxF "restore: VOL=bc-1-0123abcd make vol-delete" "$s/err" || fail "no command for the leftover"
new_host "a leftover tombstone"
echo '{"tombstones":[{"volume":"bc-1-0123abcd"}]}' >"$s/tombstones"
host
gives 2 refused leftover bc-1-0123abcd no
unlogged create
new_host "other volumes"
echo '{"ids":["wbench","bc-x"]}' >"$s/volumes"
host
gives 0 pass "" "" yes
new_host "a node alive at the third listing"
echo '{"nodes":[{"id":"fl-a"},{"id":"fl-b","alive":true},{"id":"rhythm","alive":true}]}' | tee "$s/nodes.1" >"$s/nodes.2"
host
gives 0 pass "" "" yes
[[ $(cat "$s/now") == 1000004 ]] || fail "it waited $(($(cat "$s/now") - 1000000)) s"
never() {
    new_host "$1"
    echo "$2" >"$s/nodes"
    host
    gives 2 refused nodes-not-alive "" no
    unlogged create
    [[ $(cat "$s/now") == 1000060 ]] || fail "it waited $(($(cat "$s/now") - 1000000)) s"
}
never "NODE never alive" '{"nodes":[{"id":"fl-a"},{"id":"fl-b","alive":true},{"id":"rhythm","alive":true}]}'
never "NODE alone alive" '{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b"}]}'
never "the other node draining" '{"nodes":[{"id":"fl-a","alive":true},{"id":"fl-b","alive":true,"draining":true}]}'

before() { # STATE-ANSWER REASON FOUND
    new_host "state '$1' before the run"
    printf '%s' "$1" >"$s/state.1"
    host
    gives 2 refused "$2" "$3" no
    unlogged create
}
before leftover leftover ""
by_hand
before vol1 attached vol1
before invalid attached ""
before "" nodes-not-alive ""
before 'x;id' attached ""

created() { # WHAT OUTPUT RC RESTORE
    new_host "create: $1"
    printf '%s\n' "$2" >"$s/create"
    echo "$3" >"$s/create.rc"
    host
    gives 1 fail setup "" "$4"
    unlogged attach
}
created AlreadyExists "flaminio-meta: rpc error: code = AlreadyExists desc = x" 1 no
created "another error" "flaminio-meta: rpc error: code = Unavailable desc = x" 1 yes
created nothing "" 0 yes
new_host "metactl attach fails"
touch "$s/fail-attach"
host
gives 1 fail setup "" yes
unlogged 'node\.sh attach'

new_host "node.sh attach fails, state none"
echo 1 >"$s/attach.rc"
host
gives 3 unsupported node-refused "" yes
unlogged 'block-contracts\.sh run'
for answer in other invalid leftover ""; do
    new_host "node.sh attach fails, state '$answer'"
    echo 1 >"$s/attach.rc"
    printf '%s' "$answer" >"$s/state.2"
    host
    found=""
    [[ $answer != other ]] || found=other
    gives 1 fail guard "$found" yes
    unlogged 'block-contracts\.sh run'
    [[ $answer != leftover ]] || by_hand
done
new_host "node.sh attach fails, state the run's id"
echo 1 >"$s/attach.rc"
echo RUNID >"$s/state.2"
host
gives 1 fail guard "" yes
unlogged 'block-contracts\.sh run'

interrupted() { # WHAT OUTPUT RC
    new_host "the guest run $1"
    printf '%s' "$2" >"$s/run"
    echo "$3" >"$s/run.rc"
    host
    gives 1 fail interrupted "" yes
    by_hand wait
}
interrupted "prints no JSON line" "" 1
interrupted "prints no JSON line, exit 0" "" 0
interrupted "exits 255" "$(guest_line "")" 255
interrupted "exits 2" "$(guest_line guard)" 2
interrupted "exits 0 with a reason" "$(guest_line readback)" 0
interrupted "exits 1 without a reason" "$(guest_line "")" 1
interrupted "prints two lines" "$(guest_line "")$(guest_line "")" 0
new_host "the guest run fails"
guest_line readback >"$s/run"
echo 1 >"$s/run.rc"
host
gives 1 fail readback "" yes
new_host "the guest run is unsupported"
guest_line no-block-trace >"$s/run"
echo 3 >"$s/run.rc"
host
gives 3 unsupported no-block-trace "" yes
new_host "TERM after the create"
touch "$s/term-create"
host
gives 1 fail interrupted "" yes
[[ $(tail -1 "$s/calls") == "metactl create "* ]] || fail "a call after TERM: $(tail -1 "$s/calls")"

# --- The guest script ---

# sudo runs its command, and answers for the control socket and test -b; the device's path is the
# case's file everywhere else.
stub sudo 'echo "sudo $*" >>"$STATE/calls"
case "$1 ${2:-}" in
    "python3 -I")
        [[ ! -e $STATE/no-socket ]] || exit 1
        k=${5%% *}
        [[ ! -e $STATE/$k-late || $(cat "$STATE/step") -lt $(cat "$STATE/late-from") ]] || k=$k-late
        cat "$STATE/$k"
        exit
        ;;
    "test -L") [[ $3 != /dev/ublkb1 || -e $STATE/link ]]; exit ;;
    "stat -c") cat "$STATE/node"; exit ;;
    "test -b") [[ $3 == /dev/ublkb1 && -e $STATE/device && ! -e $STATE/not-block ]]; exit ;;
esac
exec "$@"'
stub timeout '[[ $1 == -k && $2 == 10 && $3 == 60 ]] || exit 125
shift 3
[[ ! -e $STATE/stuck || $* != *"$(cat "$STATE/stuck")"* ]] || exit 137
exec "$@"'
# The reader, on the case's file and without O_DIRECT.
stub python3 'if [[ ${4:-} == /dev/ublkb1 ]]; then
    code=${3/ | os.O_DIRECT/}
    [[ $code != "$3" ]] || exit 1
    exec /usr/bin/python3 -I -c "$code" "$STATE/device" "${@:5}"
fi
exec /usr/bin/python3 "$@"'
stub taskset 'shift 2; exec "$@"'
stub systemctl '[[ $* == "show -p MainPID --value flaminio-node" ]] && echo 4242'
stub systemd-detect-virt 'echo none; exit 1'
stub findmnt 'cat "$STATE/mounts" 2>/dev/null || exit 1'
stub blockdev 'cat "$STATE/size"'
stub blkdiscard 'echo 6 >"$STATE/step"; cat "$STATE/discard" >&2; exit "$(cat "$STATE/discard.rc")"'
# readlink: the store's device resolves to the case's kernel name.
stub readlink 'if [[ $2 == /dev/store ]]; then echo "/dev/$(cat "$STATE/store")"; else exec /usr/bin/readlink "$@"; fi'
stub mkdir '/bin/mkdir "$@" || exit
[[ ${!#} != */instances/flaminio-bc ]] || cp -r "$STATE/instance/." "${!#}/"'
# A tracefs instance goes with its files.
stub rmdir 'if [[ $1 == */instances/flaminio-bc ]]; then rm -r "$1"; else exec /bin/rmdir "$@"; fi'
# dd: the device is a file, never truncated, without O_DIRECT and O_DSYNC. A write to it adds its
# requests to the trace, and one flush at the disk; it counts the steps that write.
stub dd 'args=() write=0 count=0 seek=0
for a; do
    case $a in
        if=/dev/ublkb1) a=if=$STATE/device ;;
        of=/dev/ublkb1) a=of=$STATE/device write=1 ;;
        count=*) count=${a#*=} ;;
        seek=*) seek=${a#*=} ;;
        iflag=*) a=${a/direct,/} ;;
        oflag=*) a=${a/direct,/} a=${a/dsync,/} ;;
        conv=*) a=$a,notrunc ;;
    esac
    args+=("$a")
done
if ((write)); then
    case $seek in 0) echo 3 ;; 268173312) echo 4 ;; *) echo 5 ;; esac >"$STATE/step"
    [[ ! -e $STATE/gone-at-$seek ]] || rm "$STATE/device"
    [[ ! -e $STATE/late-by-$seek ]] || echo $(($(cat "$STATE/now") + 300)) >"$STATE/now"
    [[ ! -e $STATE/term-at-$seek ]] || kill -TERM "$(cat "$STATE/pid")"
fi
/bin/dd "${args[@]}" || exit
if ((write)); then
    [[ ! -e $STATE/one-less || $seek != 0 ]] || count=$((count - 1))
    awk -v n="$count" "BEGIN { for (i = 0; i < n; i++) print \"  dd-1 [000] ..... 1.0: block_rq_issue: 259,1 WS 4096 () 0 + 8 none,0,0 [dd]\" }" >>"$TRACEFS_ROOT/instances/flaminio-bc/trace"
    [[ -e $STATE/no-flush ]] || echo "  io-2 [001] ..... 1.0: block_bio_queue: $(cat "$STATE/disk") FF 0 + 0 [io]" >>"$TRACEFS_ROOT/instances/flaminio-bc/trace"
    [[ ! -e $STATE/corrupt-$seek ]] || printf x | /bin/dd of="$STATE/device" bs=1 seek="$seek" conv=notrunc status=none
fi'

R=bc-1-0123abcd
block() { # NAME DEV [WRITE_CACHE]
    mkdir -p "$s/sys/block/$1/queue" "$s/sys/block/$1/slaves" "$s/sys/block/$1/holders" "$s/sys/class/block"
    echo "$2" >"$s/sys/block/$1/dev"
    echo "${3:-write back}" >"$s/sys/block/$1/queue/write_cache"
    ln -s "../../block/$1" "$s/sys/class/block/$1"
}
new_guest() {
    fresh "guest: $1"
    mkdir -p "$s/run" "$s/home" "$s/proc/4242" "$s/trace/instances" "$s/trace/events/block/block_rq_issue" "$s/trace/events/block/block_bio_queue" \
        "$s/instance/events/block/block_rq_issue" "$s/instance/events/block/block_bio_queue" "$s/instance/per_cpu/cpu0" "$s/instance/per_cpu/cpu1"
    printf '# tracer: nop\n' >"$s/instance/trace"
    for f in cpu0 cpu1; do printf 'entries: 9\noverrun: 0\ncommit overrun: 0\ndropped events: 0\n' >"$s/instance/per_cpu/$f/stats"; done
    block vdb 253:16
    block ublkb1 259:1 "write through"
    q=$s/sys/block/ublkb1/queue
    echo 4096 | tee "$q/logical_block_size" "$q/physical_block_size" >"$q/minimum_io_size"
    echo 65536 >"$q/optimal_io_size"
    echo 0 | tee "$q/fua" "$q/discard_max_bytes" >"$q/write_zeroes_max_bytes"
    mkdir -p "$s/sys/block/ublkb1/mq/0" "$s/sys/block/ublkb1/mq/1"
    echo "0, 1, 2, 3" >"$s/sys/block/ublkb1/mq/0/cpu_list"
    echo "4, 5, 6, 7" >"$s/sys/block/ublkb1/mq/1/cpu_list"
    printf '%s\0' flaminio-io node --device /dev/store --node fl-a --queues 2 >"$s/proc/4242/cmdline"
    echo vdb >"$s/store"
    echo 253,16 >"$s/disk"
    echo "103 1" >"$s/node"
    echo "ok $R running /dev/ublkb1 259:1 77 3" >"$s/status"
    echo "ok limit 8 $R running" >"$s/list"
    echo 1073741824 >"$s/size"
    truncate -s 1G "$s/device"
    echo "blkdiscard: /dev/ublkb1: BLKDISCARD ioctl failed: Operation not supported" >"$s/discard"
    echo 1 >"$s/discard.rc"
    echo 0 >"$s/step"
}
guest() { # ACTION [RUN]
    rc=0
    cat "$scripts/guest/common.sh" "$scripts/guest/block-contracts.sh" >"$t/script"
    # shellcheck disable=SC2016
    out=$(env PATH="$t/bin:$PATH" HOME="$s/home" STATE="$s" FLAMINIO_SCRIPT_TEST=1 SYSFS_ROOT="$s/sys" TRACEFS_ROOT="$s/trace" \
        PROC_ROOT="$s/proc" WORK_ROOT="$s/run" RUN="${2-$R}" \
        bash -c 'echo $$ >"$STATE/pid"; exec bash "$@"' _ "$t/script" "$1" 2>"$s/err") || rc=$?
    err=$(<"$s/err")
    harmless
}
# ends EXIT REASON [kept]: the run's end; its directory and trace instance are gone, or kept.
ends() {
    [[ $rc == "$1" && $(jq -r .reason <<<"$out" 2>/dev/null) == "$2" && $(wc -l <<<"$out") == 1 ]] ||
        fail "exit $rc, '$out'; want exit $1, reason '$2' ($(tail -2 <<<"$err"))"
    [[ ${3:-} == kept ]] || gone
}
gone() { [[ ! -e $s/run/flaminio-bc && ! -e $s/trace/instances/flaminio-bc ]] || fail "its directory or trace instance is left"; }
# wrote N: the number of commands that wrote the device.
wrote() {
    local c
    c=$(grep -c '^sudo timeout .* of=/dev/ublkb1 ' "$s/calls")
    [[ $c == "$1" ]] || fail "$c writes to the device, not $1"
}

new_guest "all good"
guest run
ends 0 ""
wrote 4
want='{"reason":"","kernel":"K","virt":"none","faults":"none","mode":"copy","queues":2,"advertised":{"logical_block_size":"4096","physical_block_size":"4096","minimum_io_size":"4096","optimal_io_size":"65536","write_cache":"write through","fua":"0","discard_max_bytes":"0","write_zeroes_max_bytes":"0","mq":"2"},"issued":{"writes":2058,"flush_or_fua":0,"discards":0,"lost":0},"discard_ioctl":"EOPNOTSUPP","readback":"equal","backing":{"device":"/dev/store","write_cache":"write back","flush_or_fua":4}}'
[[ $(jq -c '.kernel = "K"' <<<"$out") == "$want" ]] || fail "the result is $out"
[[ $(grep -c '^sudo tee' "$s/calls") == 6 ]] || fail "the trace was not set, started and stopped"
logged "^sudo timeout -k 10 60 dd .* of=/dev/ublkb1 bs=1M count=8 .* seek=0 .* oflag=direct,seek_bytes conv=nocreat,fsync "
logged "^sudo timeout -k 10 60 dd .* bs=512K count=2 .* seek=268173312 .* oflag=direct,dsync,seek_bytes conv=nocreat "
logged "^sudo timeout -k 10 60 taskset -c 0 dd .* bs=4K count=1024 .* seek=536870912 .* oflag=direct,dsync,seek_bytes conv=nocreat "
logged "^sudo timeout -k 10 60 taskset -c 4 dd .* bs=4K count=1024 .* seek=805306368 .* oflag=direct,dsync,seek_bytes conv=nocreat "
logged "^sudo timeout -k 10 60 env LC_ALL=C blkdiscard -o 0 -l 1M /dev/ublkb1$"
unlogged '^sudo (dd|taskset|blkdiscard|blockdev|env) .*/dev/ublkb1'
! grep -nE '(^|[^a-z-])(kill|pkill|killall)( |$)' "$scripts/guest/block-contracts.sh" "$scripts/checks/block-contracts.sh" ||
    fail "a script signals a process"

new_guest "the filter, zero copy, one queue"
printf '%s\0' flaminio-io node --device /dev/store --zero-copy >"$s/proc/4242/cmdline"
rm -r "$s/sys/block/ublkb1/mq/1"
stub tee 'cat >"$1"; [[ $1 != */filter ]] || echo "${1%/filter}: $(cat "$1")" >>"$STATE/filter"'
guest run
rm "$t/bin/tee"
ends 0 ""
[[ $(jq -r '"\(.mode) \(.queues)"' <<<"$out") == "zero-copy 1" ]] || fail "the cell is $out"
[[ $(sed 's|.*/||' "$s/filter") == "block_rq_issue: dev == $(((259 << 20) | 1))"$'\n'"block_bio_queue: dev == $(((253 << 20) | 16))" ]] ||
    fail "the filters are $(cat "$s/filter")"
new_guest "the store on a logical volume"
block dm-0 252:0
echo dm-0 >"$s/store"
echo 252,0 >"$s/disk"
guest run
ends 0 ""
[[ $(jq -r '.backing | "\(.device) \(.flush_or_fua)"' <<<"$out") == "/dev/store 4" ]] || fail "the backing is $out"
new_guest "only a disk under the store's logical volume is flushed"
block dm-0 252:0
block sda 8:0
ln -s ../../sda "$s/sys/block/dm-0/slaves/sda"
echo dm-0 >"$s/store"
echo 8,0 >"$s/disk"
guest run
ends 1 backing-not-flushed
new_guest "the store on a partition"
block sda1 8:1
touch "$s/sys/block/sda1/partition"
echo sda1 >"$s/store"
guest run
ends 1 guard
[[ $err == *"is a partition"* ]] || fail "refused for another reason: $err"
wrote 0
new_guest "the store on a loop device"
block loop7 7:7
echo loop7 >"$s/store"
echo 7,7 >"$s/disk"
guest run
ends 0 ""

for bad in ../x bc-1-zz 'bc-1-0123abcd x' '' $'bc-1-0123abcd\n'; do
    new_guest "RUN='$bad'"
    guest run "$bad"
    [[ $rc == 2 && -z $out ]] || fail "exit $rc, '$out'"
    unlogged .
    gone
done
says() { # ANSWER EXIT
    guest state
    [[ $rc == "$2" && $out == "$1" ]] || fail "exit $rc, '$out'; want exit $2, '$1'"
    unlogged '(mkdir|rm|rmdir|tee|dd) '
}
new_guest "state, the work directory present"
mkdir "$s/run/flaminio-bc"
says leftover 0
[[ -d $s/run/flaminio-bc ]] || fail "it removed the directory"
new_guest "state, the trace instance present"
mkdir "$s/trace/instances/flaminio-bc"
says leftover 0
[[ -d $s/trace/instances/flaminio-bc ]] || fail "it removed the trace instance"
listing() { # WANT LIST-ANSWER
    new_guest "state for '$2'"
    echo "$2" >"$s/list"
    says "$1" "${3:-0}"
}
listing none "ok limit 8"
listing vol1 "ok limit 8 vol1 running"
listing vol1 "ok limit 8 vol1 starting"
listing "$R" "ok limit 8 $R running"
listing vol1 "ok limit 8 $R running vol1 stopping"
listing vol1 "ok limit 8 vol1 stopping $R running"
listing invalid "error: x"
listing invalid "ok none"
listing invalid "ok limit 8 vol1"
listing invalid "ok limit 8 ../x running"
listing invalid "ok limit 8 none running"
listing "" "" 3
new_guest "state, the socket does not answer"
touch "$s/no-socket"
says "" 3

new_guest "run, the directory and the trace instance present"
mkdir "$s/run/flaminio-bc" "$s/trace/instances/flaminio-bc"
guest run
ends 1 guard kept
wrote 0
[[ -d $s/run/flaminio-bc && -d $s/trace/instances/flaminio-bc ]] || fail "it removed another run's"
new_guest "run, the directory present"
mkdir "$s/run/flaminio-bc"
guest run
ends 1 guard kept
wrote 0
[[ -d $s/run/flaminio-bc ]] || fail "it removed another run's directory"
new_guest "run, the trace instance present"
mkdir "$s/trace/instances/flaminio-bc"
guest run
ends 1 guard kept
wrote 0
[[ -d $s/trace/instances/flaminio-bc && ! -e $s/run/flaminio-bc ]] || fail "it removed another run's trace instance, or kept its directory"

guarded() { # WHAT WRITES [COMMAND]: guard, after that many writes
    new_guest "$1"
    eval "${3:-:}"
    guest run
    ends 1 guard
    wrote "$2"
}
guarded "status names another volume" 0 'echo "ok other running /dev/ublkb1 259:1 77 3" >"$s/status"'
guarded "status: none" 0 'echo "ok none" >"$s/status"'
guarded "status: starting" 0 'echo "ok $R starting" >"$s/status"'
guarded "a path outside /dev/ublkb<n>" 0 'echo "ok $R running /dev/vdb 259:1 77 3" >"$s/status"'
guarded "a path with more behind it" 0 'echo "ok $R running /dev/ublkb1/../vdb 259:1 77 3" >"$s/status"'
guarded "another volume attached too" 0 'echo "ok limit 8 $R running vol1 running" >"$s/list"'
guarded "a path that is no block device" 0 'touch "$s/not-block"'
guarded "another device number" 0 'echo 259:2 >"$s/sys/block/ublkb1/dev"'
guarded "another number on the device node alone" 0 'echo "103 2" >"$s/node"'
guarded "a link at the device's path" 0 'touch "$s/link"'
guarded "a wrong size" 0 'echo 1073741823 >"$s/size"'
guarded "a mount" 0 'echo /mnt >"$s/mounts"'
guarded "a holder" 0 'mkdir "$s/sys/block/ublkb1/holders/dm-3"'
poke() { printf x | /bin/dd of="$s/device" bs=1 seek="$1" conv=notrunc status=none; }
guarded "data in step 3's range" 0 'poke 8388607'
guarded "data in step 4's range" 1 'poke 268173312'
guarded "data in step 5's first range" 2 'poke 536870912'
guarded "data in step 5's second range" 2 'poke 809500671'
late() { # FILE FROM-STEP ANSWER: the answer changes once that step has written
    echo "$3" >"$s/$1-late"
    echo "$2" >"$s/late-from"
}
guarded "another volume attached from step 4 on" 1 'late list 3 "ok limit 8 $R running vol1 starting"'
guarded "another lifetime from step 5 on" 2 'late status 4 "ok $R running /dev/ublkb1 259:1 78 1"'
guarded "status names another volume from step 6 on" 4 'late status 5 "ok other running /dev/ublkb1 259:1 77 3"'
unlogged ' blkdiscard '
guarded "the device is gone when step 4 writes" 2 'touch "$s/gone-at-268173312"'
[[ ! -e $s/device ]] || fail "it created a file at the device's path"
guarded "a command ignores TERM" 1 'echo "count=8 " >"$s/stuck"'
logged '^sudo timeout -k 10 60 dd .* count=8 '
guarded "300 s before step 4" 1 'touch "$s/late-by-0"'
guarded "blkdiscard fails otherwise" 4 'echo "blkdiscard: /dev/ublkb1: BLKDISCARD ioctl failed: Input/output error" >"$s/discard"'
[[ $(jq -r .discard_ioctl <<<"$out") == "Input/output error" ]] || fail "the ioctl is $out"

new_guest "TERM during step 5"
touch "$s/term-at-536870912"
guest run
[[ $rc == 1 && -z $out ]] || fail "exit $rc, '$out'"
wrote 3
unlogged ' blkdiscard '
gone

verdict() { # REASON WHAT COMMAND
    new_guest "$2"
    eval "$3"
    guest run
    ends 1 "$1"
}
issue() { echo "  x-1 [000] ..... 1.0: block_rq_issue: $1 0 () 0 + 0 none,0,0 [x]" >>"$s/instance/trace"; }
verdict advertisement "write back" 'echo "write back" >"$q/write_cache"'
verdict advertisement "fua 1" 'echo 1 >"$q/fua"'
verdict advertisement "a discard limit" 'echo 4096 >"$q/discard_max_bytes"'
verdict advertisement "a write-zeroes limit" 'echo 4096 >"$q/write_zeroes_max_bytes"'
verdict advertisement "512-byte blocks" 'echo 512 >"$q/logical_block_size"'
verdict advertisement "three queues" 'cp -r "$s/sys/block/ublkb1/mq/1" "$s/sys/block/ublkb1/mq/2"'
for rwbs in FF FWS WFS; do verdict flush-or-fua-issued "$rwbs issued" 'issue "259,1 $rwbs"'; done
verdict discard-issued "DS issued" 'issue "259,1 DS"'
verdict discard-accepted "blkdiscard succeeds" 'echo 0 >"$s/discard.rc"'
verdict readback "a block reads back otherwise" 'touch "$s/corrupt-805306368"'
[[ $(jq -r .readback <<<"$out") == differs ]] || fail "the read back is $out"
verdict trace-incomplete "2057 writes" 'touch "$s/one-less"'
[[ $(jq -r .issued.writes <<<"$out") == 2057 ]] || fail "the writes are $out"
verdict trace-incomplete "an overrun" 'echo "overrun: 1" >"$s/instance/per_cpu/cpu1/stats"'
verdict trace-incomplete "a commit overrun" 'echo "commit overrun: 1" >>"$s/instance/per_cpu/cpu1/stats"'
verdict trace-incomplete "a dropped event" 'printf "overrun: 0\ndropped events: 1\n" >"$s/instance/per_cpu/cpu0/stats"'
verdict guard "a queue without a CPU" 'echo >"$s/sys/block/ublkb1/mq/1/cpu_list"'
verdict guard "no trace statistics" 'rm -r "$s/instance/per_cpu"; mkdir "$s/instance/per_cpu"'
verdict backing-not-flushed "no flush on a write back disk" 'touch "$s/no-flush"'
new_guest "no flush on a write through disk"
touch "$s/no-flush"
echo "write through" >"$s/sys/block/vdb/queue/write_cache"
guest run
ends 0 ""
for event in block_rq_issue block_bio_queue; do
    new_guest "no $event event"
    rm -r "$s/trace/events/block/$event"
    guest run
    ends 3 no-block-trace
    wrote 0
done

((failed == 0)) || exit 1
echo "block-contracts: $n cases ok"
