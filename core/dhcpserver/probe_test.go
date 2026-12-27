package dhcpserver_test

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	probeClient = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
	otherClient = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
)

// asks returns what a prober is asked before a client is offered each of the
// addresses 127.0.0.<host>, if the answers of the hardware address ignored
// don't count. That's nil unless the client asks for the address.
func asks(ignored net.HardwareAddr, hosts ...string) []string {
	var questions []string
	for _, host := range hosts {
		questions = append(questions, "127.0.0."+host+" by 127.0.0.1 for "+ignored.String())
	}

	return questions
}

// TestUsedAddress checks that a client isn't offered a new address that
// another device on the network uses, for example as it's configured with it:
// servers should check that before they offer an address (RFC 2131, sections
// 2.2 and 3.1). The address isn't offered to other clients either for a
// while, and the administrator is told.
func TestUsedAddress(t *testing.T) {
	logged := logtest.Capture(t)

	p := &prober{used: []string{"127.0.0.100", "127.0.0.102"}}
	useProber(t, p)
	conn := startApp(t, smallRangeDhcpfile)

	logged.Messages(t)
	conn.leaseAddress(t, probeClient, "127.0.0.101")
	assert.Equal(t, asks(nil, "100", "101"), p.questions())

	warnings := find(logged.Messages(t), "not offering IP 127.0.0.100 to 00:aa:bb:cc:dd:01: another device on the network uses it, so it isn't leased until ")
	require.Len(t, warnings, 1)
	assert.Equal(t, "warn", warnings[0]["level"])

	// the server doesn't ask again
	conn.ignored(t, message(t, dhcpv4.MessageTypeDiscover, otherClient))
	assert.Equal(t, append(asks(nil, "100", "101"), asks(nil, "102")...), p.questions())
	assert.Len(t, find(logged.Messages(t), "no IP address of the ranges"), 1)

	conn.ignored(t, message(t, dhcpv4.MessageTypeDiscover, otherClient))
	assert.Len(t, p.questions(), 3)

	// and refuses clients that ask for the address
	nak := conn.exchange(t, selectRequest(t, otherClient, net.IP{127, 0, 0, 100}))
	assert.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
}

// TestUsedAddressRenewed checks that a client that uses an address keeps it if
// it renews its lease, although the server doesn't know the lease and found
// out that a device uses the address when it was about to offer it to another
// client. That's the case for example after another DHCP server was replaced.
// A client that doesn't say that it uses the address doesn't get it.
func TestUsedAddressRenewed(t *testing.T) {
	user := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x03}
	used := net.IP{127, 0, 0, 100}
	server := net.IP{127, 0, 0, 1}

	discover, err := dhcpv4.NewDiscovery(user, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(used)))
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		request  *dhcpv4.DHCPv4
		dst      net.IP
		response dhcpv4.MessageType // none if the server must not answer
		ip       string
	}{
		"renews":    {renewRequest(t, user, used), server, dhcpv4.MessageTypeAck, "127.0.0.100"},
		"rebinds":   {renewRequest(t, user, used), net.IPv4bcast, dhcpv4.MessageTypeAck, "127.0.0.100"},
		"discovers": {discover, net.IPv4bcast, dhcpv4.MessageTypeOffer, "127.0.0.102"},
		"selects":   {selectRequest(t, user, used), net.IPv4bcast, dhcpv4.MessageTypeNak, "0.0.0.0"},
		"reboots":   {rebootRequest(t, user, used), net.IPv4bcast, dhcpv4.MessageTypeNone, ""},
	} {
		t.Run(name, func(t *testing.T) {
			useProber(t, &prober{used: []string{used.String()}})
			conn := startApp(t, smallRangeDhcpfile)
			conn.leaseAddress(t, probeClient, "127.0.0.101")

			addr := frameAddr(user, tc.request.ClientIPAddr, tc.dst)
			if tc.response == dhcpv4.MessageTypeNone {
				conn.ignoredAddr(t, tc.request, addr)
				return
			}

			response, _ := conn.exchangeAddr(t, tc.request, addr)
			assert.Equal(t, tc.response, response.MessageType())
			assert.Equal(t, tc.ip, response.YourIPAddr.String())

			// the address of the user isn't leased to another client, also if
			// that says that it uses it
			if tc.response == dhcpv4.MessageTypeAck {
				assert.Equal(t, time.Hour, response.IPAddressLeaseTime(0))
				assert.Equal(t, dhcpv4.MessageTypeNak, conn.renew(t, otherClient, used).MessageType())
				conn.leaseAddress(t, user, used.String())
			}
		})
	}
}

