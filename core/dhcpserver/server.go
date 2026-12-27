package dhcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/nextdhcp/nextdhcp/core/log"
	"github.com/nextdhcp/nextdhcp/core/log/caddylog"
	"github.com/nextdhcp/nextdhcp/core/socket"
	"github.com/nextdhcp/nextdhcp/core/utils/iface"
	"github.com/nextdhcp/nextdhcp/plugin"
	"github.com/rs/zerolog"
)

// listenDHCP opens the connection a server receives requests on and sends
// responses through. Tests replace it so they don't need raw sockets.
var listenDHCP = func(l zerolog.Logger, ip net.IP, ifc *net.Interface) (net.PacketConn, error) {
	return socket.ListenDHCP(l, ip, ifc)
}

// Server serves DHCP clients on one subnet. Each server block of the Dhcpfile
// is adapted to one Server.
type Server struct {
	// Subnet is the subnet to serve, and is required. It is either an IPv4
	// address in CIDR notation, where the address is the server's own address
	// on the subnet (for example 192.168.0.1/24), or the name of a network
	// interface that has exactly one IPv4 address. If this host isn't on the
	// subnet, it is the address of the subnet (for example 192.168.0.0/24),
	// DHCP relay agents on the subnet must forward the messages of clients to
	// the server, and Interface is required.
	Subnet string `json:"subnet,omitempty"`

	// Interface is the name of the network interface to serve the subnet on.
	// It defaults to the interface that has the server's address assigned. If
	// this host isn't on the subnet, it is the one that receives the messages
	// of relay agents, which must send them to its address.
	Interface string `json:"interface,omitempty"`

	// DatabaseConfig configures the lease database. It defaults to a bolt
	// database in the file "<server address>.db" in the working directory, or
	// in "<network address>-<prefix length>.db", like "10.2.0.0-24.db", if
	// this host isn't on the subnet.
	DatabaseConfig *DatabaseConfig `json:"database,omitempty"`

	// DisableProbe turns off the check whether a device on the subnet uses a
	// new address before a client is offered it, which takes about a second,
	// see CheckUnused.
	DisableProbe bool `json:"disable_probe,omitempty"`

	// HandlersRaw is the handler chain, in the order requests are passed
	// through it. Each handler decides whether to call the next one.
	HandlersRaw []json.RawMessage `json:"handle,omitempty" caddy:"namespace=dhcp.handlers inline_key=handler"`

	// IP is the server's own address on the subnet, or the one of the
	// interface if this host isn't on the subnet. It is set when the server is
	// provisioned.
	IP net.IP `json:"-"`

	// Network is the subnet. It is set when the server is provisioned.
	Network net.IPNet `json:"-"`

	// Database is the lease database that is queried for new leases and
	// reservations. It is opened when the server is provisioned.
	Database lease.Database `json:"-"`

	// ProbeAddress reports whether a device on the subnet uses ip. The client
	// cli doesn't count if it asks for ip itself. Plugins ask ProbeAddress
	// before they give cli an address that, as far as the lease database
	// knows, another client may still use. It is set when the server is
	// provisioned, and asks with ARP, see socket.ProbeARP. It is nil if this
	// host isn't on the subnet, which ARP doesn't reach then. Plugins assume
	// that the address is in use if ProbeAddress is nil or fails.
	ProbeAddress func(ctx context.Context, ip net.IP, cli lease.Client) (bool, error) `json:"-"`

	peers   []*Server // all servers of the app, including this one
	relayed bool      // whether this host isn't on the subnet

	iface  net.Interface        // the interface the subnet is served on
	store  storage.LeaseStorage // the storage of the lease database
	chain  plugin.Handler       // the first handler of the chain
	logger zerolog.Logger
	failed chan<- error // receives the error that stops the server from serving

	conn     net.PacketConn
	stopping atomic.Bool    // set by stop, after which reading from conn fails
	serveWg  sync.WaitGroup // the read loop
	dhcpWg   sync.WaitGroup // requests being served

	// serving is canceled by stop, which ends the checks whether devices use
	// addresses, see checkContext. It's nil unless the server was started
	serving    context.Context
	endServing context.CancelFunc
}

