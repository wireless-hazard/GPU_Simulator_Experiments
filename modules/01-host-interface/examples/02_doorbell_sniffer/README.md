# Example 02: ring slots, the doorbell and user-mode submission

**Goal:** be able to explain how the GPU learns that a new packet exists:
reserve a write index, write the slot, store the header, ring the doorbell.
This covers the second "Done when" item of [Module 1](../../README.md).

- [`sim/main.go`](sim/main.go) launches empty kernels on a simulated MI300X
  and **watches** MGPUSim's runtime, driver and command processor (CP) carry
  out each step, like a logic analyzer clipped onto the bus.
- [`hw/doorbell.c`](hw/doorbell.c) **does** the same steps itself on a real
  AMD GPU, against the user-mode queue the HSA runtime maps into the process.

---

## 1. Concepts

### 1.1 User-mode queue

A user-mode queue is a ring buffer in memory that the application writes and
the GPU's packet processor reads. The operating system is involved **once**,
to create it:

1. `hsa_queue_create` asks ROCr for a queue.
2. ROCr allocates the ring and asks libhsakmt for a hardware queue.
3. libhsakmt issues `ioctl(AMDKFD_IOC_CREATE_QUEUE)`.
4. The kernel driver (`amdkfd`) writes a queue descriptor (MQD) with the
   ring's address and size and a doorbell offset.
5. libhsakmt `mmap`s the **doorbell page** into the process.

*Diagram: creating a queue is the only step that enters the kernel*

```mermaid
flowchart TB
  A["application: hsa_queue_create, SINGLE, size"] --> R["ROCr AqlQueue: allocate the ring in host GTT or device memory"]
  R --> K["libhsakmt: hsaKmtCreateQueueV2Ctx"]
  K -->|"ioctl AMDKFD_IOC_CREATE_QUEUE"| D["amdkfd: kfd_ioctl_create_queue"]
  D --> M["MQD: ring base and size, doorbell offset, AQL mode"]
  M --> H["CP hardware queue, HQD"]
  K -->|"mmap the doorbell page"| DB["doorbell register mapped into the process"]
  DB -.->|"every launch from now on: plain stores, no syscall"| H
```

From then on, every launch is ordinary loads and stores from user space. There
is no system call and no driver code per kernel. That is why a kernel launch
costs microseconds and not tens of microseconds.

The queue the application sees is `hsa_queue_t` (SysArch 1.2, Table 2–1):

| field | what `hw/doorbell.c` prints |
| --- | --- |
| `type` | `HSA_QUEUE_TYPE_SINGLE` (1): one producer, so plain stores are enough |
| `features` | kernel dispatch supported |
| `base_address` | the ring, `size` × 64 bytes, aligned to 64 |
| `doorbell_signal` | the signal you store the newest packet ID to |
| `size` | number of slots, **a power of two** |
| `id` | the queue's unique ID |

The **write index** and **read index** are not in the struct. They are
reached only through runtime calls such as
`hsa_queue_add_write_index_screlease` and `hsa_queue_load_read_index_scacquire`
(SysArch §2.8.5), so an implementation is free to keep them wherever its
hardware wants.

### 1.2 Indexes and slots

> "The write_index never wraps around, but the actual address offset used is
> ((write_index % size) * AQL packet size)." SysArch 1.2, §2.8.3

Both indexes are 64-bit counters that only grow. The **packet ID** of a packet
is the write index value its producer reserved. Its slot is `id % size` (a
bitmask, because `size` is a power of two). After `size` packets, the ring
**wraps**: packet `id + size` reuses the slot of packet `id`. The read index
marks the oldest packet the packet processor has not released. The queue is
empty when `write_index == read_index` and full when
`write_index - read_index == size`.

### 1.3 The publish protocol, step by step

