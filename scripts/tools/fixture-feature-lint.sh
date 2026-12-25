#!/usr/bin/env bash
# Usage: fixture-feature-lint.sh ROOT. Keeps the corruption fixture of the scrub's lab check
# (docs/issues/46, S11) out of every build but the lab's: cargo unifies features over a workspace,
# so one more line that enables the feature could put it anywhere. In every file of the repository
# but Markdown, the feature's name and --all-features occur only on the lines listed here, each of
# them there once, and as the condition of the fixture's own code. Run by `make lint`.
#
# This file is the only one it does not read. Its test, fixture-feature-lint-test.sh, writes neither.
set -euo pipefail
self=scripts/tools/fixture-feature-lint.sh
cd "${1:?usage: fixture-feature-lint.sh ROOT}"

crates=dataplane/crates
three='-p flaminio-store -p flaminio-node -p flaminio-io'
# shellcheck disable=SC2016 # the Makefile's variables, as they are written there
allowed=(
    # The declarations.
    "$crates/flaminio-store/Cargo.toml:lab-tools = []"
    "$crates/flaminio-node/Cargo.toml:lab-tools = [\"flaminio-store/lab-tools\"]"
    "$crates/flaminio-io/Cargo.toml:lab-tools = [\"flaminio-node/lab-tools\"]"
    # make test-fixture, make lint, make vm-lint, LAB_TOOLS=1 make deploy.
    'Makefile:cd $(DATAPLANE) && $(CARGO) test --locked --features flaminio-io/lab-tools '"$three"
    'Makefile:cd $(DATAPLANE) && $(CARGO) clippy --all-targets --features flaminio-io/lab-tools '"$three -- -D warnings"
    'scripts/lab.sh:$HOME/.cargo/bin/cargo clippy --release --all-targets --message-format=short --features flaminio-io/lab-tools '"$three -- -D warnings"
    'scripts/lab.sh:run_on_vm "$vm" "$SCRIPTS/guest/build.sh" -p flaminio-io --features flaminio-io/lab-tools'
    # The fuzz workspace: its manifest does not name the feature.
    'Makefile:cd $(DATAPLANE)/fuzz && $(CARGO) clippy --all-targets --all-features -- -D warnings && $(CARGO) fmt --check'
)
seen=$'\n'
bad=0

# The files that are not ignored: also those not added yet, which a deploy copies too.
list=$(mktemp)
trap 'rm -f "$list"' EXIT
git ls-files -z -co --exclude-standard >"$list"
files=()
while IFS= read -r -d '' f; do
    # Deleted in the working tree, a directory (a submodule), or no build input.
    [[ -f $f && $f != *.md && $f != "$self" ]] && files+=("$f")
done <"$list"
((${#files[@]} > 0)) || { echo "fixture-feature-lint: no files in $PWD" >&2; exit 1; }

rc=0
grep -aHnF -e lab-tools -e --all-features -- "${files[@]}" >"$list" || rc=$?
((rc <= 1)) || { echo "fixture-feature-lint: cannot read the files (above)" >&2; exit 1; }
while IFS= read -r hit; do
    file=${hit%%:*} text=${hit#*:}
    text=${text#*:}
    text=${text#"${text%%[![:space:]]*}"}
    ok=
    for a in "${allowed[@]}"; do
        [[ $file:$text == "$a" ]] || continue
        # Twice is once too often: only one of them was reviewed.
        [[ $seen == *$'\n'"$a"$'\n'* ]] || ok=1
        seen+=$a$'\n'
    done
    case $file in
        "$crates"/flaminio-store/src/*.rs | "$crates"/flaminio-node/src/*.rs | "$crates"/flaminio-io/src/*.rs | \
            "$crates"/flaminio-store/tests/*.rs | "$crates"/flaminio-node/tests/*.rs | "$crates"/flaminio-io/tests/*.rs)
            # The whole condition: any(...) around it would let other builds in.
            rest=${text//'cfg(feature = "lab-tools")'/}
            rest=${rest//'cfg(not(feature = "lab-tools"))'/}
            rest=${rest//'cfg!(feature = "lab-tools")'/}
            [[ $rest == *lab-tools* || $rest == *--all-features* ]] || ok=1
            ;;
    esac
    [[ -z $ok ]] || continue
    echo "fixture-feature-lint: the lab's fixture may get into another build: $hit" >&2
    bad=1
done <"$list"

for a in "${allowed[@]}"; do
    [[ $seen == *$'\n'"$a"$'\n'* ]] && continue
    echo "fixture-feature-lint: gone, so take it off the list: $a" >&2
    bad=1
done
((bad == 0)) || exit 1
echo "fixture-feature-lint: ok"