// Provision resolves the subnet and the interface, opens the lease database
// and loads the handler chain. Handlers can get the server from the context
// they are provisioned with, using ServerFromContext.
func (s *Server) Provision(ctx caddy.Context) error {
	s.logger = caddylog.Logger(ctx)

	ip, ipNet, err := iface.ByNameOrCIDR(s.Subnet)
	if err != nil {
		return fmt.Errorf("failed to get subnet configuration for %s: %s", s.Subnet, err.Error())
	}
	s.IP = ip
	s.Network = *ipNet

	if err := s.findInterface(); err != nil {
		return fmt.Errorf("failed to find interface for subnet %s: %w", s.Network.String(), err)
	}

	if !s.relayed {
		s.ProbeAddress = func(ctx context.Context, ip net.IP, cli lease.Client) (bool, error) {
			ctx, cancel := checkContext(ctx)
			defer cancel()

			return probeAddress(ctx, &s.iface, s.IP, ip, ignoredDevice(ip, cli))
		}
	}

	if err := s.openDatabase(); err != nil {
		return fmt.Errorf("failed to open database for subnet %s: %s", s.Network.String(), err.Error())
	}

	mods, err := WithServer(ctx, s).LoadModule(s, "HandlersRaw")
	if err != nil {
		return fmt.Errorf("failed to load handlers for subnet %s: %s", s.Network.String(), err.Error())
	}

	var handlers []plugin.Middleware
	for i, m := range mods.([]any) {
		h, ok := m.(plugin.Middleware)
		if !ok {
			return fmt.Errorf("handler %d of subnet %s (%T) is not a plugin.Middleware", i, s.Network.String(), m)
		}
		handlers = append(handlers, h)
	}

	s.buildMiddlewareChain(handlers)

	return nil
}

// Cleanup closes the lease database. It is safe to call on a server that
// failed to provision.
func (s *Server) Cleanup() error {
	var err error
	if c, ok := s.store.(io.Closer); ok {
		err = c.Close()
	}

	s.store = nil
	s.Database = nil

	return err
}

// findInterface sets the interface to serve the subnet on: the configured one,
// or else the one that has the address of the server. If this host isn't on
// the subnet, it's the configured one that receives the messages of the DHCP
// relay agents on the subnet, and the server uses its address.
func (s *Server) findInterface() error {
	if s.Interface == "" {
		ifc, err := iface.ByIP(s.IP)
		if err != nil {
			return fmt.Errorf("no interface has the address %s. To serve clients of DHCP relay agents on the subnet, configure the interface that receives the messages of the relay agents", s.IP)
		}
		s.iface = *ifc

		return nil
	}

	ifc, err := net.InterfaceByName(s.Interface)
	if err != nil {
		return fmt.Errorf("failed to find interface with name %s: %s", s.Interface, err.Error())
	}
	s.iface = *ifc

	if s.hasAddress(s.IP) {
		return nil
	}

	// The address of the server may also be assigned to the interface later.
	// But no host has the address of a subnet, so if the network of the
	// interface is larger, the subnet is a part of it that this host isn't on
	if attached, err := iface.ContainsOn(s.Interface, s.IP); err == nil {
		network, _, ok := subnetAddresses(s.Network)
		attachedOnes, _ := attached.Mask.Size()
		ones, _ := s.Network.Mask.Size()

		if !ok || !s.IP.Equal(network) || attachedOnes >= ones {
			return nil
		}
	}

	// The address of a host is the server's own one. It may only be missing
	// for now, for example while this host boots, so don't take the subnet
	// for one that only relay agents reach, whose own clients get no response
	if !s.IP.Equal(s.Network.IP) {
		return fmt.Errorf("this host doesn't have the address %s. To serve clients of DHCP relay agents on a subnet that this host isn't on, configure the address of the subnet, %s", s.IP, s.Network.String())
	}

	ip, err := iface.IPv4(ifc)
	if err != nil {
		return fmt.Errorf("this host isn't on the subnet, and relay agents can't reach it: %w", err)
	}
	s.IP, s.relayed = ip, true

	return nil
}

