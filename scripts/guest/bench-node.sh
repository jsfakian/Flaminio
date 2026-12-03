#!/usr/bin/env bash
# Path adapter: run each revision's own node functions with its own archived binary.
# No startup credentials or clock-profile downgrade is introduced for older revisions.
: "${BENCH_HASH:?}"
[[ $BENCH_HASH =~ ^[0-9a-f]{40}$ ]] || die "invalid benchmark commit hash"
bench_dir=$(bench_root)
archive="$bench_dir/$BENCH_HASH"
bench_io=$(bench_binary "$archive/dataplane/target/release/flaminio-io")
[[ $(realpath -e "$archive") == "$bench_dir/$BENCH_HASH" ]] || die "invalid archive root"
# shellcheck source=/dev/null
source "$archive/scripts/guest/common.sh"
# Its dispatcher is excluded so that the existing bin binding can be assigned first.
grep -qxF 'case "${1:-status}" in' "$archive/scripts/guest/node.sh" || die "unsupported archived node dispatcher"
# shellcheck source=/dev/null
source <(sed '/^case "${1:-status}" in/,$d' "$archive/scripts/guest/node.sh")
for operation in up down attach detach delete status volume_id; do
    declare -F "$operation" >/dev/null || die "archived node has no $operation function"
done
# The archived functions use this dynamic binding.
# shellcheck disable=SC2034
bin=$bench_io
# Older common.sh pins the deployed executable internally. Bind only the executable path;
# both revisions must understand and pass the same physical clock admission command.
clock_preflight() {
    sudo "$bench_io" clock-check --clock-contract "${CLOCK_CONTRACT:-/etc/flaminio/clock-contract.json}" --json ||
        die "benchmark revision refused the required physical clock contract"
}
case "${1:-status}" in
    clock-check) clock_preflight ;;
    up) [[ -z ${ATTACH:-} && -z ${TOKEN:-} ]] || die "legacy startup credentials refused"; clock_preflight >/dev/null; up ;;
    down) down ;;
    attach) attach ;;
    challenge) attach_challenge ;;
    detach) detach ;;
    delete) delete ;;
    status) status ;;
    device)
        volume_id
        answer=$(control "status $VOLUME")
        read -r ok row_volume state path rdev instance generation extra <<<"$answer"
        if [[ $ok == ok && $row_volume == "$VOLUME" && $state == running && -z $extra &&
              $rdev =~ ^[0-9]+:[0-9]+$ && $instance =~ ^[1-9][0-9]*$ && $generation =~ ^[1-9][0-9]*$ && $answer != *$'\n'* ]]; then
            ublk_device "$path"
            printf '%s\n' "$path"
        elif [[ $answer == 'error: usage: attach VOLUME TOKEN HANDOFF [MS] | detach VOLUME | delete VOLUME | status | clock-status | attach-challenge' ]]; then
            # Only the pre-15 grammar qualifies for this exact-volume single-device read.
            answer=$(control status)
            read -r ok row_volume path extra <<<"$answer"
            [[ $ok == ok && $row_volume == "$VOLUME" && -z $extra && $answer != *$'\n'* ]] || die "legacy status does not name $VOLUME"
            ublk_device "$path"
            printf '%s\n' "$path"
        else
            die "requested volume has no running device: $answer"
        fi
        ;;

    *) die "unsupported archived node operation" ;;
esac
