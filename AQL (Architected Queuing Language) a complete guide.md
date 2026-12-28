# AQL (Architected Queuing Language): a complete guide

Dec 28, 2026 · @Magno Costa Maia

## Overview

AQL (Architected Queuing Language) is the command format a host uses to send work to a GPU or other accelerator, by writing fixed-size 64-byte packets into a ring buffer in shared memory and ringing a doorbell. It was defined by the HSA Foundation, and AMD’s ROCm stack uses it for every compute kernel launch.

The idea behind it is **user-mode queuing**. Older GPU stacks needed a system call into the kernel driver for each launch, and the driver built a vendor-specific command buffer. With AQL, the driver sets up a queue once. After that, the application (through its runtime) writes packets directly into the queue’s memory, and the GPU’s packet processor reads them. No operating system call happens per launch.

AQL standardizes three things:

- **The queue:** a ring buffer of packets with a read index, a write index and a doorbell.
- **The packets:** a 64-byte format with a common 16-bit header, for kernel dispatch, agent dispatch and barriers.
- **The protocol:** the order in which producers write a packet and how the packet processor consumes it, including memory fences and completion signals.

If you’ve written drivers for DMA engines or network cards, the pattern will be familiar: descriptor rings in memory, a producer index, a consumer index and an MMIO doorbell. The difference is that AQL is an architected standard, so packet layout and ordering rules are the same for every compliant device.

*Diagram: The host talks to the GPU through memory: packets in, signals out (AQL launch path · 7 steps between host, memory and GPU)*

```mermaid
flowchart LR
  subgraph HOST["Host CPU"]
    APP["Application"]
    RT["Runtime, ROCr: builds packets, waits"]
  end
  subgraph MEM["Shared memory"]
    Q[("AQL queue: ring of 64-byte packets")]
    KA["Kernel arguments"]
    SIG["Completion signal"]
  end
  subgraph GPU["GPU"]
    CP["Packet processor, CP: reads and launches packets"]
    CU["Compute units"]
  end
  APP -->|launch| RT
  RT -->|"1 write packet"| Q
  RT -->|"2 ring doorbell, MMIO write"| CP
  CP -->|"3 read packet"| Q
  CP -->|"4 dispatch"| CU
  CU -->|"5 read arguments"| KA
  CP -->|"6 decrement"| SIG
  SIG -->|"7 wait returns"| RT
  classDef hl fill:#fde68a,stroke:#b45309,color:#000
  class Q hl
```

The runtime writes a packet into the queue (1) and rings the doorbell (2). The CP reads the packet (3) and dispatches workgroups to the compute units (4), whose waves read their arguments (5). When the kernel ends, the CP decrements the completion signal (6) and the host’s wait returns (7). The kernel driver is involved only once, when the queue is created.

**Key terms**

| Term | Meaning |
| --- | --- |
| Agent | A device that consumes AQL packets, such as a GPU. The host CPU is also an agent. |
| Packet processor | The hardware or firmware on the agent that reads packets from a queue. On AMD GPUs this is the command processor (CP). |
| Producer | Any thread that writes packets into a queue. |
| Signal | A 64-bit value in shared memory used for completion and dependencies. |
| Kernel object | Handle of the compiled kernel. On AMD it is the address of a 64-byte kernel descriptor. |
| Kernarg segment | Memory holding a kernel’s arguments, pointed to by the dispatch packet. |

## Queues

An AQL queue is a ring buffer of 64-byte packet slots in memory that both the host and the agent can access, plus two 64-bit indexes and a doorbell. The runtime creates it once, with the driver’s help, and then producers use it with no further system calls.

**Rules for the ring buffer (HSA System Architecture spec, section 2.8)**

- The base address is aligned to 64 bytes, the packet size.
- The size is a power of two, counted in packets.
- `write_index` and `read_index` are 64-bit unsigned counters. Both start at 0, only ever increase, and never wrap.
- A packet’s slot is `base_address + (index % size) * 64`. Because size is a power of two, `% size` is a cheap mask.
- The queue is empty when `write_index == read_index`, and full when `write_index - read_index == size`.

The indexes never wrap, so a packet’s index is also a unique **packet ID** for the life of the queue. Producers use it to ring the doorbell, and the runtime uses it to track which packets have finished.

*Diagram: Indexes keep growing; the slot is index mod size (AQL ring buffer · example with 8 slots)*

```mermaid
flowchart LR
  subgraph RING["8 slots, in address order"]
    direction LR
    S0["slot 0: INVALID, index 16 lands here after the wrap"] --> S1["slot 1: INVALID"] --> S2["slot 2: pkt 10"] --> S3["slot 3: pkt 11"]
    S3 --> S4["slot 4: pkt 12"] --> S5["slot 5: pkt 13"] --> S6["slot 6: INVALID"] --> S7["slot 7: INVALID"]
  end
  RI(["read_index = 10: CP reads here"]) --> S2
  WI(["write_index = 14: next packet goes here"]) --> S6
  classDef pub fill:#bfdbfe,stroke:#1d4ed8,color:#000
  class S2,S3,S4,S5 pub
```

Shaded: published packets the CP hasn’t consumed yet. Used = write\_index − read\_index = 4 of 8 slots.

Packets 10 to 13 are published and waiting. The CP consumes from slot 2 upward; the next producer gets packet ID 14, which lands in slot 6.

**Who owns what**

| Field | Written by | Read by |
| --- | --- | --- |
| Packet slots | producers (body and header) | packet processor; it also resets the header to INVALID after use |
| `write_index` | producers | producers, packet processor |
| `read_index` | packet processor | producers (to check for free space) |
| Doorbell | producers | packet processor (hardware wakes up) |

**The `hsa_queue_t` structure**

The runtime hands applications this 40-byte structure. The indexes aren’t in it: they’re accessed only through the runtime’s index functions, which hide where the implementation keeps them.

