# Issue #49 — units

Read with [decisions](decisions.md), "Settled before implementation", which wins over the design and the contracts. "Point n" is one of its numbered points. Binary formats and the
ledger: [contracts](contracts.md), with point 26. The question "For the user" there: these units are its option A; under B, G, H1 and H2 wait.

| Unit | Scope | Rules | Needs |
|---|---|---|---|
| F | Go: values, header, frames, manifest; `seal`'s work | S1, S3 | — |
| C | Rust: the bounded search, `sim/history.rs`, `check_history` | S5–S8 | — |
| G | Guest scripts and `run_detached`: the delay's handle, the kill helper, the client's commands | S9, S11, S13, S15 | the command lines below |
| W | Go: the recorder, the workload, `end` | S1–S4, S9 | F |
| K | Go: the command `flaminio-history`, with `kill-at` | S9, S15, S17 | F |
| H1 | The ledger, the seed, the faults, `make chaos-heal` | S11–S13, S15 | G |
| L | The lying device in `make contracts` | S16, S17 | W, K, C |
| H2 | `make chaos`: refusals, rounds, segments, collection, verdict | S8–S15, S18 | G, H1; K and C's command lines |
| D | Docs, help, the last line of `make lint` | S19 | all |

**The order:** F, C and G together. Then W, K and H1. Then L and H2. D is last. No two units that run together touch the same file. The Makefile passes from G to H1 to L to D.

## Files

