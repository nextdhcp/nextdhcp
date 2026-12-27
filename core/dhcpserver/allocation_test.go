package dhcpserver_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// smallRangeDhcpfile has a range of three addresses, and a client with a
// static address outside of it.
const smallRangeDhcpfile = `
127.0.0.1/8 {
	database memory
	lease 1h
	static aa:bb:cc:dd:ee:ff 127.0.0.50
	range 127.0.0.100 127.0.0.102
}
`

// TestAddressChoice checks which address the server offers a client, in the
// order that RFC 2131, section 4.3.1, has: its current address, its previous
// address, the one it asks for, and a new one. A new one should be the one
// that wasn't assigned for the longest time (section 2.2), so that clients
// get the same address each time.
func TestAddressChoice(t *testing.T) {
	var (
		client = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		other  = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
		third  = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x03}

		first, second, last = net.IP{127, 0, 0, 100}, net.IP{127, 0, 0, 101}, net.IP{127, 0, 0, 102}
	)

	// a lease that ends after the time ends, or that the client released
	type binding struct {
		client   net.HardwareAddr
		ip       net.IP
		ends     time.Duration
		released bool
	}

	for name, tc := range map[string]struct {
		bindings  []binding
		requested net.IP
		expected  net.IP
	}{
		"current address": {
			bindings:  []binding{{client: client, ip: second, ends: time.Hour}},
			requested: first,
			expected:  second,
		},
		"previous address, whose lease expired": {
			bindings:  []binding{{client: client, ip: second, ends: -time.Hour}},
			requested: first,
			expected:  second,
		},
		"previous address, which the client released": {
			bindings:  []binding{{client: client, ip: second, ends: time.Hour, released: true}},
			requested: first,
			expected:  second,
		},
		"requested address": {
			requested: last,
			expected:  last,
		},
		"requested address, previous one leased to another client": {
			bindings: []binding{
				{client: client, ip: second, ends: -time.Hour},
				{client: other, ip: second, ends: time.Hour},
			},
			requested: last,
			expected:  last,
		},
		"new address, requested one leased to another client": {
			bindings:  []binding{{client: other, ip: last, ends: time.Hour}},
			requested: last,
			expected:  first,
		},
		"new address, requested one of another network": {
			requested: net.IP{192, 168, 0, 1},
			expected:  first,
		},
		"new address": {
			expected: first,
		},
		// the other clients may come back
		"address that was never assigned": {
			bindings: []binding{
				{client: other, ip: first, ends: -time.Hour},
				{client: third, ip: second, ends: time.Hour, released: true},
			},
			expected: last,
		},
		"least recently assigned address": {
			bindings: []binding{
				{client: other, ip: first, ends: -time.Hour},
				{client: third, ip: second, ends: -3 * time.Hour},
				{client: net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x04}, ip: last, ends: time.Hour, released: true},
			},
			expected: second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			db := startAppWithConn(t, smallRangeDhcpfile, conn).Servers[0].Database

			for _, b := range tc.bindings {
				cli := lease.NewClient(b.client)
				_, err := db.Lease(context.Background(), b.ip, cli, b.ends, true)
				require.NoError(t, err)

				if b.released {
					require.NoError(t, db.Release(context.Background(), b.ip, &cli))
				}
			}

			var modifiers []dhcpv4.Modifier
			if tc.requested != nil {
				modifiers = append(modifiers, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(tc.requested)))
			}
			discover, err := dhcpv4.NewDiscovery(client, modifiers...)
			require.NoError(t, err)

			offer := conn.exchange(t, discover)
			assert.Equal(t, tc.expected.String(), offer.YourIPAddr.String())
		})
	}
}

