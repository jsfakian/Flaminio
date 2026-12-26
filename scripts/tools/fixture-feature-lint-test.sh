#!/usr/bin/env bash
# Checks fixture-feature-lint.sh on this tree, and on copies of the files it lists that are doctored
# to bring the lab's fixture into another build (docs/issues/46, S11). Run by `make lint`.
#
# The lint reads this file too: the feature's name and cargo's flag for all of them are put
# together here, and are on no line.
set -uo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
lint=$root/scripts/tools/fixture-feature-lint.sh
name=$(printf 'lab-%s' tools)
all=$(printf -- '--all-%s' features)
t=$(mktemp -d)
trap 'rm -rf "${t:?}"' EXIT
fail() {
    echo "FAIL: $*" >&2
    exit 1
}

bash "$lint" "$root" >"$t/out" 2>&1 || fail "this tree: $(<"$t/out")"

crates=dataplane/crates
# A repository with the files that name the feature, each as it is here.
tree() {
    rm -rf "$t/repo"
    mkdir -p "$t/repo"
    (cd "$root" && tar -cf - Makefile scripts/lab.sh scripts/tools "$crates"/flaminio-{store,node,io} dataplane/Cargo.toml \
        dataplane/fuzz/Cargo.toml .github/workflows/ci.yml) | tar -xf - -C "$t/repo" || fail "cannot copy the tree"
    git -C "$t/repo" init -q || fail "git init"
    git -C "$t/repo" add -A || fail "git add"
}
passes() { # WHAT
    bash "$lint" "$t/repo" >"$t/out" 2>&1 || fail "$1: refused: $(<"$t/out")"
}
refused() { # WHAT FILE: the refusal names the file
    if bash "$lint" "$t/repo" >"$t/out" 2>&1; then fail "$1: passed"; fi
    grep -qF -- "$2" "$t/out" || fail "$1: $2 is not named: $(<"$t/out")"
}
# A copy with LINE at the end of FILE, which may be new.
doctored() { # WHAT FILE LINE
    tree
    mkdir -p "$(dirname "$t/repo/$2")"
    printf '%s\n' "$3" >>"$t/repo/$2"
    git -C "$t/repo" add -Af || fail "$1: git"
    refused "$1" "$2"
}

tree
passes "the copy"
printf 'cargo build --features %s\n' "$name" >"$t/repo/NOTES.md"
passes "a text about it"
printf '/ignored/\n' >"$t/repo/.gitignore"
mkdir "$t/repo/ignored"
printf '%s\n' "$name" >"$t/repo/ignored/x"
passes "an ignored file"
printf 'cargo build --features %s\n' "$name" >"$t/repo/new.sh"
refused "a file not added yet" new.sh

doctored "a default feature" "$crates/flaminio-io/Cargo.toml" "default = [\"$name\"]"
doctored "a default feature over two lines" "$crates/flaminio-store/Cargo.toml" "$(printf 'default = [\n  "%s",\n]' "$name")"
doctored "a third feature" "$crates/flaminio-node/Cargo.toml" "extra = [\"$name\"]"
doctored "a dependency that enables it" "$crates/flaminio-bench/Cargo.toml" \
    "flaminio-store = { path = \"../flaminio-store\", features = [\"$name\"] }"
doctored "the workspace's dependency" dataplane/Cargo.toml "flaminio-store = { features = [\"$name\"] }"
doctored "the fuzz workspace's dependency" dataplane/fuzz/Cargo.toml "flaminio-io = { features = [\"$name\"] }"
doctored "a declaration in another crate" "$crates/flaminio-bench/Cargo.toml" "$name = []"
doctored "a cargo alias" dataplane/.cargo/config.toml "b = \"build --features flaminio-io/$name\""
doctored "a cargo alias for all" .cargo/config.toml "b = [\"build\", \"$all\"]"
doctored "a Dockerfile" deploy/Dockerfile "RUN cargo build --release --features flaminio-io/$name"
doctored "a Dockerfile for all" deploy/Dockerfile "RUN cargo build --release $all"
doctored "a script" scripts/guest/build.sh "cargo build --release --features flaminio-io/$name"
doctored "a script for all" scripts/guest/build.sh "cargo build --release $all"
doctored "a script test" scripts/tools/deploy-test.sh "cargo build $all"
doctored "this test" scripts/tools/fixture-feature-lint-test.sh "cargo build --features $name"
doctored "a copy of the lint" scripts/fixture-feature-lint.sh "cargo build --features $name"
doctored "the Makefile" Makefile "	cd dataplane && cargo build --features flaminio-io/$name"
doctored "the Makefile, for all" Makefile "	cd dataplane && cargo clippy --all-targets $all -- -D warnings"
doctored "a workflow" .github/workflows/ci.yml "      - run: cargo test --features flaminio-io/$name"
doctored "a file with bytes that are no text" tool.bin "$(printf '\001\377')$name"
doctored "the condition in another crate" "$crates/flaminio-bench/src/main.rs" "#[cfg(feature = \"$name\")]"
doctored "a build script" "$crates/flaminio-io/build.rs" "println!(\"cargo:rustc-cfg=feature=\\\"$name\\\"\");"
doctored "a wider condition" "$crates/flaminio-io/src/x.rs" "#[cfg(any(feature = \"$name\", unix))]"
doctored "a source with more than the condition" "$crates/flaminio-io/src/x.rs" "#[cfg(feature = \"$name\")] // $name"

# A line of the list a second time, or on another file, or no more.
line=$(grep -F "test --locked --features flaminio-io/$name" "$root/Makefile") || fail "no line of make test-fixture"
doctored "an allowed line twice" Makefile "$line"
doctored "an allowed line elsewhere" scripts/lab.sh "$line"
tree
grep -vF "test --locked --features flaminio-io/$name" "$root/Makefile" >"$t/repo/Makefile"
refused "a line that is gone" "gone, so take it off the list: Makefile"

# What it cannot read it does not pass.
if bash "$lint" "$t/none" >"$t/out" 2>&1; then fail "no directory: passed"; fi
mkdir "$t/empty"
if GIT_CEILING_DIRECTORIES=$t bash "$lint" "$t/empty" >"$t/out" 2>&1; then fail "no repository: passed"; fi
echo "fixture-feature-lint-test: ok"
