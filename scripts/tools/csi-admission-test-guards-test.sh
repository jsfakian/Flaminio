#!/usr/bin/env bash
# Checks what can be checked of scripts/dev/csi-admission-test.sh (issue #79, 79-U7b-L-*)
# without Docker and without running it: with stubbed tools it refuses a host without docker,
# openssl or python3, and one whose Docker daemon is unreachable, before any other docker
# call; past the guards (a stubbed docker that fails everything but `docker info`) every
# docker call names only this run's containers and network; its images are pinned by digest,
# its containers and network carry its run id, the API server is published on 127.0.0.1
# only, kubectl runs only with the scratch kubeconfig; and nothing runs it but its own make
# target. Run by `make lint`.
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

# docker: `info` exits FAKE_DOCKER_INFO (default 0); anything else is logged and fails with
# 97. openssl and python3 must not be reached in these runs.
stub=$work/bin
mkdir "$stub"
cat >"$stub/docker" <<'EOF'
#!/bin/sh
if [ "$1" = info ]; then exit "${FAKE_DOCKER_INFO:-0}"; fi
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
    rc=0
    out=$(env PATH="$path" DOCKER_LOG="$work/docker.log" "$@" "$bash" "$HARNESS" 2>&1) || rc=$?
}

# Missing tools: each PATH has the stubs but one.
for tool in docker openssl python3; do
    mkdir "$work/no-$tool"
    for t in docker openssl python3; do
        [ "$t" = "$tool" ] || ln -s "$stub/$t" "$work/no-$tool/$t"
    done
    run "$work/no-$tool"
    if [ "$rc" -eq 1 ] && grep -qF "needs $tool" <<<"$out" && ! grep -q REACHED <<<"$out" && [ ! -s "$work/docker.log" ]; then
        ok "refuses a host without $tool"
    else
        fail "without $tool (exit $rc): $out"
    fi
done

run "$stub:$PATH" FAKE_DOCKER_INFO=1
if [ "$rc" -eq 1 ] && grep -qF "refused: no reachable Docker daemon" <<<"$out" && ! grep -q REACHED <<<"$out" && [ ! -s "$work/docker.log" ]; then
    ok "refuses an unreachable Docker daemon before any other docker call"
else
    fail "unreachable daemon (exit $rc): $out"
fi

# Past the guards: the first docker call fails, the run stops and cleans up. Every docker
# call that names a container or network names this run's.
run "$stub:$PATH"
names=$(grep -oE 'flaminio-csi-admission-test-[0-9a-f]{8}' "$work/docker.log" | sort -u)
if [ "$rc" -eq 1 ] && grep -qF "cannot pull registry.k8s.io/kube-apiserver:v1.35.0@sha256:" <<<"$out" &&
    [ "$(head -1 "$work/docker.log")" = "image inspect $(sed -n 's/^APISERVER_IMAGE=//p' "$HARNESS")" ] &&
    [ "$(wc -l <<<"$names")" -eq 1 ] && [ -n "$names" ]; then
    ok "past the guards it stops at the first failed docker call"
else
    fail "past the guards (exit $rc): $out"
fi
bad=$(grep -E '^(rm|network rm|container inspect|logs|run|create|network create|cp)( |$)' "$work/docker.log" |
    grep -vE "^(rm -f -v ${names}(-kcm|-apiserver|-etcd|-kubectl)|network rm ${names}|container inspect ${names}-apiserver)\$" || true)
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
publish=$(grep -oE -- '(-p|--publish)[ =][0-9.:]+' <<<"$code" || true)
if [ "$publish" = "-p 127.0.0.1::6443" ] && ! grep -qE -- '(^|[[:space:]])(-P|--publish-all)([[:space:]]|$)' <<<"$code"; then
    ok "only the API server is published, on 127.0.0.1"
else
    fail "published ports: $publish"
fi
bare=$(grep -nE '(^|[[:space:];|&(])kubectl([[:space:]]|$)' <<<"$code" || true)
uses=$(grep -F '"$KUBECTL"' <<<"$code" | grep -vxF -e 'k() { "$KUBECTL" --kubeconfig "$KCFG" --request-timeout=30s "$@"; }' \
    -e 'docker cp -L "$RUN-kubectl:/bin/kubectl" "$KUBECTL" >/dev/null' || true)
if [ -z "$bare" ] && [ -z "$uses" ] && grep -qxF 'k() { "$KUBECTL" --kubeconfig "$KCFG" --request-timeout=30s "$@"; }' "$HARNESS" &&
    grep -qxF 'export KUBECONFIG=$KCFG' "$HARNESS" && grep -qxF 'KCFG=$work/kubeconfig' "$HARNESS"; then
    ok "kubectl runs only with the scratch kubeconfig"
else
    fail "kubectl outside k(): $bare $uses"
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
