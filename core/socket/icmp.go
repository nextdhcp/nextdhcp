package socket

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"

	"github.com/google/gopacket/layers"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// icmpListenPacket opens the socket that ProbeICMP sends echo requests through
// and reads ICMP messages from. Tests replace it so they don't need raw
// sockets.
var icmpListenPacket = func() (net.PacketConn, error) {
	return icmp.ListenPacket("ip4:icmp", "0.0.0.0")
}

// ProbeICMP reports whether a device uses ip, by asking it for an answer with
// ICMP echo requests, like ping. They reach devices on networks that this host
// isn't on, unlike the ARP requests of ProbeARP. But a device doesn't have to
// answer them, and firewalls may drop them, so a device may use ip although
// ProbeICMP reports that none does, once no device answered within about a
// second.
//
// ProbeICMP fails, instead of reporting that no device uses ip, if it can't
// send the requests, for example without a route to ip, or read the answers,
// or if ctx is done before it decides.
func ProbeICMP(ctx context.Context, ip net.IP) (bool, error) {
	// the data tells the answers from those to requests of other processes
	data := make([]byte, 8)
	if _, err := rand.Read(data); err != nil {
		return false, err
	}
	id := int(binary.BigEndian.Uint16(data))

	request, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: id, Data: data}}).Marshal(nil)
	if err != nil {
		return false, err
	}

	conn, err := icmpListenPacket()
	if err != nil {
		return false, fmt.Errorf("failed to open ICMP socket: %w", err)
	}
	defer conn.Close()

	used, err := probe(ctx, conn, &net.IPAddr{IP: ip}, request, func(packet []byte, from net.Addr) bool {
		// The socket reads all ICMP messages to this host
		addr, ok := from.(*net.IPAddr)
		if !ok || !addr.IP.Equal(ip) {
			return false
		}

		msg, err := icmp.ParseMessage(int(layers.IPProtocolICMPv4), packet)
		if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
			return false
		}

		echo, ok := msg.Body.(*icmp.Echo)

		return ok && echo.ID == id && bytes.Equal(echo.Data, data)
	})
	if err != nil {
		return false, fmt.Errorf("failed to ask %s with ICMP: %w", ip, err)
	}

	return used, nil
}
