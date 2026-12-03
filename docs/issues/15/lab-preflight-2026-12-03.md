# Issue #15 lab preflight — 2026-12-03

Result: **blocked before storage campaigns**. The user authorized the lab runs. The configured
environment does not currently supply an admitted deployment for the reviewed candidate.
No volume, disk, service or VM was stopped, formatted, deleted or reconfigured.

Candidate: `7601c4de5d344568ee65dd5b53454a81780a6ef7` (PR #109).
`make release` passed. The release `flaminio-io` SHA-256 is
`fe7d29bd8f331f290a7e32aca701160e5e0b2331613e315a25d86edc39c1adbd`.
Each remote probe verified that digest before execution. Its temporary binary/directory was
removed afterward; deployment directories and running binaries were not replaced.

## Observations

| Target | Kernel | `systemd-detect-virt` | Current clocksource | Candidate clock admission |
|---|---|---|---|---|
| rhythm | 7.0.0-43-generic | none | tsc | refuse, exit 1: clock-contract file missing |
| rhythm-backup (`backup-rhythm`) | 7.0.0-34-generic | none | tsc | refuse, exit 1: clock-contract file missing |
| fl-a | 7.0.0-43-generic | kvm | not qualified | refuse, exit 1: clock-contract file missing |
| fl-b | 7.0.0-38-generic | kvm | not qualified | refuse, exit 1: clock-contract file missing |

The probe was the candidate's read-only command:

```text
flaminio-io clock-check --clock-contract /etc/flaminio/clock-contract.json --json
```

All four reported `attestation: false`, `decision: refuse`, and
`clock contract: No such file or directory (os error 2)`. This is prerequisite refusal,
not an attempted data-plane campaign or a clock-rate/error qualification. Read-only searches
found no clock-contract/attestation files under `/etc` or `/var/lib/flaminio` on the two physical
servers. No alternate contract path or qualification evidence has been supplied.

Both physical servers were reachable. Initial loads were approximately 1.94/1.61/1.50 on
rhythm and 1.20/0.84/0.68 on rhythm-backup. Host process inventories showed their running VMs;
no host fio campaign was observed. Guest inventory succeeded using the existing lab SSH key:
fl-a has 8 vCPUs, fl-b has 4, both expose a 100 GiB `/dev/vdb` and have ublk available.
fl-b still has a running `flaminio-io`; both have metadata/CSI services. These were left intact.
No conclusion that their existing data is disposable is inferred from this inventory.

Physical storage inventory includes unmounted devices, but their ownership/content and scratch
designation are unconfirmed. No physical device was selected for formatting. The configured
remote hosts do not supply the required 6.8 test kernel; the workstation's 6.8 kernel alone
does not establish the specified admitted test deployment.

## Remaining prerequisites

[Accepted ADR 0020](../../adr/0020-admit-qualified-physical-clocks-and-quarantine-faults.md)
admits this production profile only on explicitly qualified physical Linux hosts. Physical
provenance and a reported clock resolution alone do not establish its rate/error bounds.
The [lab runbook](../../lab.md#qualified-physical-clock-admission-and-restart) also excludes the
current KVM guests. No attestation was generated and no admission check was weakened.

Replicated campaigns require the qualified physical node roles, their existing operator clock-contract
paths/evidence, dedicated scratch devices, and the 6.8 target. Those details were requested.
The existing authorization to perform the lab runs remains applicable once prerequisites are
available; existing non-scratch data still requires the workflow's explicit deletion decision.
No complete storage qualification gate is satisfied. PR #109 remains draft.

## Independent kernel comparison checks

The clock-independent CSI identity comparisons ran on rhythm's actual Linux 7.0.0-43 kernel
at 07:04 UTC. All **20 cases passed**; three isolated omission controls failed as intended
(sysfs/rdev, diskseq and repeated-generation comparison). Review D-LAB-01 found that the
fixture's inherited detach counter could miss calls; an unconditional recorder fixes that
test assertion. The corrected fixture passed all **20 cases again at 07:16 UTC**, plus an
ordinary control recording both `v` and `w` detach requests. Omitting the
recorder fails that control as intended. The opt-in addition is confined to
`control/csi/device_linux_test.go`; the normal package, race and vet checks pass.

The fixture allocated two new 1 MiB read-only loop backings, verified BLKROGET=1 and actual
rdev/diskseq, and used real lstat/open/fstat/BLKGETDISKSEQ. The corrected run used its own loops
4/5, rdev 7:4/7:5, diskseq 50/51. Expected refusal codes, required syscall/repeated-info
reachability, closed pins and zero probe/format/mount/bind/unmount/detach effects were checked.
Foreign mount contexts were simulated and preserved.

rhythm's `/tmp` is nodev: the first attempt failed because opening its private block aliases
returned EACCES. The final test Lstats those actual aliases but Opens the corresponding own
real loop path, verifying matching rdev. Fake sysfs and tool/mount context are explicit test
injections. These results validate comparison decisions over actual kernel facts; they do not
establish same-path ublk identity, held-ID lifetime, actual path reuse, real mounts, raw-block
restart, clock qualification or performance.

All own loop associations and remote scratch were removed. Original snap loops 0–3 remained
unchanged. The initial lazy-detach observation and retained backing were resolved before
cleanup; no existing block device or mount was changed.

Corrected test source SHA-256: `b850faa168f67fe7231ecee6689044aeb0473151785b3279e9d3760479e283d7`.
Corrected native binary SHA-256: `c489516c4fe1b74529f63f166acc4bc1041d8b4c49eb59bfc64959a0f6014df7`.
Final case/control/cleanup evidence: `/tmp/flaminio-15-csi-root-loop-detach-handback.txt`,
`/tmp/flaminio-15-csi-root-loop-detach-native.log` and
`/tmp/flaminio-15-csi-root-loop-detach-control.log`. The final runner compared the original
loop inventory byte-for-byte, confirmed empty own scratch, and removed its entire remote
directory. Earlier comparator/control evidence remains in
`/tmp/flaminio-15-csi-root-loop-handback.txt` and
`/tmp/flaminio-15-csi-root-loop-{nodev-adjusted,controls,final-cleanup}.log`.

Local diagnostic logs: `/tmp/flaminio-15-lab-release.log`,
`/tmp/flaminio-15-lab-vm-status-with-key.log`, and
`/tmp/flaminio-15-lab-clock-{rhythm,rhythm-backup,fl-a,fl-b}.log`.
