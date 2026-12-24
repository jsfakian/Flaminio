#!/usr/bin/env bash
# This node's keys and certificates, under /etc/flaminio (docs/issues/16). Usage:
#   pki.sh csr NAME       RUN: a new key (ECDSA P-256) in NAME.key.RUN.new; prints a CSR for it
#   pki.sh install NAME   RUN, CERT (base64 PEM): puts that key and its certificate in place
#   pki.sh file NAME      replaces a file that is not a pair; its base64 on stdin, then a line ".end"
#   pki.sh due NAME...    a line each, "NAME due|fresh|absent"; FORCE=1: every pair there is due
# Private keys are made here and never leave the node. A pair's two files are replaced by renames
# under one lock, so a process that watches them (ADR 0013) never reads half a file. It restarts
# nothing, and touches nothing outside /etc/flaminio but the group of the table's meta-pki.
export LC_ALL=C

# The only names and files it knows, the only source of a path, and what is made there first.
#   name NAME DIR                       a pair's directory; one not in pki moved from there (#16)
#   file NAME MODE DIR...
#   dir  DIR OWNER:GROUP MODE KEY-MODE  given to what is created; what exists keeps its own
table='
name meta            meta-pki
name meta-etcd       meta-pki
name agent           agent-pki
name io              pki
name etcd            pki
name admin           pki
name csi-controller  pki
file ca.crt      0644 pki
file token.pub   0644 pki
file etcd-ca.crt 0644 pki
file token.key   0600 pki
dir pki       root:root              0700 0600
dir meta-pki  root:flaminio-meta-pki 0750 0640
dir agent-pki root:root              0700 0600
'
# row KIND NAME: the rest of its row.
row() {
    local kind name rest
    while read -r kind name rest; do
        [[ $kind != "$1" || $name != "$2" ]] || { echo "$rest"; return; }
    done <<<"$table"
    return 1
}

# PKI_ROOT replaces /etc/flaminio only under FLAMINIO_SCRIPT_TEST=1 (scripts/tools/pki-renew-test.sh).
root=/etc/flaminio
[[ ${FLAMINIO_SCRIPT_TEST:-0} != 1 ]] || root=${PKI_ROOT:-$root}

# The root shells below take every value as a positional parameter, never in their text, and a
# file's content on stdin: sudo logs its command line, and one of the files is a private key.

# The start of each root shell that writes. $1 is the root.
# shellcheck disable=SC2016 # expanded by the root shell
prelude='
set -eu
LC_ALL=C
export LC_ALL
umask 022
root=$1
shift
group() { case $1 in root:root) ;; *) groupadd -f --system "${1#root:}" ;; esac; }
# make_dir DIR RUN OWNER MODE: never visible half set.
make_dir() {
    [ ! -d "$1" ] || return 0
    group "$3"
    [ ! -d "$1.$2.new" ] || rmdir "$1.$2.new"
    mkdir -m 0700 "$1.$2.new"
    chown "$3" "$1.$2.new"
    [ "$4" = 0700 ] || chmod "$4" "$1.$2.new"
    mv -T "$1.$2.new" "$1"
}
# sweep DIR NAME: what a run that died left of NAME, over an hour ago.
sweep() {
    find "$1" -maxdepth 1 -type f -name "$2.*.new" -mmin +60 -delete ||
        echo "pki.sh: $1: an old .new file left in place" >&2
}
'
# The root and the lock, before it is taken. Another user who could open the lock could hold it for
# ever: it is created 0600, whatever dies where, and an older one is closed to others first.
# shellcheck disable=SC2016 # expanded by the root shell
lock_script='
set -eu
umask 077
script=$1 root=$2
shift 2
mkdir -p -m 0755 -- "$root"
: >>"$root/.pki.lock"
chmod 0600 "$root/.pki.lock"
rc=0
flock -w 60 -E 75 "$root/.pki.lock" sh -c "$script" pki.sh "$root" "$@" || rc=$?
[ "$rc" != 75 ] || echo "pki.sh: another run has held $root/.pki.lock for 60 seconds: nothing done (sudo fuser -v $root/.pki.lock)" >&2
exit "$rc"
'
# locked SCRIPT ARGS...: a root shell that holds the lock.
locked() { sudo sh -c "$lock_script" pki.sh "$prelude$1" "$root" "${@:2}"; }

# shellcheck disable=SC2016 # expanded by the root shell
csr_script='
name=$1 dir=$root/$2 run=$3 owner=$4 mode=$5
make_dir "$dir" "$run" "$owner" "$mode"
umask 077
key=$dir/$name.key.$run.new
openssl ecparam -name prime256v1 -genkey -noout | openssl pkcs8 -topk8 -nocrypt -out "$key"
openssl req -new -key "$key" -subj "/CN=$name"
'

# A dropped connection cannot stop it between two renames.
# shellcheck disable=SC2016 # expanded by the root shell
install_script='
trap "" HUP PIPE
name=$1 sub=$2 dir=$root/$2 run=$3 owner=$4 mode=$5 key_mode=$6
shift 6
make_dir "$dir" "$run" "$owner" "$mode"
key=$dir/$name.key crt=$dir/$name.crt
cat >"$crt.$run.new"
ours=$(openssl pkey -in "$key.$run.new" -pubout 2>/dev/null) || ours=
theirs=$(openssl x509 -in "$crt.$run.new" -noout -pubkey 2>/dev/null) || theirs=
if [ -z "$ours" ] || [ "$ours" != "$theirs" ]; then
    rm -f "$key.$run.new" "$crt.$run.new"
    echo "refused: certificate and key do not match" >&2
    exit 1
