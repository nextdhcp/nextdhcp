package dhcpserver

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/nextdhcp/nextdhcp/core/lease/storage/drivers/memory"
	"github.com/nextdhcp/nextdhcp/core/log/logtest"
	"github.com/nextdhcp/nextdhcp/core/socket"
	"github.com/nextdhcp/nextdhcp/plugin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServeLogsPanic checks that a handler that panics doesn't crash the
// server, and that the panic is logged as an error, so that it shows at
// every log level the log directive sets but fatal.
func TestServeLogsPanic(t *testing.T) {
	var buf logtest.Buffer

	srv := &Server{
		IP:     net.IP{10, 0, 0, 1},
		logger: zerolog.New(&buf).Level(zerolog.ErrorLevel),
		chain: plugin.HandlerFunc(func(context.Context, *dhcpv4.DHCPv4, *dhcpv4.DHCPv4) error {
			panic("handler failed")
		}),
	}

	discover, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee})
	require.NoError(t, err)

	srv.dhcpWg.Add(1)
	require.NotPanics(t, func() {
		srv.serveAndLogDHCPv4(nil, discover.ToBytes(), &net.UDPAddr{IP: net.IPv4zero, Port: dhcpv4.ClientPort})
	})

	messages := buf.Messages(t)
	require.Len(t, messages, 3)

	for _, m := range messages {
		assert.Equal(t, "error", m["level"], m["message"])
	}

	assert.Equal(t, "Caught panic while serving a DHCP request from 0.0.0.0:68", messages[0]["message"])
	assert.Equal(t, "\thandler failed", messages[1]["message"])
	assert.Contains(t, messages[2]["message"], "TestServeLogsPanic")
}