These are the steps of [`lab_publish`](../../hw/common/hsa_lab.c#L134), with
the rule from SysArch §2.8.3 that makes each one necessary:

| # | step | code | why |
| --- | --- | --- | --- |
| 1 | reserve a packet ID | `hsa_queue_add_write_index_screlease(q, 1)` | "The value of the write_index before the increment operation is the packet ID of the AQL packet allocated." |
| 2 | wait for the slot to be free | `while (id - read_index >= size)` | "A submitting agent may only modify an allocated AQL packet … when the 'packet ID < read_index + size' condition is fulfilled and the AQL packet format field is set to INVALID." |
| 3 | write bytes 4–63 | `memcpy(slot + 4, …)` | The slot's type is still INVALID, and "Packet processors must not process an AQL packet with the format field set to INVALID." |
| 4 | store header and setup | one 32-bit `__atomic_store_n(…, __ATOMIC_RELEASE)` | "The agent is required to ensure that the rest of the AQL packet is globally visible before or at the same time as the format field is written", and the first 32 bits "must only be accessed using 32-bit atomic transactions." |
| 5 | ring the doorbell | `hsa_signal_store_screlease(q->doorbell_signal, id)` | "An agent notifies the packet processor by signaling the queue doorbell with a packet ID equal to the packet ID of the packet or to a subsequent packet ID." |

*Diagram: the five publish steps on real hardware, and what the CP does with them*

```mermaid
sequenceDiagram
  autonumber
  participant P as Producer, lab_publish
  participant Q as Ring memory
  participant D as Doorbell, MMIO
  participant CP as Command processor
  P->>Q: add_write_index 1, returns packet ID id
  loop while id - read_index >= size
    P->>Q: load read_index, ring full
  end
  P->>Q: write bytes 4 to 63 of slot id mod size, type still INVALID
  P->>Q: 32-bit release store of header and setup, packet valid
  P->>D: store id
  D->>CP: wake up
  CP->>Q: read the 64-byte packet
  CP->>Q: set type INVALID, read_index + 1
  Note over CP: launch, kernel runs, release fence
  CP-->>P: decrement completion_signal, the host wait returns
```

Two consequences are worth knowing:

- **The doorbell is a wake-up call, not a gate.** "Packet processors may
  process AQL packets after the packet format field is updated, but before the
  doorbell is signaled. Agents must not rely on the doorbell as a 'gate'." It
  is step 4 that hands the packet over. One doorbell can also announce several
  packets: ring it with the last ID.
- **Single-producer queues need monotonic doorbells.** "For queues with a type
  restricting them to single producer mechanics, the value signaled on the
  doorbell must be monotonically increasing." MGPUSim's CP enforces this: it
  panics if a doorbell skips or repeats an index.

### 1.4 The doorbell is an MMIO store

On AMD hardware the doorbell signal is backed by a 64-bit **doorbell
register** on the GPU, in a doorbell page that `amdkfd` maps into the process
(`kfd_doorbell_mmap`). `hsa_signal_store_screlease` on a queue's doorbell
signal ends in ROCr's `AqlQueue::StoreRelaxed`:

```c++
*(signal_.hardware_doorbell_ptr) = uint64_t(value);   // amd_aql_queue.cpp L526
```

That store crosses PCIe as a posted write and wakes up the CP's queue logic.
`hw/doorbell.c` prints the register's address, which comes from
`hsa_amd_queue_get_info(q, HSA_AMD_QUEUE_INFO_DOORBELL_ID, …)`. ROCr returns
`hardware_doorbell_ptr` for that query (`amd_aql_queue.cpp` L556–558).

### 1.5 Completion

When the kernel is done and its release fence has run, the packet processor
**decrements** `completion_signal`. The host sets the signal to 1 before the
launch and waits for it to drop below 1 (`lab_wait`, using
`hsa_signal_wait_scacquire(…, HSA_SIGNAL_CONDITION_LT, 1, …)`). Separately,
the packet processor sets the slot back to INVALID and advances the read
index. The read index says nothing about whether the kernel has *finished*:

> "A packet processor may choose to release a packet slot (by incrementing
> read_index and setting the format field to INVALID) at any time after a
> packet has been submitted, regardless of the state of the task specified by
> the packet." SysArch 1.2, §2.8.3

### 1.6 Direct submission (MGPUSim only)

