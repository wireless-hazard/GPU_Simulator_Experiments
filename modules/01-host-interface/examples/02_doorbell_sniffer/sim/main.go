// Command doorbell_sniffer launches empty kernels on a simulated MI300X and
// records, like a logic analyzer, every message of the launch path:
//
//	Runtime            BeforeKernelLaunch      host enqueues a kernel; the runtime writes
//	                                           the 64-byte packet into the next ring slot
//	Driver.GPU         send LaunchKernelReq    the doorbell: write index + slot address
//	CP.ToDriver        recv LaunchKernelReq    the doorbell arrives at the command processor
//	CP.ToQueue[0]      send ReadReq (64 B)     the CP fetches the packet from the ring
//	CP.ToQueue[0]      recv DataReadyRsp       the 64 packet bytes arrive and are decoded
//	CP.ToDriver        send LaunchKernelRsp    all work-groups done: completion
//	Driver.GPU         recv LaunchKernelRsp    the host sees the completion
//
//	go run ./examples/02_doorbell_sniffer/sim                    # 3 launches, default ring
//	go run ./examples/02_doorbell_sniffer/sim -n 5 -slots 2      # watch the ring wrap around
//	go run ./examples/02_doorbell_sniffer/sim -host              # ring in host memory (PCIe)
//	go run ./examples/02_doorbell_sniffer/sim -direct            # no ring: packet in the message
//
// The C version (../hw/doorbell.c) performs the same steps on a real GPU with
// the HSA runtime: reserve a write index, write the slot, ring the doorbell.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"gpusim-experiments/modules/01-host-interface/internal/lab"

	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/mgpusim/v5/amd/protocol"
	gpuruntime "github.com/sarchlab/mgpusim/v5/amd/runtime"
)

var (
	nFlag        = flag.Int("n", 3, "Number of kernel launches.")
	slotsFlag    = flag.Int("slots", lab.DefaultQueue.Slots, "AQL ring size in packets.")
	prefetchFlag = flag.Int("prefetch", lab.DefaultQueue.Prefetch, "CP read-ahead in packets (<= slots).")
	hostFlag     = flag.Bool("host", false, "Put the ring in host memory (fetched over PCIe).")
	directFlag   = flag.Bool("direct", false, "Direct submission: no ring, no doorbell.")
	syncFlag     = flag.String("sync", "each", "each: wait for each kernel; end: launch all, then wait.")
	blocksFlag   = flag.Int("blocks", 4, "Work-groups per kernel.")
	wgFlag       = flag.Int("wg", 256, "Work-items per work-group.")
	logFlag      = flag.Bool("log", true, "Print the chronological message log.")
)

const (
	portDriver = "Driver.GPU"
	portCP     = "GPU[1].CommandProcessor.ToDriver"
	portRing   = "GPU[1].CommandProcessor.ToQueue[0]"
)

// launch collects everything seen for one LaunchKernelReq.
type launch struct {
	req                         protocol.LaunchKernelReq
	reqID, readID               uint64
	sent, arrived, read, data   float64
	done, seen                  float64
	packet                      []byte
	hasRead, hasData, completed bool
}

func main() {
	flag.Parse()
	q := lab.Queue{Slots: *slotsFlag, Prefetch: min(*prefetchFlag, *slotsFlag), HostRing: *hostFlag}
	if *directFlag {
		q = lab.DirectQueue
	}

	s, rt := lab.Build(q)
	sn := lab.NewSniffer(s)
	sn.AttachRuntime(rt)
	ports := []string{portDriver, portCP}
	if q.Slots > 0 {
		ports = append(ports, portRing)
	}
	check(sn.AttachPorts(ports...))

	check(lab.RunEmpty(s, rt, lab.Empty{Launches: *nFlag, SyncMode: *syncFlag,
		NumBlocks: *blocksFlag, BlockSize: *wgFlag}))

	fmt.Printf("MI300X, AQL queue: %s; %d empty kernels of %d x %d work-items, sync %s\n\n",
		q, *nFlag, *blocksFlag, *wgFlag, *syncFlag)
	launches := collect(sn.Events)
	if *logFlag {
		printLog(sn.Events)
	}
	printLaunches(launches)
	printFirstPacket(launches)
	if !verify(launches, q) {
		os.Exit(1)
	}
}

