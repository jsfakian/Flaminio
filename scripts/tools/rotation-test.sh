#!/usr/bin/env bash
# Checks scripts/checks/rotation.sh offline: what it refuses before it changes anything, its steps, and
# what it restores when one fails. It runs from a copy of the scripts whose lab.sh is a fake that
# records every call, on a clock that sleeping moves. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "rotation-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
command -v jq >/dev/null || {
    echo "rotation-test: needs jq"
    exit 1
}
set -uo pipefail
t=$(mktemp -d)
trap 'touch "$t"/case.*/over 2>/dev/null; rm -rf "${t:?}"' EXIT
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# Undoes an ignored SIGPIPE, as CI may have it. GNU env only: elsewhere the tests take it as it is.
unpipe=()
! env --default-signal=PIPE true 2>/dev/null || unpipe=(--default-signal=PIPE)
failed=0 n=0 what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

mkdir -p "$t/repo/scripts/checks" "$t/bin"
cp "$scripts/checks/rotation.sh" "$t/repo/scripts/checks/"
cp "$scripts/lab.conf" "$scripts/lib.sh" "$t/repo/scripts/"
# The fakes keep, of the pair FILE of a VM, in pairs/VM.FILE: a line "SERIAL LIFE" for each issue. A
# process has picked up all of them, or, with deaf/VM.FILE, the first ones that file counts (until it
# restarts, which removes it). started/VM.UNIT counts a unit's starts. now is the clock.
# Knobs, files of the case:
#   volume, demo-on, old-meta, old-driver, namespace   what it finds before it starts
#   fails-EVENT     node-fault, partition, csi or meta-smoke fails
#   deaf-at-first   fl-b's node picks nothing up, from the start
#   deaf-later      fl-w's metadata service does not, once lives are short
#   restarts-in     HOUR: fl-b's metadata service restarts in that hour, after its event
#   pod-fails-in    HOUR: the pod's container restarts then
#   loop-ends       the renewal ends by itself
#   seldom          it renews three times only; every process logs each pick-up five times
#   listener        "SERIAL LIFE": fl-a's etcd always shows this certificate to its peers
#   listener-once   the same, the first time only
#   meta-smoke-dies meta-smoke ends with etcd stopped on fl-w and fl-b, and fl-b's metadata service given up
#   csi-dies        csi-test ends without deleting its namespace
#   slow-meta       N: once the check has failed, the metadata service answers after N tries; before, no node starts
#   clock           what a VM says that its time is
#   pending         a pod of the failover controller is on no Node yet
#   hostile-name, hostile-node   what Kubernetes says of the controller's pod
#   no-expiry, no-refusal, meta-answers   fl-c's node never expires, its new sessions are not refused,
#                   the metadata service answers its expired pair; meta-down: it does not answer at all
#   fails-renew-c   the one renewal of fl-c fails; restarts-c: and its node restarted
#   fails-issue     VM: no pair can be issued there by hand once the check has failed
#   stays           fl-c deletes no copy
#   int=PATTERN     a Ctrl-C (SIGINT, to the check itself) arrives during the first such call, which
#                   does not fail: only the signal can end the check
#   int-again=PATTERN  another, during the first such call of the restore
#   piped           the check's output goes to a process that the first Ctrl-C ends too
#   full                from that Ctrl-C on, restore.log cannot be written
cat >"$t/repo/scripts/lab.sh" <<'LAB'
#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
# The check sources this: $$ is then the check's own pid.
[[ $1 != help ]] || echo $$ >"$STATE/pid"
interrupt() { kill -INT "$(<"$STATE/pid")" || touch "$STATE/unsent"; }
# The end of what reads the check's output. Not by PIPE, which some callers (CI) have all ignore.
lose_output() {
    kill -KILL "$(<"$STATE/reader")"
    # Until its end of the pipe is closed.
    for _ in {1..500}; do kill -0 "$(<"$STATE/reader")" 2>/dev/null || return 0; command sleep 0.01; done
    touch "$STATE/unsent"
}
rec() {
    echo "$*" >>"$STATE/calls"
    if [[ -e $STATE/int && $* =~ $(<"$STATE/int") ]]; then
        rm "$STATE/int"
        [[ ! -e $STATE/reader ]] || lose_output
        # shellcheck disable=SC2154 # logs: the check's own
        [[ ! -e $STATE/full ]] || ln -s /dev/full "$logs/restore.log"
        interrupt
    elif [[ -e $STATE/int-again && ! -e $STATE/int && $* =~ $(<"$STATE/int-again") ]]; then
        rm "$STATE/int-again"
        interrupt
    fi
}
files() { # VM
    echo pki/etcd meta-pki/meta-etcd meta-pki/meta pki/io
    [[ $1 == fl-w ]] || echo agent-pki/agent
}
# A new pair, of the life CERT_LIFE. Its serial has letters, whose case openssl and the logs differ in.
put() { printf 'a%x%04xf %s\n' "$BASHPID" "$RANDOM" "${CERT_LIFE:-30d}" >>"$STATE/pairs/$1.${2//\//,}"; } # VM FILE
restarted() { echo x >>"$STATE/started/$1.$2"; [[ $2 != flaminio-node ]] || rm -f "$STATE/deaf/$1."*; }
if [[ $1 != help ]]; then
    rec "lab $* CERT_LIFE=${CERT_LIFE:-} EVERY=${EVERY:-} FORCE=${FORCE:-}"
    case "$1 ${2:-}" in
        "pki renew")
            shift 2
            (($# > 0)) || set -- a b w c
            if [[ -z ${EVERY:-} ]]; then
                [[ $* != c || ! -e $STATE/fails-renew-c ]] || exit 1
                for vm; do for f in $(files "fl-$vm"); do put "fl-$vm" "$f"; done; done
                [[ $* != *w* ]] || put fl-w pki/csi-controller
                if [[ $* == c ]]; then
                    rm -f "$STATE/excluded"
                    [[ ! -e $STATE/restarts-c ]] || restarted fl-c flaminio-node
                fi
                exit 0
            fi
            echo $$ >>"$STATE/loops"
            [[ $* == *c* ]] || touch "$STATE/excluded"
            [[ ! -e $STATE/loop-ends ]] || exit 1
            i=0 most=12
            [[ ! -e $STATE/seldom ]] || most=3
            while [[ -d $STATE && ! -e $STATE/over ]]; do
                if ((++i <= most)); then
                    for vm; do for f in $(files "fl-$vm"); do put "fl-$vm" "$f"; done; done
                    [[ $* != *w* ]] || put fl-w pki/csi-controller
                    touch "$STATE/settled.$i"
                fi
                command sleep 0.05
            done
            ;;
        "node-fault "* | "partition "* | "csi test" | "meta-smoke "*)
            [[ ! -e $STATE/pod || $1 == partition || $1 == csi ]] || { echo "mounted: unmount it first"; exit 1; }
            for vm in fl-a fl-b; do restarted $vm flaminio-node; done
            if [[ $1 == meta-smoke && -e $STATE/meta-smoke-dies ]]; then
                touch "$STATE/stopped.fl-w.etcd" "$STATE/stopped.fl-b.etcd" "$STATE/stopped.fl-b.meta"
                echo "it broke"
                exit 1
            fi
            [[ $1 != csi || ! -e $STATE/csi-dies ]] || { touch "$STATE/left.flaminio-test"; echo "it broke"; exit 1; }
            [[ ! -e $STATE/fails-$1 ]] || { echo "it broke"; exit 1; }
            ;;
        *) exit 9 ;;
    esac
    exit 0