| Field | Type | Meaning |
| --- | --- | --- |
| `type` | 32-bit enum | `HSA_QUEUE_TYPE_MULTI` (0), `SINGLE` (1) or `COOPERATIVE` (2) |
| `features` | 32-bit flags | `KERNEL_DISPATCH` (1) and/or `AGENT_DISPATCH` (2) packets accepted |
| `base_address` | pointer | start of the packet ring buffer |
| `doorbell_signal` | `hsa_signal_t` | the doorbell, managed by the runtime |
| `size` | 32-bit | number of packet slots (power of two) |
| `id` | 64-bit | queue identifier |

**Queue types**

- **MULTI:** several threads may submit. Each must reserve a slot with an atomic read-modify-write on `write_index` (atomic add, or compare-and-swap).
- **SINGLE:** only one producer. It can keep a private copy of `write_index` and update the shared one with a plain atomic store. Doorbell values must increase monotonically.
- **COOPERATIVE:** multi-producer like MULTI, used by ROCm for cooperative launches, where all workgroups of a grid must be resident at once (for grid-wide synchronization).

**Index access functions**

Each index operation comes in memory-ordering variants. The `scacquire`/`screlease` names mean sequentially consistent acquire and release.

| Operation | Functions |
| --- | --- |
| Load read index | `hsa_queue_load_read_index_scacquire`, `_relaxed` |
| Load write index | `hsa_queue_load_write_index_scacquire`, `_relaxed` |
| Store write index | `hsa_queue_store_write_index_screlease`, `_relaxed` |
| Add to write index | `hsa_queue_add_write_index_scacq_screl`, `_scacquire`, `_screlease`, `_relaxed` |
| Compare-and-swap write index | `hsa_queue_cas_write_index_scacq_screl`, `_scacquire`, `_screlease`, `_relaxed` |

**The doorbell**

The doorbell is an HSA signal that producers write with `hsa_signal_store_relaxed` or `hsa_signal_store_screlease`, giving the ID of the newest packet that’s ready. Only stores are allowed on it: exchange, compare-and-swap and arithmetic on a doorbell are undefined. On AMD GPUs the store lands in a memory-mapped doorbell page, which wakes the command processor (see *AQL on AMD GPUs*).

Producers may batch: write several packets, then ring the doorbell once with the last packet’s ID.

## Packet format

Every AQL packet is exactly 64 bytes, one slot of the ring buffer. All packet types start with the same 16-bit header, and the rest of the layout depends on the type in that header.

**The 16-bit header**

| Bits | Field | Values |
| --- | --- | --- |
| 0–7 | `TYPE` | packet type: 0 vendor-specific, 1 invalid, 2 kernel dispatch, 3 barrier-AND, 4 agent dispatch, 5 barrier-OR |
| 8 | `BARRIER` | 1 = don’t launch until every earlier packet in this queue has completed |
| 9–10 | `SCACQUIRE_FENCE_SCOPE` | 0 none, 1 agent, 2 system (3 reserved) |
| 11–12 | `SCRELEASE_FENCE_SCOPE` | 0 none, 1 agent, 2 system (3 reserved) |
| 13–15 | reserved | 0 |

Older code uses the names `ACQUIRE_FENCE_SCOPE` and `RELEASE_FENCE_SCOPE`, which are deprecated aliases for the same bits.

**Why the header matters so much.** The `TYPE` field doubles as the packet’s “valid” flag. A slot whose type is `INVALID` (1) is ignored by the packet processor. A producer fills in everything else first and writes the header last, so the moment the type becomes valid, the whole packet is already visible in memory. The header is written atomically with the next 16 bits (the first 32 bits of the packet) and with release ordering. *Submitting a packet* covers this step by step.

The header is usually built with shifts using the `HSA_PACKET_HEADER_*` offsets from `hsa.h`:

```c
uint16_t header =
    (HSA_PACKET_TYPE_KERNEL_DISPATCH << HSA_PACKET_HEADER_TYPE) |
    (1 << HSA_PACKET_HEADER_BARRIER) |
    (HSA_FENCE_SCOPE_SYSTEM << HSA_PACKET_HEADER_SCACQUIRE_FENCE_SCOPE) |
    (HSA_FENCE_SCOPE_SYSTEM << HSA_PACKET_HEADER_SCRELEASE_FENCE_SCOPE);
```

## Packet types

AQL defines six packet types. Kernel dispatch is the one used for every GPU kernel launch; the barrier packets express dependencies between work.

| Type value | Name | Purpose |
| --- | --- | --- |
| 0 | Vendor-specific | format defined by the vendor (AMD uses it for the barrier-value packet) |
| 1 | Invalid | empty slot, or a packet not yet published; ignored by the packet processor |
| 2 | Kernel dispatch | launch a kernel over a 1D, 2D or 3D grid |
| 3 | Barrier-AND | wait until **all** dependency signals reach 0 |
| 4 | Agent dispatch | ask the agent to run a built-in function (not a kernel) |
| 5 | Barrier-OR | wait until **any** dependency signal reaches 0 |

### Kernel dispatch packet

This packet carries everything needed to launch a kernel. The table lists each field, and the drawing after it shows the same layout as a memory map.

| Offset (bytes) | Field | Size | Meaning |
| --- | --- | --- | --- |
| 0 | `header` | 2 | type 2, barrier bit, fence scopes |
| 2 | `setup` | 2 | bits 0–1: number of grid dimensions (1, 2 or 3) |
| 4 | `workgroup_size_x` | 2 | work-items per workgroup, X |
| 6 | `workgroup_size_y` | 2 | Y (1 if unused) |
| 8 | `workgroup_size_z` | 2 | Z (1 if unused) |
| 10 | `reserved0` | 2 | must be 0 |
| 12 | `grid_size_x` | 4 | total work-items in X (not workgroups) |
| 16 | `grid_size_y` | 4 | total work-items in Y |
| 20 | `grid_size_z` | 4 | total work-items in Z |
| 24 | `private_segment_size` | 4 | scratch bytes per work-item |
| 28 | `group_segment_size` | 4 | LDS bytes per workgroup |
| 32 | `kernel_object` | 8 | handle of the compiled kernel (on AMD: address of the kernel descriptor) |
| 40 | `kernarg_address` | 8 | pointer to the kernel arguments |
| 48 | `reserved2` | 8 | must be 0 |
| 56 | `completion_signal` | 8 | signal decremented when the kernel completes; 0 = none |

