package lease

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/insomniacslk/dhcp/dhcpv4"

	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/plugin"
)

func init() {
	caddy.RegisterModule(leaseTimePlugin{})
	dhcpserver.RegisterHandlerDirective("lease", setupLease)
}

type leaseTimePlugin struct {
	// LeaseTime is the lease time offered to clients, unless a handler before
	// this one already set it. It is required, and at least a second.
	LeaseTime caddy.Duration `json:"lease_time,omitempty"`

	next plugin.Handler
}

// CaddyModule returns the Caddy module information.
func (leaseTimePlugin) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "dhcp.handlers.lease",
		New: func() caddy.Module { return new(leaseTimePlugin) },
	}
}

// Wrap implements plugin.Middleware.
func (p *leaseTimePlugin) Wrap(next plugin.Handler) plugin.Handler {
	p.next = next
	return p
}

func (p *leaseTimePlugin) ServeDHCP(ctx context.Context, req, res *dhcpv4.DHCPv4) error {
	if dhcpserver.Discover(req) || dhcpserver.Request(req) {
		code := dhcpv4.OptionIPAddressLeaseTime.Code()
		if _, ok := res.Options[code]; !ok {
			res.UpdateOption(dhcpv4.OptIPAddressLeaseTime(time.Duration(p.LeaseTime)))
		}
	}

	return p.next.ServeDHCP(ctx, req, res)
}

func (p *leaseTimePlugin) Name() string {
	return "lease"
}

func setupLease(h dhcpserver.Helper) (caddy.Module, error) {
	p := new(leaseTimePlugin)
	return p, p.UnmarshalCaddyfile(h.Dispenser)
}

// UnmarshalCaddyfile sets up the plugin from all lease directives of a
// server block.
func (p *leaseTimePlugin) UnmarshalCaddyfile(c *caddyfile.Dispenser) error {
	for c.Next() {
		if !c.NextArg() {
			return c.ArgErr()
		}

		// Unlike time.ParseDuration, caddy.ParseDuration supports days
		d, err := caddy.ParseDuration(c.Val())
		if err != nil {
			return c.SyntaxErr("a duration, like 1h or 1d")
		}

		if err := checkLeaseTime(d); err != nil {
			return c.WrapErr(err)
		}

		p.LeaseTime = caddy.Duration(d)
	}

	return nil
}

// Validate checks the lease time of a JSON config like UnmarshalCaddyfile
// checks the one of a Dhcpfile.
func (p *leaseTimePlugin) Validate() error {
	return checkLeaseTime(time.Duration(p.LeaseTime))
}

// checkLeaseTime returns an error if d isn't in the range of the lease time
// option, which holds an unsigned 32 bit number of seconds, or if clients
// would be told that they have a lease of no time.
func checkLeaseTime(d time.Duration) error {
	if d < time.Second || d/time.Second > math.MaxUint32 {
		return fmt.Errorf("lease time %s is out of range: it must be from 1 to %d seconds", d, uint32(math.MaxUint32))
	}

	return nil
}

// Interface guards
var (
	_ caddy.Validator       = (*leaseTimePlugin)(nil)
	_ caddyfile.Unmarshaler = (*leaseTimePlugin)(nil)
	_ plugin.Middleware     = (*leaseTimePlugin)(nil)
)
