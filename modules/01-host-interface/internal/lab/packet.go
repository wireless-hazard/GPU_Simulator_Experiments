// Package lab holds small helpers shared by the Module 1 simulator examples:
// encoding and printing AQL packets, building an MI300X platform with a given
// AQL queue configuration, and sniffing messages on simulator ports.
//
// The printing format is mirrored byte-for-byte by hw/common/packet_print.h,
// so the Go (simulator) and C (real HSA) versions of example 01 can be diffed.
package lab

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/sarchlab/mgpusim/v5/amd/kernels"
)

// PacketBytes is the size of every AQL packet (HSA SysArch 1.2, Table 2-7).
const PacketBytes = kernels.DispatchPacketBytes

// Field describes one field of the kernel dispatch packet as HSA names it.
type Field struct {
	Name   string // HSA field name (Table 2-7)
	Offset int    // byte offset in the 64-byte packet
	Size   int    // bytes
	Hex    bool   // print the value in hex (addresses, handles, bit fields)
}

// Fields lists the kernel dispatch packet in memory order. Every row is
// checked against the Go struct MGPUSim uses (kernels.HsaKernelDispatchPacket)
// in init, so this table cannot drift from the simulator.
var Fields = []Field{
	{"header", 0, 2, true},
	{"setup", 2, 2, true},
	{"workgroup_size_x", 4, 2, false},
	{"workgroup_size_y", 6, 2, false},
	{"workgroup_size_z", 8, 2, false},
	{"reserved0", 10, 2, true},
	{"grid_size_x", 12, 4, false},
	{"grid_size_y", 16, 4, false},
	{"grid_size_z", 20, 4, false},
	{"private_segment_size", 24, 4, false},
	{"group_segment_size", 28, 4, false},
	{"kernel_object", 32, 8, true},
	{"kernarg_address", 40, 8, true},
	{"reserved2", 48, 8, true},
	{"completion_signal", 56, 8, true},
}

func init() {
	t := reflect.TypeOf(kernels.HsaKernelDispatchPacket{})
	if t.NumField() != len(Fields) {
		panic("lab: field table does not match kernels.HsaKernelDispatchPacket")
	}
	for i, f := range Fields {
		sf := t.Field(i)
		if int(sf.Offset) != f.Offset || int(sf.Type.Size()) != f.Size {
			panic(fmt.Sprintf("lab: %s is at %d/%d bytes in MGPUSim, %d/%d in HSA",
				f.Name, sf.Offset, sf.Type.Size(), f.Offset, f.Size))
		}
	}
	if binary.Size(kernels.HsaKernelDispatchPacket{}) != PacketBytes {
		panic("lab: packet is not 64 bytes")
	}
}

// Header field positions (HSA SysArch 1.2, Table 2-4 / hsa.h hsa_packet_header_t).
const (
	HeaderTypeShift    = 0  // bits 7:0
	HeaderBarrierShift = 8  // bit 8
	HeaderAcquireShift = 9  // bits 10:9
	HeaderReleaseShift = 11 // bits 12:11
	PacketTypeDispatch = 2  // HSA_PACKET_TYPE_KERNEL_DISPATCH
)

var packetTypeNames = []string{"VENDOR_SPECIFIC", "INVALID", "KERNEL_DISPATCH",
	"BARRIER_AND", "AGENT_DISPATCH", "BARRIER_OR"}
var scopeNames = []string{"NONE", "AGENT", "SYSTEM", "RESERVED"}

// ParseScope turns none/agent/system into an HSA fence scope.
func ParseScope(s string) (kernels.FenceScope, error) {
	for i, n := range scopeNames[:3] {
		if strings.EqualFold(s, n) {
			return kernels.FenceScope(i), nil
		}
	}
	return 0, fmt.Errorf("unknown fence scope %q (want none, agent or system)", s)
}

