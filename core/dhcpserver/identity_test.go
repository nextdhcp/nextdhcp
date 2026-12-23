package dhcpserver_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClientIdentifier checks that the server identifies clients by the
// client identifier they send, which it must do, and by their hardware
// address otherwise (RFC 2131, section 4.2).
func TestClientIdentifier(t *testing.T) {
	var (
		mac      = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		otherMAC = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
		first    = net.IP{127, 0, 0, 100}
		second   = net.IP{127, 0, 0, 101}
	)

	id := func(id string) dhcpv4.Modifier {
		return dhcpv4.WithOption(dhcpv4.OptClientIdentifier([]byte(id)))
	}

	// bound checks that the client gets ip
	bound := func(t *testing.T, conn *fakeConn, ip net.IP, mac net.HardwareAddr, modifiers ...dhcpv4.Modifier) {
		t.Helper()

		offer, ack := conn.bind(t, mac, modifiers...)
		assert.Equal(t, ip.String(), offer.YourIPAddr.String())
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Equal(t, ip.String(), ack.YourIPAddr.String())
	}

	for name, test := range map[string]func(t *testing.T, conn *fakeConn){
		// for example containers that share a network interface
		"different identifiers, same hardware address": func(t *testing.T, conn *fakeConn) {
			bound(t, conn, first, mac, id("\x00a"))
			bound(t, conn, second, mac, id("\x00b"))
			bound(t, conn, first, mac, id("\x00a"))
		},
		// for example after the network interface was replaced
		"same identifier, different hardware addresses": func(t *testing.T, conn *fakeConn) {
			bound(t, conn, first, mac, id("\x00a"))
			bound(t, conn, first, otherMAC, id("\x00a"))
			bound(t, conn, second, otherMAC)
		},
		"identifier made of the hardware address": func(t *testing.T, conn *fakeConn) {
			bound(t, conn, first, mac)
			bound(t, conn, first, mac, id("\x01"+string(mac)))
			bound(t, conn, first, mac)
		},
		// a client on IP over InfiniBand has no hardware address to send (RFC
		// 4390)
		"no hardware address": func(t *testing.T, conn *fakeConn) {
			bound(t, conn, first, net.HardwareAddr{}, id("\x00a"))
			bound(t, conn, second, net.HardwareAddr{}, id("\x00b"))
		},
		"reboot": func(t *testing.T, conn *fakeConn) {
			bound(t, conn, first, mac, id("\x00a"))

			reboot := rebootRequest(t, otherMAC, first)
			reboot.UpdateOption(dhcpv4.OptClientIdentifier([]byte("\x00a")))
			ack := conn.exchange(t, reboot)
			assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())

			// the server has no record of another client
			reboot.UpdateOption(dhcpv4.OptClientIdentifier([]byte("\x00b")))
			conn.ignored(t, reboot)
		},
	} {
		t.Run(name, func(t *testing.T) {
			test(t, startApp(t, servingDhcpfile))
		})
	}
}

// TestClientIdentifierUpgrade checks that a client that sends a client
// identifier keeps the lease that a NextDHCP that ignored it stored for its
// hardware address, whichever way it asks for its address.
func TestClientIdentifierUpgrade(t *testing.T) {
	mac := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	ip := net.IP{127, 0, 0, 150}

	discover, err := dhcpv4.NewDiscovery(mac, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(ip)))
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		request  *dhcpv4.DHCPv4
		dst      net.IP
		expected dhcpv4.MessageType
	}{
		"renews":    {renewRequest(t, mac, ip), net.IP{127, 0, 0, 1}, dhcpv4.MessageTypeAck},
		"rebinds":   {renewRequest(t, mac, ip), net.IPv4bcast, dhcpv4.MessageTypeAck},
		"reboots":   {rebootRequest(t, mac, ip), net.IPv4bcast, dhcpv4.MessageTypeAck},
		"discovers": {discover, net.IPv4bcast, dhcpv4.MessageTypeOffer},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			db := startAppWithConn(t, servingDhcpfile, conn).Servers[0].Database

			_, err := db.Lease(context.Background(), ip, lease.NewClient(mac), time.Hour, true)
			require.NoError(t, err)

			tc.request.UpdateOption(dhcpv4.OptClientIdentifier([]byte{0xff, 1, 2, 3, 4, 5}))
			resp, _ := conn.exchangeAddr(t, tc.request, frameAddr(mac, tc.request.ClientIPAddr, tc.dst))
			assert.Equal(t, tc.expected, resp.MessageType())
			assert.Equal(t, ip.String(), resp.YourIPAddr.String())

			leases, err := db.Leases(context.Background())
			require.NoError(t, err)
			require.Len(t, leases, 1)
			assert.Equal(t, lease.ClientID("id:ff:01:02:03:04:05"), leases[0].ID)
		})
	}
}