// collect matches requests, ring reads and responses by message ID.
func collect(events []lab.Event) []*launch {
	var all []*launch
	byReq := map[uint64]*launch{}
	byRead := map[uint64]*launch{}
	byPA := map[uint64][]*launch{} // launches waiting for a ring read of that slot
	for _, e := range events {
		switch p := e.Msg.Payload.(type) {
		case protocol.LaunchKernelReq:
			if e.Port == portDriver && e.Dir == "send" {
				l := &launch{req: p, reqID: e.Msg.ID, sent: e.NS}
				all = append(all, l)
				byReq[e.Msg.ID] = l
			} else if l := byReq[e.Msg.ID]; l != nil && e.Port == portCP && e.Dir == "recv" {
				l.arrived = e.NS
				if p.Doorbell != 0 {
					byPA[p.PacketPA] = append(byPA[p.PacketPA], l)
				}
			}
		case memprotocol.ReadReq:
			if e.Port == portRing && e.Dir == "send" {
				if w := byPA[p.Address]; len(w) > 0 {
					w[0].readID, w[0].read, w[0].hasRead = e.Msg.ID, e.NS, true
					byRead[e.Msg.ID] = w[0]
					byPA[p.Address] = w[1:]
				}
			}
		case memprotocol.DataReadyRsp:
			if l := byRead[e.Msg.RspTo]; l != nil && e.Port == portRing && e.Dir == "recv" {
				l.data, l.hasData, l.packet = e.NS, true, append([]byte(nil), p.Data...)
			}
		case protocol.LaunchKernelRsp:
			if l := byReq[e.Msg.RspTo]; l != nil {
				if e.Port == portCP && e.Dir == "send" {
					l.done = e.NS
				} else if e.Port == portDriver && e.Dir == "recv" {
					l.seen, l.completed = e.NS, true
				}
			}
		}
	}
	return all
}

func printLog(events []lab.Event) {
	fmt.Println("message log (simulated ns)")
	for _, e := range events {
		what := ""
		switch p := e.Msg.Payload.(type) {
		case protocol.LaunchKernelReq:
			if p.Doorbell != 0 {
				what = fmt.Sprintf("LaunchKernelReq  DOORBELL write_index=%d slot_pa=0x%x queue=%d (%d B on the wire)",
					p.Doorbell, p.PacketPA, p.QueueID, e.Msg.TrafficBytes)
			} else {
				what = fmt.Sprintf("LaunchKernelReq  direct, packet inside the message, internal=%v", p.InternalCopy)
			}
		case protocol.LaunchKernelRsp:
			what = "LaunchKernelRsp  kernel complete"
		case memprotocol.ReadReq:
			what = fmt.Sprintf("ReadReq          fetch %d B from ring slot 0x%x", p.AccessByteSize, p.Address)
		case memprotocol.DataReadyRsp:
			what = fmt.Sprintf("DataReadyRsp     %d B of packet data", len(p.Data))
		case nil:
			switch it := e.Item.(type) {
			case *gpuruntime.KernelLaunch:
				what = fmt.Sprintf("BeforeKernelLaunch  host enqueues launch #%d (grid %v, wg %v)",
					it.LaunchID, it.Grid, it.Group)
			case gpuruntime.KernelCompletion:
				what = fmt.Sprintf("KernelCompleted     launch #%d", it.LaunchID)
			}
		default:
			continue // other traffic on these ports (copies, flushes)
		}
		fmt.Printf("  %10.3f  %-36s %-4s  %s\n", e.NS, e.Port, e.Dir, what)
	}
	fmt.Println()
}

func printLaunches(ls []*launch) {
	fmt.Println("per-launch summary (ns)")
	fmt.Println("  kind       index  slot_pa         doorbell->CP  CP->fetch  fetch    dispatch->done  host sees done")
	for _, l := range ls {
		kind := "direct"
		if l.req.InternalCopy {
			kind = "internal"
		}
		if l.req.Doorbell != 0 {
			kind = "AQL"
		}
		idx, pa, fetchStart, fetch := "-", "-", "-", "-"
		start := l.arrived
		if l.req.Doorbell != 0 {
			idx, pa = fmt.Sprint(l.req.Doorbell), fmt.Sprintf("0x%x", l.req.PacketPA)
		}
		if l.hasRead && l.hasData {
			fetchStart = fmt.Sprintf("%.3f", l.read-l.arrived)
			fetch = fmt.Sprintf("%.3f", l.data-l.read)
			start = l.data
		}
		fmt.Printf("  %-9s  %5s  %-14s  %12.3f  %9s  %7s  %14.3f  %14.3f\n",
			kind, idx, pa, l.arrived-l.sent, fetchStart, fetch, l.done-start, l.seen-l.sent)
	}
	fmt.Println()
}

