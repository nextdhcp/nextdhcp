package option

import (
	"context"
	"net"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/option"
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

// serveOptions sets up the plugin from input, and returns its response to a
// DHCPDISCOVER that asks for all options.
func serveOptions(t *testing.T, input string) *dhcpv4.DHCPv4 {
	t.Helper()

	p := new(Plugin)
	require.NoError(t, p.UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)))

	m, err := test.Provision(t, p)
	require.NoError(t, err)
	m.(*Plugin).Wrap(test.NoOpHandler)

	req, err := dhcpv4.New(
		dhcpv4.WithHwAddr(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}),
		dhcpv4.WithMessageType(dhcpv4.MessageTypeDiscover),
	)
	require.NoError(t, err)
	res, err := dhcpv4.NewReplyFromRequest(req)
	require.NoError(t, err)
	require.NoError(t, m.(*Plugin).ServeDHCP(context.Background(), req, res))

	return res
}

// TestOptionReplacesSameCode checks that an option replaces an earlier one
// with the same code, also if one of them is configured by its name and the
// other one by its code.
func TestOptionReplacesSameCode(t *testing.T) {
	for input, expected := range map[string]string{
		"option router 10.0.0.1\noption router 10.0.0.2": "10.0.0.2",
		"option router 10.0.0.1\noption 0x03 0a000002":   "10.0.0.2",
		"option 3 0a000002\noption router 10.0.0.1":      "10.0.0.1",
		"option 0x03 0a000001\noption 3 0a000002":        "10.0.0.2",
	} {
		// The options are set in a random order, so an option that isn't
		// replaced would win at times
		for range 50 {
			routers := serveOptions(t, input).Router()
			require.Len(t, routers, 1, input)
			require.Equal(t, expected, routers[0].String(), input)
		}
	}
}

// TestReservedOptions checks that options that the server sets itself, or
// that RFC 2131, table 3, keeps servers from sending, can't be configured.
// For example, clients would answer to another server identifier than the one
// the server has, and it would ignore their requests as they select another
// server.
func TestReservedOptions(t *testing.T) {
	for name, value := range map[string]string{
		"requested-ip":      "10.0.0.5",
		"server-identifier": "10.0.0.5",
		"0":                 "00",       // pad
		"0x32":              "0a000005", // requested IP address
		"52":                "01",       // option overload
		"0x35":              "05",       // DHCP message type
		"54":                "0a000005", // server identifier
		"55":                "0103",     // parameter request list
		"57":                "0240",     // maximum DHCP message size
		"61":                "0001",     // client identifier
		"82":                "0100",     // relay agent information
		"255":               "00",       // end
	} {
		err := unmarshalOption(caddyfile.NewTestDispenser("option " + name + " " + value))
		assert.ErrorContains(t, err, "option "+name+" can't be configured", name)

		// nor in a JSON config
		_, err = test.Provision(t, &Plugin{OptionsRaw: []OptionConfig{{Name: name, Values: []string{value}}}})
		assert.ErrorContains(t, err, "option "+name+" can't be configured", name)
	}
}

// TestReadmeCustomOption checks that the example of a custom option in the
// README is equal to the option the README compares it with.
func TestReadmeCustomOption(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)

	section := string(readme)
	section = section[strings.Index(section, "### Custom Options"):]
	section = section[:strings.Index(section, "## Examples")]

	named := regexp.MustCompile("`(option router [^`]+)`").FindStringSubmatch(section)
	require.Len(t, named, 2)
	custom := regexp.MustCompile("(?m)^option 0x03 .+$").FindString(section)
	require.NotEmpty(t, custom)

	expected, actual := serveOptions(t, named[1]).Router(), serveOptions(t, custom).Router()
	require.Len(t, expected, 1)
	require.Len(t, actual, 1)
	assert.Equal(t, expected[0].String(), actual[0].String())
}

// TestReadmeNames checks that the plugin supports all names its README has.
func TestReadmeNames(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)

	section := string(readme)
	section = section[strings.Index(section, "## Supported Names"):]

	names := regexp.MustCompile(`(?m)^### \*(.+)\*$`).FindAllStringSubmatch(section, -1)
	require.NotEmpty(t, names)

	for _, name := range names {
		_, ok := option.Code(name[1])
		assert.True(t, ok, "option %s is not supported", name[1])
	}
}
