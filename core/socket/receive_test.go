package socket

import (
	"encoding/binary"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/mdlayher/packet"
	interfaces "github.com/nextdhcp/nextdhcp/core/utils/iface"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/bpf"
)

var (
	testClientMAC = net.HardwareAddr{0x02, 0, 0, 0, 0, 0xcc}
	testServerIP  = net.IP{10, 0, 0, 1}
)

// frameOptions say how clientFrame builds a frame.
type frameOptions struct {
	dst     net.HardwareAddr // the hardware address it's sent to, all hosts by default
	port    layers.UDPPort   // the port it's sent to, the one of DHCP servers by default
	payload []byte           // a DHCPDISCOVER by default
	options int              // the number of 32 bit words of options in the IP header
}

// clientFrame returns an Ethernet frame that a client sends to 10.0.0.1.
func clientFrame(t *testing.T, o frameOptions) []byte {
	t.Helper()

	if o.dst == nil {
		o.dst = ethernetBroadcast
	}

	if o.port == 0 {
		o.port = dhcpv4.ServerPort
	}

	if o.payload == nil {
		msg, err := dhcpv4.NewDiscovery(testClientMAC)
		require.NoError(t, err)
		o.payload = msg.ToBytes()
	}

	ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IP{10, 0, 0, 5}, DstIP: testServerIP}
	for range o.options {
		// four options without effect
		for range 4 {
			ip.Options = append(ip.Options, layers.IPv4Option{OptionType: 1, OptionLength: 1})
		}
	}

	udp := &layers.UDP{SrcPort: dhcpv4.ClientPort, DstPort: o.port}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))

	buf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&layers.Ethernet{SrcMAC: testClientMAC, DstMAC: o.dst, EthernetType: layers.EthernetTypeIPv4},
		ip, udp, gopacket.Payload(o.payload),
	))

	return buf.Bytes()
}

// tagged returns frame with a tag of the VLAN id.
func tagged(frame []byte, id uint16) []byte {
	tag := binary.BigEndian.AppendUint16([]byte{0x81, 0x00}, id)

	return append(append(append([]byte(nil), frame[:12]...), tag...), frame[12:]...)
}

// TestExtractUDPPayloadsChecksums checks that datagrams that were corrupted
// on their way are discarded, as RFC 1122 says for the checksum of the IP
// header (section 3.2.1.2) and the one of UDP (section 4.1.3.4): the kernel,
// which checks them for other sockets, doesn't do it for AF_PACKET sockets.
func TestExtractUDPPayloadsChecksums(t *testing.T) {
	const (
		ipChecksum  = 14 + 10
		udpHeader   = 14 + 20
		udpChecksum = udpHeader + 6
	)

	for name, tc := range map[string]struct {
		payload  []byte
		change   func(frame []byte)
		accepted bool
	}{
		"intact": {accepted: true},
		// the last octet of an odd number of octets is padded
		"intact with odd length": {payload: []byte{1, 2, 3}, accepted: true},
		"IP header corrupted": {
			change: func(frame []byte) { frame[14+15]++ }, // the source address
		},
		"IP checksum corrupted": {
			change: func(frame []byte) { frame[ipChecksum]++ },
		},
		"payload corrupted": {
			change: func(frame []byte) { frame[len(frame)-1]++ },
		},
		"UDP port corrupted": {
			change: func(frame []byte) { frame[udpHeader+1]++ },
		},
		"UDP checksum corrupted": {
			change: func(frame []byte) { frame[udpChecksum]++ },
		},
		// a host that generated no checksum sends zero
		"without UDP checksum": {
			change:   func(frame []byte) { frame[udpChecksum], frame[udpChecksum+1] = 0, 0 },
			accepted: true,
		},
		// A datagram that another virtual machine or container of the same
		// host sends isn't transmitted, so its checksum isn't completed: it
		// only has the sum of the pseudo header
		"UDP checksum left to the hardware": {
			change: func(frame []byte) {
				length := binary.BigEndian.Uint16(frame[udpHeader+4:])
				sum := uint32(0x0a00) + 0x0005 + 0x0a00 + 0x0001 + 17 + uint32(length)
				binary.BigEndian.PutUint16(frame[udpChecksum:], uint16(sum))
			},
			accepted: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			frame := clientFrame(t, frameOptions{payload: tc.payload})
			if tc.change != nil {
				tc.change(frame)
			}

			payload, _, ok := extractUDPPayloads(dhcpv4.ServerPort, frame)
			assert.Equal(t, tc.accepted, ok)

			if tc.accepted && tc.payload != nil {
				assert.Equal(t, tc.payload, payload)
			}
		})
	}
}

// TestDHCPFilter checks that the part of the filter that looks at the
// contents of frames only passes UDP datagrams to the port of DHCP servers.
func TestDHCPFilter(t *testing.T) {
	vm, err := bpf.NewVM(dhcpFilter)
	require.NoError(t, err)

	valid := clientFrame(t, frameOptions{})

	changed := func(offset int, value byte) []byte {
		frame := append([]byte(nil), valid...)
		frame[offset] = value

		return frame
	}

	for name, tc := range map[string]struct {
		frame  []byte
		passed bool
	}{
		"to a DHCP server":           {valid, true},
		"with options in the header": {clientFrame(t, frameOptions{options: 2}), true},
		"to a DHCP client":           {clientFrame(t, frameOptions{port: dhcpv4.ClientPort}), false},
		"TCP":                        {changed(14+9, 6), false},
		"IPv6":                       {changed(12, 0x86), false},
		// only the first fragment has the header of UDP
		"later fragment": {changed(14+7, 1), false},
		"too short":      {valid[:30], false},
	} {
		n, err := vm.Run(tc.frame)
		require.NoError(t, err, name)

		if tc.passed {
			assert.GreaterOrEqual(t, n, len(tc.frame), name)
		} else {
			assert.Zero(t, n, name)
		}
	}
}

