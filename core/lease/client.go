package lease

import (
	"fmt"
	"net"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
)

// Client is a DHCP client
type Client struct {
	// HwAddr is the hardware address of the client for which IP has been reserved
	HwAddr net.HardwareAddr

	// Hostname may hold the hostname as reported by the client
	Hostname string

	// ID identifies the client, see ClientID. A client without ID is
	// identified by its hardware address
	ID ClientID
}

// ClientID identifies a client: by the client identifier that it sends, see
// IdentifierID, or by its hardware address if it doesn't send one, see
// HardwareAddrID (RFC 2131, section 4.2).
type ClientID string

// HardwareAddrID returns the ID of the client with the hardware address mac:
// the address in the form that net.HardwareAddr.String returns.
func HardwareAddrID(mac net.HardwareAddr) ClientID {
	return ClientID(mac.String())
}

// IdentifierID returns the ID of the client that sends the client identifier
// identifier.
//
// An identifier that is made of an Ethernet address, which starts with the
// hardware type 1 (RFC 2132, section 9.14), gives the ID of that address. So a
// computer that only sends the identifier in some of its messages, for example
// not while it boots from the network, is the same client in all of them.
func IdentifierID(identifier []byte) ClientID {
	if len(identifier) == 7 && identifier[0] == byte(iana.HWTypeEthernet) {
		return HardwareAddrID(identifier[1:])
	}

	return ClientID("id:" + net.HardwareAddr(identifier).String())
}

// NewClient returns the client with the hardware address mac that doesn't
// send a client identifier, so that its hardware address is also its ID.
func NewClient(mac net.HardwareAddr) Client {
	return Client{HwAddr: mac, ID: HardwareAddrID(mac)}
}

// ClientOf returns the client that sent req. Its ID is empty if it sent
// neither a client identifier nor a hardware address.
func ClientOf(req *dhcpv4.DHCPv4) Client {
	cli := NewClient(req.ClientHWAddr)
	cli.Hostname = req.HostName()

	if identifier := req.Options.Get(dhcpv4.OptionClientIdentifier); len(identifier) > 0 {
		cli.ID = IdentifierID(identifier)
	} else if cli.ID != "" && req.HWType != iana.HWTypeEthernet {
		// the same address on another type of hardware is another client
		// (RFC 2131, section 2.1)
		cli.ID = ClientID(fmt.Sprintf("%d-%s", uint16(req.HWType), cli.ID))
	}

	return cli
}

// String implements fmt.Stringer
func (cli *Client) String() string {
	return fmt.Sprintf("%s (hostname=%s, id=%s)", cli.HwAddr, cli.Hostname, cli.ID)
}

// Clone returns a deep copy of the client
func (cli *Client) Clone() Client {
	return Client{
		HwAddr:   append(net.HardwareAddr{}, cli.HwAddr...),
		Hostname: cli.Hostname,
		ID:       cli.ID,
	}
}
