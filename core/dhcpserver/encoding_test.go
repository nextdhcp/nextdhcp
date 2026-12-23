package dhcpserver

import (
	"bytes"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The offsets of the fields of a DHCP message (RFC 2131, section 2).
const (
	snameOffset   = 44
	fileOffset    = 108
	cookieOffset  = 236
	optionsOffset = 240
)

// rawOption is an option as it is in a field of a message.
type rawOption struct {
	code uint8
	data []byte
}

// parseField returns the options of a field, which must have an end option
// that only pad options follow.
func parseField(t *testing.T, field []byte) []rawOption {
	t.Helper()

	var options []rawOption
	for i := 0; ; {
		require.Less(t, i, len(field), "the field has no end option")

		switch code := field[i]; code {
		case 0:
			i++
		case 255:
			assert.Empty(t, bytes.Trim(field[i+1:], "\x00"), "the end option isn't the last one")
			return options
		default:
			require.Less(t, i+1, len(field))
			end := i + 2 + int(field[i+1])
			require.LessOrEqual(t, end, len(field), "option %d isn't contained in the field", code)

			options = append(options, rawOption{code, field[i+2 : end]})
			i = end
		}
	}
}

func codes(options []rawOption) []uint8 {
	c := make([]uint8, 0, len(options))
	for _, o := range options {
		c = append(c, o.code)
	}

	return c
}

// generic returns an option with n octets.
func generic(code uint8, n int) dhcpv4.Option {
	return dhcpv4.OptGeneric(dhcpv4.GenericOptionCode(code), bytes.Repeat([]byte{code}, n))
}

// newExchange returns a DHCPDISCOVER that asks for the options requested, if
// any, and a DHCPOFFER with the given options.
func newExchange(t *testing.T, requested []uint8, options ...dhcpv4.Option) (req, resp *dhcpv4.DHCPv4) {
	t.Helper()

	req, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeDiscover),
		dhcpv4.WithHwAddr(net.HardwareAddr{0, 1, 2, 3, 4, 5}),
	)
	require.NoError(t, err)
	if requested != nil {
		req.UpdateOption(dhcpv4.OptGeneric(dhcpv4.OptionParameterRequestList, requested))
	}

	resp, err = dhcpv4.NewReplyFromRequest(req,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeOffer),
		dhcpv4.WithYourIP(net.IP{10, 0, 0, 5}),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.IP{10, 0, 0, 1})),
		dhcpv4.WithOption(dhcpv4.OptIPAddressLeaseTime(time.Hour)),
	)
	require.NoError(t, err)

	for _, o := range options {
		resp.UpdateOption(o)
	}

	return req, resp
}

// TestEncodeOrder checks the order of the options of a response: the ones
// the client asks for in the order it asks for them, which the server must
// try (RFC 2132, section 9.8), but the subnet mask before the router (section
// 3.3), and the relay agent information as the last one (RFC 3046, section
// 2.2).
func TestEncodeOrder(t *testing.T) {
	options := []dhcpv4.Option{
		generic(1, 4), generic(3, 4), generic(6, 4), generic(15, 5), generic(28, 4),
		generic(58, 4), generic(59, 4), generic(82, 6), generic(121, 9), generic(150, 4),
	}

	for name, tc := range map[string]struct {
		requested []uint8
		expected  []uint8
	}{
		"requested order": {
			requested: []uint8{6, 121, 1, 28, 3},
			expected:  []uint8{53, 54, 51, 6, 121, 1, 28, 3, 58, 59, 15, 150, 82},
		},
		"subnet mask before router": {
			requested: []uint8{15, 3, 1, 6},
			expected:  []uint8{53, 54, 51, 15, 1, 3, 6, 58, 59, 28, 121, 150, 82},
		},
		"options that aren't there and duplicates": {
			requested: []uint8{42, 6, 6, 51, 255, 0, 82, 15},
			expected:  []uint8{53, 54, 51, 6, 15, 58, 59, 1, 3, 28, 121, 150, 82},
		},
		"nothing requested": {
			expected: []uint8{53, 54, 51, 58, 59, 1, 3, 6, 15, 28, 121, 150, 82},
		},
	} {
		t.Run(name, func(t *testing.T) {
			req, resp := newExchange(t, tc.requested, options...)

			b, omitted := encode(req, resp, 1500)
			assert.Empty(t, omitted)
			assert.Equal(t, tc.expected, codes(parseField(t, b[optionsOffset:])))
		})
	}
}

// TestEncodeHeader checks that the header of a response is encoded like the
// DHCP library does, and that a message has at least the 300 octets of a
// BOOTP message (RFC 951).
func TestEncodeHeader(t *testing.T) {
	req, resp := newExchange(t, nil)
	resp.ServerHostName = "nextdhcp"
	resp.BootFileName = "pxelinux.0"
	resp.ServerIPAddr = net.IP{10, 0, 0, 2}
	resp.SetBroadcast()

	b, _ := encode(req, resp, 1500)
	assert.Equal(t, resp.ToBytes()[:optionsOffset], b[:optionsOffset])
	assert.Len(t, b, 300)
}

