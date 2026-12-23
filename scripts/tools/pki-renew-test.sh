#!/usr/bin/env bash
# Checks how certificates are installed and renewed (docs/issues/16, S9 to S11): scripts/guest/pki.sh
# as run_on_vm runs it, with real openssl, in a temporary directory; meta.sh's unit and driver.yaml;
# and lab.sh's `pki renew`, `pki issue` and the controller's Secret, against fake VMs. Needs no root,
# and never touches the real /etc/flaminio: the fake sudo refuses it. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "pki-renew-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
export LC_ALL=C
unset ENV_VARS FORCE EVERY CERT_LIFE PKI_ROOT RUN
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
t=$(mktemp -d)
trap 'chmod -R u+rwx "${t:?}"; rm -rf "${t:?}"' EXIT
mkdir -p "$t/bin" "$t/home"
failed=0 n=0 what="" s="" r="" rc=0 out=""
fail() {
    echo "FAIL: $what: $*"
    failed=1
}

# --- pki.sh ---

# Stubs, first on PATH. Each records "LOCK NAME ARGS" in $STATE/calls, LOCK being "locked" under flock
# and "-" outside it, without the text of a root shell; $STATE/argv has that too. chown, groupadd and sync only record; the others then run the real one.
real=$PATH
stub() { # NAME [BODY]: without BODY, the real one
    # shellcheck disable=SC2016 # expanded by the stub
    printf '#!/usr/bin/env bash\na="$*"\necho "$a" >>"$STATE/argv"\necho "${LOCKED:--} %s ${a%%%%$'"'\\\\n'"'*}" >>"$STATE/calls"\n%s\n' \
        "$1" "${2-PATH=$real exec $1 \"\$@\"}" >"$t/bin/$1"
}
# shellcheck disable=SC2016 # expanded by the stubs
{
    stub sudo '[[ "$*" != */etc/flaminio* ]] || { echo "sudo stub: the real path" >&2; exit 97; }
exec "$@"'
    # It only marks what runs under it: macOS has no flock.
    stub flock 'lock=$1; shift; : >>"$lock"; export LOCKED=locked; exec "$@"'
    stub groupadd ""
    # die-chown: the root shell is killed in the middle.
    stub chown '[[ ! -e $STATE/die-chown ]] || { kill -9 "$PPID"; exit 1; }'
    stub sync ""
    stub rmdir
    for c in chmod rm find stat mkdir openssl; do stub "$c"; done
    # BSD mv has no -T, whose point is that the destination is not a directory. hup: a dropped
    # connection, after the first rename of a key.
    stub mv 'if [[ $1 == -T ]]; then [[ ! -e $3 ]] || exit 1; shift; fi
PATH='"$real"' mv "$@" || exit
if [[ -e $STATE/hup && ${!#} == *.key ]]; then rm "$STATE/hup"; kill -HUP "$PPID"; fi'
    # The clock of `due`.
    stub date 'if [[ $* == +%s && -e $STATE/now ]]; then cat "$STATE/now"; else PATH='"$real"' exec date "$@"; fi'
}
chmod +x "$t/bin"/*

# A CA, and a certificate for the CSR on stdin: for 10 days.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj /CN=ca -days 30 -keyout "$t/ca.key" -out "$t/ca.crt" 2>/dev/null
sign() { openssl x509 -req -CA "$t/ca.crt" -CAkey "$t/ca.key" -set_serial "$RANDOM$RANDOM" -days 10 2>/dev/null; }

fresh() { # WHAT: a new case, with an empty root
    n=$((n + 1)) what=$1 s=$t/case.$n r=$t/case.$n/root
    mkdir -p "$r"
    : >"$s/calls"
}
# pki VAR=value... -- ARGS: runs pki.sh, its status in rc, its output in out and $s/err.
pki() {
    local vars=()
    while [[ $1 != -- ]]; do vars+=("$1"); shift; done
    shift
    cat "$scripts/guest/common.sh" "$scripts/guest/pki.sh" >"$t/script"
    rc=0
    # common.sh puts HOME's cargo first on PATH: a HOME without one.
    out=$(env PATH="$t/bin:$real" HOME="$t/home" STATE="$s" FLAMINIO_SCRIPT_TEST="${testmode-1}" PKI_ROOT="$r" "${vars[@]}" \
        bash "$t/script" "$@" 2>"$s/err" </dev/null) || rc=$?
}
ok() { ((rc == 0)) || fail "exit $rc: $(tail -2 "$s/err")"; }
refused() { # MESSAGE
    ((rc != 0)) || fail "exit 0, want a refusal"
    grep -qF -- "$1" "$s/err" || fail "did not say '$1': $(tail -1 "$s/err")"
}
csr() { pki RUN="$2" -- csr "$1"; ok; echo "$out" >"$s/$1.$2.csr"; } # NAME RUN
b64() { base64 | tr -d '\n'; }
inst() { pki RUN="$2" CERT="$(sign <"$s/$1.$2.csr" | b64)" -- install "$1"; } # NAME RUN
issued() { csr "$1" "$2" && inst "$1" "$2" && ok; }
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
inode() { stat -c %i "$1" 2>/dev/null || stat -f %i "$1"; }
matching() { # DIR/NAME
    [[ $(openssl pkey -in "$r/$1.key" -pubout) == "$(openssl x509 -in "$r/$1.crt" -noout -pubkey)" ]] || fail "$1: the pair does not match"
}
# in_order PATTERN...: calls that match, each after the one before.
in_order() {
    local from=0 at p
    for p; do
        at=$(grep -nE -- "$p" "$s/calls" | awk -F: -v from="$from" '$1 > from { print $1; exit }')
        [[ -n $at ]] || { fail "no call '$p' after call $from: $(sed -n "$from,\$p" "$s/calls" | grep -v script | tr '\n' ';' | cut -c1-600)"; return; }
        from=$at
    done
}
uncalled() { ! grep -qE -- "$1" "$s/calls" || fail "a call '$1': $(grep -m1 -E -- "$1" "$s/calls")"; }
none_new() { local left; left=$(find "$r" -name '*.new'); [[ -z $left ]] || fail "left: $left"; }

fresh "two renewals of io"
issued io 1a
[[ $(mode "$r/pki") == 700 && $(mode "$r/pki/io.key") == 600 && $(mode "$r/pki/io.crt") == 644 ]] || fail "modes"
[[ $(mode "$r/.pki.lock") == 600 ]] || fail "another user can open the lock"
matching pki/io
cp "$r/pki/io.key" "$s/first"
i=$(inode "$r/pki/io.key")/$(inode "$r/pki/io.crt")
chmod 0640 "$r/pki/io.key"
chmod 0750 "$r/pki"
ln "$r/pki/io.key" "$s/hold.key"; ln "$r/pki/io.crt" "$s/hold.crt" # so that no inode is used again
: >"$s/calls"
issued io 2b
matching pki/io
! cmp -s "$r/pki/io.key" "$s/first" || fail "the same key again"
j=$(inode "$r/pki/io.key")/$(inode "$r/pki/io.crt")
[[ ${i%/*} != "${j%/*}" && ${i#*/} != "${j#*/}" ]] || fail "a file written in place"
cmp -s "$s/hold.key" "$s/first" || fail "the old key's file changed"
# What it replaces, and where, keep their owner, group and mode.
[[ $(mode "$r/pki/io.key") == 640 && $(mode "$r/pki") == 750 ]] || fail "modes not kept: $(mode "$r/pki/io.key") $(mode "$r/pki")"
in_order "locked chown $(id -u):[0-9]+ $r/pki/io.key.2b.new$" "locked chmod 640 $r/pki/io.key.2b.new$"
uncalled "(chown|chmod) .*$r/pki$|groupadd|mkdir -m"
none_new
issued etcd 3c
[[ $(mode "$r/pki") == 750 ]] || fail "pki's mode not kept by another name"
[[ $(ls -A "$r") == $'.pki.lock\npki' ]] || fail "in the root: $(ls -A "$r")"