// TestNoAddressAvailable checks that the server warns if it has no address
// for a client, which it doesn't answer.
func TestNoAddressAvailable(t *testing.T) {
	logged := logtest.Capture(t)

	conn := startApp(t, smallRangeDhcpfile)
	for i, ip := range []string{"127.0.0.100", "127.0.0.101", "127.0.0.102"} {
		conn.leaseAddress(t, net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, byte(i)}, ip)
	}

	discover, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x09})
	require.NoError(t, err)

	logged.Messages(t)
	conn.ignored(t, discover)

	warnings := find(logged.Messages(t), "no IP address of the ranges 127.0.0.100-127.0.0.102 is available")
	require.Len(t, warnings, 1)
	assert.Equal(t, "warn", warnings[0]["level"])
	assert.Equal(t, "00:aa:bb:cc:dd:09", warnings[0]["hwaddr"])
}

// message returns a message of client of the given type.
func message(t *testing.T, mt dhcpv4.MessageType, client net.HardwareAddr, modifiers ...dhcpv4.Modifier) *dhcpv4.DHCPv4 {
	t.Helper()

	msg, err := dhcpv4.New(append([]dhcpv4.Modifier{
		dhcpv4.WithHwAddr(client),
		dhcpv4.WithMessageType(mt),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.IP{127, 0, 0, 1})),
	}, modifiers...)...)
	require.NoError(t, err)

	return msg
}

// TestDeclineStaticAddress checks that a client that declines its static
// address, as another device uses it, isn't given the address again while
// that device uses it, but another one. The server must mark the address as
// not available, and should notify the administrator (RFC 2131, section
// 4.3.3).
func TestDeclineStaticAddress(t *testing.T) {
	logged := logtest.Capture(t)

	client := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	static := net.IP{127, 0, 0, 50}

	p := &prober{used: []string{static.String()}}
	useProber(t, p)
	conn := startApp(t, smallRangeDhcpfile)

	conn.leaseAddress(t, client, static.String())

	logged.Messages(t)
	conn.ignored(t, message(t, dhcpv4.MessageTypeDecline, client, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(static))))

	warnings := find(logged.Messages(t), "declined IP 127.0.0.50")
	require.Len(t, warnings, 1)
	assert.Equal(t, "warn", warnings[0]["level"])

	conn.leaseAddress(t, client, "127.0.0.100")

	// the other device is gone, so the client moves to its static address
	p.mu.Lock()
	p.used = nil
	p.mu.Unlock()

	nak := conn.renew(t, client, net.IP{127, 0, 0, 100})
	assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
	conn.leaseAddress(t, client, static.String())
}

// TestAddressOutsideRanges checks that a client can release and decline an
// address that no plugin assigns anymore, like one that is no longer part of
// a range: the server marks a released address as not allocated (RFC 2131,
// section 4.3.4), and must mark a declined one as not available (section
// 4.3.3).
func TestAddressOutsideRanges(t *testing.T) {
	ctx := context.Background()
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	other := lease.NewClient(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02})
	ip := net.IP{127, 0, 0, 200}

	for name, tc := range map[string]struct {
		msg       *dhcpv4.DHCPv4
		available bool
	}{
		"release": {message(t, dhcpv4.MessageTypeRelease, client, dhcpv4.WithClientIP(ip)), true},
		"decline": {message(t, dhcpv4.MessageTypeDecline, client, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(ip))), false},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			db := startAppWithConn(t, smallRangeDhcpfile, conn).Servers[0].Database

			_, err := db.Lease(ctx, ip, lease.NewClient(client), time.Hour, true)
			require.NoError(t, err)

			conn.ignored(t, tc.msg)

			leases, err := db.Leases(ctx)
			require.NoError(t, err)
			assert.Empty(t, leases)

			if tc.available {
				assert.NoError(t, db.Reserve(ctx, ip, other))
			} else {
				assert.ErrorIs(t, db.Reserve(ctx, ip, other), lease.ErrAddressReserved)
			}
		})
	}
}

