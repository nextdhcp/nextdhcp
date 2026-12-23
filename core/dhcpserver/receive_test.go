package dhcpserver_test

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useHostAddresses makes the servers of the test find that this host has the
// addresses ips.
func useHostAddresses(t *testing.T, ips ...net.IP) {
	t.Helper()

	t.Cleanup(dhcpserver.SetHostAddresses(func() ([]net.IP, error) { return ips, nil }))
}

// renewRequest returns the DHCPREQUEST of client to extend its lease of ip.
func renewRequest(t *testing.T, client net.HardwareAddr, ip net.IP) *dhcpv4.DHCPv4 {
	t.Helper()

	request, err := dhcpv4.New(
		dhcpv4.WithHwAddr(client),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithClientIP(ip),
	)
	require.NoError(t, err)

	return request
}

// TestDestination checks that the server only answers messages that are sent
// to it. Its AF_PACKET socket also receives those that this host only routes
// to another DHCP server, or that are for another server block. A host must
// discard datagrams that aren't for it (RFC 1122, section 3.2.1.3), and
// refusing the clients of another DHCP server would end their leases.
func TestDestination(t *testing.T) {
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	src := net.IP{127, 0, 0, 77}

	useHostAddresses(t, net.IP{127, 0, 0, 1}, net.IP{10, 0, 0, 1}, net.IP{10, 66, 0, 1})

	for name, tc := range map[string]struct {
		dst      net.IP
		answered bool
	}{
		"all hosts":                    {net.IPv4bcast, true},
		"all hosts of the subnet":      {net.IP{127, 255, 255, 255}, true},
		"the address of the server":    {net.IP{127, 0, 0, 1}, true},
		"another address of this host": {net.IP{10, 0, 0, 1}, true},
		// non-standard broadcast addresses, with 0 for -1 (RFC 1122, section
		// 3.3.6)
		"all hosts, with zeros":               {net.IPv4zero, true},
		"all hosts of the subnet, with zeros": {net.IP{127, 0, 0, 0}, true},

		"another host":                     {net.IP{10, 99, 0, 5}, false},
		"another host of the subnet":       {net.IP{127, 0, 0, 5}, false},
		"all hosts of another subnet":      {net.IP{10, 99, 0, 255}, false},
		"another server on this interface": {net.IP{10, 66, 0, 1}, false},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startServers(t, `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
}

10.66.0.1/24 {
	interface lo
	database memory
}
`)["127.0.0.1"]

			// the server doesn't lease the address, so it would refuse to
			// extend a lease of it
			renew := renewRequest(t, client, src)

			if tc.answered {
				nak, _ := conn.exchangeAddr(t, renew, frameAddr(client, src, tc.dst))
				assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
			} else {
				conn.ignoredAddr(t, renew, frameAddr(client, src, tc.dst))
			}
		})
	}
}

// TestServersOnOneInterface checks that two server blocks for subnets on the
// same interface, which both receive the broadcasts of all clients, don't
// refuse each other's clients.
func TestServersOnOneInterface(t *testing.T) {
	var (
		client  = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		first   = net.IP{127, 0, 0, 1}
		second  = net.IP{10, 66, 0, 1}
		address = net.IP{10, 66, 0, 100} // leased by the second server
	)

	useHostAddresses(t, first, second)
	conns := startServers(t, `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
}

10.66.0.1/24 {
	interface lo
	database memory
	range 10.66.0.100 10.66.0.200
}
`)
	require.Len(t, conns, 2)
	firstConn, secondConn := conns[first.String()], conns[second.String()]

	// the client selects the offer of the second server
	discover, err := dhcpv4.NewDiscovery(client)
	require.NoError(t, err)

	offer, _ := firstConn.exchangeAddr(t, discover, frameAddr(client, net.IPv4zero, net.IPv4bcast))
	assert.Equal(t, "127.0.0.100", offer.YourIPAddr.String())
	offer, _ = secondConn.exchangeAddr(t, discover, frameAddr(client, net.IPv4zero, net.IPv4bcast))
	assert.Equal(t, address.String(), offer.YourIPAddr.String())

	selected, err := dhcpv4.NewRequestFromOffer(offer)
	require.NoError(t, err)

	inform := informRequest(t, client, address)

	for _, message := range []struct {
		name string
		msg  *dhcpv4.DHCPv4
		src  net.IP
	}{
		{"selecting", selected, net.IPv4zero},
		{"rebinding", renewRequest(t, client, address), address},
		{"rebooting", rebootRequest(t, client, address), net.IPv4zero},
		{"informing", inform, address},
	} {
		firstConn.ignoredAddr(t, message.msg, frameAddr(client, message.src, net.IPv4bcast))

		ack, _ := secondConn.exchangeAddr(t, message.msg, frameAddr(client, message.src, net.IPv4bcast))
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType(), message.name)
		assert.Equal(t, second.String(), ack.ServerIdentifier().String(), message.name)
	}

	// a client that moved here from a network of neither server is refused
	nak, _ := firstConn.exchangeAddr(t, rebootRequest(t, client, net.IP{192, 168, 0, 5}), frameAddr(client, net.IPv4zero, net.IPv4bcast))
	assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
}