fresh "every step of install, in order, under the lock"
issued meta 1a
uncalled "^- (openssl|groupadd|chown|chmod|sync|mv|rm|rmdir|find|stat)"
in_order "^- mkdir -p -m 0755 -- $r$" "^- flock $r/.pki.lock" "^locked groupadd -f --system flaminio-meta-pki$" \
    "^locked mkdir -m 0700 $r/meta-pki.1a.new$" "^locked chown root:flaminio-meta-pki $r/meta-pki.1a.new$" \
    "^locked chmod 0750 $r/meta-pki.1a.new$" "^locked mv -T $r/meta-pki.1a.new $r/meta-pki$" "^- flock $r/.pki.lock" \
    "^locked openssl pkey" "^locked chown root:flaminio-meta-pki $r/meta-pki/meta.key.1a.new$" "^locked chmod 0640 " \
    "^locked sync $r/meta-pki/meta.key.1a.new $r/meta-pki/meta.crt.1a.new$" \
    "^locked mv -f $r/meta-pki/meta.key.1a.new $r/meta-pki/meta.key$" "^locked mv -f $r/meta-pki/meta.crt.1a.new $r/meta-pki/meta.crt$" \
    "^locked rm -f $r/pki/meta.crt $r/pki/meta.key$" "^locked sync -f $r/meta-pki$" "^locked find $r/meta-pki "
