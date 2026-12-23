package static

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log"
	"github.com/nextdhcp/nextdhcp/plugin"
	"github.com/rs/zerolog"
)

// Plugin allows assignment of static IP addresses to clients
// based on the MAC address. It implements plugin.Handler
type Plugin struct {
	// Addresses maps client MAC addresses to the IP addresses they are
	// leased.
	Addresses map[string]net.IP `json:"addresses,omitempty"`

	Config *dhcpserver.Server `json:"-"`
	Next   plugin.Handler     `json:"-"`
	L      zerolog.Logger     `json:"-"`

	owners map[netip.Addr]lease.ClientID // the client of each IP address
}

// Name returns "static" and implements plugin.Handler
func (s *Plugin) Name() string {
	return "static"
}

// ServeDHCP serves a DHCP request and implements plugin.Handler. If the requesting MAC
// address of the client is configured a static IP lease will be sent. While
// another client still has a lease of the static IP address, from before it
// was configured, or after the client declined it, and a device on the subnet
// still uses the address, the request is passed on to the next handler, so
// that the client is served like any other until then. If no device uses it,
// the other client's lease is ended, and the client gets its static IP
// address.
func (s *Plugin) ServeDHCP(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
	if dhcpserver.Request(req) && s.refuseStaticOfOther(ctx, req, res) {
		return nil
	}

	static, hasStatic := s.Addresses[req.ClientHWAddr.String()]
	if !hasStatic || !dhcpserver.Discover(req) && !dhcpserver.Request(req) {
		return s.Next.ServeDHCP(ctx, req, res)
	}

	l := log.With(ctx, s.L)
	cli := lease.ClientOf(req)
	leaseTime := res.IPAddressLeaseTime(dhcpserver.DefaultLeaseTime)

	if dhcpserver.Request(req) {
		reqIP := requestedIP(req)

		// Deny a DHCPREQUEST for a different IP address, so that the client
		// asks for its static address, unless that is still leased to
		// another client. For DHCPDISCOVER we can safely ignore the
		// RequestedIPAddress field by RFC
		if reqIP.String() != static.String() {
			if s.inUse(ctx, static, cli) {
				return s.Next.ServeDHCP(ctx, req, res)
			}

			l.Warn().Msgf("%s: denying request for IP %s", req.ClientHWAddr.String(), reqIP)

			res.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeNak))
			return nil
		}

		// Store the lease, so that the address stays leased to the client
		// until the lease expires if it is removed from the configuration.
		// Each request renews the lease, so the database lets it expire when
		// the client is told. If storing it fails, the client is still sent
		// its address, with the lease time configured
		stored, err := s.lease(ctx, static, cli, leaseTime)
		switch {
		case errors.Is(err, lease.ErrAddressReserved):
			l.Info().Msgf("%s: static IP %s is still leased to another client, or used by another device", req.ClientHWAddr, static)
			return s.Next.ServeDHCP(ctx, req, res)
		case err != nil:
			l.Warn().Msgf("%s: failed to store the lease of static IP %s: %s", req.ClientHWAddr, static, err.Error())
		default:
			leaseTime = stored
		}

		res.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeAck))
	} else if s.inUse(ctx, static, cli) {
		l.Info().Msgf("%s: static IP %s is still leased to another client, or used by another device", req.ClientHWAddr, static)
		return s.Next.ServeDHCP(ctx, req, res)
	}

	// TODO(ppacher): should we allow configuration of leaseTime or client specific options here?
	res.YourIPAddr = static
	res.UpdateOption(dhcpv4.OptIPAddressLeaseTime(leaseTime))
	dhcpserver.SetSubnetMask(req, res, s.Config.Network.Mask)

	l.Info().Msgf("%s: serving static IP %s (%s)", req.ClientHWAddr, res.YourIPAddr, req.MessageType())
	return nil
}

// requestedIP returns the IP address that req, a DHCPREQUEST, asks for.
func requestedIP(req *dhcpv4.DHCPv4) net.IP {
	ip := req.RequestedIPAddress()
	if ip == nil || ip.IsUnspecified() {
		ip = req.ClientIPAddr
	}

	return ip
}

