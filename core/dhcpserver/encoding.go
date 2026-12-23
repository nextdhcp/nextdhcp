package dhcpserver

import (
	"fmt"
	"math"
	"slices"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

const (
	// The 'sname' and 'file' fields of a DHCP message, and the start of its
	// options, which follow the magic cookie (RFC 2131, section 2).
	snameField   = 44
	fileField    = snameField + 64
	optionsField = fileField + 128 + 4

	// headersSize is the size of the headers of IP and UDP, which count for
	// the size of a message.
	headersSize = 20 + 8

	// minMaxMessageSize is the size of a message that each client must
	// accept, with the headers of IP and UDP (RFC 2131, section 2).
	minMaxMessageSize = 576

	// minMessageSize is the size of a BOOTP message, which some clients and
	// relay agents expect a message to have at least.
	minMessageSize = 300
)

// The values of the option overload are a combination of these (RFC 2132,
// section 9.3).
const (
	overloadFile  = 1
	overloadSname = 2
)

// requiredOptions are the options that a response must have if it's of a type
// that has them (RFC 2131, table 3, and RFC 6842, section 3). They are encoded
// first.
var requiredOptions = []dhcpv4.OptionCode{
	dhcpv4.OptionDHCPMessageType,
	dhcpv4.OptionServerIdentifier,
	dhcpv4.OptionIPAddressLeaseTime,
	dhcpv4.OptionClientIdentifier,
}

// decode decodes a message of a client. Its options include those that the
// client has in the 'file' and 'sname' fields, as the option overload tells.
// They are interpreted after those of the options field, in this order (RFC
// 2131, section 4.1), and the parts of an option that is in several fields
// are concatenated (RFC 3396, section 7).
func decode(payload []byte) (*dhcpv4.DHCPv4, error) {
	msg, err := dhcpv4.FromBytes(payload)
	if err != nil {
		return nil, err
	}

	overload := msg.Options.Get(dhcpv4.OptionOptionOverload)
	if len(overload) != 1 || overload[0] > overloadFile|overloadSname {
		return msg, nil
	}

	if overload[0]&overloadFile != 0 {
		if err := msg.Options.FromBytes(payload[fileField : optionsField-4]); err != nil {
			return nil, fmt.Errorf("failed to decode the options in the 'file' field: %w", err)
		}
		msg.BootFileName = ""
	}

	if overload[0]&overloadSname != 0 {
		if err := msg.Options.FromBytes(payload[snameField:fileField]); err != nil {
			return nil, fmt.Errorf("failed to decode the options in the 'sname' field: %w", err)
		}
		msg.ServerHostName = ""
	}

	return msg, nil
}

// maxMessageSize returns the size, with the headers of IP and UDP, that the
// response to req may have: the one that the client accepts, but not more
// than the mtu of the network, unless that's zero.
func maxMessageSize(req *dhcpv4.DHCPv4, mtu int) int {
	size := minMaxMessageSize
	if accepted, err := req.MaxMessageSize(); err == nil {
		size = max(size, int(accepted))
	}

	if mtu >= minMaxMessageSize {
		size = min(size, mtu)
	}

	return size
}

// optionOrder returns the codes of the options of resp, the response to req,
// in the order that they are encoded in, and that they are left out in if they
// don't fit, the last one first. The options that a response must have come
// first, then the others that the client asks for, in the order that it asks
// for them, which the server must try (RFC 2132, section 9.8), and then those
// that it doesn't ask for. The subnet mask is always before the router (RFC
// 2132, section 3.3). The relay agent information isn't one of them.
func optionOrder(req, resp *dhcpv4.DHCPv4) []uint8 {
	order := make([]uint8, 0, len(resp.Options))

	add := func(codes ...dhcpv4.OptionCode) {
		for _, c := range codes {
			code := c.Code()
			if _, ok := resp.Options[code]; ok && !slices.Contains(order, code) {
				order = append(order, code)
			}
		}
	}

	add(requiredOptions...)

	for _, code := range req.ParameterRequestList() {
		if code.Code() == dhcpv4.OptionRouter.Code() {
			add(dhcpv4.OptionSubnetMask)
		}
		add(code)
	}

	add(dhcpv4.OptionRenewTimeValue, dhcpv4.OptionRebindingTimeValue)

	for code := range math.MaxUint8 {
		add(dhcpv4.GenericOptionCode(code))
	}

	// those that aren't options, or that encode sets itself
	return slices.DeleteFunc(order, func(code uint8) bool {
		switch code {
		case dhcpv4.OptionPad.Code(), dhcpv4.OptionEnd.Code(),
			dhcpv4.OptionOptionOverload.Code(), dhcpv4.OptionRelayAgentInformation.Code():
			return true
		}

		return false
	})
}

// encodeOption returns the encoding of an option. An option of more than 255
// octets is split (RFC 3396, section 6).
func encodeOption(code uint8, data []byte) []byte {
	var b []byte
	for {
		part := data[:min(len(data), math.MaxUint8)]
		b = append(append(b, code, uint8(len(part))), part...)

		if data = data[len(part):]; len(data) == 0 {
			return b
		}
	}
}

// optionFields are the encoded options of a message, without the end options
// that follow them: those of the options field, and those of the 'file' and
// the 'sname' field.
type optionFields struct {
	options, file, sname []byte
	omitted              []uint8 // the codes of those that don't fit
}

// placeOptions places the options of resp with the given codes into the
// options field, which has space for size octets, and those that don't fit
// into the 'file' and 'sname' fields as far as overload allows. The options
// field then has the option overload.
func placeOptions(resp *dhcpv4.DHCPv4, order []uint8, size int, overload uint8) (f optionFields) {
	const overloadSize = 3

	fileSize, snameSize := 0, 0
	if overload != 0 {
		size -= overloadSize
	}
	if overload&overloadFile != 0 {
		fileSize = optionsField - 4 - fileField - 1
	}
	if overload&overloadSname != 0 {
		snameSize = fileField - snameField - 1
	}

	overloadAt := 0 // where the option overload is inserted
	for _, code := range order {
		b := encodeOption(code, resp.Options[code])

		switch {
		case len(f.options)+len(b) <= size:
			f.options = append(f.options, b...)
		case len(f.file)+len(b) <= fileSize:
			f.file = append(f.file, b...)
		case len(f.sname)+len(b) <= snameSize:
			f.sname = append(f.sname, b...)
		default:
			f.omitted = append(f.omitted, code)
		}

		// after the options that tell the client what the message is
		if code == dhcpv4.OptionIPAddressLeaseTime.Code() {
			overloadAt = len(f.options)
		}
	}

	var used uint8
	if len(f.file) > 0 {
		used |= overloadFile
	}
	if len(f.sname) > 0 {
		used |= overloadSname
	}
	if used != 0 {
		f.options = slices.Insert(f.options, overloadAt, encodeOption(dhcpv4.OptionOptionOverload.Code(), []byte{used})...)
	}

	return f
}

// encode encodes resp, the response to req, for a network with the given MTU.
// The message isn't larger than the client accepts, see maxMessageSize. Options
// that don't fit into the options field are encoded in the 'file' and 'sname'
// fields, unless resp has the name of a boot file or a server name in them. It
// returns the codes of those that don't fit there either, which the server
// must omit (RFC 2131, section 4.3.1).
func encode(req, resp *dhcpv4.DHCPv4, mtu int) (b []byte, omitted []uint8) {
	header := *resp
	header.Options = nil
	b = header.ToBytes()[:optionsField]

	// the end option follows the options
	size := maxMessageSize(req, mtu) - headersSize - optionsField - 1
	order := optionOrder(req, resp)

	// The relay agent information must be returned completely, or not at all,
	// as the last option, and not in the 'file' and 'sname' fields (RFC 3046,
	// section 2.2), so it takes its space first
	var relay []byte
	if data, ok := resp.Options[dhcpv4.OptionRelayAgentInformation.Code()]; ok {
		relay = encodeOption(dhcpv4.OptionRelayAgentInformation.Code(), data)

		required := len(relay)
		for _, code := range requiredOptions {
			if data, ok := resp.Options[code.Code()]; ok {
				required += len(encodeOption(code.Code(), data))
			}
		}

		if required > size {
			relay = nil
			omitted = append(omitted, dhcpv4.OptionRelayAgentInformation.Code())
		}
	}
	size -= len(relay)

	fields := placeOptions(resp, order, size, 0)

	// A DHCPNAK must not have options in the other fields (RFC 2131, table 3)
	if len(fields.omitted) > 0 && !Nak(resp) {
		var overload uint8
		if resp.BootFileName == "" {
			overload |= overloadFile
		}
		if resp.ServerHostName == "" {
			overload |= overloadSname
		}

		if overloaded := placeOptions(resp, order, size, overload); len(overloaded.omitted) < len(fields.omitted) {
			fields = overloaded
		}
	}

	end := dhcpv4.OptionEnd.Code()
	if len(fields.file) > 0 {
		copy(b[fileField:], append(fields.file, end))
	}
	if len(fields.sname) > 0 {
		copy(b[snameField:], append(fields.sname, end))
	}

	b = append(b, fields.options...)
	b = append(b, relay...)
	b = append(b, end)

	if len(b) < minMessageSize {
		b = append(b, make([]byte, minMessageSize-len(b))...)
	}

	return b, append(omitted, fields.omitted...)
}