[[ $(grep -c '^- mkdir' "$s/calls") == 2 && $(grep -c '^- flock' "$s/calls") == 2 ]] || fail "not one mkdir of the root and one lock a run"
[[ $(mode "$r/meta-pki") == 750 && $(mode "$r/meta-pki/meta.key") == 640 && $(mode "$r/meta-pki/meta.crt") == 644 ]] || fail "modes"
issued agent 2b
[[ $(mode "$r/agent-pki") == 700 && $(mode "$r/agent-pki/agent.key") == 600 ]] || fail "agent's modes"
[[ $(ls "$r/agent-pki") == $'agent.crt\nagent.key' ]] || fail "in agent-pki: $(ls "$r/agent-pki")"

fresh "only the metadata service's names make a group"
for name in agent io etcd admin csi-controller; do issued "$name" 1a; done
pki DATA="$(b64 <"$t/ca.crt")" -- file ca.crt
ok
uncalled groupadd

fresh "a certificate for another key"
issued io 1a
cp "$r/pki/io.key" "$s/key"; cp "$r/pki/io.crt" "$s/crt"
csr io 2b
pki RUN=2b CERT="$(sign <"$s/io.1a.csr" | b64)" -- install io
refused "refused: certificate and key do not match"
none_new
pki RUN=9z CERT="$(sign <"$s/io.1a.csr" | b64)" -- install io # no csr of this run
refused "refused: certificate and key do not match"
none_new
if ! cmp -s "$r/pki/io.key" "$s/key" || ! cmp -s "$r/pki/io.crt" "$s/crt"; then fail "the old pair changed"; fi

for order in "1a 2b" "2b 1a"; do
    fresh "two renewals at once, installed $order"
    csr io 1a
    csr io 2b
    for run in $order; do
        inst io "$run"
        ok
        matching pki/io
    done
    none_new
done

fresh "a connection lost between the renames"
issued io 1a
csr io 2b
touch "$s/hup"
inst io 2b
[[ ! -e $s/hup ]] || fail "no signal was sent"
matching pki/io
none_new

