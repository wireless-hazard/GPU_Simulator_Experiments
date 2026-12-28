package main

import (
	// Embeds the gfx942 code object built from kernels/vector_scale.
	_ "embed"
	"encoding/binary"
	"fmt"
	"log"
	"os"

	"github.com/sarchlab/mgpusim/v5/amd/benchmarks"
	"github.com/sarchlab/mgpusim/v5/amd/insts"
	gpuruntime "github.com/sarchlab/mgpusim/v5/amd/runtime"
)

// kernelName is the ELF symbol of the kernel (extern "C" keeps it unmangled).
const kernelName = "vector_scale"

// Refresh with: make -C ../../kernels/vector_scale install
//
//go:embed vector_scale.hsaco
var embeddedHSACO []byte

// kernelArgs mirrors the kernarg segment of vector_scale on gfx942.
// Explicit arguments come first, then the implicit ("hidden") arguments the
// HIP compiler appends. Check offsets with: make -C ../../kernels/vector_scale notes
//
//	.args: out@0 (8B), in@8 (8B), a@16 (4B), n@20 (4B),
//	       hidden_block_count_x@24 ... (see GFX942LaunchDimensions)
type kernelArgs struct {
	Out gpuruntime.Ptr // offset 0
	In  gpuruntime.Ptr // offset 8
	A   float32        // offset 16
	N   uint32         // offset 20

	// Hidden arguments, offset 24: block counts, group sizes, remainders.
	// blockDim.x in the kernel is read from GroupSize[0].
	Launch       benchmarks.GFX942LaunchDimensions // offsets 24-47
	Padding      [16]byte                          // offsets 48-63
	GlobalOffset [3]int64                          // offsets 64-87
	GridDims     uint16                            // offset 88
}

// State is everything the benchmark must keep across Step calls. MGPUSIM
// checkpoints it, so all fields are exported.
type State struct {
	benchmarks.Progress

	Readbacks []benchmarks.Readback
	Queue     gpuruntime.CommandQueue
	Context   gpuruntime.Context
	Gpus      []int

	N          uint32
	Scale      float32
	GroupSize  uint16
	HSACOPath  string
	HIn, HOut  []float32
	DIn, DOut  gpuruntime.Ptr
	UnifiedMem bool
}

// Benchmark implements benchmarks.Benchmark for the vector_scale kernel.
type Benchmark struct {
	*State
	benchmarks.Checkpoint[State]
	rt     *gpuruntime.Runtime
	kernel *insts.KernelCodeObject
}

// NewBenchmark creates the workload. hsacoPath may be empty to use the
// embedded kernel, or point at a freshly built .hsaco to skip re-embedding.
func NewBenchmark(rt *gpuruntime.Runtime, hsacoPath string) *Benchmark {
	b := &Benchmark{State: &State{}, rt: rt}
	b.HSACOPath = hsacoPath
	b.Checkpoint = benchmarks.NewCheckpoint(b.State, b.bind)
	b.Context = rt.Init()
	b.loadProgram()
	return b
}

func (b *Benchmark) bind() error { b.loadProgram(); return nil }

func (b *Benchmark) loadProgram() {
	data := embeddedHSACO
	if b.HSACOPath != "" {
		var err error
		if data, err = os.ReadFile(b.HSACOPath); err != nil {
			log.Panic(err)
		}
	}
	b.kernel = insts.LoadKernelCodeObjectFromBytes(data, kernelName)
	if b.kernel == nil {
		log.Panicf("kernel %q not found in code object", kernelName)
	}
}

// SelectGPU is called by sample.Config.Configure with the -gpus selection.
func (b *Benchmark) SelectGPU(gpus []int) { b.Gpus = gpus }

// SetUnifiedMemory is called when -use-unified-memory is given.
func (b *Benchmark) SetUnifiedMemory() { b.UnifiedMem = true }

func (b *Benchmark) setup() {
	b.rt.SelectGPU(b.Context, b.Gpus[0])
	b.Queue = b.rt.CreateCommandQueue(b.Context)

	b.HIn = make([]float32, b.N)
	b.HOut = make([]float32, b.N)
	for i := range b.HIn {
		b.HIn[i] = float32(i)
	}

	bytes := uint64(b.N) * 4
	if b.UnifiedMem {
		b.DIn = b.rt.AllocateUnifiedMemory(b.Context, bytes)
		b.DOut = b.rt.AllocateUnifiedMemory(b.Context, bytes)
	} else {
		b.DIn = b.rt.AllocateMemory(b.Context, bytes)
		b.DOut = b.rt.AllocateMemory(b.Context, bytes)
	}
	b.Upload(b.rt, b.Queue, b.DIn, b.HIn)
}

func (b *Benchmark) launch() {
	// Round the grid up to whole work-groups; the kernel guards i < n.
	g := uint32(b.GroupSize)
	gridX := (b.N + g - 1) / g * g
	grid := [3]uint32{gridX, 1, 1}
	group := [3]uint16{b.GroupSize, 1, 1}

	args := kernelArgs{
		Out:      b.DOut,
		In:       b.DIn,
		A:        b.Scale,
		N:        b.N,
		Launch:   benchmarks.NewGFX942LaunchDimensions(grid, group),
		GridDims: 1,
	}
	b.rt.EnqueueLaunchKernel(b.Queue, b.kernel, grid, group, &args)
	b.Readbacks = append(b.Readbacks, benchmarks.Readback{Source: b.DOut})
}

func (b *Benchmark) verify() error {
	for i, got := range b.HOut {
		if want := b.Scale * b.HIn[i]; got != want {
			return fmt.Errorf("mismatch at %d: want %f, got %f", i, want, got)
		}
	}
	log.Printf("Passed!\n")
	return nil
}

// Step advances the workload one phase. The runner calls it until IsEnded.
func (b *Benchmark) Step() error {
	if err := b.Prepare(); err != nil {
		return err
	}
	if err := b.ReleaseUploads(b.rt); err != nil {
		return err
	}

	switch b.Phase {
	case 0: // allocate and copy input to the GPU
		b.setup()
	case 1: // launch the kernel
		b.launch()
	case 2: // start the copy back to the host
		for i := range b.Readbacks {
			b.Readbacks[i].Buffer = benchmarks.Download(
				b.rt, b.Queue, b.Readbacks[i].Source, binary.Size(b.HOut))
		}
	case 3: // read the result and check it
		for _, rb := range b.Readbacks {
			if err := benchmarks.Read(b.rt, rb.Buffer, b.HOut); err != nil {
				return err
			}
		}
		b.Readbacks = nil
		if b.Verification {
			if err := b.verify(); err != nil {
				return err
			}
		}
		b.Ended = true
	}
	b.Phase++
	return nil
}
