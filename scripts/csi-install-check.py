#!/usr/bin/env python3
"""Check a cluster against the Flaminio CSI node's path ownership contract (issue #79).

The kubelet must be the only external writer of the CSI volume paths
(docs/issues/79/kubelet-cleanup-contract.md). deploy/csi/admission.yaml denies new writers;
this check also covers what admission does not see (objects created before the policy) and
the policy's own installation. It rejects:

- a missing or weakened policy: failurePolicy, paramKind, match constraints, variables or
  validations other than the shipped deploy/csi/admission.yaml's (fields the API server
  defaults aside), any match condition, a binding that does not Deny in every namespace, or a
  missing parameter ConfigMap;
- a competing writer exemption: a malformed, duplicate or wildcard entry, one in
  flaminio-system, one naming the node plugin's own identity, or an exempt agent's Pod or
  workload with a Bidirectional mount;
- an overlapping hostPath manager: any Pod or workload, exempt or not, with a hostPath at,
  above or below the kubelet root, or a non-canonical hostPath; an exempt agent's hostPath of
  /proc (or below it), /sys, /run, /var/run, /var or /var/lib;
- any Pod or workload other than the flaminio-csi-node DaemonSet using its service account
  (a Pod is the DaemonSet's only with a controller owner reference carrying its uid), and an
  ephemeral container in a node plugin Pod;
- a pre-existing tenant Pod or workload the policy would deny (privileged, hostPID,
  SYS_ADMIN/SYS_PTRACE/ALL, hostPath, Bidirectional), in any container class. Only a Pod
  annotated kubernetes.io/config.mirror with a controller owner reference to its own Node is a
  mirror Pod, exempt from these but Bidirectional, which only the node plugin may use;
- a node DaemonSet or node plugin Pod through which anything but the node plugin's kubelet
  root mount reaches the node state (its --node-state-dir, by default
  /var/lib/kubelet/plugins/csi.flaminio.io/node-state): a sidecar or other container with a
  hostPath at, above or below it, or the node plugin with such a hostPath beside its kubelet
  root (79-U7b-F-1);
- a node DaemonSet whose flaminio-csi container does not run `<program> node` with flags only
  (Go's flag package stops at "--" and at the first non-flag word, and the plugin refuses to
  start with anything left), does not pass exactly one --kubelet-root among those flags, or
  passes one other than the parameter ConfigMap's kubeletRoot (79-U7a-R1-6, 79-U7b-9).
  Each node's inventory (/etc/flaminio/kubelet-inventory.json) is on the host, out of this
  check's reach: the node plugin refuses to start unless its inventory names that same
  --kubelet-root (79-U7a-1), so the two checks together bind all three.

Before the first install, check the planned objects against the live workloads: the policy,
binding and ConfigMap of admission.yaml (with your exemptions) and the node DaemonSet of the
rendered driver.yaml, as `kubectl apply --dry-run=client -o json -f FILE` prints them, in
place of the installed ones. Then check the live installation.

Usage (read-only):
  kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings -o json >policy.json
  kubectl get configmap -n flaminio-system flaminio-csi-admission -o json >params.json
  kubectl get pods,daemonsets,deployments,statefulsets,replicasets,replicationcontrollers,jobs,cronjobs \\
      -A -o json >workloads.json
  scripts/csi-install-check.py policy.json params.json workloads.json
It reads the shipped policy from deploy/csi/admission.yaml next to this script.
Each file holds one JSON object, a List, or objects printed back to back.
Exit status 0: the installation passes; 1: it does not (reasons on stderr); 2: bad input.
"""
import json
import os
import re
import sys