// TestUpdateConnectionAddresses checks where responses to clients on the
// served subnet are sent, as RFC 2131 section 4.1 says.
func TestUpdateConnectionAddresses(t *testing.T) {
	var (
		clientMAC = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
		// the hardware address that the client's message was sent from, for
		// example the one of a router that forwarded it
		senderMAC = net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		serverMAC = net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}
		serverIP  = net.IP{10, 0, 0, 1}
		ciaddr    = net.IP{10, 0, 0, 50}
		yiaddr    = net.IP{10, 0, 0, 60}
		broadcast = net.IP{255, 255, 255, 255}
		allHosts  = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	)

	srv := &Server{
		IP:    serverIP,
		iface: net.Interface{Name: "eth0", HardwareAddr: serverMAC},
	}

	for name, tc := range map[string]struct {
		request   dhcpv4.MessageType // a DHCPREQUEST if not set
		response  dhcpv4.MessageType
		ciaddr    net.IP
		chaddr    net.HardwareAddr // the hardware address of the client if not set
		broadcast bool             // the broadcast bit of the request
		to        net.IP
		toMAC     net.HardwareAddr
	}{
		// "the server unicasts DHCPOFFER and DHCPACK messages to the
		// client's hardware address and 'yiaddr' address"
		"offer": {
			response: dhcpv4.MessageTypeOffer,
			to:       yiaddr,
			toMAC:    clientMAC,
		},
		// "the message SHOULD be sent as an IP broadcast using [...]
		// 0xffffffff as the IP destination address and the link-layer
		// broadcast address as the link-layer destination address"
		"offer with broadcast bit": {
			response:  dhcpv4.MessageTypeOffer,
			broadcast: true,
			to:        broadcast,
			toMAC:     allHosts,
		},
		"ack": {
			response: dhcpv4.MessageTypeAck,
			to:       yiaddr,
			toMAC:    clientMAC,
		},
		"ack with broadcast bit": {
			response:  dhcpv4.MessageTypeAck,
			broadcast: true,
			to:        broadcast,
			toMAC:     allHosts,
		},
		// a client that has an address may be behind a router
		"ack of renewal": {
			response: dhcpv4.MessageTypeAck,
			ciaddr:   ciaddr,
			to:       ciaddr,
			toMAC:    senderMAC,
		},
		"ack of renewal with broadcast bit": {
			response:  dhcpv4.MessageTypeAck,
			ciaddr:    ciaddr,
			broadcast: true,
			to:        ciaddr,
			toMAC:     senderMAC,
		},
		// a client in INIT-REBOOT or SELECTING state has no address yet
		"nak": {
			response: dhcpv4.MessageTypeNak,
			to:       broadcast,
			toMAC:    allHosts,
		},
		"nak with broadcast bit": {
			response:  dhcpv4.MessageTypeNak,
			broadcast: true,
			to:        broadcast,
			toMAC:     allHosts,
		},
		"nak of renewal": {
			response: dhcpv4.MessageTypeNak,
			ciaddr:   ciaddr,
			to:       broadcast,
			toMAC:    allHosts,
		},
		// the DHCPACK that answers a DHCPINFORM is sent directly to the
		// address of the client (RFC 2131, section 4.3.5), and has no yiaddr
		"ack of inform": {
			request:  dhcpv4.MessageTypeInform,
			response: dhcpv4.MessageTypeAck,
			ciaddr:   ciaddr,
			to:       ciaddr,
			toMAC:    senderMAC,
		},
		"ack of inform with broadcast bit": {
			request:   dhcpv4.MessageTypeInform,
			response:  dhcpv4.MessageTypeAck,
			ciaddr:    ciaddr,
			broadcast: true,
			to:        ciaddr,
			toMAC:     senderMAC,
		},
		// "If unicasting is not possible, the message MAY be sent as an IP
		// broadcast"
		"offer without hardware address": {
			response: dhcpv4.MessageTypeOffer,
			chaddr:   net.HardwareAddr{},
			to:       broadcast,
			toMAC:    allHosts,
		},
		"offer to a hardware address that isn't one of Ethernet": {
			response: dhcpv4.MessageTypeOffer,
			chaddr:   net.HardwareAddr{0, 1, 2, 3, 4, 5, 6, 7},
			to:       broadcast,
			toMAC:    allHosts,
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := tc.request
			if request == dhcpv4.MessageTypeNone {
				request = dhcpv4.MessageTypeRequest
			}

			chaddr := tc.chaddr
			if chaddr == nil {
				chaddr = clientMAC
			}

			modifiers := []dhcpv4.Modifier{
				dhcpv4.WithHwAddr(chaddr),
				dhcpv4.WithMessageType(request),
			}
			if tc.ciaddr != nil {
				modifiers = append(modifiers, dhcpv4.WithClientIP(tc.ciaddr))
			}
			if tc.broadcast {
				modifiers = append(modifiers, dhcpv4.WithBroadcast(true))
			}

			req, err := dhcpv4.New(modifiers...)
			require.NoError(t, err)

			resp, err := dhcpv4.NewReplyFromRequest(req, dhcpv4.WithMessageType(tc.response))
			require.NoError(t, err)

			if tc.response != dhcpv4.MessageTypeNak && request != dhcpv4.MessageTypeInform {
				resp.YourIPAddr = yiaddr
			}

			// the request was broadcast from the client, which has no
			// address yet unless it renews or informs
			srcIP := net.IPv4zero.To4()
			if tc.ciaddr != nil {
				srcIP = tc.ciaddr
			}

			received := socket.Addr{
				RawAddr: socket.RawAddr{MAC: senderMAC, IP: srcIP, Port: dhcpv4.ClientPort},
				Local:   socket.RawAddr{MAC: allHosts, IP: broadcast, Port: dhcpv4.ServerPort},
			}
			addr := received

			to, ok := updateConnectionAddresses(context.Background(), &addr, srv, req, resp).(*socket.Addr)
			require.True(t, ok)

			assert.Equal(t, tc.to.String(), to.IP.String(), "destination IP")
			assert.Equal(t, tc.toMAC, to.MAC, "destination MAC")
			assert.Equal(t, serverIP.String(), to.Local.IP.String(), "source IP")
			assert.Equal(t, serverMAC, to.Local.MAC, "source MAC")

			// handlers may still use the address of the request
			assert.Equal(t, received, addr)
		})
	}
}

