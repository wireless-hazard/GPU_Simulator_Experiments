# Example 04: the launch timeline, seen with a second tool

**Goal:** follow one kernel launch from the host's doorbell to the host seeing
completion, as a timeline. Check it with a tool that doesn't share code with
[example 02](../02_doorbell_sniffer/README.md), and learn the tools you will
use for every later module: MGPUSim's tracer, SQL over its trace, and Daisen
for the simulator; CP timestamps and `rocprofv3` for hardware.

- [`sim/run.sh`](sim/run.sh) runs MGPUSim's stock `empty_kernel` sample with
  `-trace-vis` and queries the recorded trace with
  [`sim/timeline.sql`](sim/timeline.sql). It can also open the trace in Daisen.
- [`hw/timeline.c`](hw/timeline.c) asks the GPU's command processor to
  timestamp each dispatch, and prints host and GPU events on one time axis.

---

## 1. Concepts

### 1.1 Simulated time

MGPUSim is a **discrete-event simulator** built on Akita. Nothing happens
between events; the engine jumps from one scheduled event to the next. Every
event carries a timestamp in **picoseconds** of simulated time (the SQL
divides by 1000 to print ns). Simulated time has no relation to how long the
simulation takes on your machine. The same run always gives the same numbers,
and that is why example 02 and this example agree to the picosecond.

### 1.2 Tasks and the trace database

With `-trace-vis`, Akita records **tasks**. A task is a span of simulated time
spent on something, by one component, at one location. Messages passing
through a port's incoming and outgoing buffers are recorded as tasks, and so
are the requests a component handles. Tasks have a parent, so a
kernel's work-groups hang under the kernel and their memory requests under
them. Two tables in the SQLite file matter here:

| table | columns | meaning |
| --- | --- | --- |
| `akita$trace` | `ID, ParentID, Kind, What, Location, StartTime, EndTime` | one row per task; `What` is the message or request type, times in ps |
| `akita$location` | `ID, Locale` | the name of the place, e.g. `GPU[1].CommandProcessor.ToQueue[0].outgoing` |

A *locale* is a port name plus `.outgoing` (a message leaving) or `.incoming`
(a message arriving), or a component's own request buffer such as
`CommandProcessor.req_in`. In MGPUSim v5 the trace goes into the
`-metric-file-name` SQLite file, the same file as the metrics. The older
`-trace-vis-db-file` flag is ignored.

*Diagram: the two tool chains of this example*

```mermaid
flowchart LR
  subgraph SIM["simulator: sim/run.sh"]
    E["mgpusim empty_kernel -timing -trace-vis"] --> DB[("out/timeline.sqlite3: akita trace and location tables, mgpusim_metrics")]
    DB --> SQL["timeline.sql: 9 named steps, one row per launch"]
    DB --> DA["Daisen: visual timeline"]
  end
  subgraph HW["real GPU: hw/timeline.c"]
    T["lab_publish: HSA system timestamp at reserve, header, doorbell"] --> TAB["one row per launch"]
    PR["CP dispatch timestamps: hsa_amd_profiling_get_dispatch_time"] --> TAB
    RP["rocprofv3 --kernel-trace --hsa-trace"] --> TR["trace files"]
  end
```

### 1.3 The nine steps of a launch

`timeline.sql` turns locale + `What` pairs into named steps:

| step | locale | what happens |
| --- | --- | --- |
| 1 doorbell sent | `Driver.GPU.outgoing`, `LaunchKernelReq` | the driver rings the doorbell (write index + slot address) |
| 2 doorbell at CP | `…CommandProcessor.ToDriver.incoming` | it arrives after crossing the simulated PCIe |
| 3 CP reads the slot | `…ToQueue[0].outgoing`, `ReadReq` | the CP asks the ring's memory for 64 bytes |
| 4 packet arrives | `…ToQueue[0].incoming`, `DataReadyRsp` | the packet bytes come back and are decoded |
| 5 CP processes the dispatch | `…CommandProcessor.req_in` | admission: translate the kernel object, check ordering, plan the work-groups |
| 6 CP → XCD | `…XCDDispatch[n].outgoing`, `XCDLaunch` | MI300X has 8 XCDs (compute dies); the CP sends each its share of work-groups |
| 7 work-group → CU | `GPU[1].XCD[n].HWS.ToCUs.outgoing`, `MapWGReq` | each XCD's hardware scheduler places a work-group on a compute unit |
| 8 CP signals completion | `…ToDriver.outgoing`, `LaunchKernelRsp` | all work-groups are done and the release fence has run |
| 9 driver sees completion | `Driver.GPU.incoming` | the host side learns the kernel is done |

Steps 1–4 are this module. Steps 5–7 (the CP, the XCDs and the hardware
schedulers) are where Module 2 starts, and the trace already shows them.

