package lab

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/hooking"
	"github.com/sarchlab/akita/v5/sim/messaging"
	gpuruntime "github.com/sarchlab/mgpusim/v5/amd/runtime"
)

// Event is one message seen on a port, or one runtime hook.
type Event struct {
	NS   float64       // simulated time, ns
	Port string        // port name, or "Runtime"
	Dir  string        // "send", "recv" or "hook"
	Msg  messaging.Msg // zero for runtime hooks
	Item any           // runtime hook item (*runtime.KernelLaunch, runtime.KernelCompletion)
}

// Sniffer records messages on chosen ports, like a logic analyzer on a bus.
// Akita ports are Hookable: a hook sees every message sent through the port
// (messaging.HookPosPortMsgSend) and every message delivered to it
// (messaging.HookPosPortMsgRecvd).
type Sniffer struct {
	s      *sim.Simulation
	Events []Event
}

// NewSniffer creates a sniffer for the simulation.
func NewSniffer(s *sim.Simulation) *Sniffer { return &Sniffer{s: s} }

type portHook struct {
	sn   *Sniffer
	name string
}

func (h portHook) Func(ctx hooking.HookCtx) {
	dir := ""
	switch ctx.Pos {
	case messaging.HookPosPortMsgSend:
		dir = "send"
	case messaging.HookPosPortMsgRecvd:
		dir = "recv"
	default:
		return
	}
	msg, ok := ctx.Item.(messaging.Msg)
	if !ok {
		return
	}
	h.sn.Events = append(h.sn.Events, Event{NS: NowNS(h.sn.s), Port: h.name, Dir: dir, Msg: msg})
}

// AttachPorts hooks the named ports (names as Daisen shows them, e.g.
// "GPU[1].CommandProcessor.ToDriver"). It fails, listing similar port names,
// if one does not exist, so a renamed port in a newer MGPUSim is obvious.
func (sn *Sniffer) AttachPorts(names ...string) error {
	ports := sn.s.Ports()
	for _, name := range names {
		i := slices.IndexFunc(ports, func(p messaging.Port) bool { return p.Name() == name })
		if i < 0 {
			var similar []string
			owner := name[:max(strings.LastIndex(name, "."), 0)]
			for _, p := range ports {
				if strings.HasPrefix(p.Name(), owner) {
					similar = append(similar, p.Name())
				}
			}
			return fmt.Errorf("no port %q; ports of %s: %v", name, owner, similar)
		}
		ports[i].AcceptHook(portHook{sn: sn, name: name})
	}
	return nil
}

type runtimeHook struct{ sn *Sniffer }

func (h runtimeHook) Func(ctx hooking.HookCtx) {
	if ctx.Pos != gpuruntime.HookPosBeforeKernelLaunch && ctx.Pos != gpuruntime.HookPosKernelCompleted {
		return
	}
	h.sn.Events = append(h.sn.Events, Event{NS: NowNS(h.sn.s), Port: "Runtime", Dir: "hook", Item: ctx.Item})
}

// AttachRuntime records the runtime's BeforeKernelLaunch (the host enqueues
// a kernel) and KernelCompleted hooks.
func (sn *Sniffer) AttachRuntime(rt *gpuruntime.Runtime) { rt.AcceptHook(runtimeHook{sn: sn}) }