- **F:** `pkg/blockhistory/{value,format,seal}.go`, `run_linux.go` (the types, and `Run`, `OpenDevice` and `EndSegment` that only return an error, so that K builds; W's from then on), `{value,format,seal}_test.go`, `main_test.go`
  (`goleak`, as `pkg/captoken`).
- **C:** `dataplane/crates/flaminio-repl/src/sim/check.rs`, `sim/history.rs` (new), `sim/mod.rs` (the `mod` line only), `examples/check_history.rs` (new).
- **G:** `scripts/guest/chaos.sh`, `scripts/guest/history.sh` (new), `scripts/lib.sh` (`run_detached` only), `scripts/tools/gray-failure-test.sh` (the expected `tc` calls),
  `scripts/tools/chaos-guest-test.sh` (new), `Makefile` (its line in `lint`).
- **W:** `pkg/blockhistory/run_linux.go`, `recorder_linux.go`, `end_linux.go`, `device_linux.go`, `workload_linux_test.go`, `recorder_linux_test.go`.
- **K:** `control/cmd/flaminio-history/main.go`, `commands_linux.go`, `kill_linux.go`, `other.go` (not Linux: `seal` only), `main_test.go`, `kill_linux_test.go`.
- **H1:** `scripts/checks/chaos-heal.sh`, `scripts/tools/chaos-heal-test.sh` (new), `Makefile` (`chaos-heal`, its line in `lint`).
- **L:** `pkg/blockhistory/lies_test.go` (tag `historylies`), `scripts/dev/history-lies.sh` (new), `Makefile` (`history-lies`, called by `contracts`).
- **H2:** `scripts/checks/chaos.sh`, `scripts/tools/chaos-history-test.sh` (new), `scripts/lab.sh` (`cmd_chaos` becomes one line, `chaos_fault` goes, `usage`),
  `scripts/tools/lab-deletion-test.sh` (the `cmd_chaos` cases go).
- **D:** `docs/lab.md`, `docs/ci.md`, `docs/followups.md`, `README.md`, `Makefile` (H2's line in `lint`, the help of `chaos`, `SEED` and `VOL` passed on).

## Contracts

**The value** (F). 4096 bytes: `FLHVAL01`; the run nonce, 32 bytes at 8; the block, u64 LE at 40; the write's id, u64 LE at 48; from 56 on
SHA-256(bytes 0..56 ‖ i as u32 LE) for i = 0, 1, …, the last one cut.

**The library** (F; W, K, L):

```go
const BlockSize, FrameSize, MaxHeader, MaxBytes = 4096, 136, 4112, 128 << 20
type Nonce [32]byte
type Header struct { RunNonce Nonce; Segment uint64; BootID [16]byte; Node string; Blocks []uint64 }
type Frame struct { // Type, Kind: the contract's numbers
	Type, Kind uint8; Foreign bool; Result int32
	Sequence, OpID, Block, Time, ValueID uint64; ValueNonce Nonce; ValueBlock uint64; ForeignSum [32]byte
}
func PutValue(dst []byte, n Nonce, block, id uint64)
func ParseValue(b []byte) (n Nonce, block, id uint64, ok bool)
func (h Header) Append(dst []byte) ([]byte, error)
func ReadHeader(r io.Reader) (h Header, size int64, err error)
func (f Frame) Append(dst []byte) []byte
func ParseFrame(b []byte) (Frame, error)     // CRC, reserved and zero fields
func Seal(dir string) error                  // segment-1..n in dir, writes dir/manifest, exclusively
func Answers(path string) (uint64, error)    // successful Returns; a torn tail is ignored

type Device interface { ReadAt(p []byte, off int64) (int, error); WriteAt(p []byte, off int64) (int, error) }
type Config struct {
	Dev Device; History string; Header Header; MaxBytes int64
	Pause time.Duration          // between bursts: 1 s from the command
	Bursts int                   // 0: until told; else as if Stop came after so many
	Kill, Stop <-chan struct{}   // SIGUSR1, SIGTERM
	Clock func() uint64          // CLOCK_BOOTTIME, ns
}
func Run(c Config) error                     // nil only after Stop, every answer and the final reads
func OpenDevice(path string) (Device, func() error, error) // point 22; aligned O_DIRECT
func EndSegment(path string, clock func() uint64, boot [16]byte) error // reads kill-mark beside path
```

`Run` makes `history`, `client-pid` and `kill-ready` in `History`'s directory, as the design says. Errors of an operation are `syscall.Errno`; any other counts as `EIO`.

**The command** (K; G, H2). Every one exits 0, 1 for a failure, 2 for bad usage, and says why on stderr in one line:

| Command | Prints |
|---|---|
| `run --device DEV --segment N --history PATH --run-nonce HEX64 --node NAME --blocks B,B,… --max-bytes N` | nothing |
| `end --history PATH` | nothing |
| `status --history PATH` | `<successful answers>` |
| `clock` | `<boot id> <ns>`, the boot id as in `/proc/sys/kernel/random/boot_id` |
| `kill-at --pid PID --exe PATH --unit UNIT --history PATH` | `<boot id> <ns before> <ns after>` |
| `seal --run-dir DIR` | nothing |

**`kill-mark`** is `kill-at`'s line, whole. `end` opens it without following a link and without blocking, takes a regular file of at most 200 bytes, and refuses another boot.

**The checker** (C; L, H2). `check_history --manifest PATH` exits 0 pass, 1 violation, 2 undecided (bad usage too), and prints one JSON object, always the same for the same files:

```json
{"version":1,"verdict":"violation","reason":null,
 "violation":{"kind":"lost_write","block":2097152,"operations":[
   {"segment":1,"op_id":4294967297,"kind":"write","value_id":4294967297,"invoke":1,"return":2,"result":0}]},
 "segments":[{"segment":1,"node":"fl-a","boot_id":"…","killed":true,"operations":9,"unanswered":1,
   "in_flight_at_kill":1,"live_target_errors":[]}]}
```

`kind`: `lost_write`, `stale_read`, `resurfaced_write`, `foreign_content`. `violation` is null unless the verdict is that; `reason` is a text only when undecided. `return` and `result` are null without an
answer. Other exit codes are a crash: undecided. In `check.rs`:

```rust
pub enum Search { Linearizable, Violation { unplaced: Vec<usize> }, Undecided } // indices into `ops`
pub fn search_register(ops: &[COp], initial: Value, max_states: usize) -> Search; // more than MAX_OPS: Undecided
```

**The guest scripts** (G; H1, H2). `SEGDIR` is `chaos-<h>/<segment>`, `^chaos-[0-9a-f]{16}/[1-9][0-9]{0,3}$`, under the VM's own `$HOME/.flaminio-lab/`; its history is the file `history`:

| Command | Does; prints |
|---|---|
| `chaos.sh slow on DELAY [SECONDS]`, `slow off` | as today, on our handle only (point 21) |
| `chaos.sh kill-node` | as today, for `drain-unattached.sh` |
| `chaos.sh kill-node SEGDIR` | the design's kill helper, up to `reset-failed`; writes `kill-mark` |
| `chaos.sh stop-client SEGDIR` | the same checks of `client-pid`, then SIGTERM to that process |
| `history.sh prepare SEGDIR` | `mkdir -p` of the run's directory, `mkdir -m 0700` of the segment's, without `sudo` |
| `history.sh run SEGDIR` | with `DEV SEGMENT RUN_NONCE NODE BLOCKS MAX_BYTES`: `exec sudo "$HOME/flaminio-history" run …` |
| `history.sh end SEGDIR`, `status SEGDIR`, `clock` | the command, with `sudo` for the first two; its line |
| `history.sh collect SEGDIR MAX_BYTES` | the first `MAX_BYTES`+1 bytes of the history (`sudo head -c`) |
| `history.sh unit-state UNIT` | `active`, `inactive`, `failed` or another word of `systemctl is-active` |
| `history.sh unit-kill UNIT` | SIGKILL to the unit, waits up to 30 s until it is not active, `reset-failed`; exit 1 if it still runs |

A unit is `^flaminio-(history|fio)-[0-9a-f]{16}-[1-9][0-9]{0,3}$`, nothing else.

**`run_detached`** (G; H2). `DETACHED_UNIT=<unit> run_detached VM SCRIPT …`: that name, refused if the unit's files are there. A unit that is not active and left no `.rc` ends the wait: a
warning, exit 1. The state is read before the `.rc`, in one round trip.

**Ledger, faults and healing** (H1; H2). Functions of `chaos-heal.sh`, which sources `lab.sh help` and runs nothing when it is sourced:

```bash
ledger_new DIR NONCE            # writes line 1; mode 0600
ledger LINE...                  # appends "intend|confirmed|healed KIND VM [UNIT]" and syncs; fails if it cannot
ledger_open DIR                 # prints each action still to heal, as "KIND VM [UNIT]"; fails on a ledger that the contract refuses
seed_set SEED; next_fault       # next_fault sets `fault` to restart|partition|witness|delay, in the caller's shell
inject KIND VM PEER             # intend, act, probe, confirm; PEER: the other data VM, and for kill the SEGDIR
heal KIND VM PEER               # act, probe, then "healed"; for client and fio, PEER is the unit
heal_all DIR                    # everything open, clients and fio first, nodes last; `left` names what stays
```

The generator: `x ^= (x >> 12) & 0xFFFFFFFFFFFFF; x ^= x << 25; x ^= (x >> 27) & 0x1FFFFFFFFF; (x * 0x2545F4914F6CDD1D) >> 62 & 3`, in 64 bits; 0 to 3 are the four kinds in the order above. The first twelve:
seed 1 gives `1 2 2 1 0 3 3 2 1 2 1 0`; 49 gives `2 0 1 2 3 1 0 0 2 1 3 1`; 999999999999999999 gives `3 3 3 2 0 3 3 3 2 0 1 2`.

| Kind | Inject | In effect | Healed |
|---|---|---|---|
| restart | `cmd_node down`, 10 s | the unit `inactive` | `cmd_node up`; active, `node.sh list` starts with `ok limit ` |
| partition | `partition.sh on`, 15 s | `partitioned`; a ping from PEER of VM's overlay address exits 1 | `off`; `connected`, and the ping is answered |
| witness | stop `flaminio-meta`, `flaminio-etcd` on fl-w, 20 s | both `inactive` | start etcd, then meta; point 17, within 60 s |
| delay | `slow on 100ms 80`, 20 s | wg0's root is `netem 49:` | `slow off` succeeds |
| kill | the kill helper | its exit 0, the unit not active | as restart |
| client, fio | H2 starts the unit, after its `intend` | it is active, or ended with its `.rc` | `unit-kill`, or not active |

If the ledger cannot be written, `inject` does nothing and fails; `heal` acts all the same, and fails after it.

**The run's directory** (H2; D): `.lab/chaos/run-<h>/`, mode 0700: `segment-<n>`, `manifest`, `heal-ledger`, `seed`, `faults.log`, `fio.log`, `verdict.json`, `report`, `restore.log`. A line of `faults.log`:
`<round> <kind> <vm> injected|healed <boot id> <ns>`, on the target's clock.

**For people** (H1, H2, D): `make chaos [ROUNDS=4] [SEED=n] [VOL=vol1] [SIZE=4G]`, `ROUNDS` 1 to 999; `make chaos-heal RUN_DIR=.lab/chaos/run-<h>`. Exit 0 or 1. Fixed texts:
- refused clock: `<vm>: its clock is not admitted, so it cannot run the data plane (#83; the lab's VMs never can): this run changed nothing`;
- something left: `not undone: <kind> on <vm>: make chaos-heal RUN_DIR=<dir>`;
- the end: `OK: <n> rounds, <f> faults confirmed and healed; <ops> operations on 4 blocks are linearizable (seed <s>, <dir>)`.

**Settled while building.** `Seal` reads every frame and refuses any name in the directory that starts with `segment-` and is not one of 1..n: a file that is
still being collected needs another name, and a run whose `seal` fails is undecided. A header names 1 to 16 blocks. No write has the id 0.

- **Signals:** the client's go through a pidfd that is opened before the checks (`sudo python3`, 3.9 or later), as `kill-at`'s does: no reuse of a process id is left.
- **`kill-node SEGDIR`** refuses a segment with a `kill-ready` or `kill-mark`. It may fail after the kill: the node is then to be healed all the same.
- **`history.sh`** wants `SEGMENT` equal to the number in `SEGDIR`, at most 1024. It exits 2 on a bad argument, 1 on a refusal.
- **`run_detached` with a name** returns 1 if the start failed or its answer was lost: the unit may run then, and the ledger's `client` or `fio` line covers it.
- **`kill-at`** gives up after 10 s without a write in flight, and refuses a home directory that is a link.

- **The checker** also refuses, as undecided: a time after the End's, an Issued before its Invoke, a Return before its Issued. "Before" and "after" of the opening and last operations hold strictly, in the
  file's order and by the clock: a test's fake clock must move. The search has 3,000,000 states for the whole run, about
  eight times what the largest honest run takes; once they are spent, only foreign content is still found. A violation in one block counts for more than an undecided other; a malformed or incomplete run is always undecided.
- **Kinds:** the first read that contradicts what was answered before it decides. Two overlapping acknowledged writes, one read and then the other, are a `stale_read`, though one
  was lost. A `resurfaced_write` needs a newer write acknowledged in the next segment.

- **The client** takes at most 4 blocks. After Stop, or a failure before `kill-ready`, it ends within 30 s, final reads included. It writes no Checkpoint for a read of foreign content.
  If it ends with a call still in the device, the history stays locked until that call ends: `end` refuses until then. `end` also refuses a second End.
- **A `Device`** gets memory aligned to 4096 bytes: one that wraps another passes that buffer on.

- **`inject` does not wait:** the run sleeps `${hold[$fault]}` seconds between `inject` and `heal`. `heal_all` makes one pass: its caller repeats it 15 s later if something is left.
  `ledger_new`, `heal_all`, `seed_set` and `next_fault` set variables, so they are never called in a `$(…)`.
- **An exit status alone confirms nothing:** with a full disk in the VM, `run_on_vm` runs an empty script, which succeeds. Each step is followed by a question whose answer must match.
- **Each call to a VM has a limit** of time (60 s; `patience=N act …` for more) and of 64 KiB, after which it is ended and counts as not confirmed. A failed start or stop of a node shows its exit
  code and the command for its log, never the log (S14). A node always starts with `node_env`'s defaults, its directories too.
- **The run (H2):** `ROUNDS` is 124 at most, as a round has at most 20 faults and the ledger takes no action after line 9,000. All histories together have 128 MiB, each client what is left
  of it. `SIZE` is whole MiB. It also refuses an identity mode that is not active, a witness that is down, and a link that is not clean. Beyond the checker's pass, the verdict wants: each
  round with a fault, its kill and both fio jobs logged; the segments of just this run, each on its node; a write in flight at each kill; no error of a live target. A failed `seal` is undecided.
  After a failure the running segment's history is still fetched, without a verdict. A kill is marked after the client's SIGKILL. A second run that starts before the first has its ledger is not refused.
- **The ledger's end:** a torn last line is passed over if it is the beginning of a valid one, as its action had not begun; a whole `intend` without its newline is open; a `healed`
  without one closes nothing. Any other bad line refuses the ledger. It takes no `intend` after line 9,000.
- **`make chaos-heal` beside a run that still goes on** would heal that run's faults and end its clients: the docs say so.
- **`make history-lies`** says that it is skipped where there is no Linux, so that `make contracts` still runs on a Mac. On Linux it never skips.

## Tests

The design's table holds, with the points above. By unit, what is new or moves:
- **F:** golden bytes of a value, a header and each frame type; every field of point 26 that must be zero; `Seal` refuses a gap, two nonces, a file without End, more than 128 MiB, a link.
- **C:** the design's `sim/history.rs` list, its histories built by a small encoder in the test. F's golden header and frames decode to the same fields (the bytes are copied into both tests). Each byte of a short sealed run flipped,
  and each cut of it: never a pass, never a panic. `check_register` gives what it gave: `make sim` catches every injected bug.
- **G:** `chaos-guest-test.sh`, with `sudo`, `tc`, `systemctl`, `stat`, `kill` and `/proc` faked: the helper's order and each refusal, nothing sent after one; `kill-node` without an argument calls what it calls today; a `SEGDIR` with `..`, a
  space or any other form refused; a named unit's old `.rc` refused; a unit that is gone ends the wait. A foreign qdisc stays through `slow on`, `slow off` and the timer.
- **W:** the design's `workload_test.go` and `recorder_test.go`. A child process, killed at random moments, is this test binary started again. New: SIGTERM's final reads, with none after a failed operation; a failure before `kill-ready` ends `Run`.
- **K:** the design's `main_test.go`. New: a regular file refused for uid 0 (injected), and `/dev/sda`, `/dev/ublkb01` refused.
- **L:** each lie named by its kind, and a pass without it; the tool and the checker under `env -i` on a file. The script fails if the checker is missing. It makes its files in `mktemp -d`, on a file system with `O_DIRECT`, and says so if there is none.
- **H1:** the seeds' sequences; every kind's failed injection, failed probe and failed heal; `ssh` lost at each step; a ledger with each kind of bad line refused before any call; healing twice, and after a ledger that cannot be written; a closed terminal.
- **H2:** the design's S9 to S15 cases, the VMs faked. New: a refused clock, another volume on a node and an open ledger change nothing; the blocks of point 15 and its refusals; the order of point 19; `FORMAT=1` in the environment reaches no `node.sh up`;
  a history one byte too long, a VM's answer with an escape sequence, neither shown; interrupts at every step, by HUP, INT and TERM; a full disk during the restore.
- **Every script test:** its fake clock moves with each `sleep`; it waits for a state, never for a time; groups run in parallel, `PARTS` selects them. **Guards are proved by mutation:** each refusal, each confirmation and each `healed` is
  taken out in turn, and a test must fail; the unit's report lists them.

**Proof:** F, W and K `make test race lint`; C `make test sim lint`; G and H1 `make lint`; H2 `make lint`, and `bash scripts/tools/chaos-history-test.sh` until D adds it to `lint`; L `make contracts lint`; D all of `make lint test race hygiene contracts`. Each
script goes through shellcheck 0.9.0. The store, the engine and unsafe code do not change, so `crash-test`, `miri` and `sanitize` show nothing new.

## What the docs say (D)

- **`docs/lab.md`:** "Phase-1 benchmark and chaos run": what a run checks and what it does not (four blocks, not the volume), the seed, the refusals, what is kept and where, `make chaos-heal`, how to check a kept run again, and that the histories stay
  on the VMs under `~/.flaminio-lab/`. The old hint for a slow link goes, but for a delay from before this version. The table: not run yet, refused on the lab VMs (#83).
- **`docs/ci.md`:** `history-lies` in `contracts`; `make chaos` gets its own row under "Lab checks", with the same words.
- **`README.md`:** the chaos run of 2026-10-09 found no corruption and no I/O error; it did not check for lost writes. `make chaos` checks block histories now, and has not run since.
- **`docs/followups.md`:** 22.5 is done for the delay, and has `make chaos-heal` for the cut; a section for #49 with the owed run, the physical servers (option C) and the issue's other steps.