*Diagram: the nine steps of launch 1, with the recorded times*

```mermaid
sequenceDiagram
  participant DR as Driver
  participant CP as Command processor
  participant MEM as Ring memory, HBM
  participant XCD as XCDs 6, 7, 0, 1
  participant CU as HWS and CUs
  DR->>CP: steps 1-2, doorbell LaunchKernelReq, 12880 to 13181 ns
  CP->>MEM: step 3, ReadReq 64 B, 13181.035 ns
  MEM-->>CP: step 4, DataReadyRsp, 13278.615 ns
  Note over CP: step 5, CP processes the dispatch, req_in from 14431.725 ns for 880.6 ns
  CP->>XCD: step 6, XCDLaunch, 14451.360 ns
  XCD->>CU: step 7, MapWGReq, one work-group each, 14451.955 ns
  CU-->>CP: work-groups done
  CP-->>DR: steps 8-9, LaunchKernelRsp, sent 15312.325 ns, seen 15613 ns
```

### 1.4 Timing on real hardware

There is no simulator to ask, so the timeline is built from two clocks that
the platform keeps in agreement:

- **The HSA system timestamp.** `hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP)`
  returns a 64-bit tick count, and `..._TIMESTAMP_FREQUENCY` gives the tick
  rate. The spec requires it to be monotonic, never roll over, tick at a
  constant 1–400 MHz, and give "a uniform view of time across the HSA system"
  (SysArch 1.2, §2.7). `lab_publish` reads it after each of its steps.
- **CP dispatch timestamps.** With `hsa_amd_profiling_set_profiler_enabled(q, 1)`,
  the CP records when it started and finished processing each dispatch packet.
  `hsa_amd_profiling_get_dispatch_time(agent, signal, &t)` returns those two
  times "as ticks in the domain of the HSA system clock". The lookup goes
  through the packet's **completion signal**, so the signal must not be reused
  before you read the times.

Because both are in the same clock domain, `t.start - t_doorbell` is a real
interval: the hardware counterpart of steps 1–5 (doorbell → CP → fetch →
dispatch).

For whole programs, **rocprofv3** records the same information without code
changes:

- `--kernel-trace` records the dispatch start and end of every kernel;
- `--hsa-trace` records every HSA API call, including queue creation and
  signal operations.

It is the hardware counterpart of `-trace-vis`.

---

## 2. Where each concept is in the code

