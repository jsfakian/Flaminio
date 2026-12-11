#!/usr/bin/env bash
# Checks what can be checked of scripts/dev/csi-admission-test.sh (issue #79, 79-U7b-L-*)
# without Docker and without running it: with stubbed tools it refuses a host without docker,
# openssl or python3, a remote daemon (DOCKER_HOST or the current context not a unix socket)
# and an unreachable one, before any other docker call, printing the error once; past the
# guards (a stubbed docker that fails everything but `docker info` and `docker context
# inspect`) every docker call names only this run's containers and network; it uses only the
# docker subcommands listed below, each on this run's objects; its images are pinned by
# digest, its containers and network carry its run id and run unprivileged, the API server is
# published on 127.0.0.1 only, kubectl runs only with the scratch kubeconfig, home and cache;
# the EXIT trap is set before the scratch directory exists; and nothing runs it but its own
# make target. Run by `make lint`.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
HARNESS=$ROOT/scripts/dev/csi-admission-test.sh
failed=0
fail() {
    echo "FAIL: $*"
    failed=1
}
ok() { echo "ok: $*"; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# docker: `info` exits FAKE_DOCKER_INFO (default 0); `context inspect` prints
# FAKE_DOCKER_ENDPOINT (default the local socket); both are logged in PROBE_LOG; anything else
# is logged in DOCKER_LOG and fails with 97. openssl and python3 must not be reached in these
# runs.
stub=$work/bin
mkdir "$stub"
cat >"$stub/docker" <<'EOF'
#!/bin/sh
if [ "$1" = info ]; then
    echo info >>"$PROBE_LOG"
    exit "${FAKE_DOCKER_INFO:-0}"
fi
if [ "$1 $2" = "context inspect" ]; then
    echo context >>"$PROBE_LOG"
    echo "${FAKE_DOCKER_ENDPOINT:-unix:///var/run/docker.sock}"
    exit 0
fi
printf '%s\n' "$*" >>"$DOCKER_LOG"
echo "REACHED-docker $*" >&2
exit 97
EOF
for tool in openssl python3; do
    printf '#!/bin/sh\necho "REACHED-%s $*" >&2\nexit 97\n' "$tool" >"$stub/$tool"
done
chmod +x "$stub"/*
bash=$(command -v bash)

# run PATH [ENV...]: runs the harness with PATH and ENV; sets out and rc.
run() {
    local path=$1
    shift
    : >"$work/docker.log"
    : >"$work/probe.log"
    rc=0
    out=$(env -u DOCKER_HOST -u DOCKER_CONTEXT PATH="$path" DOCKER_LOG="$work/docker.log" PROBE_LOG="$work/probe.log" "$@" "$bash" "$HARNESS" 2>&1) || rc=$?
}

# Missing tools: each PATH has the stubs but one.
for tool in docker openssl python3; do
    mkdir "$work/no-$tool"
    for t in docker openssl python3; do
        [ "$t" = "$tool" ] || ln -s "$stub/$t" "$work/no-$tool/$t"
    done
    run "$work/no-$tool"
    if [ "$rc" -eq 1 ] && [ "$(grep -cF "needs $tool" <<<"$out")" -eq 1 ] && ! grep -q REACHED <<<"$out" && [ ! -s "$work/docker.log" ]; then
        ok "refuses a host without $tool"
    else
        fail "without $tool (exit $rc): $out"
    fi
done

run "$stub:$PATH" FAKE_DOCKER_INFO=1
if [ "$rc" -eq 1 ] && [ "$(grep -cF "refused: no reachable Docker daemon" <<<"$out")" -eq 1 ] && ! grep -q REACHED <<<"$out" && [ ! -s "$work/docker.log" ]; then
    ok "refuses an unreachable Docker daemon before any other docker call"
else
    fail "unreachable daemon (exit $rc): $out"
fi

# A remote daemon: refused before `docker info` or any other docker call.
for env in DOCKER_HOST=tcp://192.0.2.1:2376 DOCKER_HOST=ssh://user@192.0.2.1 FAKE_DOCKER_ENDPOINT=tcp://192.0.2.1:2376 \
    FAKE_DOCKER_ENDPOINT=ssh://user@192.0.2.1; do
    run "$stub:$PATH" "$env"
    if [ "$rc" -eq 1 ] && [ "$(grep -c "refused: .* is not a local unix socket" <<<"$out")" -eq 1 ] &&
        ! grep -qx info "$work/probe.log" && ! grep -q REACHED <<<"$out" && [ ! -s "$work/docker.log" ]; then
        ok "refuses a remote daemon ($env) before any other docker call"
    else
        fail "remote daemon $env (exit $rc): $out"
    fi
done
run "$stub:$PATH" DOCKER_HOST=unix:///run/user/1000/docker.sock FAKE_DOCKER_INFO=1
if [ "$rc" -eq 1 ] && grep -qF "refused: no reachable Docker daemon" <<<"$out" && ! grep -qx context "$work/probe.log"; then
    ok "a local DOCKER_HOST socket passes the remote check (the context is not consulted)"
else
    fail "local DOCKER_HOST (exit $rc): $out"
fi

# Past the guards: the first docker call fails, the run stops and cleans up. Every docker
# call that names a container or network names this run's.
run "$stub:$PATH"
names=$(grep -oE 'flaminio-csi-admission-test-[0-9a-f]{8}' "$work/docker.log" | sort -u || true)
if [ "$rc" -eq 1 ] && grep -qF "cannot pull registry.k8s.io/kube-apiserver:v1.35.0@sha256:" <<<"$out" &&
    [ "$(head -1 "$work/docker.log")" = "image inspect $(sed -n 's/^APISERVER_IMAGE=//p' "$HARNESS")" ] &&
    [ "$(wc -l <<<"$names")" -eq 1 ] && [ -n "$names" ]; then
    ok "past the guards it stops at the first failed docker call"
else
    fail "past the guards (exit $rc): $out"
fi
image=$(sed -n 's/^APISERVER_IMAGE=//p' "$HARNESS")
bad=$(grep -vxF -e "image inspect $image" -e "pull -q $image" -e "container inspect ${names}-apiserver" \
    -e "rm -f -v ${names}-kcm" -e "rm -f -v ${names}-apiserver" -e "rm -f -v ${names}-etcd" -e "rm -f -v ${names}-kubectl" \
    -e "network rm ${names}" -e "ps -a -q --filter label=flaminio.admission-test=${names}" \
    -e "network ls -q --filter name=^${names}\$" "$work/docker.log" || true)
if [ -z "$bad" ] && grep -qxE "network rm ${names}" "$work/docker.log" && grep -qxE "rm -f -v ${names}-apiserver" "$work/docker.log"; then
    ok "cleanup removes only this run's containers and network"
else
    fail "docker calls outside this run's names: ${bad:-no cleanup}"
fi

# The script's own text.
code=$(grep -vE '^[[:space:]]*#' "$HARNESS")
for v in APISERVER_IMAGE KCM_IMAGE ETCD_IMAGE KUBECTL_IMAGE; do
    if grep -qE "^$v=registry\.k8s\.io/[a-z-]+:[^@ ]+@sha256:[0-9a-f]{64}$" "$HARNESS"; then
        ok "$v is pinned by digest"
    else
        fail "$v is not pinned by digest"
    fi
done
if grep -qE '^APISERVER_IMAGE=registry\.k8s\.io/kube-apiserver:v1\.35\.0@' "$HARNESS" &&
    grep -qE '^KCM_IMAGE=registry\.k8s\.io/kube-controller-manager:v1\.35\.0@' "$HARNESS"; then
    ok "the API server and controller manager are v1.35.0"
else
    fail "the API server or controller manager is not v1.35.0"
fi
bad=$(grep -E 'docker (run|create|network create)' <<<"$code" | grep -vF -e '--name "$RUN-' -e 'network create --label "flaminio.admission-test=$RUN" "$RUN"' || true)
unlabelled=$(grep -E 'docker (run|create) ' <<<"$code" | grep -vF 'label "flaminio.admission-test=$RUN"' || true)
if [ -z "$bad" ] && [ -z "$unlabelled" ] && grep -qF 'RUN=flaminio-csi-admission-test-$(od -An -N4 -tx1 /dev/urandom' "$HARNESS"; then
    ok "every container and the network are named and labelled with the random run id"
else
    fail "unnamed or unlabelled docker objects: $bad $unlabelled"
fi
# The docker subcommands it may use, each only on this run's objects or pinned images.
allowed=" info|context inspect|image inspect|pull|create|cp|rm|run|network create|network rm|network ls|ps|container inspect|inspect|logs|port "
# docker in a command position: at the start of a line or after ;, &, | or (.
used=$(grep -oE '(^|[;&|(])[[:space:]]*docker( (image|network|container|context) [a-z]+| [a-z]+)' <<<"$code" | sed -E 's/^.*docker //' | sort -u)
other=$(while read -r c; do [[ $allowed == *"|$c|"* || $allowed == *" $c|"* || $allowed == *"|$c "* ]] || echo "$c"; done <<<"$used")
bare=$(grep -E '(^|[;&|(])[[:space:]]*docker([[:space:]]*$|[[:space:]]+[^a-z[:space:]]|[^a-z[:space:]])' <<<"$code" || true)
if [ -n "$used" ] && [ -z "$other" ] && [ -z "$bare" ]; then
    ok "it uses only the whitelisted docker subcommands"
else
    fail "docker subcommands outside the whitelist: $other $bare"
fi
# shape PATTERN TEXT: every line with `docker PATTERN` matches TEXT (a fixed string).
shape() {
    local lines
    lines=$(grep -E "(^|[^[:alnum:]_.-])docker $1( |\$)" <<<"$code" || true)
    [ -n "$lines" ] && ! grep -qvF -e "$2" <<<"$lines"
}
rm_bad=$(grep -E '(^|[^[:alnum:]_.-])docker rm ' <<<"$code" | grep -vF -e 'docker rm -f -v "$c"' -e 'docker rm -f -v "$RUN-kubectl"' || true)
if [ -z "$rm_bad" ] && grep -qxF '    for c in "$RUN-kcm" "$RUN-apiserver" "$RUN-etcd" "$RUN-kubectl"; do' "$HARNESS" &&
    shape ps 'docker ps -a -q --filter "label=flaminio.admission-test=$RUN"' &&
    shape 'network ls' 'docker network ls -q --filter "name=^$RUN\$"' &&
    shape 'network rm' 'docker network rm "$RUN" ' &&
    shape 'network create' 'docker network create --label "flaminio.admission-test=$RUN" "$RUN" ' &&
    shape cp 'docker cp -L "$RUN-kubectl:/bin/kubectl" "$KUBECTL" ' &&
    shape 'image inspect' '"$image"' && shape pull 'docker pull -q "$image"' &&
    grep -qxF 'for image in "$APISERVER_IMAGE" "$ETCD_IMAGE" "$KCM_IMAGE" "$KUBECTL_IMAGE"; do' "$HARNESS" &&
    shape 'container inspect' '"$RUN-' && shape inspect '"$RUN-' && shape logs '"$RUN-' && shape port '"$RUN-'; then
    ok "each docker subcommand names only this run's objects or the pinned images"
else
    fail "a docker call names something else: $rm_bad"
fi
# Each container runs as the invoking user with every capability dropped; all but the API
# server (whose binary's file capability needs NET_BIND_SERVICE) without privilege escalation.
runs=$(grep -E '(^|[^[:alnum:]_.-])docker run ' <<<"$code" || true)
if [ "$(wc -l <<<"$runs")" -eq 3 ] &&
    ! grep -qvE '"\$\{(HARDEN|APISERVER_HARDEN)\[@\]\}"' <<<"$runs" &&
    [ "$(grep -c APISERVER_HARDEN <<<"$runs")" -eq 1 ] && grep -qF -- '--name "$RUN-apiserver"' <<<"$(grep APISERVER_HARDEN <<<"$runs")" &&
    grep -qxF 'HARDEN=(--user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges)' "$HARNESS" &&
    grep -qxF 'APISERVER_HARDEN=(--user "$(id -u):$(id -g)" --cap-drop ALL --cap-add NET_BIND_SERVICE)' "$HARNESS" &&
    ! grep -qE -- '--privileged|--cap-add [^N]|--security-opt (seccomp|apparmor)[=:]unconfined' <<<"$code"; then
    ok "every container runs unprivileged as the invoking user"
else
    fail "a container without the hardening options: $runs"
fi
publish=$(grep -oE -- '(-p|--publish)[ =][0-9.:]+' <<<"$code" || true)
if [ "$publish" = "-p 127.0.0.1::6443" ] && ! grep -qE -- '(^|[[:space:]])(-P|--publish-all)([[:space:]]|$)' <<<"$code"; then
    ok "only the API server is published, on 127.0.0.1"
else
    fail "published ports: $publish"
fi
bare=$(grep -nE '(^|[[:space:];|&(])kubectl([[:space:]]|$)' <<<"$code" || true)
kline='k() { HOME=$work/home "$KUBECTL" --kubeconfig "$KCFG" --cache-dir "$work/cache" --request-timeout=30s "$@"; }'
uses=$(grep -F '"$KUBECTL"' <<<"$code" | grep -vxF -e "$kline" \
    -e 'docker cp -L "$RUN-kubectl:/bin/kubectl" "$KUBECTL" >/dev/null' || true)
if [ -z "$bare" ] && [ -z "$uses" ] && grep -qxF "$kline" "$HARNESS" &&
    grep -qxF 'export KUBECONFIG=$KCFG' "$HARNESS" && grep -qxF 'KCFG=$work/kubeconfig' "$HARNESS" &&
    grep -qxF 'mkdir "$work/home" "$work/cache"' "$HARNESS" && ! grep -qE 'KUBECACHEDIR|/\.kube' <<<"$code"; then
    ok "kubectl runs only with the scratch kubeconfig, home and discovery cache"
else
    fail "kubectl outside k(): $bare $uses"
fi
# The EXIT trap is set before the scratch directory exists, and HUP, INT and TERM end the run
# through it.
trap_line=$(grep -nxF 'trap cleanup EXIT' "$HARNESS" | cut -d: -f1 || true)
mktemp_line=$(grep -nE '^work=\$\(mktemp ' "$HARNESS" | cut -d: -f1 || true)
if [ -n "$trap_line" ] && [ -n "$mktemp_line" ] && [ "$trap_line" -lt "$mktemp_line" ] &&
    grep -qxF '[[ -z $work ]] || rm -rf -- "$work"' <<<"$(sed 's/^ *//' "$HARNESS")" &&
    grep -qxF "trap 'exit 129' HUP" "$HARNESS" && grep -qxF "trap 'exit 130' INT" "$HARNESS" &&
    grep -qxF "trap 'exit 143' TERM" "$HARNESS"; then
    ok "the EXIT trap precedes the scratch directory; HUP, INT and TERM are trapped"
else
    fail "trap order or signals (trap line ${trap_line:-none}, mktemp line ${mktemp_line:-none})"
fi

# Nothing but its make target runs the harness: not `make test`, CI, the lab or a script test.
callers=$(grep -rlF "csi-admission-test.sh" "$ROOT/Makefile" "$ROOT/scripts" "$ROOT/.github" 2>/dev/null |
    grep -v -e "/scripts/tools/csi-admission-test-guards-test.sh$" -e "/scripts/dev/csi-admission-test.sh$" || true)
if [ "$callers" = "$ROOT/Makefile" ] && [ "$(grep -c 'scripts/dev/csi-admission-test.sh' "$ROOT/Makefile")" -eq 1 ] &&
    grep -qE '^csi-admission-test: ' "$ROOT/Makefile" &&
    ! grep -qE '^(test|check|lint|race|hygiene|contracts):.*csi-admission-test' "$ROOT/Makefile"; then
    ok "only make csi-admission-test runs the harness"
else
    fail "harness callers: $callers"
fi

exit "$failed"