func (s *Server) buildMiddlewareChain(handlers []plugin.Middleware) {
	var endOfChainHandler plugin.HandlerFunc = func(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
		peer := GetPeer(ctx)
		l := log.With(ctx, s.logger)

		// if it's a DHCPREQUEST that we didn't handle yet we will send
		// DHCPNAK, unless it's from a client that the server must not
		// refuse
		if Request(req) {
			if isUnknown(ctx) {
				return s.ignoreUnknown(ctx, req)
			}

			l.Warn().Msg("unhandled DHCPREQUEST, responding with DHCPNAK")
			res.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeNak))
			return nil
		}

		// a DHCPINFORM is answered with the parameters that the handlers
		// set. That's done here, once they all set theirs, and before they
		// read the response on the way back
		if Inform(req) {
			return s.acknowledgeInform(ctx, req, res)
		}

		if Release(req) && ipSet(req.ClientIPAddr) {
			return s.release(ctx, req)
		}

		if Decline(req) && ipSet(req.RequestedIPAddress()) {
			return s.decline(ctx, req)
		}

		l.Info().Msgf("%s from %s not handled. dropping", req.MessageType().String(), peer)
		return ErrNoResponse
	}

	var chain plugin.Handler = endOfChainHandler
	for i := len(handlers) - 1; i >= 0; i-- {
		chain = handlers[i].Wrap(chain)
		s.logger.Debug().Msgf("plugin (%d) %s setup", i, chain.Name())
	}

	s.chain = chain
}

// start opens the server's connection and starts serving requests from it.
func (s *Server) start() error {
	conn, err := listenDHCP(s.logger, s.IP, &s.iface)
	if err != nil {
		return fmt.Errorf("failed to listen on %s (%s): %w", s.IP, s.iface.Name, err)
	}
	s.conn = conn
	s.stopping.Store(false)
	s.serving, s.endServing = context.WithCancel(context.Background())

	s.serveWg.Add(1)
	go func() {
		defer s.serveWg.Done()

		err := s.ServePacket(conn)
		if errors.Is(err, net.ErrClosed) || s.stopping.Load() {
			return
		}

		err = fmt.Errorf("stopped serving subnet %s: %w", s.Network.String(), err)
		s.logger.Error().Msg(err.Error())
		s.reportFailure(err)
	}()

	return nil
}

// reportFailure sends err to the channel of failures, unless the error of
// another server is still waiting there.
func (s *Server) reportFailure(err error) {
	if s.failed == nil {
		return
	}

	select {
	case s.failed <- err:
	default:
	}
}

// removeStaticConflicts removes the stored leases that contradict the static
// reservations of the server's lease database, if it supports them. It only
// logs a failure: the database also removes such a lease when its client
// asks for the address.
func (s *Server) removeStaticConflicts() {
	db, ok := s.Database.(lease.StaticReserver)
	if !ok {
		return
	}

	if err := db.RemoveStaticConflicts(context.Background()); err != nil {
		s.logger.Error().Msgf("failed to remove leases of static IP addresses of subnet %s: %s", s.Network.String(), err.Error())
	}
}

// stop closes the server's connection and waits for the requests being
// served to finish.
func (s *Server) stop() error {
	if s.conn == nil {
		return nil
	}

	s.stopping.Store(true)
	err := s.conn.Close()
	s.endServing()
	s.serveWg.Wait()
	s.dhcpWg.Wait()
	s.conn = nil

	return err
}

// ServePacket serves requests read from c until reading from it fails, for
// example because c was closed.
func (s *Server) ServePacket(c net.PacketConn) error {
	for {
		payload := make([]byte, 4096)
		byteLen, addr, err := c.ReadFrom(payload)

		if byteLen > 0 {
			s.logger.Debug().Msgf("serving request from %s", addr)
			s.dhcpWg.Add(1)
			go s.serveAndLogDHCPv4(c, payload[:byteLen], addr)
		}

		if err != nil {
			if opErr, ok := err.(*net.OpError); ok {
				if opErr.Temporary() || opErr.Timeout() {
					continue
				}
			}

			return err
		}
	}
}

