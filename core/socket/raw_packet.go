package socket

import (
	"encoding/binary"
	"net"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
)

// PreparePacket prepares a raw UDP network packet including Ethernet, IP and UDP layers
func PreparePacket(srcMAC net.HardwareAddr, srcIP net.IP, dstMAC net.HardwareAddr, dstIP net.IP, payload []byte) ([]byte, error) {
	buf := gopacket.NewSerializeBuffer()

	opts := gopacket.SerializeOptions{
		ComputeChecksums: true,
		FixLengths:       true,
	}

	ethernet := &layers.Ethernet{
		DstMAC:       dstMAC,
		SrcMAC:       srcMAC,
		EthernetType: layers.EthernetTypeIPv4,
	}

	ip := &layers.IPv4{
		Version:  4,
		TTL:      255,
		SrcIP:    srcIP,
		DstIP:    dstIP,
		Protocol: layers.IPProtocolUDP,
		Flags:    layers.IPv4DontFragment,
	}

	udp := &layers.UDP{
		SrcPort: 67,
		DstPort: 68,
	}

	err := udp.SetNetworkLayerForChecksum(ip)
	if err != nil {
		return nil, err
	}

	err = gopacket.SerializeLayers(buf, opts,
		ethernet,
		ip,
		udp,
		gopacket.Payload(payload))
	if err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// sum adds the 16 bit words of b to the one's complement sum s, which is what
// the checksums of IP and UDP are made of. An odd last octet is padded with
// zero.
func sum(s uint32, b []byte) uint32 {
	for ; len(b) >= 2; b = b[2:] {
		s += uint32(binary.BigEndian.Uint16(b))
	}

	if len(b) == 1 {
		s += uint32(b[0]) << 8
	}

	for s > 0xffff {
		s = s>>16 + s&0xffff
	}

	return s
}

// validChecksums reports whether the checksums of the IP header and of the
// UDP datagram are correct. The kernel checks them for other sockets, but not
// for AF_PACKET sockets, and a host must discard a datagram with an incorrect
// one (RFC 1122, sections 3.2.1.2 and 4.1.3.4).
//
// Zero says that the sender generated no UDP checksum. The datagram of
// another virtual machine or container on the same host may only have the sum
// of the pseudo header instead of the checksum: the kernel leaves it to the
// network hardware to complete it, which such a datagram never reaches.
func validChecksums(ip *layers.IPv4, udp *layers.UDP) bool {
	if sum(0, ip.Contents) != 0xffff {
		return false
	}

	if udp.Checksum == 0 {
		return true
	}

	pseudoHeader := sum(uint32(layers.IPProtocolUDP)+uint32(udp.Length), ip.SrcIP)
	pseudoHeader = sum(pseudoHeader, ip.DstIP)

	return uint32(udp.Checksum) == pseudoHeader ||
		sum(pseudoHeader+sum(0, udp.Contents), udp.Payload) == 0xffff
}

// extractUDPPayloads returns the payload of the UDP datagram that the
// Ethernet frame b has, and the addresses it was sent from and to. ok is
// false if b has no intact UDP datagram for the port targetPort.
func extractUDPPayloads(targetPort int, b []byte) (payload []byte, addr net.Addr, ok bool) {
	// decode the layers that are asked for only, but not the DHCP message,
	// which the server decodes itself
	packet := gopacket.NewPacket(b, layers.LayerTypeEthernet, gopacket.Lazy)

	phy, ok := packet.LinkLayer().(*layers.Ethernet)
	if !ok {
		return nil, nil, false
	}

	ipLayer, ok := packet.NetworkLayer().(*layers.IPv4)
	if !ok {
		return nil, nil, false
	}

	udpLayer, ok := packet.TransportLayer().(*layers.UDP)
	if !ok {
		return nil, nil, false
	}

	if uint16(udpLayer.DstPort) != uint16(targetPort) {
		return nil, nil, false
	}

	if len(udpLayer.Payload) == 0 || !validChecksums(ipLayer, udpLayer) {
		return nil, nil, false
	}

	return udpLayer.Payload, &Addr{
		RawAddr: RawAddr{
			MAC:  phy.SrcMAC,
			IP:   ipLayer.SrcIP.To4(),
			Port: uint16(udpLayer.SrcPort),
		},
		Local: RawAddr{
			MAC:  phy.DstMAC,
			IP:   ipLayer.DstIP.To4(),
			Port: uint16(udpLayer.DstPort),
		},
	}, true
}
