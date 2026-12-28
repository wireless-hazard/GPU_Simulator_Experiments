# Example 01: anatomy of the 64-byte kernel dispatch packet

**Goal:** be able to draw the AQL kernel dispatch packet from memory: every
field, its offset, and every bit of its header. This covers the first
"Done when" item of [Module 1](../../README.md).

This example launches nothing. It builds one packet from command-line flags
and prints it field by field, or decodes 64 bytes you paste in. The two
versions build the packet from different definitions of the same layout:

- [`sim/main.go`](sim/main.go) uses MGPUSim's `kernels.HsaKernelDispatchPacket`;
- [`hw/packet_anatomy.c`](hw/packet_anatomy.c) uses `hsa_kernel_dispatch_packet_t` from ROCm's `hsa.h`.

`make check` diffs their output byte for byte. It also needs no GPU and no
HSA library, so the C version runs on any machine.

---

## 1. Concepts

### 1.1 AQL and the packet as the unit of work

The **Architected Queuing Language** (AQL) is the HSA format for commands that
a host writes into a queue and a *packet processor* (on AMD GPUs, the command
processor, CP) consumes. "Architected" means the format is fixed by the
specification, not by a driver. Any agent can build a packet that any HSA
packet processor understands, with no driver code translating it. Every AQL
packet is exactly 64 bytes, one ring slot. A kernel launch is one
**kernel dispatch packet** (type 2). The other types are barrier-AND,
barrier-OR, agent dispatch and vendor-specific.

### 1.2 The layout (SysArch 1.2, Table 2–7)

```text
byte  0        2        4        6        8        10       12               16
      +--------+--------+--------+--------+--------+--------+----------------+
      | header | setup  | wg_x   | wg_y   | wg_z   | rsvd0  | grid_x         |
      +--------+--------+--------+--------+--------+--------+----------------+
   16 | grid_y          | grid_z          | private_seg     | group_seg      |
      +-----------------+-----------------+-----------------+----------------+
   32 | kernel_object                     | kernarg_address                  |
      +-----------------------------------+----------------------------------+
   48 | reserved2                         | completion_signal                |
      +-----------------------------------+----------------------------------+
```

Every field is **little-endian**, like the x86 host and the GPU. The C program
builds the packet as a C struct and copies its bytes; it needs no conversion.

What each group of fields means:

