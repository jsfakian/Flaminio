#!/usr/bin/env bash
# Admission integration test of the CSI node plugin's policy on a real API server (issue #79,
# decision 79-U7a-R1-8; docs/issues/79/units.md, "Integration constraints").
# Usage: make csi-admission-test
#
# Opt-in and local: needs Docker (a reachable daemon), openssl and python3, and the network
# the first time, for the pinned images. It is not part of `make test`, `make check` or CI, and
# it never talks to any cluster but its own: every kubectl call goes through the kubeconfig it
# writes in its scratch directory (79-U7b-L-1).
#
# It starts etcd 3.6.6 and kube-apiserver v1.35.0 (pinned by digest) in Docker on a network of
# its own, with a throwaway PKI generated in a scratch directory, etcd over mutual TLS reached
# only on that network and the API server published on 127.0.0.1 only. Authorization is
# Node,RBAC with NodeRestriction; ValidatingAdmissionPolicy is GA and on by default.
# kube-controller-manager v1.35.0 runs only the controller that type-checks the policy
# (79-U7b-L-4). No kubelet, scheduler or other controller: admission is all the cases need,
# and Pods stay Pending. kubectl is the one of the pinned registry.k8s.io/kubectl:v1.35.0
# image, copied out of it, so client and server match whatever kubectl the host has
# (79-U7b-L-2). The admin acts as the other identities through impersonation (--as,
# --as-group).
#
# Then, as an installation does: rbac.yaml; the install check on the planned objects with the
# live workloads (scripts/csi-install-check.py, pre-install mode); admission.yaml exactly as
# shipped, with one audited exempt agent patched into its ConfigMap; the rendered driver.yaml.
# It checks that the policy is accepted with no warning and type-checks with no warning, runs
# each case as a server dry run or a real create against the expected allow or deny (a denial
# must be this policy's, with the expected message), runs the install check on the live
# objects, and prints an ok/FAIL table. Any FAIL or setup error exits non-zero.
#
# It owns only the containers and the network named after its run id and its scratch
# directory, and removes them on exit, whatever happens.
set -euo pipefail

APISERVER_IMAGE=registry.k8s.io/kube-apiserver:v1.35.0@sha256:32f98b308862e1cf98c900927d84630fb86a836a480f02752a779eb85c1489f3
ETCD_IMAGE=registry.k8s.io/etcd:3.6.6-0@sha256:60a30b5d81b2217555e2cfb9537f655b7ba97220b99c39ee2e162a7127225890
KCM_IMAGE=registry.k8s.io/kube-controller-manager:v1.35.0@sha256:3e343fd915d2e214b9a68c045b94017832927edb89aafa471324f8d05a191111
KUBECTL_IMAGE=registry.k8s.io/kubectl:v1.35.0@sha256:0bb95b2a450875fc8ceaea2f9987a99fe27c228846e2e00b93b65ebb0d59034e
# Only a name in the Pods' specs: no kubelet runs them.
PAUSE=registry.k8s.io/pause:3.10.1
POLICY=flaminio-csi-node-paths
DENIED="ValidatingAdmissionPolicy '$POLICY' with binding '$POLICY' denied request: "
TENANT=flaminio-admission-tenant
DSC=system:serviceaccount:kube-system:daemon-set-controller
AGENT=agents/node-agent
# The policy's messages (deploy/csi/admission.yaml).
M_NODE="only the flaminio-csi-node DaemonSet controller may create a Pod with the Flaminio CSI node service account, and no ephemeral container may be added to one"
M_HOSTPID="hostPID is not allowed"
M_HOSTPATH="hostPath volumes are not allowed"
M_PRIV="privileged containers are not allowed"
M_CAPS="the SYS_ADMIN, SYS_PTRACE and ALL capabilities are not allowed"
M_ROOT="the admission parameters' kubeletRoot is not a canonical absolute path"
M_NOPARAMS="failed to configure binding: no params found for policy binding with \`Deny\` parameterNotFoundAction"
M_AGENT="a system mount agent may not use a hostPath at, above or below the kubelet root, nor /proc, /sys, /run, /var/run, /var or /var/lib"