POLICY = "flaminio-csi-node-paths"
NAMESPACE = "flaminio-system"
NODE_SA = "flaminio-csi-node"
NODE_CONTAINER = "flaminio-csi"
# The node plugin's defaults (control/cmd/flaminio-csi/main.go).
DEFAULT_KUBELET_ROOT = "/var/lib/kubelet"
DEFAULT_NODE_STATE = "/var/lib/kubelet/plugins/csi.flaminio.io/node-state"
PARAMS = "flaminio-csi-admission"
CAPS = {"SYS_ADMIN", "CAP_SYS_ADMIN", "SYS_PTRACE", "CAP_SYS_PTRACE", "ALL", "CAP_ALL"}
LABEL = r"[a-z0-9]([-a-z0-9]*[a-z0-9])?"
EXEMPTION = re.compile(rf"{LABEL}/{LABEL}(\.{LABEL})*")
CONTAINER_CLASSES = ("containers", "initContainers", "ephemeralContainers")
# Host trees an exempt agent may not mount even away from the kubelet root (as the policy).
AGENT_DENIED = {"/proc", "/sys", "/run", "/var/run", "/var", "/var/lib"}
SHIPPED = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "deploy", "csi", "admission.yaml")
YAML_KEY = re.compile(r"([A-Za-z][A-Za-z0-9]*):(?: (.+))?")
YAML_PLAIN_TYPED = re.compile(r"(?i)true|false|yes|no|on|off|null|~|[-+.0-9].*")


def read_shipped(path):
    """The documents of the shipped admission.yaml, read with a strict reader of the YAML
    subset that file uses (the checks need nothing outside the standard library): block
    mappings and sequences, flow sequences of scalars, '>-' folded scalars of equally indented
    lines, quoted and plain string scalars, and whole-line comments. Anything else is a
    ValueError. A misread can only make the installed policy differ: it fails closed."""
    with open(path, encoding="utf-8") as f:
        text = f.read()
    docs, lines = [], []
    for raw in text.split("\n") + ["---"]:
        if "\t" in raw:
            raise ValueError(f"{path}: tab")
        if raw.rstrip() == "---":
            if lines:
                value, i = _yaml_block(lines, 0, lines[0][0])
                if i != len(lines):
                    raise ValueError(f"{path}: unsupported line {lines[i][1]!r}")
                docs.append(value)
            lines = []
        elif raw.strip() and not raw.strip().startswith("#"):
            lines.append((len(raw) - len(raw.lstrip(" ")), raw.strip()))
    return docs


def _yaml_block(lines, i, indent):
    if not lines[i][1].startswith("- "):
        return _yaml_mapping(lines, i, indent)
    out = []
    while i < len(lines) and lines[i][0] == indent and lines[i][1].startswith("- "):
        rest = lines[i][1][2:]
        if YAML_KEY.fullmatch(rest):
            lines[i] = (indent + 2, rest)
            value, i = _yaml_mapping(lines, i, indent + 2)
        else:
            value, i = _yaml_scalar(rest), i + 1
        out.append(value)
    return out, i


def _yaml_mapping(lines, i, indent):
    out = {}
    while i < len(lines) and lines[i][0] == indent and not lines[i][1].startswith("- "):
        m = YAML_KEY.fullmatch(lines[i][1])
        if not m or m.group(1) in out:
            raise ValueError(f"unsupported or duplicate line {lines[i][1]!r}")
        key, rest = m.group(1), m.group(2)
        i += 1
        if rest is None:
            if i == len(lines) or lines[i][0] <= indent:
                raise ValueError(f"{key} has no value")
            out[key], i = _yaml_block(lines, i, lines[i][0])
        elif rest == ">-":
            start = i
            while i < len(lines) and lines[i][0] > indent:
                i += 1
            if i == start or len({n for n, _ in lines[start:i]}) != 1:
                raise ValueError(f"{key}: unsupported folded scalar")
            out[key] = " ".join(t for _, t in lines[start:i])
        else:
            out[key] = _yaml_scalar(rest)
    if i < len(lines) and lines[i][0] > indent:
        raise ValueError(f"unexpected indentation at {lines[i][1]!r}")
    return out, i


