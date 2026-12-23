package lease

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientClone(t *testing.T) {
	cli := Client{
		HwAddr:   net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0xaa},
		Hostname: "client-hostname",
		ID:       "client",
	}

	c := cli.Clone()
	assert.Equal(t, cli, c)

	c.HwAddr[0] = 0xff
	assert.Equal(t, byte(0x00), cli.HwAddr[0])
}

func TestNewClient(t *testing.T) {
	mac := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	cli := NewClient(mac)
	assert.Equal(t, mac, cli.HwAddr)
	assert.Equal(t, ClientID("00:aa:bb:cc:dd:ee"), cli.ID)
	assert.Equal(t, cli.ID, HardwareAddrID(mac))
}

// TestClientOf checks that a client is identified by the client identifier it
// sends, and by its hardware address if it sends none (RFC 2131, section
// 4.2).
func TestClientOf(t *testing.T) {
	mac := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}

	for name, tc := range map[string]struct {
		identifier []byte
		hwType     iana.HWType // Ethernet if not set
		noHwAddr   bool
		expected   ClientID
	}{
		"no identifier":    {expected: "00:aa:bb:cc:dd:ee"},
		"empty identifier": {identifier: []byte{}, expected: "00:aa:bb:cc:dd:ee"},
		"name":             {identifier: []byte("\x00host"), expected: "id:00:68:6f:73:74"},
		"node-specific identifier": { // RFC 4361
			identifier: []byte{0xff, 0, 0, 0, 1, 0, 2, 0, 0, 0xab, 0x11, 1, 2, 3},
			expected:   "id:ff:00:00:00:01:00:02:00:00:ab:11:01:02:03",
		},
		// a client may also not send it, for example while it boots from the
		// network, so it's the same client as one with the hardware address
		"Ethernet address": {
			identifier: []byte{1, 0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee},
			expected:   "00:aa:bb:cc:dd:ee",
		},
		// the identifier counts, whatever the hardware address
		"another Ethernet address": {
			identifier: []byte{1, 0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xff},
			expected:   "00:aa:bb:cc:dd:ff",
		},
		"longer than an Ethernet address": {
			identifier: []byte{1, 0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x00},
			expected:   "id:01:00:aa:bb:cc:dd:ee:00",
		},
		"no hardware address": {
			identifier: []byte("\x00host"),
			noHwAddr:   true,
			expected:   "id:00:68:6f:73:74",
		},
		"neither": {noHwAddr: true, expected: ""},
		// "the 'hardware-address' should be typed by the type of hardware"
		// (RFC 2131, section 2.1)
		"other hardware": {hwType: iana.HWTypeIEEE802, expected: "6-00:aa:bb:cc:dd:ee"},
	} {
		t.Run(name, func(t *testing.T) {
			modifiers := []dhcpv4.Modifier{dhcpv4.WithHwAddr(mac), dhcpv4.WithOption(dhcpv4.OptHostName("host"))}
			if tc.noHwAddr {
				modifiers = append(modifiers, dhcpv4.WithHwAddr(net.HardwareAddr{}))
			}
			if tc.hwType != 0 {
				modifiers = append(modifiers, dhcpv4.WithHWType(tc.hwType))
			}
			if tc.identifier != nil {
				modifiers = append(modifiers, dhcpv4.WithOption(dhcpv4.OptClientIdentifier(tc.identifier)))
			}

			msg, err := dhcpv4.New(modifiers...)
			require.NoError(t, err)

			// like a message that a server receives
			req, err := dhcpv4.FromBytes(msg.ToBytes())
			require.NoError(t, err)

			cli := ClientOf(req)
			assert.Equal(t, tc.expected, cli.ID)
			assert.Equal(t, req.ClientHWAddr, cli.HwAddr)
			assert.Equal(t, "host", cli.Hostname)
		})
	}
}
