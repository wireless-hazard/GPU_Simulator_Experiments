# Example 03: ring capacity, back-pressure, read-ahead and ring location

**Goal:** understand the AQL ring as a **producer/consumer buffer** between
host and GPU, and measure how its size, the CP's read-ahead and its location
change how fast kernels can be launched back to back. This builds on
[example 02](../02_doorbell_sniffer/README.md) and covers the "what MGPUSim
simplifies" part of [Module 1](../../README.md).

- [`sim/main.go`](sim/main.go) runs 64 empty kernels without waiting between
  them, for every combination of ring size, prefetch depth and ring location.
- [`hw/ring_sweep.c`](hw/ring_sweep.c) runs the same loop on a real GPU, for
  every queue size the GPU accepts, with the producer's wait written out.

---

## 1. Concepts

### 1.1 The ring is a bounded buffer

The host produces packets and the CP consumes them. The ring holds at most
`size` packets that have been published but not yet released. When it is
full, the producer must wait:

> "A submitting agent may only modify an allocated AQL packet within the
> queue, when the 'packet ID < read_index + size' condition is fulfilled…"
> SysArch 1.2, §2.8.3

*Diagram: the ring between producer and consumer*

```mermaid
flowchart LR
  H["host producer: runtime and driver"] -->|"publish packet, ring doorbell"| R[("AQL ring, N slots")]
  R -->|"fetch up to prefetch packets ahead"| CP["CP, the consumer"]
  CP -->|"launch; barrier bit: one kernel at a time"| CU["CUs run the kernel"]
  CU -->|"completion frees a slot"| R
  R -.->|"full: producer waits for a free slot"| H
```

This wait is **back-pressure**. It bounds how far ahead of the GPU the host can
run. Two extreme cases:

- **One slot.** The host can publish packet *n+1* only after packet *n* is
  released. Host and GPU take turns, and each launch costs *produce + consume*.
- **Enough slots.** The host runs ahead, and both sides work at once. Each
  launch then costs **max(produce, consume)**, and the slower side sets the
  rate.

*Diagram: three launches with an HBM ring, 1 slot vs 4 slots (schematic, from the measured averages; axis in µs)*

```mermaid
gantt
  dateFormat x
  axisFormat %S.%L
  section 1 slot - host
  publish 1 :a1, 0, 2100
  publish 2 :a2, 4000, 6100
  publish 3 :a3, 8000, 10100
  section 1 slot - GPU
  kernel 1 :b1, 2100, 4000
  kernel 2 :b2, 6100, 8000
  kernel 3 :b3, 10100, 12000
  section 4 slots - host
  publish 1 :c1, 0, 2000
  publish 2 :c2, 2000, 4000
  publish 3 :c3, 4000, 6000
  section 4 slots - GPU
  kernel 1 :d1, 2000, 3900
  kernel 2 :d2, 4000, 5900
  kernel 3 :d3, 6000, 7900
```

Real launch streams sit somewhere in between. The *ns between doorbells*
column measures the producer's rate and *ns between completions* the
consumer's.

### 1.2 What "consume" costs: the barrier bit

Every packet here has the barrier bit set (header `0x0b02`, see
[example 01](../01_packet_anatomy/README.md)). A packet doesn't launch until
all earlier packets have *completed*. So on the GPU side, kernels run one
after another, never overlapping: the consumer cost is the full
fetch → launch → run → release fence → signal chain for an empty kernel, about
1.9 µs on the simulated MI300X. HIP's default kernel header sets this bit
too, so this is the realistic case.

### 1.3 Read-ahead (prefetch)

> "…it is allowed for the packet processor … to: Speculatively read multiple
> packets from the queue." SysArch 1.2, §2.8.3

A CP that has been told about several packets can fetch the next ones while
the current kernel runs. The fetch latency (98 ns from HBM, 702 ns from host
memory in example 02) then hides behind useful work. MGPUSim exposes this as
`AQLPrefetch`, the number of published packets per queue the CP may fetch
ahead. On real hardware the depth is set by the CP's hardware and firmware,
and an application can't change it.

### 1.4 Where the ring lives

The ring can be in **device memory** (HBM, VRAM) or **host memory** (system
RAM the GPU reaches over PCIe, known as GTT on Linux):

| | host writes the packet | CP reads the packet |
| --- | --- | --- |
| ring in host memory | a fast CPU store to cached RAM | a PCIe read, slow |
| ring in device memory | a write across PCIe to the BAR (needs large BAR to map the ring), slower | a local HBM read, fast |