die() {
    echo "csi-admission-test: $*" >&2
    if [[ ${#results[@]} -gt 0 ]]; then summary; fi
    echo "csi-admission-test: setup error: $*" >&2
    exit 1
}
log() { echo "csi-admission-test: $*"; }

results=()
failures=0
last_ok=0
for cmd in docker openssl python3; do
    command -v "$cmd" >/dev/null || die "needs $cmd"
done
docker info >/dev/null 2>&1 || die "refused: no reachable Docker daemon (docker info failed)"

self=$(readlink -f "$0")
cd "$(dirname "$self")/../.."
RUN=flaminio-csi-admission-test-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
[[ $RUN =~ ^flaminio-csi-admission-test-[0-9a-f]{8}$ ]] || die "bad run id $RUN"
work=$(mktemp -d /tmp/flaminio-csi-admission-test.XXXXXX)
KCFG=$work/kubeconfig
KUBECTL=$work/kubectl
export KUBECONFIG=$KCFG

cleanup() {
    local rc=$? c left
    if [[ $rc -ne 0 ]] && docker container inspect "$RUN-apiserver" >/dev/null 2>&1; then
        echo "csi-admission-test: last API server log lines:" >&2
        docker logs --tail 20 "$RUN-apiserver" 2>&1 | sed 's/^/  /' >&2 || true
    fi
    for c in "$RUN-kcm" "$RUN-apiserver" "$RUN-etcd" "$RUN-kubectl"; do
        docker rm -f -v "$c" >/dev/null 2>&1 || true
    done
    docker network rm "$RUN" >/dev/null 2>&1 || true
    left=$(docker ps -a -q --filter "label=flaminio.admission-test=$RUN"; docker network ls -q --filter "name=^$RUN\$") || true
    [[ -z $left ]] || echo "csi-admission-test: could not remove: $left" >&2
    rm -rf -- "$work"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# k: kubectl against this run's API server only, as its admin; kas WHO: impersonating WHO.
k() { "$KUBECTL" --kubeconfig "$KCFG" --request-timeout=30s "$@"; }
kas() {
    local who=$1
    shift
    case $who in
        admin) k "$@" ;;
        tenant) k --as="$TENANT" "$@" ;;
        dsc) k --as="$DSC" "$@" ;;
        kcm) k --as=system:kube-controller-manager "$@" ;;
        node) k --as=system:node:n1 --as-group=system:nodes "$@" ;;
        nodesa) k --as=system:serviceaccount:flaminio-system:flaminio-csi-node "$@" ;;
        *) die "unknown identity $who" ;;
    esac
}

# The JSON helpers, run with python3 -I.
PYHELP='
import json, sys
def values(text):
    d, out, i = json.JSONDecoder(), [], 0
    while True:
        while i < len(text) and text[i] in " \t\r\n":
            i += 1
        if i == len(text):
            return out
        v, i = d.raw_decode(text, i)
        out.extend(v["items"] if v.get("kind", "").endswith("List") else [v])
cmd, args = sys.argv[1], sys.argv[2:]
if cmd == "nodepod":
    # nodepod DS.json NAME NAMESPACE SERVICEACCOUNT OWNER: a Pod of the DaemonSet template as its
    # controller writes it, with OWNER controller, noncontroller or none.
    ds = json.load(open(args[0]))
    name, ns, sa, owner = args[1:5]
    t = ds["spec"]["template"]
    spec = dict(t["spec"], serviceAccountName=sa, affinity={"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {
        "nodeSelectorTerms": [{"matchFields": [{"key": "metadata.name", "operator": "In", "values": ["n1"]}]}]}}})
    meta = {"name": name, "namespace": ns, "labels": t["metadata"].get("labels", {})}
    ref = {"apiVersion": "apps/v1", "kind": "DaemonSet", "name": ds["metadata"]["name"], "uid": ds["metadata"]["uid"],
           "controller": owner == "controller", "blockOwnerDeletion": True}
    if owner != "none":
        meta["ownerReferences"] = [ref]
    json.dump({"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": spec}, sys.stdout)
elif cmd == "ephemeral":
    # ephemeral POD.json CONTAINER: the Pod with CONTAINER added to its ephemeral containers.
    pod = json.load(open(args[0]))
    pod["spec"].setdefault("ephemeralContainers", []).append(json.loads(args[1]))
    json.dump(pod, sys.stdout)
elif cmd == "planned":
    # planned ADMISSION.json EXEMPTIONS: the planned admission objects, the ConfigMap with EXEMPTIONS.
    items = values(open(args[0]).read())
    for i in items:
        if i.get("kind") == "ConfigMap":
            i["data"]["exemptions"] = args[1]
    json.dump({"apiVersion": "v1", "kind": "List", "items": items}, sys.stdout)
elif cmd == "typecheck":
    # typecheck POLICY.json: exit 3 while not yet type-checked, 1 with warnings, else 0.
    p = json.load(open(args[0]))
    st = p.get("status") or {}
    if st.get("observedGeneration") != p["metadata"]["generation"] or "typeChecking" not in st:
        sys.exit(3)
    warnings = (st.get("typeChecking") or {}).get("expressionWarnings") or []
    print(json.dumps(st))
    sys.exit(1 if warnings else 0)
else:
    sys.exit("bad helper command")
'
py() { python3 -I -c "$PYHELP" "$@"; }

