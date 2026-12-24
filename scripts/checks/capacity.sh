#!/usr/bin/env bash
# Lab check for #72: the capacity ledgers of fl-a and fl-b, on volumes of its own (one replica,
# chunks of 256 MiB):
#   1. capacity-init finishes; both nodes have a ledger and a report, and room;
#   2. a volume larger than every store together is refused, and changes no ledger;
#   3. a volume that fills fl-a to the soft watermark is placed there whole, and charged exactly;
#   4. one more chunk moves from fl-b to fl-a, up to the hard watermark, and is charged;
#   5. both volumes deleted, both ledgers are as they were.
# It refuses, with nothing changed, while a deletion waits for a node or a node is draining, and it needs
# hosts that can attach a volume: a chunk moves only once its first copy exists. Nothing else may create, move
# or delete meanwhile. It writes no data and formats nothing. After a failure it names the volumes that are
# left, with the command that deletes them.
#   make capacity-check
set -euo pipefail
unset ENV_VARS BENCH_HASH FLAMINIO_IO AS DEVICE
export FORMAT=0
# lab.sh's functions: with `help` it runs nothing else.
# shellcheck source=../lab.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lab.sh" help >/dev/null

CHUNK=268435456
run=cap-$(date +%s)
made=() # this run's volumes, not yet deleted
nodes=""

admin() { metactl "$VM_A" "$VM_A" "$@"; }

read_nodes() {
    nodes=$(admin nodes) || die "cannot read the nodes"
    [[ -n $nodes ]] || die "the list of the nodes is empty"
}