// TestSharedHardwareAddress checks that a client that sends a client
// identifier, like a container, gets an address of its own if another client
// with the same hardware address, like the container's host, is identified by
// that, and that both keep their addresses.
func TestSharedHardwareAddress(t *testing.T) {
	mac := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	hostIP, containerIP := net.IP{127, 0, 0, 100}, net.IP{127, 0, 0, 101}
	container := dhcpv4.WithOption(dhcpv4.OptClientIdentifier([]byte("\x00container")))

	for name, host := range map[string]dhcpv4.Modifier{
		"no identifier": func(*dhcpv4.DHCPv4) {},
		"identifier made of the hardware address": dhcpv4.WithOption(dhcpv4.OptClientIdentifier(append([]byte{1}, mac...))),
	} {
		t.Run(name, func(t *testing.T) {
			conn := startApp(t, servingDhcpfile)

			_, ack := conn.bind(t, mac, host)
			require.Equal(t, hostIP.String(), ack.YourIPAddr.String())
			_, ack = conn.bind(t, mac, container)
			assert.Equal(t, containerIP.String(), ack.YourIPAddr.String())

			for _, tc := range []struct {
				client dhcpv4.Modifier
				ip     net.IP
			}{{host, hostIP}, {container, containerIP}, {host, hostIP}} {
				renew := renewRequest(t, mac, tc.ip)
				tc.client(renew)

				ack := conn.exchange(t, renew)
				assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
				assert.Equal(t, tc.ip.String(), ack.YourIPAddr.String())
			}
		})
	}

	// the lease of the host doesn't tell which address the container had, so
	// another DHCP server may have leased it the one it asks for
	t.Run("reboot", func(t *testing.T) {
		conn := startApp(t, servingDhcpfile)
		_, ack := conn.bind(t, mac)
		require.Equal(t, hostIP.String(), ack.YourIPAddr.String())

		reboot := rebootRequest(t, mac, net.IP{127, 0, 0, 77})
		container(reboot)
		conn.ignored(t, reboot)
	})
}

// TestStaticClientIdentifier checks that a client gets its static address,
// which is configured for its hardware address, with any client identifier it
// sends, at once.
func TestStaticClientIdentifier(t *testing.T) {
	mac := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}

	p := &prober{used: true}
	useProber(t, p)
	conn := startApp(t, `
127.0.0.1/8 {
	database memory
	static aa:bb:cc:dd:ee:ff 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`)

	for _, modifiers := range [][]dhcpv4.Modifier{
		{dhcpv4.WithOption(dhcpv4.OptClientIdentifier([]byte("\x00firmware")))},
		nil,
		{dhcpv4.WithOption(dhcpv4.OptClientIdentifier([]byte{0xff, 1, 2, 3, 4, 5}))},
	} {
		offer, ack := conn.bind(t, mac, modifiers...)
		assert.Equal(t, "127.0.0.50", offer.YourIPAddr.String())
		assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
		assert.Equal(t, "127.0.0.50", ack.YourIPAddr.String())
	}

	assert.Empty(t, p.questions(), "the client's own lease is taken for the one of another client")
}
