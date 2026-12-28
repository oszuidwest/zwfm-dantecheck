package dante

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
)

const headerSize = 10

// The two known protocol versions.
const (
	protocol2809 = 0x2809
	protocol280F = 0x280F
)

// Opcodes that only read.
const (
	opChannelCount    = 0x1000
	opRxChannelStatus = 0x3400
	opRxFlowStatus    = 0x3600
)

type operation struct{ protocol, opcode uint16 }

// allowed is the complete list of read requests. Never add an opcode that can change something.
var allowed = map[operation]bool{
	{protocol2809, opChannelCount}:    true,
	{protocol2809, opRxChannelStatus}: true,
	{protocol2809, opRxFlowStatus}:    true,
	{protocol280F, opChannelCount}:    true,
	{protocol280F, opRxChannelStatus}: true,
	{protocol280F, opRxFlowStatus}:    true,
}

var (
	errRefused = errors.New("refused: not an allowed read request")
	mdnsGroup  = netip.MustParseAddr("224.0.0.251")
)

// send is the only way out to the Dante network. It passes read requests from the fixed list
// and the mDNS question, and refuses everything else.
func send(conn *net.UDPConn, to netip.AddrPort, packet []byte) error {
	if err := verify(to.Addr(), packet); err != nil {
		return err
	}
	_, err := conn.WriteToUDPAddrPort(packet, to)
	return err
}

func verify(to netip.Addr, packet []byte) error {
	be := binary.BigEndian
	if to == mdnsGroup {
		if !bytes.Equal(packet, question()) {
			return fmt.Errorf("%w: not our mDNS question", errRefused)
		}
		return nil
	}
	if !to.IsValid() || to.IsMulticast() || to.IsUnspecified() || to == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return fmt.Errorf("%w: destination %s", errRefused, to)
	}
	if len(packet) < headerSize || int(be.Uint16(packet[2:])) != len(packet) || be.Uint16(packet[8:]) != 0 {
		return fmt.Errorf("%w: invalid header", errRefused)
	}
	if op := (operation{be.Uint16(packet), be.Uint16(packet[6:])}); !allowed[op] {
		return fmt.Errorf("%w: protocol %04x, opcode %04x", errRefused, op.protocol, op.opcode)
	}
	return nil
}
