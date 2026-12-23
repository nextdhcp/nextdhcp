package ranges

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/iprange"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/nextdhcp/nextdhcp/core/log"
	"github.com/nextdhcp/nextdhcp/core/log/caddylog"
	"github.com/nextdhcp/nextdhcp/plugin"
	"github.com/rs/zerolog"
)

func init() {
	caddy.RegisterModule(RangePlugin{})
	dhcpserver.RegisterHandlerDirective("range", setupRange)
}

// RangePlugin assigned IP address from preconfigured ranges
type RangePlugin struct {
	// Ranges holds all IP ranges that can be used by the plugin
	Ranges iprange.IPRanges `json:"ranges,omitempty"`

	// Next is the next handler in the chain
	Next plugin.Handler `json:"-"`

	// Network defines the network that is served by the plugin
	// Provision copies this from the dhcpserver.Server
	Network net.IPNet `json:"-"`

	// L holds the logger to use
	L zerolog.Logger `json:"-"`
}

// CaddyModule returns the Caddy module information.
func (RangePlugin) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "dhcp.handlers.range",
		New: func() caddy.Module { return new(RangePlugin) },
	}
}

// Provision sets up the plugin for the server it is provisioned by.
func (p *RangePlugin) Provision(ctx caddy.Context) error {
	srv := dhcpserver.ServerFromContext(ctx)
	if srv == nil {
		return errors.New("range must be provisioned by a DHCP server")
	}

	// validate the ranges before merging them, which fails for invalid ones
	for _, r := range p.Ranges {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("invalid IP range %v: %w", r, err)
		}
	}

	p.Network = srv.Network
	p.L = caddylog.Logger(ctx)
	p.Ranges = iprange.Merge(p.Ranges)

	p.L.Debug().Msgf("serving %d IP ranges: %v", len(p.Ranges), p.Ranges)

	return nil
}

// Wrap implements plugin.Middleware.
func (p *RangePlugin) Wrap(next plugin.Handler) plugin.Handler {
	p.Next = next
	return p
}

func (p *RangePlugin) findUnboundAddr(ctx context.Context, mac net.HardwareAddr, requested net.IP, db lease.Database) net.IP {
	l := log.With(ctx, p.L)

	cli := lease.NewClient(mac)

	// if there's a requested IP address will try that first if it's part of our range
	// if there's a requested address that's not in our ranges will do nothing as another
	// middleware might handle the request
	if ipIsSet(requested) {
		if !p.Ranges.Contains(requested) {
			// we cannot serve the requested IP address
			// may another middleware can
			l.Warn().Msgf("%s requsted %s which is not in our defined range", mac, requested)
			return nil
		}

		err := db.Reserve(ctx, requested, cli)
		if err == nil {
			l.Debug().Msgf("%s requested previous IP address %s", mac, requested)
			return requested
		}
		l.Warn().Msgf("%s requested previous IP address %s but we failed to reserve it: %s", mac, requested, err.Error())

		// no address can be reserved for a client without hardware address
		if errors.Is(err, lease.ErrNoHardwareAddress) {
			return nil
		}

		// TODO(ppacher): should we check for context errors here?
	}

	released := false
	for _, r := range p.Ranges {
		for idx := 0; idx < r.Len(); idx++ {
			ip := r.ByIdx(idx)

			err := db.Reserve(ctx, ip, cli)
			if err != nil && !released && p.releaseOutsideRanges(ctx, mac, err, db) {
				released = true
				err = db.Reserve(ctx, ip, cli)
			}

			if err != nil {
				// failed to reserve the IP address. No other address can
				// be reserved after a context error, or for a client
				// without hardware address
				if err == context.DeadlineExceeded || err == context.Canceled || errors.Is(err, lease.ErrNoHardwareAddress) {
					return nil
				}

				continue
			}

			// we successfully reserved the IP address for the client
			return ip
		}
	}

	// we failed to find a leasable address
	return nil
}