fi
echo usage
chunk_replica_nodes='[.replicaRefs[].node]'
KUBECTL_W=kubectl
# Time passes faster here. What happens in the middle of an hour happens then.
sleep() {
    command sleep 0.02
    local now add=$1 hour
    ((add != 60)) || add=3600
    SECONDS=$((SECONDS + add))
    now=$(($(cat "$STATE/now") + add))
    echo "$now" >"$STATE/now"
    hour=$(((now - 1000000) / 3600 + 1))
    if [[ $1 == 60 && $(cat "$STATE/restarts-in" 2>/dev/null) == "$hour" ]]; then rm "$STATE/restarts-in"; restarted fl-b flaminio-meta; fi
    if [[ $1 == 60 && $(cat "$STATE/pod-fails-in" 2>/dev/null) == "$hour" ]]; then touch "$STATE/pod-failed"; fi
}
date() { [[ $1 == +%s ]] && cat "$STATE/now"; }
demo_active() { [[ -e $STATE/demo-on ]]; }
valid_id() { [[ $1 =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ ]]; }
heard() { # VM FILE: the serials that its process picked up
    local f=$STATE/pairs/$1.${2//\//,} most=100000
    [[ ! -e $STATE/deaf/$1.${2//\//,} ]] || most=$(cat "$STATE/deaf/$1.${2//\//,}")
    head -n "$most" "$f" 2>/dev/null | cut -d' ' -f1 | if [[ -e $STATE/seldom ]]; then sed 'p;p;p;p'; else cat; fi
}
quorum() { [[ ! -e $STATE/stopped.fl-w.etcd || ! -e $STATE/stopped.fl-b.etcd ]]; }
# What a VM's shell runs to look at a certificate: "SERIAL LIFE" stands for one, issued a minute ago.
look() { # VM COMMAND
    (
        vm=$1
        sudo() { "$@"; }
        timeout() { shift; "$@"; }
        cat() { if [[ ${1:-} == /etc/flaminio/* ]]; then f=${1#/etc/flaminio/} f=${f%.crt}; tail -1 "$STATE/pairs/$vm.${f//\//,}"; else command cat "$@"; fi; }
        openssl() {
            local serial life f
            case $* in
                "s_client "*:7400) cat /etc/flaminio/meta-pki/meta.crt ;;
                "s_client "*:7411) cat /etc/flaminio/pki/io.crt ;;
                "s_client "*:2380)
                    if [[ $vm == fl-a && -e $STATE/listener ]]; then cat "$STATE/listener"
                    elif [[ $vm == fl-a && -e $STATE/listener-once ]]; then mv "$STATE/listener-once" "$STATE/listener-was"; cat "$STATE/listener-was"
                    else cat /etc/flaminio/pki/etcd.crt; fi ;;
                "s_client "*:2379) cat /etc/flaminio/pki/etcd.crt ;;
                x509) cat ;;
                "x509 -noout -serial") read -r serial life; echo "serial=0${serial^^}" ;;
                "x509 -noout -checkend "*)
                    read -r serial life
                    case $life in *d) life=$((${life%d} * 86400)) ;; *h) life=$((${life%h} * 3600)) ;; *m) life=$((${life%m} * 60)) ;; esac
                    ((life - 60 > $4))
                    ;;
                *) rec "unknown openssl $*"; return 1 ;;
            esac
        }
        eval "$2"
    )
}
serial() { tail -1 "$STATE/pairs/$1.${2//\//,}" | cut -d' ' -f1; }
vssh() {
    local vm=$1 f v
    shift
    case $* in
        "systemctl cat flaminio-meta "*) [[ ! -e $STATE/old-meta ]] ;;
        *"journalctl -u flaminio-meta "*"picked up"*)
            for v in $(heard "$vm" meta-pki/meta); do echo "INFO certificate picked up use=meta identity=x serial=$v not_after=z"; done
            for v in $(heard "$vm" meta-pki/meta-etcd); do echo "INFO certificate picked up use=etcd-client identity=x serial=$v not_after=z"; done
            ;;
        *"journalctl -u flaminio-node "*"picked up"*) for v in $(heard "$vm" pki/io); do echo "flaminio-io: certificate picked up: identity=x serial=$v not_after=z"; done ;;
        *"journalctl -u flaminio-node "*"certificate expired"*) [[ -e $STATE/excluded && ! -e $STATE/no-expiry ]] ;;
        *"journalctl -u flaminio-node "*)
            # The partition alone, always; the expiry, if it is one.
            echo "flaminio-node: v: session to fl-c failed: a request timed out"
            [[ ! -e $STATE/cut-once || ! -e $STATE/excluded || -e $STATE/no-refusal || $vm != fl-a ]] ||
                echo "flaminio-net: session from 10.77.0.4:4242: invalid peer certificate: certificate expired: verification time 5 (UNIX)"
            ;;
        *"/etc/flaminio/"*".crt -noout -serial")
            f=${*#*/etc/flaminio/}
            echo "serial=0$(serial "$vm" "${f%%.crt*}" | tr a-f A-F)"
            ;;
        *"-checkend "*) look "$vm" "$*" ;;
        "systemctl is-active --quiet flaminio-etcd") [[ ! -e $STATE/stopped.$vm.etcd ]] ;;
        *"systemctl reset-failed flaminio-meta"*"systemctl start flaminio-meta") rec "start $vm meta"; rm -f "$STATE/stopped.$vm.meta" ;;
        "systemctl show "*) for v in flaminio-etcd flaminio-meta flaminio-node; do echo "Id=$v ActiveEnterTimestamp=$(cat "$STATE/started/$vm.$v" 2>/dev/null | tr -d '\n')"; done ;;
        "date +%s") if [[ -e $STATE/clock ]]; then cat "$STATE/clock"; else cat "$STATE/now"; fi ;;
        *"install -m 755"*) cat >/dev/null; rec "client on $vm" ;;
        "kubectl apply "*) cat >"$STATE/manifest"; rec "apply"; touch "$STATE/namespace" "$STATE/pod" "$STATE/volumes/pvc-1" ;;
        *"systemctl restart flaminio-meta"*) rec "restart $vm meta"; rm -f "$STATE/deaf/$vm.meta-pki"* ;;
        *) rec "unknown vssh $vm $*"; return 1 ;;
    esac
}
kubectl_w() {
    case "$1 $2 ${*:3}" in
        "get pods -n flaminio-system "*)
            local node=fl-w name=
            [[ ! -e $STATE/hostile-node ]] || node=$(cat "$STATE/hostile-node")
            [[ ! -e $STATE/hostile-name ]] || name=$(cat "$STATE/hostile-name")
            local failover='"fl-w"' extra=""
            [[ ! -e $STATE/failover-pending ]] || failover=null extra=', ["flaminio-csi-controller", "fl-w", "-2"]'
            jq -cn --arg node "$node" --arg name "$name" --argjson pending "$([[ -e $STATE/pending ]] && echo '[["flaminio-failover", null]]' || echo '[]')" '{items: [$pending[], ["flaminio-csi-node", "fl-a"], ["flaminio-csi-node", "fl-b"], ["flaminio-csi-node", "rhythm"], ["flaminio-csi-controller", $node, $name], ["flaminio-failover", '"$failover]$extra"'
                | {metadata: {namespace: "flaminio-system", name: "\(.[0])-\(.[1])\(.[2] // "")", uid: "u", labels: {app: .[0]}}, spec: {nodeName: .[1]}, status: {containerStatuses: [{restartCount: 0}]}}]}'
            ;;
        "get pods "*) echo "{\"items\":[$([[ ! -e $STATE/pod ]] || kubectl_w get pod)]}" ;;
        "get pod "*)
            [[ -e $STATE/pod ]] && jq -cn --argjson r "$([[ -e $STATE/pod-failed ]] && echo 1 || echo 0)" \
                '{metadata: {namespace: "flaminio-rotation", name: "load-0", uid: "p"}, status: {conditions: [{type: "Ready", status: "True"}], containerStatuses: [{restartCount: $r}]}}'
            ;;
        "get daemonset "*) if [[ -e $STATE/old-driver ]]; then echo '"/etc/flaminio/pki/agent.crt"'; else echo '"path": "/etc/flaminio/agent-pki"'; fi ;;
        "get namespace "*) [[ ! -e $STATE/left.$3 ]] || echo "namespace/$3"
            [[ $(cat "$STATE/namespace" 2>/dev/null) != "$3" ]] || echo "namespace/$3" ;;
        "get pvc "*) echo pvc-1 ;;
        "logs -n flaminio-system "*)
            local v f=agent-pki/agent vm=${4%/*}
            case $4 in *-fl-w) f=pki/csi-controller vm=fl-w ;; *) vm=fl-${4##*-fl-} ;; esac
            for v in $(heard "$vm" "$f"); do echo "INFO certificate picked up use=csi identity=x serial=$v not_after=z"; done
            ;;
        "logs "*) echo "CORRUPT 2" ;;
        "scale statefulset "*) rec "scale ${6#*=}"; if [[ $6 == *=0 ]]; then rm -f "$STATE/pod"; else touch "$STATE/pod"; fi ;;
        "delete namespace "*)
            rec "delete namespace $3"
            rm -f "$STATE/namespace" "$STATE/pod"
            [[ -e $STATE/stays ]] || rm -f "$STATE/volumes/pvc-1"
            ;;
        "delete pod "*) rec "delete pod $5" ;;
        *) rec "unknown kubectl $*"; return 1 ;;
    esac
}
run_on_vm() {
    local vm=$1
    case "${2##*/} $3" in
        "partition.sh on") rec "cut $vm"; touch "$STATE/cut.$vm" "$STATE/cut-once" ;;
        "partition.sh off") rec "heal $vm"; rm -f "$STATE/cut.$vm" ;;
        "node.sh down") rec "node down $vm"; [[ ! -e $STATE/pod || $vm != fl-b ]] || die "mounted" ;;
        *) rec "unknown script $*"; return 1 ;;
    esac
}
metactl() {
    local vm=$1
    shift 2
    [[ ! -e $STATE/stopped.fl-w.etcd || ! -e $STATE/stopped.fl-b.etcd ]] || return 1
    if [[ $vm == fl-c ]]; then
        [[ ${AS:-} == io ]] || return 1
        [[ ! -e $STATE/excluded || ! -e $STATE/meta-down ]] || { echo "rpc error: code = Unavailable: connection refused" >&2; return 1; }
        [[ ! -e $STATE/excluded || -e $STATE/meta-answers ]] || { echo "rpc error: code = Unavailable: remote error: tls: expired certificate" >&2; return 1; }
        echo '{}'
        return
    fi
    case $1 in
        nodes) if slow; then echo $(($(cat "$STATE/slow-meta") - 1)) >"$STATE/slow-meta"; return 1; fi ;;
        get)
            if [[ $2 == vol1 ]]; then [[ -e $STATE/volume ]]; return; fi
            rec "get $2"
            echo '{"volume":{"held":false,"chunks":[{"replicaRefs":[{"node":"fl-a"},{"node":"fl-b"},{"node":"fl-c"}]}]}}'
            ;;
        create) rec "create $2"; touch "$STATE/volumes/$2" ;;
        tombstones) (cd "$STATE/volumes" && for v in *; do [[ ! -e $v ]] || echo "$v"; done) | jq -Rn '{tombstones: [inputs | {volume: .}]}' ;;
    esac
}
cmd_pki() {
    rec "issue $2 ${CERT_LIFE:-30d}"
    [[ ! -e $STATE/failed || $(cat "$STATE/fails-issue" 2>/dev/null) != "$2" ]] || die "cannot issue there"
    local f
    for f in $(files "$2"); do put "$2" "$f"; done
    if [[ $2 == fl-b && -e $STATE/deaf-at-first ]]; then rm "$STATE/deaf-at-first"; echo 0 >"$STATE/deaf/fl-b.pki,io"; fi
    if [[ $2 == fl-w && -e $STATE/deaf-later && -n ${CERT_LIFE:-} ]]; then rm "$STATE/deaf-later"; echo 1 >"$STATE/deaf/fl-w.meta-pki,meta"; fi
}
issue_identity() { rec "issue $2 ${CERT_LIFE:-30d}"; put fl-w pki/csi-controller; }
csi_controller_secret() { rec secret; }
cmd_etcd() { rec "etcd $*"; rm "$STATE/stopped.$2.etcd"; }
slow() { [[ -e $STATE/failed && $(cat "$STATE/slow-meta" 2>/dev/null || echo 0) != 0 ]]; }
ensure_nodes() { rec "ensure_nodes FORMAT=$FORMAT"; quorum && ! slow || die "the metadata service does not answer"; }
ensure_node_c() { rec "ensure_node_c FORMAT=$FORMAT"; }
cmd_node() { rec "node $*"; restarted "$2" flaminio-node; }
cmd_vol() { rec "vol $* $VOL"; }
node_device() { echo /dev/ublkb1; }
write_load() { rec "load $*"; }
wait_isr_full() { :; }
vol_degraded() { echo 0; }
meta_build() { mkdir -p "$LOCAL_STATE_DIR/bin"; echo meta >"$LOCAL_STATE_DIR/bin/flaminio-meta"; }
delete_volume() { rec "delete_volume $1"; [[ ! -e $STATE/stays ]] || die "$1 is pending for fl-c"; rm -f "$STATE/volumes/$1"; }
# So that the fakes know that the check has failed.
warn() { [[ $* != "restoring after a failure"* ]] || touch "$STATE/failed"; [[ ! -e $STATE/failed ]] || rec "warned"; printf 'warning: %s\n' "$*" >&2; }
LAB
chmod +x "$t/repo/scripts/lab.sh"

