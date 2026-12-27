package dhcpserver

import (
	"context"
	"errors"
	"net"

	"github.com/caddyserver/caddy/v2"
	"github.com/insomniacslk/dhcp/dhcpv4"
)

// ErrNoResponse is returned by plugins if no response should be sent to the client
// This may be used for DHCPRELEASE messages or by middleware handlers that filtered
// the request. It's not an actual error
var ErrNoResponse = errors.New("no response should be sent")

// Request checks if msg is a DHCPREQUEST
func Request(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeRequest
}

// Ack checks if msg is a DHCPACK
func Ack(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeAck
}

// Nak checks if msg is a DHCPNAK
func Nak(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeNak
}

// Decline checks if msg is a DHCPDECLINE
func Decline(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeDecline
}

// Offer checks if msg is a DHCPOFFER
func Offer(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeOffer
}

// Discover checks if msg is a DHCPDISCOVER
func Discover(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeDiscover
}

// Release checks if msg is DHCPRELEASE
func Release(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeRelease
}

// Inform checks if msg is a DHCPINFORM
func Inform(msg *dhcpv4.DHCPv4) bool {
	return msg.MessageType() == dhcpv4.MessageTypeInform
}

// Rebooting checks if msg is the DHCPREQUEST of a client in the INIT-REBOOT
// state, which asks whether the address it remembers is still its own: it
// names no server, unlike the DHCPREQUEST for an address that a server
// offered, and has the address as requested IP address, not as client IP
// address like the DHCPREQUEST that renews a lease (RFC 2131, section 4.3.2).
func Rebooting(msg *dhcpv4.DHCPv4) bool {
	return Request(msg) && !ipSet(msg.ServerIdentifier()) && ipSet(msg.RequestedIPAddress()) && !ipSet(msg.ClientIPAddr)
}

// ipSet reports whether a message has ip: whether it's neither missing nor
// the unspecified address.
func ipSet(ip net.IP) bool {
	return ip != nil && !ip.IsUnspecified()
}

// Extending checks if msg is the DHCPREQUEST of a client that extends its
// lease, in the RENEWING or the REBINDING state: it names no server and has
// the address of the lease as client IP address, not as requested IP address
// (RFC 2131, section 4.3.2). A client sends it to the server that leased it
// the address, and broadcasts it to all servers if that doesn't answer.
func Extending(msg *dhcpv4.DHCPv4) bool {
	return Request(msg) && !ipSet(msg.ServerIdentifier()) && !ipSet(msg.RequestedIPAddress()) && ipSet(msg.ClientIPAddr)
}

// SetSubnetMask sets the subnet mask of the response res to mask if the
// client asks for it with req, unless a handler already set one, like the
// option plugin, whose configured value must be used (RFC 2131, section
// 4.3.1). Handlers that assign an address set the subnet mask with it, so
// that the client gets the same one with its offer and with its lease.
func SetSubnetMask(req, res *dhcpv4.DHCPv4, mask net.IPMask) {
	if req.IsOptionRequested(dhcpv4.OptionSubnetMask) && !res.Options.Has(dhcpv4.OptionSubnetMask) {
		res.UpdateOption(dhcpv4.OptSubnetMask(mask))
	}
}

// PeerKey is the key used to associate a net.Addr with a
// context.Context
type PeerKey struct{}

// GetPeer returns the peer address associated with ctx
func GetPeer(ctx context.Context) net.Addr {
	val := ctx.Value(PeerKey{})
	return val.(net.Addr)
}

// WithPeer associates a peer addr with the ctx
func WithPeer(ctx context.Context, peer net.Addr) context.Context {
	return context.WithValue(ctx, PeerKey{}, peer)
}

type serverKey struct{}

// WithServer returns a copy of ctx that carries s. Servers provision their
// handlers with such a context.
func WithServer(ctx caddy.Context, s *Server) caddy.Context {
	return ctx.WithValue(serverKey{}, s)
}

// ServerFromContext returns the server that ctx carries, or nil. Handlers
// use it in Provision to get the server whose chain they are part of.
func ServerFromContext(ctx context.Context) *Server {
	s, _ := ctx.Value(serverKey{}).(*Server)
	return s
}