// TestProbedAddresses checks that the server asks whether a device uses an
// address before it offers it to a client for the first time, and only then:
// it takes a while, and the client may use an address that it already has.
func TestProbedAddresses(t *testing.T) {
	first, second := net.IP{127, 0, 0, 100}, net.IP{127, 0, 0, 101}
	static := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}

	bind := func(t *testing.T, db lease.Database, client net.HardwareAddr, ip net.IP, leaseTime time.Duration) {
		t.Helper()

		_, err := db.Lease(context.Background(), ip, lease.NewClient(client), leaseTime, true)
		require.NoError(t, err)
	}

	for name, tc := range map[string]struct {
		prepare   func(t *testing.T, db lease.Database)
		client    net.HardwareAddr // probeClient if not set
		requested net.IP
		offered   net.IP
		asked     []string
	}{
		"new address": {
			offered: first,
			asked:   asks(nil, "100"),
		},
		"address it asks for": {
			requested: second,
			offered:   second,
			asked:     asks(probeClient, "101"),
		},
		"address that another client had": {
			prepare: func(t *testing.T, db lease.Database) {
				bind(t, db, otherClient, first, -time.Minute)
			},
			requested: first,
			offered:   first,
			asked:     asks(probeClient, "100"),
		},
		"its lease": {
			prepare: func(t *testing.T, db lease.Database) { bind(t, db, probeClient, second, time.Hour) },
			offered: second,
		},
		"its expired lease": {
			prepare: func(t *testing.T, db lease.Database) { bind(t, db, probeClient, second, -time.Minute) },
			offered: second,
		},
		"the address it released": {
			prepare: func(t *testing.T, db lease.Database) {
				bind(t, db, probeClient, second, time.Hour)
				cli := lease.NewClient(probeClient)
				require.NoError(t, db.Release(context.Background(), second, &cli))
			},
			offered: second,
		},
		// which the administrator assigned
		"static address": {
			client:  static,
			offered: net.IP{127, 0, 0, 50},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := new(prober)
			useProber(t, p)

			conn := newFakeConn()
			db := startAppWithConn(t, smallRangeDhcpfile, conn).Servers[0].Database
			if tc.prepare != nil {
				tc.prepare(t, db)
			}

			client := probeClient
			if tc.client != nil {
				client = tc.client
			}

			discover, err := dhcpv4.NewDiscovery(client)
			require.NoError(t, err)
			if tc.requested != nil {
				discover.UpdateOption(dhcpv4.OptRequestedIPAddress(tc.requested))
			}

			// also if the client sends the message again, as it didn't get the
			// offer
			for range 2 {
				offer := conn.exchange(t, discover)
				assert.Equal(t, dhcpv4.MessageTypeOffer, offer.MessageType())
				assert.Equal(t, tc.offered.String(), offer.YourIPAddr.String())
			}
			assert.Equal(t, tc.asked, p.questions())
		})
	}
}

// TestProbeSharedHardwareAddress checks that the server finds a device that uses
// an address also if it has the hardware address of the client, like another
// container on the same host. Only if the client asks for the address itself,
// it's the client that still has it, for example as it was restarted.
func TestProbeSharedHardwareAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		requested net.IP
		offered   string
	}{
		"new address":         {nil, "127.0.0.101"},
		"another address":     {net.IP{127, 0, 0, 77}, "127.0.0.101"},
		"address it asks for": {net.IP{127, 0, 0, 100}, "127.0.0.100"},
	} {
		t.Run(name, func(t *testing.T) {
			useProber(t, &prober{used: []string{"127.0.0.100"}, mac: probeClient})
			conn := startApp(t, smallRangeDhcpfile)

			discover, err := dhcpv4.NewDiscovery(probeClient, dhcpv4.WithOption(dhcpv4.OptClientIdentifier([]byte("\x00container"))))
			require.NoError(t, err)
			if tc.requested != nil {
				discover.UpdateOption(dhcpv4.OptRequestedIPAddress(tc.requested))
			}

			assert.Equal(t, tc.offered, conn.exchange(t, discover).YourIPAddr.String())
		})
	}
}

// TestProbeFails checks that a client is offered an address although the
// server fails to check whether a device uses it.
func TestProbeFails(t *testing.T) {
	logged := logtest.Capture(t)

	useProber(t, &prober{used: []string{"127.0.0.100"}, err: assert.AnError})
	conn := startApp(t, smallRangeDhcpfile)

	logged.Messages(t)
	conn.leaseAddress(t, probeClient, "127.0.0.100")

	warnings := find(logged.Messages(t), "failed to check whether a device uses IP 127.0.0.100, which is offered to 00:aa:bb:cc:dd:01: "+assert.AnError.Error())
	require.Len(t, warnings, 1)
	assert.Equal(t, "warn", warnings[0]["level"])
}

