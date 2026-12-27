package dhcpserver_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// relayDhcpfile serves the subnet that the server is on, and two others
// whose relay agents forward the messages of their clients to the server.
const relayDhcpfile = `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
}

10.88.0.0/16 {
	interface lo
	database memory
	range 10.88.5.100 10.88.5.200
}

10.88.0.0/24 {
	interface lo
	database memory
	option router 10.88.0.1
	range 10.88.0.100 10.88.0.200
}
`

// TestRelay checks that the server serves clients whose messages a relay
// agent forwards: they get an address of the subnet of the relay agent (RFC
// 2131, section 4.3.1), and all responses are sent to the DHCP server port of
// the relay agent (section 4.1).
func TestRelay(t *testing.T) {
	var (
		client   = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		serverIP = net.IP{127, 0, 0, 1}
		relay    = net.IP{10, 88, 0, 1}
		address  = net.IP{10, 88, 0, 100}
	)

	useHostAddresses(t, serverIP)

	// relayed returns msg as the relay agent with the address giaddr forwards
	// it, and the address that the server receives it from
	relayed := func(msg *dhcpv4.DHCPv4, giaddr net.IP) (*dhcpv4.DHCPv4, net.Addr) {
		msg.GatewayIPAddr = giaddr
		msg.HopCount++

		addr := frameAddr(net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02}, net.IP{127, 0, 0, 2}, serverIP)
		addr.Port = dhcpv4.ServerPort

		return msg, addr
	}

	discover := func(t *testing.T) *dhcpv4.DHCPv4 {
		t.Helper()

		msg, err := dhcpv4.NewDiscovery(client)
		require.NoError(t, err)

		return msg
	}

	toRelay := func(t *testing.T, to net.Addr, giaddr net.IP) {
		t.Helper()

		assert.Equal(t, (&net.UDPAddr{IP: giaddr, Port: 67}).String(), to.String())
		assert.IsType(t, &net.UDPAddr{}, to, "the response must be routed")
	}

	start := func(t *testing.T) *fakeConn {
		t.Helper()

		// the servers of the other subnets use the connection of the first
		conns := startServers(t, relayDhcpfile)
		require.Len(t, conns, 1)

		return conns[serverIP.String()]
	}

	t.Run("lease", func(t *testing.T) {
		conn := start(t)

		msg, addr := relayed(discover(t), relay)
		offer, to := conn.exchangeAddr(t, msg, addr)
		assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
		assert.Equal(t, address.String(), offer.YourIPAddr.String())
		assert.Equal(t, relay.String(), offer.GatewayIPAddr.String())
		assert.Equal(t, serverIP.String(), offer.ServerIdentifier().String())
		assert.Equal(t, "255.255.255.0", net.IP(offer.SubnetMask()).String())
		if assert.Len(t, offer.Router(), 1) {
			assert.Equal(t, relay.String(), offer.Router()[0].String())
		}
		toRelay(t, to, relay)

		request, err := dhcpv4.NewRequestFromOffer(offer)
		require.NoError(t, err)
		msg, addr = relayed(request, relay)
		ack, to := conn.exchangeAddr(t, msg, addr)
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Equal(t, address.String(), ack.YourIPAddr.String())
		toRelay(t, to, relay)

		// The client sends the message to renew its lease directly to the
		// server, so it has no relay agent (RFC 2131, section 4.3.2)
		router := net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02}
		ack, to = conn.exchangeAddr(t, renewRequest(t, client, address), frameAddr(router, address, serverIP))
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Equal(t, address.String(), ack.YourIPAddr.String())
		assert.Equal(t, "<02:00:00:00:00:02>10.88.0.100:68", to.String())

		// and broadcasts the one to rebind it, which is relayed
		msg, addr = relayed(renewRequest(t, client, address), relay)
		ack, to = conn.exchangeAddr(t, msg, addr)
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		toRelay(t, to, relay)
	})

	t.Run("broadcast bit", func(t *testing.T) {
		msg, addr := relayed(discover(t), relay)
		msg.SetBroadcast()
		offer, to := start(t).exchangeAddr(t, msg, addr)
		assert.True(t, offer.IsBroadcast(), "the relay agent must be told to broadcast")
		toRelay(t, to, relay)
	})

	t.Run("smaller subnet", func(t *testing.T) {
		giaddr := net.IP{10, 88, 5, 1}
		msg, addr := relayed(discover(t), giaddr)
		offer, to := start(t).exchangeAddr(t, msg, addr)
		assert.Equal(t, "10.88.5.100", offer.YourIPAddr.String())
		toRelay(t, to, giaddr)
	})

	// for example an access point that adds relay agent information
	t.Run("relay agent on the subnet of the server", func(t *testing.T) {
		giaddr := net.IP{127, 0, 0, 2}
		msg, addr := relayed(discover(t), giaddr)
		offer, to := start(t).exchangeAddr(t, msg, addr)
		assert.Equal(t, "127.0.0.100", offer.YourIPAddr.String())
		toRelay(t, to, giaddr)
	})

	t.Run("client that moved", func(t *testing.T) {
		conn := start(t)

		// to the subnet of the relay agent
		msg, addr := relayed(rebootRequest(t, client, net.IP{127, 0, 0, 100}), relay)
		nak, to := conn.exchangeAddr(t, msg, addr)
		assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
		assert.True(t, nak.IsBroadcast())
		toRelay(t, to, relay)

		// from the subnet of the relay agent to the one of the server
		nak, _ = conn.exchangeAddr(t, rebootRequest(t, client, address), frameAddr(client, net.IPv4zero, net.IPv4bcast))
		assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
		nak, _ = conn.exchangeAddr(t, renewRequest(t, client, address), frameAddr(client, address, net.IPv4bcast))
		assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
	})

	// the DHCPACK is sent directly to the client (RFC 2131, section 4.3.5)
	t.Run("inform", func(t *testing.T) {
		conn := start(t)
		ip := net.IP{10, 88, 0, 7}

		msg, addr := relayed(informRequest(t, client, ip), relay)
		ack, to := conn.exchangeAddr(t, msg, addr)
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Len(t, ack.Router(), 1)
		assert.Equal(t, "10.88.0.7:68", to.String())
		assert.IsType(t, &net.UDPAddr{}, to)

		ack, _ = conn.exchangeAddr(t, informRequest(t, client, ip), frameAddr(client, ip, serverIP))
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Len(t, ack.Router(), 1)
	})

	t.Run("subnet that isn't served", func(t *testing.T) {
		logged := logtest.Capture(t)
		conn := start(t)

		msg, addr := relayed(discover(t), net.IP{10, 99, 0, 1})
		logged.Messages(t)
		conn.ignoredAddr(t, msg, addr)

		warnings := find(logged.Messages(t), "ignoring DISCOVER of 00:aa:bb:cc:dd:01: no subnet with the relay agent 10.99.0.1 is served")
		require.Len(t, warnings, 1)
		assert.Equal(t, "warn", warnings[0]["level"])
	})

	t.Run("client on the subnet of the server", func(t *testing.T) {
		offer, to := start(t).exchangeAddr(t, discover(t), frameAddr(client, net.IPv4zero, net.IPv4bcast))
		assert.Equal(t, "127.0.0.100", offer.YourIPAddr.String())
		assert.Equal(t, "<00:aa:bb:cc:dd:01>127.0.0.100:68", to.String())
	})
}