func (s *Server) serveAndLogDHCPv4(c net.PacketConn, payload []byte, addr net.Addr) {
	defer s.dhcpWg.Done()
	// In any case we must not panic while serving requests
	defer func() {
		if x := recover(); x != nil {
			// a panic is a bug that left the request unanswered, so log it
			// as an error: it must show at the warn and error levels too
			s.logger.Error().Msgf("Caught panic while serving a DHCP request from %s", addr.String())
			s.logger.Error().Msgf("\t%v", x)
			s.logger.Error().Msgf("%s", debug.Stack())
		}
	}()

	err := s.serveDHCPv4(c, payload, addr)
	if err != nil {
		s.logger.Warn().Msgf("failed to serve request from %s: %s", addr.String(), err.Error())
	}
}

func (s *Server) serveDHCPv4(c net.PacketConn, payload []byte, addr net.Addr) error {
	if !s.accepts(addr) {
		s.logger.Debug().Msgf("ignoring a message from %s that is not for this server", addr)
		return nil
	}

	msg, err := decode(payload)
	if err != nil {
		return err
	}

	// messages from clients are BOOTREQUESTs, and those from other servers
	// to relay agents are BOOTREPLYs (RFC 2131, section 3)
	if msg.OpCode != dhcpv4.OpcodeBootRequest {
		s.logger.Debug().Msgf("ignoring a %s from %s", msg.OpCode, addr)
		return nil
	}

	cfg := s.serverFor(msg, addr)
	if cfg == nil {
		if giaddr := msg.GatewayIPAddr; ipSet(giaddr) {
			s.logger.Warn().Msgf("ignoring %s of %s: no subnet with the relay agent %s is served", msg.MessageType(), msg.ClientHWAddr, giaddr)
		} else {
			s.logger.Debug().Msgf("ignoring %s of %s: the subnet of interface %s isn't served", msg.MessageType(), msg.ClientHWAddr, s.iface.Name)
		}

		return nil
	}

	if ipSet(msg.GatewayIPAddr) && s.leftToReceiver(cfg, addr) {
		s.logger.Debug().Msgf("leaving %s of %s to another server on interface %s, which received it too", msg.MessageType(), msg.ClientHWAddr, s.iface.Name)
		return nil
	}

	resp, err := dhcpv4.NewReplyFromRequest(msg)
	if err != nil {
		return err
	}

	// If the request message has the server identifier option set we must check
	// if it identifies our server and drop the request entirely if not
	if id := msg.ServerIdentifier(); ipSet(id) {
		if !cfg.identifiedBy(id) {
			s.logger.Debug().Msgf("ignoring packet with incorrect server ID %q from %s", id, msg.ClientHWAddr)
			if Request(msg) {
				cfg.withdrawOffer(context.Background(), msg)
			}

			return nil
		}
	} else if !ipSet(msg.GatewayIPAddr) && cfg.leftToPeer(msg) {
		s.logger.Debug().Msgf("leaving %s of %s to the server of its subnet", msg.MessageType(), msg.ClientHWAddr)
		return nil
	}

	// make sure to add the server identifier option to all DHCP messages
	// as per RFC2131
	resp.UpdateOption(dhcpv4.OptServerIdentifier(cfg.IP))

	switch msg.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		resp.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeOffer))
	case dhcpv4.MessageTypeRequest:
		// Response message type for Request (either ACK or NAK) should be set
		// by plugins
		fallthrough

	default:
		resp.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeNone))
	}

	cfg.logger.Debug().Msgf("-> %s from %s (%s)", msg.MessageType(), addr, msg.HostName())

	ctx := context.Background()
	if s.serving != nil {
		ctx = context.WithValue(ctx, servingKey{}, s.serving)
	}
	ctx = lease.WithDatabase(ctx, cfg.Database)
	ctx = WithPeer(ctx, addr)
	ctx = log.AddRequestFields(ctx, msg)

	// Whether the server has a record of a rebooting or rebinding client is
	// looked up before the handlers serve its request: a handler that
	// refuses the request may remove the record, like the lease of an
	// address that clients don't get anymore
	silent := cfg.hasNoRecord(ctx, msg, addr)
	if silent {
		ctx = context.WithValue(ctx, unknownKey{}, true)
	}

	err = cfg.chain.ServeDHCP(ctx, msg, resp)
	if err != nil && err != ErrNoResponse {
		return err
	}

	if err == ErrNoResponse {
		return nil
	}

	if Nak(resp) {
		// a handler refused the request of a client that the server must
		// not refuse
		if silent {
			_ = cfg.ignoreUnknown(ctx, msg)
			return nil
		}

		clearNak(msg, resp)
		cfg.explainNak(msg, resp)
	} else {
		setBootServer(resp, cfg.IP)

		if resp.Options.Has(dhcpv4.OptionIPAddressLeaseTime) {
			setRenewalTimes(resp)
		}
	}

	if Ack(resp) {
		resp.ClientIPAddr = msg.ClientIPAddr
	}

	setServerOptions(msg, resp, cfg.IP)

	addr = updateConnectionAddresses(ctx, addr, cfg, msg, resp)

	cfg.logger.Debug().Msgf("<- %s to %s (%s)", resp.MessageType(), addr, msg.HostName())

	response, omitted := encode(msg, resp, cfg.iface.MTU)
	if len(omitted) > 0 {
		l := log.With(ctx, cfg.logger)
		l.Warn().Msgf("the options %v don't fit into the %s for %s, which accepts messages of %d octets", omitted, resp.MessageType(), msg.ClientHWAddr, maxMessageSize(msg, cfg.iface.MTU))
	}

	_, err = c.WriteTo(response, addr)
	return err
}

