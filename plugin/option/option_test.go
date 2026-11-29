package option

import (
	"context"
	"net"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCustomOption(t *testing.T) {
	cases := []struct {
		Name    string
		Value   []string
		Code    uint8
		Payload []byte
		Err     bool
	}{
		{
			"0xaa",
			[]string{"0xaabbccdd", "0xeeff"},
			0xaa,
			[]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			false,
		},
		{
			"0x88",
			[]string{"fe"},
			0x88,
			[]byte{0xfe},
			false,
		},
		{
			"fo",
			nil,
			0,
			nil,
			true,
		},
		{
			"0xaa",
			[]string{"fae"},
			0xaa,
			nil,
			true,
		},
	}

	for idx, c := range cases {
		o, v, err := parseCustomOption(c.Name, c.Value)

		if err == nil {
			assert.Equal(t, c.Code, o.Code(), "case %d: code does not match", idx)
			assert.Equal(t, c.Payload, v.ToBytes(), "case %d: payload does not match", idx)
			assert.False(t, c.Err, "case %d: expected an error", idx)
		} else {
			assert.True(t, c.Err, "case %d: did not expect an error but got %s", idx, err.Error())
		}
	}
}

func getController(input string) *caddyfile.Dispenser {
	return caddyfile.NewTestDispenser(input)
}

func unmarshalOption(c *caddyfile.Dispenser) error {
	return new(Plugin).UnmarshalCaddyfile(c)
}

func TestSetupPlugin(t *testing.T) {
	cases := []struct {
		I string
		O map[dhcpv4.OptionCode]dhcpv4.OptionValue
		E bool
	}{}

	for _, c := range cases {
		ctrl := getController(c.I)

		err := unmarshalOption(ctrl)
		if c.E {
			assert.Error(t, err)
		} else {
			assert.NoError(t, err)
		}

	}
}

// TestProvisionOptionWithoutValues checks that a JSON config with an option
// that takes one value, but has none, fails to load instead of panicking.
func TestProvisionOptionWithoutValues(t *testing.T) {
	assert.NotPanics(t, func() {
		_, err := test.Provision(t, &Plugin{OptionsRaw: []OptionConfig{{Name: "hostname"}}})
		assert.Error(t, err)
	})
}

// TestServeDHCP checks that the options a client asks for are added to the
// responses to its DHCPDISCOVER, DHCPREQUEST and DHCPINFORM messages, but to
// no other, and that options it doesn't ask for aren't.
func TestServeDHCP(t *testing.T) {
	p := new(Plugin)
	require.NoError(t, p.UnmarshalCaddyfile(caddyfile.NewTestDispenser("option router 10.0.0.1\noption nameserver 10.0.0.2")))
	p.Wrap(test.NoOpHandler)

	for mt, added := range map[dhcpv4.MessageType]bool{
		dhcpv4.MessageTypeDiscover: true,
		dhcpv4.MessageTypeRequest:  true,
		dhcpv4.MessageTypeInform:   true,
		dhcpv4.MessageTypeRelease:  false,
		dhcpv4.MessageTypeDecline:  false,
	} {
		req, err := dhcpv4.New(
			dhcpv4.WithHwAddr(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}),
			dhcpv4.WithMessageType(mt),
			dhcpv4.WithRequestedOptions(dhcpv4.OptionRouter),
		)
		require.NoError(t, err)

		res, err := dhcpv4.NewReplyFromRequest(req)
		require.NoError(t, err)
		require.NoError(t, p.ServeDHCP(context.Background(), req, res))

		assert.Equal(t, added, res.Options.Has(dhcpv4.OptionRouter), "router for %s", mt)
		assert.False(t, res.Options.Has(dhcpv4.OptionDomainNameServer), "nameserver for %s, which wasn't asked for", mt)
	}
}
