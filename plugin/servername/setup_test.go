package servername

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerNameSetup(t *testing.T) {
	p := new(serverNamePlugin)
	require.NoError(t, p.UnmarshalCaddyfile(caddyfile.NewTestDispenser("servername nextdhcp.example.com")))
	assert.Equal(t, "nextdhcp.example.com", p.ServerName)

	for _, input := range []string{
		"servername",
		"servername one two",
		"servername one\nservername two",
	} {
		assert.Error(t, new(serverNamePlugin).UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)), input)
	}
}

// TestServerNameLength checks that clients get the whole name, and that a
// name that doesn't fit into a message is refused, instead of being cut.
func TestServerNameLength(t *testing.T) {
	longest := strings.Repeat("n", 63)

	p := new(serverNamePlugin)
	require.NoError(t, p.UnmarshalCaddyfile(caddyfile.NewTestDispenser("servername "+longest)))
	m, err := test.Provision(t, p)
	require.NoError(t, err)

	p = m.(*serverNamePlugin)
	p.Wrap(test.NoOpHandler)

	req, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee})
	require.NoError(t, err)
	res, err := dhcpv4.NewReplyFromRequest(req)
	require.NoError(t, err)
	require.NoError(t, p.ServeDHCP(context.Background(), req, res))

	received, err := dhcpv4.FromBytes(res.ToBytes())
	require.NoError(t, err)
	assert.Equal(t, longest, received.ServerHostName)

	err = new(serverNamePlugin).UnmarshalCaddyfile(caddyfile.NewTestDispenser("servername " + longest + "n"))
	assert.ErrorContains(t, err, "is too long: it has 64 characters, and only 63 fit into a message, at Testfile:1")

	// in a JSON config
	_, err = test.Provision(t, &serverNamePlugin{ServerName: longest + "n"})
	assert.ErrorContains(t, err, "is too long")
}