# The cases are gone through twice: first every run is started, side by side, then each is looked at.
phase=run
looking() { [[ $phase == look ]]; }
# check WHAT RC [KNOB...]: a run with these knobs exits RC. With signal=CALL it is sent a SIGTERM once it
# has made that call.
check() {
    local knob want=$2
    n=$((n + 1)) what=$1 s=$t/case.$n
    shift 2
    if looking; then
        rc=$(cat "$s/rc")
        [[ $rc == "$want" ]] || fail "exit $rc, want $want: $(tail -2 "$s/err")"
        [[ ! -e $s/unsent && ! -e $s/int && ! -e $s/int-again ]] || fail "a Ctrl-C did not arrive"
        ! grep -m1 '^unknown' "$s/calls" || fail "a call that the fakes do not know (above)"
        return
    fi
    while (($(jobs -rp | wc -l) >= width)); do sleep 0.05; done
    mkdir -p "$s/lab/fl-c" "$s/pairs" "$s/deaf" "$s/started" "$s/volumes"
    touch "$s/lab/fl-c/created" "$s/calls" "$s/volume"
    echo 1000000 >"$s/now"
    for knob; do
        case $knob in
            -*) rm -r "${s:?}/${knob#-}" ;;
            *=*) echo "${knob#*=}" >"$s/${knob%%=*}" ;;
            *) touch "$s/$knob" ;;
        esac
    done
    (
        # What the caller has set changes nothing. timeout also undoes that a job in the background ignores
        # SIGINT, which bash could not trap then.
        # So does env an ignored SIGPIPE, as CI may have it.
        run=(env ${unpipe[@]+"${unpipe[@]}"} STATE="$s" LOCAL_STATE_DIR="$s/lab" FORMAT=1 AS=admin DEVICE=/dev/x HOURS="${hours-6}" CERT_LIFE="${life-30m}"
            EVERY="${every-2m}" EXPIRE="${expire-}" timeout 100 "$t/repo/scripts/checks/rotation.sh")
        if [[ -e $s/piped ]]; then
            # Without bash's notice that the reader was killed.
            { "${run[@]}" 2>&1 | (echo "$BASHPID" >"$s/reader"; exec cat >"$s/err"); echo "${PIPESTATUS[0]}" >"$s/rc"; } 2>/dev/null
            exit
        fi
        "${run[@]}" >"$s/out" 2>"$s/err" &
        if [[ -n ${signal-} ]]; then
            for _ in {1..2000}; do grep -qE "$signal" "$s/calls" && break; sleep 0.02; done
            kill -TERM $!
        fi
        rc=0
        wait $! || rc=$?
        # Not to be read: it has no end.
        [[ ! -e $s/full ]] || rm "$s"/lab/*/*/restore.log
        echo "$rc" >"$s/rc"
    ) &
}
said() { looking || return 0; grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -2 "$s/err")"; }
unsaid() { looking || return 0; ! grep -qsF -- "$1" "$s/err" "$s"/lab/*/*/restore.log || fail "said '$1': $(grep -hsm1 -F -- "$1" "$s/err" "$s"/lab/*/*/restore.log)"; }
logged() { looking || return 0; grep -qF -- "$1" "$s"/lab/*/*/restore.log || fail "restore.log does not say '$1'"; }
# The restore ran, and was not begun again by another signal.
once() { looking || return 0; [[ $(grep -c "restoring after a failure" "$s"/lab/*/*/restore.log) == 1 ]] || fail "not one restore"; }
called() { looking || return 0; grep -qE -- "$1" "$s/calls" || fail "no call '$1'"; }
uncalled() { looking || return 0; ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
in_order() { # CALL...: each after the one before
    looking || return 0
    local from=0 at c
    for c; do
        at=$(grep -nE -- "$c" "$s/calls" | awk -F: -v from="$from" '$1 > from { print $1; exit }')
        [[ -n $at ]] || { fail "no call '$c' after line $from of the calls"; return; }
        from=$at
    done
}
refused() { # MESSAGE: said, with nothing changed
    looking || return 0
    said "$1"
    [[ ! -s $s/calls ]] || fail "refused, but after: $(head -1 "$s/calls")"
}
# However it ended: no renewal runs, every pair lasts 30 days and is in use, nothing is cut off, and what
# it made is gone.
restored() {
    looking || return 0
    local p f
    while read -r p; do ! kill -0 "$p" 2>/dev/null || fail "a renewal still runs"; done < <(cat "$s/loops" 2>/dev/null)
    for f in "$s"/pairs/*; do [[ $(tail -1 "$f") == *" 30d" ]] || fail "${f##*/} is left with a short life"; done
    [[ -z $(find "$s/deaf" "$s/volumes" "$s/namespace" "$s"/cut.* "$s"/stopped.* -type f 2>/dev/null) ]] || fail "left: $(find "$s/deaf" "$s/volumes" "$s/namespace" "$s"/cut.* "$s"/stopped.* -type f 2>/dev/null)"
    unsaid "by hand"
}
# After a failure: nothing of what it tests is used to restore.
by_hand() {
    looking || return 0
    said "restoring after a failure"
    ! sed '1,/^warned/d' "$s/calls" | grep -m1 "^lab pki renew" || fail "restored with the renewal"
    restored
}