// TestReceiveFilter checks with real sockets which frames the AF_PACKET
// socket of a DHCPConn receives from the network. It needs CAP_NET_RAW.
func TestReceiveFilter(t *testing.T) {
	lo, err := interfaces.ByIP(net.IP{127, 0, 0, 1})
	require.NoError(t, err)

	raw, err := rawListenPacket(lo)
	if errors.Is(err, os.ErrPermission) {
		t.Skip("opening an AF_PACKET socket is not permitted")
	}
	require.NoError(t, err)
	defer raw.Close()

	sender, err := packet.Listen(lo, packet.Raw, int(layers.EthernetTypeIPv4), nil)
	require.NoError(t, err)
	defer sender.Close()

	conn := &DHCPConn{raw: raw, iface: lo, l: zerolog.Nop()}
	last := []byte("the frame that was sent last")

	for name, tc := range map[string]struct {
		frame    func(payload []byte) []byte
		received bool
	}{
		"to all hosts": {
			frame:    func(payload []byte) []byte { return clientFrame(t, frameOptions{payload: payload}) },
			received: true,
		},
		// the loopback interface has the hardware address zero
		"to this host": {
			frame: func(payload []byte) []byte {
				return clientFrame(t, frameOptions{payload: payload, dst: make(net.HardwareAddr, 6)})
			},
			received: true,
		},
		// an interface also receives those in promiscuous mode
		"to another host": {
			frame: func(payload []byte) []byte {
				return clientFrame(t, frameOptions{payload: payload, dst: net.HardwareAddr{0x02, 0, 0, 0, 0, 0xbb}})
			},
		},
		"to another port": {
			frame: func(payload []byte) []byte { return clientFrame(t, frameOptions{payload: payload, port: 68}) },
		},
		// a VLAN is another network than the one of the interface
		"of a VLAN": {
			frame: func(payload []byte) []byte { return tagged(clientFrame(t, frameOptions{payload: payload}), 300) },
		},
		// a tag of VLAN 0 only has the priority of the frame
		"with a priority": {
			frame:    func(payload []byte) []byte { return tagged(clientFrame(t, frameOptions{payload: payload}), 0) },
			received: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			payload := []byte(t.Name())
			for _, frame := range [][]byte{tc.frame(payload), clientFrame(t, frameOptions{payload: last})} {
				_, err := sender.WriteTo(frame, &packet.Addr{HardwareAddr: ethernetBroadcast})
				require.NoError(t, err)
			}

			// other datagrams to the port may be on their way too
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

			received := false
			for {
				buf := make([]byte, 4096)
				n, _, err := conn.ReadFrom(buf)
				require.NoError(t, err)

				if string(buf[:n]) == string(last) {
					break
				}

				received = received || string(buf[:n]) == string(payload)
			}

			assert.Equal(t, tc.received, received)
		})
	}
}

// TestARPSocketNetwork checks with real sockets that the socket of ProbeARP
// only receives the ARP packets that the address it's opened for sends, and
// only those of the network of its interface, and not those of a VLAN, where
// another device may use the same address. It needs CAP_NET_RAW.
func TestARPSocketNetwork(t *testing.T) {
	lo, err := interfaces.ByIP(net.IP{127, 0, 0, 1})
	require.NoError(t, err)

	ip, otherIP := net.IP{10, 0, 0, 6}, net.IP{10, 0, 0, 5}
	otherMAC := net.HardwareAddr{0x02, 0, 0, 0, 0, 0xdd}

	conn, err := arpListenPacket(lo, ip)
	if errors.Is(err, os.ErrPermission) {
		t.Skip("opening an AF_PACKET socket is not permitted")
	}
	require.NoError(t, err)
	defer conn.Close()

	sender, err := packet.Listen(lo, packet.Raw, int(layers.EthernetTypeARP), nil)
	require.NoError(t, err)
	defer sender.Close()

	arp := func(mac net.HardwareAddr, ip net.IP) []byte {
		frame, err := arpRequest(mac, ip, testServerIP)
		require.NoError(t, err)

		return frame
	}

	for _, frame := range [][]byte{
		tagged(arp(otherMAC, ip), 300),
		arp(otherMAC, otherIP),
		arp(testClientMAC, ip),
	} {
		_, err := sender.WriteTo(frame, &packet.Addr{HardwareAddr: ethernetBroadcast})
		require.NoError(t, err)
	}

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	buf := make([]byte, 1500)
	n, _, err := conn.ReadFrom(buf)
	require.NoError(t, err)

	mac, received, ok := arpSender(buf[:n])
	require.True(t, ok)
	assert.Equal(t, ip.String(), received.String(), "the ARP packet of another address was received")
	assert.Equal(t, testClientMAC, mac, "the ARP packet of the VLAN was received")
}
