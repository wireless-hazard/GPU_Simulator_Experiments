// Command vector_scale runs kernels/vector_scale on a simulated AMD GPU.
//
//	go run . -verify                                   # functional emulation
//	go run . -timing -verify -disable-rtm -metric-file-name=vs   # MI300X timing
//
// Run with -h for the shared MGPUSIM flags (-gpu, -arch, -report-all, ...).
package main

import (
	"flag"

	"github.com/sarchlab/mgpusim/v5/amd/samples/runner"
	"github.com/sarchlab/mgpusim/v5/amd/samples/sample"
)

var (
	nFlag     = flag.Uint("n", 1<<16, "Number of vector elements.")
	scaleFlag = flag.Float64("scale", 2.5, "Scale factor a in out[i] = a * in[i].")
	wgFlag    = flag.Uint("wg", 256, "Work-group size (threads per block).")
	hsacoFlag = flag.String("hsaco", "",
		"Load the kernel from this .hsaco file instead of the embedded copy.")
)

func main() {
	flag.Parse()

	config := sample.ParseConfig()
	simulation, runtime, finish := config.Build()
	r := runner.New(simulation, runtime)

	b := NewBenchmark(runtime, *hsacoFlag)
	b.N = uint32(*nFlag)
	b.Scale = float32(*scaleFlag)
	b.GroupSize = uint16(*wgFlag)

	config.Configure(b)
	r.AddBenchmark(b)

	if err := simulation.Initialize(); err != nil {
		panic(err)
	}
	if err := r.Run(); err != nil {
		panic(err)
	}
	if err := finish(); err != nil {
		panic(err)
	}
}
