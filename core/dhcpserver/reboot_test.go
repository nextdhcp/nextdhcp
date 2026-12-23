package dhcpserver_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRebootingClient checks how the server answers the DHCPREQUEST of a
// client that reboots and asks whether the address it remembers is still its
// own, without naming a server (RFC 2131, section 4.3.2). The server
// acknowledges the address if it has it for the client, and refuses it if it
// knows that the client has another one, or that the address is of another
// network. It must remain silent if it has no record of the client, which
// another DHCP server on the network may have leased the address to.
func TestRebootingClient(t *testing.T) {
	const dhcpfile = `
127.0.0.1/8 {
	database memory
	lease 1h
	static aa:bb:cc:dd:ee:ff 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`

	var (
		ctx          = context.Background()
		client       = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		other        = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
		staticClient = net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}

		staticIP = net.IP{127, 0, 0, 50}
		first    = net.IP{127, 0, 0, 100} // the first address of the range
		second   = net.IP{127, 0, 0, 101}
	)

	// leases returns the addresses that are leased, with their clients
	leases := func(t *testing.T, app *dhcpserver.App) map[string]string {
		t.Helper()

		all, err := app.Servers[0].Database.Leases(ctx)
		require.NoError(t, err)

		leased := make(map[string]string)
		for _, l := range all {
			leased[l.Address.String()] = string(l.ID)
		}

		return leased
	}

	// expire leases ip to cli with a lease that expired an hour ago
	expire := func(t *testing.T, app *dhcpserver.App, ip net.IP, cli net.HardwareAddr) {
		t.Helper()

		_, err := app.Servers[0].Database.Lease(ctx, ip, lease.NewClient(cli), -time.Hour, true)
		require.NoError(t, err)
	}

	acknowledged := func(t *testing.T, resp *dhcpv4.DHCPv4, ip net.IP) {
		t.Helper()

		assert.Equal(t, dhcpv4.MessageTypeAck, resp.MessageType())
		assert.Equal(t, ip.String(), resp.YourIPAddr.String())
	}

	refused := func(t *testing.T, resp *dhcpv4.DHCPv4) {
		t.Helper()

		assert.Equal(t, dhcpv4.MessageTypeNak, resp.MessageType())
		assert.True(t, resp.YourIPAddr.IsUnspecified(), "yiaddr %s", resp.YourIPAddr)
	}

	for name, test := range map[string]func(t *testing.T, app *dhcpserver.App, conn *fakeConn){
		// the server has knowledge of the client's configuration
		// parameters (RFC 2131, section 3.2)
		"its address": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.leaseAddress(t, client, first.String())

			ack := conn.request(t, client, first)
			acknowledged(t, ack, first)

			// the client keeps the lease it has
			assert.Greater(t, ack.IPAddressLeaseTime(0), 59*time.Minute)
			assert.Equal(t, map[string]string{first.String(): client.String()}, leases(t, app))
		},
		// the server still has the address for the client, so it leases
		// it again
		"its address, whose lease expired": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			expire(t, app, first, client)

			ack := conn.request(t, client, first)
			acknowledged(t, ack, first)
			assert.Equal(t, time.Hour, ack.IPAddressLeaseTime(0))
		},
		// a client that left out the server identifier when it requested
		// the address the server offered
		"the address it was offered": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			discover, err := dhcpv4.NewDiscovery(client)
			require.NoError(t, err)
			require.Equal(t, first.String(), conn.exchange(t, discover).YourIPAddr.String())

			acknowledged(t, conn.request(t, client, first), first)
			assert.Equal(t, map[string]string{first.String(): client.String()}, leases(t, app))
		},
		"its static address": func(t *testing.T, _ *dhcpserver.App, conn *fakeConn) {
			acknowledged(t, conn.request(t, staticClient, staticIP), staticIP)
		},

		// the client's notion of its address is incorrect
		"another address than its lease": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.leaseAddress(t, client, first.String())

			refused(t, conn.request(t, client, second))
			assert.Equal(t, map[string]string{first.String(): client.String()}, leases(t, app))
		},
		"another address than its static one": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			refused(t, conn.request(t, staticClient, first))
			assert.Empty(t, leases(t, app))
		},
		// the client moved to this network
		"an address of another network": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			refused(t, conn.request(t, client, net.IP{10, 0, 0, 5}))
			assert.Empty(t, leases(t, app))
		},

		// the server has no record of the client
		"a free address of a range": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.ignored(t, rebootRequest(t, client, first))
			assert.Empty(t, leases(t, app))

			// the address is neither leased to nor reserved for the client
			conn.leaseAddress(t, other, first.String())
		},
		"an address outside the ranges": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.ignored(t, rebootRequest(t, client, net.IP{127, 0, 0, 20}))
			assert.Empty(t, leases(t, app))
		},
		"the address of another client": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.leaseAddress(t, other, first.String())

			conn.ignored(t, rebootRequest(t, client, first))
			assert.Equal(t, map[string]string{first.String(): other.String()}, leases(t, app))
		},
		"the static address of another client": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.ignored(t, rebootRequest(t, client, staticIP))
			assert.Empty(t, leases(t, app))
		},
		// An address that the server only offered to the client, or whose
		// lease expired, doesn't tell which address the client has now
		"another address than it was offered": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			discover, err := dhcpv4.NewDiscovery(client)
			require.NoError(t, err)
			require.Equal(t, first.String(), conn.exchange(t, discover).YourIPAddr.String())

			conn.ignored(t, rebootRequest(t, client, second))
			assert.Empty(t, leases(t, app))

			// the client can still request the address it was offered
			acknowledged(t, conn.exchange(t, selectRequest(t, client, first)), first)
		},
		"another address than its lease that expired": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			expire(t, app, first, client)

			conn.ignored(t, rebootRequest(t, client, second))
			assert.Equal(t, map[string]string{first.String(): client.String()}, leases(t, app))
		},

		// A client that renews its lease is no rebooting client: the server
		// still leases it a free address of a range that it has no record
		// of, and refuses any other
		"renewing without record": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			acknowledged(t, conn.renew(t, client, first), first)
			assert.Equal(t, map[string]string{first.String(): client.String()}, leases(t, app))

			refused(t, conn.renew(t, other, net.IP{127, 0, 0, 20}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			app := startAppWithConn(t, dhcpfile, conn)

			test(t, app, conn)
		})
	}
}

