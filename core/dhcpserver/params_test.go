package dhcpserver_test

import (
	"context"
	"fmt"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfiguredNetmask checks that clients get the subnet mask that is
// configured as an option, instead of the one of the subnet, with the offer
// as well as with the lease, whichever plugin assigns their address. A value
// that is configured for a parameter must be used (RFC 2131, section 4.3.1),
// and the DHCPACK should not conflict with the DHCPOFFER (section 3.1).
func TestConfiguredNetmask(t *testing.T) {
	const (
		configured = `
127.0.0.1/8 {
	database memory
	option netmask 255.255.0.0
	static 00:aa:bb:cc:dd:01 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`
		standard = `
127.0.0.1/8 {
	database memory
	static 00:aa:bb:cc:dd:01 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`
	)

	clients := map[string]net.HardwareAddr{
		"static": {0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01},
		"range":  {0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02},
	}

	for name, client := range clients {
		t.Run(name, func(t *testing.T) {
			for dhcpfile, expected := range map[string]string{
				configured: "255.255.0.0",
				standard:   "255.0.0.0",
			} {
				offer, ack := startApp(t, dhcpfile).bind(t, client)
				assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
				assert.Equal(t, expected, net.IP(offer.SubnetMask()).String(), "offer")
				assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
				assert.Equal(t, expected, net.IP(ack.SubnetMask()).String(), "ack")
			}
		})
	}
}

// TestNextServer checks that responses have the address of the server that
// clients boot from: the configured one, or the server itself if it only has
// the name of a boot file. Otherwise, there's nothing to boot, and a server
// should only return its own address if it is prepared to supply the next
// bootstrap service (RFC 2131, section 2).
func TestNextServer(t *testing.T) {
	const dhcpfile = `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
	%s
}
`
	bios := dhcpv4.WithOption(dhcpv4.OptClientArch(iana.INTEL_X86PC))

	for name, tc := range map[string]struct {
		directives string
		modifiers  []dhcpv4.Modifier
		expected   string
	}{
		"nothing to boot":                     {expected: "0.0.0.0"},
		"next-server":                         {"next-server 127.0.0.2", nil, "127.0.0.2"},
		"next-server and bootfile":            {"next-server 127.0.0.2\n\tbootfile {\n\t\tbios pxelinux.0\n\t}", []dhcpv4.Modifier{bios}, "127.0.0.2"},
		"bootfile":                            {"bootfile {\n\t\tbios pxelinux.0\n\t}", []dhcpv4.Modifier{bios}, "127.0.0.1"},
		"bootfile for clients that boot only": {"bootfile {\n\t\tbios pxelinux.0\n\t}", nil, "0.0.0.0"},
		"option filename":                     {"option filename pxelinux.0", []dhcpv4.Modifier{dhcpv4.WithNetboot}, "127.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startApp(t, fmt.Sprintf(dhcpfile, tc.directives))

			offer, ack := conn.bind(t, net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}, tc.modifiers...)
			assert.Equal(t, tc.expected, offer.ServerIPAddr.String(), "offer")
			assert.Equal(t, tc.expected, ack.ServerIPAddr.String(), "ack")
		})
	}
}

// TestClientAddressField checks that a DHCPACK has the ciaddr of the message
// it answers, which RFC 2131, table 3, allows, and RFC 1542, section 5.3, has
// servers preserve, and that a DHCPOFFER has none.
func TestClientAddressField(t *testing.T) {
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	conn := startApp(t, servingDhcpfile)

	offer, ack := conn.bind(t, client)
	assert.Equal(t, "0.0.0.0", offer.ClientIPAddr.String())
	assert.Equal(t, "0.0.0.0", ack.ClientIPAddr.String())

	ack = conn.renew(t, client, ack.YourIPAddr)
	assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
	assert.Equal(t, "127.0.0.100", ack.ClientIPAddr.String())

	ack = conn.exchange(t, informRequest(t, client, net.IP{127, 0, 0, 77}))
	assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
	assert.Equal(t, "127.0.0.77", ack.ClientIPAddr.String())
}

// TestDefaultLeaseTime checks that clients are offered an address with the
// lease time they get with their lease, also if none is configured: a
// DHCPOFFER must have a lease time (RFC 2131, table 3).
func TestDefaultLeaseTime(t *testing.T) {
	conn := startApp(t, `
127.0.0.1/8 {
	database memory
	static 00:aa:bb:cc:dd:01 127.0.0.50
	range 127.0.0.100 127.0.0.200
}
`)

	for name, client := range map[string]net.HardwareAddr{
		"static": {0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01},
		"range":  {0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02},
	} {
		offer, ack := conn.bind(t, client)
		assert.Equal(t, time.Hour, offer.IPAddressLeaseTime(0), "offer of %s", name)
		assert.Equal(t, time.Hour, ack.IPAddressLeaseTime(0), "ack of %s", name)
	}
}