// unknownKey is the key of the context value that tells that the request
// being served is from a rebooting or rebinding client that the server has no
// record of, see hasNoRecord.
type unknownKey struct{}

// isUnknown reports whether the request that is served with ctx is from a
// client that the server has no record of, see hasNoRecord.
func isUnknown(ctx context.Context) bool {
	unknown, _ := ctx.Value(unknownKey{}).(bool)
	return unknown
}

// hasNoRecord reports whether req, which the server received from addr, is a
// DHCPREQUEST for an address of the subnet that the server must not refuse,
// as it has no record of the client:
//
//   - A rebooting client asks all servers whether the address it remembers is
//     still its own. The server must remain silent if it has no record of the
//     client: another DHCP server on the network may have leased it the
//     address (RFC 2131, section 4.3.2).
//   - A rebinding client asks all servers to extend its lease, as the one that
//     leased it the address doesn't answer. Servers should not respond with a
//     DHCPNAK if their information is not guaranteed to be accurate (section
//     3.2), which it only is here if the server leases the address to another
//     client. A client that sends the request to this server only, as it
//     renews its lease, takes it for the one that leased it the address.
//
// The server has a record of the client if the lease database has the
// address for it, has leased it another address until later, or has a static
// address for it. An address that it only offered to the client, or whose
// lease expired, doesn't tell which address the client has now, so it's no
// reason to refuse another one.
//
// A client that asks for an address of another network is refused whether
// the server has a record of it or not: it moved to this network.
func (s *Server) hasNoRecord(ctx context.Context, req *dhcpv4.DHCPv4, addr net.Addr) bool {
	var ip net.IP
	switch {
	case Rebooting(req):
		ip = req.RequestedIPAddress()
	case Extending(req) && (ipSet(req.GatewayIPAddr) || s.isBroadcast(destination(addr))):
		ip = req.ClientIPAddr
	default:
		return false
	}

	if !s.Network.Contains(ip) {
		return false
	}

	// a database that can't tell which records it has of a client has none
	finder, ok := s.Database.(lease.ClientFinder)
	if !ok {
		return true
	}

	records, err := finder.ClientRecords(ctx, lease.ClientOf(req))
	if err != nil {
		l := log.With(ctx, s.logger)
		l.Warn().Msgf("failed to look up the records of the client that asks for IP %s: %s", ip, err.Error())

		return true
	}

	now := time.Now()
	for _, r := range records {
		if r.IP.Equal(ip) || r.Current(now) {
			return false
		}
	}

	return Rebooting(req) || !s.isLeased(ctx, ip)
}

