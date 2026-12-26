#!/usr/bin/env bash
# Checks the metadata service's lab flags offline (docs/issues/70, S9; docs/issues/75, S5): scripts/lab.sh meta flags and
# scripts/guest/meta.sh, run whole, with a fake ssh that runs what lab.sh sends in a directory a VM, where sudo,
# systemctl and flaminio-meta are fakes. Whether systemd passes the flags is shown only in the lab. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "meta-flags-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
unset VOLUME_EXPANSION QOS META_WAIT ENV_VARS AS SSH_IDENTITY VM_A VM_B VM_W
mkdir "$t/bin"
failed=0 n=0 what="" s="" rc=0
fail() {
    echo "FAIL: $what: $*"
    failed=1
}
stub() {
    printf '#!/usr/bin/env bash\n%s\n' "$2" >"$t/bin/$1"
    chmod +x "$t/bin/$1"
}
# Time passes faster here.
echo 'sleep() { command sleep 0.01; SECONDS=$((SECONDS + $1)); }' >"$t/env"
stub ip ""
# The VM is the last digit of its address: 0 fl-a, 1 fl-b, 2 fl-w. A guest script comes on stdin.
# shellcheck disable=SC2016 # expanded by the stub
stub ssh 'to=${*: -2:1} command=${*: -1}
export VM=$STATE/${to: -1} HOME=$STATE/${to: -1}/home
paths="s#/etc/flaminio#$VM/etc#g; s#/etc/systemd/system#$VM#g; s#/usr/local/bin#$VM/bin#g"
command=$(sed "$paths" <<<"$command")
if [[ $command == "env "* ]]; then sed "$paths" | bash -c "$command"; else bash -c "$command"; fi'
# shellcheck disable=SC2016
stub sudo 'exec "$@"'
# The unit as systemd would start it: with the flags of its file, if it reads that file.
# shellcheck disable=SC2016
stub systemctl 'echo "${VM##*/} systemctl $*" >>"$STATE/calls"
[[ $* == "restart flaminio-meta" ]] || exit 0
rm -f "$VM/up"
FLAGS=""
if grep -qxF "EnvironmentFile=-$VM/etc/meta-flags" "$VM/flaminio-meta.service" && grep -qF " \$FLAGS" "$VM/flaminio-meta.service" && [[ -e $VM/etc/meta-flags ]]; then . <(sed "s/=\(.*\)/=\"\1\"/" "$VM/etc/meta-flags"); fi
echo "serves:$FLAGS" >>"$VM/served"
[[ ! -e $VM/broken ]] && "$VM/bin/flaminio-meta" serve $FLAGS && touch "$VM/up"
exit 0'
# A server that knows the flags in `knows`; a client that asks the server at 10.77.0.N, N from 1.
# shellcheck disable=SC2016
binary='#!/usr/bin/env bash
if [[ $1 == serve ]]; then
    shift
    if [[ ${1:-} == --help ]]; then echo "Usage of serve:"; echo "  -listen string"; for f in $(cat "$0.knows"); do printf "  -%s\n    \tits text\n" "$f"; done; exit 0; fi
    for f; do grep -qxF -- "${f#--}" "$0.knows" || exit 2; done
    exit 0