- **Grid and work-group sizes are both counted in work-items.** `grid_size_x`
  is *not* the number of work-groups. With `-grid 256 -wg 64` the hardware
  makes 256 / 64 = 4 work-groups. This differs from HIP's
  `hipLaunchKernelGGL(k, dim3(blocks), dim3(threads))`, where the first
  argument counts blocks: HIP multiplies before it writes the packet. The
  grid need not be a multiple of the work-group size: the last work-group in
  an axis may be partial, and code object v5 passes its size to the kernel as
  the hidden argument `hidden_remainder_x/y/z`
  ([LLVM AMDGPUUsage](https://llvm.org/docs/AMDGPUUsage.html#amdgpu-amdhsa-code-object-kernel-argument-metadata-map-table-v5)).
- **`setup` bits 1:0 hold the number of dimensions** (1–3). In Table 2–7 this
  is "17:16 dimensions": bits 17:16 of the packet are bits 1:0 of the `setup`
  halfword. The rest of `setup` is reserved. Both versions set it to the
  highest axis whose size is above 1, the same rule MGPUSim's runtime uses.
- **`private_segment_size`** is the scratch memory per *work-item* (register
  spills, large local arrays). **`group_segment_size`** is the LDS (shared
  memory) per *work-group*. That is static `__shared__` usage plus any dynamic
  amount the launch asks for. The CP and the work-group scheduler use these
  numbers to decide where, and how many, work-groups fit at once.
- **`kernel_object`** is the address of the kernel's 64-byte **kernel
  descriptor**: the `<name>.kd` symbol in the code object, which `hw/` looks
  up with `hsa_executable_symbol_get_info(..._KERNEL_OBJECT)`. The descriptor
  is not the code. It holds the register counts, the static LDS and scratch
  sizes, which SGPRs to preload, and `kernel_code_entry_byte_offset`. The
  first instruction is at `kernel_object + kernel_code_entry_byte_offset`.
  MGPUSim computes the start PC exactly this way.
- **`kernarg_address`** points to the kernel arguments, a block of memory the
  kernel reads with scalar loads. "The kernarg_address minimum alignment
  granule is 16 bytes", and the memory must be visible at system scope before
  the packet is handed over (SysArch §2.9.6). It is 0 when the kernel takes no
  arguments, as in example 02's empty kernel.
- **`completion_signal`** is a handle to an HSA signal. When the kernel has
  finished, the packet processor atomically decrements it, and the host waits
  for that. 0 means "no signal". Example 02 covers this.
- **`reserved0`** and **`reserved2`** must be 0. The C version `memset`s the
  struct for that reason.

*Diagram: what the packet's fields point to*

```mermaid
flowchart LR
  P["dispatch packet, 64 B"]
  P -->|kernel_object| KD["kernel descriptor, name.kd, 64 B"]
  KD -->|"+ kernel_code_entry_byte_offset"| CODE["first instruction of the kernel"]
  KD -.- RS["register counts, static LDS and scratch, SGPR preload flags"]
  P -->|kernarg_address| KA["kernel arguments, 16-byte aligned"]
  P -->|completion_signal| SIG["HSA signal, decremented at completion"]
  P -->|"grid_size / workgroup_size"| WG["work-groups per axis"]
  P -->|"private / group segment size"| RES["scratch per work-item, LDS per work-group"]
```

### 1.3 The header (SysArch 1.2, Table 2–4)

```text
 15   13 12  11 10   9   8   7                0
+-------+------+------+---+-------------------+
| rsvd  | rel  | acq  | B |       type        |
+-------+------+------+---+-------------------+
   0      01     01     1      0000 0010         = 0x0b02
```

- **type** (bits 7:0): 1 = INVALID, 2 = KERNEL_DISPATCH. INVALID is the
  important value. A slot whose type is INVALID is empty, and the packet
  processor must not process it. Writing a valid type is what hands the packet
  over to the GPU.
- **barrier** (bit 8): when set, the packet doesn't launch until *every
  earlier packet in the queue has completed*. Without it, packets still
  *launch* in order but may overlap and complete in any order (SysArch §2.9.2).
  HIP's default kernel header sets it, which is how a stream keeps its order.
- **acquire fence scope** (bits 10:9) and **release fence scope** (bits 12:11):
  0 none, 1 agent, 2 system.
  - The *acquire* fence runs at the end of the launch phase, before any
    work-item starts. It makes memory written by others visible to the kernel,
    for example by invalidating the GPU's L2 or vector caches.
  - The *release* fence runs at the start of the completion phase, before the
    completion signal is decremented. It makes the kernel's writes visible to
    others, for example by writing back dirty cache lines.
  - The *scope* says to whom the memory must be visible. **Agent** means
    other work on this GPU. **System** also includes the host CPU and other
    GPUs, which costs more (a write-back past the GPU's caches).
  - `0x0b02` is barrier plus agent/agent scope. HIP uses that header when
    its `fenceScopeAgent_` setting is on, and system scope (`0x1502`)
    otherwise. See [`rocvirtual.cpp` L3798–3815](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L3798-L3815).

> "Kernel dispatch and agent dispatch packet acquire fence is applied at the
> end of the launch phase, just before the packet enters the active phase."
> SysArch 1.2, §2.9.1.1
>
> "After the memory release fence completes, the signal specified by the
> completion_signal field in the AQL packet is signaled with a decrementing
> atomic operation." SysArch 1.2, §2.9.2

### 1.4 Why header and setup are stored separately, and last

The packet's first 32 bits (header and setup) are special:

> "The first 32 bits of an AQL packet (this includes the packet header, and
> thus the format field) must only be accessed using 32-bit atomic
> transactions." SysArch 1.2, §2.8.3

The producer writes bytes 4–63 first, while the type in the slot still says
INVALID. Then it writes header and setup together in **one 32-bit atomic
store with release ordering**. The packet processor can therefore never see a
half-written packet: either the type is INVALID, or the whole packet is
already visible. Example 02 does this for real (`lab_publish`). This example
only shows the bytes.

*Diagram: the life of one ring slot*

```mermaid
stateDiagram-v2
  direction LR
  state "INVALID, empty" as Empty
  state "body written, type still INVALID" as Writing
  state "valid packet" as Valid
  state "consumed by the CP" as Consumed
  [*] --> Empty: queue created
  Empty --> Writing: producer owns this packet ID
  Writing --> Valid: 32-bit release store of header and setup
  Valid --> Consumed: CP reads the 64 bytes
  Consumed --> Empty: CP sets type INVALID, then read_index + 1
```

---

## 2. Where each concept is in the code

*Diagram: the two programs build the same bytes from two definitions*

```mermaid
flowchart TB
  F["flags: -grid -wg -lds -acquire -release -barrier, or -decode hex"]
  subgraph GO["sim/main.go, MGPUSim types"]
    G1["OrderedDispatchHeader, lab.Dimensions"] --> G2["kernels.HsaKernelDispatchPacket"]
    G0["init: reflect checks offsets and 64 B"] -.-> G2
    G2 --> G3["lab.Encode, little-endian"]
    G3 --> G4["lab.PrintPacket"]
  end
  subgraph CSIDE["hw/packet_anatomy.c, hsa.h"]
    C1["aql_header, aql_dimensions"] --> C2["hsa_kernel_dispatch_packet_t"]
    C0["_Static_assert checks offsets and 64 B"] -.-> C2
    C2 --> C3["memcpy of the struct"]
    C3 --> C4["aql_print_packet"]
  end
  F --> G1
  F --> C1
  G4 --> CHK{"make check: diff"}
  C4 --> CHK
  CHK --> SAME["identical output"]
```

| Concept | `sim/` (Go, MGPUSim types) | `hw/` (C, `hsa.h`) |
| --- | --- | --- |
| The packet type | MGPUSim [`HsaKernelDispatchPacket`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/kernels/hsakerneldispatchpacket.go#L10) | [`hsa_kernel_dispatch_packet_t`](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2999) |
| Field table: offset, size, bits | [`internal/lab/packet.go` `Fields`](../../internal/lab/packet.go#L35) | [`hw/common/packet_print.h` `aql_fields`](../../hw/common/packet_print.h#L31) |
| Layout is checked to be 64 bytes, same offsets | [`init` with `reflect`](../../internal/lab/packet.go#L53) (at start-up) | [`_Static_assert`](../../hw/common/packet_print.h#L22) and [`AQL_AT`](../../hw/common/packet_print.h#L50) (at compile time) |
| Header bit positions | [`HeaderTypeShift`…`HeaderReleaseShift`](../../internal/lab/packet.go#L72) | `HSA_PACKET_HEADER_*` in [`hsa.h` L2918](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2918) |
| Build the header | [`OrderedDispatchHeader`](sim/main.go#L58), barrier cleared at [L60](sim/main.go#L60) | [`aql_header`](../../hw/common/packet_print.h#L81), called at [L91](hw/packet_anatomy.c#L91) |
| Fence scope names → values | [`ParseScope`](../../internal/lab/packet.go#L84) | [`scope`](hw/packet_anatomy.c#L61) (`HSA_FENCE_SCOPE_*`) |
| `setup` = number of dimensions | [`Dimensions`](../../internal/lab/packet.go#L96), used at [L64](sim/main.go#L64) | [`aql_dimensions`](../../hw/common/packet_print.h#L73), used at [L94](hw/packet_anatomy.c#L94) |
| Reserved fields are 0 | Go zero value of the struct [L62](sim/main.go#L62) | [`memset`](hw/packet_anatomy.c#L90) |
| Little-endian bytes | [`Encode`](../../internal/lab/packet.go#L107) (`binary.LittleEndian`) | [`memcpy`](hw/packet_anatomy.c#L107) of the struct |
| Decode 64 bytes back | [`DecodeHex`](../../internal/lab/packet.go#L127) → [`Decode`](../../internal/lab/packet.go#L117) | [`aql_parse_hex`](../../hw/common/packet_print.h#L137) |
| Annotated dump | [`PrintPacket`](../../internal/lab/packet.go#L140) | [`aql_print_packet`](../../hw/common/packet_print.h#L88) |

The same fields in the simulator, after the packet leaves this example:

- The runtime builds it in [`KernelLaunch.packet`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L138), with the `setup` rule [at L150](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L150).
- The CP checks the type in [`ReleaseFence`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/kernels/hsakerneldispatchpacket.go#L59).
- The CU starts a wavefront at `KernelObject + KernelCodeEntryByteOffset` in [`wfdispatcher.go` L58](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cu/wfdispatcher.go#L58).

---

## 3. Run it

```sh
cd modules/01-host-interface && make sim hw
bin/packet_anatomy_sim                    # defaults: 1-D, 256 work-items in groups of 64
bin/packet_anatomy_hw                     # same bytes from hsa.h
make check                                # diffs the two for several flag sets
```

Default output (both versions):

```text
offset  size  bits     field                 value
------  ----  -------  --------------------  ------------------
     0     2  15:0     header                0x0b02
     2     2  31:16    setup                 0x0001
     4     2  47:32    workgroup_size_x      64
...
    12     4  127:96   grid_size_x           256
...
    32     8  319:256  kernel_object         0x00007f0000001000
    40     8  383:320  kernarg_address       0x00007f0000002000
    48     8  447:384  reserved2             0x0000000000000000
    56     8  511:448  completion_signal     0x0000000000000001

header 0x0b02
  type     bits 7:0    = 2 (KERNEL_DISPATCH)
  barrier  bit  8      = 1
  acquire  bits 10:9   = 1 (AGENT)
  release  bits 12:11  = 1 (AGENT)
  reserved bits 15:13  = 0
setup 0x0001
  dimensions bits 1:0  = 1

raw bytes
  00: 02 0b 01 00 40 00 01 00 01 00 00 00 00 01 00 00
  ...
```

Read the first raw row against the table. `02 0b` is header 0x0b02 (low byte
first), `01 00` is setup, `40 00` is 64, and `00 01 00 00` at offset 12 is
grid_size_x = 256.

A 2-D launch with LDS: `bin/packet_anatomy_sim -grid 1024,768,1 -wg 16,16,1 -lds 4096`
gives `setup 0x0002` (2 dimensions) and `group_segment_size 4096`.

Flags (identical in both versions):

| flag | default | field |
| --- | --- | --- |
| `-grid x,y,z` | `256,1,1` | `grid_size_*` (work-items) |
| `-wg x,y,z` | `64,1,1` | `workgroup_size_*` |
| `-lds N` / `-private N` | 0 / 0 | `group_segment_size` / `private_segment_size` |
| `-acquire` / `-release` | `agent` | fence scopes: `none`, `agent`, `system` |
| `-barrier` | `true` | header bit 8 |
| `-kernel-object`, `-kernarg`, `-signal` | made-up addresses | the 64-bit fields |
| `-decode <128 hex digits>` | | decode a captured packet instead |

---

## 4. What MGPUSim does differently here

- **The packet is the same.** The Go struct matches HSA byte for byte, and
  this example proves it.
- **`completion_signal` is not a signal handle.** MGPUSim stores the queue's
  write index there and checks it when the CP fetches the slot. On hardware it
  points to an `amd_signal_t` in memory (example 02).
- **Fences are modeled, not encoded in hardware.** MGPUSim reads the scopes
  from the header; how it carries them out is part of its CP and cache model
  (Module 2 onward).
- **The runtime fills only some fields.** [`KernelLaunch.packet`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L138)
  never sets `private_segment_size` (it stays 0). It sets `kernarg_address`
  only when the kernel has arguments.

---

## 5. Try this

1. Without looking, write the 15 fields with their offsets. Then check with
   `bin/packet_anatomy_sim -grid 64,64,4 -wg 8,8,4 -lds 2048`. What is `setup`?
   How many work-groups is that?
2. Change one flag at a time (`-barrier=false`, `-acquire system`,
   `-release none`) and predict the new header value in hex before you run it.
3. Paste the `hex` line from `bin/doorbell_sniffer_sim` (example 02) into
   `-decode` in both versions. Why is `kernarg_address` 0 there? (Run
   `llvm-readelf --notes kernels/empty.hsaco` and find `.kernarg_segment_size`.)
4. Break the layout on purpose. Swap two rows of `Fields` in `packet.go`, or
   change an `AQL_AT` offset. What happens at start-up, or at compile time?

---

## 6. Support documentation

**Specifications**

- HSA Foundation, [*HSA Platform System Architecture Specification 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-SysArch-1.2.pdf):
  - §2.9 Architected Queuing Language, p. 24;
  - §2.9.1 Packet header, Table 2–4, p. 25;
  - §2.9.1.1 Acquire fences and §2.9.1.2 Release fences, pp. 25–26;
  - §2.9.2 Packet process flow (launch, active and completion phases), p. 26;
  - §2.9.5 Invalid packet and §2.9.6 Kernel dispatch packet, Table 2–7, p. 29;
  - §2.8.3 Queue mechanics, p. 19 (the 32-bit atomic rule);
  - chapter 3, the memory consistency model behind fence scopes.
- HSA Foundation, [*HSA Runtime Programmer's Reference Manual 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-Runtime-1.2.pdf):
  - §2.6 Architected Queuing Language packets;
  - §2.6.1 the `hsa_packet_header_t`, `hsa_fence_scope_t` and `hsa_kernel_dispatch_packet_t` definitions, p. 86.
- LLVM, *User Guide for AMDGPU Backend*:
  - [Kernel dispatch](https://llvm.org/docs/AMDGPUUsage.html#kernel-dispatch): the steps from packet to wavefronts on AMD GPUs;
  - [Kernel descriptor](https://llvm.org/docs/AMDGPUUsage.html#kernel-descriptor) and the [AMDHSA kernel descriptor](https://llvm.org/docs/AMDGPUUsage.html#amdgpu-amdhsa-kernel-descriptor): what `kernel_object` points to, including `kernel_code_entry_byte_offset`;
  - [Memory model](https://llvm.org/docs/AMDGPUUsage.html#memory-model): what agent and system scope mean for AMD caches.

**Source code** (pinned)

- ROCm `hsa.h` at `rocm-systems@edd3abd5`:
  - [`hsa_packet_type_t` L2850](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2850);
  - [`hsa_fence_scope_t` L2888](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2888);
  - [`hsa_packet_header_t` L2912](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2912);
  - [`HSA_KERNEL_DISPATCH_PACKET_SETUP_DIMENSIONS` L2985](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2985);
  - [`hsa_kernel_dispatch_packet_t` L2999](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L2999).
- HIP picks its header in [`rocvirtual.cpp` L3798–3815](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L3798-L3815) and fills the same struct in [`rocvirtual.cpp` L6472–6564](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/clr/rocclr/device/rocm/rocvirtual.cpp#L6472-L6564).
- MGPUSim at `dbe4b3dd`:
  - [`hsakerneldispatchpacket.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/kernels/hsakerneldispatchpacket.go#L10): the struct at L10, `OrderedDispatchHeader` at [L47](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/kernels/hsakerneldispatchpacket.go#L47);
  - [`runtime/kernel.go` `packet` L138](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/runtime/kernel.go#L138).

**In this repo**

- [Module 1 README §1.2](../../README.md#12-the-kernel-dispatch-packet-64-bytes): the summary table.
- [Example 02](../02_doorbell_sniffer/README.md): how the packet gets into a ring slot and to the CP.