// TestEncodeSize checks that a response isn't larger than the client accepts:
// 576 octets with the headers of IP and UDP, unless the client says otherwise
// (RFC 2131, section 2, and RFC 2132, section 9.10), nor than the network
// transmits. Options that don't fit into the options field are in the 'file'
// and 'sname' fields if these are free, as the option overload tells (RFC
// 2132, section 9.3, and RFC 2131, section 4.1).
func TestEncodeSize(t *testing.T) {
	const headers = 28 // of IP and UDP

	// 53, 54 and 51 take 15 octets of the 312 octets of the options field,
	// the magic cookie 4 and the end option 1
	const free = 312 - 15 - 4 - 1

	uint8s := func(c ...uint8) []uint8 { return c }

	for name, tc := range map[string]struct {
		options  []dhcpv4.Option
		bootFile string
		server   string
		nak      bool
		maxSize  uint16 // that the client accepts, if set
		mtu      int    // 1500 if not set

		overload uint8 // the expected option overload, if any
		inField  []uint8
		inFile   []uint8
		inSname  []uint8
		omitted  []uint8
	}{
		"fits exactly": {
			options: []dhcpv4.Option{generic(200, 200), generic(201, free-200-4)},
			inField: uint8s(200, 201),
		},
		"one octet too much": {
			options:  []dhcpv4.Option{generic(200, 200), generic(201, free-200-4+1)},
			overload: 1,
			inField:  uint8s(200),
			inFile:   uint8s(201),
		},
		"all fields": {
			options:  []dhcpv4.Option{generic(200, 250), generic(201, 125), generic(202, 61), generic(203, 20)},
			overload: 3,
			inField:  uint8s(200, 203),
			inFile:   uint8s(201),
			inSname:  uint8s(202),
		},
		"boot file name in use": {
			options:  []dhcpv4.Option{generic(200, 250), generic(201, 60), generic(202, 100)},
			bootFile: "pxelinux.0",
			overload: 2,
			inField:  uint8s(200),
			inSname:  uint8s(201),
			omitted:  uint8s(202),
		},
		"no field free": {
			options:  []dhcpv4.Option{generic(200, 250), generic(201, 60)},
			bootFile: "pxelinux.0",
			server:   "nextdhcp",
			inField:  uint8s(200),
			omitted:  uint8s(201),
		},
		// "Use 'file'/'sname' fields" is a MUST NOT for a DHCPNAK (RFC 2131,
		// table 3)
		"refusal": {
			options: []dhcpv4.Option{generic(200, 250), generic(201, 60)},
			nak:     true,
			inField: uint8s(200),
			omitted: uint8s(201),
		},
		"client that accepts more": {
			options: []dhcpv4.Option{generic(200, 250), generic(201, 250), generic(202, 250)},
			maxSize: 1500,
			inField: uint8s(200, 201, 202),
		},
		// a client must accept 576 octets, and the option has no legal value
		// below that
		"client that accepts less than it must": {
			options: []dhcpv4.Option{generic(200, 250)},
			maxSize: 300,
			inField: uint8s(200),
		},
		"network that transmits less": {
			options: []dhcpv4.Option{generic(200, 250), generic(201, 250), generic(202, 250), generic(203, 100)},
			maxSize: 9000,
			mtu:     1000,
			inField: uint8s(200, 201, 203),
			omitted: uint8s(202),
		},
		// an option of more than 255 octets is split (RFC 3396)
		"long option": {
			options: []dhcpv4.Option{generic(200, 600)},
			maxSize: 1500,
			inField: uint8s(200, 200, 200),
		},
		"long option that doesn't fit": {
			options: []dhcpv4.Option{generic(200, 300), generic(201, 4)},
			inField: uint8s(201),
			omitted: uint8s(200),
		},
		// the relay agent information is the last option of the options
		// field, and must not be in another one (RFC 3046, section 2.2)
		"relay agent information": {
			options:  []dhcpv4.Option{generic(82, 100), generic(200, 170), generic(201, 100)},
			overload: 1,
			inField:  uint8s(200, 82),
			inFile:   uint8s(201),
		},
		"relay agent information that leaves little space": {
			options:  []dhcpv4.Option{generic(82, 255), generic(83, 50)},
			overload: 1,
			inField:  uint8s(82),
			inFile:   uint8s(83),
		},
		"relay agent information that doesn't fit": {
			options: []dhcpv4.Option{generic(82, 300), generic(83, 50)},
			inField: uint8s(83),
			omitted: uint8s(82),
		},
	} {
		t.Run(name, func(t *testing.T) {
			req, resp := newExchange(t, nil, tc.options...)
			resp.BootFileName, resp.ServerHostName = tc.bootFile, tc.server
			if tc.nak {
				resp.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeNak))
			}
			if tc.maxSize != 0 {
				req.UpdateOption(dhcpv4.OptMaxMessageSize(tc.maxSize))
			}
			if tc.mtu == 0 {
				tc.mtu = 1500
			}

			b, omitted := encode(req, resp, tc.mtu)
			assert.LessOrEqual(t, len(b)+headers, max(576, min(int(tc.maxSize), tc.mtu)))
			assert.ElementsMatch(t, tc.omitted, omitted)

			field := parseField(t, b[optionsOffset:])
			require.Equal(t, uint8s(53, 54, 51), codes(field[:3]))
			field = field[3:]

			if tc.overload != 0 {
				require.NotEmpty(t, field)
				assert.Equal(t, rawOption{52, []byte{tc.overload}}, field[0])
				field = field[1:]
			}
			assert.Equal(t, tc.inField, codes(field))

			if tc.inFile != nil {
				assert.Equal(t, tc.inFile, codes(parseField(t, b[fileOffset:cookieOffset])))
			} else {
				assert.Equal(t, tc.bootFile, string(bytes.TrimRight(b[fileOffset:cookieOffset], "\x00")))
			}
			if tc.inSname != nil {
				assert.Equal(t, tc.inSname, codes(parseField(t, b[snameOffset:fileOffset])))
			} else {
				assert.Equal(t, tc.server, string(bytes.TrimRight(b[snameOffset:fileOffset], "\x00")))
			}
		})
	}
}