// TestOfferOfKeptLease checks that a client that still has a lease is offered
// the time that remains of it, which is what it then gets: the server returns
// the expiration time that it assigned before (RFC 2131, section 4.3.1), and
// a DHCPACK should not conflict with the DHCPOFFER (section 3.1).
func TestOfferOfKeptLease(t *testing.T) {
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	ip := net.IP{127, 0, 0, 100}

	for name, tc := range map[string]struct {
		remaining time.Duration
		expected  time.Duration
	}{
		"current lease": {10 * time.Minute, 10 * time.Minute},
		// the client gets a new lease
		"expired lease":                 {-10 * time.Minute, time.Hour},
		"lease that is about to expire": {500 * time.Millisecond, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeConn()
			app := startAppWithConn(t, servingDhcpfile, conn)

			_, err := app.Servers[0].Database.Lease(context.Background(), ip, lease.NewClient(client), tc.remaining, true)
			require.NoError(t, err)

			offer, ack := conn.bind(t, client)
			assert.Equal(t, ip.String(), offer.YourIPAddr.String())
			assert.InDelta(t, tc.expected, offer.IPAddressLeaseTime(0), float64(5*time.Second), "offer")
			assert.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
			assert.InDelta(t, tc.expected, ack.IPAddressLeaseTime(0), float64(5*time.Second), "ack")
		})
	}
}

// TestRenewalTimes checks that clients are told when to renew their lease
// (T1) and when to ask other servers to extend it (T2), which a server should
// return, adjusted to the time that remains of the lease, and with some random
// fuzz (RFC 2131, section 4.4.5). T1 must be earlier than T2, which must be
// earlier than the end of the lease.
func TestRenewalTimes(t *testing.T) {
	const dhcpfile = `
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
	%s
}
`
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}

	times := func(res *dhcpv4.DHCPv4) (t1, t2 time.Duration) {
		return res.IPAddressRenewalTime(-1), res.IPAddressRebindingTime(-1)
	}

	// around checks T1 and T2 of a lease for the time lease
	around := func(t *testing.T, res *dhcpv4.DHCPv4, lease time.Duration) {
		t.Helper()

		t1, t2 := times(res)
		assert.InDelta(t, lease/2, t1, float64(lease/32+time.Second), "T1 of %s", lease)
		assert.InDelta(t, lease*7/8, t2, float64(lease/32+time.Second), "T2 of %s", lease)
		assert.Less(t, t1, t2)
		assert.Less(t, t2, lease)
	}

	t.Run("default", func(t *testing.T) {
		for _, leaseTime := range []time.Duration{10 * time.Second, 2 * time.Minute, time.Hour, 7 * 24 * time.Hour} {
			conn := startApp(t, fmt.Sprintf(dhcpfile, "lease "+leaseTime.String()))

			offer, ack := conn.bind(t, client)
			around(t, offer, leaseTime)
			around(t, ack, leaseTime)

			// the DHCPACK doesn't conflict with the DHCPOFFER
			offerT1, offerT2 := times(offer)
			ackT1, ackT2 := times(ack)
			assert.Equal(t, offerT1, ackT1)
			assert.Equal(t, offerT2, ackT2)
		}
	})

	// the other one gives way if its default doesn't fit
	t.Run("only one configured", func(t *testing.T) {
		for option, expected := range map[string][2]time.Duration{
			"option 0x3a 00000ce4": {3300 * time.Second, 3525 * time.Second},
			"option 0x3b 000002bc": {400 * time.Second, 700 * time.Second},
		} {
			_, ack := startApp(t, fmt.Sprintf(dhcpfile, "lease 1h\n\t"+option)).bind(t, client)
			t1, t2 := times(ack)
			assert.Equal(t, expected, [2]time.Duration{t1, t2}, option)
		}
	})

	t.Run("fuzz", func(t *testing.T) {
		conn := startApp(t, fmt.Sprintf(dhcpfile, "lease 7d"))

		seen := make(map[time.Duration]bool)
		for range 5 {
			t1, _ := times(conn.renew(t, client, net.IP{127, 0, 0, 100}))
			seen[t1] = true
		}
		assert.Greater(t, len(seen), 1, "all leases are renewed after the same time")
	})

	t.Run("remaining time", func(t *testing.T) {
		conn := newFakeConn()
		app := startAppWithConn(t, fmt.Sprintf(dhcpfile, "lease 1h"), conn)

		_, err := app.Servers[0].Database.Lease(context.Background(), net.IP{127, 0, 0, 100}, lease.NewClient(client), 10*time.Minute, true)
		require.NoError(t, err)

		_, ack := conn.bind(t, client)
		around(t, ack, ack.IPAddressLeaseTime(0))
	})

	t.Run("configured", func(t *testing.T) {
		// 10 and 20 minutes
		const options = "option 0x3a 00000258\n\toption 0x3b 000004b0\n\t"

		_, ack := startApp(t, fmt.Sprintf(dhcpfile, options+"lease 1h")).bind(t, client)
		t1, t2 := times(ack)
		assert.Equal(t, 10*time.Minute, t1)
		assert.Equal(t, 20*time.Minute, t2)

		// the lease ends before the client would ask other servers
		_, ack = startApp(t, fmt.Sprintf(dhcpfile, options+"lease 15m")).bind(t, client)
		around(t, ack, 15*time.Minute)
	})

	t.Run("never expires", func(t *testing.T) {
		_, ack := startApp(t, fmt.Sprintf(dhcpfile, "lease 4294967295s")).bind(t, client)
		assert.Equal(t, math.MaxUint32*time.Second, ack.IPAddressLeaseTime(0))
		assert.False(t, ack.Options.Has(dhcpv4.OptionRenewTimeValue))
		assert.False(t, ack.Options.Has(dhcpv4.OptionRebindingTimeValue))
	})

	t.Run("too short", func(t *testing.T) {
		// there are no whole seconds for T1 < T2 < 2s
		_, ack := startApp(t, fmt.Sprintf(dhcpfile, "lease 2s")).bind(t, client)
		assert.False(t, ack.Options.Has(dhcpv4.OptionRenewTimeValue))
		assert.False(t, ack.Options.Has(dhcpv4.OptionRebindingTimeValue))
	})
}