// TestSubnetAddresses checks the addresses of a subnet that no host can
// have: its network address and its broadcast address (RFC 1122, section
// 3.2.1.3), which are host addresses if the prefix has 31 bits (RFC 3021).
func TestSubnetAddresses(t *testing.T) {
	for cidr, expected := range map[string][]string{
		"192.168.0.1/24":    {"192.168.0.0", "192.168.0.255"},
		"10.1.2.3/8":        {"10.0.0.0", "10.255.255.255"},
		"172.16.5.130/26":   {"172.16.5.128", "172.16.5.191"},
		"192.168.0.6/30":    {"192.168.0.4", "192.168.0.7"},
		"192.168.0.6/31":    nil,
		"192.168.0.6/32":    nil,
		"fd00::1/64":        nil,
		"::ffff:10.0.0.1/8": nil,
	} {
		_, subnet, err := net.ParseCIDR(cidr)
		require.NoError(t, err, cidr)

		network, broadcast, ok := subnetAddresses(*subnet)
		if expected == nil {
			assert.False(t, ok, cidr)
			continue
		}

		require.True(t, ok, cidr)
		assert.Equal(t, expected, []string{network.String(), broadcast.String()}, cidr)
	}

	// The subnet of an interface has the address of the interface instead
	// of the network address, and may have it in its 16 byte form
	network, broadcast, ok := subnetAddresses(net.IPNet{IP: net.ParseIP("192.168.0.5"), Mask: net.CIDRMask(24, 32)})
	require.True(t, ok)
	assert.Equal(t, "192.168.0.0", network.String())
	assert.Equal(t, "192.168.0.255", broadcast.String())

	_, _, ok = subnetAddresses(net.IPNet{})
	assert.False(t, ok)
}

// TestAcknowledgeInform checks that the DHCPACK for a DHCPINFORM has neither
// an address in yiaddr nor lease time parameters, also if a handler set them
// (RFC 2131, section 4.3.5), keeps the other parameters the handlers set, and
// has the subnet mask if the client asks for it.
func TestAcknowledgeInform(t *testing.T) {
	_, network, err := net.ParseCIDR("10.0.0.1/24")
	require.NoError(t, err)

	srv := &Server{IP: net.IP{10, 0, 0, 1}, Network: *network}

	for name, tc := range map[string]struct {
		requested []dhcpv4.OptionCode
		mask      net.IPMask // the subnet mask a handler set
		expected  string     // the subnet mask of the DHCPACK
	}{
		"subnet mask asked for": {
			requested: []dhcpv4.OptionCode{dhcpv4.OptionSubnetMask, dhcpv4.OptionRouter},
			expected:  "255.255.255.0",
		},
		"subnet mask set by a handler": {
			requested: []dhcpv4.OptionCode{dhcpv4.OptionSubnetMask, dhcpv4.OptionRouter},
			mask:      net.CIDRMask(16, 32),
			expected:  "255.255.0.0",
		},
		"subnet mask not asked for": {
			requested: []dhcpv4.OptionCode{dhcpv4.OptionRouter},
		},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := dhcpv4.New(
				dhcpv4.WithMessageType(dhcpv4.MessageTypeInform),
				dhcpv4.WithClientIP(net.IP{10, 0, 0, 50}),
				dhcpv4.WithRequestedOptions(tc.requested...),
			)
			require.NoError(t, err)

			res, err := dhcpv4.NewReplyFromRequest(req,
				dhcpv4.WithYourIP(net.IP{10, 0, 0, 60}),
				dhcpv4.WithOption(dhcpv4.OptIPAddressLeaseTime(time.Hour)),
				dhcpv4.WithOption(dhcpv4.OptRenewTimeValue(30*time.Minute)),
				dhcpv4.WithOption(dhcpv4.OptRebindingTimeValue(52*time.Minute)),
				dhcpv4.WithOption(dhcpv4.OptRouter(net.IP{10, 0, 0, 1})),
			)
			require.NoError(t, err)

			if tc.mask != nil {
				res.UpdateOption(dhcpv4.OptSubnetMask(tc.mask))
			}

			require.NoError(t, srv.acknowledgeInform(context.Background(), req, res))

			assert.Equal(t, dhcpv4.MessageTypeAck, res.MessageType())
			assert.True(t, res.YourIPAddr.IsUnspecified(), "yiaddr %s", res.YourIPAddr)
			assert.False(t, res.Options.Has(dhcpv4.OptionIPAddressLeaseTime))
			assert.False(t, res.Options.Has(dhcpv4.OptionRenewTimeValue))
			assert.False(t, res.Options.Has(dhcpv4.OptionRebindingTimeValue))
			assert.True(t, res.Options.Has(dhcpv4.OptionRouter))

			if tc.expected == "" {
				assert.False(t, res.Options.Has(dhcpv4.OptionSubnetMask))
			} else {
				assert.Equal(t, tc.expected, net.IP(res.SubnetMask()).String())
			}
		})
	}
}