# record OK NAME WANT OUTPUT
record() {
    local detail=$3
    if [[ $1 -eq 1 ]]; then
        last_ok=1
        results+=("ok"$'\t'"$2"$'\t'"$detail")
        echo "ok:   $2"
    else
        detail+=" -- got: $(tail -n 3 <<<"$4" | tr '\n' ' ')"
        results+=("FAIL"$'\t'"$2"$'\t'"$detail")
        failures=$((failures + 1))
        last_ok=0
        echo "FAIL: $2: $detail"
    fi
}
# matches WANT RC OUTPUT: WANT is allow, deny:MESSAGE (this policy's denial with exactly the
# MESSAGE it reports first), refuse:TEXT (refused by something other than the policy, with
# TEXT), fail:TEXT (non-zero with TEXT) or ok:TEXT (zero with TEXT).
matches() {
    local want=$1 rc=$2 out=$3
    case $want in
        allow) [[ $rc -eq 0 ]] ;;
        deny:*) [[ $rc -ne 0 && $out == *"$DENIED${want#deny:}"* ]] ;;
        refuse:*) [[ $rc -ne 0 && $out == *"${want#refuse:}"* && $out != *"$DENIED"* ]] ;;
        fail:*) [[ $rc -ne 0 && $out == *"${want#fail:}"* ]] ;;
        ok:*) [[ $rc -eq 0 && $out == *"${want#ok:}"* ]] ;;
        *) die "bad expectation $want" ;;
    esac
}
# check NAME WANT CMD...: runs CMD once.
check() {
    local name=$1 want=$2 out rc=0 ok=0
    shift 2
    out=$("$@" 2>&1) || rc=$?
    if matches "$want" "$rc" "$out"; then ok=1; fi
    record "$ok" "$name" "$want" "$out"
}
# eventually NAME WANT CMD...: runs CMD until WANT holds, for up to 60 s (the policy reads its
# parameters through an informer, so a parameter change takes effect shortly after it).
eventually() {
    local name=$1 want=$2 out rc ok=0 i
    shift 2
    for ((i = 0; i < 60; i++)); do
        rc=0
        out=$("$@" 2>&1) || rc=$?
        if matches "$want" "$rc" "$out"; then
            ok=1
            break
        fi
        sleep 1
    done
    record "$ok" "$name" "$want" "$out"
}
# legacy_only NAME CMD...: the install check CMD must fail and report exactly the two legacy
# Pods' violations, nothing else.
legacy_only() {
    local name=$1 out rc=0 ok=0
    shift
    out=$("$@" 2>&1) || rc=$?
    if [[ $rc -eq 1 ]] && grep -qF "Pod tenant/legacy-hostpid: hostPID outside" <<<"$out" &&
        grep -qF "Pod tenant/legacy-hostpath: hostPath outside" <<<"$out" &&
        ! grep -v -e "^csi-install-check: Pod tenant/legacy-hostpid: " -e "^csi-install-check: Pod tenant/legacy-hostpath: " <<<"$out" | grep -q .; then
        ok=1
    fi
    record "$ok" "$name" "fail: the legacy Pods' hostPID and hostPath only" "$out"
}
summary() {
    local r status name want
    echo
    echo "csi-admission-test: results"
    printf '%-4s  %s\n' RES CASE
    for r in "${results[@]}"; do
        IFS=$'\t' read -r status name want <<<"$r"
        printf '%-4s  %s  [%s]\n' "$status" "$name" "$want"
    done
    echo "csi-admission-test: ${#results[@]} cases, $((${#results[@]} - failures)) ok, $failures FAIL"
}

# --- Images and the client ---------------------------------------------------------------
for image in "$APISERVER_IMAGE" "$ETCD_IMAGE" "$KCM_IMAGE" "$KUBECTL_IMAGE"; do
    docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image" >/dev/null || die "cannot pull $image"
    log "image: $image (id $(docker image inspect --format '{{.Id}}' "$image"))"
done
docker create --name "$RUN-kubectl" --label "flaminio.admission-test=$RUN" "$KUBECTL_IMAGE" >/dev/null
docker cp -L "$RUN-kubectl:/bin/kubectl" "$KUBECTL" >/dev/null
docker rm -f -v "$RUN-kubectl" >/dev/null
log "kubectl: $(k version --client -o json | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["clientVersion"]["gitVersion"])')"

# --- PKI ----------------------------------------------------------------------------------
pki=$work/pki
mkdir -m 0700 "$pki"
ossl() { openssl "$@" 2>>"$work/openssl.log" || die "openssl $1 failed: $(tail -n 3 "$work/openssl.log")"; }
ossl req -x509 -newkey rsa:2048 -nodes -keyout "$pki/ca.key" -out "$pki/ca.crt" -days 1 \
    -subj "/CN=$RUN-ca" -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign,cRLSign
# leaf NAME SUBJECT EKU [SAN]
leaf() {
    ossl req -newkey rsa:2048 -nodes -keyout "$pki/$1.key" -out "$pki/$1.csr" -subj "$2"
    {
        echo "basicConstraints=critical,CA:FALSE"
        echo "keyUsage=critical,digitalSignature,keyEncipherment"
        echo "extendedKeyUsage=$3"
        [[ -z ${4:-} ]] || echo "subjectAltName=$4"
    } >"$pki/$1.ext"
    ossl x509 -req -in "$pki/$1.csr" -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -set_serial "0x$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')" \
        -days 1 -extfile "$pki/$1.ext" -out "$pki/$1.crt"
}
leaf etcd "/CN=$RUN-etcd" serverAuth,clientAuth "DNS:$RUN-etcd,DNS:localhost,IP:127.0.0.1"
leaf apiserver-etcd /CN=kube-apiserver-etcd-client clientAuth
leaf apiserver /CN=kube-apiserver serverAuth \
    "IP:127.0.0.1,DNS:localhost,DNS:$RUN-apiserver,DNS:kubernetes,DNS:kubernetes.default,DNS:kubernetes.default.svc,IP:10.96.0.1"