// refuseStaticOfOther refuses req, a DHCPREQUEST, with a DHCPNAK if it asks
// for the static IP address of another client, and reports whether it did.
// Refusing it through the lease database ends the requesting client's lease
// of the address, so that the client the address is assigned to can get it,
// also without a plugin like range, whose refusal would end it too.
func (s *Plugin) refuseStaticOfOther(ctx context.Context, req, res *dhcpv4.DHCPv4) bool {
	ip := requestedIP(req)

	owner, ok := s.owners[addrOf(ip)]
	if !ok || owner == lease.HardwareAddrID(req.ClientHWAddr) {
		return false
	}

	l := log.With(ctx, s.L)

	_, err := s.Config.Database.Lease(ctx, ip, lease.ClientOf(req), res.IPAddressLeaseTime(dhcpserver.DefaultLeaseTime), false)
	if err != nil && !errors.Is(err, lease.ErrAddressReserved) {
		l.Warn().Msgf("%s: failed to end the lease of IP %s, the static IP of client %s: %s", req.ClientHWAddr, ip, owner, err.Error())
	}

	l.Info().Msgf("%s: denying request for IP %s, the static IP of client %s", req.ClientHWAddr, ip, owner)
	res.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeNak))

	return true
}

// inUse reports whether the static IP address ip of cli is still leased to
// another client, which may use it until that lease ends, or was declined by
// cli, as another device uses it, unless handOver ends that. If the database
// fails to tell, the client gets its address.
func (s *Plugin) inUse(ctx context.Context, ip net.IP, cli lease.Client) bool {
	err := s.Config.Database.Reserve(ctx, ip, cli)
	if errors.Is(err, lease.ErrAddressReserved) && s.handOver(ctx, ip, cli) {
		err = s.Config.Database.Reserve(ctx, ip, cli)
	}

	if err != nil && !errors.Is(err, lease.ErrAddressReserved) {
		l := log.With(ctx, s.L)
		l.Warn().Msgf("%s: failed to check whether static IP %s is leased to another client: %s", cli.HwAddr, ip, err.Error())
	}

	return errors.Is(err, lease.ErrAddressReserved)
}

// lease leases the static IP address ip to cli for leaseTime, and returns
// the lease time, like lease.Database.Lease with renew set. It fails with
// lease.ErrAddressReserved while the address is still leased to another
// client, unless handOver ends that lease.
func (s *Plugin) lease(ctx context.Context, ip net.IP, cli lease.Client, leaseTime time.Duration) (time.Duration, error) {
	t, err := s.Config.Database.Lease(ctx, ip, cli, leaseTime, true)
	if errors.Is(err, lease.ErrAddressReserved) && s.handOver(ctx, ip, cli) {
		t, err = s.Config.Database.Lease(ctx, ip, cli, leaseTime, true)
	}

	return t, err
}

// handOver ends another client's lease of the static IP address ip of cli, or
// what is left of the time that it isn't leased after cli declined it, which
// keeps cli from getting the address, if no other device on the subnet uses
// the address anymore, for example because cli replaced the device that had
// it, and reports whether it did. It keeps the lease if it can't tell
// whether a device uses the address.
func (s *Plugin) handOver(ctx context.Context, ip net.IP, cli lease.Client) bool {
	probe := s.Config.ProbeAddress
	if probe == nil {
		return false
	}

	l := log.With(ctx, s.L)

	used, err := probe(ctx, ip, cli)
	switch {
	case err != nil:
		l.Warn().Msgf("%s: failed to check whether a device uses static IP %s, which is leased to another client, or was declined: %s", cli.HwAddr, ip, err.Error())
		return false
	case used:
		return false
	}

	// release the address without a client, as the lease belongs to another
	// client than cli, and a declined address to none
	if err := s.Config.Database.Release(ctx, ip, nil); err != nil {
		l.Warn().Msgf("%s: failed to end another client's lease of static IP %s, which no device uses: %s", cli.HwAddr, ip, err.Error())
		return false
	}

	l.Info().Msgf("%s: static IP %s is available again, as no device uses it", cli.HwAddr, ip)
	return true
}

// addrOf returns ip as a netip.Addr, with IPv4 addresses in their 4-byte
// form, or the zero Addr if ip isn't an IP address.
func addrOf(ip net.IP) netip.Addr {
	addr, _ := netip.AddrFromSlice(ip)
	return addr.Unmap()
}
