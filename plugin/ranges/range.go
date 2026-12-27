package ranges

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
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
	"golang.org/x/sync/singleflight"
)

func init() {
	caddy.RegisterModule(new(RangePlugin))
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

	// checkUnused reports whether no other device uses a new address that is
	// reserved for a client, see dhcpserver.Server.CheckUnused. Provision
	// copies this from the server
	checkUnused func(ctx context.Context, ip net.IP, cli lease.Client) bool

	// searches are the searches for an address that are in progress, by the
	// ID of the client
	searches singleflight.Group
}

// CaddyModule returns the Caddy module information.
func (*RangePlugin) CaddyModule() caddy.ModuleInfo {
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

		// clients can't use other addresses with the subnet mask they get
		if !srv.Network.Contains(r.Start) || !srv.Network.Contains(r.End) {
			return fmt.Errorf("IP range %v is not part of the subnet %s of the server", r, srv.Network.String())
		}
	}

	p.Network = srv.Network
	p.checkUnused = srv.CheckUnused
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

// findUnboundAddr reserves an IP address of the ranges for the client cli, and
// returns it. It fails with lease.ErrNoIPAvailable if there is none. The
// address is chosen in the order that RFC 2131, section 4.3.1, has:
//
//   - the current address of the client
//   - its previous address, whose lease expired or that it released
//   - the address it requested, if it's one of the ranges
//   - an address that no client had, as far as the lease database knows
//   - the address that wasn't leased for the longest time
//
// The first two are the addresses that the lease database has on record for
// the client. An address that isn't available to it is skipped, and so is a
// new one that another device uses. It takes a while to find out that none
// does, see checkUnused.
func (p *RangePlugin) findUnboundAddr(ctx context.Context, cli lease.Client, requested net.IP, db lease.Database) (net.IP, error) {
	l := log.With(ctx, p.L)

	records := p.records(ctx, db, cli)
	isNew := func(ip net.IP) bool {
		return !slices.ContainsFunc(records, func(r lease.ClientRecord) bool { return r.IP.Equal(ip) })
	}

	released := false

	// reserve reports whether it reserved ip for the client. It fails if no
	// other address can be reserved for the client either
	reserve := func(ip net.IP) (bool, error) {
		err := db.Reserve(ctx, ip, cli)
		if err != nil && !released && p.releaseOutsideRanges(ctx, cli, err, db) {
			released = true
			err = db.Reserve(ctx, ip, cli)
		}

		switch {
		case err == nil:
			return !isNew(ip) || p.checkUnused(ctx, ip, cli), nil
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, lease.ErrNoHardwareAddress):
			return false, err
		}

		l.Debug().Msgf("%s: IP %s is not available: %s", cli.HwAddr, ip, err.Error())

		return false, nil
	}

	var preferred []net.IP
	for _, r := range records {
		preferred = append(preferred, r.IP)
	}
	if ipIsSet(requested) {
		preferred = append(preferred, requested)
	}

	for _, ip := range preferred {
		if !p.Ranges.Contains(ip) {
			l.Debug().Msgf("%s: IP %s is not in the ranges %s", cli.HwAddr, ip, p.Ranges)
			continue
		}

		if ok, err := reserve(ip); ok || err != nil {
			return ip, err
		}
	}

	used, expired := p.addresses(ctx, db)

	for _, r := range p.Ranges {
		for idx := 0; idx < r.Len(); idx++ {
			ip := r.ByIdx(idx)
			if used[ip.String()] {
				continue
			}

			if ok, err := reserve(ip); ok || err != nil {
				return ip, err
			}
		}
	}

	for _, ip := range expired {
		if ok, err := reserve(ip); ok || err != nil {
			return ip, err
		}
	}

	return nil, lease.ErrNoIPAvailable
}

// addresses returns the IP addresses that the lease database has entries of,
// in the form that net.IP.String returns, and those addresses of the ranges
// whose lease or reservation expired, the one that expired first at first. It
// leaves out entries that the database fails to list.
func (p *RangePlugin) addresses(ctx context.Context, db lease.Database) (used map[string]bool, expired []net.IP) {
	l := log.With(ctx, p.L)

	type entry struct {
		ip      net.IP
		expires time.Time
	}

	var ended []entry
	used = make(map[string]bool)

	add := func(ip net.IP, expires *time.Time) {
		used[ip.String()] = true
		if expires != nil && !time.Now().Before(*expires) && p.Ranges.Contains(ip) {
			ended = append(ended, entry{ip.To4(), *expires})
		}
	}

	leases, err := db.Leases(ctx)
	if err != nil {
		l.Warn().Msgf("failed to list the leases: %s", err.Error())
	}
	for _, e := range leases {
		add(e.Address, &e.Expires)
	}

	reserved, err := db.ReservedAddresses(ctx)
	if err != nil {
		l.Warn().Msgf("failed to list the reserved addresses: %s", err.Error())
	}
	for _, e := range reserved {
		add(e.IP, e.Expires)
	}

	slices.SortStableFunc(ended, func(a, b entry) int { return a.expires.Compare(b.expires) })
	for _, e := range ended {
		expired = append(expired, e.ip)
	}

	return used, expired
}