def _yaml_scalar(s):
    if s.startswith("[") and s.endswith("]"):
        inner = s[1:-1]
        if "[" in inner or "]" in inner or "{" in inner:
            raise ValueError(f"unsupported flow sequence {s!r}")
        return [_yaml_scalar(x.strip()) for x in inner.split(",")] if inner.strip() else []
    if s[0] in "\"'":
        if len(s) < 2 or s[-1] != s[0] or s[0] in s[1:-1] or "\\" in s:
            raise ValueError(f"unsupported quoted scalar {s!r}")
        return s[1:-1]
    if s[0] in "[]{}&*!|>%@`#,?:-" or " #" in s or ": " in s or s.endswith(":") or YAML_PLAIN_TYPED.fullmatch(s):
        raise ValueError(f"unsupported plain scalar {s!r}")
    return s


def shipped_policy(path=SHIPPED):
    """The shipped ValidatingAdmissionPolicy's spec."""
    found = [d for d in read_shipped(path) if isinstance(d, dict) and d.get("kind") == "ValidatingAdmissionPolicy"
             and (d.get("metadata") or {}).get("name") == POLICY]
    if len(found) != 1:
        raise ValueError(f"{path}: no single policy {POLICY}")
    return found[0]["spec"]


def match_normalized(mc):
    """Match constraints with the API server's defaults filled in and rule lists as sets."""
    mc = dict(mc or {})
    mc.setdefault("matchPolicy", "Equivalent")
    for k in ("namespaceSelector", "objectSelector", "excludeResourceRules"):
        if not mc.get(k):
            mc.pop(k, None)
    rules = []
    for r in mc.get("resourceRules") or []:
        r = dict(r)
        r.setdefault("scope", "*")
        if not r.get("resourceNames"):
            r.pop("resourceNames", None)
        for k in ("apiGroups", "apiVersions", "operations", "resources"):
            r[k] = sorted(r.get(k) or [])
        rules.append(r)
    mc["resourceRules"] = sorted(rules, key=lambda r: json.dumps(r, sort_keys=True))
    return mc


def shipped_errors(spec, shipped):
    """The installed policy must enforce exactly the shipped rules."""
    errors = [f"policy {k} differs from the shipped deploy/csi/admission.yaml"
              for k in ("failurePolicy", "paramKind", "variables", "validations") if spec.get(k) != shipped.get(k)]
    if match_normalized(spec.get("matchConstraints")) != match_normalized(shipped.get("matchConstraints")):
        errors.append("policy matchConstraints differs from the shipped deploy/csi/admission.yaml")
    return errors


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


def node_plugin(item, ds_uid=None):
    """The node DaemonSet itself, or one of its Pods: the node service account in NAMESPACE with
    a controller owner reference to the DaemonSet, as the policy's nodePod requires, carrying
    the DaemonSet's uid ds_uid."""
    meta = item.get("metadata") or {}
    if meta.get("namespace") != NAMESPACE:
        return False
    if item.get("kind") == "DaemonSet":
        return meta.get("name") == NODE_SA
    if item.get("kind") == "Pod":
        if (item.get("spec") or {}).get("serviceAccountName") != NODE_SA:
            return False
        return bool(ds_uid) and any(r.get("apiVersion") == "apps/v1" and r.get("kind") == "DaemonSet" and r.get("name") == NODE_SA
                                    and r.get("uid") == ds_uid and r.get("controller") is True for r in meta.get("ownerReferences") or [])
    return False


def node_flags(spec):
    """The flags the node plugin's flaminio-csi container in a Pod spec passes, as a dict of
    each flag's values in order, and the words Go's flag package would leave unread; None
    without that container. The argv is command + args: the program, the mode, then the flags,
    read exactly as Go's flag package reads them (-name or --name, with = or as the next word,
    since every node flag takes a value), stopping at "--" (consumed) and at the first non-flag
    word. Without a command the program and mode come from the image, so nothing is read and
    everything is left over."""
    containers = [c for c in spec.get("containers") or [] if c.get("name") == NODE_CONTAINER]
    if len(containers) != 1:
        return None
    command = [str(w) for w in containers[0].get("command") or []]
    words = command + [str(w) for w in containers[0].get("args") or []]
    if not command or len(words) < 2 or words[1] != "node":
        return {}, words
    values, i = {}, 2
    while i < len(words):
        w = words[i]
        if len(w) < 2 or w[0] != "-":
            break
        if w == "--":
            i += 1
            break
        name, eq, value = w[2:].partition("=") if w[1] == "-" else w[1:].partition("=")
        if not eq:
            value = words[i + 1] if i + 1 < len(words) else None
            i += 1
        i += 1
        values.setdefault(name, []).append(value)
    return values, words[i:]