*Diagram: The 64-byte kernel dispatch packet, 8 bytes per row (Kernel dispatch packet · memory map and header bits)*

```text
offset   +0   +1   +2   +3   +4   +5   +6   +7
       +---------+---------+---------+---------+
    0  | header* |  setup  |  wg_x   |  wg_y   |
       +---------+---------+---------+---------+
    8  |  wg_z   |reserved0|    grid_size_x    |
       +---------+---------+-------------------+
   16  |    grid_size_y    |    grid_size_z    |
       +-------------------+-------------------+
   24  | private_seg_size  |  group_seg_size   |
       +-------------------+-------------------+
   32  |       kernel_object (on AMD: address  |
       |       of the kernel descriptor)       |
       +---------------------------------------+
   40  |            kernarg_address            |
       +---------------------------------------+
   48  |               reserved2               |
       +---------------------------------------+
   56  |           completion_signal           |
       +---------------------------------------+
 * written last, atomically with setup, to publish the packet

 header bits   15    13 12    11 10     9    8   7                 0
              +--------+--------+--------+---+--------------------+
              |reserved|  REL   |  ACQ   | B |        TYPE        |
              +--------+--------+--------+---+--------------------+
 TYPE: packet type   B: barrier bit
 ACQ / REL: acquire and release fence scopes (0 none, 1 agent, 2 system)
```

The packet is little-endian: the header occupies the first two bytes, with the packet type in the low byte.