// TestDecodeOverload checks that the server interprets the options that a
// client has in the 'file' and 'sname' fields of its message, after those of
// the options field, and in this order (RFC 2131, section 4.1), as the parts
// of an option are concatenated (RFC 3396, section 7).
func TestDecodeOverload(t *testing.T) {
	part := func(s string) []byte { return append([]byte{12, uint8(len(s))}, s...) }

	for name, tc := range map[string]struct {
		overload []byte
		hostName string
		bootFile string
		sname    string
	}{
		"file":  {[]byte{1}, "ab", "", string(part("c")) + "\xff"},
		"sname": {[]byte{2}, "ac", string(part("b")) + "\xff", ""},
		"both":  {[]byte{3}, "abc", "", ""},
		// no legal value
		"none":     {nil, "a", string(part("b")) + "\xff", string(part("c")) + "\xff"},
		"zero":     {[]byte{0}, "a", string(part("b")) + "\xff", string(part("c")) + "\xff"},
		"too long": {[]byte{1, 1}, "a", string(part("b")) + "\xff", string(part("c")) + "\xff"},
	} {
		t.Run(name, func(t *testing.T) {
			msg, err := dhcpv4.New(dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest), dhcpv4.WithOption(dhcpv4.OptHostName("a")))
			require.NoError(t, err)
			if tc.overload != nil {
				msg.UpdateOption(dhcpv4.OptGeneric(dhcpv4.OptionOptionOverload, tc.overload))
			}

			b := msg.ToBytes()
			copy(b[fileOffset:], append(part("b"), 0xff))
			copy(b[snameOffset:], append(part("c"), 0xff))

			decoded, err := decode(b)
			require.NoError(t, err)
			assert.Equal(t, tc.hostName, decoded.HostName())
			assert.Equal(t, tc.bootFile, decoded.BootFileName)
			assert.Equal(t, tc.sname, decoded.ServerHostName)
		})
	}

	t.Run("malformed", func(t *testing.T) {
		msg, err := dhcpv4.New(dhcpv4.WithOption(dhcpv4.OptGeneric(dhcpv4.OptionOptionOverload, []byte{1})))
		require.NoError(t, err)

		b := msg.ToBytes()
		for i := fileOffset; i < cookieOffset; i++ {
			b[i] = 200
		}

		_, err = decode(b)
		assert.ErrorContains(t, err, "options in the 'file' field")
	})
}

// TestEncodeDecode checks with random options that a client decodes all
// options of a response but those that encode tells it left out.
func TestEncodeDecode(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))

	for range 2000 {
		var options []dhcpv4.Option
		for range rng.IntN(20) {
			// none of those that give the message its structure
			code := uint8(1 + rng.IntN(254))
			if code == 51 || code == 52 || code == 53 || code == 54 || code == 55 || code == 57 {
				continue
			}
			options = append(options, generic(code, rng.IntN(120)*(1+rng.IntN(3))))
		}

		var requested []uint8
		for range rng.IntN(10) {
			requested = append(requested, uint8(rng.IntN(256)))
		}

		req, resp := newExchange(t, requested, options...)
		if rng.IntN(2) == 0 {
			resp.BootFileName = "boot"
		}
		if rng.IntN(2) == 0 {
			resp.ServerHostName = "server"
		}
		req.UpdateOption(dhcpv4.OptMaxMessageSize(uint16(rng.IntN(3000))))

		b, omitted := encode(req, resp, 1500)
		require.LessOrEqual(t, len(b)+28, 1500)

		decoded, err := decode(b)
		require.NoError(t, err)

		for _, code := range omitted {
			require.False(t, decoded.Options.Has(dhcpv4.GenericOptionCode(code)))
			delete(resp.Options, code)
		}
		for code, value := range resp.Options {
			require.True(t, bytes.Equal(value, decoded.Options[code]), "option %d", code)
		}
		require.Equal(t, resp.BootFileName, decoded.BootFileName)
		require.Equal(t, resp.ServerHostName, decoded.ServerHostName)
	}
}
