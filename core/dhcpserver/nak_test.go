package dhcpserver_test

import (
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNak checks that a DHCPNAK has none of the addresses, names and options
// that the handlers set for clients that get an address: RFC 2131, table 3,
// keeps all of them out of a DHCPNAK. The client identifier is returned as
// RFC 6842 says.
func TestNak(t *testing.T) {
	conn := startApp(t, `
127.0.0.1/8 {
	database memory
	option router 127.0.0.1
	servername nextdhcp
	next-server 127.0.0.2
	bootfile {
		bios pxelinux.0
	}
	lease 1h
	range 127.0.0.100 127.0.0.200
}
`)
	client := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	clientID := append([]byte{byte(iana.HWTypeEthernet)}, client...)

	modifiers := []dhcpv4.Modifier{
		dhcpv4.WithHwAddr(client),
		dhcpv4.WithOption(dhcpv4.OptClientIdentifier(clientID)),
		dhcpv4.WithOption(dhcpv4.OptClientArch(iana.INTEL_X86PC)),
		dhcpv4.WithRequestedOptions(dhcpv4.OptionSubnetMask, dhcpv4.OptionRouter),
	}

	// a client that gets an address gets all of them
	_, ack := conn.bind(t, client, modifiers...)
	require.Equal(t, dhcpv4.MessageTypeAck, ack.MessageType())
	assert.Equal(t, "127.0.0.100", ack.YourIPAddr.String())
	assert.Equal(t, "127.0.0.2", ack.ServerIPAddr.String())
	assert.Equal(t, "nextdhcp", ack.ServerHostName)
	assert.Equal(t, time.Hour, ack.IPAddressLeaseTime(0))
	assert.Equal(t, "pxelinux.0", ack.BootFileNameOption())
	assert.Len(t, ack.Router(), 1)

	// a client that asks for an address outside the range is refused
	request, err := dhcpv4.New(append(modifiers,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.IP{127, 0, 0, 77})),
	)...)
	require.NoError(t, err)

	nak := conn.exchange(t, request)
	require.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())

	assert.Equal(t, request.TransactionID, nak.TransactionID)
	assert.Equal(t, client, nak.ClientHWAddr)
	assert.True(t, nak.ClientIPAddr.IsUnspecified(), "ciaddr %s", nak.ClientIPAddr)
	assert.True(t, nak.YourIPAddr.IsUnspecified(), "yiaddr %s", nak.YourIPAddr)
	assert.True(t, nak.ServerIPAddr.IsUnspecified(), "siaddr %s", nak.ServerIPAddr)
	assert.Empty(t, nak.ServerHostName)
	assert.Empty(t, nak.BootFileName)

	var options []uint8
	for code := range nak.Options {
		options = append(options, code)
	}
	assert.ElementsMatch(t, []uint8{
		dhcpv4.OptionDHCPMessageType.Code(),
		dhcpv4.OptionServerIdentifier.Code(),
		dhcpv4.OptionClientIdentifier.Code(),
		dhcpv4.OptionMessage.Code(),
	}, options)

	// it says why the client is refused (RFC 2132, section 9.9)
	assert.Equal(t, "address 127.0.0.77 is not available", nak.Message())

	assert.Equal(t, "127.0.0.1", nak.ServerIdentifier().String())
	assert.Equal(t, clientID, nak.Options.Get(dhcpv4.OptionClientIdentifier))
	assert.False(t, nak.IsBroadcast())

	// A relay agent must broadcast a DHCPNAK to the client, which may not
	// have a correct address, so the server sets the broadcast bit (RFC 2131,
	// section 4.3.2). It echoes the relay agent information, as RFC 3046
	// says.
	circuit := dhcpv4.OptGeneric(dhcpv4.AgentCircuitIDSubOption, []byte("port 1"))
	relayed, err := dhcpv4.New(
		dhcpv4.WithHwAddr(client),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.IP{127, 0, 0, 77})),
		dhcpv4.WithGatewayIP(net.IP{127, 0, 1, 1}),
		dhcpv4.WithOption(dhcpv4.OptRelayAgentInfo(circuit)),
	)
	require.NoError(t, err)
	require.False(t, relayed.IsBroadcast())

	nak = conn.exchange(t, relayed)
	require.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())

	assert.True(t, nak.IsBroadcast())
	assert.Equal(t, "127.0.1.1", nak.GatewayIPAddr.String())
	assert.Equal(t, relayed.Options.Get(dhcpv4.OptionRelayAgentInformation), nak.Options.Get(dhcpv4.OptionRelayAgentInformation))
	assert.Len(t, nak.Options, 4)

	// a client that moved here from another network
	nak = conn.exchange(t, rebootRequest(t, client, net.IP{10, 0, 0, 5}))
	require.Equal(t, dhcpv4.MessageTypeNak, nak.MessageType())
	assert.Equal(t, "address 10.0.0.5 is not on this network", nak.Message())
}