fresh "a run killed while it makes a directory"
touch "$s/die-chown"
pki RUN=1a -- csr meta
((rc != 0)) || fail "exit 0"
[[ -d $r/meta-pki.1a.new && ! -e $r/meta-pki ]] || fail "a directory half set is visible: $(ls -A "$r")"
rm "$s/die-chown"
long_ago=202001010000
mkdir -p "$r/agent-pki.old1.new/x" "$r/pki.old2.new" "$r/pki.fresh.new" "$r/other.old.new"
issued meta-etcd 2b
[[ $(mode "$r/meta-pki") == 750 ]] || fail "the next run did not build it whole"
: >"$r/meta-pki/meta.key.old.new"; : >"$r/meta-pki/meta-etcd.key.old.new"; : >"$r/meta-pki/meta.key.fresh.new"
touch -t $long_ago "$r/meta-pki.1a.new" "$r/agent-pki.old1.new" "$r/pki.old2.new" "$r/other.old.new" "$r/meta-pki" \
    "$r/meta-pki/meta.key.old.new" "$r/meta-pki/meta-etcd.key.old.new"
issued meta 3c
[[ ! -e $r/meta-pki.1a.new && ! -e $r/pki.old2.new && ! -e $r/meta-pki/meta.key.old.new ]] || fail "left behind: $(ls -A "$r" "$r/meta-pki")"
[[ -d $r/pki.fresh.new && -d $r/meta-pki && -d $r/other.old.new && -e $r/meta-pki/meta.key.fresh.new && -e $r/meta-pki/meta-etcd.key.old.new ]] ||
    fail "removed too much: $(ls -A "$r" "$r/meta-pki")"
[[ -d $r/agent-pki.old1.new/x ]] || fail "a directory that is not empty was removed"
grep -qF "an old temporary directory left in place" "$s/err" || fail "did not say what it left"

fresh "a pair of the old layout"
mkdir -m 0700 "$r/pki"
for f in meta.crt meta.key meta-etcd.crt meta-etcd.key agent.crt agent.key; do echo old >"$r/pki/$f"; done
pki -- due meta meta-etcd agent io
[[ $rc == 0 && $out == $'meta due\nmeta-etcd due\nagent due\nio absent' ]] || fail "due: $out"
chmod 0300 "$r/pki" # nothing can list it, so that no pattern would match
issued meta 1a
chmod 0700 "$r/pki"
[[ $(ls "$r/pki") == $'agent.crt\nagent.key\nmeta-etcd.crt\nmeta-etcd.key' ]] || fail "in pki: $(ls "$r/pki")"
in_order "rm -f $r/pki/meta.crt" "sync -f $r/meta-pki$" "sync -f $r/pki$"

fresh "files"
pki DATA="$(b64 <"$t/ca.crt")" -- file ca.crt
ok
cmp -s "$r/pki/ca.crt" "$t/ca.crt" || fail "another ca.crt"
[[ $(mode "$r/pki") == 700 && $(mode "$r/pki/ca.crt") == 644 ]] || fail "modes"
uncalled "^- (chown|chmod|sync|mv|find)"
in_order "^locked mkdir -m 0700" "^locked sync $r/pki/ca.crt.[0-9]+.new$" "^locked mv -f $r/pki/ca.crt.[0-9]+.new $r/pki/ca.crt$" "^locked sync -f $r/pki$"
pki DATA="$(echo secret-token | b64)" -- file token.key
ok
[[ $(<"$r/pki/token.key") == secret-token && $(mode "$r/pki/token.key") == 600 ]] || fail "token.key"
! grep -qE "$(echo secret-token | b64)|secret-token" "$s/argv" || fail "the token key is in a command line, which sudo logs"
pki DATA="%%%" -- file ca.crt
refused "not base64"
cmp -s "$r/pki/ca.crt" "$t/ca.crt" || fail "ca.crt changed"
none_new

for bad in "csr ../x" "csr ca.crt" "install nope" "file io.key" "file ../../x" 'csr m\145ta' "due io nope" "csr" "due"; do
    fresh "refused: $bad"
    read -r -a words <<<"$bad"
    pki RUN=1a CERT=eA== DATA=eA== -- "${words[@]//\\/\\}"
    ((rc != 0)) || fail "exit 0"
    [[ -z $(ls -A "$r") && ! -s $s/calls ]] || fail "wrote or ran something: $(head -1 "$s/calls")"