With `-direct` (MGPUSim's `WithAQLQueue(0, …)`) there is no ring. The driver
puts the whole packet inside the launch message. This was MGPUSim's only mode
before it modeled AQL, and its internal copy kernels still use it. Comparing
the two modes isolates what the ring adds: one 64-byte memory read per launch.

### 1.7 How the sniffer sees messages

MGPUSim is built on **Akita**. Components talk only through **ports**, which
send and receive messages, and every port is *hookable*. `lab.Sniffer`
registers a hook on three ports:

- `Driver.GPU`
- `GPU[1].CommandProcessor.ToDriver`
- `GPU[1].CommandProcessor.ToQueue[0]`, the CP's port to the ring memory

Each hook fires at `HookPosPortMsgSend` or `HookPosPortMsgRecvd` with the
message and is stamped with the simulated time. A second hook on the runtime
records `BeforeKernelLaunch` and `KernelCompleted`. The simulator is not
modified; the hooks only observe. `collect()` then matches each doorbell to
its ring read (by slot address), its data response (by message ID) and its
completion.

*Diagram: what the sniffer records for launch 1 (default HBM ring)*

```mermaid
sequenceDiagram
  participant RT as Runtime hook
  participant DR as Driver.GPU
  participant CPD as CP.ToDriver
  participant CPQ as CP.ToQueue 0
  participant MEM as Ring memory, HBM
  RT->>DR: BeforeKernelLaunch at 0 ns, packet staged in its slot
  DR->>CPD: LaunchKernelReq, doorbell index 1 and slot_pa, sent 12880 ns
  Note over DR,CPD: 301 ns
  CPD->>CPQ: CP issues the fetch 0.035 ns later
  CPQ->>MEM: ReadReq 64 B at slot_pa, 13181.035 ns
  MEM-->>CPQ: DataReadyRsp 64 B, 13278.615 ns, 98 ns
  Note over CPQ: decode, check type and completion_signal equals index
  CPD-->>DR: LaunchKernelRsp kernel complete, sent 15312.325 ns
  Note over DR,CPD: 301 ns
  DR-->>RT: KernelCompleted, 15614 ns
```

---

## 2. Where each concept is in the code

| Concept | `sim/` (observed in MGPUSim) | `hw/` (done on hardware) |
| --- | --- | --- |
| Create the queue | ring allocated on first launch: [`allocateRing`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L21); size and location from [`lab.Build`](../../internal/lab/platform.go#L41) | [`lab_queue_create`](../../hw/common/hsa_lab.c#L98) → `hsa_queue_create`, called at [doorbell.c L41](hw/doorbell.c#L41) |
| Queue fields, doorbell address | ring base derived in [`verify`](sim/main.go#L257) | printed at [L45–55](hw/doorbell.c#L45-L55); `HSA_AMD_QUEUE_INFO_DOORBELL_ID` at [L44](hw/doorbell.c#L44) |
| 1. reserve packet ID | MGPUSim [`queue.NextPacket++`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L96) (one-based) | [`hsa_queue_add_write_index_screlease`](../../hw/common/hsa_lab.c#L140) |
| 2. wait for a free slot | MGPUSim [`driver.blocked`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L63) | [`while (index - read_index >= size)`](../../hw/common/hsa_lab.c#L147) |
| Slot address | MGPUSim [`ringSlot`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L13); checked in [`verify` L257–262](sim/main.go#L257-L262) | [`base_address + (index & (size-1))`](../../hw/common/hsa_lab.c#L151) |
| 3. write the body | MGPUSim [`stageUpload`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L176) (HBM ring) or [`PublishPacket`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L51) (host ring) | [`memcpy(slot + 4, …)`](../../hw/common/hsa_lab.c#L153) |
| 4. header last, release | (the slot is written whole, see §4) | [`__atomic_store_n(…, __ATOMIC_RELEASE)`](../../hw/common/hsa_lab.c#L158) |
| 5. doorbell | MGPUSim [`driver.launch`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L184-L186) sends `PacketPA` + `Doorbell`; seen in [`collect` L103–113](sim/main.go#L103-L113) | [`hsa_signal_store_screlease(doorbell_signal, index)`](../../hw/common/hsa_lab.c#L164) |
| Monotonic doorbell | MGPUSim CP [`publish`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L47) panics if out of order; checked in [`verify` L251–255](sim/main.go#L251-L255) | single producer, one loop: IDs are consecutive by construction |
| CP fetches 64 bytes | MGPUSim [`fetchPacket`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L99); seen in [`collect` L114–125](sim/main.go#L114-L125) | done by the CP itself; the program copies the slot right after publishing, at [L71](hw/doorbell.c#L71) |
| CP decodes and checks | MGPUSim [`receivePacket`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L123) | (firmware) |
| Completion | `LaunchKernelRsp`, seen in [`collect` L126–133](sim/main.go#L126-L133) | [`lab_wait`](../../hw/common/hsa_lab.c#L171) on the completion signal |
| Read index after completion | (not modeled) | [`hsa_queue_load_read_index_scacquire`](hw/doorbell.c#L74) |
| Ring wrap | [`verify` L263–267](sim/main.go#L263-L267) | `-n` larger than the ring (at least 64 slots on ROCr) |
| Direct submission | [`lab.DirectQueue`](sim/main.go#L66-L68) | (no hardware equivalent) |
| Port hooks | [`Sniffer.AttachPorts`](../../internal/lab/sniffer.go#L60), [`portHook.Func`](../../internal/lab/sniffer.go#L40) | – |

---

## 3. Run it

```sh
cd modules/01-host-interface && make sim hw
bin/doorbell_sniffer_sim                            # 3 launches, 64-slot ring in HBM
bin/doorbell_sniffer_sim -n 5 -slots 2 -prefetch 1  # watch the ring wrap
bin/doorbell_sniffer_sim -host                      # ring in host memory, fetched over PCIe
bin/doorbell_sniffer_sim -direct                    # no ring
bin/doorbell_hw                                     # the real thing (AMD GPU only)
```

The message log of the first launch:

```text
       0.000  Runtime                              hook  BeforeKernelLaunch  host enqueues launch #1 (grid [1024 1 1], wg [256 1 1])
   12880.000  Driver.GPU                           send  LaunchKernelReq  DOORBELL write_index=1 slot_pa=0x101200000 queue=1 (8 B on the wire)
   13181.000  GPU[1].CommandProcessor.ToDriver     recv  LaunchKernelReq  DOORBELL write_index=1 slot_pa=0x101200000 queue=1 (8 B on the wire)
   13181.035  GPU[1].CommandProcessor.ToQueue[0]   send  ReadReq          fetch 64 B from ring slot 0x101200000
   13278.615  GPU[1].CommandProcessor.ToQueue[0]   recv  DataReadyRsp     64 B of packet data
   15312.325  GPU[1].CommandProcessor.ToDriver     send  LaunchKernelRsp  kernel complete
   15613.000  Driver.GPU                           recv  LaunchKernelRsp  kernel complete
   15614.000  Runtime                              hook  KernelCompleted     launch #1
```

How to read it:

- The 12.9 µs before the first doorbell are one-time setup: code upload,
  kernel arguments and the ring's own allocation.
- The doorbell takes **301 ns** to reach the CP, the PCIe path from host to
  GPU.
- The CP reacts within 35 ps and reads the slot.
- The 64-byte fetch from HBM takes **98 ns**.
- About 2 µs later the empty kernel is done, and the completion takes another
  301 ns back to the host.

With `-n 5 -slots 2 -prefetch 1` the slot addresses alternate. That is the
wrap:

```text
  kind       index  slot_pa         doorbell->CP  CP->fetch  fetch    dispatch->done  host sees done
  AQL            1  0x101200000          301.000      0.035   97.580        2033.710        2733.000
  AQL            2  0x101200040          301.000      0.225   98.175        2010.505        2710.000
  AQL            3  0x101200000          301.000      0.210   97.580        2011.695        2711.000
  AQL            4  0x101200040          301.000      0.005   98.175        2010.505        2710.000
  AQL            5  0x101200000          301.000      0.205   98.175        1884.365        2584.000
  ...
  [PASS] slot address = ring base 0x101200000 + ((index-1) mod 2) * 64
  [PASS] after 2 launches the ring wraps: index 3 reuses the slot of index 1
```

*Diagram: with 2 slots, write indexes 1 to 5 alternate between two addresses*

```mermaid
flowchart LR
  I1["index 1"] --> S0
  I3["index 3"] --> S0
  I5["index 5"] --> S0
  I2["index 2"] --> S1
  I4["index 4"] --> S1
  subgraph RING["ring of 2 slots"]
    S0["slot 0 at 0x101200000"]
    S1["slot 1 at 0x101200040"]
  end
```

| ring | doorbell → CP | 64 B fetch | packet → kernel done | doorbell → host sees done |
| --- | ---: | ---: | ---: | ---: |
| HBM (default) | 301 ns | 98 ns | 2034 ns | 2733 ns |
| host memory (`-host`) | 301 ns | 702 ns | 2035 ns | 3340 ns |
| direct (`-direct`) | 301 ns | – | 2036 ns | 2638 ns |

The program also decodes the fetched packet, in the format of example 01. Its
`kernel_object` is `0x201600`, where the runtime placed the kernel's code
object in simulated GPU memory. Its `completion_signal` is `1`, the write
index (see §4).

**`bin/doorbell_hw` on a GPU** prints:

- the `hsa_queue_t` fields and the MMIO doorbell address;
- one line per launch (write index, slot address, doorbell value, read index
  after completion, host time from reserve to doorbell) followed by the
  slot's 64 bytes in hex;
- the last packet, decoded.

`-size` sets the ring size. It is rounded up to a power of two and clamped to
ROCr's range of 64 to 131072 slots, so to see a wrap on hardware run
`bin/doorbell_hw -n 70`: index 64 reuses the slot of index 0. Without a GPU
the program prints "no AMD GPU agent" and exits 2.

---

## 4. What MGPUSim does differently here

| Real hardware | MGPUSim v5 |
| --- | --- |
| No driver per launch; the application does steps 1–5 | The simulated **driver** does steps 2 and 5 for every launch. |
| The doorbell is a 64-bit MMIO store | The doorbell is an 8-byte `LaunchKernelReq` message carrying `Doorbell` (the index) and `PacketPA`, the slot's *physical* address, so the CP needs no translation for the ring. |
| The body is written first, then a 32-bit atomic header store | The slot is written whole, by a timed upload to HBM or one `WriteHost`. Ordering is guaranteed because the driver sends the doorbell only afterwards. |
| `completion_signal` is a signal handle | It holds the write index. The CP checks `CompletionSignal == Doorbell` to catch a stale slot. Completion is a `LaunchKernelRsp` message. |
| The packet processor sets the slot to INVALID and advances `read_index` | There is no read index and no INVALID write-back. The driver counts launches in flight and frees a slot at completion. |
| IDs start at 0, slot = `id % size` | IDs start at 1, slot = `(id - 1) % size` |
| Ring in host GTT by default (ROCr) | Ring in HBM by default; `-host` for host memory |

---

## 5. Try this

1. Run `-n 5 -slots 2 -prefetch 1` and explain every `slot_pa`. Then predict
   the slot of index 100 with `-slots 64`.
2. Why does `-host` cost 600 ns more per launch, even though the doorbell
   latency doesn't change? Which part of the path crosses PCIe twice?
3. Find where the 301 ns doorbell latency comes from: start at the
   `rootComplexLatency` and `switchLatency` defaults in
   [`timingconfig/builder.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/builder.go#L72).
   Change one and run again.
4. In a scratch copy of MGPUSim, make the driver send index 3 before 2. Which
   check fires? What would a real single-producer queue do (SysArch §2.8.3)?
5. On a GPU: run `bin/doorbell_hw -n 5`. Is `read_index_after` always equal to
   `write_index + 1`? What does the spec allow?

---

## 6. Support documentation

**Specifications**

- HSA Foundation, [*HSA Platform System Architecture Specification 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-SysArch-1.2.pdf):
  - §2.8 User mode queuing, Table 2–1 (the queue structure), pp. 17–18;
  - **§2.8.3 Queue mechanics**, pp. 19–20: every rule quoted above;
  - §2.8.4 Multiple vs. single submitting agents, p. 21;
  - §2.8.5 Queue index access, p. 22;
  - §2.9.2 Packet process flow (when `completion_signal` is decremented), p. 26.
- HSA Foundation, [*HSA Runtime Programmer's Reference Manual 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-Runtime-1.2.pdf):
  - §1.2.2 Queues and AQL packets and §1.2.3 Signals and packet launch, pp. 17–18, which include a sample launch sequence;
  - §2.4 Signals, p. 44;
  - §2.5 Queues, p. 68 (`hsa_queue_create`, the index functions).
- LLVM, *User Guide for AMDGPU Backend*: [HSA AQL queue](https://llvm.org/docs/AMDGPUUsage.html#hsa-aql-queue) and [HSA signals](https://llvm.org/docs/AMDGPUUsage.html#hsa-signals) (AMD's signal and queue layout in memory).
- Linux kernel documentation, [AMDGPU user mode queues](https://docs.kernel.org/gpu/amdgpu/userq.html): doorbells, MQDs and the newer `amdgpu` user-queue interface.

**Source code: the real path** (pinned)

- ROCm `hsa.h` at `rocm-systems@edd3abd5`:
  - [`hsa_queue_t` L2348](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2348);
  - [`hsa_queue_create` L2475](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2475);
  - [`hsa_queue_load_read_index_scacquire` L2609](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2609);
  - [`hsa_queue_add_write_index_screlease` L2804](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2804);
  - [`hsa_signal_store_screlease` L1518](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L1518);
  - [`hsa_signal_wait_scacquire` L2102](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2102).
- ROCm `hsa_ext_amd.h`:
  - [`HSA_AMD_QUEUE_INFO_DOORBELL_ID` L5385](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h#L5385);
  - [`hsa_amd_queue_get_info` L5487](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h#L5487).
- ROCr `amd_aql_queue.cpp`:
  - [`AqlQueue::AqlQueue` L84](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L84);
  - [doorbell pointer from KFD L294](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L294);
  - [`StoreRelaxed`, the MMIO write, L519–526](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L519-L526);
  - [`DOORBELL_ID` query L556–558](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L556-L558).
- libhsakmt `queues.c`:
  - [`hsaKmtCreateQueueV2Ctx` L706](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L706);
  - [`AMDKFD_IOC_CREATE_QUEUE` L819](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L819);
  - [`map_doorbell` L323](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L323).
- HIP: [`dispatchAqlPacket` L2728](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L2728) and [`ringQueueDoorbell` L2452](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L2452): the same five steps in HIP.
- Linux v7.3:
  - [`kfd_ioctl_create_queue` L381](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_chardev.c#L381);
  - [`kfd_doorbell_mmap` L106](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_doorbell.c#L106);
  - [`update_mqd` (v9), ring base and doorbell control, L257](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L257);
  - [`struct kfd_ioctl_create_queue_args` L73](https://github.com/torvalds/linux/blob/v7.3/include/uapi/linux/kfd_ioctl.h#L73).

**Source code: MGPUSim** (`dbe4b3dd`)

- Runtime:
  - [`runtime/kernel.go` `prepareDispatch` L87](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L87);
  - [`stageDispatchPacket` L161](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L161);
  - [`runtime/aql.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L13).
- Driver: [`driver.go` `blocked` L63](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L63) and [`launch` L149](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L149).
- CP: [`timing/cp/aql.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L26) (doorbell, publish, fetch, decode).
- Protocol: [`protocol/driverprotocol.go` `LaunchKernelReq` L20](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/protocol/driverprotocol.go#L20).
- Akita hooks:
  - [hook tutorial](https://github.com/sarchlab/akita/tree/v5.7.3/doc/tutorial/hooks), especially `02_hooking_messages.md`;
  - [`sim/hooking` README](https://github.com/sarchlab/akita/blob/v5.7.3/sim/hooking/README.md).

**In this repo**

- [Module 1 README §3](../../README.md#3-real-hardware-the-launch-path-in-the-source-code): the creation path drawn as a call tree.
- [Example 01](../01_packet_anatomy/README.md): the bytes inside the slot.
- [Example 03](../03_ring_sweep/README.md): what happens when the ring is full.