// releaseOutsideRanges releases the lease or reservation of an IP address
// outside the ranges that keeps the client with mac from reserving an address
// of the ranges, as err says, and reports whether it did. Storages hold a
// single lease or reservation per client, and the client asks for a new
// address. Nothing else releases such an address, for example the static
// address of a client that was removed from the configuration.
func (p *RangePlugin) releaseOutsideRanges(ctx context.Context, mac net.HardwareAddr, err error, db lease.Database) bool {
	var duplicate *storage.ErrDuplicateClientID
	if !errors.As(err, &duplicate) || duplicate.IP == nil || p.Ranges.Contains(duplicate.IP) {
		return false
	}

	l := log.With(ctx, p.L)
	cli := lease.NewClient(mac)
	if err := db.Release(ctx, duplicate.IP, &cli); err != nil {
		l.Error().Msgf("%s: failed to release IP %s outside the ranges: %s", mac, duplicate.IP, err.Error())
		return false
	}

	l.Info().Msgf("%s: released IP %s, which is outside the ranges, for a new address", mac, duplicate.IP)

	return true
}

func (p *RangePlugin) findAndPrepareResponse(ctx context.Context, req, res *dhcpv4.DHCPv4, requested net.IP, db lease.Database) bool {
	ip := p.findUnboundAddr(ctx, req.ClientHWAddr, requested, db)
	if ip != nil {
		l := log.With(ctx, p.L)
		l.Debug().Msgf("found unbound address for %s: %s", req.ClientHWAddr, ip)
		res.YourIPAddr = ip
		dhcpserver.SetSubnetMask(req, res, p.Network.Mask)

		// a client that still has a lease of the address gets what remains
		// of it when it requests the address, so that's what it's offered
		// (RFC 2131, section 4.3.1)
		leaseTime := res.IPAddressLeaseTime(dhcpserver.DefaultLeaseTime)
		if r, ok := p.record(ctx, db, lease.NewClient(req.ClientHWAddr), ip); ok && r.Leased && r.Expires != nil {
			if remaining := time.Until(*r.Expires); remaining >= time.Second {
				leaseTime = remaining
			}
		}
		res.UpdateOption(dhcpv4.OptIPAddressLeaseTime(leaseTime))

		return true
	}
	return false
}