// isLeased reports whether the server has leased or reserved ip to a client
// until later. It hasn't if it fails to tell.
func (s *Server) isLeased(ctx context.Context, ip net.IP) bool {
	leases, err := s.Database.Leases(ctx)
	if err == nil && slices.ContainsFunc(leases, func(l lease.Lease) bool { return l.Address.Equal(ip) && !l.Expired() }) {
		return true
	}

	reserved, err := s.Database.ReservedAddresses(ctx)
	if err != nil {
		return false
	}

	// a static address may also have a reservation that expired, of its
	// client that released it
	now := time.Now()

	return slices.ContainsFunc(reserved, func(r lease.ReservedAddress) bool { return r.IP.Equal(ip) && !r.Expired(now) })
}

// ignoreUnknown leaves req, the DHCPREQUEST of a client that the server has no
// record of, see hasNoRecord, without response, and warns about it, as RFC
// 2131, section 4.3.2, suggests. It returns ErrNoResponse.
func (s *Server) ignoreUnknown(ctx context.Context, req *dhcpv4.DHCPv4) error {
	state, ip := "rebooting", req.RequestedIPAddress()
	if Extending(req) {
		state, ip = "rebinding", req.ClientIPAddr
	}

	l := log.With(ctx, s.logger)
	l.Warn().Msgf("not answering the DHCPREQUEST of %s client %s for IP %s: the server has no record of the client, which another DHCP server may have leased the address to", state, req.ClientHWAddr, ip)

	return ErrNoResponse
}

// acknowledgeInform makes res the DHCPACK for req, the DHCPINFORM of a client
// that has an address configured by other means and asks for the other
// parameters, which the handlers set (RFC 2131, sections 3.4 and 4.3.5). No
// address is allocated, and no lease is looked up: the DHCPACK has neither
// an address in yiaddr nor lease time parameters, even if a handler set
// them. It has the subnet mask if the client asks for it, like the responses
// of the range and static plugins, and is sent directly to the address of
// the client, which the DHCPINFORM has in ciaddr.
//
// The server checks that address for consistency, as the RFC suggests: a
// DHCPINFORM whose ciaddr is zero or not an address of the subnet gets no
// response, and a warning is logged. A DHCPNAK only answers a DHCPREQUEST.
func (s *Server) acknowledgeInform(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
	l := log.With(ctx, s.logger)

	if !ipSet(req.ClientIPAddr) || !s.Network.Contains(req.ClientIPAddr) {
		l.Warn().Msgf("ignoring DHCPINFORM of %s: its client address %s is not an address of subnet %s", req.ClientHWAddr, req.ClientIPAddr, s.Network.String())
		return ErrNoResponse
	}

	res.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeAck))
	res.YourIPAddr = net.IPv4zero

	for _, code := range leaseTimeOptions {
		res.Options.Del(code)
	}

	SetSubnetMask(req, res, s.Network.Mask)

	l.Debug().Msgf("acknowledging DHCPINFORM of %s at %s", req.ClientHWAddr, req.ClientIPAddr)

	return nil
}

// nakOptions are the options that a DHCPNAK may have: those that RFC 2131,
// table 3, allows, the client identifier, which RFC 6842 has servers return,
// and the relay agent information, which RFC 3046 has them echo.
var nakOptions = map[uint8]bool{
	dhcpv4.OptionDHCPMessageType.Code():       true,
	dhcpv4.OptionServerIdentifier.Code():      true,
	dhcpv4.OptionMessage.Code():               true,
	dhcpv4.OptionClassIdentifier.Code():       true,
	dhcpv4.OptionClientIdentifier.Code():      true,
	dhcpv4.OptionRelayAgentInformation.Code(): true,
}

