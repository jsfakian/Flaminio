#!/usr/bin/env python3
"""Check a cluster against the Flaminio CSI node's path ownership contract (issue #79).

The kubelet must be the only external writer of the CSI volume paths
(docs/issues/79/kubelet-cleanup-contract.md). deploy/csi/admission.yaml denies new writers;
this check also covers what admission does not see (objects created before the policy) and
the policy's own installation. It rejects:

- a missing or weakened policy: failurePolicy other than Fail, match constraints other than
  the shipped scope or any match condition, a binding that does not Deny in every namespace,
  or a missing parameter ConfigMap;
- a competing writer exemption: a malformed, duplicate or wildcard entry, one in
  flaminio-system, or one naming the node plugin's own identity;
- an overlapping hostPath manager: any Pod or workload, exempt or not, with a hostPath at,
  above or below the kubelet root, or a non-canonical hostPath;
- any Pod or workload other than the flaminio-csi-node DaemonSet using its service account;
- a pre-existing tenant Pod or workload the policy would deny (privileged, hostPID,
  SYS_ADMIN/SYS_PTRACE/ALL, hostPath, Bidirectional), in any container class.

Usage (read-only):
  kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings -o json >policy.json
  kubectl get configmap -n flaminio-system flaminio-csi-admission -o json >params.json
  kubectl get pods,daemonsets,deployments,statefulsets,replicasets,replicationcontrollers,jobs,cronjobs \\
      -A -o json >workloads.json
  scripts/csi-install-check.py policy.json params.json workloads.json
Exit status 0: the installation passes; 1: it does not (reasons on stderr); 2: bad input.
"""
import json
import re
import sys

POLICY = "flaminio-csi-node-paths"
NAMESPACE = "flaminio-system"
NODE_SA = "flaminio-csi-node"
PARAMS = "flaminio-csi-admission"
CAPS = {"SYS_ADMIN", "CAP_SYS_ADMIN", "SYS_PTRACE", "CAP_SYS_PTRACE", "ALL", "CAP_ALL"}
LABEL = r"[a-z0-9]([-a-z0-9]*[a-z0-9])?"
EXEMPTION = re.compile(rf"^{LABEL}/{LABEL}(\.{LABEL})*$")
CONTAINER_CLASSES = ("containers", "initContainers", "ephemeralContainers")


def canonical(path):
    return (path.startswith("/") and path != "/" and not path.endswith("/")
            and all(part not in ("", ".", "..") for part in path[1:].split("/")))


def overlaps(path, root):
    return path == root or root.startswith(path.rstrip("/") + "/") or path.startswith(root + "/")


def pod_specs(item):
    """Yields (spec, metadata) of a Pod or of a workload's Pod template."""
    kind, spec = item.get("kind"), item.get("spec") or {}
    if kind == "Pod":
        yield spec, item.get("metadata") or {}
    elif kind == "CronJob":
        t = ((spec.get("jobTemplate") or {}).get("spec") or {}).get("template") or {}
        yield t.get("spec") or {}, t.get("metadata") or {}
    elif kind in ("DaemonSet", "Deployment", "StatefulSet", "ReplicaSet", "ReplicationController", "Job"):
        t = spec.get("template") or {}
        yield t.get("spec") or {}, t.get("metadata") or {}


def node_plugin(item):
    """The node DaemonSet itself, or one of its Pods: the node service account in NAMESPACE with
    a controller owner reference to the DaemonSet, as the policy's nodePod requires."""
    meta = item.get("metadata") or {}
    if meta.get("namespace") != NAMESPACE:
        return False
    if item.get("kind") == "DaemonSet":
        return meta.get("name") == NODE_SA
    if item.get("kind") == "Pod":
        if (item.get("spec") or {}).get("serviceAccountName") != NODE_SA:
            return False
        return any(r.get("apiVersion") == "apps/v1" and r.get("kind") == "DaemonSet" and r.get("name") == NODE_SA
                   and r.get("controller") is True for r in meta.get("ownerReferences") or [])
    return False


def match_constraints_errors(spec):
    """The policy must match exactly the shipped scope: CREATE and UPDATE of pods and
    pods/ephemeralcontainers in the core group, every namespace and object, and no match
    conditions. Fields the API server defaults may be absent or at their default."""
    errors = []
    mc = spec.get("matchConstraints")
    if not isinstance(mc, dict):
        return ["policy has no matchConstraints"]
    unknown = set(mc) - {"resourceRules", "namespaceSelector", "objectSelector", "excludeResourceRules", "matchPolicy"}
    if unknown:
        errors.append(f"policy matchConstraints has unexpected fields {sorted(unknown)}")
    if mc.get("namespaceSelector") or mc.get("objectSelector"):
        errors.append("policy matchConstraints narrows the namespaces or objects it covers")
    if mc.get("excludeResourceRules"):
        errors.append("policy matchConstraints excludes resources")
    if mc.get("matchPolicy", "Equivalent") != "Equivalent":
        errors.append("policy matchConstraints matchPolicy is not Equivalent")
    rules = mc.get("resourceRules")
    rule = rules[0] if isinstance(rules, list) and len(rules) == 1 and isinstance(rules[0], dict) else None
    if (rule is None
            or set(rule) - {"apiGroups", "apiVersions", "operations", "resources", "scope", "resourceNames"}
            or rule.get("apiGroups") != [""] or rule.get("apiVersions") != ["v1"]
            or sorted(rule.get("operations") or []) != ["CREATE", "UPDATE"]
            or sorted(rule.get("resources") or []) != ["pods", "pods/ephemeralcontainers"]
            or rule.get("scope", "*") != "*" or rule.get("resourceNames")):
        errors.append("policy matchConstraints is not CREATE and UPDATE of pods and pods/ephemeralcontainers")
    if spec.get("matchConditions"):
        errors.append("policy has matchConditions, which the shipped policy does not")
    return errors