done
for bad in "" "A1" "a-b" "a.b" "a b" $'a\nb' "$(printf '%033d' 0)"; do
    for action in csr install; do
        fresh "$action with RUN='$bad'"
        pki RUN="$bad" CERT=eA== -- $action io
        refused "RUN must be"
        [[ -z $(ls -A "$r") && ! -s $s/calls ]] || fail "wrote something"
    done
done

for words in "csr io" "install io" "file ca.crt" "due io"; do
    fresh "PKI_ROOT without the switch: $words"
    # shellcheck disable=SC2086 # two words
    testmode="" pki RUN=1a CERT=eA== DATA=eA== -- $words
    refused "the real path"
    [[ -z $(ls -A "$r") ]] || fail "wrote in PKI_ROOT"
    uncalled "^- (mkdir|openssl) |^locked"
done

fresh "due"
for name in etcd io admin agent; do issued $name 1a; done
now=$(date +%s)
: >"$s/calls"
pki -- due etcd meta agent
[[ $rc == 0 && $out == $'etcd fresh\nmeta absent\nagent fresh' ]] || fail "a new pair: $out"
uncalled " (flock|mkdir|chmod|chown|mv|rm) "
# 10 days: half of it is 5.
echo $((now + 5 * 86400 - 3600)) >"$s/now"
pki -- due io
[[ $out == "io fresh" ]] || fail "before half its life: $out"
echo $((now + 5 * 86400 + 3600)) >"$s/now"
pki -- due io
[[ $out == "io due" ]] || fail "past half its life: $out"
rm "$s/now"
pki FORCE=1 -- due io meta
[[ $out == $'io due\nmeta absent' ]] || fail "FORCE: $out"
cp "$r/pki/io.crt" "$r/pki/admin.crt"
rm "$r/pki/etcd.key"
echo half >"$r/pki/io.crt"
pki -- due admin etcd io
[[ $out == $'admin due\netcd due\nio due' ]] || fail "a mismatch, a file missing, a file cut short: $out"

# --- meta.sh, driver.yaml ---

fresh "meta.sh up without the new layout"
cat "$scripts/guest/common.sh" "$scripts/guest/meta.sh" | sed "s#/etc/flaminio#$s/etc#g; s#/etc/systemd/system#$s#g" >"$t/meta"
# shellcheck disable=SC2016 # expanded by the stub
for c in systemctl install; do stub "$c" ""; done
chmod +x "$t/bin"/*
meta_up() { rc=0; env PATH="$t/bin:$real" HOME="$t/home" STATE="$s" LISTEN=l ETCD=e TRUST_DOMAIN=lab bash "$t/meta" up >"$s/out" 2>"$s/err" || rc=$?; }
meta_up
refused "make pki-issue"
uncalled "systemctl|install"
[[ ! -e $s/flaminio-meta.service ]] || fail "wrote the unit"
mkdir -p "$s/etc/meta-pki"
: >"$s/etc/meta-pki/meta.crt"; : >"$s/etc/meta-pki/meta-etcd.crt"
what="meta.sh up"
meta_up
ok
unit=$s/flaminio-meta.service
for line in DynamicUser=yes SupplementaryGroups=flaminio-meta-pki NoNewPrivileges=yes ProtectSystem=strict CapabilityBoundingSet=; do
    grep -qxF "$line" "$unit" || fail "the unit has no $line"
done
[[ $(grep '^LoadCredential=' "$unit" | sed 's/.*=\(.*\):.*/\1/' | sort | tr '\n' ' ') == "ca.crt etcd-ca.crt token.key " ]] || fail "credentials: $(grep LoadCredential "$unit")"
for f in "tls-cert $s/etc/meta-pki/meta.crt" "tls-key $s/etc/meta-pki/meta.key" "etcd-cert $s/etc/meta-pki/meta-etcd.crt" "etcd-key $s/etc/meta-pki/meta-etcd.key"; do
    grep -qF -- "--$f " "$unit" || fail "the unit has no --$f"
done

