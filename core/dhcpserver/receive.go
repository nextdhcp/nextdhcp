package dhcpserver

import (
	"net"
	"slices"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/socket"
)

// hostAddresses returns the IP addresses of this host. Tests replace it.
var hostAddresses = func() ([]net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}

	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok {
			ips = append(ips, ipNet.IP)
		}
	}

	return ips, nil
}

// hasAddress reports whether ip is an address of this host.
func (s *Server) hasAddress(ip net.IP) bool {
	ips, err := hostAddresses()
	if err != nil {
		s.logger.Warn().Msgf("failed to list the addresses of this host: %s", err.Error())
		return false
	}

	return slices.ContainsFunc(ips, ip.Equal)
}

// hasPeer reports whether f holds for another server of the app.
func (s *Server) hasPeer(f func(peer *Server) bool) bool {
	return slices.ContainsFunc(s.peers, func(peer *Server) bool { return peer != s && f(peer) })
}

// onSameInterface reports whether peer serves its subnet on the interface of
// the server, so that both receive the same frames.
func (s *Server) onSameInterface(peer *Server) bool {
	return peer.iface.Index == s.iface.Index
}

// destination returns the IP address that the message received from addr was
// sent to, or nil if the connection doesn't tell.
func destination(addr net.Addr) net.IP {
	if a, ok := addr.(*socket.Addr); ok {
		return a.Local.IP
	}

	return nil
}

// isBroadcast reports whether ip is the address of all hosts on the network of
// the interface. Some hosts use an address with 0 for -1, which isn't
// standard (RFC 1122, section 3.3.6).
func (s *Server) isBroadcast(ip net.IP) bool {
	if ip.Equal(net.IPv4bcast) || ip.Equal(net.IPv4zero) {
		return true
	}

	network, broadcast, ok := subnetAddresses(s.Network)

	return ok && !s.relayed && (ip.Equal(network) || ip.Equal(broadcast))
}

// accepts reports whether the server serves the messages that are received
// from addr, by the IP address they were sent to: the address of the server,
// a broadcast address, or another address of this host. The AF_PACKET socket
// of a server receives all messages to DHCP servers that arrive on its
// interface, also those that this host only routes to another DHCP server,
// like the DHCPREQUEST that a client renews its lease with. A host must
// discard datagrams that aren't for it (RFC 1122, section 3.2.1.3). A message
// to the address of another server on the interface is left to that server,
// which receives it too.
func (s *Server) accepts(addr net.Addr) bool {
	dst := destination(addr)
	if dst == nil || dst.Equal(s.IP) || s.isBroadcast(dst) {
		return true
	}

	if s.hasPeer(func(peer *Server) bool { return s.onSameInterface(peer) && dst.Equal(peer.IP) }) {
		return false
	}

	return s.hasAddress(dst)
}

// receiver returns the server whose connection receives the messages for s.
// That's s itself, unless this host isn't on its subnet: then, relay agents
// send the messages to an address that another server may have too, which
// passes them on, see serverFor.
func (s *Server) receiver() *Server {
	if !s.relayed {
		return s
	}

	for _, relayed := range []bool{false, true} {
		for _, srv := range s.peers {
			if srv.relayed == relayed && srv.IP.Equal(s.IP) {
				return srv
			}
		}
	}

	return s
}

// leftToReceiver reports whether another server on the interface receives the
// message of a relay agent that the server received from addr too, and passes
// it to cfg, the server for its subnet. That's so if the message was sent to
// all hosts, or to an address of this host that no server has. The client
// must only be served once, so it's the connection of cfg that counts if it
// receives the message, or else the one of the first server that does.
func (s *Server) leftToReceiver(cfg *Server, addr net.Addr) bool {
	if dst := destination(addr); dst == nil || dst.Equal(s.IP) {
		return false
	}

	receives := func(srv *Server) bool {
		return srv.receiver() == srv && s.onSameInterface(srv) && srv.accepts(addr)
	}

	if srv := cfg.receiver(); receives(srv) {
		return srv != s
	}

	i := slices.IndexFunc(s.peers, receives)

	return i >= 0 && s.peers[i] != s
}

// serverFor returns the server for the subnet of the client that sent msg,
// which the server received from addr, or nil if none serves it. The subnet is
// the one of the relay agent that forwarded msg, or the one of the interface
// if msg has none (RFC 2131, section 4.3.1).
//
// A client that has an address sends some messages directly to the server,
// like the DHCPREQUEST to renew its lease, also if it's on another subnet. They
// have no relay agent, so the server trusts the address in ciaddr (section
// 4.3.2).
func (s *Server) serverFor(msg *dhcpv4.DHCPv4, addr net.Addr) *Server {
	// with returns the server with the smallest subnet that has ip
	with := func(ip net.IP, servers ...*Server) (found *Server) {
		longest := -1
		for _, srv := range servers {
			if ones, _ := srv.Network.Mask.Size(); srv.Network.Contains(ip) && ones > longest {
				longest, found = ones, srv
			}
		}

		return found
	}

	servers := append([]*Server{s}, s.peers...)
	if giaddr := msg.GatewayIPAddr; ipSet(giaddr) {
		return with(giaddr, servers...)
	}

	if ciaddr := msg.ClientIPAddr; ipSet(ciaddr) && !s.isBroadcast(destination(addr)) {
		relayed := slices.DeleteFunc(servers, func(srv *Server) bool { return !srv.relayed && srv != s })
		if srv := with(ciaddr, relayed...); srv != nil {
			return srv
		}
	}

	// a client on the network of the interface
	if s.relayed {
		return nil
	}

	return s
}

// identifiedBy reports whether id, the server identifier of a message,
// identifies the server. A server must accept any of its addresses as
// identifying it (RFC 2131, section 4.1), but other servers of the app have
// their own.
func (s *Server) identifiedBy(id net.IP) bool {
	if id.Equal(s.IP) {
		return true
	}

	return !s.hasPeer(func(peer *Server) bool { return id.Equal(peer.IP) }) && s.hasAddress(id)
}

// leftToPeer reports whether msg, which names no server, is about an address
// on the subnet of another server on the interface. That server receives the
// broadcasts of clients too, and knows whether the client has the address,
// while this one would take the client for one that moved here from another
// network, and refuse it the address. If the subnets of both servers have the
// address, it's the one with the smaller subnet that serves the client.
//
// A DHCPDISCOVER isn't about an address: each server may offer one.
func (s *Server) leftToPeer(msg *dhcpv4.DHCPv4) bool {
	ip := msg.ClientIPAddr
	if !ipSet(ip) {
		ip = msg.RequestedIPAddress()
	}

	if Discover(msg) || !ipSet(ip) {
		return false
	}

	own := -1
	if s.Network.Contains(ip) {
		own, _ = s.Network.Mask.Size()
	}

	return s.hasPeer(func(peer *Server) bool {
		ones, _ := peer.Network.Mask.Size()

		return s.onSameInterface(peer) && !peer.relayed && peer.Network.Contains(ip) && ones > own
	})
}
