# AMD GPU internals study plan: HIP and MGPUSim

*As of 2026-12-28*

## How this plan is organized

The plan follows one kernel launch through the GPU, block by block: host queue, frontend (command processor), workgroup dispatcher, compute unit front end, execution units, memory system, and completion. At 6 to 8 hours a week it takes about 12 weeks.

Each module has four parts:

- **What the block does:** the concepts to learn.
- **Real hardware:** where the real AMD design is documented (specs, ISA guide, the Linux driver).
- **In MGPUSim:** the matching simulator code to read and an experiment to run.
- **Done when:** a check to pass before moving on.

HIP is your tool for producing workloads, not the subject. Keep a small set of test kernels and reuse them in every module:

| Kernel | Stresses |
| --- | --- |
| Empty kernel (does nothing) | launch path and frontend overhead only |
| Many tiny kernels in a row | command processor and queue handling |
| Vector add | dispatch rate and streaming memory |
| Branchy kernel (`if (tid % 2)`) | EXEC mask and divergence |
| LDS reduction | LDS, barriers, `lgkmcnt` waits |
| Naive and tiled matmul | caches, occupancy, register pressure |

Keep a lab notebook: for each experiment, write the question, what you changed, the numbers, and your explanation.

## Setup (week 1)

- [ ] Install Go (the MGPUSim README asks for 1.27 or newer).
- [ ] Clone [MGPUSim](https://github.com/sarchlab/mgpusim) and run the quick start: `cd amd/samples/fir`, `go build`, `./fir -timing --report-all`, then open `metrics.csv`.
- [ ] Install a compiler that emits `gfx803` (GCN3) code objects: ROCm `hipcc`/`clang` or upstream LLVM. Recent ROCm no longer supports `gfx803` GPUs officially, but the compiler can still target it.
- [ ] Find how the bundled samples' `.hsaco` kernels were built, and match that setup.
- [ ] Clone the Linux kernel source too. You'll read the `amdgpu`/`amdkfd` driver as the real-hardware reference.

> **Warning:** MGPUSim parses the HSACO file itself, and newer compilers default to newer code object versions. If your kernel won't load, check the version first (`-mcode-object-version=` in clang) and compare with a bundled sample using `llvm-readelf --notes`.

Useful commands:

- Code object: `hipcc --offload-arch=gfx803 -O3 --genco kernel.hip -o kernel.hsaco`
- Assembly: `hipcc --offload-arch=gfx803 -O3 --cuda-device-only -S kernel.hip -o kernel.s`
- Kernel metadata and argument layout: `llvm-readelf --notes kernel.hsaco`

**Done when:** `fir` runs in timing mode, and you have built your empty kernel as a `.hsaco`.

## The journey of a kernel launch

Every module below is one stop on this path.

```text
HOST (CPU)                               GPU
----------                               ---
Runtime (ROCr / HIP)
 1. writes a 64-byte AQL dispatch  --->  AQL queue: ring buffer in memory
    packet into the queue
 2. rings the doorbell (MMIO write) ---> FRONTEND: command processor / ACE
                                           3. reads the packet and the kernel descriptor
                                           4. sets up dispatch state (grid, register
                                              counts, LDS size, kernarg pointer)
                                         WORKGROUP DISPATCHER (+ SPI)
                                           5. finds a CU with free VGPRs, SGPRs,
                                              LDS and wave slots
                                           6. launches the workgroup's wavefronts,
                                              preloads their SGPRs/VGPRs
                                         COMPUTE UNIT
                                           7. fetch -> decode -> schedule -> issue
                                           8. execute on SIMD / scalar / LDS / memory
                                         MEMORY SYSTEM
                                           9. L1 / scalar cache -> L2 -> DRAM,
                                              with address translation (TLBs)
                                         COMPLETION
                                          10. all workgroups done -> cache writeback
                                          11. CP updates the completion signal
 12. runtime sees the signal       <---      (memory write, optional interrupt)
```

## Module 1: host interface, queues and doorbells (week 2)

**What the block does.** The host never "calls" the GPU. It writes command packets into a ring buffer in memory and writes to a doorbell register to say new work is there. If you've written a DMA or network driver with descriptor rings, this is the same pattern.

- AQL (Architected Queuing Language) queue: ring buffer with read and write indexes.
- Kernel dispatch packet (64 bytes): header, grid and workgroup sizes, private and group (LDS) segment sizes, kernel object address, kernarg address, completion signal.
- Doorbell: an MMIO write of the new write index.
- User-mode queues: the runtime writes packets directly, with no system call per launch.

**Real hardware.**

- [ ] Read the AQL packet sections of the HSA Platform System Architecture and Runtime specifications.
- [ ] In ROCR-Runtime (ROCr), find where a kernel dispatch packet is filled in and where the doorbell is rung.
- [ ] In the Linux `amdkfd` driver, read how a user queue is created: queue properties, the MQD (memory queue descriptor; `kfd_mqd_manager_vi.c` covers GCN3-era chips) and doorbell allocation.

**In MGPUSim.**

- [ ] Read the Go driver code: how a kernel launch becomes a request sent to the GPU's command processor.
- [ ] Compare with real hardware and write down what the simulator simplifies (for example, whether there's a real ring buffer and doorbell, or just a message).

**Done when:** you can draw the 64-byte dispatch packet from memory, and explain how the GPU finds out a new packet exists.

## Module 2: frontend, the command processor (weeks 3–4)

**What the block does.** The command processor (CP) is the GPU's front door. It's a set of small microcontrollers running AMD firmware. They fetch packets from queues, decode them, program the hardware for a dispatch, and handle completion. Compute queues are served by the compute micro engine (MEC), organized as ACEs (Asynchronous Compute Engines) with hardware queue slots. A hardware scheduler (HWS) decides which software queues are mapped to those slots.

- Two packet languages: AQL for user compute queues, PM4 for driver-built command streams (graphics, and queue-management commands like map/unmap queues).
- HQD (hardware queue descriptor): the CP registers that hold an active queue's state, loaded from the MQD.
- Queue arbitration and priorities across many queues.
- Dispatch setup: the CP turns the packet and kernel descriptor into register writes (program address, resource limits, grid dimensions, user data).

**Real hardware.**

- [ ] In `amdgpu`/`amdkfd`, read how queues are mapped to HQDs, with and without HWS (look at the packet manager code for the VI/gfx8 generation).
- [ ] Browse the gfx8 register headers under `drivers/gpu/drm/amd/include/asic_reg/` and find the `CP_HQD_*` and `COMPUTE_*` registers. Match them to fields of the MQD and the dispatch packet.
- [ ] Note what is firmware (closed) vs hardware. You can see the registers the firmware uses, but not its code.

**In MGPUSim.**

- [ ] Find the command processor component (look for `cp` under the timing model). Trace what it does with a launch request: how it splits the grid into workgroups and hands them to the dispatcher, and how it handles memory copies and cache flushes.
- [ ] Experiment: launch your empty kernel 1, 10 and 100 times in a row. Measure simulated time per launch. This is pure frontend overhead.
- [ ] Experiment: add a fixed delay to the CP's packet handling and see how much it affects many tiny kernels compared with one big matmul.

**Done when:** you can explain why launch overhead matters for many tiny kernels but not for one large one, using your measurements.

## Module 3: workgroup dispatcher and wave launch (week 5)

**What the block does.** The dispatcher turns a grid into running wavefronts. For each workgroup, it finds a CU with enough free resources, reserves them, and launches the workgroup's wavefronts. The SPI (shader processor input) initializes each new wave's registers so the kernel can start.

- Resource check per workgroup: VGPRs, SGPRs, LDS bytes, and wave slots, all on one CU.
- Initial wave state: user SGPRs (kernarg pointer, dispatch pointer, and others), workgroup IDs in SGPRs, work-item IDs in VGPRs `v0`–`v2`, and EXEC set for the active lanes.
- The kernel descriptor's `compute_pgm_rsrc1/2` fields say how many registers to reserve and which of these to preload.
- Dispatch order and CU selection policy decide load balance.

**Real hardware.**

- [ ] Read the "Kernel Descriptor" and "Initial Kernel Execution State" sections of the [LLVM AMDGPU backend docs](https://llvm.org/docs/AMDGPUUsage.html).
- [ ] Dump your vector add kernel's descriptor with `llvm-readelf --notes` and `llvm-objdump`. Decode its register counts and enable bits by hand.
- [ ] In the assembly, find the first instructions that read the preloaded SGPRs (kernarg pointer, workgroup ID).

**In MGPUSim.**

- [ ] Read the dispatcher code: how it picks a CU, checks resources, and sends a map-workgroup request; and how the CU allocates registers and LDS for the workgroup.
- [ ] Experiment: grow the LDS each workgroup uses (16, 32, 48, 64 KB) and watch how many workgroups fit per CU and how total time changes.
- [ ] Experiment: change the CU selection policy (for example, fill one CU first vs spread round-robin) and compare.

**Done when:** given a kernel's register and LDS use, you can predict how many workgroups fit on one CU, and confirm it in the simulator.

## Module 4: CU front end, fetch, decode and wavefront scheduling (weeks 6–7)

**What the block does.** Inside the CU, the front end keeps the execution units fed. It fetches instructions for each wave, decodes them, and each cycle picks which waves issue.

- Instruction fetch from a small instruction cache shared by a few CUs, into a per-wave instruction buffer.
- Up to 10 wave slots per SIMD (40 per CU). Each SIMD gets an issue turn every 4 cycles.
- The issue arbiter can send several instructions per turn, from different waves and to different unit types (vector ALU, scalar ALU, vector memory, LDS, branch).
- A wave stalls on dependencies, on `s_waitcnt` counters (`vmcnt`, `lgkmcnt`, `expcnt`), or at a barrier.

**Real hardware.**

- [ ] Read the AMD GCN architecture whitepaper's CU sections.
- [ ] Read the GCN3 ISA guide chapters on program state and `s_waitcnt`.
- [ ] In your matmul assembly, count how many independent instructions sit between each load and its `s_waitcnt`. That is the latency the wave hides by itself.

**In MGPUSim.**

- [ ] Read the CU timing model: the fetch stage, the instruction buffer, decode, the scheduler/issue arbiter, and how a wave is marked ready or stalled.
- [ ] Add a log line each time a wave issues an instruction. Run vector add and trace one wave from first fetch to `s_endpgm`.
- [ ] Experiment: change the issue policy (oldest wave first vs round-robin) and measure the effect on matmul and reduction.

**Done when:** for one wave in your trace, you can say for each stall which counter or dependency it was waiting on.

## Module 5: execution units (week 8)

**What the block does.** These are the blocks that do the actual work once an instruction issues.

- 4 SIMD units, 16 lanes each: a 64-wide vector instruction takes 4 cycles. VGPR file per SIMD.
- Scalar ALU and SGPRs: per-wave values such as addresses, loop counters and branch conditions.
- Branch unit and the EXEC mask: divergent lanes are masked off and both paths run.
- LDS: 64 KB per CU, banked. Bank conflicts serialize accesses.

**Real hardware.**

- [ ] Read the GCN3 ISA guide on VALU, SALU, branch and LDS instructions.
- [ ] In your branchy kernel's assembly, find where EXEC is saved, changed and restored.
- [ ] Recompile vector add for `gfx1100` (RDNA3) and diff it against `gfx803` to see how a newer generation changed the execution model.

**In MGPUSim.**

- [ ] Read how the timing model sends instructions to each unit and how long each takes. Then follow `v_add` and `s_cbranch` through the functional emulator.
- [ ] Experiment: give the branchy kernel three patterns (no divergence, every other lane, every other wavefront) and compare times.
- [ ] Experiment: write an LDS kernel with and without bank conflicts and measure the difference.

**Done when:** you can explain why divergence between wavefronts is nearly free but divergence inside a wavefront isn't.

## Module 6: memory system, caches, TLBs and DRAM (weeks 9–10)

**What the block does.** Vector memory requests leave the CU through the address unit, which coalesces the 64 lanes' addresses into cache-line requests. Scalar loads go through the scalar cache. Then come the shared L2 (split into channels), the memory controllers, and DRAM, with virtual-to-physical address translation along the way.

- Vector L1 per CU, scalar and instruction caches shared by a few CUs, L2 shared by all.
- Coalescing: neighbouring lanes reading neighbouring addresses become few requests.
- Address translation: per-CU TLBs, a shared L2 TLB, then a page walk.
- L2 channel interleaving and DRAM bandwidth.

**Real hardware.**

- [ ] Read the GCN3 ISA guide on memory instructions (`flat_load`, `buffer_load`, `s_load`) and their counters.
- [ ] Skim how `amdgpu` sets up GPU page tables (GPUVM), to see where translation comes from.

**In MGPUSim.**

- [ ] Follow one `flat_load` from issue through the address unit, L1, TLB, L2, memory controller and DRAM, and back. Name each component it passes.
- [ ] Experiment: halve and double the L1 size on naive matmul. Where does the hit rate stop improving?
- [ ] Experiment: vector add with sequential vs strided access. Compare the number of memory requests.
- [ ] Experiment: shrink the TLBs and use a large, scattered access pattern. Measure the cost of misses.

**Done when:** you can explain tiled matmul's speedup over naive with numbers from L1, LDS and DRAM traffic.

## Module 7: completion and synchronization (week 11)

**What the block does.** A kernel isn't done when its last wave ends. The GPU must make the results visible and tell the host.

- `s_endpgm` ends a wave. Its registers and LDS are freed, and the dispatcher can use them for the next workgroup.
- Barriers (`s_barrier`) sync the waves of one workgroup.
- At kernel end, the CP waits for all workgroups, writes back or invalidates caches (the release and acquire fences in the packet header), then updates the completion signal.
- Kernels in the same queue can run back to back or wait for each other, depending on the barrier bit in the packet.

**Real hardware.**

- [ ] Read the HSA spec's sections on packet header fences and completion signals.
- [ ] Read the LLVM AMDGPU memory model section for GCN3, on what each fence scope requires the hardware to do.

**In MGPUSim.**

- [ ] Find how the CP detects that all workgroups are done and how it flushes the caches.
- [ ] Experiment: run two kernels back to back, with and without a cache flush between them. Measure the flush cost.

**Done when:** you can list every step between the last `s_endpgm` and the host seeing the kernel finish.

## Module 8: capstone, a frontend or dispatch change (week 12 and beyond)

Design a change to the simulator's frontend or dispatch, measure it, and explain the result.

- **Concurrent kernels:** let the CP run kernels from two queues at once and measure how they share the CUs.
- **Queue priorities:** add a high-priority queue and measure how quickly its small kernel starts while a big kernel is running.
- **Smarter dispatch:** a CU selection policy that accounts for cache locality between neighbouring workgroups.
- **Launch-overhead study:** a model of real launch costs (packet fetch, descriptor read, register setup), with a sweep over kernel sizes showing where overhead dominates.

Write it up as a short report: question, change made, results, explanation. It also makes a strong portfolio piece for GPU or architecture roles.

**Done when:** you have one change of your own design in the frontend or dispatcher, with measurements and an explanation.

## Resources

| Resource | Use it for | Modules |
| --- | --- | --- |
| [MGPUSim repository](https://github.com/sarchlab/mgpusim) | simulator, samples, benchmarks | all |
| [Akita documentation](https://akitasim.dev) | the component and message framework under MGPUSim | all |
| HSA Platform System Architecture and Runtime specifications (HSA Foundation) | AQL queues, dispatch packets, signals, fences | 1, 2, 7 |
| ROCR-Runtime source (GitHub, ROCm organization) | how the real runtime builds packets and rings doorbells | 1 |
| Linux kernel `drivers/gpu/drm/amd/` (`amdgpu`, `amdkfd`) | queue creation, MQD/HQD, doorbells, HWS, register headers, page tables | 1, 2, 6 |
| [LLVM AMDGPU backend docs](https://llvm.org/docs/AMDGPUUsage.html) | kernel descriptor, initial wave state, memory model | 3, 7 |
| [AMD ISA documentation (GPUOpen)](https://gpuopen.com/amd-isa-documentation/) | GCN3 ISA guide; RDNA guides for comparison | 4, 5, 6 |
| AMD GCN architecture whitepaper | CU design overview | 4, 5 |
| MGPUSim paper, "MGPUSim: Enabling Multi-GPU Performance Modeling and Optimization" (ISCA 2019) | how the simulator was designed and validated | all |

Note: MGPUSim models compute only. It has no graphics pipeline (no rasterizer or PM4 graphics path), and its command processor is simpler than AMD's firmware-driven one. Use the Linux driver and HSA specs to see what the real frontend does, and MGPUSim to measure the effects.

Sources: setup steps, Go version and quick-start commands come from the [MGPUSim README](https://github.com/sarchlab/mgpusim), read on 2026-12-28.