// ServeDHCP implements the plugin.Handler interface and served DHCP requests
func (p *RangePlugin) ServeDHCP(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
	l := log.With(ctx, p.L)
	db := lease.GetDatabase(ctx)
	cli := lease.NewClient(req.ClientHWAddr)

	if dhcpserver.Discover(req) {
		if p.findAndPrepareResponse(ctx, req, res, req.RequestedIPAddress(), db) {
			return nil
		}
		l.Debug().Msgf("failed to find address for %s", req.ClientHWAddr)

		// Since we are the last plugin in the middleware chain we should do
		// our best to find an IP address for that client. That means ingoring the
		// requested IP address and trying again (it might be the prefered one from
		// a different network the client was previously attached to)

		// TODO(ppacher): should we try to call though the plugin-chain before trying this?
		// Is it really safe to assume we are the last one?

		if ipIsSet(req.RequestedIPAddress()) {
			if p.findAndPrepareResponse(ctx, req, res, nil, db) {
				return nil
			}
		}

	} else

	// for DHCPREQUEST we try to actually lease the IP address
	// and send a DHCPACK if we succeeded. In any error case
	// we will NOT send a NAK as a middleware below us
	// may succeed in leasing the address

	if dhcpserver.Request(req) {
		state := "binding"
		ip := req.RequestedIPAddress()

		if ipIsSet(req.ClientIPAddr) {
			if ipIsUnset(ip) || req.ClientIPAddr.Equal(ip) {
				ip = req.ClientIPAddr
				state = "renewing"
			}
		} else if dhcpserver.Rebooting(req) {
			state = "rebooting"
		}

		if ipIsSet(ip) {
			l.Debug().Msgf("%s (%s) requests %s", req.ClientHWAddr, state, ip)

			if !p.Ranges.Contains(ip) {
				l.Info().Msgf("Ignoring lease request for %s: requested IP not inside the configured ranges %s", ip, p.Ranges.String())
				// fallthrough to the reset of the handler chain.
				// If no-one is able to lease the requested IP the server will respond with
				// DHCPNAK anyway.
				return p.Next.ServeDHCP(ctx, req, res)
			}

			// A rebooting client asks whether the address it remembers is
			// still its own, which only a server that has a record of it
			// can tell (RFC 2131, section 4.3.2). So the address is only
			// leased to the client if the database has it for the client:
			// if not, another DHCP server may have leased it the address,
			// and the server decides whether it answers at all
			if state == "rebooting" {
				if _, ok := p.record(ctx, db, cli, ip); !ok {
					l.Info().Msgf("%s (%s): not leasing %s, which the lease database doesn't have for the client", req.ClientHWAddr, state, ip)
					return p.Next.ServeDHCP(ctx, req, res)
				}
			}

			// use the leaseTime already set to the response packet
			// else we fallback to the default lease time
			activeLeaseTime := res.IPAddressLeaseTime(dhcpserver.DefaultLeaseTime)
			renewLeaseTime := state == "renewing"

			leaseTime, err := db.Lease(ctx, ip, cli, activeLeaseTime, renewLeaseTime)

			if err == nil {
				l.Info().Msgf("%s (%s): lease %s for %s (activeLeaseTime: %s)", req.ClientHWAddr, state, ip, leaseTime, activeLeaseTime)

				// tell the client when the database lets the lease expire,
				// which is earlier than the configured lease time if the
				// client keeps the lease it has
				res.UpdateOption(dhcpv4.OptIPAddressLeaseTime(leaseTime))

				// make sure we ACK the DHCPREQUEST
				res.YourIPAddr = ip

				dhcpserver.SetSubnetMask(req, res, p.Network.Mask)

				res.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeAck))

				return nil
			}

			l.Error().Msgf("%s: failed to lease requested ip %s: %s", req.ClientHWAddr, ip, err.Error())
			p.logAddressReservedError(ctx, err, db, ip, req)
		}
	} else

	// If it's a DHCPRELEASE message and part of our range we'll release it,
	// if it's leased to the client
	if dhcpserver.Release(req) && p.Ranges.Contains(req.ClientIPAddr) {
		if err := db.Release(ctx, req.ClientIPAddr, &cli); err != nil {
			return err
		}

		// No response should be sent for DHCPRELEASE messages
		return dhcpserver.ErrNoResponse
	} else

	// A client that found that another device uses the address it was given
	// declines it, so the address isn't leased for a while
	if dhcpserver.Decline(req) && p.Ranges.Contains(req.RequestedIPAddress()) {
		if err := p.decline(ctx, db, req.RequestedIPAddress(), cli); err != nil {
			return err
		}

		// No response should be sent for DHCPDECLINE messages
		return dhcpserver.ErrNoResponse
	}

	return p.Next.ServeDHCP(ctx, req, res)
}

// record returns the record that the lease database has of ip for cli: its
// lease, also if it expired, or its reservation of the address. ok is false if
// there's none, or if the database can't tell, or fails to.
func (p *RangePlugin) record(ctx context.Context, db lease.Database, cli lease.Client, ip net.IP) (record lease.ClientRecord, ok bool) {
	finder, ok := db.(lease.ClientFinder)
	if !ok {
		return lease.ClientRecord{}, false
	}

	records, err := finder.ClientRecords(ctx, cli)
	if err != nil {
		l := log.With(ctx, p.L)
		l.Warn().Msgf("%s: failed to look up the records of the client: %s", cli.HwAddr, err.Error())

		return lease.ClientRecord{}, false
	}

	for _, r := range records {
		if r.IP.Equal(ip) {
			return r, true
		}
	}

	return lease.ClientRecord{}, false
}

