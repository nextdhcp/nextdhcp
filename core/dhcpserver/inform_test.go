package dhcpserver_test

import (
	"context"
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// informDhcpfile configures lease time parameters with the option plugin,
// which a DHCPACK that answers a DHCPINFORM must not have anyway.
const informDhcpfile = `
127.0.0.1/8 {
	database memory
	option router 127.0.0.1
	option 0x33 00000e10
	option 0x3a 00000708
	option 0x3b 00000c4e
	servername nextdhcp
	next-server 127.0.0.2
	lease 1h
	static aa:bb:cc:dd:ee:ff 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`

// informRequest returns the DHCPINFORM of client, whose address is ciaddr,
// which asks for the subnet mask, the router and the lease time parameters.
func informRequest(t *testing.T, client net.HardwareAddr, ciaddr net.IP) *dhcpv4.DHCPv4 {
	t.Helper()

	inform, err := dhcpv4.New(
		dhcpv4.WithHwAddr(client),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeInform),
		dhcpv4.WithClientIP(ciaddr),
		dhcpv4.WithRequestedOptions(
			dhcpv4.OptionSubnetMask,
			dhcpv4.OptionRouter,
			dhcpv4.OptionIPAddressLeaseTime,
			dhcpv4.OptionRenewTimeValue,
			dhcpv4.OptionRebindingTimeValue,
		),
	)
	require.NoError(t, err)

	return inform
}

// TestInform checks that the server answers the DHCPINFORM of a client that
// has an address configured by other means with a DHCPACK that has the
// parameters it asks for, without allocating an address, checking for a
// lease, filling in yiaddr or sending lease time parameters (RFC 2131,
// sections 3.4 and 4.3.5, and table 3).
func TestInform(t *testing.T) {
	var (
		ctx          = context.Background()
		client       = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		other        = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
		staticClient = net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	)

	// state returns the leases and the reservations of the database
	state := func(t *testing.T, app *dhcpserver.App) ([]lease.Lease, lease.ReservedAddressList) {
		t.Helper()

		db := app.Servers[0].Database

		leases, err := db.Leases(ctx)
		require.NoError(t, err)

		reserved, err := db.ReservedAddresses(ctx)
		require.NoError(t, err)

		return leases, reserved
	}

	// acknowledged sends the DHCPINFORM of cli for ciaddr, checks the
	// DHCPACK, and checks that the database didn't change
	acknowledged := func(t *testing.T, app *dhcpserver.App, conn *fakeConn, cli net.HardwareAddr, ciaddr net.IP) {
		t.Helper()

		leases, reserved := state(t, app)

		inform := informRequest(t, cli, ciaddr)
		ack := conn.exchange(t, inform)

		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Equal(t, inform.TransactionID, ack.TransactionID)
		assert.Equal(t, cli.String(), ack.ClientHWAddr.String())
		assert.Equal(t, "127.0.0.1", ack.ServerIdentifier().String())
		assert.True(t, ack.YourIPAddr.IsUnspecified(), "yiaddr %s", ack.YourIPAddr)

		for _, code := range []dhcpv4.OptionCode{
			dhcpv4.OptionIPAddressLeaseTime,
			dhcpv4.OptionRenewTimeValue,
			dhcpv4.OptionRebindingTimeValue,
		} {
			assert.False(t, ack.Options.Has(code), "the DHCPACK has option %s", code)
		}

		// the parameters that the client asks for, and those the server
		// sets for all clients
		assert.Equal(t, "255.0.0.0", net.IP(ack.SubnetMask()).String())
		if assert.Len(t, ack.Router(), 1) {
			assert.Equal(t, "127.0.0.1", ack.Router()[0].String())
		}
		assert.Equal(t, "nextdhcp", ack.ServerHostName)
		assert.Equal(t, "127.0.0.2", ack.ServerIPAddr.String())

		afterLeases, afterReserved := state(t, app)
		assert.Equal(t, leases, afterLeases)
		assert.Equal(t, reserved, afterReserved)
	}

	for name, test := range map[string]func(t *testing.T, app *dhcpserver.App, conn *fakeConn){
		"address outside the ranges": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			acknowledged(t, app, conn, client, net.IP{127, 0, 0, 77})
		},
		// no address is allocated, so a client that asks for one later gets
		// the first address of the range
		"free address of a range": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			acknowledged(t, app, conn, client, net.IP{127, 0, 0, 100})
			conn.leaseAddress(t, other, "127.0.0.100")
		},
		// the client keeps its lease as it is
		"its lease": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.leaseAddress(t, client, "127.0.0.100")
			acknowledged(t, app, conn, client, net.IP{127, 0, 0, 100})
		},
		// the server must not check for an existing lease
		"lease of another client": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			conn.leaseAddress(t, other, "127.0.0.100")
			acknowledged(t, app, conn, client, net.IP{127, 0, 0, 100})
		},
		"its static address": func(t *testing.T, app *dhcpserver.App, conn *fakeConn) {
			acknowledged(t, app, conn, staticClient, net.IP{127, 0, 0, 50})
		},

		// The address of the client is checked for consistency, and there
		// is no address to send the DHCPACK to without one
		"no client address": func(t *testing.T, _ *dhcpserver.App, conn *fakeConn) {
			conn.ignored(t, informRequest(t, client, net.IPv4zero))
		},
		"address of another network": func(t *testing.T, _ *dhcpserver.App, conn *fakeConn) {
			conn.ignored(t, informRequest(t, client, net.IP{10, 0, 0, 5}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			app := startAppWithConn(t, informDhcpfile, conn)

			test(t, app, conn)
		})
	}
}

// TestInformWarning checks that the server warns about a DHCPINFORM that it
// doesn't answer, as its client address isn't an address of the subnet.
func TestInformWarning(t *testing.T) {
	logged := logtest.Capture(t)

	conn := startApp(t, servingDhcpfile)
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}

	logged.Messages(t)
	conn.ignored(t, informRequest(t, client, net.IP{10, 0, 0, 5}))

	warnings := find(logged.Messages(t), "ignoring DHCPINFORM")
	require.Len(t, warnings, 1)
	assert.Equal(t, "warn", warnings[0]["level"])
	assert.Equal(t, "INFORM", warnings[0]["msgtype"])
	assert.Equal(t, "ignoring DHCPINFORM of 00:aa:bb:cc:dd:01: its client address 10.0.0.5 is not an address of subnet 127.0.0.0/8", warnings[0]["message"])
}
