#!/usr/bin/env bash
# Checks scripts/guest/node.sh offline: its detach, delete, list, copies and maintenance, and the scrub's
# settings of its up (docs/issues/46; the rest of the scrub: scrub-test.sh). It runs as
# run_on_vm runs it, common.sh first, with sudo and systemctl stubbed, and the control socket
# answered by a fake server. Run by `make lint`.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
    echo "node-scripts-test: needs bash >= 4.4 (found $BASH_VERSION); skipped"
    exit 0
fi
set -uo pipefail
guest=$(cd "$(dirname "${BASH_SOURCE[0]}")/../guest" && pwd)
# A short path: a Unix socket's path is limited to 104 bytes on macOS.
t=$(mktemp -d /tmp/fl14.XXXXXX)
server=""
trap '[[ -z $server ]] || kill "$server" 2>/dev/null; rm -rf "${t:?}"' EXIT
mkdir -p "$t/bin" "$t/dev"
failed=0
n=0

# Stubs, answering from the case's state directory, STATE. sudo runs its command.
cat >"$t/bin/sudo" <<'STUB'
#!/usr/bin/env bash
exec "$@"
STUB
cat >"$t/bin/systemctl" <<'STUB'
#!/usr/bin/env bash
case "$*" in
    "is-active --quiet flaminio-node") [[ $(cat "$STATE/active") == active ]] ;;
    "reset-failed flaminio-node") [[ $(cat "$STATE/active") == failed ]] && echo inactive >"$STATE/active" ;;
    *) echo "systemctl stub: $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$t/bin"/*

# The control socket: each connection gets the first of the case's answers left, the last one
# repeated, and is logged.
python3 - "$t/sock" "$t/current" <<'PY' &
import socket, sys
path, current = sys.argv[1], sys.argv[2]
srv = socket.socket(socket.AF_UNIX)
srv.bind(path)
srv.listen(8)
while True:
    conn, _ = srv.accept()
    state = open(current).read().strip()
    with conn, conn.makefile("rw") as f:
        line = f.readline().strip()
        with open(state + "/socket.log", "a") as log:
            log.write(line + "\n")
        with open(state + "/answers") as a:
            answers = a.read().splitlines()
        if len(answers) > 1:
            with open(state + "/answers", "w") as a:
                a.write("\n".join(answers[1:]) + "\n")
        f.write((answers[0] if answers else "error: no answer") + "\n")
        f.flush()
PY
server=$!
for _ in $(seq 50); do
    [[ -S $t/sock ]] && break
    sleep 0.1
done

# A new case: a running node.
fresh() {
    n=$((n + 1))
    s=$t/state.$n
    mkdir "$s"
    echo "$s" >"$t/current"
    echo active >"$s/active"
    echo "ok 2 replicas deleted" >"$s/answers"
}

# guest SCRIPT ARGS...: runs a guest script as run_on_vm does; its exit status in rc, its
# output in out.
guest() {
    local script=$1
    shift
    cat "$guest/common.sh" "$guest/$script" >"$t/script"
    rc=0
    out=$(env PATH="$t/bin:$PATH" STATE="$s" FLAMINIO_SCRIPT_TEST="${testmode-1}" CONTROL_SOCKET="$t/sock" VOLUME="${vol-v}" \
        bash "$t/script" "$@" 2>"$t/err") || rc=$?
}

# want WHAT RC OUT: the last guest run exited RC and printed OUT.
want() {
    if [[ $rc != "$2" || $out != "$3" ]]; then
        echo "FAIL: $1: exit $rc, printed '$out'; want exit $2, '$3' ($(tail -1 "$t/err"))"
        failed=1
    fi
}

# logged WHAT FILE PATTERN [no]: the case's FILE has a line matching PATTERN (or none, with "no").
logged() {
    local found=0
    grep -qE -- "$3" "$s/$2" 2>/dev/null && found=1
    if [[ ${4:-} == no ]] && ((found)); then
        echo "FAIL: $1: $2 has '$3'"
        failed=1
    elif [[ ${4:-} != no ]] && ((!found)); then
        echo "FAIL: $1: $2 has no '$3'"
        failed=1
    fi
}

# node.sh detach and delete: one line on stdout, distinct exits.
fresh && echo "ok detached v" >"$s/answers" && guest node.sh detach && want "detach" 0 detached
logged "detach" socket.log "^detach v$"
fresh && echo "error: v is not attached here" >"$s/answers" && guest node.sh detach && want "detach, not attached" 0 "not attached"
fresh && echo inactive >"$s/active" && guest node.sh detach && want "detach, unit inactive" 3 "not running"
logged "detach, unit inactive" socket.log . no
fresh && echo "error: the node is shutting down" >"$s/answers" && guest node.sh detach && want "detach, an error" 1 ""
fresh && echo "ok limit 8 v running" >"$s/answers" && guest node.sh list && want "list" 0 "ok limit 8 v running"
logged "list" socket.log "^list$"
fresh && echo inactive >"$s/active" && guest node.sh list && want "list, unit inactive" 3 "not running"
uuid=0a1b2c3d-0000-4000-8000-000000000001
fresh && echo "ok $uuid:0:7 $uuid:1:9" >"$s/answers" && guest node.sh copies && want "copies" 0 "ok $uuid:0:7 $uuid:1:9"
logged "copies" socket.log "^copies$"
fresh && echo ok >"$s/answers" && guest node.sh copies w && want "copies of a volume, none" 0 ok
logged "copies of a volume" socket.log "^copies w$"
fresh && echo inactive >"$s/active" && guest node.sh copies w && want "copies, unit inactive" 3 "not running"
for answer in "error: the copies take over 1 bytes: name a volume" "" okay; do
    fresh && echo "$answer" >"$s/answers" && guest node.sh copies && want "copies, the answer '$answer'" 1 ""
done
for bad in "v x" "v;id" "-v" "v
delete w"; do
    fresh && guest node.sh copies "$bad" && want "copies of '$bad'" 1 ""
    logged "copies of '$bad'" socket.log . no
done
fresh && echo "ok limit 2 v running 7" >"$s/answers" && guest node.sh maintenance && want "maintenance" 0 "ok limit 2 v running 7"
logged "maintenance" socket.log "^maintenance$"
fresh && echo inactive >"$s/active" && guest node.sh maintenance && want "maintenance, unit inactive" 3 "not running"
fresh && echo "ok 3 replicas deleted" >"$s/answers" && guest node.sh delete && want "delete" 0 "deleted 3"
logged "delete" socket.log "^delete v$"
fresh && echo inactive >"$s/active" && guest node.sh delete && want "delete, unit inactive" 3 "not running"
logged "delete, unit inactive" socket.log . no
fresh && echo "error: no answer within 30 s" >"$s/answers" && guest node.sh delete && want "delete, an error" 1 ""
fresh && echo "ok" >"$s/answers" && guest node.sh delete && want "delete, an answer without a count" 1 ""

# The override of the socket holds only under FLAMINIO_SCRIPT_TEST=1.
fresh && testmode="" guest node.sh delete && want "node.sh delete, CONTROL_SOCKET without the switch" 1 ""
logged "node.sh delete, CONTROL_SOCKET without the switch" socket.log . no
# node.sh: VOLUME is an id.
for bad in "v x" "v;id" "v
detach w"; do
    for step in detach delete; do
        fresh && vol=$bad guest node.sh "$step" && want "node.sh $step, the volume '$bad'" 1 ""
        logged "node.sh $step, the volume '$bad'" socket.log . no
    done
done
# node.sh up: the scrub's settings reach the daemon, and a bad one stops before anything is stopped or started.
mkdir -p "$t/home/flaminio/dataplane/target/release"
cat >"$t/bin/systemd-run" <<'STUB'
#!/usr/bin/env bash
[[ $(cat "$STATE/active") != failed ]] || { echo "Failed to start transient service unit: Unit flaminio-node.service was already loaded or has a fragment file." >&2; exit 1; }
echo "$*" >"$STATE/started"
echo active >"$STATE/active"
STUB
printf '#!/usr/bin/env bash\n' | tee "$t/bin/modprobe" >"$t/home/flaminio/dataplane/target/release/flaminio-io"
printf '#!/usr/bin/env bash\necho serving replicas\n' >"$t/bin/journalctl"
chmod +x "$t/bin"/* "$t/home/flaminio/dataplane/target/release/flaminio-io"
up() { # RATE PERIOD
    fresh
    echo "${was:-inactive}" >"$s/active"
    HOME="$t/home" NODE=fl-a LISTEN=x META=x TRUST_DOMAIN=x DEVICE=/dev/x SCRUB_RATE_MIB=$1 SCRUB_PERIOD_HOURS=$2 guest node.sh up
}
up "" "" && want "up" 0 ""
logged "up" started "^--quiet --unit=flaminio-node .* node --device /dev/x"
logged "up" started scrub no
was=failed up "" "" && want "up, after a crash" 0 ""
logged "up, after a crash" started "^--quiet --unit=flaminio-node "
for set in "1 1" "1024 87600" "64 off"; do
    up "${set% *}" "${set#* }" && want "up, the scrub '$set'" 0 ""
    logged "up, the scrub '$set'" started " --scrub-rate-mib ${set% *} --scrub-period-hours ${set#* }( |$)"
done
for set in "0 1" "1025 1" "01 1" "off 1" "1.5 1" "9999999999999999999999 1" "1 0" "1 87601" "1 on" "1 -1" "1 08" "1;id 1"; do
    up "${set% *}" "${set#* }" && want "up, the scrub '$set'" 1 ""
    grep -q "must be 1 to" "$t/err" || { echo "FAIL: up, the scrub '$set': $(tail -1 "$t/err")"; failed=1; }
    logged "up, the scrub '$set'" started . no
done
((failed == 0)) || exit 1
echo "node-scripts-test: ok"