// clearNak removes from resp, the DHCPNAK for req, what RFC 2131, table 3,
// keeps out of a DHCPNAK: the addresses, the names and the options that the
// handlers set for the client before one of them refused its request. It
// sets the broadcast bit of the DHCPNAK for a relayed request, so that the
// relay agent broadcasts it to the client, which may not have a correct
// address (RFC 2131, section 4.3.2).
func clearNak(req, resp *dhcpv4.DHCPv4) {
	resp.ClientIPAddr = net.IPv4zero
	resp.YourIPAddr = net.IPv4zero
	resp.ServerIPAddr = net.IPv4zero
	resp.ServerHostName = ""
	resp.BootFileName = ""

	for code := range resp.Options {
		if !nakOptions[code] {
			delete(resp.Options, code)
		}
	}

	if req.GatewayIPAddr != nil && !req.GatewayIPAddr.IsUnspecified() {
		resp.SetBroadcast()
	}
}

// explainNak adds the reason why the client is refused to resp, the DHCPNAK
// for req, unless a handler added one (RFC 2131, table 3, and RFC 2132,
// section 9.9).
func (s *Server) explainNak(req, resp *dhcpv4.DHCPv4) {
	if resp.Options.Has(dhcpv4.OptionMessage) {
		return
	}

	ip := req.RequestedIPAddress()
	if !ipSet(ip) {
		ip = req.ClientIPAddr
	}

	reason := fmt.Sprintf("address %s is not available", ip)
	if !s.Network.Contains(ip) {
		reason = fmt.Sprintf("address %s is not on this network", ip)
	}

	resp.UpdateOption(dhcpv4.OptMessage(reason))
}

// setBootServer sets the address of the server that the client boots from in
// resp, a response to a server with the address ip, unless a handler set it.
// If resp only has the name of a boot file, that's the server itself. A
// server may only return its own address if it is prepared to supply the next
// bootstrap service (RFC 2131, section 2), so a client that boots nothing
// gets none.
func setBootServer(resp *dhcpv4.DHCPv4, ip net.IP) {
	if ipSet(resp.ServerIPAddr) {
		return
	}

	if resp.BootFileName != "" || resp.Options.Has(dhcpv4.OptionBootfileName) {
		resp.ServerIPAddr = ip
	}
}

// clientOptions are the options that only clients send (RFC 2131, table 3).
var clientOptions = []dhcpv4.OptionCode{
	dhcpv4.OptionRequestedIPAddress,
	dhcpv4.OptionParameterRequestList,
	dhcpv4.OptionMaximumDHCPMessageSize,
}

// setServerOptions sets the options that a server with the address ip must
// set in each response, whatever the handlers did with them, in resp, the
// response to req, and removes those that it must not send (RFC 2131, table
// 3). The client identifier is the one the client sent, if it sent one (RFC
// 6842, section 3).
func setServerOptions(req, resp *dhcpv4.DHCPv4, ip net.IP) {
	for _, code := range clientOptions {
		resp.Options.Del(code)
	}

	resp.UpdateOption(dhcpv4.OptServerIdentifier(ip))

	resp.Options.Del(dhcpv4.OptionClientIdentifier)
	if id := req.Options.Get(dhcpv4.OptionClientIdentifier); id != nil {
		resp.UpdateOption(dhcpv4.OptClientIdentifier(id))
	}
}