def node_state_errors(spec, what):
    """79-U7b-F-1: the node state (the last --node-state-dir, as Go's flag package keeps it,
    or its default, also without a single flaminio-csi container) is reached only through a hostPath above it in the flaminio-csi container
    (the kubelet root's). No other container in any class mounts a hostPath at, above or below
    it (the sidecars mount only the socket directory beside it), and flaminio-csi mounts no
    hostPath at or below it, a separate mount of the state. A hostPath that is not canonical
    counts as overlapping."""
    flags = node_flags(spec) or ({}, [])
    state = (flags[0].get("node-state-dir") or [DEFAULT_NODE_STATE])[-1]
    if not isinstance(state, str) or not canonical(state):
        return [f"{what}: --node-state-dir {state!r} is not a canonical absolute path"]
    paths = {v.get("name"): (v.get("hostPath") or {}).get("path") for v in spec.get("volumes") or [] if "hostPath" in v}
    errors = []
    for cls in CONTAINER_CLASSES:
        for c in spec.get(cls) or []:
            plugin = cls == "containers" and c.get("name") == NODE_CONTAINER
            for m in c.get("volumeMounts") or []:
                path = paths.get(m.get("name"))
                if path is None:
                    continue
                if not isinstance(path, str) or not canonical(path):
                    bad = True
                elif plugin:
                    bad = path == state or path.startswith(state + "/")
                else:
                    bad = overlaps(path, state)
                if bad:
                    who = "the node plugin" if plugin else f"{cls} {c.get('name')!r}"
                    where = "at or below" if plugin else "at, above or below"
                    errors.append(f"{what}: {who} mounts hostPath {path!r}, {where} the node state {state!r}")
    return errors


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


def mirror_pod(item, spec, pod_meta):
    """A mirror Pod: a Pod (never a workload template) annotated kubernetes.io/config.mirror
    with a controller owner reference to the Node it runs on, as the kubelet creates it."""
    if item.get("kind") != "Pod" or "kubernetes.io/config.mirror" not in (pod_meta.get("annotations") or {}):
        return False
    node = spec.get("nodeName")
    return bool(node) and any(r.get("apiVersion") == "v1" and r.get("kind") == "Node" and r.get("name") == node
                              and r.get("controller") is True for r in pod_meta.get("ownerReferences") or [])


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
    return out


def bidirectional_classes(spec):
    """The container classes of a Pod spec with a Bidirectional mount, each once."""
    return [cls for cls in CONTAINER_CLASSES
            if any(m.get("mountPropagation") == "Bidirectional" for c in spec.get(cls) or [] for m in c.get("volumeMounts") or [])]