// TestRebootingClientWarning checks that the server warns about a rebooting
// client that it doesn't answer, as RFC 2131, section 4.3.2, suggests.
func TestRebootingClientWarning(t *testing.T) {
	logged := logtest.Capture(t)

	conn := startApp(t, servingDhcpfile)
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}

	logged.Messages(t)
	conn.ignored(t, rebootRequest(t, client, net.IP{127, 0, 0, 100}))

	warnings := find(logged.Messages(t), "not answering the DHCPREQUEST of rebooting client")
	require.Len(t, warnings, 1)
	assert.Equal(t, "warn", warnings[0]["level"])
	assert.Equal(t, "00:aa:bb:cc:dd:01", warnings[0]["hwaddr"])
	assert.Equal(t, "not answering the DHCPREQUEST of rebooting client 00:aa:bb:cc:dd:01 for IP 127.0.0.100: the server has no record of the client, which another DHCP server may have leased the address to", warnings[0]["message"])
}

// TestRebindingClient checks how the server answers the DHCPREQUEST that a
// client broadcasts to any server to extend its lease, as the one that leased
// it the address doesn't answer. The server extends the lease if it leases the
// address, but should not refuse it without accurate information, as the
// address may be leased by another server (RFC 2131, section 3.2).
func TestRebindingClient(t *testing.T) {
	var (
		ctx    = context.Background()
		client = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		other  = lease.NewClient(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02})

		inRange = net.IP{127, 0, 0, 100}
		outside = net.IP{127, 0, 0, 77} // for example of the range of another server
	)

	for name, tc := range map[string]struct {
		leases   map[string]lease.Client // by their addresses
		ciaddr   net.IP
		expected dhcpv4.MessageType // none if the server must not answer
	}{
		"its lease": {
			leases:   map[string]lease.Client{inRange.String(): lease.NewClient(client)},
			ciaddr:   inRange,
			expected: dhcpv4.MessageTypeAck,
		},
		"free address of a range": {
			ciaddr:   inRange,
			expected: dhcpv4.MessageTypeAck,
		},
		"address that the server doesn't lease": {
			ciaddr: outside,
		},

		// the information of the server is accurate
		"lease of another client": {
			leases:   map[string]lease.Client{inRange.String(): other},
			ciaddr:   inRange,
			expected: dhcpv4.MessageTypeNak,
		},
		"another address than its lease": {
			leases:   map[string]lease.Client{inRange.String(): lease.NewClient(client)},
			ciaddr:   outside,
			expected: dhcpv4.MessageTypeNak,
		},
		"address of another network": {
			ciaddr:   net.IP{10, 0, 0, 5},
			expected: dhcpv4.MessageTypeNak,
		},
	} {
		t.Run(name, func(t *testing.T) {
			logged := logtest.Capture(t)
			conn := newFakeConn()
			db := startAppWithConn(t, servingDhcpfile, conn).Servers[0].Database

			for ip, cli := range tc.leases {
				_, err := db.Lease(ctx, net.ParseIP(ip).To4(), cli, time.Hour, true)
				require.NoError(t, err)
			}

			request := renewRequest(t, client, tc.ciaddr)
			addr := frameAddr(client, tc.ciaddr, net.IPv4bcast)

			if tc.expected == dhcpv4.MessageTypeNone {
				logged.Messages(t)
				conn.ignoredAddr(t, request, addr)
				assert.Len(t, find(logged.Messages(t), "not answering the DHCPREQUEST of rebinding client 00:aa:bb:cc:dd:01 for IP 127.0.0.77"), 1)

				// but it refuses a client that takes it for its server
				nak, _ := conn.exchangeAddr(t, request, frameAddr(client, tc.ciaddr, net.IP{127, 0, 0, 1}))
				assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())

				return
			}

			resp, _ := conn.exchangeAddr(t, request, addr)
			assert.Equal(t, tc.expected, resp.MessageType())
		})
	}
}

// TestRebindingStaticAddress checks that the server refuses a client that
// rebinds the static address of another client, also after that client
// released it: the address stays reserved for it.
func TestRebindingStaticAddress(t *testing.T) {
	var (
		client       = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		staticClient = lease.NewClient(net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
		staticIP     = net.IP{127, 0, 0, 50}
	)

	for name, released := range map[string]bool{"leased": false, "released": true} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			db := startAppWithConn(t, `
127.0.0.1/8 {
	database memory
	static aa:bb:cc:dd:ee:ff 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`, conn).Servers[0].Database

			conn.leaseAddress(t, staticClient.HwAddr, staticIP.String())
			if released {
				require.NoError(t, db.Release(context.Background(), staticIP, &staticClient))
			}

			nak, _ := conn.exchangeAddr(t, renewRequest(t, client, staticIP), frameAddr(client, staticIP, net.IPv4bcast))
			assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
		})
	}
}