leaf admin "/O=system:masters/CN=flaminio-admission-admin" clientAuth
leaf kcm /CN=system:kube-controller-manager clientAuth
ossl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$pki/sa.key"
ossl pkey -in "$pki/sa.key" -pubout -out "$pki/sa.pub"
[[ -s $pki/admin.crt && -s $pki/sa.pub ]] || die "cannot generate the PKI"

# --- etcd and the API server --------------------------------------------------------------
docker network create --label "flaminio.admission-test=$RUN" "$RUN" >/dev/null
docker run -d --name "$RUN-etcd" --network "$RUN" --label "flaminio.admission-test=$RUN" \
    --tmpfs /var/lib/etcd:rw,size=512m -v "$pki:/pki:ro" "$ETCD_IMAGE" /usr/local/bin/etcd \
    --name etcd --data-dir /var/lib/etcd/data \
    --listen-client-urls https://0.0.0.0:2379 --advertise-client-urls "https://$RUN-etcd:2379" \
    --listen-peer-urls http://127.0.0.1:2380 --initial-advertise-peer-urls http://127.0.0.1:2380 \
    --initial-cluster etcd=http://127.0.0.1:2380 \
    --cert-file /pki/etcd.crt --key-file /pki/etcd.key --trusted-ca-file /pki/ca.crt --client-cert-auth >/dev/null
docker run -d --name "$RUN-apiserver" --network "$RUN" --label "flaminio.admission-test=$RUN" \
    -p 127.0.0.1::6443 -v "$pki:/pki:ro" --entrypoint /usr/local/bin/kube-apiserver "$APISERVER_IMAGE" \
    --etcd-servers="https://$RUN-etcd:2379" --etcd-cafile=/pki/ca.crt \
    --etcd-certfile=/pki/apiserver-etcd.crt --etcd-keyfile=/pki/apiserver-etcd.key \
    --secure-port=6443 --bind-address=0.0.0.0 --tls-cert-file=/pki/apiserver.crt --tls-private-key-file=/pki/apiserver.key \
    --client-ca-file=/pki/ca.crt --anonymous-auth=false --authorization-mode=Node,RBAC \
    --enable-admission-plugins=NodeRestriction --allow-privileged=true --profiling=false \
    --service-account-issuer=https://kubernetes.default.svc --service-account-key-file=/pki/sa.pub \
    --service-account-signing-key-file=/pki/sa.key --service-cluster-ip-range=10.96.0.0/16 >/dev/null
addr=$(docker port "$RUN-apiserver" 6443/tcp | head -1)
[[ $addr =~ ^127\.0\.0\.1:[0-9]+$ ]] || die "the API server is not published on 127.0.0.1 only: $addr"
k config set-cluster local --server="https://$addr" --certificate-authority="$pki/ca.crt" --embed-certs=true >/dev/null
k config set-credentials admin --client-certificate="$pki/admin.crt" --client-key="$pki/admin.key" --embed-certs=true >/dev/null
k config set-context local --cluster=local --user=admin >/dev/null
k config use-context local >/dev/null
ready=0
for ((i = 0; i < 120; i++)); do
    if k get --raw /readyz >/dev/null 2>&1; then
        ready=1
        break
    fi
    [[ $(docker inspect -f '{{.State.Running}}' "$RUN-apiserver") == true ]] || die "the API server exited"
    sleep 1
done
[[ $ready -eq 1 ]] || die "the API server is not ready after 120 s"
log "API server $(k version -o json | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["serverVersion"]["gitVersion"])') on https://$addr"

# --- Cluster fixtures ---------------------------------------------------------------------
apply_stdin() { k apply -f - >/dev/null; }
apply_stdin <<EOF
apiVersion: v1
kind: List
items:
  - {apiVersion: v1, kind: Namespace, metadata: {name: tenant}}
  - {apiVersion: v1, kind: Namespace, metadata: {name: agents}}
  # No controller manager creates the default service accounts the Pods use.
  - {apiVersion: v1, kind: ServiceAccount, metadata: {name: default, namespace: tenant}}
  - {apiVersion: v1, kind: ServiceAccount, metadata: {name: default, namespace: agents}}
  - {apiVersion: v1, kind: ServiceAccount, metadata: {name: node-agent, namespace: agents}}
  - {apiVersion: v1, kind: ServiceAccount, metadata: {name: unlisted, namespace: agents}}
  # The node plugin's service account name in another namespace (a forgery case).
  - {apiVersion: v1, kind: ServiceAccount, metadata: {name: flaminio-csi-node, namespace: tenant}}
  - {apiVersion: v1, kind: Node, metadata: {name: n1, labels: {flaminio.io/storage: "true"}}}
  # The tenant may create and update Pods anywhere, flaminio-system included, so that each
  # denial below is the policy's and not RBAC's.
  - apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRole
    metadata: {name: flaminio-admission-test-tenant}
    rules:
      - {apiGroups: [""], resources: [pods], verbs: [get, list, create, update, patch, delete]}
      - {apiGroups: [""], resources: [pods/ephemeralcontainers], verbs: [get, update, patch]}
  - apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRoleBinding
    metadata: {name: flaminio-admission-test-tenant}
    subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: $TENANT}]
    roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: flaminio-admission-test-tenant}
  # A controller manager without --use-service-account-credentials runs the DaemonSet
  # controller as itself, with that controller's role.
  - apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRoleBinding
    metadata: {name: flaminio-admission-test-kcm-daemonset}
    subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: "system:kube-controller-manager"}]
    roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: "system:controller:daemon-set-controller"}
  # The type checker that writes the policy's status.typeChecking.
  - apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRoleBinding
    metadata: {name: flaminio-admission-test-kcm-typechecking}
    subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: "system:kube-controller-manager"}]
    roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: "system:controller:validatingadmissionpolicy-status-controller"}