// TestRelayedSubnetsOnly checks a server that isn't on any of the subnets it
// serves: it only serves clients of relay agents, and keeps the leases of
// each subnet in a database file of its own by default.
func TestRelayedSubnetsOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	useHostAddresses(t, net.IP{127, 0, 0, 1})

	conns := startServers(t, `
10.88.0.0/24 {
	interface lo
	range 10.88.0.100 10.88.0.200
}

10.88.0.0/16 {
	interface lo
	range 10.88.5.100 10.88.5.200
}

10.99.0.0/24 {
	interface lo
	range 10.99.0.100 10.99.0.200
}
`)
	require.Len(t, conns, 1)
	conn := conns["127.0.0.1"]

	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	for _, subnet := range []byte{88, 99} {
		discover, err := dhcpv4.NewDiscovery(client, dhcpv4.WithRelay(net.IP{10, subnet, 0, 1}))
		require.NoError(t, err)
		offer := conn.exchange(t, discover)
		assert.Equal(t, net.IP{10, subnet, 0, 100}.String(), offer.YourIPAddr.String())
		assert.Equal(t, "127.0.0.1", offer.ServerIdentifier().String())
	}

	discover, err := dhcpv4.NewDiscovery(client)
	require.NoError(t, err)
	conn.ignoredAddr(t, discover, frameAddr(client, net.IPv4zero, net.IPv4bcast))

	files, err := filepath.Glob("*.db")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"10.88.0.0-16.db", "10.88.0.0-24.db", "10.99.0.0-24.db"}, files)
}