// TestOverlappingSubnets checks that a client whose address is on the subnets
// of two server blocks on the same interface is left to the one with the
// smaller subnet.
func TestOverlappingSubnets(t *testing.T) {
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	address := net.IP{127, 66, 0, 100}

	conns := startServers(t, `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
}

127.66.0.1/24 {
	interface lo
	database memory
	range 127.66.0.100 127.66.0.200
}
`)

	conns["127.66.0.1"].leaseAddress(t, client, address.String())

	conns["127.0.0.1"].ignoredAddr(t, renewRequest(t, client, address), frameAddr(client, address, net.IPv4bcast))
	ack, _ := conns["127.66.0.1"].exchangeAddr(t, renewRequest(t, client, address), frameAddr(client, address, net.IPv4bcast))
	assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
}

// TestServerIdentifiers checks that the server accepts any address of this
// host as identifying it, as RFC 2131, section 4.1, says it must, for example
// the one it had when it offered the address, but not the address of another
// DHCP server or of another server block.
func TestServerIdentifiers(t *testing.T) {
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}

	useHostAddresses(t, net.IP{127, 0, 0, 1}, net.IP{10, 0, 0, 1}, net.IP{10, 66, 0, 1})

	for name, tc := range map[string]struct {
		id       net.IP
		answered bool
	}{
		"its address":                  {net.IP{127, 0, 0, 1}, true},
		"another address of this host": {net.IP{10, 0, 0, 1}, true},
		"another DHCP server":          {net.IP{10, 99, 0, 5}, false},
		"another server block":         {net.IP{10, 66, 0, 1}, false},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startServers(t, `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
}

10.66.0.1/24 {
	interface lo
	database memory
}
`)["127.0.0.1"]

			request, err := dhcpv4.NewDiscovery(client,
				dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
				dhcpv4.WithOption(dhcpv4.OptServerIdentifier(tc.id)),
				dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.IP{127, 0, 0, 100})),
			)
			require.NoError(t, err)

			if tc.answered {
				ack := conn.exchange(t, request)
				assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
				assert.Equal(t, "127.0.0.1", ack.ServerIdentifier().String())
			} else {
				conn.ignored(t, request)
			}
		})
	}
}

// TestBootReply checks that the server ignores messages from other servers:
// the 'op' field of each message from a client is BOOTREQUEST (RFC 2131,
// section 3).
func TestBootReply(t *testing.T) {
	conn := startApp(t, servingDhcpfile)

	discover, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01})
	require.NoError(t, err)

	for _, op := range []dhcpv4.OpcodeType{dhcpv4.OpcodeBootReply, 0, 3} {
		discover.OpCode = op
		conn.ignored(t, discover)
	}

	discover.OpCode = dhcpv4.OpcodeBootRequest
	offer := conn.exchange(t, discover)
	assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
	assert.Equal(t, dhcpv4.OpcodeBootReply, offer.OpCode)
}

// TestConfiguredInterface checks that a server uses the interface that is
// configured for it, also if the interface has no hardware address, like the
// loopback interface, instead of another one that has the server's address.
func TestConfiguredInterface(t *testing.T) {
	useHostAddresses(t, net.IP{10, 66, 0, 1})

	var used string
	app := provisionApp(t, "10.66.0.1/24 {\n\tinterface lo\n\tdatabase memory\n}\n", nil)
	for _, srv := range app.Servers {
		used = srv.InterfaceName()
	}

	assert.Equal(t, "lo", used)
}
