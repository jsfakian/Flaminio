#!/usr/bin/env python3
"""Check the pinned package inventory and the three approved libublk source changes."""
import hashlib
import json
from pathlib import Path
import sys

base = Path(__file__).resolve().parent
manifest = json.loads((base / "libublk.provenance.json").read_text())
root = base / "libublk"
expected = manifest["files"]
actual = {
    path.relative_to(root).as_posix()
    for path in root.rglob("*")
    if path.is_file() and path.relative_to(root).as_posix() not in manifest["omitted"]
}
errors = []
if hashlib.sha256((base / "libublk.patch").read_bytes()).hexdigest() != manifest["patch_sha256"]:
    errors.append("patch provenance hash differs")
if actual != set(expected):
    errors.append(f"package inventory differs: {sorted(actual ^ set(expected))}")
changed = set()
for name, facts in expected.items():
    path = root / name
    if path.is_symlink() or not path.is_file():
        errors.append(f"not a packaged regular file: {name}")
        continue
    if hashlib.sha256(path.read_bytes()).hexdigest() != facts["vendored_sha256"]:
        errors.append(f"source hash differs: {name}")
    if facts["vendored_sha256"] != facts["upstream_sha256"]:
        changed.add(name)
if changed != {"src/ctrl.rs", "src/io.rs"}:
    errors.append(f"unexpected patched files: {sorted(changed)}")
for graph, expected_path in [(base.parent / "Cargo.toml", 'path = "vendor/libublk"'),
                             (base.parent / "fuzz/Cargo.toml", 'path = "../vendor/libublk"')]:
    text = graph.read_text()
    if "[patch.crates-io]" not in text or expected_path not in text:
        errors.append(f"Cargo graph does not use this package: {graph}")
if errors:
    sys.exit("vendored libublk: " + "; ".join(errors))
print("vendored libublk: pinned source and approved patches match")