cases() {
# Refusals.
hours=4 check "too few hours" 1; refused "HOURS must be 5 or more"
hours="6;id" check "HOURS that is none" 1; refused "HOURS must be"
life=9m every=1m check "a life under 10 minutes" 1; refused "10m or more"
life=1d check "a life in days" 1; refused "CERT_LIFE must be"
every=10m check "a renewal too rare" 1; refused "too rare"
life=24h every=1h check "too few renewals" 1; refused "too few for ten"
hours=7 life=50m every=12m check "time for eleven renewals, not twelve" 1; refused "too few for ten"
hours=168 life=24h every=1h check "the week, but no volume" 1 -volume; refused "no volume vol1"
expire=b check "EXPIRE of another VM" 1; refused "EXPIRE must be c"
check "no fl-c" 1 -lab/fl-c; refused "no fl-c"
check "the demo" 1 demo-on; refused "the demo is active"
check "no volume" 1 -volume; refused "no volume vol1"
check "a metadata service of the old layout" 1 old-meta; refused "make meta-up"
check "a driver of the old layout" 1 old-driver; refused "make csi-deploy"
check "its namespace exists" 1 namespace=flaminio-rotation; refused "flaminio-rotation exists"
check "csi-test's namespace exists" 1 namespace=flaminio-test; refused "flaminio-test exists"

# The whole check.
check "the rotations" 0
said "OK: certificates of 30m rotated for 6 hours with no restart"
in_order "^issue fl-c 30d$" "^issue fl-a 30m$" "^issue csi-controller 30m$" "^secret$" "^apply$" \
    "^scale 0$" "^lab node-fault " "^ensure_nodes" "^scale 1$" "^lab partition " "^lab csi test " "^scale 0$" "^lab meta-smoke " "^scale 1$" \
    "^lab pki renew CERT_LIFE= EVERY= FORCE=1$" "^delete namespace flaminio-rotation$"
called "^lab pki renew CERT_LIFE=30m EVERY=2m FORCE=0$"
uncalled "FORMAT=1|^cut|^restart|^node down|^delete pod|^create"
restored
expire=c check "the rotations and an expiry" 0
in_order "^create rot16-[0-9]+-c$" "^load fl-a .*-c$" "^lab pki renew a b w CERT_LIFE=30m EVERY=2m" "^load fl-a .*-expired$" "^cut fl-c$" "^heal fl-c$" \
    "^lab pki renew c CERT_LIFE=30m EVERY= " "^delete_volume rot16-[0-9]+-c$" "^lab pki renew CERT_LIFE= EVERY= FORCE=1$"
said "fl-c came back"
restored

# Failures.
check "a pod's volume whose copy on fl-c stays" 1 stays
said "timed out after 180s waiting for pvc-1 to be deleted everywhere"
said "by hand; if only its volume pvc-1 is left, start the nodes that metactl tombstones names"
expire=c check "an expiry volume whose copy on fl-c stays" 1 stays
said "-c by hand: VOL=rot16-"
check "a process that picks nothing up" 1 deaf-at-first
uncalled " 30m$|^lab pki renew|^apply"
in_order "^warned$" "^node down fl-b$" "^node up fl-b$"
by_hand
check "a process that picks up no short pair" 1 deaf-later
said "timed out after 240s waiting for every process to use the pair in its files"
called "^restart fl-w meta$"
by_hand
for e in node-fault partition csi meta-smoke; do
    check "$e fails" 1 "fails-$e"
    said "failed: it broke"
    by_hand
done
in_order "^warned$" "^heal fl-a$" "^heal fl-c$" "^issue fl-a 30d$" "^issue csi-controller 30d$" "^secret$" "^ensure_nodes" "^ensure_node_c" "^delete namespace"
check "meta-smoke dies with two etcd members stopped" 1 meta-smoke-dies
in_order "^warned$" "^issue fl-c 30d$" "^etcd up fl-b$" "^etcd up fl-w$" "^start fl-b meta$" "^ensure_nodes" "^delete namespace"
by_hand
check "a metadata service that answers after a while" 1 fails-csi slow-meta=3
by_hand
expire=c check "a VM whose time is a command" 1 "clock=1;id"
said "does not tell its time"
uncalled "^cut"
by_hand
check "a pod on no Node yet" 0 pending
restored
check "no Node for the controller's only pod" 1 hostile-node=
uncalled " 30m$"
logged "pods missing in flaminio-system"
check "no Node for the failover controller, beside two CSI controllers" 1 failover-pending
uncalled " 30m$"
logged "pods missing in flaminio-system"
check "csi-test dies" 1 csi-dies
said "csi-test left the namespace flaminio-test: delete it before the next rotation-test"
unsaid "namespace flaminio-test-block:"
uncalled "^etcd "
by_hand
for bad in '-fl-w;id' $'\tfl-a' '$(id)' ' x'; do
    check "a pod's name: $bad" 1 "hostile-name=$bad"
    uncalled "fl-w;id|[$][(]|^unknown| 30m$"
    logged "refused: the pod "
    said "by hand"
done
for bad in 'fl-w;id' 'fl-a fl-b' 'fl-x'; do
    check "a Node's name: $bad" 1 "hostile-node=$bad"
    uncalled ";id|^unknown| 30m$"
    logged "refused: the pod "
    said "by hand"
done
check "a service restarts in a quiet hour" 1 restarts-in=2
said "something restarted in hour "
by_hand
check "the pod fails" 1 pod-fails-in=3
said "CORRUPT 2"
by_hand
check "the renewal ends by itself" 1 loop-ends
said "the renewal ended by itself"
by_hand
check "too few renewals" 1 seldom
said "not the 12 of ten renewals"
by_hand
check "a listener with its first certificate, of 30 days" 1 "listener=a0f 30d"
said "fl-a:2380 does not show a valid certificate younger than 30m"
by_hand
check "a listener with an expired certificate" 1 "listener=a0f 0m"
said "fl-a:2380 does not show a valid certificate younger than 30m"
by_hand
check "a listener that keeps another certificate" 1 "listener=a0f 30m"
said "fl-a:2380 still shows the certificate a0f: its files have"
by_hand
check "a listener that has the last pair but one" 0 "listener-once=a0f 30m"
restored
expire=c check "an expiry that never comes" 1 no-expiry
by_hand
expire=c check "an expired pair whose sessions are not refused" 1 no-refusal
in_order "^cut fl-c$" "^heal fl-c$" "^warned$" "^delete_volume"
by_hand
expire=c check "an expired pair that the metadata service answers" 1 meta-answers
said "was not refused by the metadata service"
by_hand
expire=c check "a metadata service that is down, not refusing" 1 meta-down
said "was not refused by the metadata service"
by_hand
expire=c check "fl-c is not renewed" 1 fails-renew-c
by_hand
expire=c check "fl-c needs a restart" 1 restarts-c
said "something restarted while fl-c's pairs expired"
by_hand
# What cannot be restored is said, and stops nothing else.
check "a VM where no pair can be issued" 1 fails-csi fails-issue=fl-a
said "not every certificate of fl-a is issued again: run FORCE=1 make pki-renew VM=fl-a"
in_order "^issue fl-a 30d$" "^warned$" "^issue fl-a 30d$" "^issue fl-b 30d$" "^issue fl-c 30d$" "^delete namespace"
# Interrupted: it restores too.
signal="^lab meta-smoke" check "interrupted" 1
unsaid "meta-smoke failed"
by_hand
# A Ctrl-C, early, so that these runs are short. It restores once, also when another comes meanwhile.
check "a Ctrl-C in what wait_for runs, whose output it discards, then another in the restore" 1 "int=^get pvc-1" "int-again=^issue fl-b 30d"
unsaid "error:"
once
by_hand
check "a failure, then a Ctrl-C in the restore" 1 deaf-at-first "int-again=^node down fl-b"
once
by_hand
# It also ends the `tee` that the check writes to.
check "a Ctrl-C with the output lost" 1 piped "int=^apply"
unsaid "error:"
in_order "^warned$" "^heal fl-a$" "^issue fl-w 30d$" "^ensure_node_c" "^delete namespace"
once
restored
check "a Ctrl-C with the output lost, and a VM where no pair can be issued" 1 piped "int=^apply" fails-issue=fl-a
logged "not every certificate of fl-a is issued again: run FORCE=1 make pki-renew VM=fl-a"
in_order "^warned$" "^issue fl-a 30d$" "^issue fl-b 30d$" "^issue fl-c 30d$" "^delete namespace"
once
check "a Ctrl-C, and a log that cannot be written" 1 full "int=^apply"
said "restoring after a failure"
restored
}
width=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
cases
wait
n=0 phase=look
cases

((failed == 0)) || exit 1
echo "rotation-test: ok"