EOF
# The policy's type checking (status.typeChecking) is the controller manager's: it runs with
# that one controller only, so no DaemonSet controller creates Pods.
cat >"$pki/kcm.kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters: [{name: local, cluster: {server: "https://$RUN-apiserver:6443", certificate-authority: /pki/ca.crt}}]
users: [{name: kcm, user: {client-certificate: /pki/kcm.crt, client-key: /pki/kcm.key}}]
contexts: [{name: local, context: {cluster: local, user: kcm}}]
current-context: local
EOF
docker run -d --name "$RUN-kcm" --network "$RUN" --label "flaminio.admission-test=$RUN" \
    -v "$pki:/pki:ro" --entrypoint /usr/local/bin/kube-controller-manager "$KCM_IMAGE" \
    --kubeconfig=/pki/kcm.kubeconfig --authentication-kubeconfig=/pki/kcm.kubeconfig \
    --authorization-kubeconfig=/pki/kcm.kubeconfig --controllers=validatingadmissionpolicy-status-controller \
    --leader-elect=false --use-service-account-credentials=false --profiling=false >/dev/null ||
    die "cannot start the controller manager"
k apply -f deploy/csi/rbac.yaml >/dev/null
NODE_UID=$(k get node n1 -o jsonpath='{.metadata.uid}')
[[ -n $NODE_UID ]] || die "no Node n1"

m=$work/manifests
mkdir "$m"
# container NAME FEATURE: a container JSON with FEATURE (nothing for the Pod-level hostPID).
container() {
    local sc='' mounts=''
    case $2 in
        privileged) sc='{"privileged":true}' ;;
        cap=*) sc="{\"capabilities\":{\"add\":[\"${2#cap=}\"]}}" ;;
        hostPath) mounts='[{"name":"host","mountPath":"/host"}]' ;;
        # The API refuses a Bidirectional mount in an unprivileged container (see below).
        Bidirectional)
            sc='{"privileged":true}'
            mounts='[{"name":"scratch","mountPath":"/scratch","mountPropagation":"Bidirectional"}]'
            ;;
        unprivilegedBidirectional) mounts='[{"name":"scratch","mountPath":"/scratch","mountPropagation":"Bidirectional"}]' ;;
        plain | hostPID) ;;
        *) die "bad feature $2" ;;
    esac
    printf '{"name":"%s","image":"%s"%s%s}' "$1" "$PAUSE" "${sc:+,\"securityContext\":$sc}" "${mounts:+,\"volumeMounts\":$mounts}"
}
# pod NAME NAMESPACE CLASS FEATURE: a Pod with FEATURE in a container of CLASS (containers or
# initContainers), its other container plain; hostPID and hostPath also set the Pod's field.
pod() {
    local init='' main pid='' vols='{"name":"scratch","emptyDir":{}}'
    [[ $4 != hostPID ]] || pid='"hostPID":true,'
    [[ $4 != hostPath ]] || vols+=',{"name":"host","hostPath":{"path":"/srv/flaminio-admission-test"}}'
    if [[ $3 == initContainers ]]; then
        init=",\"initContainers\":[$(container init "$4")]"
        main=$(container main plain)
    else
        main=$(container main "$4")
    fi
    printf '{"apiVersion":"v1","kind":"Pod","metadata":{"name":"%s","namespace":"%s"},"spec":{%s"volumes":[%s],"containers":[%s]%s}}\n' \
        "$1" "$2" "$pid" "$vols" "$main" "$init"
}
# agentpod NAME SERVICEACCOUNT PATH: a Pod in agents with a hostPath at PATH.
agentpod() {
    printf '{"apiVersion":"v1","kind":"Pod","metadata":{"name":"%s","namespace":"agents"},"spec":{"serviceAccountName":"%s","volumes":[{"name":"host","hostPath":{"path":"%s"}}],"containers":[{"name":"agent","image":"%s","volumeMounts":[{"name":"host","mountPath":"/host"}]}]}}\n' \
        "$1" "$2" "$3" "$PAUSE"
}
# ephemeral WHO NAMESPACE POD CONTAINER [real]: adds CONTAINER to POD's ephemeral containers
# through the pods/ephemeralcontainers subresource, as a server dry run unless real.
ephemeral() {
    local f=$m/eph-$3.json dry='?dryRun=All'
    [[ ${5:-} != real ]] || dry=''
    k get pod -n "$2" "$3" -o json >"$m/cur-$3.json"
    py ephemeral "$m/cur-$3.json" "$4" >"$f"
    kas "$1" replace --raw "/api/v1/namespaces/$2/pods/$3/ephemeralcontainers$dry" -f "$f"
}
dry() {
    local who=$1
    shift
    kas "$who" create --dry-run=server -f "$@"
}

