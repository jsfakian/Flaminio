# The block durability contract on the physical servers (#84), 2026-12-23

`make block-contracts` ([procedure](../issues/84/kernel-check.md)) at `af43b17`: four runs, all `pass`.

| Node | Kernel | Mode | Queues (CPU used of the first and last) | Writes traced | Flush or FUA | Discards | Lost events | Store's own `F` bios |
|---|---|---|---|---:|---:|---:|---:|---:|
| `rhythm` | 7.0.0-48 | copy | 2 (0, 12) | 2066 | 0 | 0 | 0 | 2060 |
| `rhythm-backup` | 7.0.0-34 | copy | 2 (0, 6) | 2066 | 0 | 0 | 0 | 2062 |
| `rhythm` | 7.0.0-48 | zero-copy | 2 (0, 12) | 2066 | 0 | 0 | 0 | 2060 |
| `rhythm-backup` | 7.0.0-34 | zero-copy | 2 (0, 6) | 2066 | 0 | 0 | 0 | 2062 |

In every run the kernel advertised 4096-byte logical and physical blocks, `write through`, no FUA and no
discard or write-zeroes; it answered BLKDISCARD with EOPNOTSUPP; and every range read back equal. libublk
0.4.8. The result lines: [data](data/84-block-contracts-2026-12-23.jsonl); the CPUs are
from the check's log.

**Setup.** One RF2 volume of 1 GiB per run, with a replica on each server. The stores were new 8 GiB image
files on loop devices (`write back`), and the metadata service a temporary one with its own etcd on fl-a:
the lab's database and the servers' own stores were not used. The one change to the scripts was the path of
the `flaminio-meta` that `metactl` calls. Each volume was deleted with `make vol-delete`, on the two
servers alone. A volume of 40 chunks (more than one batch of 32 first copies, #90) attached with both
replicas in sync in every chunk, and 1 MiB in each of the 40 read back equal. Afterwards the servers' own
node program, stores and settings were back, and their containers had not restarted.

**Limits.** This is evidence for these two 7.0 kernels only. The minimum kernel, 6.6, is not measured, and
neither is a store on a physical disk stack: #84 stays open for both. No fault or power loss was injected, and the trace shows that the store flushes its device, not what the
device then does.
