package socket

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/mdlayher/packet"
	"golang.org/x/net/bpf"
)

// ethernetBroadcast is the hardware address of all hosts on an Ethernet
// network.
var ethernetBroadcast = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// arpListenPacket opens the socket that ProbeARP sends ARP requests for ip
// through and reads the ARP packets from that ip sends. Tests replace it so
// they don't need raw sockets.
var arpListenPacket = func(iface *net.Interface, ip net.IP) (net.PacketConn, error) {
	return listenPacket(iface, layers.EthernetTypeARP, arpFilter(ip)...)
}

// arpFilter returns a BPF program that only passes the ARP packets that ip
// sends. A server asks for the address of each new client, so when many come
// at the same time, the socket of each probe would get the requests of all
// others.
func arpFilter(ip net.IP) []bpf.Instruction {
	// the IP address of the sender follows the Ethernet header, the fields of
	// ARP and its hardware address
	const senderIP = 14 + 8 + 6

	return []bpf.Instruction{
		bpf.LoadAbsolute{Off: senderIP, Size: 4},
		bpf.JumpIf{Cond: bpf.JumpEqual, Val: binary.BigEndian.Uint32(ip.To4()), SkipTrue: 1},
		drop,

		accept,
	}
}

// ProbeARP reports whether a device on the network of iface uses ip. It asks
// for the hardware address of ip with ARP requests, like hosts do before they
// send to an address on their network, from srcIP, the address of iface on
// the network. A device that answers, or that sends other ARP packets from
// ip, uses it. If none does within about a second, ProbeARP reports that no
// device uses ip, so a device that doesn't answer ARP requests, for example
// while it's asleep, counts as not using it. ARP only reaches devices on the
// same network segment as iface. This host uses ip if it is srcIP or another
// address of iface: ProbeARP reports that without asking, as a host doesn't
// answer its own ARP requests.
//
// The device with the hardware address client doesn't count, unless that's
// nil: it's the DHCP client that wants to have ip, which may still have it
// from before, for example if it was restarted.
//
// ProbeARP fails, instead of reporting that no device uses ip, if it can't
// send the requests or read the answers, or if ctx is done before it
// decides.
func ProbeARP(ctx context.Context, iface *net.Interface, srcIP, ip net.IP, client net.HardwareAddr) (bool, error) {
	request, err := arpRequest(iface.HardwareAddr, srcIP, ip)
	if err != nil {
		return false, err
	}

	if usedByHost(iface, srcIP, ip) {
		return true, nil
	}

	conn, err := arpListenPacket(iface, ip)
	if err != nil {
		return false, fmt.Errorf("failed to open ARP socket on %s: %w", iface.Name, err)
	}
	defer conn.Close()

	used, err := probe(ctx, conn, &packet.Addr{HardwareAddr: ethernetBroadcast}, request, func(frame []byte, _ net.Addr) bool {
		mac, sender, ok := arpSender(frame)
		return ok && sender.Equal(ip) && !bytes.Equal(mac, client)
	})
	if err != nil {
		return false, fmt.Errorf("failed to ask for %s on %s with ARP: %w", ip, iface.Name, err)
	}

	return used, nil
}

// usedByHost reports whether ip is an address of this host on iface: srcIP,
// which ARP requests are sent from, or another address assigned to iface. No
// ARP request shows that: the socket that sends a request doesn't read it,
// and the host doesn't answer it. Addresses that can't be listed don't count.
func usedByHost(iface *net.Interface, srcIP, ip net.IP) bool {
	if srcIP.Equal(ip) {
		return true
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return false
	}

	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.Equal(ip) {
			return true
		}
	}

	return false
}

// arpRequest returns an Ethernet frame for all hosts with an ARP request for
// the hardware address of ip, from the host with the hardware address srcMAC
// and the IPv4 address srcIP.
func arpRequest(srcMAC net.HardwareAddr, srcIP, ip net.IP) ([]byte, error) {
	// The ARP layer takes the length of each address from its slice, so it
	// needs the 4-byte form of the IPv4 addresses
	src4, ip4 := srcIP.To4(), ip.To4()
	switch {
	case len(srcMAC) != 6:
		return nil, fmt.Errorf("ARP requests need an Ethernet address, not %q", srcMAC.String())
	case src4 == nil:
		return nil, fmt.Errorf("ARP requests need an IPv4 address to send from, not %s", srcIP)
	case ip4 == nil:
		return nil, fmt.Errorf("ARP requests are for IPv4 addresses, not %s", ip)
	}

	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true},
		&layers.Ethernet{
			SrcMAC:       srcMAC,
			DstMAC:       ethernetBroadcast,
			EthernetType: layers.EthernetTypeARP,
		},
		&layers.ARP{
			AddrType:          layers.LinkTypeEthernet,
			Protocol:          layers.EthernetTypeIPv4,
			Operation:         layers.ARPRequest,
			SourceHwAddress:   srcMAC,
			SourceProtAddress: src4,
			DstHwAddress:      make([]byte, 6),
			DstProtAddress:    ip4,
		},
	)
	if err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// arpSender returns the hardware address and the IPv4 address that sent frame,
// if it's an Ethernet frame with an ARP packet for IPv4 addresses.
func arpSender(frame []byte) (mac net.HardwareAddr, ip net.IP, ok bool) {
	p := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)

	arp, ok := p.Layer(layers.LayerTypeARP).(*layers.ARP)
	if !ok || arp.Protocol != layers.EthernetTypeIPv4 || len(arp.SourceProtAddress) != net.IPv4len {
		return nil, nil, false
	}

	return net.HardwareAddr(arp.SourceHwAddress), net.IP(arp.SourceProtAddress), true
}
