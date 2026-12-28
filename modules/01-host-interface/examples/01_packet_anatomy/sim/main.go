// Command packet_anatomy builds one AQL kernel dispatch packet exactly the way
// MGPUSim's runtime does (mgpusim/amd/runtime/kernel.go, KernelLaunch.packet)
// and prints its 64 bytes field by field. With -decode it decodes any packet
// given as 128 hex digits, e.g. one captured by example 02.
//
//	go run ./examples/01_packet_anatomy/sim
//	go run ./examples/01_packet_anatomy/sim -grid 1024,768,1 -wg 16,16,1 -lds 4096
//	go run ./examples/01_packet_anatomy/sim -decode 020b0100...
//
// The C version (../hw/packet_anatomy.c) takes the same flags and prints the
// same bytes from the real hsa_kernel_dispatch_packet_t.
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gpusim-experiments/modules/01-host-interface/internal/lab"

	"github.com/sarchlab/mgpusim/v5/amd/kernels"
)

var (
	gridFlag    = flag.String("grid", "256,1,1", "Grid size in work-items, x,y,z.")
	wgFlag      = flag.String("wg", "64,1,1", "Work-group size in work-items, x,y,z.")
	ldsFlag     = flag.Uint("lds", 0, "Group (LDS) segment bytes per work-group.")
	privFlag    = flag.Uint("private", 0, "Private segment bytes per work-item.")
	acqFlag     = flag.String("acquire", "agent", "Acquire fence scope: none, agent or system.")
	relFlag     = flag.String("release", "agent", "Release fence scope: none, agent or system.")
	barrierFlag = flag.Bool("barrier", true, "Barrier bit: start only after all earlier packets complete.")
	kobjFlag    = flag.String("kernel-object", "0x7f0000001000", "Kernel descriptor address.")
	kargFlag    = flag.String("kernarg", "0x7f0000002000", "Kernel argument segment address.")
	signalFlag  = flag.String("signal", "1", "Completion signal handle (MGPUSim uses the write index).")
	decodeFlag  = flag.String("decode", "", "Decode this packet (128 hex digits) instead of building one.")
)

func main() {
	flag.Parse()
	if *decodeFlag != "" {
		p, err := lab.DecodeHex(*decodeFlag)
		check(err)
		fmt.Println("decoded from -decode")
		lab.PrintPacket(os.Stdout, lab.Encode(p))
		return
	}

	grid := triple[uint32](*gridFlag)
	group := triple[uint16](*wgFlag)
	acq, err := lab.ParseScope(*acqFlag)
	check(err)
	rel, err := lab.ParseScope(*relFlag)
	check(err)

	// The same steps as KernelLaunch.packet in MGPUSim's runtime.
	header := kernels.OrderedDispatchHeader(acq, rel) // type 2, barrier set, fence scopes
	if !*barrierFlag {
		header &^= 1 << lab.HeaderBarrierShift
	}
	p := kernels.HsaKernelDispatchPacket{
		Header:             header,
		Setup:              lab.Dimensions(grid, group),
		WorkgroupSizeX:     group[0],
		WorkgroupSizeY:     group[1],
		WorkgroupSizeZ:     group[2],
		GridSizeX:          grid[0],
		GridSizeY:          grid[1],
		GridSizeZ:          grid[2],
		PrivateSegmentSize: uint32(*privFlag),
		GroupSegmentSize:   uint32(*ldsFlag),
		KernelObject:       number(*kobjFlag),
		KernargAddress:     number(*kargFlag),
		CompletionSignal:   number(*signalFlag),
	}
	fmt.Println("built from flags")
	lab.PrintPacket(os.Stdout, lab.Encode(p))
}

func triple[T uint16 | uint32](s string) [3]T {
	parts := strings.Split(s, ",")
	if len(parts) != 3 {
		check(fmt.Errorf("want x,y,z, got %q", s))
	}
	var out [3]T
	for i, part := range parts {
		out[i] = T(number(part))
	}
	return out
}

func number(s string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 64)
	check(err)
	return v
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
