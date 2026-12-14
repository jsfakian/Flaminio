#!/usr/bin/env bash
# Installs the Rust toolchains and cargo tools a CI job needs, at the repository's pins, on a
# GitHub-hosted Ubuntu runner (docs/ci.md; .github/actions/setup calls it). Needs rustup.
#   scripts/ci/toolchain.sh [nightly] [check-tools]
#     (always)      the pinned stable toolchain, with rustfmt and clippy
#     nightly       the Makefile's dated nightly: Miri, the sanitizers (rebuilding std), cargo-fuzz
#     check-tools   cargo-deny, cargo-machete and cargo-fuzz
set -euo pipefail
cd "$(dirname "$0")/../.."

pinned=$(sed -n 's/^channel = "\(.*\)"/\1/p' dataplane/rust-toolchain.toml)
nightly=$(sed -n 's/^NIGHTLY *?= *//p' Makefile)
rustup toolchain install "$pinned" --profile minimal -c rustfmt -c clippy
for what in "$@"; do
    case $what in
        nightly) rustup toolchain install "$nightly" --profile minimal -c miri -c rust-src ;;
        check-tools)
            cargo "+$pinned" install --locked -q \
                cargo-deny@0.20.2 cargo-machete@0.9.2 cargo-fuzz@0.13.2
            ;;
        *) sed -n '2,7p' "$0" >&2; exit 2 ;;
    esac
done
