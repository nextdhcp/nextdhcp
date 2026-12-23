package dhcpserver_test

import (
	"fmt"
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/stretchr/testify/assert"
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
