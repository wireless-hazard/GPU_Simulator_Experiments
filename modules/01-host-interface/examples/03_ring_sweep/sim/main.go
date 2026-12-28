// Command ring_sweep measures how the AQL ring's capacity, the command
// processor's read-ahead and the ring's location change launch throughput.
//
// It submits N empty kernels back to back on one queue (sync "end": the host
// does not wait between launches) and records when each kernel completes.
// The ring is the producer/consumer buffer between host and GPU:
//
//   - slots: how many packets the host may publish before it must wait for
//     completions (MGPUSim: driver.blocked() in mgpusim/amd/driver/driver.go).
//   - prefetch: how many published packets the CP fetches ahead of dispatch
//     (mgpusim/amd/timing/cp/aql.go, fetchPacket).
//   - location: ring in device HBM, or in host memory fetched over PCIe.
//
//	go run ./examples/03_ring_sweep/sim
//	go run ./examples/03_ring_sweep/sim -n 128 -slots 1,4,16 -prefetch 1,2,4
//
// The C version (../hw/ring_sweep.c) runs the same back-to-back launches on a
// real GPU, with the producer-side wait written out explicitly.
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gpusim-experiments/modules/01-host-interface/internal/lab"

	"github.com/sarchlab/mgpusim/v5/amd/protocol"
	gpuruntime "github.com/sarchlab/mgpusim/v5/amd/runtime"
)

var (
	nFlag        = flag.Int("n", 64, "Kernels launched back to back.")
	slotsFlag    = flag.String("slots", "1,2,4,8,64", "Ring sizes to try (packets).")
	prefetchFlag = flag.String("prefetch", "1,4", "CP read-ahead depths to try (skipped when > slots).")
	hostFlag     = flag.Bool("host", true, "Also run every configuration with the ring in host memory.")
	blocksFlag   = flag.Int("blocks", 1, "Work-groups per kernel.")
)

type result struct {
	q        lab.Queue
	total    float64 // first enqueue to last completion
	produce  float64 // mean time between launch requests leaving the driver (producer rate)
	complete float64 // mean time between kernel completions (consumer rate)
}

func main() {
	flag.Parse()
	var configs []lab.Queue
	locations := []bool{false}
	if *hostFlag {
		locations = append(locations, true)
	}
	for _, host := range locations {
		for _, slots := range list(*slotsFlag) {
			for _, pf := range list(*prefetchFlag) {
				if pf <= slots {
					configs = append(configs, lab.Queue{Slots: slots, Prefetch: pf, HostRing: host})
				}
			}
		}
	}
	configs = append(configs, lab.DirectQueue)

	fmt.Printf("MI300X, %d empty kernels (%d work-group each) launched back to back\n\n", *nFlag, *blocksFlag)
	fmt.Println("                            total   ns/launch  ns between  ns between   speedup")
	fmt.Println("ring     slots  prefetch     us                doorbells   completions  vs direct")
	var results []result
	for _, q := range configs {
		fmt.Fprintf(os.Stderr, "running %s ...\n", q)
		results = append(results, run(q))
	}
	direct := results[len(results)-1].total
	for _, r := range results {
		where := "HBM"
		if r.q.HostRing {
			where = "host"
		}
		slots, pf := fmt.Sprint(r.q.Slots), fmt.Sprint(r.q.Prefetch)
		if r.q.Slots == 0 {
			where, slots, pf = "direct", "-", "-"
		}
		fmt.Printf("%-7s  %5s  %8s  %7.2f  %9.1f  %10.1f  %11.1f  %8.2fx\n",
			where, slots, pf, r.total/1000, r.total/float64(*nFlag), r.produce, r.complete, direct/r.total)
	}
}

func run(q lab.Queue) result {
	s, rt := lab.Build(q)
	sn := lab.NewSniffer(s)
	sn.AttachRuntime(rt)
	if err := sn.AttachPorts("Driver.GPU"); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if err := lab.RunEmpty(s, rt, lab.Empty{Launches: *nFlag, SyncMode: "end",
		NumBlocks: *blocksFlag, BlockSize: 64}); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	first, last := -1.0, 0.0
	var done, sent []float64
	for _, e := range sn.Events {
		if req, ok := e.Msg.Payload.(protocol.LaunchKernelReq); ok && e.Dir == "send" && !req.InternalCopy {
			sent = append(sent, e.NS)
		}
		switch e.Item.(type) {
		case *gpuruntime.KernelLaunch:
			if first < 0 {
				first = e.NS
			}
		case gpuruntime.KernelCompletion:
			done = append(done, e.NS)
			last = e.NS
		}
	}
	return result{q: q, total: last - first, produce: meanGap(sent), complete: meanGap(done)}
}

func meanGap(ts []float64) float64 {
	if len(ts) < 2 {
		return 0
	}
	return (ts[len(ts)-1] - ts[0]) / float64(len(ts)-1)
}

func list(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ",") {
		v, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || v < 1 {
			fmt.Fprintf(os.Stderr, "error: bad list %q\n", s)
			os.Exit(1)
		}
		out = append(out, v)
	}
	return out
}