| Concept | `sim/` (MGPUSim trace) | `hw/` (C, HSA) |
| --- | --- | --- |
| Run with tracing on | [`run.sh` L19–21](sim/run.sh#L19-L21): `-timing -trace-vis -metric-file-name` | [`hsa_amd_profiling_set_profiler_enabled`](hw/timeline.c#L40) |
| The trace schema | [`timeline.sql` L2–3](sim/timeline.sql#L2-L3), join at [L23](sim/timeline.sql#L23) | `hsa_amd_profiling_dispatch_time_t {start, end}` |
| ps → ns | [`/ 1000.0`](sim/timeline.sql#L9) | [`lab_ticks_to_ns`](../../hw/common/hsa_lab.c#L176) using `TIMESTAMP_FREQUENCY` |
| Steps 1–9 | [`CASE` L11–21](sim/timeline.sql#L11-L21) | host times in [`lab_publish`](../../hw/common/hsa_lab.c#L141-L166); GPU times at [L62](hw/timeline.c#L62) |
| One row per launch | [`ROW_NUMBER` L29–42](sim/timeline.sql#L29-L42) | the loop at [L51–71](hw/timeline.c#L51-L71) |
| Doorbell → dispatch | `cp_to_fetch_ns + fetch_ns` columns | [`doorbell->gpu_start`](hw/timeline.c#L67) |
| Host sees completion | step 9 | `HSA_SYSTEM_INFO_TIMESTAMP` after [`lab_wait`](hw/timeline.c#L57-L59) |
| Simulator's own kernel time | [`mgpusim_metrics` query L27–28](sim/run.sh#L27-L28) | `gpu_start->end` column |
| Visual timeline | [`--daisen`](sim/run.sh#L30-L34) | `rocprofv3 --kernel-trace --hsa-trace` (see [L15–16](hw/timeline.c#L15-L16)) |

---

## 3. Run it

```sh
cd modules/01-host-interface && source ../../env.sh
examples/04_launch_timeline/sim/run.sh              # 3 launches, prints the timeline
examples/04_launch_timeline/sim/run.sh 5 --daisen   # 5 launches, then Daisen on http://localhost:3001
make hw && bin/timeline_hw                          # AMD GPU only
rocprofv3 --kernel-trace --hsa-trace -- bin/timeline_hw
```

The first launch, as `run.sh` prints it:

```text
start_ns      dur_ns     step                         location
   12880.000      1.000  1 doorbell sent by driver    Driver.GPU.outgoing
   13181.000      0.035  2 doorbell at CP             GPU[1].CommandProcessor.ToDriver.incoming
   13181.035      0.000  3 CP reads 64 B ring slot    GPU[1].CommandProcessor.ToQueue[0].outgoing
   13278.615      0.595  4 packet bytes arrive        GPU[1].CommandProcessor.ToQueue[0].incoming
   14431.725    880.600  5 CP processes the dispatch  GPU[1].CommandProcessor.req_in
   14451.360      0.000  6 CP -> XCD partition        GPU[1].CommandProcessor.XCDDispatch[6].outgoing
   ...                                                (also XCDDispatch[7], [0], [1])
   14451.955      0.000  7 work-group -> CU           GPU[1].XCD[6].HWS.ToCUs.outgoing
   ...
   15312.325      0.675  8 CP signals completion      GPU[1].CommandProcessor.ToDriver.outgoing
   15613.000      1.000  9 driver sees completion     Driver.GPU.incoming

launch  doorbell_to_cp_ns  cp_to_fetch_ns  fetch_ns  dispatch_to_done_ns  doorbell_to_host_done_ns
1       301.000            0.035           97.580    2033.710             2733.000
2       301.000            0.225           98.175    2010.505             2710.000
3       301.000            0.210           97.580    2011.695             2711.000

Kernel time recorded by the simulator:
Location                 ns
-----------------------  ------
Driver                   8160.0
GPU[1].CommandProcessor  2929.1
```

How to read it:

- **Steps 1–4 match example 02 exactly**: 301 ns for the doorbell, 0.035 ns
  until the CP reads, 97.58 ns for the fetch. Two independent observers
  (Akita port hooks and the Akita task tracer) record the same events.
- **Step 6 appears four times.** The kernel has 4 work-groups, and the CP sends
  them to 4 of MI300X's 8 XCDs (6, 7, 0, 1). Step 7 appears once per XCD too.
  Which XCDs get the work is Module 2's topic.
- **Between steps 4 and 5 there is a gap of about 1.15 µs.** The CP has the
  packet, but its admission request starts only at 14431.7 ns. Exercise 2
  asks why.
- The `kernel_time` metric comes from Akita busy-time tracers
  ([`report.go` L466](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/sample/report.go#L466)): the simulated time during which the component had
  at least one kernel task open. For the driver, 8160 ns is about
  3 × 2.72 µs, the doorbell → host-sees-done time of each launch. The CP's
  2929 ns counts a narrower task (exercise 6).

*Diagram: launch 1 on a time axis (simulated µs; the CP rows overlap because admission and the kernel run together)*

```mermaid
gantt
  dateFormat x
  axisFormat %S.%L
  section host to CP
  doorbell in flight, 301 ns :s1, 12880, 13181
  section ring
  fetch 64 B, 98 ns :s2, 13181, 13279
  section CP
  before req_in starts :s3, 13279, 14432
  req_in, CP processes the dispatch :s5, 14432, 15312
  section CUs
  XCD and CU dispatch, then the empty kernel :s6, 14451, 15312
  section CP to host
  completion in flight, 301 ns :s8, 15312, 15613
```

**`bin/timeline_hw` on a GPU** prints one row per launch with the columns
`reserve->header`, `header->doorbell`, `doorbell->gpu_start`,
`gpu_start->end`, `gpu_end->host_sees` and `doorbell->host_sees`.

- The first two columns are the host's cost of publishing (step 3 and the
  header store, then the doorbell store).
- `doorbell->gpu_start` is the real doorbell → CP → fetch → dispatch latency.
- The last two tell you how long the host takes to notice a completion.

`doorbell->gpu_start` can be **negative**. The CP may start before the host
even reads its clock after the doorbell store, because "Packet processors may
process AQL packets after the packet format field is updated, but before the
doorbell is signaled" (SysArch §2.8.3).

---

## 4. What MGPUSim does differently here

| Real hardware | MGPUSim v5 |
| --- | --- |
| Times come from the CP's firmware timestamps and the host clock | Times are exact simulated picoseconds for every message and task |
| The profiler sees API calls and kernel start/end; what's between is hidden | Every message between components is visible: doorbell, ring read, XCD dispatch, work-group placement |
| Profiling changes timing slightly (timestamp writes, a different path for signals) | Tracing changes nothing in simulated time; it only slows the simulation down on your machine |
| `rocprofv3` output: CSV, JSON or Perfetto traces | SQLite (`akita$trace`), queried with SQL or viewed in Daisen |
| Completion is a signal decrement and, optionally, an interrupt | Completion is a `LaunchKernelRsp` message back to the driver |

---

## 5. Try this

1. **Same numbers?** Run `run.sh 5` and `bin/doorbell_sniffer_sim -n 5 -log=false`.
   Compare the per-launch tables column by column.
2. **What does the CP do for 1.15 µs before step 5?** Find the `req_in` task
   of launch 1 and its parent in `akita$trace`:
   `SELECT * FROM "akita$trace" WHERE ID = (SELECT ParentID FROM ...)`.
   Then read `translateKernelObject` in
   [`cp/admission.go` L151](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/admission.go#L151).
3. **Add a step.** Extend the `CASE` in `timeline.sql` with one more locale
   from `SELECT DISTINCT Locale FROM "akita$location"`, for example a CU's
   work-group completion. Rerun and see where it lands.
4. **Daisen.** Open the trace with `--daisen`. Find the CommandProcessor and
   the XCD HWS components, and match their bars to steps 2–8.
5. **On a GPU:** run `bin/timeline_hw -n 10`. Is the first launch slower? Then
   run it under `rocprofv3 --kernel-trace` and compare the profiler's kernel
   durations with the `gpu_start->end` column.
6. **What does the CP's `kernel_time` count?** Find the tracer the reporter
   attaches to the CP (search `kernelTimeTracer` in `mgpusim/amd/samples/sample/`)
   and the task kind it filters on. Which steps of the table above fall inside
   it?

---

## 6. Support documentation

**Specifications**

- HSA Foundation, [*HSA Platform System Architecture Specification 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-SysArch-1.2.pdf):
  - §2.7 HSA system timestamp, p. 17;
  - §2.8.3 Queue mechanics (the CP may start before the doorbell), p. 20;
  - §2.9.2 Packet process flow (launch, active and completion phases), p. 26.
- HSA Foundation, [*HSA Runtime Programmer's Reference Manual 1.2*](https://hsafoundation.com/wp-content/uploads/2021/02/HSA-Runtime-1.2.pdf):
  - §1.2.3 Signals and packet launch, p. 18;
  - §2.4 Signals, p. 44.

**Tools**

- AMD, [*Using rocprofv3*](https://rocm.docs.amd.com/projects/rocprofiler-sdk/en/latest/how-to/using-rocprofv3.html): see the [`--kernel-trace`](https://rocm.docs.amd.com/projects/rocprofiler-sdk/en/latest/how-to/using-rocprofv3.html#kernel-trace) and [`--hsa-trace`](https://rocm.docs.amd.com/projects/rocprofiler-sdk/en/latest/how-to/using-rocprofv3.html#hsa-trace) sections.
- Akita v5.7.3:
  - [task-tracing tutorial](https://github.com/sarchlab/akita/blob/v5.7.3/doc/tutorial/hooks/04_task_tracing.md);
  - [`sim/tasks` README](https://github.com/sarchlab/akita/blob/v5.7.3/sim/tasks/README.md) (task contracts);
  - [`dbtracer.go`](https://github.com/sarchlab/akita/blob/v5.7.3/sim/tasks/tracing/dbtracer.go), which writes `akita$trace`.
- [Root README of this repo, §10](../../../../README.md#10-tools-for-low-level-study): installing and starting Daisen.

**Source code** (pinned)

- ROCm `hsa_ext_amd.h` at `rocm-systems@edd3abd5`:
  - [`hsa_amd_profiling_dispatch_time_t` L1321](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h#L1321);
  - [`hsa_amd_profiling_set_profiler_enabled` L1366](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h#L1366);
  - [`hsa_amd_profiling_get_dispatch_time` L1455](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa_ext_amd.h#L1455).
- ROCm `hsa.h`: [`HSA_SYSTEM_INFO_TIMESTAMP_FREQUENCY` L479](https://github.com/ROCm/rocm-systems/blob/edd3abd5480d61f9cd0590c22311f6f52fcdbaa8/projects/rocr-runtime/runtime/hsa-runtime/inc/hsa.h#L479).
- MGPUSim at `dbe4b3dd`:
  - [`amd/samples/empty_kernel`](https://github.com/sarchlab/mgpusim/tree/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/samples/empty_kernel), the program `run.sh` runs;
  - [`timing/cp/aql.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/aql.go#L99), steps 3–4;
  - [`timing/cp/admission.go`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/amd/timing/cp/admission.go#L151), step 5;
  - [`docs/cdna-hws.md`](https://github.com/sarchlab/mgpusim/blob/dbe4b3ddfebadebcc9172969b274478220d1b398/docs/cdna-hws.md), steps 6–7: XCDs, the HWS and ACEs, and the start of Module 2.

**In this repo**

- [Example 02](../02_doorbell_sniffer/README.md): the same steps 1–4 seen through port hooks.
- [Module 1 README §4](../../README.md#4-mgpusim-the-same-launch-in-the-simulator): the simulator's launch path, file by file.