Two details trip people up. The grid size counts **work-items**, not workgroups, so a grid of 1,024 work-items with workgroups of 256 makes 4 workgroups. And the grid doesn’t have to be a multiple of the workgroup size: the last workgroup in each dimension may be partial. On AMD, code object v5 tells the kernel the size of that partial workgroup in the hidden arguments `hidden_remainder_x/y/z` ([LLVM AMDGPUUsage, kernel argument metadata v5](https://llvm.org/docs/AMDGPUUsage.html#amdgpu-amdhsa-code-object-kernel-argument-metadata-map-table-v5)).

### Barrier-AND and barrier-OR packets

Both have the same layout. They hold up to five dependency signals and block every later packet in the queue until their condition is met.

| Offset | Field | Size | Meaning |
| --- | --- | --- | --- |
| 0 | `header` | 2 | type 3 (AND) or 5 (OR) |
| 2 | `reserved0` | 2 | 0 |
| 4 | `reserved1` | 4 | 0 |
| 8 | `dep_signal[5]` | 5 × 8 | signals to wait on |
| 48 | `reserved2` | 8 | 0 |
| 56 | `completion_signal` | 8 | decremented when the barrier is satisfied |

A null dependency (handle 0) counts as already satisfied in barrier-AND and as never satisfied in barrier-OR, so unused slots can stay 0 in both. To wait on more than five signals, chain several barrier-AND packets.

Barriers are how you build dependencies across queues: kernel A in queue 1 has a completion signal, and a barrier-AND in queue 2 waits on it before kernel B.

*Diagram: a cross-queue dependency through a signal*

```mermaid
flowchart LR
  subgraph Q1["queue 1"]
    A["kernel A, completion_signal = sA"]
  end
  subgraph Q2["queue 2"]
    BAR["barrier-AND, dep_signal 0 = sA"] --> B["kernel B"]
  end
  A -->|"CP decrements sA to 0"| S(("signal sA"))
  S -->|"condition met, queue 2 continues"| BAR
```

### Agent dispatch packet

This asks the agent to run a function identified by a number, rather than a kernel. It’s used for agent-specific services and is rare in GPU code.

| Offset | Field | Size | Meaning |
| --- | --- | --- | --- |
| 0 | `header` | 2 | type 4 |
| 2 | `type` | 2 | application-defined function number |
| 4 | `reserved0` | 4 | 0 |
| 8 | `return_address` | 8 | where the result goes |
| 16 | `arg[4]` | 4 × 8 | arguments |
| 48 | `reserved2` | 8 | 0 |
| 56 | `completion_signal` | 8 | completion |

### Vendor-specific packets: AMD barrier-value

AMD defines one vendor packet, `HSA_AMD_PACKET_TYPE_BARRIER_VALUE` (format 2). It’s supported only on kernel dispatch queues of AMD GPU agents. It halts the queue until `(signal_value & mask) <cond> value` holds, which allows waits such as “until counter ≥ N” that a barrier-AND can’t express.

| Offset | Field | Size | Meaning |
| --- | --- | --- | --- |
| 0 | `header.header` | 2 | type 0 (vendor-specific) plus barrier and fence bits |
| 2 | `header.AmdFormat` | 1 | 2 = barrier-value |
| 3 | `header.reserved` | 1 | 0 |
| 4 | `reserved0` | 4 | 0 |
| 8 | `signal` | 8 | signal to watch; handle 0 counts as satisfied |
| 16 | `value` | 8 | value to compare against |
| 24 | `mask` | 8 | ANDed with the signal’s value before comparing |
| 32 | `cond` | 4 | comparison (equal, not equal, less than, greater or equal) |
| 36 | `reserved1` | 4 | 0 |
| 40 | `reserved2` | 8 | 0 |
| 48 | `reserved3` | 8 | 0 |
| 56 | `completion_signal` | 8 | completion |

## Submitting a packet

A producer submits a packet in four moves: reserve a slot, fill in the body, publish the header, ring the doorbell. The order is the whole point: the packet processor may look at a slot at any moment, so the packet must become valid in one atomic step, after everything else is in memory.

**Steps for a multi-producer queue**

1. **Reserve a packet ID.** Atomically add 1 to `write_index`. The value *before* the add is your packet ID. Other producers get different IDs, so no two threads ever write the same slot.
2. **Wait for space.** If `packet_id - read_index >= size`, the queue is full: your slot still holds a packet the GPU hasn’t consumed. Spin (or back off) until `read_index` moves forward.
3. **Find the slot.** `slot = base_address + (packet_id & (size - 1)) * 64`.
4. **Write the body.** Fill in every field except the first 32 bits (header and setup). The slot’s header is still `INVALID`, so the packet processor ignores it.
5. **Publish.** Write header and setup together as one 32-bit atomic store with release ordering. Release ordering guarantees the body is visible before the new type is.
6. **Ring the doorbell.** Store the packet ID (or a later one, when batching) to the doorbell signal.

*Diagram: Publishing the header is the moment a packet becomes visible to the GPU (Packet submission · producer and packet processor)*

```mermaid
sequenceDiagram
  autonumber
  participant P as Producer thread
  participant Q as Queue memory
  participant D as Doorbell
  participant PP as Packet processor
  P->>Q: write_index += 1 gives the packet ID
  P->>Q: check space against read_index
  P->>Q: write body, header still INVALID
  rect rgba(253, 230, 138, 0.45)
  P->>Q: publish header with a release store
  end
  P->>D: store packet ID to the doorbell
  D->>PP: wakes the CP
  PP->>Q: read packet, type is now valid
  PP->>Q: set type INVALID, read_index += 1
```

Steps 1 to 5 are the producer’s; 6 to 8 are the packet processor’s. Until step 4, the slot still reads as INVALID, so the CP can never see a half-written packet.

A single-producer queue can skip the atomic add: load `write_index`, check for space, write the packet, then store `write_index + 1` and ring the doorbell, in increasing order.

```c
/* Multi-producer submission of a prepared kernel dispatch packet. */
uint64_t id = hsa_queue_add_write_index_scacq_screl(queue, 1);

while (id - hsa_queue_load_read_index_scacquire(queue) >= queue->size)
    ;  /* queue full: wait for the packet processor */

hsa_kernel_dispatch_packet_t *slot =
    (hsa_kernel_dispatch_packet_t *)queue->base_address + (id & (queue->size - 1));

/* Body first: copy everything after the first 32 bits. */
memcpy((uint8_t *)slot + 4, (uint8_t *)&pkt + 4, sizeof(pkt) - 4);

/* Publish: header + setup in one 32-bit atomic release store. */
uint32_t header_setup = pkt.header | ((uint32_t)pkt.setup << 16);
__atomic_store_n((uint32_t *)slot, header_setup, __ATOMIC_RELEASE);

/* Tell the packet processor. */
hsa_signal_store_screlease(queue->doorbell_signal, id);
```

**Common mistakes**

- Writing the header before the body, or with a plain store. The GPU can read a half-written packet.
- Leaving `reserved` fields uninitialized. They must be 0.
- Forgetting the space check. On a full queue you overwrite a packet that hasn’t run yet.
- Using the wrong grid size: it counts work-items, not workgroups.
- Reusing a completion signal without resetting its value first (see *Signals and completion*).

## Packet processor

The packet processor is the consumer side: it watches the queue, launches packets strictly in order, and signals completion. Each packet goes through three phases.

| Phase | Starts when | What happens |
| --- | --- | --- |
| Launch | all earlier packets in the queue have finished launching, and, if the packet’s barrier bit is set, all earlier packets have **completed** | the processor reads the packet; at the end of launch it applies the **acquire** fence |
| Active | launch is done | a dispatch packet’s kernel runs; a barrier packet waits for its dependency signals and blocks the queue meanwhile |
| Completion | the kernel finishes, or the barrier’s condition is met | the processor applies the **release** fence, then atomically decrements the completion signal (if one is set) |

**In-order launch, overlapping execution.** Packets launch in queue order, but launching doesn’t wait for the previous kernel to finish. Without the barrier bit, several kernels from one queue can be active at once, sharing the GPU. Set the barrier bit when a kernel needs the results of the one before it.

**Freeing the slot.** After consuming a packet, the processor sets its type back to `INVALID`, makes that visible, and then increments `read_index`. A slot can be freed as soon as the processor has the packet, which may be before the kernel finishes. So `read_index` tells producers a slot is free to reuse; it doesn’t tell you work is done. Use completion signals for that.

**Barrier bit vs barrier packets.** The barrier bit orders a packet after everything earlier **in the same queue**. Barrier-AND and barrier-OR packets wait on **signals**, which can come from any queue or from the host. Use the bit for simple sequential chains and barrier packets for cross-queue dependencies.

*Diagram: the three phases of every packet, and where the fences run*

```mermaid
stateDiagram-v2
  direction LR
  state "Launch" as L
  state "Active" as A
  state "Completion" as C
  [*] --> L: earlier packets launched, and completed if the barrier bit is set
  L --> A: acquire fence applied
  A --> C: kernel finished, or barrier condition met
  C --> [*]: release fence, then decrement completion_signal
```

**Errors.** If a packet fails at launch, while active or at completion, the queue enters an error state: no new packets launch on it, while other queues in the same process keep running. The runtime calls the queue’s error callback once. The usual recovery is to destroy the queue and create a new one; some errors are fatal to the process.

## Signals and completion

A signal is a 64-bit integer in shared memory that agents can update atomically and wait on. AQL uses signals in three places: the completion signal of every packet, the dependency signals of barrier packets, and the queue’s doorbell.

**How completion works.** When a packet completes, the packet processor atomically **decrements** its completion signal by 1. The host (or another queue) waits until the value reaches a target, usually 0.

- One kernel: set the signal to 1 before submitting, then wait until it’s 0.
- N kernels sharing one signal: set it to N, and wait for 0 to know all have finished.
- No signal (handle 0): nothing is written. Use this for intermediate kernels whose completion you track another way, such as through a later packet with the barrier bit.

*Diagram: one completion signal, from creation to reuse*

```mermaid
sequenceDiagram
  participant H as Host thread
  participant S as Completion signal
  participant CP as Packet processor
  H->>S: create with value 1, or store 1 to reset
  H->>CP: submit packet with completion_signal = S, ring doorbell
  Note over CP: launch, kernel runs
  CP->>S: release fence, then atomic decrement to 0
  H->>S: hsa_signal_wait_scacquire LT 1 returns 0
  Note over H,CP: with interrupts enabled, the GPU wakes a BLOCKED waiter
```

**Main API calls**

| Call | Purpose |
| --- | --- |
| `hsa_signal_create(initial, num_consumers, consumers, &sig)` | create a signal with an initial value |
| `hsa_signal_store_relaxed` / `_screlease` | set the value (for example, reset to 1 before reuse) |
| `hsa_signal_load_scacquire` / `_relaxed` | read the current value |
| `hsa_signal_wait_scacquire(sig, cond, compare, timeout, wait_state)` | wait until the condition holds; returns the observed value |
| `hsa_signal_destroy` | free it |

Wait conditions are `EQ`, `NE`, `LT` and `GTE`. The wait state is a hint: `HSA_WAIT_STATE_ACTIVE` spins (lowest latency, burns a CPU core), and `HSA_WAIT_STATE_BLOCKED` lets the thread sleep until woken.

**On AMD hardware,** a signal is a small structure in memory holding the value. The command processor writes the decremented value at completion. If the signal is set up for interrupts, the GPU also raises an interrupt, and the driver wakes threads blocked in `hsa_signal_wait`.

**Typical pattern**

```c
hsa_signal_t done;
hsa_signal_create(1, 0, NULL, &done);

pkt.completion_signal = done;
/* ... submit the packet ... */

while (hsa_signal_wait_scacquire(done, HSA_SIGNAL_CONDITION_LT, 1,
                                 UINT64_MAX, HSA_WAIT_STATE_BLOCKED) != 0)
    ;

hsa_signal_store_relaxed(done, 1);  /* reset before reusing it */
```

The wait can return early (spuriously or on timeout), so always check the returned value in a loop.

## Memory fences and scopes

The two fence-scope fields in the header tell the packet processor how far memory must be made consistent before a kernel starts (acquire) and after it ends (release). They’re how AQL deals with GPU caches without the programmer issuing cache flushes.

| Scope value | Name | Makes memory consistent with |
| --- | --- | --- |
| 0 | none | no fence |
| 1 | agent | other work on the same agent (global memory and images) |
| 2 | system | the agent and the rest of the system, including the host CPU and other GPUs |

**When each fence runs**

- **Dispatch packets:** acquire at the end of the launch phase, just before the kernel starts; release at the start of the completion phase, before the completion signal is decremented.
- **Barrier packets:** acquire and then release, both in the completion phase.

**Choosing scopes**

| Situation | Acquire | Release |
| --- | --- | --- |
| Kernel reads input the host just wrote | system | — |
| Host reads results after the completion signal | — | system |
| Kernel B consumes kernel A’s output, same GPU | agent (on B) | agent (on A) |
| Another GPU consumes the output | — | system |
| Not sure | system | system |

System scope is always correct but costs the most. Narrowing scopes is an optimization for chains of kernels that stay on one GPU.

**What it means in hardware.** On AMD GPUs, an acquire roughly means invalidating caches so the kernel doesn’t read stale lines, and a release means writing back dirty cache lines so the data is visible at the required scope. The command processor performs these cache actions; the exact operations depend on the GPU generation and are described in the AMDGPU memory model section of the LLVM documentation.

## AQL on AMD GPUs

On AMD GPUs, AQL is the native compute interface: every HIP kernel launch ends up as a kernel dispatch packet that the ROCm runtime writes into a user-mode queue, and the GPU’s command processor (CP) is the packet processor.

**The software stack**

| Layer | Role in AQL |
| --- | --- |
| HIP runtime (CLR) | turns `hipLaunchKernel` into a dispatch: chooses the queue, fills the kernarg buffer, builds the packet |
| ROCr (ROCm runtime, the HSA runtime) | creates queues and signals, provides the queue and signal API, writes packets and rings doorbells |
| amdkfd (Linux kernel driver) | sets up the queue in hardware once: memory queue descriptor (MQD), doorbell page, mapping to a hardware queue slot |
| Command processor (CP) firmware | the packet processor: reads packets, programs dispatch state, handles fences and completion signals |

### Creating a queue

When an application calls `hsa_queue_create`, ROCr allocates the ring buffer and an `amd_queue_t`, then asks amdkfd (through an ioctl) to register it with the hardware. The driver writes an MQD describing the queue, assigns a doorbell, and either the driver or the hardware scheduler (HWS) maps the queue onto one of the CP’s hardware queue slots (HQDs). From then on, the CP watches that queue, and ROCr never calls the kernel again for launches.

*Diagram: the AMD stack: the kernel driver is involved once per queue, not once per launch*

```mermaid
flowchart TB
  HIP["HIP runtime, CLR: hipLaunchKernel builds the dispatch"] --> ROCR["ROCr: hsa_queue_create, ring buffer and amd_queue_t"]
  ROCR -->|"ioctl, once per queue"| KFD["amdkfd: writes the MQD, assigns a doorbell"]
  KFD --> MAP["driver or hardware scheduler, HWS: maps the queue to an HQD"]
  MAP --> HQD["CP hardware queue slot, HQD: watches the ring"]
  HIP -.->|"every launch: write packet, ring doorbell, no syscall"| HQD
```

**`amd_queue_t`** is AMD’s extended queue structure, 256 bytes and 64-byte aligned:

- It starts with the standard 40-byte `hsa_queue_t`.
- `write_dispatch_id` is the write index, updated by producers.
- `read_dispatch_id` is the read index, updated by the CP. It sits in its own cache line, so CP updates don’t cause false sharing with producers.
- Other fields describe the agent (`max_cu_id`, `max_wave_id`) and the apertures used to convert flat addresses for LDS and scratch.

AMD’s code object documentation notes that GFX8 (GCN3) and earlier GPUs support only the SINGLE queue type.

### The kernel object and kernel descriptor

On AMD, the packet’s `kernel_object` is the GPU address of the kernel’s **kernel descriptor**, which the code object loader places in GPU memory. The CP reads it during launch to learn how to set up the waves:

- where the code starts (`kernel_code_entry_byte_offset`, relative to the descriptor);
- `compute_pgm_rsrc1/2` (and `rsrc3` on newer GPUs): register counts, LDS and scratch settings, and which registers to preload;
- static LDS and scratch sizes, and the kernarg segment size;
- `enable_sgpr_*` flags selecting which values the CP and SPI preload into SGPRs.

There are two formats. Code object v2 used the 256-byte `amd_kernel_code_t`. Current code objects (v3 and later) use a 64-byte kernel descriptor; its layout is documented in the LLVM AMDGPU backend docs.

### Kernel arguments

The runtime allocates kernarg memory from a region marked for kernel arguments, writes the arguments in the layout the compiler’s metadata specifies, and puts the address in `kernarg_address`. The compiler also adds hidden arguments after the explicit ones (for example, global offsets, and in newer code objects things like workgroup counts). `llvm-readelf --notes` on a code object lists every argument with its offset and size.

### How the CP launches the kernel

1. The doorbell write wakes the CP for that queue.
2. The CP reads the packet at `read_dispatch_id`, waits for the barrier bit if set, and applies the acquire fence.
3. It reads the kernel descriptor and programs the dispatch: program address, resource settings, grid and workgroup sizes.
4. The dispatcher and SPI launch wavefronts and preload their registers.
5. When every workgroup is done, the CP applies the release fence and decrements the completion signal.

*Diagram: how the CP launches one kernel dispatch packet*

```mermaid
sequenceDiagram
  participant R as ROCr, host
  participant CP as Command processor
  participant M as Memory
  participant SPI as Dispatcher and SPI
  participant CU as Compute units
  R->>CP: doorbell write
  CP->>M: read packet at read_dispatch_id
  Note over CP: wait for the barrier bit if set, apply the acquire fence
  CP->>M: read the kernel descriptor at kernel_object
  CP->>SPI: program the dispatch: code address, resources, grid and workgroup sizes
  SPI->>CU: launch wavefronts, preload SGPRs and VGPRs
  CU-->>CP: every workgroup done
  Note over CP: apply the release fence
  CP->>M: decrement the completion signal
```

The registers each wave starts with come straight from AQL. SGPRs are filled densely from `s0`, in this order, for the entries the kernel descriptor enables:

| Order | SGPR value | Count | Source |
| --- | --- | --- | --- |
| 1 | Private segment buffer | 4 | scratch setup |
| 2 | Dispatch ptr | 2 | address of this AQL packet |
| 3 | Queue ptr | 2 | address of the `amd_queue_t` |
| 4 | Kernarg segment ptr | 2 | the packet’s `kernarg_address` |
| 5 | Dispatch ID | 2 | 64-bit ID of this dispatch |
| 6 | Flat scratch init | 2 | scratch setup |
| 7 | Private segment size | 1 | scratch size |
| 8 | Work-group ID X, Y, Z | 1 each | set per wave by the SPI |
| 9 | Work-group info | 1 | set by the SPI |
| 10 | Private segment wave byte offset | 1 | set per wave by the SPI |

The user SGPRs (the first group) are written by the CP; workgroup IDs and the wave offset are written by the SPI and differ per wave. Work-item IDs go in VGPRs: X in `v0`, plus Y in `v1` and Z in `v2` if enabled. So a kernel can read its own AQL packet (for example the grid size) through the dispatch ptr.

### AMD extensions to AQL

- **Barrier-value packet:** a vendor packet that waits on a masked comparison of a signal’s value (see *Packet types*).
- **CU masking:** `hsa_amd_queue_cu_set_mask` limits a queue to selected compute units, to partition the GPU between queues.
- **Queue priority:** `hsa_amd_queue_set_priority` sets LOW, NORMAL (default) or HIGH priority for dispatch and wave scheduling.
- **Profiling:** with profiling enabled on a queue, `hsa_amd_profiling_get_dispatch_time` returns start and end timestamps for a finished dispatch.

## Worked example: a kernel dispatch in C

This program launches a vector-add kernel by hand with the HSA runtime API, with no HIP runtime involved, so every AQL step in this guide is visible in code. It hasn’t been tested on hardware here; treat it as a starting point and check each call’s status.

**1. The kernel** (`vadd.hip`)

```cpp
#include <hip/hip_runtime.h>

// Workgroup size is fixed at 256. blockIdx and threadIdx come from the
// SGPRs/VGPRs the CP preloads, so they work even though this demo leaves
// the compiler's hidden kernel arguments zeroed. blockDim would not.
extern "C" __global__ __launch_bounds__(256)
void vadd(const float *a, const float *b, float *c, unsigned n) {
    unsigned i = blockIdx.x * 256 + threadIdx.x;
    if (i < n) c[i] = a[i] + b[i];
}
```

Build a code object for your GPU, for example: `hipcc --genco --offload-arch=gfx1100 vadd.hip -o vadd.hsaco`. The kernel’s descriptor symbol is `vadd.kd`.

**2. The host program** (`launch.c`)

```c
#include <hsa/hsa.h>
#include <hsa/hsa_ext_amd.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CHECK(x) do { hsa_status_t s_ = (x); if (s_ != HSA_STATUS_SUCCESS) { \
    const char *m; hsa_status_string(s_, &m);                                 \
    fprintf(stderr, "%s failed: %s\n", #x, m); exit(1); } } while (0)

static hsa_status_t find_gpu(hsa_agent_t a, void *data) {
    hsa_device_type_t t;
    hsa_agent_get_info(a, HSA_AGENT_INFO_DEVICE, &t);
    if (t != HSA_DEVICE_TYPE_GPU) return HSA_STATUS_SUCCESS;
    *(hsa_agent_t *)data = a;
    return HSA_STATUS_INFO_BREAK;
}

static hsa_status_t find_kernarg_region(hsa_region_t r, void *data) {
    hsa_region_segment_t seg;
    uint32_t flags;
    hsa_region_get_info(r, HSA_REGION_INFO_SEGMENT, &seg);
    if (seg != HSA_REGION_SEGMENT_GLOBAL) return HSA_STATUS_SUCCESS;
    hsa_region_get_info(r, HSA_REGION_INFO_GLOBAL_FLAGS, &flags);
    if (!(flags & HSA_REGION_GLOBAL_FLAG_KERNARG)) return HSA_STATUS_SUCCESS;
    *(hsa_region_t *)data = r;
    return HSA_STATUS_INFO_BREAK;
}

int main(void) {
    CHECK(hsa_init());

    /* Find the GPU agent and a kernarg memory region. */
    hsa_agent_t gpu = {0};
    hsa_iterate_agents(find_gpu, &gpu);
    hsa_region_t kregion = {0};
    hsa_agent_iterate_regions(gpu, find_kernarg_region, &kregion);

    /* Load the code object and look up the kernel. */
    hsa_profile_t profile;
    CHECK(hsa_agent_get_info(gpu, HSA_AGENT_INFO_PROFILE, &profile));
    int fd = open("vadd.hsaco", O_RDONLY);
    if (fd < 0) { perror("vadd.hsaco"); return 1; }
    hsa_code_object_reader_t reader;
    CHECK(hsa_code_object_reader_create_from_file(fd, &reader));
    hsa_executable_t exe;
    CHECK(hsa_executable_create_alt(profile, HSA_DEFAULT_FLOAT_ROUNDING_MODE_DEFAULT,
                                    NULL, &exe));
    CHECK(hsa_executable_load_agent_code_object(exe, gpu, reader, NULL, NULL));
    CHECK(hsa_executable_freeze(exe, NULL));

    hsa_executable_symbol_t sym;
    CHECK(hsa_executable_get_symbol_by_name(exe, "vadd.kd", &gpu, &sym));
    uint64_t kernel_object;
    uint32_t kernarg_size, group_size, private_size;
    CHECK(hsa_executable_symbol_get_info(sym,
          HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_OBJECT, &kernel_object));
    CHECK(hsa_executable_symbol_get_info(sym,
          HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_KERNARG_SEGMENT_SIZE, &kernarg_size));
    CHECK(hsa_executable_symbol_get_info(sym,
          HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_GROUP_SEGMENT_SIZE, &group_size));
    CHECK(hsa_executable_symbol_get_info(sym,
          HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_PRIVATE_SEGMENT_SIZE, &private_size));

    /* Create an AQL queue: 256 packet slots, multi-producer. */
    hsa_queue_t *queue;
    CHECK(hsa_queue_create(gpu, 256, HSA_QUEUE_TYPE_MULTI, NULL, NULL,
                           UINT32_MAX, UINT32_MAX, &queue));

    /* Data buffers. Kernarg memory is GPU-visible system memory, which is
       enough for a demo; real code uses hsa_amd_memory_pool_allocate. */
    const uint32_t n = 1u << 20;
    float *a, *b, *c;
    CHECK(hsa_memory_allocate(kregion, n * sizeof(float), (void **)&a));
    CHECK(hsa_memory_allocate(kregion, n * sizeof(float), (void **)&b));
    CHECK(hsa_memory_allocate(kregion, n * sizeof(float), (void **)&c));
    for (uint32_t i = 0; i < n; i++) { a[i] = (float)i; b[i] = 2.0f * i; c[i] = 0; }

    /* Kernel arguments: explicit ones first, hidden ones left zeroed. */
    struct { const float *a, *b; float *c; uint32_t n; } args = { a, b, c, n };
    if (kernarg_size < sizeof(args)) { fprintf(stderr, "kernarg too small\n"); return 1; }
    void *kernargs;
    CHECK(hsa_memory_allocate(kregion, kernarg_size, &kernargs));
    memset(kernargs, 0, kernarg_size);
    memcpy(kernargs, &args, sizeof(args));

    /* Completion signal starts at 1; the CP decrements it to 0. */
    hsa_signal_t done;
    CHECK(hsa_signal_create(1, 0, NULL, &done));

    /* Build the packet body. */
    hsa_kernel_dispatch_packet_t pkt;
    memset(&pkt, 0, sizeof(pkt));
    pkt.setup = 1 << HSA_KERNEL_DISPATCH_PACKET_SETUP_DIMENSIONS;  /* 1D grid */
    pkt.workgroup_size_x = 256; pkt.workgroup_size_y = 1; pkt.workgroup_size_z = 1;
    pkt.grid_size_x = n;        pkt.grid_size_y = 1;      pkt.grid_size_z = 1;
    pkt.private_segment_size = private_size;
    pkt.group_segment_size = group_size;
    pkt.kernel_object = kernel_object;
    pkt.kernarg_address = kernargs;
    pkt.completion_signal = done;
    pkt.header =
        (HSA_PACKET_TYPE_KERNEL_DISPATCH << HSA_PACKET_HEADER_TYPE) |
        (1 << HSA_PACKET_HEADER_BARRIER) |
        (HSA_FENCE_SCOPE_SYSTEM << HSA_PACKET_HEADER_SCACQUIRE_FENCE_SCOPE) |
        (HSA_FENCE_SCOPE_SYSTEM << HSA_PACKET_HEADER_SCRELEASE_FENCE_SCOPE);

    /* Submit: reserve, wait for space, body, publish header, doorbell. */
    uint64_t id = hsa_queue_add_write_index_scacq_screl(queue, 1);
    while (id - hsa_queue_load_read_index_scacquire(queue) >= queue->size)
        ;
    hsa_kernel_dispatch_packet_t *slot =
        (hsa_kernel_dispatch_packet_t *)queue->base_address + (id & (queue->size - 1));
    memcpy((uint8_t *)slot + 4, (uint8_t *)&pkt + 4, sizeof(pkt) - 4);
    __atomic_store_n((uint32_t *)slot, pkt.header | ((uint32_t)pkt.setup << 16),
                     __ATOMIC_RELEASE);
    hsa_signal_store_screlease(queue->doorbell_signal, id);

    /* Wait for completion. */
    while (hsa_signal_wait_scacquire(done, HSA_SIGNAL_CONDITION_LT, 1,
                                     UINT64_MAX, HSA_WAIT_STATE_BLOCKED) != 0)
        ;

    /* Check the result. */
    int errors = 0;
    for (uint32_t i = 0; i < n; i++)
        if (c[i] != 3.0f * i) errors++;
    printf("%s (%d errors)\n", errors ? "FAILED" : "PASSED", errors);

    hsa_signal_destroy(done);
    hsa_queue_destroy(queue);
    hsa_executable_destroy(exe);
    hsa_code_object_reader_destroy(reader);
    hsa_shut_down();
    return errors != 0;
}
```

Build and run: `gcc launch.c -I/opt/rocm/include -L/opt/rocm/lib -lhsa-runtime64 -o launch && ./launch`

**Things to try next**

- Submit 100 packets in a loop with one doorbell at the end, and time it against 100 separate doorbells.
- Remove the barrier bit and launch two independent kernels; then add a barrier-AND packet so a third waits for both.
- Print `hsa_queue_load_read_index_relaxed` right after ringing the doorbell and again after completion, to see the read index move.
- Read the packet back from inside a kernel using the dispatch pointer (`__builtin_amdgcn_dispatch_ptr()`) and write its grid size to an output buffer. (Avoid `printf` in this demo: device printf relies on the hidden arguments left zeroed here.)

## Supporting documentation and sources

**Specifications and headers**

| Document | What it covers |
| --- | --- |
| [HSA Platform System Architecture Specification 1.2](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-SysArch-1.2.pdf) (HSA Foundation, May 2018) | the AQL definition: user-mode queuing (section 2.8), packet format and processing (section 2.9), fences, barriers, errors |
| [HSA Runtime Programmer’s Reference Manual 1.2](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-Runtime-1.2.pdf) (HSA Foundation) | the C API: queues, signals, executables, memory regions |
| [`hsa.h` in ROCm rocm-systems](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h) (ROCr, pinned) | the exact packet structs, header bit offsets, queue and signal functions |
| [`hsa_ext_amd.h` in ROCm rocm-systems](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h) (ROCr, pinned) | AMD extensions: barrier-value packet, CU masks, queue priority, profiling |

**AMD implementation**

| Document | What it covers |
| --- | --- |
| [ROCm Code Object Format](https://rocmdoc.readthedocs.io/en/latest/ROCm_Compiler_SDK/ROCm-Codeobj-format.html) | AMD’s dispatch sequence, `amd_queue_t`, legacy `amd_kernel_code_t`, initial register state |
| [LLVM AMDGPU backend documentation](https://llvm.org/docs/AMDGPUUsage.html) | current kernel descriptor, kernarg and hidden arguments, initial kernel execution state, memory model per GPU generation |
| [`hsa_amd_barrier_value_packet_t` in `hsa_ext_amd.h`](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h#L201-L254) | the AMD vendor packet structures (the HIP doxygen “AQL” page that used to document them no longer exists) |
| [ROCr source in rocm-systems](https://github.com/ROCm/rocm-systems/tree/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime) | the real runtime: queue creation (`amd_aql_queue.cpp`), signals, packet submission. The old `ROCm/ROCR-Runtime` repository is deprecated and points here |
| Linux kernel `drivers/gpu/drm/amd/amdkfd` | queue registration, MQDs, doorbells, hardware scheduler |

**Simulators that model an AQL packet processor**

| Project | Why look |
| --- | --- |
| [gem5 HSA packet processor](https://gem5.googlesource.com/public/gem5/+/master/src/dev/hsa/hsa_packet_processor.hh) | a readable C++ model of the CP side: ring buffer, read and dispatch indexes, barrier-bit blocking |
| [MGPUSim](https://github.com/sarchlab/mgpusim) | AMD GPU simulator in Go. v5 defaults to MI300X (CDNA3), and its CDNA platforms model the AQL ring, the doorbell and the CP's packet fetch; compare them with the real AQL flow ([Module 1](modules/01-host-interface/README.md) of this repo does) |

Sources opened for this guide on 2026-12-28: the HSA System Architecture Specification 1.2, `hsa.h` and `hsa_ext_amd.h` from ROCR-Runtime, the ROCm Code Object Format page, the ROCm HIP AQL API pages, and gem5’s HSA packet processor header. Links checked again and updated the same day: the specification PDFs now point to hsafoundation.com, the ROCm headers and runtime to the pinned `ROCm/rocm-systems` monorepo, and the removed HIP AQL page to the vendor packet structs in `hsa_ext_amd.h`.
