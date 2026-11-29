package dhcpserver_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownAddressDhcpfile is a Dhcpfile whose range starts with the address of
// the server.
const ownAddressDhcpfile = `
127.0.0.1/8 {
	database %s
	lease 1h
	range 127.0.0.1 127.0.0.10
}
`

// TestServerAddress checks that no client gets the address of the server,
// although a range has it. A server only offers addresses that are available
// (RFC 2131, sections 3.1 and 4.3.1), which the address it uses itself isn't,
// and it refuses requests that it can't satisfy with a DHCPNAK (sections 3.1
// and 4.3.2), unless they are from a rebooting client that it has no record
// of, which it must not answer (section 4.3.2).
func TestServerAddress(t *testing.T) {
	serverIP := net.IP{127, 0, 0, 1}
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}

	// the server offers the next address of the range
	discover := func(t *testing.T, conn *fakeConn, modifiers ...dhcpv4.Modifier) {
		t.Helper()

		discover, err := dhcpv4.NewDiscovery(client, modifiers...)
		require.NoError(t, err)

		offer := conn.exchange(t, discover)
		assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
		assert.Equal(t, "127.0.0.2", offer.YourIPAddr.String())
	}

	// the server refuses the request, and the client then gets another
	// address
	refused := func(t *testing.T, conn *fakeConn, modifiers ...dhcpv4.Modifier) {
		t.Helper()

		request, err := dhcpv4.New(append([]dhcpv4.Modifier{
			dhcpv4.WithHwAddr(client),
			dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		}, modifiers...)...)
		require.NoError(t, err)

		nak := conn.exchange(t, request)
		assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
		assert.True(t, nak.YourIPAddr.IsUnspecified(), "yiaddr %s", nak.YourIPAddr)

		conn.leaseAddress(t, client, "127.0.0.2")
	}

	for name, test := range map[string]func(t *testing.T, conn *fakeConn){
		"DISCOVER": func(t *testing.T, conn *fakeConn) {
			discover(t, conn)
		},
		// the address a client asks for is offered if it's valid and not
		// allocated
		"DISCOVER for the address": func(t *testing.T, conn *fakeConn) {
			discover(t, conn, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(serverIP)))
		},
		// a client that selected the server, which never offers the address
		"REQUEST while selecting": func(t *testing.T, conn *fakeConn) {
			refused(t, conn,
				dhcpv4.WithOption(dhcpv4.OptServerIdentifier(serverIP)),
				dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(serverIP)),
			)
		},
		// a client that reboots, which the server has no record of
		"REQUEST after a reboot": func(t *testing.T, conn *fakeConn) {
			conn.ignored(t, rebootRequest(t, client, serverIP))
			conn.leaseAddress(t, client, "127.0.0.2")
		},
		// a client that tries to extend a lease of the address
		"REQUEST to renew": func(t *testing.T, conn *fakeConn) {
			refused(t, conn, dhcpv4.WithClientIP(serverIP))
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			app := startAppWithConn(t, fmt.Sprintf(ownAddressDhcpfile, "memory"), conn)

			test(t, conn)

			// the address of the server is neither leased nor reserved
			db := app.Servers[0].Database

			leases, err := db.Leases(context.Background())
			require.NoError(t, err)

			reserved, err := db.ReservedAddresses(context.Background())
			require.NoError(t, err)

			for _, l := range leases {
				assert.NotEqual(t, serverIP.String(), l.Address.String())
			}
			assert.Nil(t, reserved.FindIP(serverIP))
		})
	}
}