// TestOfferNotSelected checks that the server frees the address that it
// offered to a client once the client selects the offer of another server,
// which tells the server that the client declined its offer (RFC 2131,
// section 3.1), but not the address of a lease.
func TestOfferNotSelected(t *testing.T) {
	ctx := context.Background()
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	other := lease.NewClient(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02})
	ip := net.IP{127, 0, 0, 100}

	// selectOther sends the DHCPREQUEST that selects another server
	selectOther := func(t *testing.T, conn *fakeConn) {
		t.Helper()

		conn.ignored(t, message(t, dhcpv4.MessageTypeRequest, client,
			dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.IP{127, 0, 0, 9})),
			dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.IP{127, 0, 0, 77})),
		))
	}

	start := func(t *testing.T) (*fakeConn, lease.Database) {
		t.Helper()

		conn := newFakeConn()
		app := startAppWithConn(t, smallRangeDhcpfile, conn)

		return conn, app.Servers[0].Database
	}

	t.Run("offer", func(t *testing.T) {
		conn, db := start(t)

		discover, err := dhcpv4.NewDiscovery(client)
		require.NoError(t, err)
		require.Equal(t, ip.String(), conn.exchange(t, discover).YourIPAddr.String())
		require.ErrorIs(t, db.Reserve(ctx, ip, other), lease.ErrAddressReserved)

		selectOther(t, conn)
		assert.NoError(t, db.Reserve(ctx, ip, other))
	})

	t.Run("lease", func(t *testing.T) {
		conn, db := start(t)
		conn.leaseAddress(t, client, ip.String())

		selectOther(t, conn)
		assert.ErrorIs(t, db.Reserve(ctx, ip, other), lease.ErrAddressReserved)
	})
}

// TestOfferNotSelectedKeepsAddress checks that a client whose lease expired or
// was released still gets that address when it returns, also if it selected the
// offer of another server in between (RFC 2131, section 4.3.1).
func TestOfferNotSelectedKeepsAddress(t *testing.T) {
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	previous := net.IP{127, 0, 0, 150}

	conn := newFakeConn()
	db := startAppWithConn(t, servingDhcpfile, conn).Servers[0].Database
	_, err := db.Lease(context.Background(), previous, lease.NewClient(client), -time.Minute, true)
	require.NoError(t, err)

	discover := message(t, dhcpv4.MessageTypeDiscover, client)
	assert.Equal(t, previous.String(), conn.exchange(t, discover).YourIPAddr.String())

	other := selectRequest(t, client, net.IP{127, 0, 0, 9})
	other.UpdateOption(dhcpv4.OptServerIdentifier(net.IP{127, 0, 0, 3}))
	conn.ignored(t, other)

	assert.Equal(t, previous.String(), conn.exchange(t, discover).YourIPAddr.String())
}

// TestRefusalLogged checks that the log tells which client has the address
// that another client is refused.
func TestRefusalLogged(t *testing.T) {
	logged := logtest.Capture(t)

	var (
		client       = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		other        = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
		leased       = net.IP{127, 0, 0, 100}
		offered      = net.IP{127, 0, 0, 101}
		staticClient = "aa:bb:cc:dd:ee:ff"
	)

	conn := startApp(t, `
127.0.0.1/8 {
	database memory
	static aa:bb:cc:dd:ee:ff 127.0.0.102
	range 127.0.0.100 127.0.0.110
}
`)
	conn.leaseAddress(t, client, leased.String())

	discover, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x03})
	require.NoError(t, err)
	require.Equal(t, offered.String(), conn.exchange(t, discover).YourIPAddr.String())

	for ip, expected := range map[string]string{
		leased.String():  "IP 127.0.0.100 is leased to client 00:aa:bb:cc:dd:01 until ",
		offered.String(): "IP 127.0.0.101 is reserved for client 00:aa:bb:cc:dd:03 until ",
	} {
		logged.Messages(t)
		nak := conn.exchange(t, selectRequest(t, other, net.ParseIP(ip).To4()))
		assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
		assert.Len(t, find(logged.Messages(t), expected), 1, ip)
	}

	logged.Messages(t)
	nak := conn.exchange(t, selectRequest(t, other, net.IP{127, 0, 0, 102}))
	assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
	assert.NotEmpty(t, find(logged.Messages(t), other.String()+": denying request for IP 127.0.0.102, the static IP of client "+staticClient))
}
