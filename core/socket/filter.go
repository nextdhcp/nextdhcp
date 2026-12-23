package socket

import (
	"net"

	"github.com/google/gopacket/layers"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/mdlayher/packet"
	"golang.org/x/net/bpf"
)

// packetOtherHost is the type of frames that the kernel received for another
// host (PACKET_OTHERHOST of linux/if_packet.h).
const packetOtherHost = 3

// accept and drop are what a filter returns for a frame: how many of its
// octets the socket gets.
var (
	accept = bpf.RetConstant{Val: 0xffff}
	drop   = bpf.RetConstant{Val: 0}
)

// dhcpFilter is a BPF program that only passes the IPv4 frames with a UDP
// datagram to the port of DHCP servers, so that NextDHCP doesn't get to see
// all other traffic of an interface.
var dhcpFilter = []bpf.Instruction{
	// the type of the Ethernet frame
	bpf.LoadAbsolute{Off: 12, Size: 2},
	bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x0800, SkipTrue: 1},
	drop,

	// the protocol of the IP datagram
	bpf.LoadAbsolute{Off: 14 + 9, Size: 1},
	bpf.JumpIf{Cond: bpf.JumpEqual, Val: 17, SkipTrue: 1},
	drop,

	// the fragment offset: only the first fragment has the UDP header
	bpf.LoadAbsolute{Off: 14 + 6, Size: 2},
	bpf.JumpIf{Cond: bpf.JumpBitsNotSet, Val: 0x1fff, SkipTrue: 1},
	drop,

	// the destination port, which follows the header of the IP datagram,
	// whose length varies
	bpf.LoadMemShift{Off: 14},
	bpf.LoadIndirect{Off: 14 + 2, Size: 2},
	bpf.JumpIf{Cond: bpf.JumpEqual, Val: dhcpv4.ServerPort, SkipTrue: 1},
	drop,

	accept,
}

// networkFilter returns the start of a BPF program that drops the frames that
// the interface with the given index didn't receive from its own network or
// that aren't for this host. The kernel does that for other sockets, but not
// for AF_PACKET sockets:
//
//   - in promiscuous mode, an interface receives the frames of other hosts
//   - an interface receives the frames of all VLANs that a switch sends it,
//     which are other networks. The kernel passes the frames of a VLAN on to
//     the VLAN's own interface. If there is none, it marks them as frames of
//     another host
func networkFilter(ifIndex int) []bpf.Instruction {
	return []bpf.Instruction{
		bpf.LoadExtension{Num: bpf.ExtType},
		bpf.JumpIf{Cond: bpf.JumpNotEqual, Val: packetOtherHost, SkipTrue: 1},
		drop,

		bpf.LoadExtension{Num: bpf.ExtInterfaceIndex},
		bpf.JumpIf{Cond: bpf.JumpEqual, Val: uint32(ifIndex), SkipTrue: 1},
		drop,
	}
}

// listenPacket opens an AF_PACKET socket for the frames of the given type
// that iface receives from its network and that pass filter.
func listenPacket(iface *net.Interface, etherType layers.EthernetType, filter ...bpf.Instruction) (net.PacketConn, error) {
	program, err := bpf.Assemble(append(networkFilter(iface.Index), filter...))
	if err != nil {
		return nil, err
	}

	return packet.Listen(iface, packet.Raw, int(etherType), &packet.Config{Filter: program})
}