fi
[[ $1 == --server && ${*: -1} == nodes ]] || exit 9
server=${2%:*}
echo "nodes $((${server##*.} - 1))" >>"$STATE/calls"
[[ -e $STATE/$((${server##*.} - 1))/up ]]'

# fresh WHAT: three instances that run, without a flags file, and a binary to install.
fresh() {
    local vm
    n=$((n + 1)) what=$1 s=$t/case.$n
    for vm in 0 1 2; do
        mkdir -p "$s/$vm/etc/meta-pki" "$s/$vm/bin" "$s/$vm/home"
        touch "$s/$vm/up" "$s/$vm/etc/meta-pki/meta.crt" "$s/$vm/etc/meta-pki/meta-etcd.crt"
        for f in "$s/$vm/bin/flaminio-meta" "$s/$vm/home/flaminio-meta"; do
            echo "$binary" >"$f"
            chmod +x "$f"
            printf 'volume-expansion\nqos\nother\n' >"$f.knows"
        done
        printf 'EnvironmentFile=-%s\nExecStart=flaminio-meta serve $FLAGS\n' "$s/$vm/etc/meta-flags" >"$s/$vm/flaminio-meta.service"
    done
    : >"$s/calls"
}
run() { # CMD...: with the fakes
    rc=0
    env "PATH=$t/bin:$PATH" "BASH_ENV=$t/env" "STATE=$s" "LOCAL_STATE_DIR=$s/lab" "$@" >"$s/out" 2>"$s/err" </dev/null || rc=$?
}
flags() { # RC VALUE [VM]
    set_flags "$1" "${3:-cluster}" "VOLUME_EXPANSION=$2"
}
set_flags() { # RC VM [NAME=VALUE...]
    run "${@:3}" "$scripts/lab.sh" meta flags "$2"
    [[ $rc == "$1" ]] || fail "exit $rc, want $1: $(tail -2 "$s/err")"
}
guest() { # VM ACTION [NAME=VALUE...]: meta.sh, as lab.sh runs it
    run "${@:3}" "VM=$s/$1" "HOME=$s/$1/home" \
        bash <(cat "$scripts/guest/common.sh" "$scripts/guest/meta.sh" | sed "s#/etc/flaminio#$s/$1/etc#g; s#/etc/systemd/system#$s/$1#g; s#/usr/local/bin#$s/$1/bin#g") "$2"
}
up() { guest "$1" up LISTEN=l ETCD=e TRUST_DOMAIN=lab; } # VM: once the binary is there
said() { grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -2 "$s/err")"; }
file() { [[ $(cat "$s/$1/etc/meta-flags" 2>/dev/null) == "$2" ]] || fail "the flags of $1: '$(cat "$s/$1/etc/meta-flags" 2>/dev/null)', want '$2'"; }
serves() { [[ $(tail -1 "$s/$1/served" 2>/dev/null) == "serves:$2" ]] || fail "$1 serves '$(tail -1 "$s/$1/served" 2>/dev/null)', want '$2'"; }
untouched() { { ! grep -q "^$1 systemctl" "$s/calls" && [[ ! -e $s/$1/etc/meta-flags ]]; } || fail "$1 was touched"; }

fresh "on, everywhere"
flags 0 1
for vm in 0 1 2; do
    file "$vm" "FLAGS=--volume-expansion"
    serves "$vm" --volume-expansion
done
[[ $(grep -E "restart|nodes" "$s/calls" | tr '\n' ';') == "0 systemctl restart flaminio-meta;nodes 0;1 systemctl restart flaminio-meta;nodes 1;2 systemctl restart flaminio-meta;nodes 2;" ]] ||
    fail "not one at a time: $(tr '\n' ';' <"$s/calls")"
[[ $(find "$s/0/etc/meta-flags" -perm 644) ]] || fail "the file's mode"
what="off again, on one"
flags 0 0 w
file 2 "FLAGS="
serves 2 ""
file 1 "FLAGS=--volume-expansion"

fresh "another flag is kept"
echo "FLAGS=--qos" >"$s/1/etc/meta-flags"
flags 0 1 b
file 1 "FLAGS=--qos --volume-expansion"
flags 0 1 b
file 1 "FLAGS=--qos --volume-expansion"
flags 0 0 b
file 1 "FLAGS=--qos"
untouched 0

fresh "the limits' flag, which keeps the other"
echo "FLAGS=--volume-expansion --other" >"$s/1/etc/meta-flags"
set_flags 0 b QOS=1
file 1 "FLAGS=--volume-expansion --other --qos"
serves 1 "--volume-expansion --other --qos"
set_flags 0 b QOS=0
file 1 "FLAGS=--volume-expansion --other"
what="an empty value is none"
set_flags 0 b QOS=1 VOLUME_EXPANSION=
file 1 "FLAGS=--volume-expansion --other --qos"
fresh "both flags"
set_flags 0 a QOS=1 VOLUME_EXPANSION=1
file 0 "FLAGS=--volume-expansion --qos"
set_flags 0 a QOS=1 VOLUME_EXPANSION=0
file 0 "FLAGS=--qos"
set_flags 0 a QOS=0 VOLUME_EXPANSION=0
file 0 "FLAGS="
untouched 1

fresh "no flag given"
set_flags 1 cluster
said "no flag given"
[[ ! -s $s/calls ]] || fail "reached a VM"
for name in VOLUME_EXPANSION QOS; do
    for bad in 2 "1 x" "1;id" "0
1"; do
        fresh "$name='$bad'"
        set_flags 1 cluster VOLUME_EXPANSION=1 QOS=1 "$name=$bad"
        said "$name must be 0 or 1"
        [[ ! -s $s/calls ]] || fail "reached a VM"
    done
done
for values in "VOLUME_EXPANSION= QOS=" "VOLUME_EXPANSION= QOS=2" "VOLUME_EXPANSION=10 QOS=1" "VOLUME_EXPANSION=1 QOS=x"; do
    fresh "meta.sh flags with $values"
    read -ra words <<<"$values"
    guest 0 flags "${words[@]}"
    [[ $rc == 1 ]] || fail "exit $rc, want 1"
    said "VOLUME_EXPANSION and QOS must be 0 or 1"
    untouched 0
done
fresh "a wait that is none"
META_WAIT='a[$(id)]' flags 1 1
said "META_WAIT must be"
[[ ! -s $s/calls ]] || fail "reached a VM"
fresh "a VM that is none"
flags 1 1 x
[[ ! -s $s/calls ]] || fail "reached a VM"

fresh "the second does not come back"
touch "$s/1/broken"
META_WAIT=20 flags 1 1
said "the metadata service on fl-b does not answer"
said "make meta-flags VOLUME_EXPANSION=0 VM=fl-b"
file 0 "FLAGS=--volume-expansion"
untouched 2
for given in "QOS=1" "VOLUME_EXPANSION=1 QOS=1"; do
    fresh "the first does not come back, with $given"
    touch "$s/0/broken"
    read -ra words <<<"META_WAIT=20 $given"
    set_flags 1 cluster "${words[@]}"
    said "To undo: make meta-flags ${given//=1/=0} VM=fl-a"
    untouched 1
done

fresh "a binary without the flag"
echo qos >"$s/0/bin/flaminio-meta.knows"
flags 1 1
said "has no --volume-expansion"
said "fl-a: setting its flags failed"
for vm in 0 1 2; do untouched "$vm"; done
[[ -e $s/0/up ]] || fail "stopped the instance that ran"

fresh "a unit that reads no flags"
echo "ExecStart=flaminio-meta serve" >"$s/0/flaminio-meta.service"
flags 1 1
said "run make meta-up first"
untouched 0

fresh "meta.sh up, without a flags file"
rm "$s/0/flaminio-meta.service"
up 0
[[ $rc == 0 ]] || fail "exit $rc: $(tail -2 "$s/err")"
serves 0 ""
[[ ! -e $s/0/etc/meta-flags ]] || fail "wrote the flags file"
what="meta.sh up keeps the flags"
echo "FLAGS=--volume-expansion" >"$s/0/etc/meta-flags"
up 0
[[ $rc == 0 ]] || fail "exit $rc: $(tail -2 "$s/err")"
file 0 "FLAGS=--volume-expansion"
serves 0 --volume-expansion
what="meta.sh up with a binary that lacks a flag of the file"
echo qos >"$s/0/home/flaminio-meta.knows"
echo "# new" >>"$s/0/home/flaminio-meta"
: >"$s/calls"
up 0
[[ $rc == 1 && ! -s $s/calls ]] || fail "exit $rc, calls: $(cat "$s/calls")"
said "has no --volume-expansion"
! grep -q "^# new" "$s/0/bin/flaminio-meta" || fail "installed it"

((failed == 0)) || exit 1
echo "meta-flags-test: ok"
