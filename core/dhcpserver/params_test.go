package dhcpserver_test

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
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
