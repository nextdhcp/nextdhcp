package dhcpserver

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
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
		serverMAC = net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}
		serverIP  = net.IP{10, 0, 0, 1}
		ciaddr    = net.IP{10, 0, 0, 50}
		yiaddr    = net.IP{10, 0, 0, 60}
		broadcast = net.IP{255, 255, 255, 255}
	)

	srv := &Server{
		IP:    serverIP,
		iface: net.Interface{Name: "eth0", HardwareAddr: serverMAC},
	}

	for name, tc := range map[string]struct {
		request   dhcpv4.MessageType // a DHCPREQUEST if not set
		response  dhcpv4.MessageType
		ciaddr    net.IP
		broadcast bool // the broadcast bit of the request
		to        net.IP
	}{
		"offer": {
			response: dhcpv4.MessageTypeOffer,
			to:       yiaddr,
		},
		"offer with broadcast bit": {
			response:  dhcpv4.MessageTypeOffer,
			broadcast: true,
			to:        broadcast,
		},
		"ack": {
			response: dhcpv4.MessageTypeAck,
			to:       yiaddr,
		},
		"ack with broadcast bit": {
			response:  dhcpv4.MessageTypeAck,
			broadcast: true,
			to:        broadcast,
		},
		"ack of renewal": {
			response: dhcpv4.MessageTypeAck,
			ciaddr:   ciaddr,
			to:       ciaddr,
		},
		"ack of renewal with broadcast bit": {
			response:  dhcpv4.MessageTypeAck,
			ciaddr:    ciaddr,
			broadcast: true,
			to:        ciaddr,
		},
		// a client in INIT-REBOOT or SELECTING state has no address yet
		"nak": {
			response: dhcpv4.MessageTypeNak,
			to:       broadcast,
		},
		"nak with broadcast bit": {
			response:  dhcpv4.MessageTypeNak,
			broadcast: true,
			to:        broadcast,
		},
		"nak of renewal": {
			response: dhcpv4.MessageTypeNak,
			ciaddr:   ciaddr,
			to:       broadcast,
		},
		// the DHCPACK that answers a DHCPINFORM is sent directly to the
		// address of the client (RFC 2131, section 4.3.5), and has no yiaddr
		"ack of inform": {
			request:  dhcpv4.MessageTypeInform,
			response: dhcpv4.MessageTypeAck,
			ciaddr:   ciaddr,
			to:       ciaddr,
		},
		"ack of inform with broadcast bit": {
			request:   dhcpv4.MessageTypeInform,
			response:  dhcpv4.MessageTypeAck,
			ciaddr:    ciaddr,
			broadcast: true,
			to:        ciaddr,
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := tc.request
			if request == dhcpv4.MessageTypeNone {
				request = dhcpv4.MessageTypeRequest
			}

			modifiers := []dhcpv4.Modifier{
				dhcpv4.WithHwAddr(clientMAC),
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

			addr := &socket.Addr{
				RawAddr: socket.RawAddr{MAC: clientMAC, IP: srcIP, Port: dhcpv4.ClientPort},
				Local:   socket.RawAddr{MAC: net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, IP: broadcast, Port: dhcpv4.ServerPort},
			}

			to, ok := updateConnectionAddresses(context.Background(), addr, srv, req, resp).(*socket.Addr)
			require.True(t, ok)

			assert.Equal(t, tc.to.String(), to.IP.String(), "destination IP")
			assert.Equal(t, clientMAC, to.MAC, "destination MAC")
			assert.Equal(t, serverIP.String(), to.Local.IP.String(), "source IP")
			assert.Equal(t, serverMAC, to.Local.MAC, "source MAC")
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