what=driver.yaml
driver=$scripts/../deploy/csi/driver.yaml
[[ $(grep -E 'hostPath: .*type: File' "$driver" | grep -oE '/etc/[^,]*' | sort | tr '\n' ' ') == "/etc/flaminio/kubelet-inventory.json /etc/flaminio/pki/ca.crt " ]] ||
    fail "files mounted: $(grep 'type: File' "$driver")"
grep -qF 'hostPath: {path: /etc/flaminio/agent-pki, type: Directory}' "$driver" || fail "agent-pki is not mounted as a directory"
grep -qF -- '{name: agent-pki, mountPath: /etc/flaminio/agent-pki, readOnly: true}' "$driver" || fail "agent-pki is not read-only at its own path"

# --- lab.sh ---

export LOCAL_STATE_DIR=$t/lab
# shellcheck source=../lib.sh
source "$scripts/lib.sh"
extract() {
    awk -v f="$1() {" '
        index($0, f) == 1 { on = 1; print; if ($0 ~ /}$/) on = 0; next }
        on { print; if ($0 == "}") on = 0 }' "$SCRIPTS/lab.sh"
}
for f in issue put_file identities issue_identity cmd_pki renew_names renew_vm renew_pass pki_renew demo_active kubectl_lab \
    csi_controller_secret renew_controller_secret; do
    # shellcheck source=/dev/null
    source <(extract "$f")
    declare -F "$f" >/dev/null || {
        echo "FAIL: $f not found in lab.sh"
        exit 1
    }
