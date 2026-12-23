package static

import (
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log/caddylog"
	"github.com/nextdhcp/nextdhcp/plugin"
)

func init() {
	caddy.RegisterModule(Plugin{})
	dhcpserver.RegisterHandlerDirective("static", setupStatic)
}

// CaddyModule returns the Caddy module information.
func (Plugin) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "dhcp.handlers.static",
		New: func() caddy.Module { return new(Plugin) },
	}
}

// Provision sets up the plugin for the server it is provisioned by.
func (s *Plugin) Provision(ctx caddy.Context) error {
	s.Config = dhcpserver.ServerFromContext(ctx)
	if s.Config == nil {
		return errors.New("static must be provisioned by a DHCP server")
	}

	if s.Config.Database == nil {
		return errors.New("static requires the lease database of the DHCP server")
	}

	db, ok := s.Config.Database.(lease.StaticReserver)
	if !ok {
		return fmt.Errorf("static requires a lease database with static reservations, which %T doesn't support", s.Config.Database)
	}

	s.L = caddylog.Logger(ctx)

	// ServeDHCP looks clients up by the canonical (lower case) form of their
	// MAC address, so store the addresses by that form
	addresses := make(map[string]net.IP, len(s.Addresses))
	owners := make(map[netip.Addr]lease.ClientID, len(s.Addresses))
	reservations := make([]lease.ReservedAddress, 0, len(s.Addresses))
	for key, ip := range s.Addresses {
		mac, err := net.ParseMAC(key)
		if err != nil {
			return fmt.Errorf("invalid MAC address %s: %w", key, err)
		}

		if ip == nil {
			return fmt.Errorf("no IP address configured for client %s", key)
		}

		// The client can't use another address with the subnet mask it gets.
		// The lease database refuses addresses that aren't IPv4 ones
		if network := s.Config.Network; ip.To4() != nil && !network.Contains(ip) {
			return fmt.Errorf("static IP %s of client %s is not part of the subnet %s of the server", ip, mac, network.String())
		}

		if _, ok := addresses[mac.String()]; ok {
			return fmt.Errorf("static IP address has already been configured for client %s", mac)
		}

		if other, ok := owners[addrOf(ip)]; ok {
			return fmt.Errorf("IP %s already used for client %s", ip, other)
		}

		addresses[mac.String()] = ip
		owners[addrOf(ip)] = lease.HardwareAddrID(mac)
		reservations = append(reservations, lease.ReservedAddress{
			Client: lease.NewClient(mac),
			IP:     ip,
		})
	}

	s.Addresses = addresses
	s.owners = owners

	// Reserve the addresses in the lease database, so other plugins, like
	// range, don't lease them to other clients
	for _, r := range reservations {
		if err := db.ReserveStatic(ctx, r); err != nil {
			return fmt.Errorf("failed to reserve static IP %s for client %s: %w", r.IP, r.ID, err)
		}
	}

	return nil
}

// Wrap implements plugin.Middleware.
func (s *Plugin) Wrap(next plugin.Handler) plugin.Handler {
	s.Next = next
	return s
}

func setupStatic(h dhcpserver.Helper) (caddy.Module, error) {
	plg := new(Plugin)
	return plg, plg.UnmarshalCaddyfile(h.Dispenser)
}

// UnmarshalCaddyfile sets up the plugin from all static directives of a
// server block.
func (s *Plugin) UnmarshalCaddyfile(c *caddyfile.Dispenser) error {
	addr := make(map[string]net.IP)
	ips := make(map[string]string) // the client of each IP address

	for c.Next() {
		if !c.NextArg() {
			return c.ArgErr()
		}

		mac, err := net.ParseMAC(c.Val())
		if err != nil {
			return c.ArgErr()
		}
		key := mac.String()

		if !c.NextArg() {
			return c.ArgErr()
		}
		ip := net.ParseIP(c.Val())
		if ip == nil {
			return c.ArgErr()
		}

		if e, ok := addr[key]; ok {
			return fmt.Errorf("static IP address %s has already been configured for client %s", e.String(), key)
		}

		if other, ok := ips[ip.String()]; ok {
			return fmt.Errorf("IP %s already used for client %s", ip, other)
		}

		addr[key] = ip
		ips[ip.String()] = key
	}

	s.Addresses = addr

	return nil
}

// Interface guards
var (
	_ caddy.Provisioner     = (*Plugin)(nil)
	_ caddyfile.Unmarshaler = (*Plugin)(nil)
	_ plugin.Middleware     = (*Plugin)(nil)
)
