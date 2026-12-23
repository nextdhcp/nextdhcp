package option

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/option"
	"github.com/nextdhcp/nextdhcp/plugin"
)

// Plugin allows to configure and set arbitrary DHCP
// options. It implements the plugin.Handler interface
type Plugin struct {
	// OptionsRaw are the options to set, in the order they are configured.
	// An option replaces an earlier option with the same code.
	OptionsRaw []OptionConfig `json:"options,omitempty"`

	Next plugin.Handler `json:"-"`

	// Options are the options to set, by their codes. All of them are of
	// the type dhcpv4.GenericOptionCode, as the same code of another type
	// would be another key.
	Options map[dhcpv4.OptionCode]dhcpv4.OptionValue `json:"-"`
}

// OptionConfig configures a DHCP option.
type OptionConfig struct {
	// Name is the name of the option, like "router", or its code, like
	// "0x03".
	Name string `json:"name"`

	// Values are the values of the option.
	Values []string `json:"values,omitempty"`
}

// Name implements the plugin.Handler interface and returns "option"
func (p *Plugin) Name() string {
	return "option"
}

// ServeDHCP implements the plugin.Handler interface and will add all configured DHCP options
// if they are requested, to the responses to DHCPDISCOVER, DHCPREQUEST and DHCPINFORM messages.
// It always adds the lease time parameters, which servers return without being asked for them.
// A client that has an address configured by other means asks for them with a DHCPINFORM.
func (p *Plugin) ServeDHCP(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
	if dhcpserver.Discover(req) || dhcpserver.Request(req) || dhcpserver.Inform(req) {
		for code, value := range p.Options {
			if req.IsOptionRequested(code) || leaseTimeOptions[code.Code()] {
				// TODO(ppacher): should we only set the option if no plugin above us already
				// did it?
				res.UpdateOption(dhcpv4.OptGeneric(code, value.ToBytes()))
			}
		}
	}

	return p.Next.ServeDHCP(ctx, req, res)
}

// leaseTimeOptions are the codes of the lease time parameters, which clients
// get with an address whether they ask for them or not (RFC 2131, table 3 and
// section 4.4.5). The server leaves them out of the response to a DHCPINFORM.
var leaseTimeOptions = map[uint8]bool{
	dhcpv4.OptionIPAddressLeaseTime.Code(): true,
	dhcpv4.OptionRenewTimeValue.Code():     true,
	dhcpv4.OptionRebindingTimeValue.Code(): true,
}

// reservedOptions are the codes of the options that can't be configured,
// with the reason for each: they give a message its structure, or the server
// sets them itself, or servers must not send them (RFC 2131, table 3).
var reservedOptions = map[uint8]string{
	dhcpv4.OptionPad.Code():                    "it only pads messages",
	dhcpv4.OptionEnd.Code():                    "it ends the options of a message",
	dhcpv4.OptionOptionOverload.Code():         "the server sets it when it is needed",
	dhcpv4.OptionDHCPMessageType.Code():        "the server sets the type of its messages",
	dhcpv4.OptionServerIdentifier.Code():       "it is the address of the server, which clients select the server with",
	dhcpv4.OptionRequestedIPAddress.Code():     "only clients send it",
	dhcpv4.OptionParameterRequestList.Code():   "only clients send it",
	dhcpv4.OptionMaximumDHCPMessageSize.Code(): "only clients send it",
	dhcpv4.OptionClientIdentifier.Code():       "the server returns the one that the client sent",
	dhcpv4.OptionRelayAgentInformation.Code():  "the server returns the one that the relay agent sent",
}

func (p *Plugin) parseOption(name string, values []string) error {
	c, v, err := option.ParseKnown(name, values)
	if err != nil {
		if err != option.ErrUnknownOption {
			return err
		}

		// check if we can parse a custom option
		c, v, err = parseCustomOption(name, values)
		if err != nil {
			return err
		}
	}

	if reason, ok := reservedOptions[c.Code()]; ok {
		return fmt.Errorf("option %s can't be configured: %s", name, reason)
	}

	p.Options[dhcpv4.GenericOptionCode(c.Code())] = v

	return nil
}

func parseCustomOption(name string, values []string) (dhcpv4.OptionCode, dhcpv4.OptionValue, error) {
	// ParseUint handles octal, hex and binary values as well so let's just try to get a byte option
	// code
	code, err := strconv.ParseUint(name, 0, 8)
	if err != nil {
		return nil, nil, err
	}

	var payloads [][]byte
	for _, v := range values {
		v = strings.TrimPrefix(v, "0x")

		b, err := hex.DecodeString(v)
		if err != nil {
			return nil, nil, err
		}

		payloads = append(payloads, b)
	}

	// now merge the payloads into one byte slice
	value := dhcpv4.OptionGeneric{}
	for _, p := range payloads {
		value.Data = append(value.Data, p...)
	}

	return dhcpv4.GenericOptionCode(code), value, nil
}