// TestRelayedPartOfNetwork checks that the server serves clients of relay
// agents on a subnet that is a part of the larger network that this host is
// on: an address of that network isn't one of this host.
func TestRelayedPartOfNetwork(t *testing.T) {
	useHostAddresses(t, net.IP{127, 0, 0, 1})

	conns := startServers(t, "127.5.0.0/24 {\n\tinterface lo\n\tdatabase memory\n\trange 127.5.0.100 127.5.0.200\n}\n")
	require.Len(t, conns, 1)
	conn := conns["127.0.0.1"]
	require.NotNil(t, conn, "the server must use the address of the interface")

	discover, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}, dhcpv4.WithRelay(net.IP{127, 5, 0, 1}))
	require.NoError(t, err)
	offer := conn.exchange(t, discover)
	assert.Equal(t, "127.5.0.100", offer.YourIPAddr.String())
	assert.Equal(t, "127.0.0.1", offer.ServerIdentifier().String())
}

// TestRelayedSubnetWithoutInterface checks that the error for a subnet that
// this host isn't on tells how to serve it.
func TestRelayedSubnetWithoutInterface(t *testing.T) {
	useHostAddresses(t, net.IP{127, 0, 0, 1})

	_, app, err := adapt(t, "10.88.0.0/24 {\n\tdatabase memory\n}\n")
	require.NoError(t, err)

	t.Cleanup(dhcpserver.SetListenDHCP(func(zerolog.Logger, net.IP, *net.Interface) (net.PacketConn, error) {
		return nil, os.ErrInvalid
	}))

	err = app.Servers[0].Provision(newCaddyContext(t))
	assert.EqualError(t, err, "failed to find interface for subnet 10.88.0.0/24: no interface has the address 10.88.0.0. To serve clients of DHCP relay agents on the subnet, configure the interface that receives the messages of the relay agents")
}

// TestMissingServerAddress checks that a server block with the address of a
// host that this host doesn't have fails, instead of only serving clients of
// relay agents: the address may only be missing while this host boots.
func TestMissingServerAddress(t *testing.T) {
	useHostAddresses(t, net.IP{127, 0, 0, 1})

	_, app, err := adapt(t, "10.88.0.1/24 {\n\tinterface lo\n\tdatabase memory\n}\n")
	require.NoError(t, err)

	err = app.Servers[0].Provision(newCaddyContext(t))
	assert.EqualError(t, err, "failed to find interface for subnet 10.88.0.0/24: this host doesn't have the address 10.88.0.1. To serve clients of DHCP relay agents on a subnet that this host isn't on, configure the address of the subnet, 10.88.0.0/24")
}

// TestRelayedBroadcast checks that a message that a relay agent sends to all
// hosts, or to an address that no server has, is served once, although all
// servers on the interface receive it.
func TestRelayedBroadcast(t *testing.T) {
	var (
		client = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		first  = net.IP{127, 0, 0, 1}
		second = net.IP{10, 66, 0, 1}
		other  = net.IP{10, 77, 0, 1} // of this host, but of no server
	)

	useHostAddresses(t, first, second, other)

	for _, dst := range []net.IP{net.IPv4bcast, other} {
		for name, tc := range map[string]struct {
			giaddr, offered net.IP
			server          net.IP // whose connection the offer is sent through
		}{
			"first server":        {net.IP{127, 0, 0, 9}, net.IP{127, 0, 0, 100}, first},
			"second server":       {net.IP{10, 66, 0, 9}, net.IP{10, 66, 0, 100}, second},
			"subnet of no server": {net.IP{10, 88, 0, 9}, net.IP{10, 88, 0, 100}, first},
		} {
			t.Run(name+" "+dst.String(), func(t *testing.T) {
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

10.88.0.0/24 {
	interface lo
	database memory
	range 10.88.0.100 10.88.0.200
}
`)
				require.Len(t, conns, 2)

				discover, err := dhcpv4.NewDiscovery(client, dhcpv4.WithRelay(tc.giaddr))
				require.NoError(t, err)
				addr := frameAddr(client, tc.giaddr, dst)

				for ip, conn := range conns {
					if ip != tc.server.String() {
						conn.ignoredAddr(t, discover, addr)
						continue
					}

					offer, _ := conn.exchangeAddr(t, discover, addr)
					assert.Equal(t, tc.offered.String(), offer.YourIPAddr.String())
				}
			})
		}
	}
}

// newCaddyContext returns a context to provision modules with, which is
// canceled when the test ends.
func newCaddyContext(t *testing.T) caddy.Context {
	t.Helper()

	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)

	return ctx
}