// TestMessageSize checks that a client gets the options that fit into the
// size of the messages that it accepts, the ones it asks for first, and that
// options that don't fit are logged.
func TestMessageSize(t *testing.T) {
	logged := logtest.Capture(t)

	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	value := strings.Repeat("ab", 200)
	conn := startApp(t, fmt.Sprintf(`
127.0.0.1/8 {
	database memory
	range 127.0.0.100 127.0.0.200
	option 0xe0 %s
	option 0xe1 %s
	option router 127.0.0.1
}
`, value, value))

	requested := func(codes ...uint8) dhcpv4.Modifier {
		return dhcpv4.WithGeneric(dhcpv4.OptionParameterRequestList, codes)
	}

	logged.Messages(t)
	discover, err := dhcpv4.NewDiscovery(client, requested(0xe1, 0xe0, 3))
	require.NoError(t, err)
	offer := conn.exchange(t, discover)
	assert.True(t, offer.Options.Has(dhcpv4.GenericOptionCode(0xe1)))
	assert.False(t, offer.Options.Has(dhcpv4.GenericOptionCode(0xe0)))
	assert.Len(t, offer.Router(), 1)

	warnings := find(logged.Messages(t), "the options [224] don't fit into the OFFER for 00:aa:bb:cc:dd:01, which accepts messages of 576 octets")
	assert.Len(t, warnings, 1)

	discover, err = dhcpv4.NewDiscovery(client, requested(0xe1, 0xe0, 3), dhcpv4.WithOption(dhcpv4.OptMaxMessageSize(1500)))
	require.NoError(t, err)
	offer = conn.exchange(t, discover)
	assert.True(t, offer.Options.Has(dhcpv4.GenericOptionCode(0xe1)))
	assert.True(t, offer.Options.Has(dhcpv4.GenericOptionCode(0xe0)))
	assert.Len(t, offer.Router(), 1)
	assert.Empty(t, find(logged.Messages(t), "the options"))
}

// TestOverloadedRequest checks that the server serves a client that has its
// options in the 'file' and 'sname' fields.
func TestOverloadedRequest(t *testing.T) {
	conn := startApp(t, servingDhcpfile)

	discover, err := dhcpv4.New(
		dhcpv4.WithHwAddr(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}),
		dhcpv4.WithOption(dhcpv4.OptGeneric(dhcpv4.OptionOptionOverload, []byte{3})),
	)
	require.NoError(t, err)

	// the message type, and the requested IP address
	discover.BootFileName = "\x35\x01\x01\xff"
	discover.ServerHostName = "\x32\x04\x7f\x00\x00\x99\xff"

	offer := conn.exchange(t, discover)
	assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
	assert.Equal(t, "127.0.0.153", offer.YourIPAddr.String())
}