# figures NODE: "LEDGER_BYTES LEDGER_SLOTS USED_BYTES USED_SLOTS ROOM_SOFT ROOM_HARD", rooms in chunks, by
# meta/domain's rule (Room). Nothing without a ledger and a report.
figures() {
    jq -r --arg n "$1" --argjson chunk "$CHUNK" '
        def num: (. // "0") | tonumber;
        .nodes[]? | select(.id == $n and .alive) | .capacity // {} | select(.ledger and .report)
        | (.report | {total: (.dataBytes | num), used: ((.usedBytes | num) + (.quarantinedBytes | num)), slots: (.slots | num), taken: (.slotsUsed | num)}) as $r
        | (.committedBytes | num) as $bytes | (.committedSlots | num) as $slots
        | def room($ppm): [(($r.total * $ppm / 1000000 | floor) - ([$bytes, $r.used] | max)) / $chunk,
                           ($r.slots * $ppm / 1000000 | floor) - ([$slots, $r.taken] | max)] | [(min | floor), 0] | max;
          [$bytes, $slots, $r.used, $r.taken, room(800000), room(950000)] | map(tostring) | join(" ")' <<<"$nodes"
}

# ledger NODE: "BYTES SLOTS"
ledger() {
    local f
    f=$(figures "$1") || die "cannot read the figures of $1"
    [[ -n $f ]] || die "$1 has no capacity ledger or report any more"
    cut -d' ' -f1,2 <<<"$f"
}

charged() { # NODE BEFORE CHUNKS: its ledger is BEFORE and CHUNKS more
    local bytes slots now
    read -r bytes slots <<<"$2"
    now=$(ledger "$1")
    [[ $now == "$((bytes + $3 * CHUNK)) $((slots + $3))" ]] ||
        die "$1's ledger (bytes, slots) is $now, not $2 and $3 chunks more"
}

# shellcheck disable=SC2317 # through wait_for
settled() {
    local out
    nodes=$(admin nodes) || return 1
    out=$(ledger "$VM_A") && [[ $out == "$before_a" ]] && out=$(ledger "$VM_B") && [[ $out == "$before_b" ]]
}

# shellcheck disable=SC2317 # through wait_for
first_copy_made() {
    [[ $(admin get "$1" | jq '(.volume.chunks | length) == 1 and (.volume.chunks[0].initialPendingRefs // [] | length) == 0') == true ]]
}

# shellcheck disable=SC2317 # by a trap
left_behind() {
    local v
    for v in "${made[@]}"; do warn "$v may be left: VOL=$v make vol-delete"; done
}

(($# == 0)) || die "usage: make capacity-check"
read_nodes
out=$(jq -r '[.nodes[]? | select(.draining and (.id | IN($ARGS.positional[]))) | .id] | join(" ")' --args "$VM_A" "$VM_B" <<<"$nodes")
[[ -z $out ]] || die "draining: $out. Undrain first"
out=$(admin tombstones | jq -r '[.tombstones[]?.volume] | join(" ")') || die "cannot list the deletions"
[[ -z $out ]] || die "deletions wait for a node ($out): they would change the ledgers meanwhile"

admin capacity-init >/dev/null || die "capacity-init did not finish (exit $?)"
read_nodes
for vm in "$VM_A" "$VM_B"; do
    out=$(figures "$vm")
    [[ -n $out ]] || die "$vm has no capacity ledger or report: make deploy, make node-up"
done
before_a=$(ledger "$VM_A") before_b=$(ledger "$VM_B")
read -r bytes slots used taken soft hard <<<"$(figures "$VM_A")"
figures_a="ledger $bytes B and $slots slots, used $used B and $taken slots, room for $soft chunks at soft and $hard at hard"
((used <= bytes && taken <= slots)) || die "$VM_A holds copies that no record names: $figures_a"
((soft >= 1 && hard > soft)) || die "$VM_A has too little room for this check: $figures_a"
out=$(figures "$VM_B")
[[ $(cut -d' ' -f5 <<<"$out") -ge 1 ]] || die "$VM_B has no room for a chunk"
log "$VM_A: $figures_a"

trap left_behind EXIT
total=$(jq -r --argjson chunk "$CHUNK" '[.nodes[]?.capacity.report.dataBytes // "0" | tonumber] | add / $chunk | ceil * $chunk' <<<"$nodes")
made+=("$run-x")
rc=0
meta_try create "$run-x" "$total" 1 1 256M || rc=$?
[[ $rc == 1 && $META_ERR == *"code = ResourceExhausted"* ]] || die "a volume of $total bytes was not refused for its size (exit $rc): $META_ERR"
meta_try get "$run-x" && die "the refused volume exists"
[[ $META_ERR == *"code = NotFound"* ]] || die "cannot tell whether the refused volume exists: $META_ERR"
made=()
read_nodes
charged "$VM_A" "$before_a" 0
charged "$VM_B" "$before_b" 0
log "a volume of $total bytes is refused, and charges nothing"

made+=("$run-a")
admin create "$run-a" "$((soft * 256))M" 1 1 256M "$VM_A" >/dev/null || die "a volume of the $soft chunks that $VM_A has room for was refused"
[[ $(admin get "$run-a" | jq --arg n "$VM_A" --argjson c "$soft" "(.volume.chunks | length) == \$c and all(.volume.chunks[]; ($chunk_replica_nodes) == [\$n])") == true ]] ||
    die "$run-a is not on $VM_A alone"
read_nodes
charged "$VM_A" "$before_a" "$soft"
charged "$VM_B" "$before_b" 0
[[ $(figures "$VM_A" | cut -d' ' -f5) == 0 ]] || die "$VM_A has room at soft still: $(figures "$VM_A")"
log "$run-a fills $VM_A to the soft watermark: $soft chunks charged"

made+=("$run-b")
admin create "$run-b" 256M 1 1 256M "$VM_B" >/dev/null || die "creating $run-b failed"
VOL=$run-b cmd_vol attach "$VM_B" >/dev/null || die "attaching $run-b on $VM_B failed"
wait_for "the first copy of $run-b" 60 first_copy_made "$run-b"
VOL=$run-b cmd_vol detach "$VM_B"
out=$(admin move "$run-b" 0 "$VM_B" "$VM_A") || die "the move beyond the soft watermark failed"
[[ $(jq '.applied == true' <<<"$out") == true ]] || die "the move beyond the soft watermark was refused: $(jq -r .reason <<<"$out")"
read_nodes
charged "$VM_A" "$before_a" "$((soft + 1))"
charged "$VM_B" "$before_b" 1
log "a chunk moves to $VM_A beyond the soft watermark, and is charged there"

for v in "$run-a" "$run-b"; do
    RERUN="VOL=$v make vol-delete" delete_volume "$v"
    made=("${made[@]:1}")
done
wait_for "both ledgers to be as before" 60 settled
trap - EXIT
log "OK: creates and a move were charged exactly and stopped at the watermark, and the deletions gave all of it back"