def check(items, shipped):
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
        errors.extend(shipped_errors(spec, shipped))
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
            if not EXEMPTION.fullmatch(e):
                errors.append(f"competing writer exemption: malformed entry {e!r}")
            elif e.split("/")[0] == NAMESPACE:
                errors.append(f"competing writer exemption: {e} is in the controlled namespace {NAMESPACE}")
            elif e in exempt:
                errors.append(f"competing writer exemption: duplicate entry {e}")
            exempt.add(e)

    daemonsets = [d for d in by_kind.get("DaemonSet", []) if node_plugin(d)]
    ds_uid = None
    if len(daemonsets) != 1:
        errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} is missing")
    elif next(pod_specs(daemonsets[0]))[0].get("serviceAccountName") != NODE_SA:
        errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} does not run as its service account")
    else:
        ds_uid = (daemonsets[0].get("metadata") or {}).get("uid")
    if len(daemonsets) == 1:
        roots = node_flags(next(pod_specs(daemonsets[0]))[0])
        if roots is not None:
            flags, unread = roots
            roots = flags.get("kubelet-root", [])
            if unread:
                errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} {NODE_CONTAINER} container is not '<program> node' and flags only: "
                              f"Go's flag package leaves {unread!r} unread, and the node plugin refuses to start")
        if roots is None:
            errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} has no single {NODE_CONTAINER} container")
        elif len(roots) != 1:
            errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} does not pass exactly one --kubelet-root")
        elif root and roots[0] != root:
            errors.append(f"DaemonSet {NAMESPACE}/{NODE_SA} --kubelet-root {roots[0]!r} differs from the ConfigMap's kubeletRoot {root!r}")

    for item in items:
        meta = item.get("metadata") or {}
        what = f"{item.get('kind')} {meta.get('namespace')}/{meta.get('name')}"
        if node_plugin(item, ds_uid):
            if (item.get("spec") or {}).get("ephemeralContainers"):
                errors.append(f"{what}: an ephemeral container in the node plugin's Pod")
            for spec, _ in pod_specs(item):
                errors.extend(node_state_errors(spec, what))
            continue
        for spec, pod_meta in pod_specs(item):
            mirror = mirror_pod(item, spec, pod_meta)
            identity = f"{meta.get('namespace')}/{spec.get('serviceAccountName') or 'default'}"
            # Only the node plugin may use Bidirectional propagation: not a mirror Pod, not an
            # exempt agent (79-U7b-F-2).
            for cls in bidirectional_classes(spec):
                kind = "competing writer exemption: " if identity in exempt else ""
                errors.append(f"{kind}{what}: Bidirectional mount in {cls} outside the node plugin")
            if identity == f"{NAMESPACE}/{NODE_SA}":
                errors.append(f"{what} uses the node plugin's service account")
            for v in spec.get("volumes") or []:
                path = (v.get("hostPath") or {}).get("path")
                if path is None:
                    continue
                if not canonical(path) or (root and overlaps(path, root)):
                    kind = "competing writer exemption" if identity in exempt else "overlapping hostPath manager"
                    errors.append(f"{kind}: {what} mounts hostPath {path!r}")
                elif identity in exempt and (path in AGENT_DENIED or path.startswith("/proc/")):
                    errors.append(f"competing writer exemption: {what} mounts host tree {path!r}")
            if not mirror and identity not in exempt:
                for v in tenant_violations(spec):
                    errors.append(f"{what}: {v} outside the node plugin and audited exemptions")
    return errors


def json_values(text):
    """The JSON values in text: one object, a List, or values printed back to back (as
    `kubectl apply --dry-run=client -o json` prints several objects). Anything else is a
    ValueError."""
    decoder, values, i = json.JSONDecoder(), [], 0
    while True:
        while i < len(text) and text[i] in " \t\n\r":
            i += 1
        if i == len(text):
            break
        value, i = decoder.raw_decode(text, i)
        values.append(value)
    if not values:
        raise ValueError("no JSON value")
    return values


def main(argv):
    if len(argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    items = []
    try:
        for name in argv[1:]:
            with open(name, encoding="utf-8") as f:
                docs = json_values(f.read())
            for doc in docs:
                items.extend(doc.get("items", []) if doc.get("kind", "").endswith("List") else [doc])
        if not all(isinstance(i, dict) for i in items):
            raise ValueError("every item must be an object")
        shipped = shipped_policy()
    except (OSError, ValueError, AttributeError) as e:
        print(f"csi-install-check: bad input: {e}", file=sys.stderr)
        return 2
    try:
        errors = check(items, shipped)
    except (AttributeError, TypeError, KeyError, ValueError) as e:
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