done
export KUBECTL_W="sudo kubectl"
# The fake lab, in the case's directory $w: due.VM what pki.sh due prints there (default: all fresh),
# down.VM ssh fails, drops.VM.NAME it fails at that install, sign-fails.NAME, secret the tls.crt in the
# Secret, file the one on fl-w, no-k8s, api-down. Every call goes to $w/calls.
rec() { echo "$*" >>"$w/calls"; }
run_on_member() {
    local vm=$1 script=${2##*/} action=$3
    shift 3
    [[ ! -e $w/down.$vm ]] || return 255
    rec "$vm $script $action $* ENV ${ENV_VARS:-}"
    case $action in
        due) if [[ -e $w/due.$vm ]]; then cat "$w/due.$vm"; else printf '%s fresh\n' "$@"; fi ;;
        csr) echo "csr of $1" ;;
        install) [[ ! -e $w/drops.$vm.$1 ]] || return 255 ;;
    esac
}
ca_tool() {
    local csr
    csr=$(cat)
    rec "ca_tool $*"
    [[ ! -e $w/sign-fails.${csr##* } ]] || return 1
    echo "certificate"
}
vssh() {
    rec "vssh $*"
    case $2 in
        *"base64 /etc/flaminio/pki/csi-controller.crt"*) if [[ -e $w/no-k8s ]]; then echo none; else fold -w 4 "$w/file"; echo; fi ;;
        *"create secret"*) cp "$w/file" "$w/secret" ;;
    esac
}
kubectl_w() {
    rec "kubectl $*"
    [[ ! -e $w/api-down ]] || return 1
    [[ ! -e $w/secret ]] || cat "$w/secret"
}
phys_snapshot() { rec "snapshot $1"; echo "/app id running since 0"; }
passes=0
sleep() { rec "sleep $1"; passes=$((passes + 1)); ((passes < ${PASSES:-2})) || exit 77; }
mkdir -p "$LOCAL_STATE_DIR/pki/flaminio" "$LOCAL_STATE_DIR/pki/etcd" "$LOCAL_STATE_DIR/fl-c"
touch "$LOCAL_STATE_DIR/pki/flaminio/ca.crt" "$LOCAL_STATE_DIR/pki/etcd/ca.crt" "$LOCAL_STATE_DIR/pki/token.key" \
    "$LOCAL_STATE_DIR/pki/token.key.pub" "$LOCAL_STATE_DIR/fl-c/created"
all="etcd meta-etcd meta io agent admin csi-controller"
# lab WHAT RC SETUP CODE: CODE, as lab.sh would run it, exits RC.
lab() {
    n=$((n + 1)) what=$1 w=$t/lab.$n s=$t/lab.$n
    mkdir "$w"
    : >"$w/calls"
    echo Y2VydA== >"$w/file"
    echo Y2VydA== >"$w/secret"
    rc=0
    (cd "$w" && eval "$3") || fail "setup"
    (set -e; eval "$4") >"$w/out" 2>"$w/err" </dev/null || rc=$?
    [[ $rc == "$2" ]] || fail "exit $rc, want $2: $(tail -2 "$w/err")"
    # Whatever happens, it restarts nothing, and no command line has the controller's key.
    uncalled "restart|rollout|delete|systemctl"
}
said() { grep -qF -- "$1" "$w/err" || fail "did not say '$1': $(tail -2 "$w/err")"; }
called() { grep -qE -- "$1" "$w/calls" || fail "no call '$1'"; }
installs() { grep -oE '^[a-z-]+ pki.sh install [a-z-]+' "$w/calls" | sed 's/ pki.sh install / /' | tr '\n' ';'; }
installed() { [[ $(installs) == "$1" ]] || fail "installed '$(installs)', want '$1'"; }

lab "nothing due" 0 "" "cmd_pki renew"
installed ""
[[ $(grep -c ' pki.sh due ' "$w/calls") == 4 ]] || fail "not one question a VM: $(cat "$w/calls")"
called "^fl-a pki.sh due etcd meta-etcd meta io agent admin ENV FORCE=0$"
called "^fl-b pki.sh due etcd meta-etcd meta io agent ENV"
called "^fl-w pki.sh due etcd meta-etcd meta io admin csi-controller ENV"
called "^fl-c pki.sh due etcd meta-etcd meta io agent ENV"
uncalled "create secret"
lab "two names due" 0 'printf "%s\n" "etcd fresh" "meta-etcd due" "meta fresh" "io due" "agent absent" >due.fl-b' "cmd_pki renew"
installed "fl-b meta-etcd;fl-b io;"
called "^ca_tool sign $LOCAL_STATE_DIR/pki/etcd --id spiffe://$TRUST_DOMAIN/flaminio/node/fl-b/meta --days 30 --client$"
called "^ca_tool sign $LOCAL_STATE_DIR/pki/flaminio --id spiffe://$TRUST_DOMAIN/flaminio/node/fl-b/io --days 30 --server --client --ip $VM_B_WG$"
for name in meta-etcd io; do
    [[ $(grep -E " (csr|install) $name ENV" "$w/calls" | grep -oE 'RUN=[^ ]*' | sort -u | grep -cxE 'RUN=[0-9a-z]{1,32}') == 1 ]] ||
        fail "$name: not one valid RUN for its csr and its install"
done
lab "output that is not an answer" 1 'printf "%s\n" "etcd  due" " io due" "meta due " "agent due; id" "meta-etcd due x" "admin due" "nope due" "../x due" "io fresh" "motd: meta due" >due.fl-b' "cmd_pki renew b"
installed ""
said "fl-b: failed: etcd meta-etcd meta agent"
lab "a VM that cannot be reached" 255 'touch down.fl-b; for v in a c; do echo "io due" | cat - <(printf "%s fresh\n" etcd meta-etcd meta agent admin) >due.fl-$v; done' "cmd_pki renew"
installed "fl-a io;fl-c io;"
said "fl-b: unreachable; not renewed: etcd meta-etcd meta io agent"
due_all='for v in a b c w; do printf "%s due\n" '$all' >due.fl-$v; done'
lab "a connection lost on the way" 255 "$due_all; touch drops.fl-c.meta" "cmd_pki renew c b"
said "fl-c: unreachable; not renewed: meta io agent"
[[ $(installs) == *"fl-b agent;" ]] || fail "fl-b was not renewed"
lab "a signature that fails" 1 "$due_all; touch sign-fails.io" "cmd_pki renew b"
installed "fl-b etcd;fl-b meta-etcd;fl-b meta;fl-b agent;"
said "fl-b: failed: io"
lab "a signature that fails, and a VM that cannot be reached" 1 "$due_all; touch sign-fails.io down.fl-a" "cmd_pki renew a b"
lab "a life" 0 "echo 'admin due' | cat - <(printf '%s fresh\n' etcd meta-etcd meta io agent) >due.fl-a" "CERT_LIFE=30m; FORCE=1 cmd_pki renew a"
called "^ca_tool sign .*/admin/lab --life 30m --client$"
uncalled "--days"
called "^fl-a pki.sh due .* ENV FORCE=1$"

lab "the Secret holds another certificate" 0 "echo b2xk >secret" "cmd_pki renew w"
called '^vssh fl-w sudo kubectl create secret generic -n flaminio-system flaminio-csi-controller-tls --dry-run=client -o yaml --from-file=tls.crt=/etc/flaminio/pki/csi-controller.crt --from-file=tls.key=/etc/flaminio/pki/csi-controller.key '
called '^ *sudo kubectl apply --server-side --force-conflicts -f -$'
lab "no Secret" 0 "rm secret" "cmd_pki renew w"
uncalled "create secret"
lab "no Kubernetes" 0 "touch no-k8s" "cmd_pki renew w"
uncalled "kubectl"
lab "no controller's pair" 0 "printf '%s fresh\n' etcd meta-etcd meta io admin >due.fl-w; echo csi-controller absent >>due.fl-w; echo b2xk >secret" "cmd_pki renew w"
uncalled "kubectl"
lab "an API server that does not answer" 1 "touch api-down" "cmd_pki renew"
said "fl-w: failed: csi-controller(Secret)"
lab "the demo's Secret" 0 "echo b2xk >secret; mkdir -p $LOCAL_STATE_DIR/demo; touch $LOCAL_STATE_DIR/demo/active" "cmd_pki renew w"
said "the demo's Secret"
uncalled "kubectl"
rm "$LOCAL_STATE_DIR/demo/active"

lab "a physical node, named" 0 "printf '%s due\n' io agent >due.rhythm" "cmd_pki renew rhythm"
installed "rhythm io;rhythm agent;"
[[ $(grep -nE '^snapshot|install' "$w/calls" | cut -d' ' -f1 | sed 's/.*://' | tr '\n' ' ') == "snapshot rhythm rhythm snapshot " ]] || fail "not between two snapshots: $(cat "$w/calls")"
called "^ca_tool sign .*/node/rhythm/io --days 30 --server --client --ip $PHYS_A_WG$"
lab "every: a failed pass, then another" 77 "touch down.fl-b" "EVERY=2m cmd_pki renew b a"
[[ $(grep -c '^sleep 120$' "$w/calls") == 2 && $(grep -c '^fl-a pki.sh due' "$w/calls") == 2 ]] || fail "not two passes: $(cat "$w/calls")"
said "this renewal failed (exit 255)"
for bad in 0m 5 1.5h "1h;id" -1h; do
    lab "EVERY=$bad" 1 "" "EVERY='$bad' cmd_pki renew"
    uncalled .
done
lab "a VM it does not know" 1 "" "cmd_pki renew a nope"
uncalled .
lab "no CA" 1 "mv $LOCAL_STATE_DIR/pki/etcd/ca.crt keep" "cmd_pki renew"
said "no lab CAs"
uncalled .
mv "$w/keep" "$LOCAL_STATE_DIR/pki/etcd/ca.crt"

lab "pki issue" 0 "" "cmd_pki issue"
installed "$(for vm in fl-a fl-b fl-w; do for name in $all; do
    [[ $vm:$name != fl-w:agent && $vm:$name != fl-b:admin && $name != csi-controller ]] && printf '%s %s;' $vm "$name"
done; done)"
[[ $(grep -c "pki.sh file " "$w/calls") == 12 ]] || fail "files: $(grep "pki.sh file" "$w/calls")"

((failed == 0)) || exit 1
echo "pki-renew-test: ok"