def tenant_violations(spec):
    out = []
    if spec.get("hostPID"):
        out.append("hostPID")
    if any("hostPath" in v for v in spec.get("volumes") or []):
        out.append("hostPath")
    for cls in CONTAINER_CLASSES:
        for c in spec.get(cls) or []:
            sc = c.get("securityContext") or {}
            if sc.get("privileged"):
                out.append(f"privileged {cls}")
            if any(str(a).upper() in CAPS for a in (sc.get("capabilities") or {}).get("add") or []):
                out.append(f"SYS_ADMIN/SYS_PTRACE/ALL in {cls}")
            if any(m.get("mountPropagation") == "Bidirectional" for m in c.get("volumeMounts") or []):
                out.append(f"Bidirectional mount in {cls}")
    return out


def check(items):
    errors = []
    by_kind = {}
    for item in items:
        by_kind.setdefault(item.get("kind"), []).append(item)

    policies = [p for p in by_kind.get("ValidatingAdmissionPolicy", []) if (p.get("metadata") or {}).get("name") == POLICY]
    if len(policies) != 1:
        errors.append(f"policy {POLICY} is not installed")
    else:
        spec = policies[0].get("spec") or {}
        if spec.get("failurePolicy") != "Fail":
            errors.append("policy failurePolicy is not Fail")
        if (spec.get("paramKind") or {}) != {"apiVersion": "v1", "kind": "ConfigMap"}:
            errors.append("policy paramKind is not a v1 ConfigMap")
        if not spec.get("validations"):
            errors.append("policy has no validations")
        errors.extend(match_constraints_errors(spec))
    bindings = [b for b in by_kind.get("ValidatingAdmissionPolicyBinding", [])
                if (b.get("spec") or {}).get("policyName") == POLICY]
    if len(bindings) != 1:
        errors.append(f"policy {POLICY} needs exactly one binding, found {len(bindings)}")
    else:
        spec = bindings[0].get("spec") or {}
        if spec.get("validationActions") != ["Deny"]:
            errors.append("binding validationActions is not exactly [Deny]")
        if spec.get("matchResources"):
            errors.append("binding narrows the namespaces or objects it covers")
        if spec.get("paramRef") != {"name": PARAMS, "namespace": NAMESPACE, "parameterNotFoundAction": "Deny"}:
            errors.append("binding paramRef is not the Flaminio ConfigMap with parameterNotFoundAction Deny")

    params = [c for c in by_kind.get("ConfigMap", [])
              if (c.get("metadata") or {}).get("name") == PARAMS and (c.get("metadata") or {}).get("namespace") == NAMESPACE]
    root, exempt = None, set()
    if len(params) != 1:
        errors.append(f"parameter ConfigMap {NAMESPACE}/{PARAMS} is missing")
    else:
        data = params[0].get("data") or {}
        root = data.get("kubeletRoot")
        if not isinstance(root, str) or not canonical(root):
            errors.append("kubeletRoot is not a canonical absolute path")
            root = None
        entries = [e for e in (data.get("exemptions") or "").split(",") if e != ""]
        for e in entries:
            if not EXEMPTION.match(e):
                errors.append(f"competing writer exemption: malformed entry {e!r}")
            elif e.split("/")[0] == NAMESPACE:
                errors.append(f"competing writer exemption: {e} is in the controlled namespace {NAMESPACE}")
            elif e in exempt:
                errors.append(f"competing writer exemption: duplicate entry {e}")
            exempt.add(e)

    daemonsets = [d for d in by_kind.get("DaemonSet", []) if node_plugin(d)]
    if len(daemonsets) != 1:
        errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} is missing")
    elif next(pod_specs(daemonsets[0]))[0].get("serviceAccountName") != NODE_SA:
        errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} does not run as its service account")

    for item in items:
        if node_plugin(item):
            continue
        meta = item.get("metadata") or {}
        what = f"{item.get('kind')} {meta.get('namespace')}/{meta.get('name')}"
        for spec, pod_meta in pod_specs(item):
            mirror = "kubernetes.io/config.mirror" in (pod_meta.get("annotations") or {})
            identity = f"{meta.get('namespace')}/{spec.get('serviceAccountName') or 'default'}"
            if identity == f"{NAMESPACE}/{NODE_SA}":
                errors.append(f"{what} uses the node plugin's service account")
            for v in spec.get("volumes") or []:
                path = (v.get("hostPath") or {}).get("path")
                if path is None:
                    continue
                if not canonical(path) or (root and overlaps(path, root)):
                    kind = "competing writer exemption" if identity in exempt else "overlapping hostPath manager"
                    errors.append(f"{kind}: {what} mounts hostPath {path!r}")
            if not mirror and identity not in exempt:
                for v in tenant_violations(spec):
                    errors.append(f"{what}: {v} outside the node plugin and audited exemptions")
    return errors


def main(argv):
    if len(argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    items = []
    try:
        for name in argv[1:]:
            with open(name, encoding="utf-8") as f:
                doc = json.load(f)
            items.extend(doc.get("items", []) if doc.get("kind", "").endswith("List") else [doc])
        if not all(isinstance(i, dict) for i in items):
            raise ValueError("every item must be an object")
    except (OSError, ValueError, AttributeError) as e:
        print(f"csi-install-check: bad input: {e}", file=sys.stderr)
        return 2
    try:
        errors = check(items)
    except (AttributeError, TypeError, KeyError) as e:
        print(f"csi-install-check: bad input: malformed object: {e}", file=sys.stderr)
        return 2
    for e in errors:
        print(f"csi-install-check: {e}", file=sys.stderr)
    if errors:
        return 1
    print("csi-install-check: ok")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
