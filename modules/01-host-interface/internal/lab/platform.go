package lab

import (
	"fmt"

	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/mgpusim/v5/amd/arch"
	"github.com/sarchlab/mgpusim/v5/amd/benchmarks/microbench/emptykernel"
	gpuruntime "github.com/sarchlab/mgpusim/v5/amd/runtime"
	"github.com/sarchlab/mgpusim/v5/amd/samples/runner"
	"github.com/sarchlab/mgpusim/v5/amd/samples/runner/timingconfig"
)

// Queue configures the AQL queue of the simulated MI300X
// (timingconfig.Builder.WithAQLQueue in mgpusim/amd/samples/runner/timingconfig).
type Queue struct {
	Slots    int  // packets in the ring; 0 selects direct submission (no ring)
	Prefetch int  // packets the CP may fetch ahead of dispatch (1..Slots)
	HostRing bool // ring in host memory, fetched over PCIe, instead of device HBM
}

// DefaultQueue is MGPUSim's default: a 64-slot ring in HBM, 4 packets of read-ahead.
var DefaultQueue = Queue{Slots: 64, Prefetch: 4}

// DirectQueue disables the ring: each launch message carries its packet.
var DirectQueue = Queue{}

func (q Queue) String() string {
	if q.Slots == 0 {
		return "direct (no ring)"
	}
	where := "device HBM"
	if q.HostRing {
		where = "host memory"
	}
	return fmt.Sprintf("%d slots, prefetch %d, ring in %s", q.Slots, q.Prefetch, where)
}

// Build creates a timing simulation of one MI300X with the given AQL queue.
// It creates no files: pass the simulation to RunEmpty, which terminates it.
func Build(q Queue) (*sim.Simulation, *gpuruntime.Runtime) {
	s := sim.MakeBuilder().WithoutSourceRecording().Build()
	rt := timingconfig.MakeBuilder().
		WithSimulation(s).
		WithGPUType("mi300x").
		WithAQLQueue(q.Slots, q.Prefetch, q.HostRing).
		Build()
	return s, rt
}

// Empty configures MGPUSim's empty-kernel microbenchmark
// (mgpusim/amd/benchmarks/microbench/emptykernel): a kernel that does nothing,
// so every nanosecond is launch path.
type Empty struct {
	Launches  int    // kernels launched on the same queue
	SyncMode  string // "each": wait for every kernel; "end": launch all, then wait
	NumBlocks int    // work-groups per kernel
	BlockSize int    // work-items per work-group
}

// RunEmpty runs the empty kernel to completion and terminates the simulation.
func RunEmpty(s *sim.Simulation, rt *gpuruntime.Runtime, e Empty) error {
	b := emptykernel.NewBenchmark(rt)
	b.LaunchCount = max(e.Launches, 1)
	b.SyncMode = e.SyncMode
	if b.SyncMode == "" {
		b.SyncMode = "each"
	}
	b.NumBlocks = max(e.NumBlocks, 1)
	b.BlockSize = max(e.BlockSize, 1)
	b.Arch = arch.CDNA3
	b.SelectGPU([]int{1})

	r := runner.New(s, rt)
	r.AddBenchmark(b)
	if err := s.Initialize(); err != nil {
		return err
	}
	if err := r.Run(); err != nil {
		return err
	}
	return s.Terminate()
}

// NowNS is the current simulated time in nanoseconds.
func NowNS(s *sim.Simulation) float64 { return float64(s.Engine().CurrentTime()) / 1000 }