// releaseOutsideRanges releases the lease or reservation of an IP address
// outside the ranges that keeps the client cli from reserving an address
// of the ranges, as err says, and reports whether it did. Storages hold a
// single lease or reservation per client, and the client asks for a new
// address. Nothing else releases such an address, for example the static
// address of a client that was removed from the configuration.
func (p *RangePlugin) releaseOutsideRanges(ctx context.Context, cli lease.Client, err error, db lease.Database) bool {
	var duplicate *storage.ErrDuplicateClientID
	if !errors.As(err, &duplicate) || duplicate.IP == nil || p.Ranges.Contains(duplicate.IP) {
		return false
	}

	l := log.With(ctx, p.L)
	if err := db.Release(ctx, duplicate.IP, &cli); err != nil {
		l.Error().Msgf("%s: failed to release IP %s outside the ranges: %s", cli.HwAddr, duplicate.IP, err.Error())
		return false
	}

	l.Info().Msgf("%s: released IP %s, which is outside the ranges, for a new address", cli.HwAddr, duplicate.IP)

	return true
}

// offer makes res the response that offers cli, the client that sent the
// DHCPDISCOVER req, an address of the ranges. It fails if there is none for
// the client.
func (p *RangePlugin) offer(ctx context.Context, req, res *dhcpv4.DHCPv4, cli lease.Client, db lease.Database) error {
	// The copies of a DHCPDISCOVER that are served at the same time wait for
	// the same address. A client sends the message again if it takes too long
	// to find out whether a device uses the address
	found, err, _ := p.searches.Do(string(cli.ID), func() (any, error) {
		return p.findUnboundAddr(ctx, cli, req.RequestedIPAddress(), db)
	})
	if err != nil {
		return err
	}
	ip := found.(net.IP)

	l := log.With(ctx, p.L)
	l.Debug().Msgf("found unbound address for %s: %s", req.ClientHWAddr, ip)

	res.YourIPAddr = ip
	dhcpserver.SetSubnetMask(req, res, p.Network.Mask)

	// a client that still has a lease of the address gets what remains of it
	// when it requests the address, so that's what it's offered (RFC 2131,
	// section 4.3.1)
	leaseTime := res.IPAddressLeaseTime(dhcpserver.DefaultLeaseTime)
	if r, ok := p.record(ctx, db, cli, ip); ok && r.Leased && r.Expires != nil {
		if remaining := time.Until(*r.Expires); remaining >= time.Second {
			leaseTime = remaining
		}
	}
	res.UpdateOption(dhcpv4.OptIPAddressLeaseTime(leaseTime))

	return nil
}

// ServeDHCP implements the plugin.Handler interface and served DHCP requests
func (p *RangePlugin) ServeDHCP(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
	l := log.With(ctx, p.L)
	db := lease.GetDatabase(ctx)
	cli := lease.ClientOf(req)

	if dhcpserver.Discover(req) {
		err := p.offer(ctx, req, res, cli, db)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, lease.ErrNoIPAvailable):
			l.Warn().Msgf("no IP address of the ranges %s is available for %s", p.Ranges, req.ClientHWAddr)
		default:
			l.Warn().Msgf("failed to find an IP address for %s: %s", req.ClientHWAddr, err.Error())
		}
	}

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
			if errors.Is(err, lease.ErrAddressReserved) {
				p.logHolder(ctx, db, ip)
			}
		}
	}

	return p.Next.ServeDHCP(ctx, req, res)
}

// records returns the records that the lease database has of cli: its lease,
// also if it expired, or the address that is reserved for it. There are none
// if the database can't tell, or fails to.
func (p *RangePlugin) records(ctx context.Context, db lease.Database, cli lease.Client) []lease.ClientRecord {
	finder, ok := db.(lease.ClientFinder)
	if !ok {
		return nil
	}

	records, err := finder.ClientRecords(ctx, cli)
	if err != nil {
		l := log.With(ctx, p.L)
		l.Warn().Msgf("%s: failed to look up the records of the client: %s", cli.HwAddr, err.Error())

		return nil
	}

	return records
}

// record returns the record that the lease database has of ip for cli, see
// records. ok is false if there is none.
func (p *RangePlugin) record(ctx context.Context, db lease.Database, cli lease.Client, ip net.IP) (record lease.ClientRecord, ok bool) {
	for _, r := range p.records(ctx, db, cli) {
		if r.IP.Equal(ip) {
			return r, true
		}
	}

	return lease.ClientRecord{}, false
}

// logHolder logs which client has ip, which another client was refused.
func (p *RangePlugin) logHolder(ctx context.Context, db lease.Database, ip net.IP) {
	l := log.With(ctx, p.L)

	leases, err := db.Leases(ctx)
	for _, e := range leases {
		if e.Address.Equal(ip) {
			l.Info().Msgf("IP %s is leased to client %s until %s", ip, e.ID, e.Expires.Format(time.RFC3339))
			return
		}
	}

	reserved, reservedErr := db.ReservedAddresses(ctx)
	switch r := reserved.FindIP(ip); {
	case r == nil:
		if err := errors.Join(err, reservedErr); err != nil {
			l.Debug().Msgf("failed to look up the client that has IP %s: %s", ip, err.Error())
		}
	case r.Expires == nil:
		l.Info().Msgf("IP %s is statically reserved for client %s", ip, r.HwAddr)
	default:
		l.Info().Msgf("IP %s is reserved for client %s until %s", ip, r.ID, r.Expires.Format(time.RFC3339))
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