fi
if [ -e "$key" ]; then
    s=$(stat -L -c "%u %g %a" "$key" 2>/dev/null) || s=$(stat -L -f "%u %g %Lp" "$key")
    key_mode=${s##* }
    s=${s% *}
    owner=${s% *}:${s#* }
else
    group "$owner"
fi
chown "$owner" "$key.$run.new"
chmod "$key_mode" "$key.$run.new"
sync "$key.$run.new" "$crt.$run.new"
mv -f "$key.$run.new" "$key"
mv -f "$crt.$run.new" "$crt"
moved=
if [ "$sub" != pki ]; then
    if [ -e "$root/pki/$name.crt" ] || [ -e "$root/pki/$name.key" ]; then moved=1; fi
    rm -f "$root/pki/$name.crt" "$root/pki/$name.key"
fi
sync -f "$dir"
[ -z "$moved" ] || sync -f "$root/pki"
sweep "$dir" "$name"
# The arguments left: every directory of the table. rmdir refuses one that is not empty.
for d; do
    find "$root" -maxdepth 1 -type d -name "$d.[0-9a-z]*.new" -mmin +60 -exec rmdir {} + ||
        echo "pki.sh: $root: an old temporary directory left in place" >&2
done
'

# shellcheck disable=SC2016 # expanded by the root shell
file_script='
name=$1 dir=$root/$2 owner=$3 mode=$4 file_mode=$5
make_dir "$dir" "$$" "$owner" "$mode"
new=$dir/$name.$$.new
(umask 077 && cat >"$new")
chmod "$file_mode" "$new"
sync "$new"
mv -f "$new" "$dir/$name"
sync -f "$dir"
sweep "$dir" "$name"
'

# It writes nothing and takes no lock: a pair read between two renames is renewed once more, at worst.
# shellcheck disable=SC2016 # expanded by the root shell
due_script='
LC_ALL=C
export LC_ALL
root=$1 force=$2
shift 2
now=$(date +%s)
# when CERT -startdate|-enddate: in seconds. ISO 8601 if this openssl prints it, which every date -d
# reads; else its own format, by a GNU or a BSD date.
when() {
    at=$(openssl x509 -in "$1" -noout "$2" -dateopt iso_8601 2>/dev/null) && date -u -d "${at#*=}" +%s 2>/dev/null && return
    at=$(openssl x509 -in "$1" -noout "$2") || return
    date -u -d "${at#*=}" +%s 2>/dev/null || date -j -u -f "%b %e %T %Y %Z" "${at#*=}" +%s 2>/dev/null
}
# A pair that is readable, matches, and has half its life left.
fresh() {
    ours=$(openssl pkey -in "$2" -pubout 2>/dev/null) || return 1
    theirs=$(openssl x509 -in "$1" -noout -pubkey 2>/dev/null) || return 1
    [ -n "$ours" ] && [ "$ours" = "$theirs" ] || return 1
    from=$(when "$1" -startdate) && to=$(when "$1" -enddate) || return 1
    [ "$now" -le $((from + (to - from) / 2)) ]
}
while [ $# -gt 0 ]; do
    name=$1 pair=$root/$2/$1 old=$root/pki/$1
    shift 2
    if [ ! -e "$pair.crt" ] && [ ! -e "$pair.key" ]; then
        # Only a name that moved can have a pair at the old path here.
        if [ -e "$old.crt" ] || [ -e "$old.key" ]; then echo "$name due"; else echo "$name absent"; fi
    elif [ "$force" != 1 ] && fresh "$pair.crt" "$pair.key"; then
        echo "$name fresh"
    else
        echo "$name due"
    fi
done
'

# For csr and install: the name's directory and what its row says, in dir, owner, mode, key_mode.
pair() {
    dir=$(row name "$1") || die "unknown name '$1'"
    [[ ${RUN:-} =~ ^[0-9a-z]{1,32}$ ]] || die "RUN must be 1 to 32 of 0-9 and a-z"
    read -r owner mode key_mode <<<"$(row dir "$dir")"
}

action=${1:-} name=${2:-}
case $action in
    csr)
        pair "$name"
        locked "$csr_script" "$name" "$dir" "$RUN" "$owner" "$mode"
        ;;
    install)
        pair "$name"
        printf '%s' "${CERT:?}" | base64 -d >/dev/null || die "CERT is not base64"
        mapfile -t dirs < <(awk '$1 == "dir" { print $2 }' <<<"$table")
        printf '%s' "$CERT" | base64 -d |
            locked "$install_script" "$name" "$dir" "$RUN" "$owner" "$mode" "$key_mode" "${dirs[@]}"
        ;;
    file)
        rest=$(row file "$name") || die "unknown file '$name'"
        # On stdin, for a command line can be read by others; the last line, which is not base64, tells
        # it from one cut short.
        data=$(cat)
        [[ $data != .end ]] || die "$name is empty: nothing changed"
        [[ $data == *$'\n.end' ]] || die "$name was cut short on its way: nothing changed"
        data=${data%$'\n.end'}
        printf '%s' "$data" | base64 -d >/dev/null || die "$name is not base64"
        read -r file_mode rest <<<"$rest"
        for dir in $rest; do
            read -r owner mode _ <<<"$(row dir "$dir")"
            printf '%s' "$data" | base64 -d | locked "$file_script" "$name" "$dir" "$owner" "$mode" "$file_mode"
        done
        ;;
    due)
        shift
        (($# > 0)) || die "usage: pki.sh due NAME..."
        force=0 pairs=()
        [[ ${FORCE:-0} != 1 ]] || force=1
        for name; do
            dir=$(row name "$name") || die "unknown name '$name'"
            pairs+=("$name" "$dir")
        done
        sudo sh -c "$due_script" pki.sh "$root" "$force" "${pairs[@]}"
        ;;
    *) die "usage: pki.sh csr|install|file NAME, or due NAME..." ;;
esac