# --- Install check before the policy (pre-install mode) -----------------------------------
sed -e "s|{{CSI_IMAGE}}|flaminio/csi:admission-test|g" -e "s|{{META_ENDPOINTS}}|192.0.2.1:7443|g" \
    deploy/csi/driver.yaml >"$m/driver.yaml"
! grep -q '{{' "$m/driver.yaml" || die "driver.yaml has a placeholder left"
k apply --dry-run=client -o json -f deploy/csi/admission.yaml >"$m/admission-planned.json"
py planned "$m/admission-planned.json" "$AGENT" >"$m/admission-planned-exempt.json"
k apply --dry-run=client -o json -f "$m/driver.yaml" >"$m/driver-planned.json"
workloads() { k get pods,daemonsets,deployments,statefulsets,replicasets,replicationcontrollers,jobs,cronjobs -A -o json >"$m/workloads.json"; }
workloads
check "install check, pre-install: planned objects with the live workloads" ok:"csi-install-check: ok" \
    python3 -I scripts/csi-install-check.py "$m/admission-planned-exempt.json" "$m/driver-planned.json" "$m/workloads.json"

# Pods the policy never saw: violations created before it, which the install check must
# report and which an ephemeral container added after it must not slip past.
pod legacy-hostpid tenant containers hostPID >"$m/legacy-hostpid.json"
pod legacy-hostpath tenant containers hostPath >"$m/legacy-hostpath.json"
k create -f "$m/legacy-hostpid.json" >/dev/null
k create -f "$m/legacy-hostpath.json" >/dev/null
workloads
legacy_only "install check, pre-install: reports the pre-existing tenant violations" \
    python3 -I scripts/csi-install-check.py "$m/admission-planned-exempt.json" "$m/driver-planned.json" "$m/workloads.json"

# --- The policy ---------------------------------------------------------------------------
rc=0
out=$(k apply -f deploy/csi/admission.yaml 2>&1) || rc=$?
ok=0
if [[ $rc -eq 0 && $out != *[Ww]arning* ]]; then ok=1; fi
record "$ok" "admission.yaml applied as shipped: accepted, no warning, no cost-estimate rejection" ok:"no warning" "$out"
[[ $rc -eq 0 ]] || die "admission.yaml was refused"
k patch configmap -n flaminio-system flaminio-csi-admission --type=merge -p "{\"data\":{\"exemptions\":\"$AGENT\"}}" >/dev/null
tc=3
for ((i = 0; i < 120; i++)); do
    [[ $(docker inspect -f '{{.State.Running}}' "$RUN-kcm") == true ]] || die "the controller manager exited: $(docker logs --tail 5 "$RUN-kcm" 2>&1)"
    k get validatingadmissionpolicy "$POLICY" -o json >"$m/policy.json"
    tc=0
    out=$(py typecheck "$m/policy.json") || tc=$?
    [[ $tc -eq 3 ]] || break
    sleep 1
done
ok=0
[[ $tc -ne 0 ]] || ok=1
record "$ok" "policy type-checks against the Pod schema with no warning" ok:"status.typeChecking without expressionWarnings" "${out:-not type-checked after 120 s}"
log "policy status: $out"
k apply -f "$m/driver.yaml" >/dev/null
DS=$m/ds.json
k get daemonset -n flaminio-system flaminio-csi-node -o json >"$DS"

# The policy is in force once a tenant's privileged Pod is denied.
pod probe tenant containers privileged >"$m/probe.json"
eventually "policy in force (a tenant's privileged Pod denied)" deny:"$M_PRIV" dry tenant "$m/probe.json"
[[ $last_ok -eq 1 ]] || die "the policy is not in force"

# --- Each denial per container class --------------------------------------------------------
pod plain tenant containers plain >"$m/plain.json"
check "tenant plain Pod allowed" allow dry tenant "$m/plain.json"
check "tenant plain Pod created" allow kas tenant create -f "$m/plain.json"
pod init-plain tenant initContainers plain >"$m/init-plain.json"
check "tenant plain init container allowed" allow dry tenant "$m/init-plain.json"
check "tenant plain ephemeral container allowed" allow ephemeral tenant tenant plain "$(container debug plain)"

features=(privileged hostPID cap=SYS_ADMIN cap=SYS_PTRACE cap=ALL cap=sys_admin cap=CAP_SYS_ADMIN hostPath Bidirectional)
want_of() {
    case $1 in
        privileged | Bidirectional) echo "$M_PRIV" ;;
        hostPID) echo "$M_HOSTPID" ;;
        hostPath) echo "$M_HOSTPATH" ;;
        cap=*) echo "$M_CAPS" ;;
    esac
}
for class in containers initContainers; do
    for f in "${features[@]}"; do
        n=$(tr 'A-Z_=' 'a-z-' <<<"${class%s}-$f")
        pod "$n" tenant "$class" "$f" >"$m/$n.json"
        check "$class: $f denied" deny:"$(want_of "$f")" dry tenant "$m/$n.json"
    done
