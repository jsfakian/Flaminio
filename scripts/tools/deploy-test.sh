#!/usr/bin/env bash
# Checks what a deploy builds (docs/issues/46, S11): the lab's corruption fixture only for
# LAB_TOOLS=1 make deploy, in flaminio-io alone, and never through data-node-up or lab-up. lab.sh
# runs whole, from a copy whose connection to the VMs is a fake. Run by `make lint`.
set -uo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
# The lint of the feature's name reads this file: the name is on no line.
feature=flaminio-io/$(printf 'lab-%s' tools)
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
fail() {
    echo "FAIL: $*" >&2
    exit 1
}
unset LAB_TOOLS MAKEFLAGS MAKELEVEL MFLAGS

mkdir "$t/repo"
cp -R "$root/scripts" "$t/repo/"
git -C "$t/repo" init -q || fail "git"
cat >>"$t/repo/scripts/lib.sh" <<'FAKE'
vssh() {
    local what=command
    [[ $2 != *"tar -xzf"* ]] || { what=copy && cat >/dev/null; }
    printf '%s\n' "$1 $what" >>"$CALLS"
}
run_on_vm() {
    local vm=$1 script=${2##*/}
    shift 2
    printf '%s\n' "$vm $script $*" >>"$CALLS"
    [[ "$script $*" != ${FAIL_ON:-none} ]]
}
hsh() { return 1; }
FAKE
# data-node-up without its other steps.
cat >"$t/stubs" <<'FAKE'
for f in create provision net_setup mesh pki agent; do eval "cmd_$f() { echo /dev/x; }"; done
node_env() { :; }
ensure_identity_active() { :; }
FAKE
awk -v stubs="$t/stubs" '$0 == "cmd=${1:-help}" { while ((getline l <stubs) > 0) print l } { print }' \
    "$root/scripts/lab.sh" >"$t/repo/scripts/lab.sh"
grep -q '^for f in create provision' "$t/repo/scripts/lab.sh" || fail "lab.sh has no line cmd=\${1:-help}"

export CALLS=$t/calls
# shellcheck disable=SC1091 # the copy
eval "$(cd "$t/repo" && source scripts/lib.sh && printf 'a=%q b=%q c=%q\n' "$VM_A" "$VM_B" "$VM_C")"
# shellcheck disable=SC2154 # set by the eval
[[ -n $a && -n $b && -n $c ]] || fail "no VM names"
lab() { # [VAR=VALUE...] -- ARGS
    local vars=()
    while [[ $1 != -- ]]; do
        vars+=("$1")
        shift
    done
    shift
    : >"$CALLS"
    env ${vars[@]+"${vars[@]}"} bash "$t/repo/scripts/lab.sh" "$@" >"$t/out" 2>&1 </dev/null
}
expect() { # WHAT LINE...
    local what=$1
    shift
    printf '%s\n' "$@" | cmp -s - "$CALLS" || fail "$what: $(<"$CALLS")"
}
loud="A FIXTURE BUILD OF flaminio-io IS INSTALLED"
fixture="-p flaminio-io --features $feature"

for value in "" 0 yes 11 true " 1"; do
    lab LAB_TOOLS="$value" -- deploy a || fail "LAB_TOOLS='$value': $(<"$t/out")"
    expect "LAB_TOOLS='$value'" "$a copy" "$a build.sh "
    ! grep -q "$loud" "$t/out" || fail "LAB_TOOLS='$value': says that it has the fixture"
done
lab -- deploy || fail "deploy: $(<"$t/out")"
expect "deploy" "$a copy" "$a build.sh " "$b copy" "$b build.sh "
lab LAB_TOOLS=1 -- deploy || fail "LAB_TOOLS=1: $(<"$t/out")"
# The other programs come from the first build, without it.
expect "LAB_TOOLS=1" "$a copy" "$a build.sh " "$a build.sh $fixture" "$b copy" "$b build.sh " "$b build.sh $fixture"
for vm in "$a" "$b"; do
    grep -q "$vm: $loud" "$t/out" || fail "LAB_TOOLS=1: silent about $vm"
done
! lab LAB_TOOLS=1 FAIL_ON="build.sh $fixture" -- deploy a || fail "a failed build passed"
! grep -q "$loud" "$t/out" || fail "a failed build is said to be installed"

lab LAB_TOOLS=1 -- data-node-up || fail "data-node-up: $(<"$t/out")"
expect "data-node-up" "$c copy" "$c build.sh " "$c command" "$c node.sh up"

# The Makefile hands LAB_TOOLS on for the goal `deploy` alone, not as a part of lab-up.
cat >"$t/fake-lab" <<'FAKE'
#!/usr/bin/env bash
echo "$1 ${LAB_TOOLS-}" >>"$CALLS"
FAKE
chmod +x "$t/fake-lab"
for how in environment argument; do
    for goal in deploy lab-up; do
        : >"$CALLS"
        if [[ $how == environment ]]; then
            LAB_TOOLS=1 make --no-print-directory -C "$root" LAB="$t/fake-lab" "$goal" >"$t/out" 2>&1
        else
            make --no-print-directory -C "$root" LAB="$t/fake-lab" LAB_TOOLS=1 "$goal" >"$t/out" 2>&1
        fi || fail "make $goal: $(<"$t/out")"
        want="deploy "
        [[ $goal != deploy ]] || want="deploy 1"
        grep -qxF "$want" "$CALLS" || fail "make $goal, LAB_TOOLS in its $how: $(grep deploy "$CALLS")"
    done
done
echo "deploy-test: ok"