// TestProbeDisabled checks that administrators can turn off the check (RFC
// 2131, section 3.1). The server still asks whether another client uses its
// lease of a static address before it ends that lease.
func TestProbeDisabled(t *testing.T) {
	const dhcpfile = "127.0.0.1/8 {\n\tprobe off\n\tdatabase %s\n\t%s\n\trange 127.0.0.100 127.0.0.200\n}\n"

	p := &prober{used: []string{"127.0.0.100"}}
	useProber(t, p)
	database := "bolt " + filepath.Join(t.TempDir(), "leases.db")

	require.True(t, t.Run("new address", func(t *testing.T) {
		conn := startApp(t, fmt.Sprintf(dhcpfile, database, ""))
		conn.leaseAddress(t, otherClient, "127.0.0.100")
		assert.Empty(t, p.questions())
	}))

	t.Run("static address", func(t *testing.T) {
		conn := startApp(t, fmt.Sprintf(dhcpfile, database, "static 00:aa:bb:cc:dd:01 127.0.0.100"))
		conn.leaseAddress(t, probeClient, "127.0.0.101")
		assert.Equal(t, asks(nil, "100"), p.questions()[:1])
		assert.NotContains(t, p.questions(), asks(nil, "101")[0])
	})
}

// TestProbeCopies checks that the copies of a DHCPDISCOVER that arrive while
// the server checks whether a device uses the address, for example as the
// client sent it again, wait for the check, instead of being answered with an
// address that turns out to be used, or being checked for again.
func TestProbeCopies(t *testing.T) {
	const copies = 3

	p := &prober{used: []string{"127.0.0.100"}, wait: make(chan struct{})}
	useProber(t, p)
	conn := startApp(t, smallRangeDhcpfile)

	// the server only stops once the check ended, also if the test fails
	endCheck := sync.OnceFunc(func() { close(p.wait) })
	defer endCheck()

	discover, err := dhcpv4.NewDiscovery(probeClient)
	require.NoError(t, err)
	for range copies {
		conn.send(t, discover, net.IPv4zero)
	}

	select {
	case <-conn.responses:
		t.Fatal("the server didn't wait for the check")
	case <-time.After(100 * time.Millisecond):
	}
	endCheck()

	for range copies {
		select {
		case response := <-conn.responses:
			offer, err := dhcpv4.FromBytes(response.payload)
			require.NoError(t, err)
			assert.Equal(t, "127.0.0.101", offer.YourIPAddr.String())
		case <-time.After(5 * time.Second):
			t.Fatal("server didn't respond")
		}
	}
	assert.Equal(t, asks(nil, "100", "101"), p.questions())
}

// TestStopEndsChecks checks that a server that stops doesn't wait until it
// checked all addresses of a range, of which it finds each one to be used, for
// example as a router answers for them (proxy ARP).
func TestStopEndsChecks(t *testing.T) {
	useProber(t, new(prober))

	asked := make(chan struct{}, 1)
	t.Cleanup(dhcpserver.SetProbeAddress(func(ctx context.Context, _ *net.Interface, _, _ net.IP, _ net.HardwareAddr) (bool, error) {
		select {
		case asked <- struct{}{}:
		default:
		}

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
			return true, nil
		}
	}, nil))

	conn := newFakeConn()
	app := startAppWithConn(t, servingDhcpfile, conn)
	conn.send(t, message(t, dhcpv4.MessageTypeDiscover, probeClient), net.IPv4zero)
	<-asked

	start := time.Now()
	require.NoError(t, app.Stop())
	assert.Less(t, time.Since(start), time.Second)
}

// TestRelayedAddressProbed checks that the server pings the addresses of a
// subnet that it isn't on, which ARP doesn't reach, before it offers them. But
// devices don't have to answer a ping, so it's no reason to end the lease of
// another client if none does.
func TestRelayedAddressProbed(t *testing.T) {
	const dhcpfile = "10.88.0.0/24 {\n\tinterface lo\n\tdatabase %s\n\t%s\n}\n"

	useHostAddresses(t, net.IP{127, 0, 0, 1})
	p := &prober{used: []string{"10.88.0.100"}}
	useProber(t, p)

	static := net.IP{10, 88, 0, 50}
	database := "bolt " + filepath.Join(t.TempDir(), "leases.db")

	// another client leases the address before it is assigned to a client
	require.True(t, t.Run("before", func(t *testing.T) {
		app := startAppWithConn(t, fmt.Sprintf(dhcpfile, database, "range 10.88.0.50 10.88.0.50"), newFakeConn())
		_, err := app.Servers[0].Database.Lease(context.Background(), static, lease.NewClient(otherClient), time.Hour, true)
		require.NoError(t, err)
	}))

	conn := startApp(t, fmt.Sprintf(dhcpfile, database, "static aa:bb:cc:dd:ee:ff 10.88.0.50\n\trange 10.88.0.100 10.88.0.102"))

	discover := func(client net.HardwareAddr) string {
		msg, err := dhcpv4.NewDiscovery(client, dhcpv4.WithRelay(net.IP{10, 88, 0, 1}))
		require.NoError(t, err)

		return conn.exchange(t, msg).YourIPAddr.String()
	}

	assert.Equal(t, "10.88.0.101", discover(probeClient))
	assert.Equal(t, "10.88.0.102", discover(net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}))
	assert.Equal(t, []string{"10.88.0.100 by ping", "10.88.0.101 by ping", "10.88.0.102 by ping"}, p.questions())
}