// TestServerAddressLeasedBefore checks that a client that leased the address
// of the server, from a NextDHCP that didn't keep the address from clients,
// can't extend its lease, and gets another address when it asks for one.
func TestServerAddressLeasedBefore(t *testing.T) {
	ctx := context.Background()
	serverIP := net.IP{127, 0, 0, 1}
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}

	for name, ask := range map[string]func(t *testing.T, conn *fakeConn){
		// the client extends its lease, which the server refuses
		"renews": func(t *testing.T, conn *fakeConn) {
			assert.Equal(t, dhcpv4.MessageTypeNak, conn.renew(t, client, serverIP).MessageType())
		},
		// The client reboots, and the server has a record of it, so it
		// refuses the address, although refusing it removes the record
		"reboots": func(t *testing.T, conn *fakeConn) {
			assert.Equal(t, dhcpv4.MessageTypeNak, conn.request(t, client, serverIP).MessageType())
		},
		// the client lost its lease, for example as it was replaced
		"discovers": func(*testing.T, *fakeConn) {},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "leases.db")

			store, err := storage.Open("bolt", map[string][]string{"file": {file}})
			require.NoError(t, err)
			require.NoError(t, store.Create(ctx, serverIP, lease.HardwareAddrID(client), true, time.Now().Add(time.Hour)))
			require.NoError(t, store.(io.Closer).Close())

			conn := newFakeConn()
			app := startAppWithConn(t, fmt.Sprintf(ownAddressDhcpfile, "bolt "+file), conn)

			// the client may still use the address until it asks for one
			leases, err := app.Servers[0].Database.Leases(ctx)
			require.NoError(t, err)
			require.Len(t, leases, 1)
			assert.Equal(t, serverIP.String(), leases[0].Address.String())

			ask(t, conn)
			conn.leaseAddress(t, client, "127.0.0.2")

			leases, err = app.Servers[0].Database.Leases(ctx)
			require.NoError(t, err)
			require.Len(t, leases, 1)
			assert.Equal(t, "127.0.0.2", leases[0].Address.String())
		})
	}
}

// TestServerAddressStatic checks that a server whose address is assigned to
// a client fails to provision.
func TestServerAddressStatic(t *testing.T) {
	_, app, err := adapt(t, `
127.0.0.1/8 {
	database memory
	static 00:aa:bb:cc:dd:ee 127.0.0.1
}
`)
	require.NoError(t, err)

	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()

	err = app.Provision(ctx)
	assert.ErrorContains(t, err, "failed to reserve static IP 127.0.0.1 for client 00:aa:bb:cc:dd:ee: IP is not available to clients: it is the address of the server")
	assert.NoError(t, app.Cleanup())
}

// TestSubnetAddressesNotLeased checks that no client gets the network or the
// broadcast address of the subnet, which no host can have (RFC 1122, section
// 3.2.1.3), although a range has them.
func TestSubnetAddressesNotLeased(t *testing.T) {
	const dhcpfile = `
127.0.0.1/8 {
	database memory
	%s
}
`

	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}

	for name, tc := range map[string]struct {
		ranges  string // a range with the address
		address net.IP
		offered string // the address of the range that a client gets
		reason  string
	}{
		// the range starts with the network address and the address of the
		// server
		"network address": {
			ranges:  "range 127.0.0.0 127.0.0.2",
			address: net.IP{127, 0, 0, 0},
			offered: "127.0.0.2",
			reason:  "it is the network address of the subnet",
		},
		"broadcast address": {
			ranges:  "range 127.255.255.254 127.255.255.255",
			address: net.IP{127, 255, 255, 255},
			offered: "127.255.255.254",
			reason:  "it is the broadcast address of the subnet",
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startApp(t, fmt.Sprintf(dhcpfile, tc.ranges))

			discover, err := dhcpv4.NewDiscovery(client, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(tc.address)))
			require.NoError(t, err)

			offer := conn.exchange(t, discover)
			assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
			assert.Equal(t, tc.offered, offer.YourIPAddr.String())

			nak := conn.exchange(t, selectRequest(t, client, tc.address))
			assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())

			conn.leaseAddress(t, client, tc.offered)

			// and the address can't be assigned to a client
			_, app, err := adapt(t, fmt.Sprintf(dhcpfile, "static 00:aa:bb:cc:dd:ee "+tc.address.String()))
			require.NoError(t, err)

			ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
			defer cancel()

			assert.ErrorContains(t, app.Provision(ctx), "IP is not available to clients: "+tc.reason)
			assert.NoError(t, app.Cleanup())
		})
	}
}