*Diagram: where the cost lands for each ring location (MGPUSim, MI300X)*

```mermaid
flowchart LR
  subgraph HOST["host"]
    CPU["CPU: runtime and driver"]
    RAM[("system RAM: host ring")]
  end
  subgraph GPU["GPU"]
    CP["command processor"]
    HBM[("HBM: device ring")]
  end
  CPU -->|"host ring: CPU store, almost free"| RAM
  RAM -->|"CP fetch over PCIe: 702 ns"| CP
  CPU -->|"device ring: upload over PCIe, the producer's main cost"| HBM
  HBM -->|"CP fetch: 98 ns"| CP
  CPU -->|"doorbell over PCIe: 301 ns"| CP
```

ROCr's default is **host memory**. Setting `HSA_ALLOCATE_QUEUE_DEV_MEM=1`
selects device memory (`AqlQueue::AllocRegisteredRingBuffer`). MGPUSim's
default is the opposite, HBM, and `WithAQLQueue(…, host=true)` gives a host
ring. In MGPUSim, writing a packet into an HBM ring is a **timed upload** from
host to device memory. That upload, not the doorbell, is the producer's main
cost.

### 1.5 Queue sizes

> "The size of the queue is measured by the number of AQL packets, which must
> be a power of two." SysArch 1.2, §2.8.3