done
# Ephemeral containers: the Pod-level hostPID and hostPath come from the legacy Pods, which
# the subresource request carries whole.
for f in "${features[@]}"; do
    target=plain
    [[ $f != hostPID ]] || target=legacy-hostpid
    [[ $f != hostPath ]] || target=legacy-hostpath
    check "ephemeralContainers: $f denied (target Pod $target)" deny:"$(want_of "$f")" \
        ephemeral tenant tenant "$target" "$(container debug "$f")"
done
# Why Bidirectional reports the privileged message: the API itself refuses Bidirectional
# propagation in an unprivileged container, before admission.
pod bidir-unprivileged tenant containers unprivilegedBidirectional >"$m/bidir-unprivileged.json"
check "containers: unprivileged Bidirectional refused by the API's own validation" \
    refuse:"Bidirectional mount propagation is available only to privileged containers" dry tenant "$m/bidir-unprivileged.json"

# --- The node plugin's exemption and its forgeries ----------------------------------------
py nodepod "$DS" flaminio-csi-node-n1 flaminio-system flaminio-csi-node controller >"$m/node.json"
py nodepod "$DS" node-other-sa flaminio-system flaminio-csi-controller controller >"$m/node-other-sa.json"
py nodepod "$DS" node-other-ns tenant flaminio-csi-node controller >"$m/node-other-ns.json"
py nodepod "$DS" node-no-owner flaminio-system flaminio-csi-node none >"$m/node-no-owner.json"
py nodepod "$DS" node-not-controller flaminio-system flaminio-csi-node noncontroller >"$m/node-not-controller.json"
check "node Pod allowed as the daemon-set-controller" allow dry dsc "$m/node.json"
check "node Pod allowed as system:kube-controller-manager" allow dry kcm "$m/node.json"
check "node Pod denied as the admin" deny:"$M_NODE" dry admin "$m/node.json"
check "node Pod denied as a tenant" deny:"$M_NODE" dry tenant "$m/node.json"
check "node Pod denied as a node" refuse:"can only create mirror pods" dry node "$m/node.json"
check "node Pod without an owner reference denied as the daemon-set-controller" deny:"$M_NODE" dry dsc "$m/node-no-owner.json"
check "node Pod with a non-controller owner reference denied" deny:"$M_NODE" dry dsc "$m/node-not-controller.json"
check "node Pod with another service account denied" deny:"$M_HOSTPATH" dry dsc "$m/node-other-sa.json"
check "node Pod in another namespace denied" deny:"$M_HOSTPATH" dry dsc "$m/node-other-ns.json"
check "node Pod created as the daemon-set-controller" allow kas dsc create -f "$m/node.json"
check "ephemeral container added to the node Pod denied (admin)" deny:"$M_NODE" \
    ephemeral admin flaminio-system flaminio-csi-node-n1 "$(container debug plain)"
check "ephemeral container added to the node Pod denied (tenant)" deny:"$M_NODE" \
    ephemeral tenant flaminio-system flaminio-csi-node-n1 "$(container debug plain)"
check "node Pod label update allowed (admin)" allow k label pod -n flaminio-system flaminio-csi-node-n1 flaminio.io/checked=1
check "node service account cannot create Pods (RBAC)" refuse:'cannot create resource "pods"' dry nodesa "$m/node.json"
check "node service account may list Pods (RBAC)" ok:yes kas nodesa auth can-i list pods -A
check "node service account may get Nodes (RBAC)" ok:yes kas nodesa auth can-i get nodes

# --- Mirror Pods --------------------------------------------------------------------------
cat >"$m/mirror.json" <<EOF
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"static-agent-n1","namespace":"kube-system",
 "annotations":{"kubernetes.io/config.mirror":"0123456789abcdef","kubernetes.io/config.hash":"0123456789abcdef","kubernetes.io/config.source":"file"},
 "ownerReferences":[{"apiVersion":"v1","kind":"Node","name":"n1","uid":"$NODE_UID","controller":true}]},
 "spec":{"nodeName":"n1","volumes":[{"name":"certs","hostPath":{"path":"/etc/ssl/certs"}}],
 "containers":[{"name":"agent","image":"$PAUSE","securityContext":{"privileged":true},"volumeMounts":[{"name":"certs","mountPath":"/certs"}]}]}}
EOF
check "mirror Pod (hostPath /etc/ssl/certs, privileged) allowed from a node" allow dry node "$m/mirror.json"
check "the same mirror Pod denied from a tenant" deny:"$M_HOSTPATH" dry tenant "$m/mirror.json"
check "mirror Pod created by the node" allow kas node create -f "$m/mirror.json"