// Dimensions returns the value of the setup field the way MGPUSim's runtime
// computes it (amd/runtime/kernel.go, KernelLaunch.packet): the highest axis
// with more than one work-item or more than one work-item per group.
func Dimensions(grid [3]uint32, group [3]uint16) uint16 {
	dims := uint16(1)
	for axis := 1; axis < 3; axis++ {
		if grid[axis] > 1 || group[axis] > 1 {
			dims = uint16(axis + 1)
		}
	}
	return dims
}

// Encode returns the 64 little-endian bytes the runtime writes into a ring slot.
func Encode(p kernels.HsaKernelDispatchPacket) []byte {
	var buf bytes.Buffer
	if err := binary.Write(&buf, binary.LittleEndian, p); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// Decode parses 64 bytes of a ring slot, as the command processor does in
// amd/timing/cp/aql.go (receivePacket).
func Decode(data []byte) (kernels.HsaKernelDispatchPacket, error) {
	var p kernels.HsaKernelDispatchPacket
	if len(data) != PacketBytes {
		return p, fmt.Errorf("an AQL packet is %d bytes, got %d", PacketBytes, len(data))
	}
	_, err := binary.Decode(data, binary.LittleEndian, &p)
	return p, err
}

// DecodeHex parses a packet written as 128 hex digits (spaces allowed).
func DecodeHex(s string) (kernels.HsaKernelDispatchPacket, error) {
	data, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		return kernels.HsaKernelDispatchPacket{}, err
	}
	return Decode(data)
}

// Hex returns the packet bytes as one line of 128 hex digits.
func Hex(data []byte) string { return hex.EncodeToString(data) }

// PrintPacket writes the annotated view of one packet: field table, header
// and setup decode, and the raw bytes.
func PrintPacket(w io.Writer, data []byte) {
	fmt.Fprintf(w, "AQL kernel dispatch packet (%d bytes, little-endian)\n\n", len(data))
	fmt.Fprintf(w, "offset  size  bits     field                 value\n")
	fmt.Fprintf(w, "------  ----  -------  --------------------  ------------------\n")
	for _, f := range Fields {
		v := uint64(0)
		for i := f.Size - 1; i >= 0; i-- {
			v = v<<8 | uint64(data[f.Offset+i])
		}
		bits := fmt.Sprintf("%d:%d", (f.Offset+f.Size)*8-1, f.Offset*8)
		val := fmt.Sprintf("%d", v)
		if f.Hex {
			val = fmt.Sprintf("0x%0*x", f.Size*2, v)
		}
		fmt.Fprintf(w, "%6d  %4d  %-7s  %-20s  %s\n", f.Offset, f.Size, bits, f.Name, val)
	}

	header := uint16(data[0]) | uint16(data[1])<<8
	setup := uint16(data[2]) | uint16(data[3])<<8
	typ := header >> HeaderTypeShift & 0xff
	typName := "RESERVED"
	if int(typ) < len(packetTypeNames) {
		typName = packetTypeNames[typ]
	}
	acq := header >> HeaderAcquireShift & 3
	rel := header >> HeaderReleaseShift & 3
	fmt.Fprintf(w, "\nheader 0x%04x\n", header)
	fmt.Fprintf(w, "  type     bits 7:0    = %d (%s)\n", typ, typName)
	fmt.Fprintf(w, "  barrier  bit  8      = %d\n", header>>HeaderBarrierShift&1)
	fmt.Fprintf(w, "  acquire  bits 10:9   = %d (%s)\n", acq, scopeNames[acq])
	fmt.Fprintf(w, "  release  bits 12:11  = %d (%s)\n", rel, scopeNames[rel])
	fmt.Fprintf(w, "  reserved bits 15:13  = %d\n", header>>13)
	fmt.Fprintf(w, "setup 0x%04x\n", setup)
	fmt.Fprintf(w, "  dimensions bits 1:0  = %d\n", setup&3)

	fmt.Fprintf(w, "\nraw bytes\n")
	for row := 0; row < len(data); row += 16 {
		fmt.Fprintf(w, "  %02x:", row)
		for _, b := range data[row:min(row+16, len(data))] {
			fmt.Fprintf(w, " %02x", b)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "hex %s\n", Hex(data))
}