// responseConn is a net.PacketConn that keeps the last response written to
// it.
type responseConn struct {
	net.PacketConn
	response []byte
}

func (c *responseConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	c.response = append([]byte(nil), b...)
	return len(b), nil
}

// TestForbiddenOptions checks that a response has none of the options that
// RFC 2131, table 3, keeps servers from sending, and the message type and
// the server identifier that it must have, whatever a handler sets.
func TestForbiddenOptions(t *testing.T) {
	forbidden := []dhcpv4.Option{
		dhcpv4.OptRequestedIPAddress(net.IP{10, 0, 0, 9}),
		dhcpv4.OptParameterRequestList(dhcpv4.OptionRouter),
		dhcpv4.OptMaxMessageSize(1500),
		dhcpv4.OptClientIdentifier([]byte{0, 1, 2, 3}),
		dhcpv4.OptServerIdentifier(net.IP{10, 0, 0, 9}),
	}

	for request, response := range map[dhcpv4.MessageType]dhcpv4.MessageType{
		dhcpv4.MessageTypeDiscover: dhcpv4.MessageTypeOffer,
		dhcpv4.MessageTypeRequest:  dhcpv4.MessageTypeAck,
	} {
		for name, clientID := range map[string][]byte{
			"without client identifier": nil,
			"with client identifier":    {0, 7, 8, 9},
		} {
			t.Run(request.String()+" "+name, func(t *testing.T) {
				_, network, err := net.ParseCIDR("10.0.0.1/24")
				require.NoError(t, err)

				srv := &Server{IP: net.IP{10, 0, 0, 1}, Network: *network}
				srv.buildMiddlewareChain(nil)
				srv.chain = plugin.HandlerFunc(func(_ context.Context, _, res *dhcpv4.DHCPv4) error {
					res.YourIPAddr = net.IP{10, 0, 0, 5}
					res.UpdateOption(dhcpv4.OptMessageType(response))
					for _, o := range forbidden {
						res.UpdateOption(o)
					}
					return nil
				})

				req, err := dhcpv4.New(dhcpv4.WithMessageType(request), dhcpv4.WithHwAddr(net.HardwareAddr{0, 1, 2, 3, 4, 5}))
				require.NoError(t, err)
				if clientID != nil {
					req.UpdateOption(dhcpv4.OptClientIdentifier(clientID))
				}

				conn := new(responseConn)
				require.NoError(t, srv.serveDHCPv4(conn, req.ToBytes(), &net.UDPAddr{IP: net.IPv4zero, Port: dhcpv4.ClientPort}))

				res, err := dhcpv4.FromBytes(conn.response)
				require.NoError(t, err)

				assert.Equal(t, response, res.MessageType())
				assert.Equal(t, "10.0.0.1", res.ServerIdentifier().String())
				assert.False(t, res.Options.Has(dhcpv4.OptionRequestedIPAddress))
				assert.False(t, res.Options.Has(dhcpv4.OptionParameterRequestList))
				assert.False(t, res.Options.Has(dhcpv4.OptionMaximumDHCPMessageSize))
				assert.Equal(t, clientID, res.Options.Get(dhcpv4.OptionClientIdentifier))
			})
		}
	}
}

// databaseWithoutDecline is a lease database that can't keep an address that
// another device uses from being leased: it isn't a lease.Decliner.
type databaseWithoutDecline struct{ lease.Database }

// TestCheckUnusedWithoutDecline checks that a client doesn't keep the
// reservation of an address that another device uses, which would keep it from
// getting another address, if the lease database can't decline the address.
func TestCheckUnusedWithoutDecline(t *testing.T) {
	ctx := context.Background()
	cli := lease.NewClient(net.HardwareAddr{0, 1, 2, 3, 4, 5})
	ip, other := net.IP{10, 0, 0, 5}, net.IP{10, 0, 0, 6}

	srv := &Server{
		Database: databaseWithoutDecline{storage.NewDatabase(memory.New())},
		ProbeAddress: func(_ context.Context, addr net.IP, _ lease.Client) (bool, error) {
			return addr.Equal(ip), nil
		},
	}

	require.NoError(t, srv.Database.Reserve(ctx, ip, cli))
	assert.False(t, srv.CheckUnused(ctx, ip, cli))

	require.NoError(t, srv.Database.Reserve(ctx, other, cli))
	assert.True(t, srv.CheckUnused(ctx, other, cli))
}
