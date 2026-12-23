package option

import (
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseKnown(t *testing.T) {
	code, value, err := ParseKnown("hostname", []string{"example"})
	require.NoError(t, err)
	assert.Equal(t, dhcpv4.OptionHostName, code)
	assert.Equal(t, []byte("example"), value.ToBytes())

	code, value, err = ParseKnown("router", []string{"10.0.0.1", "10.0.0.2"})
	require.NoError(t, err)
	assert.Equal(t, dhcpv4.OptionRouter, code)
	assert.Equal(t, []byte{10, 0, 0, 1, 10, 0, 0, 2}, value.ToBytes())

	_, _, err = ParseKnown("no-such-option", []string{"value"})
	assert.Equal(t, ErrUnknownOption, err)
}

// TestParseKnownSingleValue checks that options with a single value fail
// without exactly one value, instead of panicking without any.
func TestParseKnownSingleValue(t *testing.T) {
	for _, values := range [][]string{nil, {}, {"one", "two"}} {
		assert.NotPanics(t, func() {
			_, _, err := ParseKnown("hostname", values)
			assert.Error(t, err, "%q", values)
		}, "%q", values)
	}
}

// TestParseKnownIPv4Only checks that options that hold IPv4 addresses reject
// other addresses, which have no encoding in DHCPv4 options: the option would
// be sent without a value, although RFC 2132 has at least 4 octets for each
// of them.
func TestParseKnownIPv4Only(t *testing.T) {
	for name, parser := range optionParser {
		values := map[string]string{
			"IPv4":        "10.0.0.1",
			"IPv6":        "2001:db8::53",
			"not an IP":   "nameserver",
			"mapped IPv4": "::ffff:10.0.0.1",
		}

		switch p := parser.(type) {
		case list:
			if _, err := p([]string{values["not an IP"]}); err == nil {
				continue // not an option that holds addresses
			}
		case single:
			if _, err := p(values["not an IP"]); err == nil {
				continue
			}
		}

		for _, valid := range []string{"IPv4", "mapped IPv4"} {
			_, value, err := ParseKnown(name, []string{values[valid]})
			if assert.NoError(t, err, "%s with %s", name, valid) {
				assert.Equal(t, []byte{10, 0, 0, 1}, value.ToBytes(), "%s with %s", name, valid)
			}
		}

		_, _, err := ParseKnown(name, []string{values["IPv6"]})
		assert.EqualError(t, err, `option `+name+`: "2001:db8::53" is not an IPv4 address`)
	}

	// an address that isn't valid isn't left out of a list
	_, _, err := ParseKnown("nameserver", []string{"10.0.0.1", "2001:db8::53"})
	assert.Error(t, err)
}

// TestTFTPServerAddress checks the TFTP server address option, which RFC
// 5859 defines as a list of IPv4 addresses with the code 150.
func TestTFTPServerAddress(t *testing.T) {
	code, value, err := ParseKnown("tftp-server-addr", []string{"10.0.0.1", "10.0.0.2"})
	require.NoError(t, err)
	assert.Equal(t, uint8(150), code.Code())
	assert.Equal(t, []byte{10, 0, 0, 1, 10, 0, 0, 2}, value.ToBytes())

	assert.Equal(t, "10.0.0.1, 10.0.0.2", ToString(code, value.ToBytes(), nil))
}

// TestOptionNames checks that each known option has a parser, and that no
// two names have the same code.
func TestOptionNames(t *testing.T) {
	names := make(map[uint8]string)
	for name, code := range options {
		assert.Contains(t, optionParser, name)

		if other, ok := names[code.Code()]; ok {
			t.Errorf("%s and %s have the code %d", name, other, code.Code())
		}
		names[code.Code()] = name
	}

	assert.Len(t, optionParser, len(options))
}