# --- Exempt agents ------------------------------------------------------------------------
agentpod agent-kubelet2 node-agent /var/lib/kubelet2 >"$m/agent-kubelet2.json"
agentpod agent-flannel node-agent /run/flannel >"$m/agent-flannel.json"
check "exempt agent at /var/lib/kubelet2 allowed" allow dry admin "$m/agent-kubelet2.json"
check "exempt agent at /run/flannel allowed" allow dry admin "$m/agent-flannel.json"
n=0
for p in / /proc /proc/1/root /sys /run /var/run /var /var/lib /var/lib/kubelet /var/lib/kubelet/pods \
    /var/lib/kubelet/plugins/csi.flaminio.io /var/lib/kubelet/ /var/lib//kubelet2 /var/lib/./kubelet2; do
    n=$((n + 1))
    agentpod "agent-denied-$n" node-agent "$p" >"$m/agent-denied-$n.json"
    check "exempt agent at $p denied" deny:"$M_AGENT" dry admin "$m/agent-denied-$n.json"
done
agentpod agent-unlisted unlisted /run/flannel >"$m/agent-unlisted.json"
check "unlisted service account in the agent's namespace at /run/flannel denied" deny:"$M_HOSTPATH" dry admin "$m/agent-unlisted.json"
check "exempt agent at /var/lib/kubelet2 created" allow k create -f "$m/agent-kubelet2.json"
check "exempt agent at /run/flannel created" allow k create -f "$m/agent-flannel.json"

# --- Updates ------------------------------------------------------------------------------
check "tenant Pod label update allowed (UPDATE)" allow kas tenant label pod -n tenant plain flaminio.io/checked=1

# --- Parameters ---------------------------------------------------------------------------
# Probes with names no object has, so that an allowed dry run is not an AlreadyExists.
pod probe-plain tenant containers plain >"$m/probe-plain.json"
agentpod probe-agent-kubelet2 node-agent /var/lib/kubelet2 >"$m/probe-agent-kubelet2.json"
agentpod probe-agent-flannel node-agent /run/flannel >"$m/probe-agent-flannel.json"
py nodepod "$DS" probe-node flaminio-system flaminio-csi-node controller >"$m/probe-node.json"
sed 's/"static-agent-n1"/"probe-mirror"/' "$m/mirror.json" >"$m/probe-mirror.json"
k patch configmap -n flaminio-system flaminio-csi-admission --type=merge -p '{"data":{"kubeletRoot":"/var/lib/kubelet/"}}' >/dev/null
eventually "non-canonical kubeletRoot (/var/lib/kubelet/) denies the exempt agent" deny:"$M_ROOT" dry admin "$m/probe-agent-kubelet2.json"
k patch configmap -n flaminio-system flaminio-csi-admission --type=merge -p '{"data":{"kubeletRoot":"/var/lib/kubelet"}}' >/dev/null
eventually "canonical kubeletRoot restored: the exempt agent allowed again" allow dry admin "$m/probe-agent-kubelet2.json"
k delete configmap -n flaminio-system flaminio-csi-admission >/dev/null
eventually "parameter ConfigMap deleted: a plain tenant Pod denied" deny:"$M_NOPARAMS" dry tenant "$m/probe-plain.json"
check "parameter ConfigMap deleted: the node Pod denied" deny:"$M_NOPARAMS" dry dsc "$m/probe-node.json"
check "parameter ConfigMap deleted: the mirror Pod denied" deny:"$M_NOPARAMS" dry node "$m/probe-mirror.json"
check "parameter ConfigMap deleted: the exempt agent denied" deny:"$M_NOPARAMS" dry admin "$m/probe-agent-flannel.json"
k apply -f deploy/csi/admission.yaml >/dev/null
k patch configmap -n flaminio-system flaminio-csi-admission --type=merge -p "{\"data\":{\"exemptions\":\"$AGENT\"}}" >/dev/null
eventually "parameter ConfigMap restored: a plain tenant Pod allowed" allow dry tenant "$m/probe-plain.json"
check "parameter ConfigMap restored: the node Pod allowed" allow dry dsc "$m/probe-node.json"
check "parameter ConfigMap restored: the mirror Pod allowed" allow dry node "$m/probe-mirror.json"
check "parameter ConfigMap restored: the exempt agent allowed" allow dry admin "$m/probe-agent-flannel.json"

# --- Install check on the live installation -----------------------------------------------
live_check() {
    k get validatingadmissionpolicies,validatingadmissionpolicybindings -o json >"$m/live-policy.json"
    k get configmap -n flaminio-system flaminio-csi-admission -o json >"$m/live-params.json"
    workloads
    python3 -I scripts/csi-install-check.py "$m/live-policy.json" "$m/live-params.json" "$m/workloads.json"
}
legacy_only "install check, live: reports the pre-existing tenant violations" live_check
k delete pod -n tenant legacy-hostpid legacy-hostpath --wait=false >/dev/null
# Without a kubelet, deletion of a Pod never bound to a node is immediate.
check "install check, live: the installation passes" ok:"csi-install-check: ok" live_check

summary
if [[ $failures -ne 0 ]]; then
    exit 1
fi
log "pass: kube-apiserver v1.35.0, ${#results[@]} cases"