func printFirstPacket(ls []*launch) {
	for _, l := range ls {
		if l.hasData {
			fmt.Printf("packet fetched for write index %d (paste the hex line into example 01 -decode)\n", l.req.Doorbell)
			lab.PrintPacket(os.Stdout, l.packet)
			fmt.Println()
			return
		}
	}
	for _, l := range ls {
		if !l.req.InternalCopy {
			fmt.Println("packet carried inside the direct LaunchKernelReq (no ring)")
			lab.PrintPacket(os.Stdout, lab.Encode(l.req.Packet))
			fmt.Println()
			return
		}
	}
}

// verify checks the AQL rules this example is meant to show.
func verify(ls []*launch, q lab.Queue) bool {
	ok := true
	report := func(pass bool, format string, args ...any) {
		mark := "PASS"
		if !pass {
			mark, ok = "FAIL", false
		}
		fmt.Printf("  [%s] %s\n", mark, fmt.Sprintf(format, args...))
	}
	fmt.Println("checks")
	var aql []*launch
	for _, l := range ls {
		if l.req.Doorbell != 0 {
			aql = append(aql, l)
		}
	}
	for _, l := range ls {
		if l.req.InternalCopy && l.req.Doorbell != 0 {
			report(false, "internal copy kernel used the ring")
		}
	}
	report(all(ls, func(l *launch) bool { return l.completed }), "every launch completed (%d launches)", len(ls))
	if q.Slots == 0 {
		report(len(aql) == 0, "direct submission: no doorbells, no ring reads")
		return ok
	}
	report(len(aql) == *nFlag, "%d application launches went through the ring", len(aql))
	if len(aql) == 0 {
		return false
	}

	mono := true
	for i := 1; i < len(aql); i++ {
		mono = mono && aql[i].req.Doorbell == aql[i-1].req.Doorbell+1
	}
	report(mono, "doorbell values are consecutive write indexes %d..%d", aql[0].req.Doorbell, aql[len(aql)-1].req.Doorbell)

	base := aql[0].req.PacketPA - (aql[0].req.Doorbell-1)%uint64(q.Slots)*lab.PacketBytes
	slotOK := true
	for _, l := range aql {
		slotOK = slotOK && l.req.PacketPA == base+(l.req.Doorbell-1)%uint64(q.Slots)*lab.PacketBytes
	}
	report(slotOK, "slot address = ring base 0x%x + ((index-1) mod %d) * 64", base, q.Slots)
	if len(aql) > q.Slots {
		report(aql[q.Slots].req.PacketPA == aql[0].req.PacketPA,
			"after %d launches the ring wraps: index %d reuses the slot of index %d",
			q.Slots, aql[q.Slots].req.Doorbell, aql[0].req.Doorbell)
	}

	fetched, signalOK, typeOK := true, true, true
	for _, l := range aql {
		fetched = fetched && l.hasData && len(l.packet) == lab.PacketBytes
		if !l.hasData {
			continue
		}
		p, err := lab.Decode(l.packet)
		signalOK = signalOK && err == nil && p.CompletionSignal == l.req.Doorbell
		_, isDispatch := p.ReleaseFence()
		typeOK = typeOK && isDispatch && p.WorkgroupSizeX == uint16(*wgFlag) &&
			p.GridSizeX == uint32(*wgFlag**blocksFlag)
	}
	report(fetched, "the CP fetched exactly 64 bytes from the ring for every doorbell")
	report(typeOK, "fetched packets are KERNEL_DISPATCH with grid %d, work-group %d", *wgFlag**blocksFlag, *wgFlag)
	report(signalOK, "completion_signal equals the write index (MGPUSim's stand-in for a signal object)")
	return ok
}

func all(ls []*launch, f func(*launch) bool) bool {
	for _, l := range ls {
		if !f(l) {
			return false
		}
	}
	return true
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
}