Each GPU agent also reports `HSA_AGENT_INFO_QUEUE_MIN_SIZE` and
`HSA_AGENT_INFO_QUEUE_MAX_SIZE`. ROCr reports **64 slots (4 KB) minimum and
131072 slots (8 MB) maximum** for every AMD GPU
([`amd_gpu_agent.h` L632–633](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/inc/amd_gpu_agent.h#L632-L633)), and rounds requests into that range.
`ring_sweep.c` therefore starts at 64 and multiplies by 4. The 1- and 2-slot
cases that the simulator shows so clearly can't be built on real hardware.
There, back-pressure appears only when more than 64 launches are in flight.
MGPUSim allows any size from 1.

### 1.6 Sync "each" vs "end"

- **each:** the host waits for every kernel before it launches the next. The
  ring never holds more than one packet, so its size doesn't matter.
- **end:** the host launches all N and waits once. In `ring_sweep.c` only the
  last packet carries a completion signal; the others use signal handle 0,
  "no signal". Because of the barrier bit, the last kernel completing means
  all of them have.

The simulator sweep always uses "end". The C version runs both.

---

## 2. Where each concept is in the code

| Concept | `sim/` (MGPUSim) | `hw/` (C, HSA) |
| --- | --- | --- |
| Sweep of configurations | [`main` L51–65](sim/main.go#L51-L65) | [`main` L71–76](hw/ring_sweep.c#L71-L76) |
| Ring size, prefetch, location | [`lab.Queue`](sim/main.go#L60) → [`WithAQLQueue`](../../internal/lab/platform.go#L46) | size → [`lab_queue_create`](../../hw/common/hsa_lab.c#L98) (power of two, clamped to min and max); location via environment variable, reported at [L60](hw/ring_sweep.c#L60) |
| Back-to-back launches | [`SyncMode: "end"`](sim/main.go#L98) | [`run` L28](hw/ring_sweep.c#L28), loop at [L37–48](hw/ring_sweep.c#L37-L48) |
| Producer waits when full | MGPUSim [`driver.blocked`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L63): `launches >= AQLSlots` [L84](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L84) | [`while (index - read_index >= size)`](../../hw/common/hsa_lab.c#L147) |
| Read-ahead | MGPUSim [`fetchPacket`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L99), at most `AQLPrefetch` per queue ([L104](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L104)) | (fixed by the CP) |
| Ring location | MGPUSim [`allocateRing`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L21); CP port wired to [PCIe](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/cdna/builder.go#L530) or [HBM](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/cdna/builder.go#L706) | ROCr [`AllocRegisteredRingBuffer`](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L631), [`HSA_ALLOCATE_QUEUE_DEV_MEM`](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/util/flag.h#L331) |
| Producer cost: HBM-ring upload | MGPUSim [`stageUpload`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L176) | `memcpy` into the slot, a CPU store or a BAR write |
| Producer and consumer rates | [`run` L103–119](sim/main.go#L103-L119), [`meanGap`](sim/main.go#L122) | total time over N: [L36–53](hw/ring_sweep.c#L36-L53) |
| One completion signal for "end" | (the runtime's own) | [`(each \|\| last) ? done : none`](hw/ring_sweep.c#L42) |
| Queue size limits | (any size ≥ 1) | `HSA_AGENT_INFO_QUEUE_MIN/MAX_SIZE` read in [`lab_init`](../../hw/common/hsa_lab.c#L51-L52) |
| Warm-up | (simulation is deterministic) | [L66](hw/ring_sweep.c#L66) |

---

## 3. Run it

```sh
cd modules/01-host-interface && make sim hw
bin/ring_sweep_sim                                   # ~25 s: 17 simulations of 64 launches
bin/ring_sweep_sim -n 128 -slots 1,4,16 -prefetch 1,2,4 -blocks 8
bin/ring_sweep_hw -n 1000                            # AMD GPU: ring in host memory (ROCr default)
HSA_ALLOCATE_QUEUE_DEV_MEM=1 bin/ring_sweep_hw -n 1000   # ring in device memory
```

Output of `bin/ring_sweep_sim` with the defaults (64 kernels of 1 × 64
work-items, barrier set, sync end):

```text
                            total   ns/launch  ns between  ns between   speedup
ring     slots  prefetch     us                doorbells   completions  vs direct
HBM          1         1   269.46     4210.2      4031.7       4029.3      0.98x
HBM          2         1   158.68     2479.4      2273.3       2271.0      1.66x
HBM          4         1   136.31     2129.8      1898.1       1915.8      1.93x
HBM          4         4   136.31     2129.8      1898.1       1915.8      1.93x
HBM          8         1   136.31     2129.8      1898.1       1915.8      1.93x
HBM          8         4   136.31     2129.8      1898.1       1915.8      1.93x
HBM         64         1   136.31     2129.8      1898.1       1915.8      1.93x
HBM         64         4   136.31     2129.8      1898.1       1915.8      1.93x
host         1         1   218.56     3415.1      3228.9       3226.5      1.21x
host         2         1   136.00     2124.9      1909.2       1915.8      1.94x
host         4         1   136.00     2124.9      1849.5       1915.8      1.94x
host         4         4   136.00     2124.9      1849.5       1915.8      1.94x
host         8         1   136.00     2124.9      1730.1       1915.8      1.94x
host         8         4   136.00     2124.9      1730.1       1915.8      1.94x
host        64         1   136.00     2124.9         1.0       1915.8      1.94x
host        64         4   136.00     2124.9         1.0       1915.8      1.94x
direct       -         -   263.65     4119.5      3933.3       3930.8      1.00x
```

What the numbers say:

1. **One slot is no better than no ring** (0.98× with an HBM ring). Each launch
   costs the producer's ~2.1 µs plus the consumer's ~1.9 µs, about 4 µs, because
   they take turns.
2. **Two slots almost double the throughput, and four reach the limit.** From
   then on, completions arrive every 1916 ns whatever the ring looks like. That
   is the GPU's cost per barrier-ordered empty kernel: the consumer is the
   bottleneck.
3. **With an HBM ring, the doorbells also come about every 1.9 µs.** The
   producer has to upload each packet to device memory before it can ring, and
   the upload takes about as long as a kernel. Producer and consumer are
   balanced.
4. **With a host ring, the producer is almost free.** A packet is a CPU store.
   With 64 slots all 64 doorbells go out 1 ns apart, and the host is done long
   before the GPU. One slot is still cheaper than with HBM (3.4 vs 4.2 µs),
   because the producer half of each turn is shorter.
5. **Prefetch 1 vs 4 makes no difference.** Even the 702 ns PCIe fetch of a
   host ring fits inside the ~1.9 µs that the previous kernel takes, so the CP
   always has the next packet in time. Read-ahead would matter only if fetching
   were slower than running the kernel.
6. **Both locations end at the same total** (136.3 vs 136.0 µs), because both
   are limited by the GPU. Ring location changes *who waits*, not the result,
   as long as there are enough slots.

**`bin/ring_sweep_hw` on a GPU** prints a table with columns `ring_size`,
`sync`, `total_us` and `ns/launch`. It covers every size from the agent's
minimum (64) up to 4096 (`-max-size`), in steps of ×4, in both modes. With
the default `-n 64` even the smallest ring never fills; use `-n 1000` so the
64- and 256-slot rings have to wait for the CP. Expect `each` to be roughly
constant (the ring size doesn't matter there) and `end` to be faster. Compare
the two ring locations with the environment variable.

---

## 4. What MGPUSim does differently here

| Real hardware | MGPUSim v5 |
| --- | --- |
| The producer waits on `read_index`, which the spec lets the CP advance any time after the packet is submitted (§2.8.3) | The driver holds the slot until the kernel **completes**: "Hold the credit through kernel completion, even after the CP has fetched the packet, since a kernel may read the slot via its dispatch pointer" ([`driver.go` L61](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L61)). The ring therefore fills up sooner than it might on hardware. |
| Read-ahead depth is fixed by the CP | `AQLPrefetch` is a parameter |
| Ring size is a power of two, 64 to 131072 slots on ROCr | Any size ≥ 1 |
| Default ring is in host GTT | Default ring is in HBM |
| The producer's cost is CPU stores (host ring) or BAR writes (device ring) | The producer's cost is a modeled upload (HBM ring) or a `WriteHost` (host ring), plus the driver's own bookkeeping |
| Many queues, from many processes, are scheduled by firmware (MES/HWS) | One queue per command queue; mapping queues to hardware is Module 2's topic ([`docs/cdna-hws.md`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/docs/cdna-hws.md)) |

---

## 5. Try this

1. **When does prefetch matter?** Use `-blocks`, `-n` and the ring location to
   find a configuration where prefetch 1 and 4 give different totals, or argue
   why none exists while every packet has the barrier bit set. What would
   change without the barrier bit? (Hint: MGPUSim's `stepQueues` at
   [`cp/aql.go` L55](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L55).)
2. **Make the GPU the slow side.** Raise `-blocks` (more work-groups per
   kernel) until the 64-slot HBM ring's doorbell spacing is clearly smaller
   than its completion spacing. What does the 1-slot row cost then?
3. **Find the producer's cost.** For the HBM ring, the doorbell spacing is
   ~1898 ns. Which part is the packet upload and which is the driver? (Try the
   host ring with 2 slots: what is left when the upload disappears?)
4. **On a GPU:** run both ring locations. Is the device-memory ring faster or
   slower, and in which sync mode? Does your system have large BAR
   (`lspci -vv` for your GPU, look at the BAR size)?

---

## 6. Support documentation

**Specifications**

- HSA Foundation, [*HSA Platform System Architecture Specification 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-SysArch-1.2.pdf):
  - §2.8.3 Queue mechanics, pp. 19–20: power-of-two size, the full-queue rule, speculative reads, releasing slots;
  - §2.8.4 Multiple vs. single submitting agents, p. 21: avoiding deadlock when a queue is full;
  - §2.9.2 Packet process flow, p. 26: launch conditions and the barrier bit.
- HSA Foundation, [*HSA Runtime Programmer's Reference Manual 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-Runtime-1.2.pdf), §2.5 Queues, p. 68: `hsa_queue_create` size rules.
- LLVM, [HSA AQL queue](https://llvm.org/docs/AMDGPUUsage.html#hsa-aql-queue): AMD's queue layout and how the CP reads it.

**Source code: the real path** (pinned)

- ROCr `amd_aql_queue.cpp` [`AllocRegisteredRingBuffer` L631](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L631): device memory (uncached, executable) or host memory.
- ROCr `flag.h` [`HSA_ALLOCATE_QUEUE_DEV_MEM` L331](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/util/flag.h#L331).
- ROCr [`amd_gpu_agent.h` `minAqlSize_` / `maxAqlSize_` L632–633](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/inc/amd_gpu_agent.h#L632-L633): 64 and 131072 packets.
- `hsa.h` [`HSA_AGENT_INFO_QUEUE_MIN_SIZE` L1036 and `MAX_SIZE` L1042](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L1036-L1042), [`hsa_queue_create` L2475](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2475).
- Linux v7.3 [`kfd_mqd_manager_v9.c` `update_mqd` L257](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L257): the ring size and address as the CP receives them.

**Source code: MGPUSim** (`dbe4b3dd`)

- [`timingconfig/builder.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/builder.go#L72): defaults at L72, [`WithAQLQueue` L145](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/builder.go#L145).
- [`driver.go` `blocked` L63](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L63).
- [`timing/cp/aql.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L13): the prefetch window and `stepQueues`.
- [`runtime/aql.go` `allocateRing` and `PublishPacket`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L21).
- The empty kernel: [`amd/benchmarks/microbench/emptykernel`](https://github.com/sarchlab/mgpusim/tree/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/benchmarks/microbench/emptykernel).

**In this repo**

- [Example 02](../02_doorbell_sniffer/README.md): the publish steps and the single-launch latencies used above.
- [Module 1 README §5](../../README.md#5-what-mgpusim-simplifies).