// declineTime is how long an IP address that a client declined isn't leased.
// The device that uses it may have it configured, so another client would
// find it in use too.
const declineTime = time.Hour

// decline keeps ip, which cli declined, from being leased for declineTime,
// and warns that another device on the network uses it, as RFC 2131 asks.
func (p *RangePlugin) decline(ctx context.Context, db lease.Database, ip net.IP, cli lease.Client) error {
	l := log.With(ctx, p.L)

	decliner, ok := db.(lease.Decliner)
	if !ok {
		return fmt.Errorf("%s declined IP %s, which another device uses, but the lease database (%T) can't keep it from being leased", cli.HwAddr, ip, db)
	}

	until := time.Now().Add(declineTime)
	switch err := decliner.Decline(ctx, ip, cli, until); {
	case errors.Is(err, lease.ErrStaticReservation):
		l.Warn().Msgf("%s declined its static IP %s: another device on the network uses it", cli.HwAddr, ip)
	case err != nil:
		return fmt.Errorf("failed to decline IP %s for %s: %w", ip, cli.HwAddr, err)
	default:
		l.Warn().Msgf("%s declined IP %s: another device on the network uses it, so it isn't leased until %s", cli.HwAddr, ip, until.Format(time.RFC3339))
	}

	return nil
}

func (p *RangePlugin) logAddressReservedError(ctx context.Context, err error, db lease.Database, ip net.IP, req *dhcpv4.DHCPv4) {
	l := log.With(ctx, p.L)
	if err != lease.ErrAddressReserved {
		return
	}

	reservedAddresses, raErr := db.ReservedAddresses(ctx)
	if raErr == nil {
		switch entry := reservedAddresses.FindIP(ip); {
		case entry == nil:
			l.Error().Msgf("%s: Database.Lease failed but IP %s is not reserved", req.ClientHWAddr, ip)
		case entry.Expires == nil:
			l.Error().Msgf("%s: IP %s is statically reserved for %s", req.ClientHWAddr, ip, entry.HwAddr)
		default:
			l.Error().Msgf("%s: IP %s is already reserved for %s and expires %s (expired=%v)", req.ClientHWAddr, ip, entry.Client, entry.Expires, entry.Expired(time.Now()))
		}
	} else {
		l.Debug().Msgf("%s: failed to get list of reserved addresses: %s", req.ClientHWAddr, raErr)
	}
}

// Name returns "range" and implements the plugin.Handler interface
func (p *RangePlugin) Name() string {
	return "range"
}

func setupRange(h dhcpserver.Helper) (caddy.Module, error) {
	plg := new(RangePlugin)
	return plg, plg.UnmarshalCaddyfile(h.Dispenser)
}

// UnmarshalCaddyfile sets up the plugin from all range directives of a
// server block.
func (p *RangePlugin) UnmarshalCaddyfile(c *caddyfile.Dispenser) error {
	for c.Next() {
		if !c.NextArg() {
			return c.ArgErr()
		}

		startIP := net.ParseIP(c.Val())
		if startIP == nil {
			return c.SyntaxErr("IPv4 address")
		}

		if !c.NextArg() {
			return c.ArgErr()
		}

		endIP := net.ParseIP(c.Val())
		if endIP == nil {
			return c.SyntaxErr("IPv4 address")
		}

		r := &iprange.IPRange{
			Start: startIP,
			End:   endIP,
		}

		if err := r.Validate(); err != nil {
			return c.Errf("invalid IP range %s: %s", r, err)
		}

		p.Ranges = iprange.Merge(append(p.Ranges, r))
	}

	return nil
}

// Interface guards
var (
	_ caddy.Provisioner     = (*RangePlugin)(nil)
	_ caddyfile.Unmarshaler = (*RangePlugin)(nil)
	_ plugin.Middleware     = (*RangePlugin)(nil)
)

func ipIsUnset(ip net.IP) bool {
	return ip == nil || ip.IsUnspecified()
}

func ipIsSet(ip net.IP) bool {
	return ip != nil && !ip.IsUnspecified()
}
