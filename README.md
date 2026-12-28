# GPU Simulator Experiments

A workspace for studying the low-level architecture of AMD GPUs with
[MGPUSim](https://github.com/sarchlab/mgpusim). The path covered here starts
with a HIP kernel, compiles it to a real gfx942 (MI300X / CDNA3) code object,
runs it in MGPUSim as functional emulation and as cycle-level timing
simulation, and then inspects the ISA, metrics and traces.

**No AMD GPU is required.** The kernel compiler is a self-contained ROCm
tarball and the GPU is simulated.

```
kernels/<name>/<name>.cpp  --(ROCm 10.2.0 clang, gfx942)-->  <name>.hsaco
                                                                  |
experiments/<name>/ (Go host program, embeds the .hsaco)  <-------+
        |
        +--> MGPUSim:  emulation (functional)  |  -timing (MI300X model)
                 --> metrics .sqlite3, ISA trace, Daisen visual trace
```

## Contents

1. [Repository layout](#1-repository-layout)
2. [Host requirements](#2-host-requirements)
3. [Install Go 1.27 (64-bit)](#3-install-go-127-64-bit)
4. [Install ROCm 10.2.0 (kernel compiler)](#4-install-rocm-1020-kernel-compiler)
5. [Clone and load the environment](#5-clone-and-load-the-environment)
6. [Run a stock MGPUSim sample](#6-run-a-stock-mgpusim-sample)
7. [Read the results](#7-read-the-results)
8. [Rebuild a stock MGPUSim kernel](#8-rebuild-a-stock-mgpusim-kernel)
9. [Your own kernel, end to end](#9-your-own-kernel-end-to-end)
10. [Tools for low-level study](#10-tools-for-low-level-study)
11. [Changing the simulated hardware](#11-changing-the-simulated-hardware)
12. [Troubleshooting](#12-troubleshooting)
13. [References](#13-references)

---

## 1. Repository layout

| Path | What it is |
| --- | --- |
| `mgpusim/` | MGPUSim as a git submodule, pinned to a known commit (`dbe4b3dd`, Dec 28 2026). |
| `env.sh` | Source it in every shell. Sets `PATH`, `ROCM_PATH`, `GOTOOLCHAIN`. |
| `scripts/check_env.sh` | Verifies Go, ROCm, clang and the other tools. |
| `kernels/vector_scale/` | Example HIP kernel and a Makefile that builds it for gfx942. |
| `experiments/vector_scale/` | Go host program that runs that kernel in MGPUSim. |

## 2. Host requirements

This guide was tested on:

- Ubuntu 22.04.5, x86_64, glibc 2.35 (12 cores, 16 GB RAM).
- No discrete GPU (Intel iGPU only). The simulator does not use the GPU.
- About 10 GB of free disk: the ROCm tarball is 4 GB and unpacks to more.

Base packages: `git`, `make`, `g++`, `curl` and `sqlite3`. You also need the
C++ standard library headers for the **newest** GCC on the machine (see
[Troubleshooting](#hip-compile-fails-could-not-find-standard-c-header-cmath)):

```sh
sudo apt-get install -y git make g++ curl sqlite3
# If gcc-12 is installed (check: ls /usr/lib/gcc/x86_64-linux-gnu/), also:
sudo apt-get install -y libstdc++-12-dev
```

## 3. Install Go 1.27 (64-bit)

MGPUSim's `go.mod` requires **Go 1.27 or newer**, and it must be the
**64-bit** (`linux/amd64`) build. Check what you have:

```sh
go version     # needs: go1.27.x linux/amd64
```

> On this machine the preinstalled Go was `go1.23.2 linux/386`, a 32-bit
> build. It cannot build MGPUSim, and the 32-bit address space is far too
> small for the simulator anyway. Replace it.

Install Go 1.27.5 system-wide. Take the version and checksum from
<https://go.dev/dl/>:

```sh
mkdir -p ~/Downloads/mgpusim-setup && cd ~/Downloads/mgpusim-setup
curl -fLO https://go.dev/dl/go1.27.5.linux-amd64.tar.gz
echo '174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91  go1.27.5.linux-amd64.tar.gz' | sha256sum -c -

sudo rm -rf /usr/local/go
sudo tar -C /usr/local -xzf go1.27.5.linux-amd64.tar.gz
/usr/local/go/bin/go version   # go version go1.27.5 linux/amd64
```

## 4. Install ROCm 10.2.0 (kernel compiler)

You only need ROCm to **compile** kernels. Running the precompiled kernels that
ship with MGPUSim needs Go alone.

MGPUSim pins **ROCm 10.2.0**: AMD Clang 24.0.0git, revision
`bdc35841c97ff51400273b91d7bc05c96e19c2d9`. That is the compiler used to
build its checked-in gfx942 kernels and to collect the MI300X reference data
for timing calibration. Its build script (`mgpusim/amd/benchmarks/build-gfx942.sh`)
refuses any other version. Use the TheRock tarball for the gfx94X family
(MI300X / MI300A / MI325X). It needs no package manager and no driver.

```sh
cd ~/Downloads/mgpusim-setup
curl -fLO https://stable.repo.amd.com/rocm/core/tarball/therock-dist-linux-gfx94X-dcgpu-10.2.0.tar.gz
# 4,051,235,434 bytes. AMD publishes no checksum; the file used here had
# sha256 b1bb673ca6c539167f8f0c698087cea06ab8765717a640eb9ca15be15ae7693d

# The archive has no top-level folder, so extract it straight into place:
sudo mkdir -p /opt/rocm/core-10.2
sudo tar -xzf therock-dist-linux-gfx94X-dcgpu-10.2.0.tar.gz -C /opt/rocm/core-10.2

cat /opt/rocm/core-10.2/.info/version                 # 10.2.0
/opt/rocm/core-10.2/lib/llvm/bin/clang++ --version    # AMD clang version 24.0.0git (... bdc35841...)
```

To simulate an **MI355X** (CDNA4, gfx950) with your own kernels, also install
`therock-dist-linux-gfx950-dcgpu-10.2.0.tar.gz` from the same URL prefix.

## 5. Clone and load the environment

```sh
git clone --recurse-submodules <this-repo-url> GPU_Simulator_Experiments
cd GPU_Simulator_Experiments
# Already cloned without the submodule?  git submodule update --init

source env.sh          # do this in every new shell
scripts/check_env.sh   # every line should say [ OK ]
```

`env.sh` does the following:

- Puts `/usr/local/go/bin` first on `PATH`.
- Exports `ROCM_PATH=/opt/rocm/core-10.2`. Override it before sourcing if
  ROCm lives elsewhere.
- *Appends* `$ROCM_PATH/bin` to `PATH`, so ROCm's clang does not shadow the
  system clang. Use `$ROCM_LLVM/clang++` when you mean AMD's compiler.
- Sets `GOTOOLCHAIN=local`. Go then fails loudly if it is too old, instead of
  silently downloading another toolchain.

Build the simulator once (about 45 s the first time) to fetch the
dependencies:

```sh
cd mgpusim && go build ./... && cd ..
```

## 6. Run a stock MGPUSim sample

Every sample in `mgpusim/amd/samples/` embeds a prebuilt kernel. Start with
the FIR filter:

```sh
cd mgpusim

# Functional emulation: executes every instruction, no timing (~1 s)
go run ./amd/samples/fir -verify -disable-rtm

# Timing simulation on the default MI300X model (~2 s)
go run ./amd/samples/fir -timing -verify -disable-rtm -metric-file-name=fir
```

Both commands print `... fir.go:318: Passed!`. That means the GPU result
matched the CPU reference.

Flags every sample accepts (`-h` lists them all):

| Flag | Effect |
| --- | --- |
| *(none)* / `-timing` | Functional emulation / cycle-level timing simulation. |
| `-verify` | Compare GPU output with a CPU reference. |
| `-gpu=mi300x\|mi355x\|r9nano\|waferscale` | Timing platform. Default `mi300x`. |
| `-arch=cdna3\|cdna4\|gcn3` | ISA (`gfx942`/`gfx950` are aliases). Inferred from `-gpu`. |
| `-gpus=1,2` / `-unified-gpus=1-4` | Multi-GPU runs. |
| `-metric-file-name=<name>` | Write results to `<name>.sqlite3`. The default is `akita_sim_<id>.sqlite3`. |
| `-disable-rtm` | Do not start the AkitaRTM web monitor ([§10](#10-tools-for-low-level-study)). |
| `-parallel` | Parallel simulation engine. |
| `-report-all` | Record instruction, CPI, cache, TLB, DRAM and RDMA statistics. |

A device and its ISA must match: MI300X is CDNA3/gfx942 and MI355X is
CDNA4/gfx950. R9 Nano (GCN3) is deprecated upstream.

## 7. Read the results

Timing runs write a SQLite file with a `mgpusim_metrics` table that has the
columns `Location`, `What`, `Value` and `Unit`:

```sh
sqlite3 -readonly -header -column fir.sqlite3 "
  SELECT Location, What, round(Value * 1e6, 3) AS time_us
  FROM mgpusim_metrics WHERE What = 'kernel_time';"
```

```
Location                 What         time_us
-----------------------  -----------  -------
Driver                   kernel_time  5.689
GPU[1].CommandProcessor  kernel_time  4.021
```

The `Driver` row is the kernel busy time seen by the host, across all GPUs.
`GPU[n].CommandProcessor` is the busy time of each GPU. Add `-report-all` to
also record per-component statistics. With that flag, the `What` column has
values such as `cu_CPI`, `simd_CPI`, `CPIStack.total`, `cu_inst_count`,
`read-hit`/`read-miss` (per cache), `req_average_latency`,
`l1v_tlb_transactions` and `busy_time`:

```sh
sqlite3 -readonly all.sqlite3 "SELECT What, COUNT(*) FROM mgpusim_metrics GROUP BY What ORDER BY 2 DESC;"
sqlite3 -readonly -header -column all.sqlite3 "SELECT Location, Value FROM mgpusim_metrics WHERE What='cu_CPI' AND Value>0 LIMIT 10;"
```

The [SQLite Viewer](https://marketplace.visualstudio.com/items?itemName=qwtel.sqlite-viewer)
VS Code extension can also open these files.

## 8. Rebuild a stock MGPUSim kernel

Each native benchmark has a `native/` directory with the HIP source and a
Makefile that includes `mgpusim/amd/benchmarks/gfx942.mk`. Use it to check
that your toolchain matches upstream. The following command writes the
result outside the submodule, so the checked-in file stays untouched:

```sh
cd mgpusim
amd/benchmarks/build-gfx942.sh amd/benchmarks/amdappsdk/vectoradd/native/vectoradd.cpp /tmp/vectoradd.hsaco
cmp /tmp/vectoradd.hsaco amd/benchmarks/amdappsdk/vectoradd/native/vectoradd.hsaco && echo IDENTICAL
```

With ROCm 10.2.0 the output is **byte-identical** to the checked-in object
(sha256 `3321b79c…5dc7`), so this toolchain reproduces upstream exactly.

The Makefile targets work too (`make -C <dir>/native ROCM_PATH=$ROCM_PATH`):
`all` builds the `.hsaco`, `regen-disasm` refreshes the `.disasm` listing,
and `update-embedded` copies the object into the place the Go sample embeds
it from. **These overwrite files tracked by the submodule.** Use them only
when you change a stock kernel on purpose, ideally in a fork
([§11](#11-changing-the-simulated-hardware)). Large kernels such as
`code_fetch_latency` need `ulimit -s unlimited` before building. The
upstream guide is [`mgpusim/docs/gfx942-kernel-build.md`](mgpusim/docs/gfx942-kernel-build.md).

## 9. Your own kernel, end to end

The `vector_scale` example (`out[i] = a * in[i]`) is the template to copy for
new kernels.

### 9.1 Write the kernel: `kernels/vector_scale/vector_scale.cpp`

```cpp
#include <hip/hip_runtime.h>
extern "C" __global__ void vector_scale(float *out, const float *in, float a, unsigned int n) {
    unsigned int i = blockIdx.x * blockDim.x + threadIdx.x;
    if (i < n) out[i] = a * in[i];
}
```

Only device code is compiled: there is no `main` and no `hipMalloc`, because
the Go program in step 9.4 is the host. `extern "C"` keeps the symbol name
unmangled (`vector_scale` rather than `_Z12vector_scalePfPKffj`).

### 9.2 Compile it to a gfx942 code object

```sh
source env.sh
make -C kernels/vector_scale            # -> vector_scale.hsaco (linked gfx942 ELF)
make -C kernels/vector_scale disasm     # -> vector_scale.disasm
make -C kernels/vector_scale notes      # AMDGPU metadata (kernarg layout, register use)
make -C kernels/vector_scale install    # copy .hsaco into experiments/vector_scale/
```

The Makefile calls MGPUSim's own `build-gfx942.sh`, so the flags match the
calibrated kernels: `-O3`, device-only compilation, unbundling, and a check
that the output is a linked gfx942 ELF. Pass extra flags with
`make HIP_FLAGS="..."`.

### 9.3 Read the ISA and the metadata

`vector_scale.disasm` is the real CDNA3 machine code that MGPUSim executes
(shown here with comments added):

```
s_load_dword s3, s[0:1], 0x24         ; hidden_group_size_x (kernarg+0x24)  -> blockDim.x
s_load_dwordx2 s[4:5], s[0:1], 0x10   ; a, n
s_waitcnt lgkmcnt(0)
s_and_b32 s3, s3, 0xffff
s_mul_i32 s2, s2, s3                  ; blockIdx.x (s2) * blockDim.x
v_add_u32_e32 v0, s2, v0              ; + threadIdx.x (v0)
v_cmp_gt_u32_e32 vcc, s5, v0          ; i < n
s_and_saveexec_b64 s[2:3], vcc        ; mask off out-of-range lanes (EXEC)
s_cbranch_execz L0
s_load_dwordx4 s[0:3], s[0:1], 0x0    ; out, in pointers
...
global_load_dword v2, v[2:3], off
v_mul_f32_e32 v2, s4, v2
global_store_dword v[0:1], v2, off
L0: s_endpgm
```

This shows the parts of the hardware the kernel touches: the scalar unit
(SGPRs and `s_*` instructions), the vector unit with its 64-lane wavefront
(VGPRs and `v_*`), the EXEC mask for divergence, and the `s_waitcnt` counters.
`make notes` prints the metadata the host must follow (condensed here):

```
.args: out@0 (8B)  in@8 (8B)  a@16 (4B)  n@20 (4B)
       hidden_block_count_x@24 .. hidden_remainder_z@46,
       hidden_global_offset_x@64 .. hidden_grid_dims@88
.kernarg_segment_size: 280   .sgpr_count: 12   .vgpr_count: 4   .wavefront_size: 64
```

### 9.4 Write the host program: `experiments/vector_scale/`

On gfx942, HIP kernels read `blockDim` and related values from **hidden
kernel arguments** that follow the explicit ones. The Go struct passed to the
launch must reproduce the layout from `make notes` exactly:

```go
type kernelArgs struct {
    Out, In gpuruntime.Ptr                     // 0, 8
    A       float32                            // 16
    N       uint32                             // 20
    Launch  benchmarks.GFX942LaunchDimensions  // 24..47: block counts, group sizes, remainders
    Padding [16]byte                           // 48..63
    GlobalOffset [3]int64                      // 64..87
    GridDims     uint16                        // 88
}
```

`benchmark.go` implements the `benchmarks.Benchmark` interface with the same
pattern as `mgpusim/amd/benchmarks/amdappsdk/vectoradd/`:

- A `State` struct holding all fields, exported so that MGPUSim can checkpoint them.
- `Step()`, which advances one phase per call: allocate and upload, then
  launch, then download, then verify.
- `insts.LoadKernelCodeObjectFromBytes(hsaco, "vector_scale")`, with the
  `.hsaco` embedded through `//go:embed`.

`main.go` is the standard harness: `sample.ParseConfig()`, `config.Build()`,
`runner.New` and `r.Run()`. As a result, every flag from §6 works. `go.mod`
points at the submodule:

```
replace github.com/sarchlab/mgpusim/v5 => ../../mgpusim
```

### 9.5 Run it

```sh
cd experiments/vector_scale
go run . -verify -disable-rtm                                  # emulation
go run . -timing -verify -disable-rtm -metric-file-name=vs     # MI300X timing
sqlite3 -readonly -header -column vs.sqlite3 \
  "SELECT Location, round(Value*1e6,3) AS us FROM mgpusim_metrics WHERE What='kernel_time';"
```

```
benchmark.go:150: Passed!
Location                 us
-----------------------  -----
Driver                   3.7
GPU[1].CommandProcessor  1.843
```

The experiment has its own flags: `-n` (elements, default 65536), `-scale`
and `-wg` (work-group size, default 256). It also accepts `-hsaco <file>` to
load a freshly built object without re-embedding it, which is handy while
iterating:

```sh
make -C ../../kernels/vector_scale && go run . -timing -verify -disable-rtm \
  -hsaco ../../kernels/vector_scale/vector_scale.hsaco
```

### 9.6 Make a new experiment

1. `cp -r kernels/vector_scale kernels/<name>` and
   `cp -r experiments/vector_scale experiments/<name>`.
2. Rename the source, then change `NAME` in the Makefile, `kernelName` and the
   `//go:embed` file in `benchmark.go`, and the module name in `go.mod`.
3. Write the kernel and run `make -C kernels/<name> install notes`.
4. Rewrite `kernelArgs` from the notes output. Then update `setup`, `launch`
   and `verify`.

## 10. Tools for low-level study

| Goal | How |
| --- | --- |
| **Instruction-by-instruction register state** | Emulation with `-debug-isa`. Writes `isa_GPU[1].CU.debug`, a JSON array with one entry per executed instruction per wavefront: `Inst`, PC, EXEC, VCC, SCC, all SGPRs, all VGPRs. Use a small `-n` (the file grows fast). |
| **Per-component statistics** | `-timing -report-all` ([§7](#7-read-the-results)). Also `-report-cpi-stack` and `-report-busy-time` on their own. |
| **Visual timeline of every request** | `-timing -trace-vis -metric-file-name=trace` puts the trace tables (`akita$trace`, …) into `trace.sqlite3`. Open it with **Daisen** (below). Tracing makes the run much slower. |
| **Live monitoring of long runs** | Leave out `-disable-rtm`. AkitaRTM prints a localhost URL (random port; set it with `-akitartm-port=<port>`). From there you can watch progress, inspect component buffers and pause the simulation. |
| **The ISA reference** | `mgpusim/docs/amd-instinct-mi300-cdna3-instruction-set-architecture.pdf` (CDNA3) and `gcn3-instruction-set-architecture.pdf`. |
| **Hardware design notes** | `mgpusim/docs/mi300x-*.md` (CU issue, vector memory, L2, atomics) and `amd-wave-clock.md`. |
| **Microbenchmarks to copy** | `mgpusim/amd/benchmarks/microbench/` and `mgpusim/amd/samples/` (latency, bandwidth, cache, TLB, instruction issue). |

Install and run Daisen, the trace viewer from Akita:

```sh
# Run outside any Go module directory. The version matches mgpusim/go.mod.
(cd ~ && go install github.com/sarchlab/akita/v5/daisen/cmd/daisen@v5.7.3)
~/go/bin/daisen -sqlite trace.sqlite3 -open      # serves http://localhost:3001
```

> In MGPUSim v5, `-trace-vis-db-file`, `-trace-vis-start/-end`, `-trace-mem`
> and `-max-inst` are still listed by `-h` but **do nothing** (see
> `mgpusim/docs/akita5_porting_notes.md`). Use `-metric-file-name` to name the
> trace file.

## 11. Changing the simulated hardware

- **Parameters only** (CU count, cache sizes, latencies): build the platform
  yourself with `timingconfig.MakeBuilder()` from
  `mgpusim/amd/samples/runner/timingconfig/` instead of `config.Build()`, and
  pass the runtime it returns to `runner.New`.
- **Components or timing models** (scheduler, caches, TLB): edit the code in
  `mgpusim/`. Every experiment picks up the changes through the `replace`
  directive. To keep the changes, fork `sarchlab/mgpusim`, then point the
  submodule at your fork
  (`git submodule set-url mgpusim git@github.com:<you>/mgpusim.git`) and commit
  on a branch there.
- **Akita itself**: clone it next to the repo and run
  `go mod edit -replace github.com/sarchlab/akita/v5=../akita` in the module
  you build.
- Upstream guide: [`mgpusim/docs/writing-experiments.md`](mgpusim/docs/writing-experiments.md).

Updating the pinned simulator:

```sh
git -C mgpusim fetch && git -C mgpusim checkout <commit>
git add mgpusim && git commit -m "Bump mgpusim"
```

After a bump, check `mgpusim/docs/gfx942-kernel-build.md` in case the pinned
ROCm version changed.

## 12. Troubleshooting

#### `go: go.mod requires go >= 1.27.0 (running go 1.23.2; GOTOOLCHAIN=local)`
The Go on `PATH` is too old. Install it as in [§3](#3-install-go-127-64-bit)
and make sure `which go` is `/usr/local/go/bin/go` (`source env.sh`).

#### `go version` says `linux/386`
That is a 32-bit Go build. Replace it with the `linux-amd64` tarball.

#### HIP compile fails: `Could not find standard C++ header 'cmath'`
AMD clang uses the **newest** GCC under `/usr/lib/gcc/x86_64-linux-gnu/`.
On Ubuntu 22.04 that is often GCC 12, whose runtime is installed but whose
C++ headers are not (only `/usr/include/c++/11` exists). You also see the
warning `future releases of the clang compiler will prefer GCC installations
containing libstdc++ ...`. You can fix it either way:

```sh
sudo apt-get install -y libstdc++-12-dev        # permanent fix
# or, per build, point clang at GCC 11:
make -C kernels/vector_scale HIP_FLAGS=--gcc-install-dir=/usr/lib/gcc/x86_64-linux-gnu/11
```

`scripts/check_env.sh` detects this case and prints the fix.

#### `ROCM_PATH must point to a ROCm 10.2.0 installation`
Run `source env.sh`, or export `ROCM_PATH` to wherever you extracted the
tarball, and check that `$ROCM_PATH/.info/version` contains `10.2.0`.

#### Wrong results or a hang with your own kernel
Almost always the kernel-argument struct is wrong. Compare it field by field
with `make notes`, including the hidden arguments. Run in emulation first, with
`-verify` and a small `-n`, then try `-debug-isa`.

#### Compiler crash on a very large kernel
Run `ulimit -s unlimited` before building.

#### AkitaRTM port already in use, or you don't want the web monitor
Use `-akitartm-port=<port>` or `-disable-rtm`.

## 13. References

- MGPUSim: <https://github.com/sarchlab/mgpusim>. See the upstream docs in `mgpusim/docs/`.
- Akita framework, AkitaRTM and Daisen: <https://github.com/sarchlab/akita>
- MGPUSim calibration report: <https://sarchlab-calibration-report.netlify.app/?project=mgpusim>
- GPU Benchmarks (hardware-side sources for many kernels): <https://github.com/sarchlab/gpu_benchmarks>
- ROCm 10.2.0 install (tarball): <https://rocm.docs.amd.com/en/docs-10.2.0/install/rocm.html>
- AMDGPU code object and kernel-argument ABI: <https://llvm.org/docs/AMDGPUUsage.html>
- Go downloads: <https://go.dev/dl/>
- Y. Sun et al., *MGPUSim: Enabling Multi-GPU Performance Modeling and
  Optimization*, ISCA 2019. doi:[10.1145/3307650.3322230](https://doi.org/10.1145/3307650.3322230)
