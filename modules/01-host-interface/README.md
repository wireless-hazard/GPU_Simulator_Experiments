# Module 1: host interface, queues and doorbells

> The host never "calls" the GPU. It writes command packets into a ring buffer
> in memory and writes to a doorbell register to say new work is there.

This module follows a kernel launch from the host's API call to the moment the
GPU's command processor (CP) holds the 64-byte packet that describes the
kernel. Everything after that (decoding, dispatch, work-groups) is Module 2
and later.

Each example has two versions:

- **`sim/`** is Go code running on **MGPUSim**. It works on any machine, and
  you can watch every message and change the hardware.
- **`hw/`** is C code that does the same steps on a **real AMD GPU** through
  the HSA runtime. It builds here against ROCm 10.2.0. Running it needs an AMD
  GPU (`/dev/kfd`); without one it exits with status 2. The C version of
  example 01 is the exception: it runs anywhere.

**Done when** (from the study plan):

- [ ] You can draw the 64-byte dispatch packet from memory: every field, offset and header bit.
- [ ] You can explain how the GPU finds out a new packet exists: write index, slot, header store, doorbell.
- [ ] You can list what MGPUSim simplifies compared with real hardware ([§5](#5-what-mgpusim-simplifies)).

> **Target: MI300X (gfx942), not gfx803.** The study plan was written for the
> GCN3 R9 Nano, but in MGPUSim v5 the AQL ring, doorbell and CP packet fetch
> are modeled only on the CDNA platforms (MI300X, MI355X), and R9 Nano is
> deprecated upstream. MI300X is a gfx9-family chip. On the Linux side, the
> files to read are therefore the `*_v9` ones (`kfd_mqd_manager_v9.c`,
> `v9_structs.h`), not `*_vi`.

## Contents

1. [Concepts](#1-concepts)
2. [The examples](#2-the-examples)
3. [Real hardware: the launch path in the source code](#3-real-hardware-the-launch-path-in-the-source-code)
4. [MGPUSim: the same launch in the simulator](#4-mgpusim-the-same-launch-in-the-simulator)
5. [What MGPUSim simplifies](#5-what-mgpusim-simplifies)
6. [Exercises](#6-exercises)
7. [Sources](#7-sources)

```sh
cd modules/01-host-interface
source ../../env.sh
make sim          # build the Go examples into bin/
make hw           # build the C examples and kernels/empty.hsaco (needs ROCm 10.2.0)
make check        # Go and C example 01 must print identical bytes
make run          # run every simulator example once
```

---

## 1. Concepts

### 1.1 User-mode queues

A **user-mode queue** is memory that both the application and the GPU can
see. It has three parts:

- a **ring buffer** of 64-byte packet slots,
- two 64-bit counters, the **write index** and the **read index**,
- a **doorbell**.

The kernel driver creates the queue once (one `ioctl`) and maps the ring and a
doorbell page into the process. After that, launching a kernel is **only
memory stores**, with no system call. This is the same pattern as the
descriptor rings in NICs and NVMe.

The HSA queue structure (SysArch 1.2, Table 2–1; `hsa_queue_t` in `hsa.h`):

| bits | field | meaning |
| --- | --- | --- |
| 31:0 | `type` | multiple or single producer |
| 63:32 | `features` | kernel dispatch, agent dispatch |
| 127:64 | `base_address` | virtual address of the ring |
| 191:128 | `doorbell_signal` | the signal to ring with the newest write index |
| 223:192 | `size` | number of packets, a power of two |
| 319:256 | `id` | unique queue ID |

```text
                 base_address
                 v
   ring:  [ slot 0 ][ slot 1 ][ slot 2 ][ slot 3 ] ... [ slot size-1 ]   each slot = 64 B
              ^                   ^
              read_index % size   write_index % size
              (next packet the    (next free slot the
               CP will consume)    producer will fill)

   producer (host)                                  consumer (CP)
   1. id = write_index++   (atomic)
   2. wait while id - read_index >= size            <- ring full: back-pressure
   3. write slot[id % size], header = INVALID
   4. store header (release)  -> packet is valid
   5. doorbell = id  (MMIO store)  ------------->   wakes up, fetches slot[read_index % size],
                                                    checks header, launches, read_index++
   7. wait on completion_signal  <--------------    6. kernel done: decrement completion_signal
```

What the spec says about the indexes (SysArch 1.2, §2.8):

> **write_index** — A 64-bit unsigned integer, initialized to 0 at queue
> creation time, which specifies the packet ID of the next AQL packet slot to
> be allocated… The next AQL packet is allocated at virtual address
> `base_address + ((write_index % size) * AQL packet size)`.
>
> **read_index** — … specifies the packet ID of the next AQL packet to be
> consumed by the compute unit hardware.

### 1.2 The kernel dispatch packet (64 bytes)

SysArch 1.2, Table 2–7. The C version is `hsa_kernel_dispatch_packet_t` in
`hsa.h`, and MGPUSim's is `kernels.HsaKernelDispatchPacket`. They are
**byte-for-byte identical**, which `make check` proves by diffing the output
of the two programs in example 01.

| offset | size | bits | field | what it is |
| ---: | ---: | --- | --- | --- |
| 0 | 2 | 15:0 | `header` | packet type, barrier, fences (below) |
| 2 | 2 | 31:16 | `setup` | bits 1:0 = number of grid dimensions (1–3) |
| 4 | 2 | 47:32 | `workgroup_size_x` | work-items per work-group, x |
| 6 | 2 | 63:48 | `workgroup_size_y` | |
| 8 | 2 | 79:64 | `workgroup_size_z` | |
| 10 | 2 | 95:80 | `reserved0` | must be 0 |
| 12 | 4 | 127:96 | `grid_size_x` | work-items in the grid (not work-groups), x |
| 16 | 4 | 159:128 | `grid_size_y` | |
| 20 | 4 | 191:160 | `grid_size_z` | |
| 24 | 4 | 223:192 | `private_segment_size` | scratch bytes per work-item |
| 28 | 4 | 255:224 | `group_segment_size` | LDS bytes per work-group |
| 32 | 8 | 319:256 | `kernel_object` | address of the 64-byte **kernel descriptor** (`<name>.kd` in the ELF) |
| 40 | 8 | 383:320 | `kernarg_address` | address of the kernel arguments (16-byte aligned) |
| 48 | 8 | 447:384 | `reserved2` | must be 0 |
| 56 | 8 | 511:448 | `completion_signal` | signal the CP decrements when the kernel finishes |

The header (SysArch 1.2, Table 2–4; `hsa_packet_header_t`):

| bits | field | values |
| --- | --- | --- |
| 7:0 | type | 0 vendor, **1 INVALID**, **2 KERNEL_DISPATCH**, 3 barrier-AND, 4 agent dispatch, 5 barrier-OR |
| 8 | barrier | 1 = do not start until every earlier packet on this queue is complete |
| 10:9 | acquire fence scope | 0 none, 1 agent, 2 system: caches to invalidate before the kernel starts |
| 12:11 | release fence scope | 0 none, 1 agent, 2 system: caches to write back before completion is signaled |
| 15:13 | reserved | 0 |

The typical HIP launch header is `0x0b02`: type 2, barrier 1, acquire agent,
release agent. Example 01 decodes it bit by bit.

### 1.3 The doorbell

The doorbell is how the consumer learns that new packets exist. On AMD
hardware it is a 64-bit **MMIO register** in a doorbell page that `amdkfd`
maps into the process when the queue is created. Ringing it is a plain store
(`*(hardware_doorbell_ptr) = index` in ROCr). The CP then fetches packets up
to that index. The spec's rules (SysArch 1.2, §2.8.3):

> - An agent notifies the packet processor by signaling the queue doorbell
>   with a packet ID equal to the packet ID of the packet or to a subsequent
>   packet ID.
> - Multiple AQL packets may be notified … by one queue doorbell signal
>   operation. The packet ID for the last packet notified should be used.
> - When the queue doorbell is signaled, the submitting agent is required to
>   ensure that any AQL packets referenced by the doorbell value are already
>   globally visible.
> - For queues with a type restricting them to single producer mechanics, the
>   value signaled on the doorbell must be monotonically increasing.

That is why the header is written **last** with a release store. Until then,
the slot holds an INVALID packet that the CP will not process, even if it
reads it early.

### 1.4 Completion

When all work-groups are done and the release fence has been carried out, the
CP decrements the packet's `completion_signal`. The host waits on that signal
(`hsa_signal_wait_scacquire`). The CP also advances the read index, which
frees the slot for the producer's next lap around the ring.

---

## 2. The examples

All four examples launch an **empty kernel**. It does nothing, so every
nanosecond measured is the launch path. The simulator uses MGPUSim's own copy
(`mgpusim/amd/benchmarks/microbench/emptykernel`). The C programs build
[`kernels/empty.cpp`](kernels/empty.cpp) into `kernels/empty.hsaco`.

| # | Concept | Simulator (`sim/`) | Real hardware (`hw/`) | Guide |
| --- | --- | --- | --- | --- |
| 01 | the 64-byte packet | build/decode a packet with MGPUSim's struct | the same with `hsa_kernel_dispatch_packet_t` (runs anywhere) | [concepts and sources](examples/01_packet_anatomy/README.md) |
| 02 | ring slot, doorbell, user-mode submission | sniff every message of the launch path | create a queue, write slots, ring the doorbell yourself | [concepts and sources](examples/02_doorbell_sniffer/README.md) |
| 03 | ring capacity, back-pressure, read-ahead, ring location | sweep slots / prefetch / HBM vs host | sweep queue sizes; `HSA_ALLOCATE_QUEUE_DEV_MEM` | [concepts and sources](examples/03_ring_sweep/README.md) |
| 04 | the timeline, with another tool | `-trace-vis` + SQL + Daisen | ROCr dispatch timestamps; `rocprofv3` | [concepts and sources](examples/04_launch_timeline/README.md) |

### 01 Packet anatomy

Concepts, code map and sources: [examples/01_packet_anatomy/README.md](examples/01_packet_anatomy/README.md).

```sh
bin/packet_anatomy_sim                                           # = go run ./examples/01_packet_anatomy/sim
bin/packet_anatomy_sim -grid 1024,768,1 -wg 16,16,1 -lds 4096     # 2-D: setup becomes 2
bin/packet_anatomy_sim -acquire system -release none -barrier=false
bin/packet_anatomy_sim -decode <128 hex digits>                  # e.g. a packet printed by example 02
bin/packet_anatomy_hw  ...same flags...                          # C, from hsa.h; identical output
```

```text
offset  size  bits     field                 value
------  ----  -------  --------------------  ------------------
     0     2  15:0     header                0x0b02
     2     2  31:16    setup                 0x0001
     4     2  47:32    workgroup_size_x      64
...
    56     8  511:448  completion_signal     0x0000000000000001

header 0x0b02
  type     bits 7:0    = 2 (KERNEL_DISPATCH)
  barrier  bit  8      = 1
  acquire  bits 10:9   = 1 (AGENT)
  release  bits 12:11  = 1 (AGENT)
...
raw bytes
  00: 02 0b 01 00 40 00 01 00 01 00 00 00 00 01 00 00
```

The Go version builds the packet with `kernels.OrderedDispatchHeader` and the
same `setup` rule as MGPUSim's runtime. Its field table is checked against the
Go struct with `reflect` at start-up, and the C version checks it with
`_Static_assert(offsetof(...))`. If the two layouts ever disagreed, the
programs would not start or would not compile.

### 02 Doorbell sniffer

Concepts, code map and sources: [examples/02_doorbell_sniffer/README.md](examples/02_doorbell_sniffer/README.md).

```sh
bin/doorbell_sniffer_sim                         # 3 launches on the default ring (64 slots in HBM)
bin/doorbell_sniffer_sim -n 5 -slots 2 -prefetch 1   # watch the ring wrap
bin/doorbell_sniffer_sim -host                   # ring in host memory, fetched over PCIe
bin/doorbell_sniffer_sim -direct                 # no ring: the packet travels inside the message
```

The program attaches hooks to three simulator ports and to the runtime, much
like a logic analyzer on the bus:

```text
message log (simulated ns)
       0.000  Runtime                              hook  BeforeKernelLaunch  host enqueues launch #1 (grid [1024 1 1], wg [256 1 1])
   12880.000  Driver.GPU                           send  LaunchKernelReq  DOORBELL write_index=1 slot_pa=0x101200000 queue=1 (8 B on the wire)
   13181.000  GPU[1].CommandProcessor.ToDriver     recv  LaunchKernelReq  DOORBELL write_index=1 slot_pa=0x101200000 queue=1 (8 B on the wire)
   13181.035  GPU[1].CommandProcessor.ToQueue[0]   send  ReadReq          fetch 64 B from ring slot 0x101200000
   13278.615  GPU[1].CommandProcessor.ToQueue[0]   recv  DataReadyRsp     64 B of packet data
   15312.325  GPU[1].CommandProcessor.ToDriver     send  LaunchKernelRsp  kernel complete
   15613.000  Driver.GPU                           recv  LaunchKernelRsp  kernel complete
   15614.000  Runtime                              hook  KernelCompleted     launch #1
```

Then it prints a per-launch summary, decodes the fetched packet with the code
from example 01, and checks these rules:

```text
  [PASS] doorbell values are consecutive write indexes 1..5
  [PASS] slot address = ring base 0x101200000 + ((index-1) mod 2) * 64
  [PASS] after 2 launches the ring wraps: index 3 reuses the slot of index 1
  [PASS] the CP fetched exactly 64 bytes from the ring for every doorbell
  [PASS] fetched packets are KERNEL_DISPATCH with grid 1024, work-group 256
  [PASS] completion_signal equals the write index (MGPUSim's stand-in for a signal object)
```

Measured on the default MI300X model:

| ring | doorbell → CP | CP → fetch issued | 64 B fetch | packet → kernel done | doorbell → host sees done |
| --- | ---: | ---: | ---: | ---: | ---: |
| HBM (default) | 301 ns | 0.04 ns | **98 ns** | 2034 ns | 2733 ns |
| host memory (`-host`) | 301 ns | 0.6 ns | **702 ns** | 2035 ns | 3340 ns |
| direct (`-direct`) | 301 ns | – | – | 2036 ns | 2638 ns |

**The C version, `bin/doorbell_hw`, on a real GPU.** It prints the
`hsa_queue_t` your process got (`base_address`, `size`, `doorbell_signal`,
`id`) and the MMIO doorbell address (`HSA_AMD_QUEUE_INFO_DOORBELL_ID`). For
each launch it prints the write index, the slot address, the 64 bytes as
written (paste them into example 01's `-decode`) and the read index after
completion. The five publish steps live in `lab_publish()` in
[`hw/common/hsa_lab.c`](hw/common/hsa_lab.c), one commented block per step.

### 03 Ring sweep

Concepts, code map and sources: [examples/03_ring_sweep/README.md](examples/03_ring_sweep/README.md).

```sh
bin/ring_sweep_sim                               # 64 back-to-back launches, ~25 s
bin/ring_sweep_sim -n 128 -slots 1,4,16 -prefetch 1,2,4
```

The program launches 64 empty kernels without waiting between them and varies
the ring:

```text
                            total   ns/launch  ns between  ns between   speedup
ring     slots  prefetch     us                doorbells   completions  vs direct
HBM          1         1   269.46     4210.2      4031.7       4029.3      0.98x
HBM          2         1   158.68     2479.4      2273.3       2271.0      1.66x
HBM          4         1   136.31     2129.8      1898.1       1915.8      1.93x
HBM         64         4   136.31     2129.8      1898.1       1915.8      1.93x
host         1         1   218.56     3415.1      3228.9       3226.5      1.21x
host         2         1   136.00     2124.9      1909.2       1915.8      1.94x
host        64         4   136.00     2124.9         1.0       1915.8      1.94x
direct       -         -   263.65     4119.5      3933.3       3930.8      1.00x
```

How to read the table:

- **One slot serializes everything.** The host can't publish packet *n+1*
  until packet *n* has completed and freed the slot (`driver.blocked()`). The
  producer and consumer then take turns, which is no better than direct
  submission.
- **Two or more slots let them overlap.** The time per launch drops to the
  larger of the two rates. Here that is the GPU's ~1.9 µs per kernel. With the
  barrier bit set, each kernel waits for the previous one's release fence.
- **The ring's location moves the cost around.** With the ring in HBM, the
  host must *upload* each packet into device memory before ringing the
  doorbell, so doorbells come about 1.9 µs apart. With the ring in host
  memory, a packet is a plain CPU store: the 64-slot host ring rings
  64 doorbells 1 ns apart. In example 02 the CP then fetches 4 packets at once,
  which is the prefetch window. Each fetch is slower (702 ns instead of 98 ns
  over PCIe), but both versions end up limited by the GPU at the same
  ~1.9 µs.
- **Prefetch makes no difference here.** A fetch of at most 0.7 µs hides
  inside each 1.9 µs kernel. Exercise 3 asks you to find a case where it
  does matter.

**The C version, `bin/ring_sweep_hw`, on a real GPU.** It runs the same loop
over real queue sizes, which must be powers of two of at least
`HSA_AGENT_INFO_QUEUE_MIN_SIZE`. The producer's wait
(`id - read_index >= size`) is written out in `lab_publish()`. The real GPU
does not let you change the prefetch depth. The ring location you control
with an environment variable that ROCr reads:

```sh
bin/ring_sweep_hw                                # ROCr default: ring in host memory (GTT)
HSA_ALLOCATE_QUEUE_DEV_MEM=1 bin/ring_sweep_hw   # ring in device memory (needs large-BAR PCIe)
```

> ROCr's **default is a host-memory ring**, the opposite of MGPUSim's default
> (`aqlHost=false`). See `AllocRegisteredRingBuffer` and the
> `HSA_ALLOCATE_QUEUE_DEV_MEM` flag in [§3](#3-real-hardware-the-launch-path-in-the-source-code).

### 04 Launch timeline

Concepts, code map and sources: [examples/04_launch_timeline/README.md](examples/04_launch_timeline/README.md).

```sh
examples/04_launch_timeline/sim/run.sh            # record with -trace-vis, query with SQL
examples/04_launch_timeline/sim/run.sh 5 --daisen # 5 launches, then open Daisen at localhost:3001
```

This example uses a different tool for an independent check of example 02.
It runs `mgpusim/amd/samples/empty_kernel` with `-trace-vis`, and then
[`timeline.sql`](examples/04_launch_timeline/sim/timeline.sql) reads the
recorded `akita$trace` table:

```text
start_ns      dur_ns     step                         location
   12880.000      1.000  1 doorbell sent by driver    Driver.GPU.outgoing
   13181.000      0.035  2 doorbell at CP             GPU[1].CommandProcessor.ToDriver.incoming
   13181.035      0.000  3 CP reads 64 B ring slot    GPU[1].CommandProcessor.ToQueue[0].outgoing
   13278.615      0.595  4 packet bytes arrive        GPU[1].CommandProcessor.ToQueue[0].incoming
   14431.725    880.600  5 CP processes the dispatch  GPU[1].CommandProcessor.req_in
   14451.360      0.000  6 CP -> XCD partition        GPU[1].CommandProcessor.XCDDispatch[6].outgoing
   ...                                                (one row per XCD: XCDDispatch[7], [0], [1])
   14451.955      0.000  7 work-group -> CU           GPU[1].XCD[6].HWS.ToCUs.outgoing
   ...
   15312.325      0.675  8 CP signals completion      GPU[1].CommandProcessor.ToDriver.outgoing
   15613.000      1.000  9 driver sees completion     Driver.GPU.incoming

launch  doorbell_to_cp_ns  cp_to_fetch_ns  fetch_ns  dispatch_to_done_ns  doorbell_to_host_done_ns
1       301.000            0.035           97.580    2033.710             2733.000
```

The per-launch numbers match example 02 to the picosecond. Steps 5–7 (the CP
splitting the grid across the XCDs and each XCD's scheduler placing
work-groups on CUs) are where Module 2 picks up.

**The C version, `bin/timeline_hw`, on a real GPU.** It turns on CP
timestamps for the queue (`hsa_amd_profiling_set_profiler_enabled`) and, for
each launch, prints:

- the host-side time from reserve to header store, and from header store to doorbell;
- **doorbell → GPU dispatch start**, the real cost of the path in examples 02 and 04;
- the kernel's duration;
- the time from GPU end until the host sees the signal.

Host and GPU times share the HSA system clock. For a complete trace on real
hardware use `rocprofv3 --kernel-trace --hsa-trace -- bin/timeline_hw`, the
counterpart of `-trace-vis`.

---

## 3. Real hardware: the launch path in the source code

Line links are pinned: ROCm sources at `rocm-systems@edd3abd5` (the monorepo
that now holds ROCr, libhsakmt and HIP's CLR) and Linux at tag **v7.3**.

```text
 hipLaunchKernel(...)                                   HIP (CLR)                user space
  └ VirtualGPU::submitKernelInternal    fill dispatchPacket fields
     └ dispatchAqlPacket                reserve index, copy body, store header
        └ ringQueueDoorbell             doorbell := index
           └ AqlQueue::StoreRelaxed     *(hardware_doorbell_ptr) = index       ROCr: MMIO store
 ─────────────────────── no system call per launch ───────────────────────────────────────
 once, at queue creation:
 hsa_queue_create → AqlQueue::AqlQueue  allocate ring (host GTT or device memory)
  └ driver().CreateQueue(HSA_QUEUE_COMPUTE_AQL)
     └ hsaKmtCreateQueueV2Ctx           ioctl(AMDKFD_IOC_CREATE_QUEUE)       libhsakmt
        │                               mmap the doorbell page (map_doorbell)
        └ kfd_ioctl_create_queue        copy ring address/size/wptr from user  Linux amdkfd
           └ create_queue_cpsch/_nocpsch                                        kernel space
              └ init_mqd / update_mqd   write the MQD: ring base, doorbell offset,
                                        AQL mode → the CP's HQD registers (Module 2)
```

| Step | Where (pinned link) |
| --- | --- |
| HIP fills the packet | [`rocvirtual.cpp` `VirtualGPU::submitKernelInternal` L6181](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L6181), `dispatchPacket.header = kInvalidAql` [L6472](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L6472) … `kernarg_address` [L6564](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L6564) |
| HIP writes the slot and header | [`VirtualGPU::dispatchAqlPacket` L2728](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L2728) |
| HIP rings the doorbell | [`VirtualGPU::ringQueueDoorbell` L2452](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L2452) |
| The doorbell MMIO store | [`amd_aql_queue.cpp` `AqlQueue::StoreRelaxed` L519–526](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L519-L526): `*(signal_.hardware_doorbell_ptr) = uint64_t(value);` |
| Queue creation in ROCr | [`AqlQueue::AqlQueue` L84](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L84), `CreateQueue(HSA_QUEUE_COMPUTE_AQL…)` and doorbell pointer [L280–294](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L280-L294) |
| Where the ring lives | [`AqlQueue::AllocRegisteredRingBuffer` L631](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/runtime/amd_aql_queue.cpp#L631) (device memory: uncached and executable; else host GTT); switch [`HSA_ALLOCATE_QUEUE_DEV_MEM` in `flag.h` L331](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/core/util/flag.h#L331) |
| The ioctl and doorbell mapping | [`queues.c` `hsaKmtCreateQueueV2Ctx` L706](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L706), `AMDKFD_IOC_CREATE_QUEUE` [L819](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L819), `map_doorbell` [L323](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L323) / [L855](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/libhsakmt/src/queues.c#L855) |
| The C structs | [`hsa.h` `hsa_queue_t` L2348](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2348), [`hsa_queue_add_write_index_screlease` L2804](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2804), [`hsa_kernel_dispatch_packet_t` L2999](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2999) |
| ioctl ABI | [`include/uapi/linux/kfd_ioctl.h` `KFD_IOC_QUEUE_TYPE_COMPUTE_AQL` L64](https://github.com/torvalds/linux/blob/v7.3/include/uapi/linux/kfd_ioctl.h#L64), [`struct kfd_ioctl_create_queue_args` L73](https://github.com/torvalds/linux/blob/v7.3/include/uapi/linux/kfd_ioctl.h#L73) |
| Kernel: the ioctl handler | [`kfd_chardev.c` `kfd_ioctl_create_queue` L381](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_chardev.c#L381), [`set_queue_properties_from_user` L252](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_chardev.c#L252) |
| Kernel: queue manager | [`kfd_device_queue_manager.c` `create_queue_cpsch` L2243](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_device_queue_manager.c#L2243) (firmware scheduler) / [`create_queue_nocpsch` L756](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_device_queue_manager.c#L756) |
| Kernel: the MQD for gfx9 | [`kfd_mqd_manager_v9.c` `init_mqd` L170](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L170) (`cp_hqd_aql_control` [L214](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L214)), [`update_mqd` L257](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L257) (ring base `cp_hqd_pq_base_lo` [L269](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L269), `cp_hqd_pq_doorbell_control` [L277](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_mqd_manager_v9.c#L277)); [`v9_structs.h` `struct v9_mqd` L159](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/include/v9_structs.h#L159) |
| Kernel: doorbell pages | [`kfd_doorbell.c` `kfd_doorbell_mmap` L106](https://github.com/torvalds/linux/blob/v7.3/drivers/gpu/drm/amd/amdkfd/kfd_doorbell.c#L106) |

Read in this order: the `hsa.h` structs, then `StoreRelaxed` (the whole
"launch" is that one store), then `dispatchAqlPacket`, then queue creation down
to `update_mqd`. The MQD fields hold the queue's state for the CP: ring
address, size, read and write pointers, doorbell offset. Module 2 covers how
the CP loads them into its hardware queue descriptor (HQD).

---

## 4. MGPUSim: the same launch in the simulator

Links point to the pinned submodule commit
[`sarchlab/mgpusim@dbe4b3dd`](https://github.com/sarchlab/mgpusim/tree/dbe4b3ddfebadebcc9172969b274478220d1b398).
Locally the same files are under `../../mgpusim/`.

| Step | Real hardware | MGPUSim |
| --- | --- | --- |
| Queue and ring | `hsa_queue_create`, then ROCr and KFD | ring allocated lazily on first use: [`runtime/aql.go` `allocateRing` L21](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L21). Size and location come from [`timingconfig.WithAQLQueue` L145](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/builder.go#L145) (default 64 slots, prefetch 4, [L72](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/builder.go#L72)) |
| Reserve write index | `hsa_queue_add_write_index_screlease` | `queue.NextPacket++` in [`runtime/kernel.go` `prepareDispatch` L87/L96](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L87-L96) (one-based) |
| Fill the packet | `submitKernelInternal` | [`KernelLaunch.packet` L138](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L138), header from [`OrderedDispatchHeader` L47](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/kernels/hsakerneldispatchpacket.go#L47); struct at [L10](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/kernels/hsakerneldispatchpacket.go#L10) |
| Slot address | `base + (id % size)*64` | [`ringSlot` L13–18](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L13-L18): `Ring + ((index-1) % AQLSlots) * 64` |
| Write the slot | CPU stores | HBM ring: a timed upload, `stageUpload` in [`stageDispatchPacket` L161/L176](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L161-L176). Host ring: a CPU store, `WriteHost` in [`PublishPacket` L51](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/aql.go#L51) |
| Completion signal | a signal object in memory | `CompletionSignal = AQLIndex` [L173](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L173) |
| Ring full: wait | `id - read_index >= size` | [`driver.go` `blocked` L63](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L63): `launches >= AQLSlots` [L84](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L84) |
| Doorbell | MMIO store of the index | [`driver.go` `launch` L149](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L149): `PacketPA`, `Doorbell = AQLIndex`, `Packet` emptied [L184–186](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L184-L186), an 8-byte message ([`requestTrafficBytes` L139](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/driver/driver.go#L139)); fields in [`LaunchKernelReq` L20–23](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/protocol/driverprotocol.go#L20-L23) |
| CP receives the doorbell | CP firmware polls/wakes | [`timing/cp/aql.go` `doorbell` L26](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L26), [`publish` L47](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L47) (panics if the index is out of order) |
| CP fetches the packet | 64-byte read of the slot | [`fetchPacket` L99](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L99) (`ReadReq` of 64 B [L112](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L112), up to `AQLPrefetch` ahead) |
| CP decodes and checks | header must be valid | [`receivePacket` L123](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L123), "stale or invalid AQL slot" [L142](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L142) |
| Dispatch in order | barrier bit | [`stepQueues` L55](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L55): the next packet waits while its queue is running |
| Ring wiring | ring in host GTT or VRAM | `ToQueue[0]` to PCIe ([`cdna/builder.go` L530](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/cdna/builder.go#L530)) or to HBM ([L706](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/runner/timingconfig/cdna/builder.go#L706)) |

The examples' own helpers are in [`internal/lab/`](internal/lab):

- `platform.go` builds an MI300X with the queue you choose.
- `sniffer.go` attaches Akita port hooks (`messaging.HookPosPortMsgSend/Recvd`) and runtime hooks.
- `packet.go` holds the shared encoder and printer.

Later modules can reuse them.

---

## 5. What MGPUSim simplifies

| Real hardware | MGPUSim v5 |
| --- | --- |
| Launch is user-space stores only: no system call, no driver | Every launch passes through the simulated **driver** component, which publishes the packet and sends the doorbell. The cost of the host side is modeled there. |
| The doorbell is a 64-bit store to an MMIO page mapped by `amdkfd` | The doorbell is an **8-byte message** (`LaunchKernelReq` with `Doorbell` and `PacketPA`) from the driver to the CP. It carries the slot's physical address, so the CP does no address translation for the ring. |
| `completion_signal` is a handle to a signal object in memory, which the CP decrements atomically, optionally with an interrupt | It holds the **write index**. Completion is a `LaunchKernelRsp` message back to the driver. |
| The CP advances a **read index** the host can load | There is no read index. The driver frees a ring credit when it receives the completion (`blocked()` counts launches in flight). |
| Indexes start at 0, slot = `index % size` | Indexes start at **1**, slot = `(index-1) % size` |
| Size must be a power of two of at least `QUEUE_MIN_SIZE` | Any size from 1 up. A one-slot ring is allowed, which is handy for experiments. |
| Queue creation writes an MQD; the CP loads it into HQD registers; firmware (MES/HWS) maps queues to hardware slots | No MQD, HQD or PM4. Queue-to-ACE mapping is modeled separately in each XCD's HWS ([`docs/cdna-hws.md`](../../mgpusim/docs/cdna-hws.md)); see Module 2. |
| The ring defaults to **host** memory (ROCr) | The ring defaults to **device** HBM (`aqlHost=false`). |
| Prefetch depth is fixed by hardware or firmware | `AQLPrefetch` is a parameter (default 4). |
| Internal blits use the same queues | Internal copy kernels and host copies use **direct submission**: the packet travels inside the message, with no ring or doorbell. |

---

## 6. Exercises

Write each one up in [`LAB_NOTEBOOK.md`](LAB_NOTEBOOK.md): the question, what
you changed, the numbers, and your explanation.

1. **Draw the packet.** Without looking, write the 15 fields with their offsets
   on paper. Then run `bin/packet_anatomy_sim -grid 64,64,4 -wg 8,8,4 -lds 2048`
   and check your answer, including the `setup` value.
2. **Decode a capture.** Take the `hex` line from `bin/doorbell_sniffer_sim`
   and decode it with both `bin/packet_anatomy_sim -decode` and
   `bin/packet_anatomy_hw -decode`. Why is `kernarg_address` 0? Hint: run
   `llvm-readelf --notes kernels/empty.hsaco` and find `.kernarg_segment_size`.
3. **When does prefetch matter?** In example 03, prefetch 1 and 4 tie. Use
   `-blocks`, `-n` and `-host` to find a configuration where read-ahead
   changes the total time, or argue why none exists while every packet has the
   barrier bit set. What would change if packets did not set the barrier bit?
4. **Where does the 301 ns go?** Every doorbell takes 301 ns to reach the CP.
   Find which connection and latency produce it (start from the
   `rootComplexLatency` and `switchLatency` defaults in
   `mgpusim/amd/samples/runner/timingconfig/builder.go`). Then change one and
   run example 02 again.
5. **Break the protocol.** In a scratch copy of `mgpusim/amd/timing/cp/aql.go`,
   remove the `index != q.Published+1` check and make the driver skip an
   index. What would real hardware do with a non-monotonic doorbell on a
   single-producer queue (SysArch §2.8.3)?
6. **Real hardware (if you get access to an AMD GPU).** Run `bin/doorbell_hw`,
   `bin/ring_sweep_hw` (with and without `HSA_ALLOCATE_QUEUE_DEV_MEM=1`) and
   `bin/timeline_hw`. Compare doorbell → dispatch start with the simulator's
   doorbell → fetch → dispatch.

---

## 7. Sources

**Specifications**

- HSA Foundation, *HSA Platform System Architecture Specification 1.2*,
  [PDF](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-SysArch-1.2.pdf):
  §2.8 User mode queuing (Table 2–1, §2.8.3 Queue mechanics), §2.9 AQL
  (Table 2–4 packet header, Table 2–7 kernel dispatch packet).
- HSA Foundation, *HSA Runtime Programmer's Reference Manual 1.2*,
  [PDF](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-Runtime-1.2.pdf):
  §1.2.2 Queues and AQL packets, §1.2.3 Signals and packet launch, §2.5 Queues,
  §2.6 AQL (§2.6.1 Kernel dispatch packet). The standards index is at
  [hsafoundation.com/standards](https://hsafoundation.com/standards/).
- LLVM, *User Guide for AMDGPU Backend*: [HSA AQL queue](https://llvm.org/docs/AMDGPUUsage.html#hsa-aql-queue),
  [HSA signals](https://llvm.org/docs/AMDGPUUsage.html#hsa-signals),
  [kernel dispatch](https://llvm.org/docs/AMDGPUUsage.html#kernel-dispatch),
  [kernel descriptor](https://llvm.org/docs/AMDGPUUsage.html#kernel-descriptor).
- Linux kernel documentation, [AMDGPU user mode queues](https://docs.kernel.org/gpu/amdgpu/userq.html).
  This describes the newer `amdgpu` user-queue interface (doorbell page, MQD
  supplied by the application). KFD's `AMDKFD_IOC_CREATE_QUEUE`, used by ROCm,
  is a separate path.

**Source code** (pinned in [§3](#3-real-hardware-the-launch-path-in-the-source-code))

- [ROCm/rocm-systems](https://github.com/ROCm/rocm-systems): ROCr
  (`projects/rocr-runtime`), libhsakmt and HIP's CLR (`projects/clr`). The old
  `ROCm/ROCR-Runtime` repository is deprecated and points here.
- [torvalds/linux](https://github.com/torvalds/linux/tree/v7.3/drivers/gpu/drm/amd/amdkfd)
  `drivers/gpu/drm/amd/amdkfd`.
- [sarchlab/mgpusim](https://github.com/sarchlab/mgpusim) and
  [sarchlab/akita](https://github.com/sarchlab/akita) (ports, hooks, tracing).

**Local copies**

- The ROCm 10.2.0 headers: `$ROCM_PATH/include/hsa/hsa.h` and `hsa_ext_amd.h`.
- MGPUSim's MI300X notes: `../../mgpusim/docs/cdna-hws.md` (queues and ACEs).