// allHosts is the hardware address of all hosts on an Ethernet network.
var allHosts = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// updateConnectionAddresses returns the address to send resp, the response to
// req, to. addr is the address that req was received from
func updateConnectionAddresses(ctx context.Context, addr net.Addr, cfg *Server, req, resp *dhcpv4.DHCPv4) net.Addr {
	l := log.With(ctx, cfg.logger)

	// From RFC (https://tools.ietf.org/html/rfc2131), section 4.1:
	//
	// If the 'giaddr' field in a DHCP message from a client is non-zero, the
	// server sends any return messages to the 'DHCP server' port on the BOOTP
	// relay agent whose address appears in 'giaddr'.
	//
	// But section 4.3.5 has it send the DHCPACK for a DHCPINFORM directly to
	// the client, which has an address
	if giaddr := req.GatewayIPAddr; ipSet(giaddr) {
		if Inform(req) {
			return &net.UDPAddr{IP: req.ClientIPAddr, Port: dhcpv4.ClientPort}
		}

		l.Debug().Msgf("sending to relay agent %s", giaddr)

		return &net.UDPAddr{IP: giaddr, Port: dhcpv4.ServerPort}
	}

	a, ok := addr.(*socket.Addr)
	if !ok {
		return addr
	}

	// The response is sent from the address of the server, and from the
	// hardware address that the request was sent to, if it was sent to the
	// server only
	to := &socket.Addr{RawAddr: a.RawAddr, Local: a.Local}
	if !a.Local.IP.Equal(cfg.IP) {
		to.Local.IP = cfg.IP
		to.Local.MAC = cfg.iface.HardwareAddr
	}

	// If the 'giaddr' field is zero and the 'ciaddr' field is nonzero, then
	// the server unicasts DHCPOFFER and DHCPACK messages to the address in
	// 'ciaddr'. If 'giaddr' is zero and 'ciaddr' is zero, and the broadcast
	// bit is set, then the server broadcasts DHCPOFFER and DHCPACK messages
	// to 0xffffffff. If the broadcast bit is not set and 'giaddr' is zero and
	// 'ciaddr' is zero, then the server unicasts DHCPOFFER and DHCPACK
	// messages to the client's hardware address and 'yiaddr' address.  In
	// all cases, when 'giaddr' is zero, the server broadcasts any DHCPNAK
	// messages to 0xffffffff.
	//
	// [...] the DHCP message SHOULD be sent as an IP broadcast using an IP
	// broadcast address (preferably 0xffffffff) as the IP destination address
	// and the link-layer broadcast address as the link-layer destination
	// address. [...] the message SHOULD be sent as an IP unicast to the IP
	// address specified in the 'yiaddr' field and the link-layer address
	// specified in the 'chaddr' field.  If unicasting is not possible, the
	// message MAY be sent as an IP broadcast
	switch {
	case Nak(resp):
		// Check for DHCPNAK first: it's broadcast whatever ciaddr and the
		// broadcast bit say. A client that is refused the address it
		// asked for in INIT-REBOOT or SELECTING state has no address, so
		// it doesn't accept unicasts to yiaddr, which is zero
		to.IP, to.MAC = net.IPv4bcast.To4(), allHosts
		l.Debug().Msg("broadcasting (NAK)")

	case ipSet(req.ClientIPAddr):
		// The client may be behind a router, which its message was sent from
		to.IP = req.ClientIPAddr
		l.Debug().Msgf("unicasting to ciaddr %s (%s)", to.IP, to.MAC)

	case req.IsBroadcast():
		to.IP, to.MAC = net.IPv4bcast.To4(), allHosts
		l.Debug().Msg("broadcasting (broadcast bit set)")

	case !isUnicastMAC(req.ClientHWAddr):
		to.IP, to.MAC = net.IPv4bcast.To4(), allHosts
		l.Debug().Msgf("broadcasting (can't unicast to hardware address %q)", req.ClientHWAddr)

	default:
		to.IP, to.MAC = resp.YourIPAddr, req.ClientHWAddr
		l.Debug().Msgf("unicasting to yiaddr %s (%s)", to.IP, to.MAC)
	}

	return to
}

// isUnicastMAC reports whether mac is the Ethernet address of a single host.
func isUnicastMAC(mac net.HardwareAddr) bool {
	return len(mac) == len(allHosts) && mac[0]&0x01 == 0
}

// Interface guards
var (
	_ caddy.Provisioner  = (*Server)(nil)
	_ caddy.CleanerUpper = (*Server)(nil)
)
